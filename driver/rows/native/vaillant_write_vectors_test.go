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
			err = DeclareHeatPumpWrites(registry, semdriver.NodeRef{}, "device", 1, 2, send)
		} else {
			err = DeclareModuleWrites(registry, semdriver.NodeRef{}, "device", tc.module, 1, 2, send)
		}
		method := registry.methods[tc.name]
		if err != nil || sends != 0 || method == nil {
			t.Fatalf("declare %s: %v, %d sends", tc.name, err, sends)
		}
		if _, err := method(context.Background(), []byte(`[]`)); err == nil || sends != 0 {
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
