package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type vendorWriteRegistry struct {
	semdriver.NativeRegistry
	methods map[semdriver.MemberID]semdriver.NativeMethod
}

func (r vendorWriteRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	r.methods[spec.Local] = method
	return nil
}

func TestEbusVendorNamespaceWrites(t *testing.T) {
	tests := []struct {
		vendor, manufacturer string
		name, args, rejected string
		command              VendorCommand
		payload              []byte
	}{
		{"wolf", "0x19", "burner_status", `{"state":5,"modulation":255,"kessel_temperature":[60]}`, `{"state":256}`, VendorCommand{5, 3}, []byte{1, 5, 255, 60}},
		{"wolf", "0x19", "modulation_actual", `{"actual":40,"maximum":100}`, `{"actual":101,"maximum":100}`, VendorCommand{5, 4}, []byte{40, 100}},
		{"wolf", "0x19", "heat_request_status", `{"state":170,"setpoint":60,"pressure":[16]}`, `{"state":-1}`, VendorCommand{5, 7}, []byte{170, 60, 16}},
		{"wolf", "0x19", "boiler_setpoint_transfer", `{"celsius":40,"forced_output":2,"status":3}`, `{"celsius":"bad"}`, VendorCommand{8, 0}, []byte{0x80, 2, 2, 3}},
		{"wolf", "0x19", "service_parameter_write", `{"id":[132,34,0],"value":80,"trailer":[1,2,3,4]}`, `{"id":[40,13,0],"value":80,"trailer":[1,2,3,4]}`, VendorCommand{0x50, 0x23}, []byte{0x84, 0x22, 80, 0, 1, 2, 3, 4}},
		{"wolf", "0x19", "solar_status", `{"status":5,"ignored":0,"rest":[1]}`, `{"status":256,"ignored":0}`, VendorCommand{0x50, 0x14}, []byte{5, 0, 1}},
		{"wolf", "0x19", "solar_pump", `{"on":true,"ignored":0}`, `{"on":1,"ignored":0}`, VendorCommand{0x50, 0x17}, []byte{0xbd, 0}},
		{"wolf", "0x19", "solar_power", `{"watts":1.5,"yield_high":7,"yield_sum_low":9}`, `{"watts":200,"yield_high":0,"yield_sum_low":0}`, VendorCommand{0x50, 0x18}, []byte{0x80, 1, 7, 9}},
		{"weishaupt", "0x10", "date_time", `{"outdoor_c":10,"seconds":59,"minutes":0,"hours":23,"day":1,"month":1,"weekday":1,"year":25}`, `{"outdoor_c":10,"seconds":60,"minutes":0,"hours":23,"day":1,"month":1,"weekday":1,"year":25}`, VendorCommand{7, 0}, []byte{0, 10, 0x59, 0, 0x23, 1, 1, 1, 0x25}},
		{"kromschroeder", "0x50", "memory_write", `{"id":[88,1,4],"value":[7]}`, `{"id":[88,1],"value":[7]}`, VendorCommand{0x50, 1}, []byte{0x58, 1, 4, 7}},
		{"brink", "Brink", "parameter_write", `{"id":10,"value":4320}`, `{"id":15,"value":256}`, VendorCommand{0x40, 0x80}, []byte{10, 0xe0, 0x10}},
		{"brink", "Brink", "reset_notifications", `{}`, `[]`, VendorCommand{0x40, 0x91}, []byte{0}},
		{"brink", "Brink", "fan_mode_temporary", `{"mode":2}`, `{"mode":256}`, VendorCommand{0x40, 0xa1}, []byte{0, 2}},
		{"brink", "Brink", "fan_mode_persistent", `{"mode":1}`, `{"mode":-1}`, VendorCommand{0x40, 0xcb}, []byte{0, 1}},
		{"brink", "Brink", "factory_reset", `{}`, `[]`, VendorCommand{0x40, 0xff}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.vendor+"/"+tt.name, func(t *testing.T) {
			profile := requireVendor(t, tt.manufacturer, tt.vendor)
			reg := vendorWriteRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
			var sent []protocol.Frame
			if err := DeclareVendorWrites(reg, semdriver.NodeRef{}, "device", profile,
				func(_ context.Context, request func(byte) (protocol.Frame, error)) (*protocol.Frame, error) {
					frame, err := request(0x31)
					if err != nil {
						return nil, err
					}
					sent = append(sent, frame)
					if frame.Target == protocol.AddressBroadcast {
						return nil, nil
					}
					return &protocol.Frame{Data: []byte{0x7e}}, nil
				}); err != nil {
				t.Fatal(err)
			}
			if len(sent) != 0 {
				t.Fatalf("declaration sent %d frames", len(sent))
			}
			for _, row := range profile.Messages {
				_, registered := reg.methods[semdriver.MemberID(row.Name)]
				if registered != row.Write {
					t.Fatalf("operation %q registered = %t, want %t", row.Name, registered, row.Write)
				}
			}
			invoke := reg.methods[semdriver.MemberID(tt.name)]
			if _, err := invoke(context.Background(), []byte(tt.rejected)); err == nil || len(sent) != 0 {
				t.Fatalf("invalid arguments: error %v, frames %v", err, sent)
			}
			result, err := invoke(context.Background(), []byte(tt.args))
			if err != nil || len(sent) != 1 {
				t.Fatalf("invoke: error %v, frames %v", err, sent)
			}
			wantTarget, wantType := byte(0x42), protocol.FrameTypeInitiatorTarget
			var wantReply []byte
			if tt.vendor == "weishaupt" {
				wantTarget, wantType = protocol.AddressBroadcast, protocol.FrameTypeBroadcast
			} else {
				wantReply = []byte{0x7e}
			}
			frame := sent[0]
			if frame.Source != 0x31 || frame.Target != wantTarget || frame.FrameType != wantType ||
				frame.Primary != tt.command.Primary || frame.Secondary != tt.command.Secondary || !bytes.Equal(frame.Data, tt.payload) {
				t.Fatalf("frame = %+v, want target %02x and payload %x", frame, wantTarget, tt.payload)
			}
			var reply []byte
			if err := json.Unmarshal(result, &reply); err != nil || !bytes.Equal(reply, wantReply) {
				t.Fatalf("reply = %s, want bytes %x, error %v", result, wantReply, err)
			}
		})
	}
}

type registryOnlyVendorPlane struct {
	registry.Plane
	methods []registry.Method
}

func (p registryOnlyVendorPlane) Methods() []registry.Method { return p.methods }

func TestEbusVendorProfileRejectsNonRouterPlane(t *testing.T) {
	profile := requireVendor(t, "Brink", "brink")
	profile.plane = registryOnlyVendorPlane{methods: profile.plane.Methods()}
	command := VendorCommand{0x40, 0x22}
	if _, err := profile.Request(command, false, nil); err == nil {
		t.Fatal("Request accepted a registry-only plane")
	}
	if _, err := profile.RetainReply(command, vendorFrame(command, []byte{2}), nil); err == nil {
		t.Fatal("RetainReply accepted a registry-only plane")
	}
}
