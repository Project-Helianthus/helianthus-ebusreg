package native

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	wolfcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/wolf"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestEbusVendorWolf(t *testing.T) {
	p := requireVendor(t, "0x19", "wolf")
	vectors := []struct {
		command VendorCommand
		raw     []byte
		name    string
	}{
		{VendorCommand{0x05, 0x03}, []byte{1, 2, 3}, "burner_status"},
		{VendorCommand{0x05, 0x04}, []byte{40, 100}, "modulation_actual"},
		{VendorCommand{0x05, 0x07}, []byte{0xaa, 42}, "heat_request_status"},
		{VendorCommand{0x08, 0x00}, []byte{0x80, 0x02, 0, 0}, "boiler_setpoint_transfer"},
		{VendorCommand{0x50, 0x14}, []byte{1, 0}, "solar_status"},
		{VendorCommand{0x50, 0x17}, []byte{0xbd, 0}, "solar_pump"},
		{VendorCommand{0x50, 0x18}, []byte{0, 1, 0, 0}, "solar_power"},
	}
	var snapshot []VendorObservation
	for _, v := range vectors {
		observation, found, err := p.Observe(vendorFrame(v.command, v.raw))
		if err != nil || !found || observation.Name != v.name || observation.Level != "documented" || !bytes.Equal(observation.Raw, v.raw) {
			t.Fatalf("%s observation = %+v, found %v, err %v", v.name, observation, found, err)
		}
		message, ok := observation.Value.(wolfcat.Message)
		if !ok || !message.Known || len(message.Fields) == 0 {
			t.Fatalf("decoded %s = %+v", v.name, observation.Value)
		}
		snapshot = append(snapshot, observation)
	}
	setpoint := snapshot[2].Value.(wolfcat.Message).Fields[1]
	if setpoint.Name != "boiler_setpoint_raw" || setpoint.Value != byte(42) || setpoint.Unit != "" {
		t.Fatalf("0507 setpoint = %+v", setpoint)
	}

	command := VendorCommand{0x50, 0x22}
	params := map[string]any{"source": 0x31, "id": []byte{0x28, 0x0d, 0}}
	requireVendorRequest(t, p, command, false, params, []byte{0x28, 0x0d, 0})
	flow, err := p.RetainReply(command, vendorFrame(command, []byte{0xf4, 1}), params)
	if err != nil || flow.Value != (wolfcat.Field{Name: "temp_vorlauf_ist", Value: 50.0}) {
		t.Fatalf("flow = %+v, err %v", flow, err)
	}
	calls := 0
	publish := func(id semreg.DefinitionID, kelvin float64) error {
		calls++
		if id != "thermal.measurement.heat_generator_flow_temperature" || kelvin != 323.15 {
			t.Fatalf("binding = %s %v", id, kelvin)
		}
		return nil
	}
	for _, v := range []struct {
		observation VendorObservation
		resolved    bool
	}{{snapshot[2], true}, {flow, false}, {flow, true}} {
		if err := PublishVendorBinding(v.observation, v.resolved, publish); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("binding calls = %d, want 1", calls)
	}
	if _, err := p.RetainReply(command, vendorFrame(command, []byte{1}), params); err == nil {
		t.Fatal("short service reply decoded")
	}
	if _, err := p.Request(VendorCommand{0x50, 0x23}, true, params); err == nil {
		t.Fatal("read-only register accepted as writable")
	}
	checkVendorNamespace(t, p, append(snapshot, flow))
}

func requireVendor(t *testing.T, manufacturer, name string) VendorProfile {
	t.Helper()
	p, ok := EbusVendorProfile(registry.DeviceInfo{Address: 0x42, Manufacturer: manufacturer})
	if !ok || p.Name != name {
		t.Fatalf("profile = %+v, found %v", p, ok)
	}
	return p
}

func vendorFrame(command VendorCommand, data []byte) protocol.Frame {
	return protocol.Frame{Primary: command.Primary, Secondary: command.Secondary, Data: data}
}

func requireVendorRequest(t *testing.T, p VendorProfile, command VendorCommand, write bool, params map[string]any, want []byte) {
	t.Helper()
	frame, err := p.Request(command, write, params)
	if err != nil || frame.Source != 0x31 || frame.Target != 0x42 || frame.Primary != command.Primary ||
		frame.Secondary != command.Secondary || !bytes.Equal(frame.Data, want) {
		t.Fatalf("request = %+v, err %v, want %x", frame, err, want)
	}
}

func checkVendorNamespace(t *testing.T, p VendorProfile, snapshot []VendorObservation) {
	t.Helper()
	reg := &recordingRegistry{}
	if err := DeclareVendorObservations(reg, semdriver.NodeRef{}, "device", p, func() []VendorObservation { return snapshot }); err != nil {
		t.Fatal(err)
	}
	if err := reg.spec.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := reg.method(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Profile      string
		Messages     []VendorMessage
		Observations []VendorObservation
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Profile != p.Name || len(result.Messages) != len(p.Messages) || len(result.Observations) != len(snapshot) {
		t.Fatalf("unexpected namespace result %s", raw)
	}
	for i, observation := range result.Observations {
		if observation.Name != snapshot[i].Name || observation.Level != snapshot[i].Level || !bytes.Equal(observation.Raw, snapshot[i].Raw) {
			t.Fatalf("namespace observation = %+v, want %+v", observation, snapshot[i])
		}
	}
}

func TestEbusVendorWolfFlowBindingUsesDecodedValue(t *testing.T) {
	observation := VendorObservation{
		Command: VendorCommand{0x50, 0x22},
		Raw:     []byte{0, 0},
		Value:   wolfcat.Field{Name: "temp_vorlauf_ist", Value: 0.5},
	}
	called := false
	if err := PublishVendorBinding(observation, true, func(id semreg.DefinitionID, kelvin float64) error {
		called = true
		if id != "thermal.measurement.heat_generator_flow_temperature" || kelvin != 273.65 {
			t.Fatalf("binding = %s %v", id, kelvin)
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("binding called %v, err %v", called, err)
	}
}
