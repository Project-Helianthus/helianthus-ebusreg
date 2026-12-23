package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantOutputWriteRows(t *testing.T) {
	vectors := []struct {
		name      semdriver.MemberID
		secondary byte
		module    byte
		data      []byte
		wire      []byte
		feedback  bool
	}{
		{"set_circulation_pump", 0x12, 0, []byte{100}, []byte{0, 100}, false},
		{"set_diverter_valve", 0x12, 0, []byte{0xfe}, []byte{2, 0xfe}, false},
		{"set_heating_pump", 0x12, 0, []byte{0xff}, []byte{4, 0xff}, true},
		{"set_accessory_relays", 0x12, 0, []byte{1, 100, 255}, []byte{5, 1, 100, 255}, false},
		{"set_io_expander", 0x12, 0, []byte{3, 2}, []byte{0x0f, 3, 2}, false},
		{"read_power_limits", 0x12, 0, []byte{}, []byte{7}, false},
		{"set_module_outputs", 0x23, 3, []byte{0, 1, 2, 3, 254, 255, 250}, []byte{1, 0, 1, 2, 3, 254, 255, 250}, true},
		{"set_module_outputs", 0x23, 5, []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 253, 254, 255, 200, 255}, []byte{5, 0, 1, 2, 3, 4, 5, 6, 7, 8, 253, 254, 255, 200, 255}, true},
	}
	for _, tc := range vectors {
		registry := &writeRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
		sends := 0
		reply := byte(1)
		send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			sends++
			if frame.Primary != 0xb5 || frame.Secondary != tc.secondary || frame.Source != 1 || frame.Target != 2 ||
				frame.FrameType != protocol.FrameTypeInitiatorTarget || !bytes.Equal(frame.Data, tc.wire) {
				t.Fatalf("write frame = %+v, want payload %x", frame, tc.wire)
			}
			return &protocol.Frame{Data: []byte{reply}}, nil
		}
		var err error
		if tc.module == 0 {
			err = DeclareHeatPumpWrites(registry, semdriver.NodeRef{}, "device", fixedRoute(1, 2, send))
		} else {
			err = DeclareModuleWrites(registry, semdriver.NodeRef{}, "device", tc.module, fixedRoute(1, 2, send))
		}
		method := registry.methods[tc.name]
		if err != nil || sends != 0 || method == nil {
			t.Fatalf("declare %s: %v, %d sends", tc.name, err, sends)
		}
		invalid := []byte(`[]`)
		if len(tc.data) == 0 {
			invalid = []byte(`"AQ=="`)
		}
		if _, err := method(context.Background(), invalid); err == nil || sends != 0 {
			t.Fatalf("invalid %s: %v, %d sends", tc.name, err, sends)
		}
		input, err := json.Marshal(tc.data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := method(context.Background(), input); err != nil || sends != 1 {
			t.Fatalf("valid %s: %v, %d sends", tc.name, err, sends)
		}
		if tc.feedback {
			reply = 0
			if _, err := method(context.Background(), input); err == nil || sends != 2 {
				t.Fatalf("refused %s: %v, %d sends", tc.name, err, sends)
			}
		}
	}
}

type writeRegistry struct {
	recordingRegistry
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func (registry *writeRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, handler semdriver.NativeMethod) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	registry.methods[spec.Local] = handler
	return nil
}

func TestVaillantModuleMixerWrite(t *testing.T) {
	for _, family := range []byte{3, 5} {
		registry := &writeRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
		circuit := byte(1)
		if family == 5 {
			circuit = 2
		}
		sends := 0
		feedback := []byte{1, 0xec}
		send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			sends++
			if frame.Source != 1 || frame.Target != 2 || frame.Primary != 0xb5 || frame.Secondary != 0x23 ||
				frame.FrameType != protocol.FrameTypeInitiatorTarget || !bytes.Equal(frame.Data, []byte{2, circuit, 1, 60}) {
				t.Fatalf("mixer request = %+v", frame)
			}
			return &protocol.Frame{Data: feedback}, nil
		}
		if err := DeclareModuleWrites(registry, semdriver.NodeRef{}, "device", family, fixedRoute(1, 2, send)); err != nil {
			t.Fatal(err)
		}
		method := registry.methods["set_module_mixer"]
		if method == nil || sends != 0 {
			t.Fatalf("family %d mixer declaration, %d sends", family, sends)
		}
		for _, data := range [][]byte{{circuit + 1, 1, 60}, {circuit, 6, 60}, {circuit, 1}} {
			input, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := method(context.Background(), input); err == nil || sends != 0 {
				t.Fatalf("invalid argument %x: %v, %d sends", data, err, sends)
			}
		}
		input, err := json.Marshal([]byte{circuit, 1, 60})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := method(context.Background(), input); err != nil || sends != 1 {
			t.Fatalf("mixer command: %v, %d sends", err, sends)
		}
		feedback = []byte{0, 0xec}
		if _, err := method(context.Background(), input); err == nil || sends != 2 {
			t.Fatalf("mixer rejected feedback: %v, %d sends", err, sends)
		}
	}
}

func TestVaillantLegacySymbolicWriteEnvelope(t *testing.T) {
	reg := &writeRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	sends := 0
	reply := []byte{0xb5, 2, 0}
	send := func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		sends++
		if frame.Primary != 0xb5 || frame.Secondary != 1 || frame.Source != 1 || frame.Target != 2 ||
			frame.FrameType != protocol.FrameTypeInitiatorTarget || !bytes.Equal(frame.Data, []byte{0xc0, 0, 0x34, 0x12, 0x42}) {
			t.Fatalf("symbolic request = %+v", frame)
		}
		return &protocol.Frame{Data: reply}, nil
	}
	if err := DeclareLegacySymbolicWrite(reg, semdriver.NodeRef{}, "device", fixedRoute(1, 2, send)); err != nil {
		t.Fatal(err)
	}
	method := reg.methods["write_legacy_symbolic"]
	if method == nil || sends != 0 {
		t.Fatalf("declaration sent %d requests", sends)
	}
	for _, input := range []string{`{"data":"Qg=="}`, `{"address":65536,"data":"Qg=="}`, `{"address":4660}`} {
		if _, err := method(context.Background(), []byte(input)); err == nil || sends != 0 {
			t.Fatalf("invalid request %s: error %v, requests %d", input, err, sends)
		}
	}
	out, err := method(context.Background(), []byte(`{"address":4660,"data":"Qg=="}`))
	var raw []byte
	if err != nil || sends != 1 || json.Unmarshal(out, &raw) != nil || !bytes.Equal(raw, reply) {
		t.Fatalf("symbolic reply %s, error %v, requests %d", out, err, sends)
	}
}

func fixedRoute(source, target byte, send func(context.Context, protocol.Frame) (*protocol.Frame, error)) DeviceRoute {
	return func(context.Context) (DeviceAccess, error) {
		return DeviceAccess{Source: source, Target: target, Send: send}, nil
	}
}
