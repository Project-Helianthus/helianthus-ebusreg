package output

import (
	"context"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestVaillantZoneViewsDeriveRadioStateOnlyForMissingZoneValues(t *testing.T) {
	zoneAssignment := uint8(2)
	radioTemp := 20.5
	radioHumidity := 44.0
	ownTemp := 22.0
	ownHumidity := 51.0
	ownMapping := uint16(0)
	wantMapping := uint16(zoneAssignment) + 1
	views := []NativeZoneView{
		{Instance: 0x00, Snapshot: &NativeZoneSnapshot{Instance: 0x00, Present: true, CurrentTempC: &ownTemp, HumidityPct: &ownHumidity, ConfigurationRoomTemperatureZoneMappingRaw: &ownMapping}},
		{Instance: 0x01, Snapshot: &NativeZoneSnapshot{Instance: 0x01, Present: true, Name: "Upstairs", AllowedModes: []string{"auto"}}, RadioRoomTempC: &radioTemp, RadioRoomHumidityPct: &radioHumidity, InferredRoomMappingRaw: &wantMapping},
	}

	zone := ZoneFromView(views[1])
	if zone.ID != "zone-2" || zone.Name != "Upstairs" {
		t.Fatalf("zone identity = %q/%q; want zone-2/Upstairs", zone.ID, zone.Name)
	}
	if zone.State.CurrentTempC == nil || *zone.State.CurrentTempC != 20.5 || zone.State.CurrentHumidityPct == nil || *zone.State.CurrentHumidityPct != radioHumidity {
		t.Fatalf("zone state = %#v; want radio room fallback", zone.State)
	}
	wantRoomMapping := decodeRoomTemperatureZoneMapping(&wantMapping)
	if zone.Config.RoomTemperatureZoneMapping == nil || wantRoomMapping == nil || *zone.Config.RoomTemperatureZoneMapping != *wantRoomMapping {
		t.Fatalf("room mapping = %v; want %v", zone.Config.RoomTemperatureZoneMapping, wantRoomMapping)
	}
	associated := uint16(ResolveAssociatedCircuitInstance(&wantMapping, 0x01))
	wantAssociated := decodeAssociatedCircuit(&associated)
	if zone.Config.AssociatedCircuit == nil || wantAssociated == nil || *zone.Config.AssociatedCircuit != *wantAssociated {
		t.Fatalf("associated circuit = %v; want %v", zone.Config.AssociatedCircuit, wantAssociated)
	}

	own := ZoneFromView(views[0])
	if own.Name != "Zone 1" || own.State.CurrentTempC == nil || *own.State.CurrentTempC != 22.0 {
		t.Fatalf("zone with its own values = %#v", own)
	}

	t.Run("registered field contracts", testRegisteredQueryViewMatchesLegacyFieldContracts)
	t.Run("registered native values", testRegisteredQueryViewPreservesNativeValues)
	t.Run("unsupported types", testQueryViewRejectsUnsupportedTypes)
}

type registeredQueryView struct {
	semdriver.NativeRegistry
	spec    semdriver.ViewSpec
	readers map[semdriver.MemberID]semdriver.NativeReader
}

func (r *registeredQueryView) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "fixture-bridge", ID: "fixture-node"}
}

func (r *registeredQueryView) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	if node != r.Root() || spec.Scope != "ebusreg" || spec.Mode != "retained" ||
		spec.Schema != semdriver.SchemaRef("ebusreg."+string(spec.Local)) || r.readers[spec.Local] != nil {
		return fmt.Errorf("invalid retained registration for %s on %+v: %+v", spec.Local, node, spec)
	}
	r.readers[spec.Local] = read
	return nil
}

func (r *registeredQueryView) View(spec semdriver.ViewSpec) error {
	r.spec = spec
	return nil
}

func registerTestQueryView(t *testing.T, source ViewSource) *registeredQueryView {
	t.Helper()
	registry := &registeredQueryView{readers: make(map[semdriver.MemberID]semdriver.NativeReader)}
	if err := RegisterQueryView(registry, "fixture-instance", source); err != nil {
		t.Fatal(err)
	}
	return registry
}

func testRegisteredQueryViewMatchesLegacyFieldContracts(t *testing.T) {
	fixture := readFixture[struct {
		Response struct {
			Schema struct {
				Types []struct {
					Name   string
					Fields []schemaField
				}
			} `json:"__schema"`
		}
	}](t, "query_schema_introspection.golden.json")
	legacy := make(map[string][]schemaField)
	for _, record := range fixture.Response.Schema.Types {
		legacy[record.Name] = record.Fields
	}
	addEnergyDirectionSchema(legacy)
	roots := frozenRootTools()
	for name := range roots {
		if isBusDescriptorRecord(name) || name == "devices" || name == "device" {
			delete(roots, name)
		}
	}
	expected := reachableGraphQLFields(t, legacy, roots)
	for _, record := range resourceJoinRecords {
		expected[record+".resource_id"] = true
	}
	units := make(map[string]string)
	for _, field := range viewAttributes {
		units[field.Key.Local] = field.Unit
	}
	registry := registerTestQueryView(t, queryViewValues{})
	if registry.spec.Root != "ebusreg_query" || len(registry.spec.Records) != 40 {
		t.Fatalf("registered root %q and %d records, want ebusreg_query and 40 records", registry.spec.Root, len(registry.spec.Records))
	}
	seenRecords := make(map[string]bool)
	for _, record := range registry.spec.Records {
		localRecord, qualified := strings.CutPrefix(record.Name, "ebusreg_")
		_, collides := legacy[record.Name]
		if !qualified || (legacy[localRecord] == nil && !strings.HasPrefix(localRecord, "legacy_")) || collides || seenRecords[record.Name] {
			t.Fatalf("duplicate, unqualified or unknown record %q", record.Name)
		}
		seenRecords[record.Name] = true
		for _, field := range record.Fields {
			local := localRecord + "." + field.Name
			if strings.HasPrefix(localRecord, "legacy_") || local == "query.legacy_controller" {
				continue // The old schema has no older controller.
			}
			if !expected[local] {
				t.Fatalf("unexpected or duplicate field %s", local)
			}
			delete(expected, local)
			var legacyType *schemaTypeRef
			for _, candidate := range legacy[localRecord] {
				if candidate.Name == field.Name {
					legacyType = candidate.Type
					break
				}
			}
			want := semdriver.ViewType{Name: "String", Nullable: true}
			if !isResourceJoinField(local) {
				want = legacyQueryViewShape(local, legacyType, legacy)
			}
			key := semdriver.MemberKey{Namespace: "ebusreg", Instance: "fixture-instance", Node: "fixture-node", Local: semdriver.MemberID(local)}
			if field.Type != want || field.Member != key || field.Unit != units[local] || registry.readers[key.Local] == nil ||
				len(field.Inputs) != 0 || field.Project != nil {
				t.Errorf("%s = %+v, want type %+v, member %+v and unit %q", local, field, want, key, units[local])
			}
		}
	}
	if len(expected) != 0 || len(registry.readers) != 291 {
		t.Fatalf("missing fields %v, registered %d readers, want 291", expected, len(registry.readers))
	}
	t.Logf("checked all %d registered records and %d fields, %d of them against the legacy schema", len(seenRecords), len(registry.readers), len(registry.readers)-len(resourceJoinRecords)-legacyControllerMembers)
}

// addEnergyDirectionSchema adds the energy directions, which the old schema
// does not have, in the form of a schema record.
func addEnergyDirectionSchema(legacy map[string][]schemaField) {
	nullable := func(name string) *schemaTypeRef { return &schemaTypeRef{Name: name} }
	required := func(name string) *schemaTypeRef { return &schemaTypeRef{OfType: nullable(name)} }
	list := &schemaTypeRef{OfType: &schemaTypeRef{OfType: nullable("energy_direction")}}
	legacy["energy_totals"] = append(slices.Clone(legacy["energy_totals"]),
		schemaField{Name: "register_directions", Type: list}, schemaField{Name: "catalogue_directions", Type: list})
	for _, name := range []string{"name", "family", "variant", "field", "direction", "period", "source", "usage", "freshness", "level", "label", "observed_at"} {
		legacy["energy_direction"] = append(legacy["energy_direction"], schemaField{Name: name, Type: required("String")})
	}
	legacy["energy_direction"] = append(legacy["energy_direction"],
		schemaField{Name: "value_kwh", Type: nullable("Float")},
		schemaField{Name: "raw", Type: nullable("String")},
		schemaField{Name: "scope_year", Type: required("Int")},
		schemaField{Name: "scope_month", Type: required("Int")})
}

// legacyControllerMembers counts the members of the older controller.
const legacyControllerMembers = 21

func legacyQueryViewShape(local string, ref *schemaTypeRef, legacy map[string][]schemaField) semdriver.ViewType {
	name := ref.named()
	wrappers := 0
	for ref.Name == "" {
		wrappers++
		ref = ref.OfType
	}
	// Retained slices are nullable even where the legacy resolver supplies an empty list.
	shape := semdriver.ViewType{Name: name, List: wrappers >= 2, Nullable: wrappers != 1}
	if legacy[name] != nil {
		shape.Name, shape.Record = "ebusreg_"+name, true
	}
	switch name {
	case "managing_device_role", "fm5_semantic_degraded_reason", "fm5_semantic_mode", "vaillant_regulator_capability":
		shape.Name = "String"
	}
	// These retained value fields keep their zero values when the legacy field is nullable.
	switch local {
	case "query.fm5_interpretation", "fm5_interpretation.degraded_reason",
		"zone_state.hvac_action", "zone_state.zone_special_function_mode",
		"zone_config.circuit_type", "zone_config.operating_mode", "zone_config.preset", "zone_config.quick_veto_expiry",
		"zone_config.zone_holiday_start_clock_time", "zone_config.zone_holiday_end_clock_time",
		"zone_config.zone_holiday_start_date", "zone_config.zone_holiday_end_date",
		"dhw_state.dhw_special_function_mode", "dhw_config.dhw_operating_mode", "dhw_config.preset",
		"dhw_config.dhw_holiday_start_date", "dhw_config.dhw_holiday_end_date",
		"circuit_state.circuit_state", "circuit_config.circuit_room_temperature_influence_mode",
		"radio_device.device_model", "system_config_bound.profile", "system_config_bound.reason":
		shape.Nullable = false
	}
	return shape
}

type queryViewValues struct {
	ViewSource
	zones      []Zone
	adapter    *AdapterHardwareInfo
	boiler     *BoilerStatus
	controller *LegacyPlaneRecord
}

func (v queryViewValues) Zones() []Zone                             { return v.zones }
func (v queryViewValues) LegacyController() *LegacyPlaneRecord      { return v.controller }
func (v queryViewValues) AdapterHardwareInfo() *AdapterHardwareInfo { return v.adapter }
func (v queryViewValues) BoilerStatus() *BoilerStatus               { return v.boiler }
func (v queryViewValues) FunctionModuleSemanticMode() FunctionModuleSemanticMode {
	return FunctionModuleSemanticModeGPIOOnly
}

func testRegisteredQueryViewPreservesNativeValues(t *testing.T) {
	stamp := time.Date(2041, time.February, 3, 4, 5, 6, 123456789, time.FixedZone("fixture", 3600))
	maxCount := uint32(math.MaxUint32)
	if strconv.IntSize == 32 {
		maxCount = math.MaxInt32
	}
	count := int(maxCount)
	resetCode := byte(0)
	temperature := 12.125
	resource := "resource-a"
	registry := registerTestQueryView(t, queryViewValues{
		zones: []Zone{{ID: "zone-a", Config: ZoneConfig{AllowedModes: []string{}}, ResourceID: &resource}},
		adapter: &AdapterHardwareInfo{Features: 255, ResetCauseCode: &resetCode, LastIdentityQuery: &stamp,
			TemperatureC: &temperature, JumperFlags: []string{"auto", "heat"}},
		boiler: &BoilerStatus{Diagnostics: BoilerDiagnostics{CentralHeatingStarts: &count}},
	})
	wants := map[semdriver.MemberID]string{
		"zone.resource_id": `"resource-a"`, "boiler_status.resource_id": `null`,
		"zone.id": `"zone-a"`, "zone_config.allowed_modes": `[]`, "zone_config.source_label": `null`,
		"zone_config.quick_veto": `false`, "zone_state.hvac_action": `""`,
		"adapter_hardware_info.features": `255`, "adapter_hardware_info.reset_cause_code": `0`,
		"adapter_hardware_info.last_identity_query": `"2041-02-03T04:05:06.123456789+01:00"`,
		"adapter_hardware_info.temperature_c":       `12.125`, "adapter_hardware_info.jumper_flags": `["auto","heat"]`,
		"boiler_diagnostics.central_heating_start_count": strconv.FormatUint(uint64(maxCount), 10),
		"query.fm5_semantic_mode":                        `"GPIO_ONLY"`,
	}
	for key, want := range wants {
		if got, err := registry.readers[key](context.Background()); err != nil || string(got) != want {
			t.Errorf("%s = %s, %v, want %s", key, got, err, want)
		}
	}
	value := 42.5
	registry = registerTestQueryView(t, queryViewValues{controller: &LegacyPlaneRecord{Planes: []LegacyPlane{{Name: "heating", Reads: []LegacyRead{{
		Method: "get_status", Raw: []byte{0x80, 0x2a}, RawHex: "802a", Sent: true,
		Fields: []LegacyField{{Name: "circuit_temperature", RawHex: "802a", Value: &value, Valid: true, Grade: "Hypothesis", CircuitRoles: []string{"dhw-circuit: tank"}}},
	}}}}}})
	want := `{"operations":null,"planes":[{"name":"heating","reads":[{"fields":[{"circuit_roles":["dhw-circuit: tank"],"grade":"Hypothesis","name":"circuit_temperature","raw_hex":"802a","unit":"","valid":true,"value":42.5}],"method":"get_status","raw_hex":"802a","sent":true,"unresolved":""}]}]}`
	if got, err := registry.readers["query.legacy_controller"](context.Background()); err != nil || string(got) != want {
		t.Fatalf("older controller = %s, %v", got, err)
	}
	registry = registerTestQueryView(t, queryViewValues{})
	if got, err := registry.readers["query.legacy_controller"](context.Background()); err != nil || string(got) != `null` {
		t.Fatalf("absent older controller = %s, %v, want null", got, err)
	}
	if got, err := registry.readers["query.zones"](context.Background()); err != nil || string(got) != `null` {
		t.Fatalf("nil zone list = %s, %v, want null", got, err)
	}
}

func testQueryViewRejectsUnsupportedTypes(t *testing.T) {
	type otherString string
	var index queryViewIndex
	for _, value := range []any{
		otherString(""), uint64(0), complex128(0), struct{}{}, map[string]string{}, new([]byte), [][]byte{},
		[][]string{}, []*string{}, new(*string), new([]string), [1][]string{},
	} {
		field := reflect.TypeOf(value)
		if _, _, err := index.viewType(field); err == nil {
			t.Errorf("accepted unsupported view type %s", field)
		}
	}
}
