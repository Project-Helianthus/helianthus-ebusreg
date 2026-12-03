package native

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	wolfcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/wolf"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func TestEbusVendorWolf(t *testing.T) {
	p := requireVendor(t, "0x19", "wolf")
	if caseID := os.Getenv("MANIFEST_CASE"); caseID != "" {
		checkWolfComparison(t, p, caseID)
		return
	}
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

// QQ06ROW {"id":"wolf-flow-native","signature":{"family":"ebus","inverse":"none","selector_fields":["command","register","direction"]}}
// QQ06ROW {"id":"wolf-0507-raw-only","signature":{"family":"ebus","inverse":"none","selector_fields":["command","direction"]}}
func checkWolfComparison(t *testing.T, profile VendorProfile, caseID string) {
	t.Helper()
	if caseID == "wolf-0507-raw-only" {
		checkWolfRawSetpoint(t, profile, caseID)
		return
	}
	if caseID != "wolf-flow-native" && caseID != "wolf-flow-resolved-subject" && caseID != "wolf-flow-unresolved-subject" {
		t.Fatalf("unknown Wolf case %q", caseID)
	}
	command := VendorCommand{0x50, 0x22}
	register := []byte{0x28, 0x0d, 0}
	params := map[string]any{"source": 0x31, "id": register}
	requireVendorRequest(t, profile, command, false, params, register)
	raw := []byte{0xf4, 1}
	flow, err := profile.RetainReply(command, vendorFrame(command, raw), params)
	if err != nil {
		t.Fatal(err)
	}
	field, ok := flow.Value.(wolfcat.Field)
	if !ok || field.Name != "temp_vorlauf_ist" {
		t.Fatalf("flow field = %#v", flow.Value)
	}
	celsius, ok := field.Value.(float64)
	if !ok {
		t.Fatalf("flow value = %#v", field.Value)
	}
	qualifiers := "register=" + hex.EncodeToString(register)
	native := map[string]string{"value_celsius": strconv.FormatFloat(celsius, 'f', 1, 64), "raw": hex.EncodeToString(flow.Raw)}
	if caseID == "wolf-flow-native" {
		reportSpecificationWitness(t, caseID, raw, qualifiers, "", native)
		return
	}
	checkWolfFlowBinding(t, caseID, flow, raw, qualifiers, native)
}

func checkWolfFlowBinding(t *testing.T, caseID string, flow VendorObservation, raw []byte, qualifiers string, native map[string]string) {
	t.Helper()
	resolved := caseID == "wolf-flow-resolved-subject"
	calls := 0
	err := PublishVendorBinding(flow, resolved, func(id semreg.DefinitionID, kelvin float64) error {
		calls++
		return recordWolfFlowBinding(native, id, kelvin)
	})
	if err != nil {
		t.Fatal(err)
	}
	if resolved {
		if calls != 1 {
			t.Fatalf("resolved subject triggered %d bindings, want one", calls)
		}
		reportSpecificationWitness(t, caseID, raw, qualifiers, "subject-resolved", native)
		return
	}
	reportSpecificationWitness(t, caseID, raw, qualifiers, "subject-unresolved", map[string]string{"binding_count": strconv.Itoa(calls)})
}

func recordWolfFlowBinding(fields map[string]string, id semreg.DefinitionID, kelvin float64) error {
	for _, definition := range thermal.Metadata().Fields {
		if definition.Ref.ID != id {
			continue
		}
		// The thermal field dimension identifies the subject category.
		kind, ok := strings.CutPrefix(string(definition.Dimension.ID), "thermal.dimension.")
		if !ok || kind == "" {
			return fmt.Errorf("thermal field %q has no thermal subject dimension", id)
		}
		fields["binding.key"] = string(id)
		fields["binding.subject_kind"] = strings.ReplaceAll(kind, "_", "-")
		fields["binding.value"] = strconv.FormatFloat(kelvin, 'f', -1, 64)
		return nil
	}
	return fmt.Errorf("thermal field %q has no definition metadata", id)
}

func TestWolfFlowWitnessUsesPublishedDefinition(t *testing.T) {
	for _, tc := range []struct {
		id   semreg.DefinitionID
		kind string
	}{
		{"thermal.measurement.heat_generator_flow_temperature", "heat-generator"},
		{"thermal.measurement.circuit_flow_temperature", "circuit"},
		{"thermal.measurement.unknown", ""},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			fields := make(map[string]string)
			err := recordWolfFlowBinding(fields, tc.id, 323.15)
			if tc.kind == "" {
				if err == nil || len(fields) != 0 {
					t.Fatalf("unknown definition produced witness %v, error %v", fields, err)
				}
				return
			}
			if err != nil || fields["binding.subject_kind"] != tc.kind {
				t.Fatalf("subject kind = %q, want %q, error %v", fields["binding.subject_kind"], tc.kind, err)
			}
		})
	}
}

func checkWolfRawSetpoint(t *testing.T, profile VendorProfile, caseID string) {
	t.Helper()
	raw := []byte{0xaa, 42}
	got, found, err := profile.Observe(vendorFrame(VendorCommand{0x05, 0x07}, raw))
	if err != nil || !found {
		t.Fatalf("raw setpoint: %v, found %t", err, found)
	}
	message, ok := got.Value.(wolfcat.Message)
	if !ok || len(message.Fields) < 2 || message.Fields[1].Name != "boiler_setpoint_raw" {
		t.Fatalf("setpoint field missing in %#v", got.Value)
	}
	setpoint := message.Fields[1]
	setpointByte, ok := setpoint.Value.(byte)
	if !ok {
		t.Fatalf("setpoint value = %#v, want raw byte", setpoint.Value)
	}
	calls := 0
	if err := PublishVendorBinding(got, true, func(semreg.DefinitionID, float64) error {
		calls++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reportSpecificationWitness(t, caseID, raw, "", "", map[string]string{
		"raw": hex.EncodeToString(got.Raw), "raw_setpoint": strconv.Itoa(int(setpointByte)),
		"unit": setpoint.Unit, "binding_count": strconv.Itoa(calls),
	})
}

func TestEbusVendorWolfFlowRequiresExactRegister(t *testing.T) {
	profile := requireVendor(t, "0x19", "wolf")
	command := VendorCommand{0x50, 0x22}
	register := []byte{0x28, 0x0d, 0}
	reply := vendorFrame(command, []byte{0xf4, 1})
	for _, axis := range []struct {
		name   string
		offset int
	}{{"id-low", 0}, {"id-high", 1}, {"parameter-index", 2}} {
		t.Run(axis.name, func(t *testing.T) {
			changed := bytes.Clone(register)
			changed[axis.offset] = 0xff
			params := map[string]any{"source": 0x31, "id": changed}
			if _, err := profile.Request(command, false, params); err == nil {
				t.Fatalf("sent request for unlisted register %x", changed)
			}
			if _, err := profile.RetainReply(command, reply, params); err == nil {
				t.Fatalf("decoded reply for unlisted register %x", changed)
			}
		})
	}
	for _, other := range []VendorCommand{{0x51, 0x22}, {0x50, 0x23}} {
		params := map[string]any{"source": 0x31, "id": register}
		if _, err := profile.RetainReply(command, vendorFrame(other, reply.Data), params); err == nil {
			t.Fatalf("decoded reply to a different command %+v", other)
		}
	}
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
