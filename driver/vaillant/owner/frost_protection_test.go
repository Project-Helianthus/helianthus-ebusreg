package owner

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	frostDelayOperation = "ebusreg.operation.frost_protection_delay_time"
	frostModeOperation  = "ebusreg.operation.circuit_frost_protection_mode"
)

// Identity fields of the two writes, and the production mutation each case
// catches: opcode, group, instance and register move a frame off the expected
// bytes; the value width changes the frame length; the circuit type admits a
// circuit that is not a heating circuit; the reply decides the returned value.
// The attribute byte of a reply decides nothing about a write, and a reply for
// another register admits none.
func TestVaillantOwnerFrostProtectionOperations(t *testing.T) {
	heating, fixed := uint16(1), uint16(2)
	type vector struct {
		name, operation, args string
		circuitType           *uint16
		write, readback       string
		flags                 byte
		result, err           string
		frames                int
		otherRegister         bool
	}
	delay := func(name, value, payload, result string) vector {
		return vector{name: name, operation: frostDelayOperation, args: `{"value":"` + value + `"}`,
			write: "020100000300" + payload, readback: payload, flags: 3, result: result, frames: 3}
	}
	mode := func(name, value, payload, result string) vector {
		return vector{name: name, operation: frostModeOperation, args: `{"index":2,"value":"` + value + `"}`, circuitType: &heating,
			write: "020102020e00" + payload, readback: payload, flags: 3, result: result, frames: 3}
	}
	vectors := []vector{
		delay("delay 0", "0", "0000", `{"success":true,"value":0}`),
		delay("delay 12", "12", "0c00", `{"success":true,"value":12}`),
		mode("mode 0", "0", "0000", `{"success":true,"value":0}`),
		mode("mode 1", "1", "0100", `{"success":true,"value":1}`),
	}
	refused := func(base vector, name string) vector {
		base.name, base.result, base.frames, base.err = name, "", 0, "any"
		return base
	}
	vectors = append(vectors,
		refused(delay("", "13", "0d00", ""), "delay above the range"),
		refused(delay("", "-1", "ffff", ""), "delay below the range"),
		refused(mode("", "2", "0200", ""), "mode above the range"),
	)
	for name, circuitType := range map[string]*uint16{"fixed value circuit": &fixed, "unknown circuit type": nil} {
		base := refused(mode("", "1", "0100", ""), name)
		base.circuitType, base.err = circuitType, errControllerConfigRoute.Error()
		vectors = append(vectors, base)
	}
	differs := delay("delay readback differs", "4", "0400", "")
	differs.readback, differs.err = "0500", "B524 configuration readback mismatch"
	short := mode("mode readback of one byte", "1", "0100", "")
	short.readback, short.err = "01", "B524 configuration write sent, readback unverified"
	clearDelay := delay("delay with a clear write attribute", "4", "0400", `{"success":true,"value":4}`)
	clearMode := mode("mode with a clear write attribute", "1", "0100", `{"success":true,"value":1}`)
	clearDelay.flags, clearMode.flags = 1, 1
	other := refused(delay("", "4", "0400", ""), "reply for another register")
	other.otherRegister, other.err, other.frames = true, errControllerConfigRoute.Error(), 1
	vectors = append(vectors, differs, short, clearDelay, clearMode, other)

	for _, v := range vectors {
		t.Run(v.name, func(t *testing.T) {
			const source, target = byte(0x31), byte(0x15)
			write, err := hex.DecodeString(v.write)
			if err != nil {
				t.Fatal(err)
			}
			readback, err := hex.DecodeString(v.readback)
			if err != nil {
				t.Fatal(err)
			}
			read := []byte{2, 0, write[2], write[3], write[4], write[5]}
			var sent [][]byte
			wire := &zoneWire{respond: func(frame []byte) []byte {
				data := frame[5:]
				sent = append(sent, bytes.Clone(data))
				switch {
				case bytes.Equal(data, write):
					return []byte{0}
				case bytes.Equal(data, read):
					register := write[4]
					if v.otherRegister {
						register++
					}
					return append([]byte{v.flags, write[2], register, write[5]}, readback...)
				default:
					return nil
				}
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bus := protocol.NewBus(wire, protocol.BusConfig{}, 1)
			bus.Run(ctx)
			p := &vaillantSemanticPoller{
				reg:    newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: "synthetic-controller"}),
				source: source, controller: target, bus: bus, installationCtx: ctx, installationSession: &energyCatalogueSession{},
				circuits: map[byte]*vaillantCircuitSnapshot{2: {Active: true, CircuitTypeRaw: v.circuitType}},
			}
			witness := p.nativeDeviceWitness(target)
			selector := input.B524Selector{Opcode: write[0], Group: write[2], Instance: write[3],
				Register: uint16(write[4]) | uint16(write[5])<<8, Operation: input.OperationRead}
			if !controllerWriteAccessRead(selector) {
				t.Fatalf("normal reads do not track write access for %+v", selector)
			}
			registered := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
			writer := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
			if err := output.DeclareControllerConfigMethods(registered, semdriver.NodeRef{}, "test-scope", writer); err != nil {
				t.Fatal(err)
			}
			method := registered.methods[semdriver.MemberID(v.operation)]
			if method == nil {
				t.Fatalf("%s was not registered", v.operation)
			}
			result, err := method(ctx, []byte(v.args))
			switch {
			case v.err == "any" && err == nil, v.err != "any" && v.err != "" && (err == nil || err.Error() != v.err):
				t.Fatalf("error %v, want %q, frames %x", err, v.err, sent)
			case v.err == "" && (err != nil || string(result) != v.result):
				t.Fatalf("result %s, %v, frames %x", result, err, sent)
			}
			// The first read shows that the controller answers for the register,
			// then the write and the readback follow. A refused command sends none of them.
			want := [][]byte{read, write, read}[:v.frames]
			if !slices.EqualFunc(sent, want, bytes.Equal) {
				t.Fatalf("frames %x, want %x", sent, want)
			}
			for _, frame := range sent {
				if frame[2] == 2 && frame[4] == byte(circuitSpecialFunctionMode) {
					t.Fatalf("a frost command reached the special-function register: %x", frame)
				}
			}
		})
	}
}

// The quick mode is part of the register sweep of both controller families, and
// every code it returns replaces the code read before.
func TestVaillantOwnerSystemQuickModeIsSweptAndRetained(t *testing.T) {
	const target, source = byte(0x15), byte(0x31)
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			reads := native.RegisterSweep(nativepoints.DeviceClassController, family, nil, nil)
			index := slices.IndexFunc(reads, func(read native.RegisterRead) bool {
				return read.Selector == (native.RegisterSelector{Primary: 0xb5, Secondary: 0x24, Opcode: 2, Register: 0x0074})
			})
			if index < 0 {
				t.Fatal("the register sweep does not read the system quick mode")
			}
			identity := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-controller"}
			at := time.Unix(1, 0)
			p := &vaillantSemanticPoller{
				reg: newTestRegistry(identity), controller: target, source: source,
				installationSession: &energyCatalogueSession{}, dhwStaleTTL: DefaultSemanticDHWStaleTTL,
				nowFn: func() time.Time { return at },
			}
			witness := p.nativeDeviceWitness(target)
			request := protocol.Frame{Source: source, Target: target}
			for _, code := range []byte{1, 255, 3, 0, 4, 200, 2} {
				at = at.Add(time.Second)
				p.observeSweptControllerRead(request, reads[index], witness, []byte{1, 0, 0x74, 0, code}, at, time.Minute)
				got := p.thermalControllerReadings(target, identity.SerialNumber)
				if len(got) != 1 || got[0].Register != 0x0074 || got[0].Code == nil || *got[0].Code != int(code) {
					t.Fatalf("after code %d: retained %+v", code, got)
				}
			}
		})
	}
}

// The instance method surface writes the same settings and keeps the frost mode
// to an active heating circuit.
func TestVaillantOwnerFrostModeFieldNeedsAHeatingCircuit(t *testing.T) {
	heating, fixed := uint16(1), uint16(2)
	const refused = "circuit_frost_protection_mode is documented for heating circuits only"
	for name, v := range map[string]struct {
		circuit *vaillantCircuitSnapshot
		index   int
		heating bool
	}{
		"heating":        {&vaillantCircuitSnapshot{Active: true, CircuitTypeRaw: &heating}, 2, true},
		"fixed value":    {&vaillantCircuitSnapshot{Active: true, CircuitTypeRaw: &fixed}, 2, false},
		"unknown type":   {&vaillantCircuitSnapshot{Active: true}, 2, false},
		"inactive":       {&vaillantCircuitSnapshot{CircuitTypeRaw: &heating}, 2, false},
		"other instance": {&vaillantCircuitSnapshot{Active: true, CircuitTypeRaw: &heating}, 3, false},
	} {
		t.Run(name, func(t *testing.T) {
			plane := &routedPlane{listedPlane: listedPlane{"system", []registry.Method{
				registerMethod{registerWriteMethod, plainTemplate{}}, registerMethod{registerReadMethod, plainTemplate{}},
			}}}
			a, bus := newRegisterSite(plane)
			a.poller.circuits = map[byte]*vaillantCircuitSnapshot{2: v.circuit}
			got := a.SetCircuitConfig(registerSite(a, 0x31), v.index, "circuit_frost_protection_mode", "1")
			if strings.HasPrefix(got.Error, refused) == v.heating || (len(bus.frames) != 0) != v.heating {
				t.Fatalf("result %+v, frames %x", got, bus.frames)
			}
			if v.heating && (plane.params[0]["addr"] != circuitFrostProtectionMode || plane.params[0]["group"] != byte(2) ||
				plane.params[0]["instance"] != byte(2) || !bytes.Equal(plane.params[0]["data"].([]byte), []byte{1, 0})) {
				t.Fatalf("write %+v", plane.params[0])
			}
		})
	}
}
