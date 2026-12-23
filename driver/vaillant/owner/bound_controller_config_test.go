package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type controllerConfigBus struct {
	write, read []protocol.Frame
	reply       []byte
	frames      []protocol.Frame
	refresh     []byte
	refreshErr  error
	delivery    protocol.RequestDelivery
	afterWrite  func()
}

func (b *controllerConfigBus) SendOnce(_ context.Context, frame protocol.Frame) (protocol.RequestDelivery, *protocol.Frame, error) {
	b.frames = append(b.frames, frame)
	if frame.Data[1] == 0 {
		b.read = append(b.read, frame)
		return protocol.RequestSent, &protocol.Frame{Data: b.refresh}, b.refreshErr
	}
	b.write = append(b.write, frame)
	if b.afterWrite != nil {
		b.afterWrite()
	}
	return b.delivery, &protocol.Frame{Data: []byte{0}}, nil
}

func (b *controllerConfigBus) Send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	b.frames = append(b.frames, frame)
	b.read = append(b.read, frame)
	return &protocol.Frame{Data: b.reply}, nil
}

func TestControllerConfigWritesOnlyObservedSetting(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: t.Name()}
	for _, tc := range []struct {
		name       string
		flags      byte
		index      byte
		value      string
		delivery   protocol.RequestDelivery
		replace    bool
		wantWrites int
		wantReads  int
		wantError  bool
	}{
		{"matching setting", 2, 1, "19.5", protocol.RequestSent, false, 1, 1, false},
		{"read-only setting", 0, 1, "19.5", protocol.RequestSent, false, 0, 1, true},
		{"neighboring setting", 2, 2, "19.5", protocol.RequestSent, false, 0, 1, true},
		{"outside shipped bounds", 2, 1, "101", protocol.RequestSent, false, 0, 0, true},
		{"delivery unknown", 2, 1, "19.5", protocol.RequestDeliveryUnknown, false, 1, 0, true},
		{"setting changes during dispatch", 2, 1, "19.5", protocol.RequestSent, true, 1, 0, true},
		{"readback mismatch", 2, 1, "20", protocol.RequestSent, false, 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := &vaillantSemanticPoller{
				reg: newTestRegistry(identity), source: source, controller: target, installationCtx: ctx,
				installationSession: &energyCatalogueSession{}, nowFn: func() time.Time { return time.Unix(1, 0) },
				zones: map[byte]*vaillantZoneSnapshot{1: {Present: true}, 2: {Present: true}},
			}
			witness := p.nativeDeviceWitness(target)
			selector := input.B524Selector{Opcode: 2, Group: 3, Instance: 1, Register: 0x0022, Operation: input.OperationRead}
			reply := binary.LittleEndian.AppendUint32([]byte{tc.flags, 3, 0x22, 0x00}, math.Float32bits(19.5))
			p.observeControllerWriteAccess(protocol.Frame{Source: source, Target: target}, selector, witness, reply)
			bus := &controllerConfigBus{
				reply: reply, delivery: tc.delivery,
				refresh: binary.LittleEndian.AppendUint32([]byte{0, 1, 3, 0x22, 0}, math.Float32bits(19.5)),
			}
			if tc.flags == 0 {
				bus.refresh = reply
			}
			if tc.replace {
				bus.afterWrite = func() { p.SetSourceAndCompanion(source+1, 0) }
			}
			writer := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
			_, err := writer.set(ctx, bus, "set_zone_config", &tc.index, "heating_zone_room_manual_temperature_setpoint", tc.value)
			if (err != nil) != tc.wantError || len(bus.write) != tc.wantWrites || len(bus.read) != tc.wantReads {
				t.Fatalf("write outcome = %v, %d writes and %d reads", err, len(bus.write), len(bus.read))
			}
			if len(bus.write) > 0 {
				frame := bus.write[0]
				wire := []byte{2, 1, 3, 1, 0x22, 0, 0, 0, 0x9c, 0x41}
				if tc.value == "20" {
					wire[8] = 0xa0
				}
				if frame.Source != source || frame.Target != target || frame.Primary != 0xb5 || frame.Secondary != 0x24 ||
					!bytes.Equal(frame.Data, wire) {
					t.Fatalf("unexpected native write %+v, want %x", frame, wire)
				}
			}
			if len(bus.read) > 0 && !bytes.Equal(bus.read[0].Data, []byte{2, 0, 3, tc.index, 0x22, 0}) {
				t.Fatalf("read changed selector: %+v", bus.read[0])
			}
			if tc.wantWrites == 0 && tc.value == "19.5" && !errors.Is(err, errControllerConfigRoute) {
				t.Fatalf("unowned setting did not fail at admission: %v", err)
			}
		})
	}
}

func TestControllerHumidityWriteRefreshesOnlyMissingOrExpiredWitness(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	const freshness = 5 * time.Minute
	read, write := []byte{2, 0, 0, 0, 0x0e, 0}, []byte{2, 1, 0, 0, 0x0e, 0, 55, 0}
	writable, readOnly := []byte{2, 0, 0x0e, 0, 60, 0}, []byte{0, 0, 0x0e, 0, 60, 0}
	for _, tc := range []struct {
		name        string
		age         time.Duration
		missing     bool
		refresh     []byte
		refreshErr  error
		wantFrames  [][]byte
		wantRefusal bool
	}{
		{name: "current", age: freshness - time.Nanosecond, wantFrames: [][]byte{write, read}},
		{name: "expired", age: freshness, refresh: writable, wantFrames: [][]byte{read, write, read}},
		{name: "missing", missing: true, refresh: writable, wantFrames: [][]byte{read, write, read}},
		{name: "read only", age: freshness, refresh: readOnly, wantFrames: [][]byte{read}, wantRefusal: true},
		{name: "read failure", age: freshness, refreshErr: errors.New("scripted read failure"), wantFrames: [][]byte{read}, wantRefusal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			now := time.Unix(1, 0)
			p := &vaillantSemanticPoller{
				reg:        newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: "synthetic-controller"}),
				controller: target, source: source, installationCtx: ctx, installationSession: &energyCatalogueSession{},
				nowFn: func() time.Time { return now },
			}
			witness := p.nativeDeviceWitness(target)
			if !tc.missing {
				selector := input.B524Selector{Opcode: 2, Register: 0x0e, Operation: input.OperationRead}
				p.observeControllerWriteAccess(protocol.Frame{Source: source, Target: target}, selector, witness, writable)
			}
			now = now.Add(tc.age)
			bus := &controllerConfigBus{reply: []byte{2, 0, 0x0e, 0, 55, 0}, refresh: tc.refresh, refreshErr: tc.refreshErr, delivery: protocol.RequestSent}
			bound := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
			_, err := bound.set(ctx, bus, "set_system_config", nil, "room_humidity_limit_maximum", "55")
			if err != nil && !errors.Is(err, errControllerConfigRoute) || (err != nil) != tc.wantRefusal {
				t.Fatalf("route error = %v, want refusal %t", err, tc.wantRefusal)
			}
			want := make([]protocol.Frame, 0, len(tc.wantFrames))
			for _, data := range tc.wantFrames {
				want = append(want, protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: source, Target: target,
					Primary: 0xb5, Secondary: 0x24, Data: data})
			}
			if !reflect.DeepEqual(bus.frames, want) {
				t.Fatalf("frames = %+v, want %+v", bus.frames, want)
			}
			if !tc.wantRefusal && (p.system == nil || p.system.MaxRoomHumidity == nil || *p.system.MaxRoomHumidity != 55) {
				t.Fatalf("confirmed humidity was not retained: %+v", p.system)
			}
		})
	}
}

func TestControllerHumidityWriteWitnessUsesReplyLayout(t *testing.T) {
	const target, source = byte(0x15), byte(0xf0)
	selector := input.B524Selector{Opcode: 2, Register: 0x000e, Operation: input.OperationRead}
	read := protocol.Frame{Source: source, Target: target}
	writableReply := []byte{0x03, 0x00, 0x0e, 0x00, 0x3c, 0x00}
	for _, tc := range []struct {
		name        string
		reply       []byte
		prior       bool
		wantWitness bool
	}{
		// The matching instance-echo reply is from the recorded humidity read.
		{name: "matching instance echo", reply: []byte{0x01, 0x00, 0x00, 0x0e, 0x00, 0x3c, 0x00}, wantWitness: true},
		{name: "different instance echo", reply: []byte{0x01, 0x01, 0x00, 0x0e, 0x00, 0x3c, 0x00}},
		{name: "attribute bit clear", reply: []byte{0x01, 0x00, 0x0e, 0x00, 0x3c, 0x00}, prior: true},
		{name: "attribute bit set", reply: writableReply, wantWitness: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			poller := &vaillantSemanticPoller{
				reg:        newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: t.Name()}),
				controller: target, source: source, installationCtx: ctx, installationSession: &energyCatalogueSession{},
			}
			witness := poller.nativeDeviceWitness(target)
			if tc.prior {
				poller.observeControllerWriteAccess(read, selector, witness, writableReply)
				if _, ok := poller.controllerWriteWitnesses[selector]; !ok {
					t.Fatal("expected a write witness before observing the clear attribute bit")
				}
			}
			poller.observeControllerWriteAccess(read, selector, witness, tc.reply)
			if got, ok := poller.controllerWriteWitnesses[selector]; ok != tc.wantWitness || ok && got.witness != witness {
				t.Fatalf("reply %x: got write witness %v (present %t), want present %t", tc.reply, got, ok, tc.wantWitness)
			}
			if !tc.wantWitness {
				return
			}
			bus := &controllerConfigBus{delivery: protocol.RequestSent, reply: []byte{0x01, 0x00, 0x00, 0x0e, 0x00, 0x37, 0x00}}
			writer := boundControllerConfig{poller: poller, target: target, authority: witness.IdentityAuthority}
			if _, err := writer.set(ctx, bus, "set_system_config", nil, "room_humidity_limit_maximum", "55"); err != nil {
				t.Fatal(err)
			}
			want := []byte{0x02, 0x01, 0x00, 0x00, 0x0e, 0x00, 0x37, 0x00}
			if len(bus.write) != 1 || !bytes.Equal(bus.write[0].Data, want) {
				t.Fatalf("writes = %+v, want one write with payload %x", bus.write, want)
			}
		})
	}
}

func TestControllerSystemSwitchSeparatesForwardWriteFromReadback(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	ctx := context.Background()
	poller := &vaillantSemanticPoller{
		reg:        newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: t.Name()}),
		controller: target, source: source, installationCtx: ctx, installationSession: &energyCatalogueSession{},
	}
	witness := poller.nativeDeviceWitness(target)
	selector := input.B524Selector{Opcode: 2, Group: 0, Instance: 0, Register: systemOff, Operation: input.OperationRead}
	read := protocol.Frame{Source: source, Target: target}
	write := boundControllerConfig{poller: poller, target: target, authority: witness.IdentityAuthority}
	for _, tc := range []struct {
		name      string
		flags     byte
		reply     []byte
		wantError string
	}{
		{name: "read-only", wantError: errControllerConfigRoute.Error()},
		{name: "same switch", flags: 2, reply: []byte{2, 0, 7, 0, 1}},
		{name: "unavailable readback", flags: 2, wantError: "B524 configuration write sent, readback unverified"},
		{name: "wrong readback width", flags: 2, reply: []byte{2, 0, 7, 0, 1, 0xff}, wantError: "B524 configuration write sent, readback unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			poller.observeControllerWriteAccess(read, selector, witness, []byte{tc.flags, 0, 7, 0, 0})
			bus := &controllerConfigBus{delivery: protocol.RequestSent, reply: tc.reply}
			_, err := write.set(ctx, bus, "thermal.operation.set_mode", nil, "", "off")
			if (err == nil) != (tc.wantError == "") || (err != nil && err.Error() != tc.wantError) {
				t.Fatalf("dispatch = %v, want %q", err, tc.wantError)
			}
			if tc.flags == 0 {
				if len(bus.write) != 0 || len(bus.read) != 1 {
					t.Fatalf("read-only switch must receive a single read: %+v %+v", bus.write, bus.read)
				}
				return
			}
			if len(bus.write) != 1 || len(bus.read) != 1 ||
				!bytes.Equal(bus.write[0].Data, []byte{2, 1, 0, 0, 7, 0, 1}) ||
				!bytes.Equal(bus.read[0].Data, []byte{2, 0, 0, 0, 7, 0}) {
				t.Fatalf("switch exchange = %+v %+v", bus.write, bus.read)
			}
		})
	}
}
