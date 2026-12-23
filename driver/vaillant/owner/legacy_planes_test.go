package owner

import (
	"context"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

const legacyTestSerial = "00-00-00-0000000001-0000-000000-N0"

// legacyWire is a simulated controller: it answers the operations it holds a
// reply for and fails every other request.
type legacyWire struct {
	replies map[byte][]byte
	frames  []protocol.Frame
}

func (w *legacyWire) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	w.frames = append(w.frames, frame)
	key := frame.Secondary
	if frame.Secondary == 0x04 && len(frame.Data) == 1 {
		key = frame.Data[0]
	}
	reply, found := w.replies[key]
	if !found {
		return nil, errors.New("no reply")
	}
	return &protocol.Frame{Data: append([]byte(nil), reply...)}, nil
}

func newLegacyWire() *legacyWire {
	return &legacyWire{replies: map[byte][]byte{0x0D: {0x04}, 0x09: {0x00, 0x01, 0x00, 0x02, 0x03}}}
}

func legacyControllerEntry() registry.DeviceInfo {
	return registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CONTROLLER", HardwareVersion: "7602"}
}

func legacyPoller(wire *legacyWire, devices ...registry.DeviceInfo) *vaillantSemanticPoller {
	return &vaillantSemanticPoller{
		source:      adapterSource,
		sendFrameFn: wire.send,
		reg:         newTestRegistry(devices...),
		publication: newVaillantSemanticPublication(newRetainedSemanticState(), nil, nil),
	}
}

func legacyRefresh(p *vaillantSemanticPoller) *output.LegacyPlaneRecord {
	p.refreshLegacyController(context.Background())
	return publicationOwner(p).state.LegacyController()
}

func TestVaillantLegacyControllerStatusAndParameters(t *testing.T) {
	wire := newLegacyWire()
	record := legacyRefresh(legacyPoller(wire, legacyControllerEntry()))
	if len(wire.frames) != 2 {
		t.Fatalf("frames = %+v", wire.frames)
	}
	for i, operation := range []byte{0x0D, 0x09} {
		frame := wire.frames[i]
		if frame.Primary != 0xB5 || frame.Secondary != 0x04 || frame.Target != 0x15 || frame.Source != adapterSource || !reflect.DeepEqual(frame.Data, []byte{operation}) {
			t.Fatalf("frame %d = %+v", i, frame)
		}
	}
	if record == nil || len(record.Planes) != 2 || record.Planes[0].Name != "heating" || record.Planes[1].Name != "dhw" {
		t.Fatalf("record = %+v", record)
	}
	heatingStatus := legacyRead(*record, "heating", "get_status")
	if heatingStatus.RawHex != "04" || !reflect.DeepEqual(heatingStatus.Raw, []byte{0x04}) || !heatingStatus.Sent {
		t.Fatalf("status = %+v", heatingStatus)
	}
	assertLegacyField(t, heatingStatus.Fields, "status", 4, "04", "Hypothesis")
	parameters := legacyRead(*record, "heating", "get_parameters").Fields
	assertLegacyField(t, parameters, "room_temp", 1, "0001", "Hypothesis")
	assertLegacyField(t, parameters, "target_temp", 2, "0002", "Hypothesis")
	assertLegacyField(t, parameters, "mode", 3, "03", "Hypothesis")
	hotWater := legacyRead(*record, "dhw", "get_parameters").Fields
	assertLegacyField(t, hotWater, "dhw_temp", 1, "0001", "Unknown")
	assertLegacyField(t, hotWater, "target_temp", 2, "0002", "Unknown")
	assertLegacyField(t, hotWater, "mode", 3, "03", "Unknown")
	assertLegacyField(t, legacyRead(*record, "dhw", "get_status").Fields, "status", 4, "04", "Unknown")
	want := []output.LegacyOperation{
		{Namespace: "ebusreg", Plane: "heating", Name: "set_target_temp", Unresolved: "unresolved"},
		{Namespace: "ebusreg", Plane: "dhw", Name: "set_target_temp", Unresolved: "unresolved"},
	}
	if !reflect.DeepEqual(record.Operations, want) {
		t.Fatalf("operations = %+v", record.Operations)
	}
	for _, name := range []string{"holiday", "program_blocks", "opaque_programming", "legacy_timer"} {
		if !legacyCataloguePresent(record.Catalogues, name) {
			t.Fatalf("catalogue %s missing from %v", name, record.Catalogues)
		}
	}
}

func TestVaillantLegacyControllerCandidateLayouts(t *testing.T) {
	wire := newLegacyWire()
	wire.replies[0x0D] = []byte{40, 1, 0x80, 0x2A, 55}
	wire.replies[0x09] = []byte{21, 17, 0x78, 0x00, 0x85, 18, 10, 20, 75, 2, 3}
	record := legacyRefresh(legacyPoller(wire, legacyControllerEntry()))
	if record == nil || len(record.Planes) != 2 {
		t.Fatalf("record = %+v", record)
	}
	demand := legacyRead(*record, "heating", "get_status").Fields
	assertLegacyField(t, demand, "desired_flow_temp", 40, "28", "Hypothesis")
	assertLegacyField(t, demand, "circuit_temperature", 42.5, "802a", "Hypothesis")
	assertLegacyField(t, demand, "desired_temperature", 55, "37", "Hypothesis")
	assertLegacyRoles(t, demand, "desired_flow_temp", nil)
	assertLegacyRoles(t, demand, "circuit_temperature", []string{"burner-circuit: common-sensor", "mixer-circuit: flow", "dhw-circuit: tank"})
	assertLegacyRoles(t, demand, "desired_temperature", []string{"burner-circuit: desired-common-sensor", "mixer-circuit: desired-flow", "dhw-circuit: desired-tank"})
	hotWater := legacyRead(*record, "dhw", "get_status").Fields
	assertLegacyField(t, hotWater, "dhw_request", 1, "01", "Hypothesis")
	assertLegacyRoles(t, hotWater, "dhw_request", []string{"dhw-circuit: dhw-request"})
	if len(hotWater) != 1 {
		t.Fatalf("hot water status = %+v", hotWater)
	}
	configuration := legacyRead(*record, "heating", "get_parameters").Fields
	for _, want := range []struct {
		name  string
		value float64
		raw   string
		unit  string
	}{
		{"desired_day_temp", 21, "15", "°C"},
		{"desired_night_temp", 17, "11", "°C"},
		{"heating_curve", 1.2, "7800", ""},
		{"heat_sink_type", 5, "85", ""},
		{"circuit_config", 1, "85", ""},
		{"outside_temp_cutoff", 18, "12", "°C"},
		{"pump_disable_time", 10, "0a", "min"},
		{"min_flow_temp", 20, "14", "°C"},
		{"max_flow_temp", 75, "4b", "°C"},
		{"preheating_time", 2, "02", "h"},
		{"preheating_time_2", 15, "03", "min"},
	} {
		assertLegacyField(t, configuration, want.name, want.value, want.raw, "Hypothesis")
		if unit := legacyFieldNamed(t, configuration, want.name).Unit; unit != want.unit {
			t.Fatalf("%s unit = %q", want.name, unit)
		}
	}
	parameters := legacyRead(*record, "dhw", "get_parameters")
	if len(parameters.Fields) != 0 || parameters.Unresolved != legacyUnresolvedBody || len(parameters.Raw) != 11 {
		t.Fatalf("hot water parameters = %+v", parameters)
	}
}

func TestVaillantLegacyControllerAdmissionFromReplies(t *testing.T) {
	unknown := newLegacyWire()
	unknown.replies = map[byte][]byte{0x0D: {1, 2, 3}}
	record := legacyRefresh(legacyPoller(unknown, legacyControllerEntry()))
	if record == nil || len(record.Planes) != 1 || record.Planes[0].Name != "heating" || len(record.Operations) != 1 {
		t.Fatalf("an undocumented reply admitted hot water or lost heating: %+v", record)
	}
	status := legacyRead(*record, "heating", "get_status")
	if status.RawHex != "010203" || status.Unresolved != legacyUnresolvedBody || len(status.Fields) != 0 {
		t.Fatalf("status = %+v", status)
	}
	if missing := legacyRead(*record, "heating", "get_parameters"); missing.Sent || missing.Unresolved != legacyUnresolvedBody || len(missing.Raw) != 0 {
		t.Fatalf("unanswered parameters = %+v", missing)
	}

	main := newLegacyWire()
	main.replies = map[byte][]byte{0x09: make([]byte, 11)}
	record = legacyRefresh(legacyPoller(main, legacyControllerEntry()))
	if record == nil || len(record.Planes) != 1 || record.Planes[0].Name != "heating" {
		t.Fatalf("heating configuration admitted hot water: %+v", record)
	}

	for name, replies := range map[string]map[byte][]byte{"silent": {}, "empty": {0x0D: {}, 0x09: {}}} {
		wire := &legacyWire{replies: replies}
		if record := legacyRefresh(legacyPoller(wire, legacyControllerEntry())); record != nil {
			t.Fatalf("%s controller published %+v", name, record)
		}
		if len(wire.frames) != 2 {
			t.Fatalf("%s controller was sent %d requests", name, len(wire.frames))
		}
	}
}

func TestVaillantLegacyControllerWithExtendedRegistersIsNotRead(t *testing.T) {
	for name, mark := range map[string]func(*vaillantSemanticPoller){
		"root found": func(p *vaillantSemanticPoller) { p.controller = 0x15 },
		"root seen":  func(p *vaillantSemanticPoller) { p.controllerEverDiscovered = true },
	} {
		wire := newLegacyWire()
		poller := legacyPoller(wire, legacyControllerEntry())
		if legacyRefresh(poller) == nil {
			t.Fatal("no record before the root was found")
		}
		wire.frames = nil
		mark(poller)
		if record := legacyRefresh(poller); record != nil || len(wire.frames) != 0 {
			t.Fatalf("%s: record=%+v frames=%+v", name, record, wire.frames)
		}
	}
}

func TestVaillantLegacyControllerDevice(t *testing.T) {
	catalog := productids.Catalog{ByPartNumber: map[string]productids.Record{
		"0000000001": {PartNumber: "0000000001", Role: "Regulator"},
		"0000000002": {PartNumber: "0000000002", Role: "Boiler"},
	}}
	other := legacyControllerEntry()
	other.Address, other.SerialNumber = 0x50, legacyTestSerial
	for _, test := range []struct {
		name    string
		mutate  func(*registry.DeviceInfo, *vaillantSemanticPoller)
		devices []registry.DeviceInfo
		target  byte
	}{
		{name: "controller address", target: 0x15},
		{name: "other manufacturer", mutate: func(d *registry.DeviceInfo, _ *vaillantSemanticPoller) { d.Manufacturer = "Other" }},
		{name: "not identified", mutate: func(d *registry.DeviceInfo, _ *vaillantSemanticPoller) { d.DeviceID = "" }},
		{name: "own source", mutate: func(_ *registry.DeviceInfo, p *vaillantSemanticPoller) { p.source = 0x15 }},
		{name: "own companion", mutate: func(_ *registry.DeviceInfo, p *vaillantSemanticPoller) { p.companion = 0x15 }},
		{name: "boiler address", mutate: func(d *registry.DeviceInfo, _ *vaillantSemanticPoller) { d.Address = 0x08 }},
		{name: "catalogued boiler", mutate: func(d *registry.DeviceInfo, _ *vaillantSemanticPoller) {
			d.SerialNumber = "00-00-00-0000000002-0000-000000-N0"
		}},
		{name: "catalogued controller first", devices: []registry.DeviceInfo{other}, target: 0x50},
	} {
		device := legacyControllerEntry()
		poller := &vaillantSemanticPoller{source: adapterSource, catalog: catalog}
		if test.mutate != nil {
			test.mutate(&device, poller)
		}
		poller.reg = newTestRegistry(append([]registry.DeviceInfo{device}, test.devices...)...)
		identity, found := poller.legacyControllerDevice()
		if found != (test.target != 0) || identity.target != test.target {
			t.Fatalf("%s: identity=%+v found=%v", test.name, identity, found)
		}
	}
}

func TestVaillantLegacyControllerKeepsRepliesOfTheSameDevice(t *testing.T) {
	wire := newLegacyWire()
	poller := legacyPoller(wire, legacyControllerEntry())
	first := legacyRefresh(poller)
	delete(wire.replies, 0x09)
	wire.replies[0x0D] = []byte{0x05}
	partial := legacyRefresh(poller)
	assertLegacyField(t, legacyRead(*partial, "heating", "get_status").Fields, "status", 5, "05", "Hypothesis")
	if !reflect.DeepEqual(legacyRead(*partial, "heating", "get_parameters"), legacyRead(*first, "heating", "get_parameters")) {
		t.Fatalf("partial read lost the parameters: %+v", partial)
	}
	wire.replies = nil
	if silent := legacyRefresh(poller); !reflect.DeepEqual(silent, partial) {
		t.Fatalf("a silent pass changed the record: %+v", silent)
	}

	// Each field of the identity selects another device, whose record starts empty.
	base := legacyIdentity{target: 0x15, busIdentity: busIdentity{manufacturer: "VAILLANT", deviceID: "CONTROLLER", serial: "SERIAL-A"}}
	for field, mutate := range map[string]func(*legacyIdentity){
		"target":       func(i *legacyIdentity) { i.target = 0x50 },
		"manufacturer": func(i *legacyIdentity) { i.manufacturer = "OTHER" },
		"device id":    func(i *legacyIdentity) { i.deviceID = "OTHER" },
		"serial":       func(i *legacyIdentity) { i.serial = "SERIAL-B" },
	} {
		state := newRetainedSemanticState()
		state.retainLegacyController(base, *first)
		changed := base
		mutate(&changed)
		state.retainLegacyController(changed, output.LegacyPlaneRecord{})
		if record := state.LegacyController(); record != nil {
			t.Fatalf("%s: the record of another device was kept: %+v", field, record)
		}
	}
}

func TestVaillantLegacyControllerRecordIsDetached(t *testing.T) {
	poller := legacyPoller(newLegacyWire(), legacyControllerEntry())
	record := legacyRefresh(poller)
	if !reflect.DeepEqual(record.GraphQL(), record.MCP()) || record.Ambiguity != legacyAmbiguity {
		t.Fatal("legacy surfaces diverged")
	}
	record.Planes[0].Reads[0].Raw[0] = 0xEE
	*record.Planes[0].Reads[0].Fields[0].Value = 99
	again := publicationOwner(poller).state.LegacyController()
	assertLegacyField(t, again.Planes[0].Reads[0].Fields, "status", 4, "04", "Hypothesis")
	if again.Planes[0].Reads[0].Raw[0] != 0x04 {
		t.Fatal("the retained record shares its bytes")
	}
}

func TestVaillantLegacyControllerEnergyStatistics(t *testing.T) {
	read := func(hardware string, params map[string]any) (*legacyWire, output.LegacyPlaneRecord, error) {
		wire := newLegacyWire()
		wire.replies[0x16] = []byte{0x02, 0x00}
		device := legacyControllerEntry()
		device.HardwareVersion = hardware
		record, err := fillLegacyPlanes(context.Background(), legacyPoller(wire, device), 0x15, params)
		return wire, record, err
	}
	params := map[string]any{"period": 1, "source": 2, "usage": 3}
	wire, record, err := read("7603", params)
	if err != nil || len(wire.frames) != 3 || wire.frames[2].Secondary != 0x16 || !reflect.DeepEqual(wire.frames[2].Data, []byte{1, 2, 3}) {
		t.Fatalf("frames=%+v err=%v", wire.frames, err)
	}
	assertLegacyField(t, legacyRead(record, "heating", legacyEnergyMethod).Fields, "energy", 2, "0200", "Unknown")
	wire, record, err = read("7603", nil)
	energy := legacyRead(record, "heating", legacyEnergyMethod)
	if err != nil || len(wire.frames) != 2 || energy == nil || energy.Sent || energy.Unresolved != legacyUnresolvedBody {
		t.Fatalf("omitted parameters: frames=%+v read=%+v err=%v", wire.frames, energy, err)
	}
	wire, record, err = read("7603", map[string]any{"period": 1})
	if err == nil || len(wire.frames) != 2 || legacyRead(record, "dhw", "get_parameters") == nil {
		t.Fatalf("partial parameters: frames=%+v err=%v", wire.frames, err)
	}
	for _, hardware := range []string{"7602", "76030"} {
		wire, record, err = read(hardware, params)
		if err != nil || len(wire.frames) != 2 || legacyRead(record, "heating", legacyEnergyMethod) != nil {
			t.Fatalf("hardware %s selected energy statistics: %+v err=%v", hardware, wire.frames, err)
		}
	}
}

func TestVaillantLegacyPlanesIdentity(t *testing.T) {
	candidates, err := catalogvaillant.B504Candidates()
	if err != nil || len(candidates.B504CandidateEntries) == 0 {
		t.Fatal(err)
	}
	heatingKey := candidates.B504CandidateEntries[0].B504CandidateKey
	grade, found, err := gradeHeatingCandidate(heatingKey)
	if err != nil || !found || grade == "" {
		t.Fatalf("heating candidate found=%v grade=%s err=%v", found, grade, err)
	}
	fields := []output.LegacyField{{Name: "flow_temp", Grade: legacyGradeUnknown}, {Name: heatingKey.B504CandidateField, Grade: legacyGradeUnknown}}
	annotated := annotateLegacyFields(fields, heatingKey.B504CandidateField, grade, "degrees Celsius", true)
	if annotated[0].Grade != legacyGradeUnknown || annotated[1].Grade != grade || annotated[1].Unit != "degrees Celsius" {
		t.Fatalf("annotation crossed field names: %+v", annotated)
	}
	if untouched := annotateLegacyFields(fields, heatingKey.B504CandidateField, grade, "degrees Celsius", false); untouched[1].Grade != legacyGradeUnknown {
		t.Fatal("a missing catalogue row annotated a field")
	}
	for _, mutation := range []struct {
		field  string
		mutate func(*catalogvaillant.B504CandidateKey)
	}{
		{"family", func(key *catalogvaillant.B504CandidateKey) { key.B504CandidateFamily = "absent-family" }},
		{"variant", func(key *catalogvaillant.B504CandidateKey) { key.B504CandidateVariant = "absent-variant" }},
		{"primary", func(key *catalogvaillant.B504CandidateKey) { key.B504CandidatePrimary++ }},
		{"secondary", func(key *catalogvaillant.B504CandidateKey) {
			key.B504CandidateSecondary = mutateOptionalOctet(key.B504CandidateSecondary)
		}},
		{"operation", func(key *catalogvaillant.B504CandidateKey) {
			key.B504CandidateOperation = mutateOptionalOctet(key.B504CandidateOperation)
		}},
		{"direction", func(key *catalogvaillant.B504CandidateKey) { key.B504CandidateDirection = "sideways" }},
		{"field", func(key *catalogvaillant.B504CandidateKey) { key.B504CandidateField = "absent-field" }},
	} {
		mutated := cloneJSON(t, heatingKey)
		mutation.mutate(&mutated)
		if _, found, err := gradeHeatingCandidate(mutated); err != nil || found {
			t.Fatalf("%s mutation still matched; dropping %s from equality would keep the original row", mutation.field, mutation.field)
		}
	}
	operatingKey := catalogvaillant.B505Candidates().B505CandidateEntries[0].B505CandidateKey
	if _, found := gradeOperatingCandidate(operatingKey); !found {
		t.Fatal("unmutated operating candidate missed")
	}
	for _, mutation := range []struct {
		field  string
		mutate func(*catalogvaillant.B505CandidateKey)
	}{
		{"family", func(key *catalogvaillant.B505CandidateKey) { key.B505CandidateFamily = "absent-family" }},
		{"variant", func(key *catalogvaillant.B505CandidateKey) { key.B505CandidateVariant = "absent-variant" }},
		{"primary", func(key *catalogvaillant.B505CandidateKey) { key.B505CandidatePrimary++ }},
		{"secondary", func(key *catalogvaillant.B505CandidateKey) {
			key.B505CandidateSecondary = mutateByte(key.B505CandidateSecondary)
		}},
		{"operation", func(key *catalogvaillant.B505CandidateKey) {
			key.B505CandidateOperation = mutateByte(key.B505CandidateOperation)
		}},
		{"direction", func(key *catalogvaillant.B505CandidateKey) {
			key.B505CandidateDirection = mutateString(key.B505CandidateDirection)
		}},
		{"field", func(key *catalogvaillant.B505CandidateKey) { key.B505CandidateField = "absent-field" }},
	} {
		mutated := cloneJSON(t, operatingKey)
		mutation.mutate(&mutated)
		if _, found := gradeOperatingCandidate(mutated); found {
			t.Fatalf("%s mutation still matched; dropping %s from equality would keep the original row", mutation.field, mutation.field)
		}
	}
	assertLegacyRoleMutations(t)
}

func legacyFieldNamed(t *testing.T, fields []output.LegacyField, name string) output.LegacyField {
	t.Helper()
	for _, field := range fields {
		if field.Name == name {
			return field
		}
	}
	t.Fatalf("missing %s in %+v", name, fields)
	return output.LegacyField{}
}

func assertLegacyField(t *testing.T, fields []output.LegacyField, name string, want float64, raw, grade string) {
	t.Helper()
	field := legacyFieldNamed(t, fields, name)
	if field.Value == nil || !field.Valid || *field.Value != want || field.RawHex != raw || hex.EncodeToString(field.Raw) != raw || field.Grade != grade {
		t.Fatalf("%s = %+v", name, field)
	}
}

func assertLegacyRoles(t *testing.T, fields []output.LegacyField, name string, want []string) {
	t.Helper()
	if roles := legacyFieldNamed(t, fields, name).CircuitRoles; !reflect.DeepEqual(roles, want) {
		t.Fatalf("%s roles = %q", name, roles)
	}
}

func legacyRead(record output.LegacyPlaneRecord, planeName, method string) *output.LegacyRead {
	for _, plane := range record.Planes {
		if plane.Name != planeName {
			continue
		}
		for index := range plane.Reads {
			if plane.Reads[index].Method == method {
				return &plane.Reads[index]
			}
		}
	}
	return nil
}

func legacyCataloguePresent(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}
