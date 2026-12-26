package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/types"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-ebusreg/schema"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// recordedDevicesQuery is the result of the old devices query, one device per line in result order, with every
// field of the device type selected, for inventoryFixtureRegistry and inventoryFixtureEnergy.
const recordedDevicesQuery = `{"address":21,"addresses":[21],"device_id":"CTL00","discovery_source":"active_confirmed","display_name":"Thermolink B","energy_totals":{"catalogue_directions":null,"register_directions":null,"electric":{"climate":{"monthly":[0,33],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":30,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[31,32],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]},"dhw":{"monthly":[0,23],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":20,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[21,22],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]}},"gas":{"climate":{"monthly":[0,13],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":10,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[11,12],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]},"dhw":{"monthly":[0,4],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":1,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[2,3],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]}},"solar":{"climate":{"monthly":[0,53],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":50,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[51,52],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]},"dhw":{"monthly":[0,43],"monthly_meta":[{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false},{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true}],"today":40,"today_meta":{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},"yearly":[41,42],"yearly_meta":[{"age_seconds":7.5,"freshness_state":"stale","last_observed_utc":"2041-02-03T04:05:06Z","provenance":"register","stale":true},{"age_seconds":null,"freshness_state":"never_seen","last_observed_utc":null,"provenance":"none","stale":false}]}}},"hardware_version":"0304","mac_address":"02:00:00:00:00:01","manufacturer":"Vaillant","part_number":"0010011541","planes":[{"methods":[{"name":"write_value","primary":181,"read_only":false,"response":{"fields":[]},"secondary":9},{"name":"get_status","primary":7,"read_only":true,"response":{"fields":[{"name":"a","size":1,"type":"DATA1b"},{"name":"b","size":2,"type":"DATA2b"},{"name":"c","size":2,"type":"DATA2c"},{"name":"d","size":4,"type":"EXP"},{"name":"e","size":2,"type":"WORD"},{"name":"f","size":1,"type":"BCD"},{"name":"g","size":0,"type":"BITFIELD"}]},"secondary":4}],"name":"zeta"},{"methods":[],"name":"alpha"}],"product_family":"Thermolink B","product_model":"Thermolink B","projections":[{"edges":[{"from":"Service:/ebus/@CTL00","id":"Observability:Service:/ebus/@CTL00->Service:/ebus/@CTL00/status","to":"Service:/ebus/@CTL00/status"}],"nodes":[{"canonical_path":"Service:/ebus/@CTL00/status","id":"Service:/ebus/@CTL00/status","path":"Observability:/seen/@ebus/CTL00/status"},{"canonical_path":"Service:/ebus/@CTL00","id":"Service:/ebus/@CTL00","path":"Observability:/seen/@ebus/CTL00"}],"plane":"Observability"},{"edges":[],"nodes":[{"canonical_path":"Service:/ebus/@CTL00","id":"Service:/ebus/@CTL00","path":"Debug:/seen/@ebus/CTL00"}],"plane":"Debug"}],"role":"Regulator","serial_number":"00-00-00-0010011541-0000-000001-N0","software_version":"0102","verification_state":"identity_confirmed"}
{"address":4,"addresses":[4],"device_id":"NETX300","discovery_source":"static_seed","display_name":"myVaillant Connect","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"vaillant","part_number":null,"planes":[],"product_family":"myVaillant Connect","product_model":"VR940f","projections":[],"role":null,"serial_number":"","software_version":"","verification_state":"candidate"}
{"address":8,"addresses":[8],"device_id":"BAI00","discovery_source":"active_confirmed","display_name":"atmoCOMPACT VSC 194-C 150 P","energy_totals":null,"hardware_version":"0600","mac_address":"","manufacturer":"Vaillant","part_number":"0010002315","planes":[{"methods":[{"name":"write_value","primary":181,"read_only":false,"response":{"fields":[]},"secondary":9},{"name":"get_status","primary":7,"read_only":true,"response":{"fields":[{"name":"boiler_only","size":2,"type":"WORD"}]},"secondary":4}],"name":"zeta"},{"methods":[],"name":"alpha"}],"product_family":"atmoCOMPACT","product_model":"VSC 194-C 150 P","projections":[{"edges":[{"from":"Service:/ebus/@BAI00","id":"Observability:Service:/ebus/@BAI00->Service:/ebus/@BAI00/status","to":"Service:/ebus/@BAI00/status"}],"nodes":[{"canonical_path":"Service:/ebus/@BAI00/status","id":"Service:/ebus/@BAI00/status","path":"Observability:/seen/@ebus/BAI00/status"},{"canonical_path":"Service:/ebus/@BAI00","id":"Service:/ebus/@BAI00","path":"Observability:/seen/@ebus/BAI00"}],"plane":"Observability"},{"edges":[],"nodes":[{"canonical_path":"Service:/ebus/@BAI00","id":"Service:/ebus/@BAI00","path":"Debug:/seen/@ebus/BAI00"}],"plane":"Debug"}],"role":"Boiler","serial_number":"0000000010002315000000000000","software_version":"0202","verification_state":"identity_confirmed"}
{"address":241,"addresses":[241],"device_id":"","discovery_source":"passive_observed","display_name":null,"energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"","part_number":null,"planes":[],"product_family":null,"product_model":null,"projections":[],"role":null,"serial_number":"","software_version":"","verification_state":"corroborated"}
{"address":38,"addresses":[38],"device_id":"VR_71","discovery_source":"active_confirmed","display_name":"FM5 Control Centre","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":"0020184846","planes":[],"product_family":"FM5 Functional Module","product_model":"VR 71","projections":[],"role":"Control Centre","serial_number":"00-00-00-0020184846-0000-000002-N0","software_version":"","verification_state":"identity_confirmed"}
{"address":118,"addresses":[118],"device_id":"RCV00","discovery_source":"active_confirmed","display_name":"recoVAIR","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":"0010005354","planes":[],"product_family":"recoVAIR","product_model":"VAR 275/3","projections":[],"role":"Ventilation Unit","serial_number":"00-00-00-0010005354-0000-000003-N0","software_version":"","verification_state":"identity_confirmed"}
{"address":37,"addresses":[37],"device_id":"VR_71","discovery_source":"active_confirmed","display_name":"FM5 Control Centre","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":null,"planes":[],"product_family":"FM5 Control Centre","product_model":"VR 71","projections":[],"role":null,"serial_number":"","software_version":"","verification_state":"candidate"}
{"address":53,"addresses":[53],"device_id":"BASV0","discovery_source":"active_confirmed","display_name":"sensoCOMFORT RF","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":null,"planes":[],"product_family":"sensoCOMFORT RF","product_model":"VRC 720f/2","projections":[],"role":null,"serial_number":"","software_version":"","verification_state":"candidate"}
{"address":24,"addresses":[24],"device_id":"BAI01","discovery_source":"active_confirmed","display_name":"ecoTEC plus","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":null,"planes":[],"product_family":"ecoTEC plus","product_model":"VUW","projections":[],"role":null,"serial_number":"","software_version":"","verification_state":"candidate"}
{"address":82,"addresses":[82],"device_id":"XYZ00","discovery_source":"active_confirmed","display_name":null,"energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":"9999999999","planes":[],"product_family":null,"product_model":null,"projections":[],"role":null,"serial_number":"00-00-00-9999999999-0000-000004-N0","software_version":"","verification_state":"identity_confirmed"}
{"address":80,"addresses":[80],"device_id":"BAI02","discovery_source":"active_confirmed","display_name":null,"energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Other","part_number":null,"planes":[],"product_family":null,"product_model":null,"projections":[],"role":null,"serial_number":"00-00-00-0010011541-0000-000005-N0","software_version":"","verification_state":"identity_confirmed"}
{"address":100,"addresses":[100,35,5],"device_id":"PMP00","discovery_source":"static_seed","display_name":"geoTHERM VWS 61/2","energy_totals":null,"hardware_version":"","mac_address":"","manufacturer":"Vaillant","part_number":"0010002778","planes":[],"product_family":"geoTHERM","product_model":"VWS 61/2","projections":[],"role":"Heat Pump","serial_number":"00-00-00-0010002778-0000-000006-N0","software_version":"","verification_state":"candidate"}
`

func TestDeviceQueryMatchesRecordedLegacyResult(t *testing.T) {
	registered := deviceQueryRegistry(t, "devices", inventoryFixtureRegistry(), inventoryFixtureView{energy: inventoryFixtureEnergy()})
	got := readBusQuery[[]json.RawMessage](t, registered, "devices", nil)
	want := strings.Split(strings.TrimSpace(recordedDevicesQuery), "\n")
	if len(got) != len(want) {
		t.Fatalf("devices = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if left, right := canonicalInventoryJSON(t, got[i]), canonicalInventoryJSON(t, []byte(want[i])); !bytes.Equal(left, right) {
			t.Errorf("device %d = %s\nwant %s", i, left, right)
		}
	}
	t.Logf("%d devices equal the recorded result in order, names, values and nulls", len(want))
}

func canonicalInventoryJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return busQueryJSON(value)
}

func TestDeviceQueryFieldsMatchLegacySchema(t *testing.T) {
	left := deviceQueryRegistry(t, "bus-a", registry.NewDeviceRegistry(nil), inventoryFixtureView{})
	right := deviceQueryRegistry(t, "bus-b", registry.NewDeviceRegistry(nil), inventoryFixtureView{})
	legacy := legacyBusQuerySchema(t)
	records := map[string]string{
		"device": "", "field": "", "method": "", "plane": "", "projection": "", "projection_edge": "", "projection_node": "", "response_schema": "",
	}
	checked := 0
	for _, record := range left.view.Records {
		name := strings.TrimPrefix(record.Name, "ebusreg_")
		if _, ok := records[name]; !ok && name != "query" {
			continue
		}
		delete(records, name)
		if name != "query" && len(record.Fields) != len(legacy[name]) {
			t.Errorf("%s has %d fields, want %d", name, len(record.Fields), len(legacy[name]))
		}
		for _, field := range record.Fields {
			if name == "query" && field.Name != "devices" {
				continue
			}
			want, ok := legacy[name][field.Name]
			if !ok {
				t.Fatalf("field %s.%s is not in the old schema", name, field.Name)
			}
			shape, _ := want.Type.viewType(legacy)
			key := semdriver.MemberKey{Namespace: "ebusreg", Instance: left.instance, Node: semdriver.NodeID(left.root.ID), Local: semdriver.MemberID(name + "." + field.Name)}
			if field.Type != shape || field.Member != key || field.Unit != "" || left.members[key] == nil {
				t.Errorf("%s.%s = %+v, want %+v of type %+v", name, field.Name, field, key, shape)
			}
			checkBusQueryArguments(t, field, want.Args)
			checkBusQueryScope(t, key, left, right)
			checked++
		}
	}
	if len(records) != 0 || checked != 39 {
		t.Fatalf("missing records %v after %d fields, want 39", records, checked)
	}
}

func TestDeviceQueryLeavesExistingRootsUnchanged(t *testing.T) {
	before := busQueryRegistry(t, "bus", owner.Config{}, owner.Substrate{})
	after := deviceQueryRegistry(t, "bus", inventoryFixtureRegistry(), inventoryFixtureView{energy: inventoryFixtureEnergy()})
	held := make(map[string][]semdriver.ViewField)
	for _, record := range after.view.Records {
		held[record.Name] = record.Fields
	}
	for _, record := range before.view.Records {
		fields := held[record.Name]
		if record.Name == "ebusreg_query" {
			fields = slices.DeleteFunc(slices.Clone(fields), func(field semdriver.ViewField) bool { return field.Name == "devices" || field.Name == "device" })
		}
		if len(fields) != len(record.Fields) {
			t.Fatalf("%s has %d fields, want %d", record.Name, len(fields), len(record.Fields))
		}
		for i, want := range record.Fields {
			got := fields[i]
			if (got.Project == nil) != (want.Project == nil) {
				t.Errorf("%s.%s changed its projection", record.Name, want.Name)
			}
			got.Project, want.Project = nil, nil
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s field %d = %+v, want %+v", record.Name, i, got, want)
			}
		}
	}
}

func TestDeviceQueryServesDevicesFoundAfterStart(t *testing.T) {
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{inventoryFixtureProvider{}})
	raw := newSimulatedTransport()
	built, registered := startBusQueryInstance(t, owner.Substrate{
		Registry: devices, Transport: raw, Bus: protocol.NewBus(raw, protocol.DefaultBusConfig(), 0),
	}, nil)
	if got := string(readBusQuery[json.RawMessage](t, registered, "devices", nil)); got != "[]" {
		t.Fatalf("empty registry = %s, want an empty list", got)
	}
	devices.RegisterPassiveObserved(registry.DeviceInfo{Address: 0x15}, registry.SlotRoleUnknown, time.Unix(100, 0))
	seen := readBusQuery[[]inventoryDevice](t, registered, "devices", nil)
	if len(seen) != 1 || seen[0].Address != 0x15 || *seen[0].VerificationState != "corroborated" || seen[0].EnergyTotals != nil {
		t.Fatalf("observed device = %s", busQueryJSON(seen))
	}
	state := built.acquired.RetainedView().(interface {
		ApplyBroadcast(router.BroadcastEvent) (*output.EnergyTotals, bool)
	})
	if _, accepted := state.ApplyBroadcast(router.BroadcastEvent{Values: map[string]types.Value{
		"wh": {Valid: true, Value: float32(2500)}, "source": {Valid: true, Value: "gas"}, "usage": {Valid: true, Value: "heating"},
		"period": {Valid: true, Value: "year"}, "year": {Valid: true, Value: uint16(time.Now().Year())},
	}}); !accepted {
		t.Fatal("energy broadcast was not retained")
	}
	devices.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00", SerialNumber: "00-00-00-0010011541-0000-000001-N0"})
	devices.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00"})
	found := readBusQuery[[]map[string]json.RawMessage](t, registered, "devices", nil)
	if len(found) != 2 || string(found[0]["address"]) != "21" || string(found[1]["address"]) != "8" ||
		string(found[0]["discovery_source"]) != `"passive_observed"` || string(found[0]["verification_state"]) != `"identity_confirmed"` ||
		string(found[0]["role"]) != `"Regulator"` || string(found[1]["energy_totals"]) != "null" {
		t.Fatalf("devices after discovery = %s", busQueryJSON(found))
	}
	energy := readBusQuery[map[string]any](t, registered, "energy_totals", nil)
	var repeated map[string]any
	if err := json.Unmarshal(found[0]["energy_totals"], &repeated); err != nil || len(repeated) != 5 {
		t.Fatalf("regulator energy = %s, %v", found[0]["energy_totals"], err)
	}
	dropInventoryEnergyAge(energy)
	dropInventoryEnergyAge(repeated)
	if !reflect.DeepEqual(repeated, energy) {
		t.Fatalf("regulator energy = %v, want the energy root %v", repeated, energy)
	}
	// The energy members keep the query root as their only source although a device repeats the record.
	member := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: "energy_totals.gas"}
	if gas, err := registered.members[member](context.Background()); err != nil || !bytes.Contains(gas, []byte("2.5")) {
		t.Fatalf("gas energy member = %s, %v", gas, err)
	}
	if raw.Writes() != 0 {
		t.Fatalf("device reads wrote %d times to the bus", raw.Writes())
	}
	if report := built.Stop(context.Background()); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop: %+v", report)
	}
	checkInventoryUnavailable(t, registered)
}

// dropInventoryEnergyAge removes the ages, which two consecutive reads take from the clock separately.
func dropInventoryEnergyAge(value any) {
	switch value := value.(type) {
	case map[string]any:
		delete(value, "age_seconds")
		for _, child := range value {
			dropInventoryEnergyAge(child)
		}
	case []any:
		for _, child := range value {
			dropInventoryEnergyAge(child)
		}
	}
}

func checkInventoryUnavailable(t *testing.T, registered *indexedRegistry) {
	t.Helper()
	for _, local := range []semdriver.MemberID{"query.devices", "device.address"} {
		key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: local}
		if raw, err := registered.members[key](context.Background()); raw != nil || err == nil || err.Error() != "no retained record for "+string(local) {
			t.Errorf("%s = %s, %v, want unavailable data", local, raw, err)
		}
	}
}

func TestDeviceQueryReportsUnavailableInventory(t *testing.T) {
	checkInventoryUnavailable(t, deviceQueryRegistry(t, "none", nil, inventoryFixtureView{}))

	registered := deviceQueryRegistry(t, "canceled", inventoryFixtureRegistry(), inventoryFixtureView{})
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: "canceled", Node: semdriver.NodeID(registered.root.ID), Local: "query.devices"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if raw, err := registered.members[key](canceled); raw != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled read = %s, %v", raw, err)
	}

	broken := []registry.Method{
		inventoryFixtureMethod{name: "typeless", response: schema.SchemaSelector{Default: schema.Schema{Fields: []schema.SchemaField{{Name: "x"}}}}},
		inventoryUntemplatedMethod{inventoryFixtureMethod{name: "untemplated"}},
	}
	for _, method := range broken {
		entry := registry.DeviceEntrySnapshot{Planes: []registry.Plane{inventoryFixturePlane{name: "p", methods: []registry.Method{method}}}}
		if planes, err := inventoryPlanes(entry); planes != nil || err == nil || !strings.Contains(err.Error(), method.Name()) {
			t.Errorf("method %s = %+v, %v, want a named error", method.Name(), planes, err)
		}
	}
}

// The old device query served the discovery source and verification state of the requested address.
func TestDeviceQuerySelectsRequestedAddress(t *testing.T) {
	registered := deviceQueryRegistry(t, "device", inventoryFixtureRegistry(), inventoryFixtureView{energy: inventoryFixtureEnergy()})
	listed := readBusQuery[[]map[string]any](t, registered, "devices", nil)
	held := 0
	for address := range 0x100 {
		var want map[string]any
		for _, device := range listed {
			if want == nil && slices.Contains(device["addresses"].([]any), any(float64(address))) {
				want = device
			}
		}
		if want != nil {
			held++
		}
		if address == 0x23 || address == 0x05 {
			if want["discovery_source"] != "static_seed" || want["verification_state"] != "candidate" {
				t.Fatalf("listed device %#x = %v, want the values of its primary address", address, want)
			}
			want["discovery_source"], want["verification_state"] = "passive_observed", "corroborated"
		}
		got := readBusQuery[map[string]any](t, registered, "device", semdriver.ViewInputs{"address": int32(address)})
		if !reflect.DeepEqual(got, want) {
			t.Errorf("device %#x = %v, want %v", address, got, want)
		}
		if address == 0x23 || address == 0x05 {
			want["discovery_source"], want["verification_state"] = "static_seed", "candidate"
		}
	}
	if held != 14 {
		t.Fatalf("%d addresses hold a device, want 14", held)
	}
	for _, field := range registered.view.Records[0].Fields {
		if field.Name != "device" {
			continue
		}
		want, _ := legacyBusQuerySchema(t)["query"]["device"].Type.viewType(legacyBusQuerySchema(t))
		if field.Type != want || !slices.Equal(field.Inputs, []semdriver.ViewInput{{Name: "address", Type: semdriver.ViewInputInt32}}) {
			t.Errorf("device field = %+v, want type %+v and an address input", field, want)
		}
		for _, inputs := range []semdriver.ViewInputs{nil, {"address": -1}, {"address": 0x100}} {
			if raw, err := field.Project([]byte("{}"), inputs); raw != nil || err == nil {
				t.Errorf("inputs %v = %s, %v, want an invalid address", inputs, raw, err)
			}
		}
	}
}

func TestDeviceQueryKeepsLastCompleteInventory(t *testing.T) {
	provider := &inventoryBreakableProvider{broken: true}
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{provider})
	view := &inventoryChangingEnergyView{}
	registered := deviceQueryRegistry(t, "retained", devices, view)
	devices.Register(registry.DeviceInfo{Address: 0x50, Manufacturer: "Other", DeviceID: "FIRST"})
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: "retained", Node: semdriver.NodeID(registered.root.ID), Local: "query.devices"}
	if raw, err := registered.members[key](context.Background()); raw != nil || err == nil || !strings.Contains(err.Error(), "untemplated") {
		t.Fatalf("read without an earlier inventory = %s, %v, want the named method error", raw, err)
	}

	provider.broken = false
	devices.Register(registry.DeviceInfo{Address: 0x50, Manufacturer: "Other", DeviceID: "FIRST"})
	devices.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00", SerialNumber: "00-00-00-0010011541-0000-000001-N0"})
	complete := readBusQuery[[]inventoryDevice](t, registered, "devices", nil)
	if len(complete) != 2 || complete[1].EnergyTotals == nil {
		t.Fatalf("complete inventory = %s", busQueryJSON(complete))
	}

	provider.broken = true
	devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Other", DeviceID: "BROKEN"})
	retained := readBusQuery[[]inventoryDevice](t, registered, "devices", nil)
	if len(retained) != 2 || retained[1].EnergyTotals == nil || retained[1].EnergyTotals.Gas.DHW.Today <= complete[1].EnergyTotals.Gas.DHW.Today {
		t.Fatalf("inventory after a failed read = %s, want the last devices with their present energy", busQueryJSON(retained))
	}
	retained[1].EnergyTotals = complete[1].EnergyTotals
	if !reflect.DeepEqual(retained, complete) {
		t.Fatalf("inventory after a failed read = %s, want %s", busQueryJSON(retained), busQueryJSON(complete))
	}
	if device := readBusQuery[*inventoryDevice](t, registered, "device", semdriver.ViewInputs{"address": 0x50}); device == nil || device.DeviceID != "FIRST" {
		t.Fatalf("selected device after a failed read = %s", busQueryJSON(device))
	}

	provider.broken = false
	devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Other", DeviceID: "BROKEN"})
	if repaired := readBusQuery[[]inventoryDevice](t, registered, "devices", nil); len(repaired) != 3 {
		t.Fatalf("inventory after the repair = %s, want three devices", busQueryJSON(repaired))
	}
}

// inventoryBreakableProvider creates a method without a template while it is broken.
type inventoryBreakableProvider struct{ broken bool }

func (*inventoryBreakableProvider) Name() string                   { return "breakable" }
func (*inventoryBreakableProvider) Match(registry.DeviceInfo) bool { return true }

func (p *inventoryBreakableProvider) CreatePlanes(registry.DeviceInfo) []registry.Plane {
	var method registry.Method = inventoryFixtureMethod{name: "templated"}
	if p.broken {
		method = inventoryUntemplatedMethod{inventoryFixtureMethod{name: "untemplated"}}
	}
	return []registry.Plane{inventoryFixturePlane{name: "p", methods: []registry.Method{method}}}
}

// The old schema was built at start, so it had content to keep even when no query came before a failed rebuild.
func TestDeviceQueryKeepsStartupInventoryBeforeFirstRead(t *testing.T) {
	for _, tt := range []struct {
		name    string
		present string
		seeded  bool
		want    []string
	}{
		{name: "devices present at start", present: "FIRST", want: []string{"FIRST"}},
		{name: "static seeds planted at start", present: "FIRST", seeded: true, want: []string{"FIRST", "NETX3"}},
		{name: "unservable device at start", present: "BROKEN"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			devices := registry.NewDeviceRegistry([]registry.PlaneProvider{&inventoryBrokenDeviceProvider{inventoryBreakableProvider{broken: true}}})
			devices.Register(registry.DeviceInfo{Address: 0x50, Manufacturer: "Other", DeviceID: tt.present})
			raw := newSimulatedTransport()
			_, registered := startBusQueryInstance(t, owner.Substrate{
				Registry: devices, Transport: raw, Bus: protocol.NewBus(raw, protocol.DefaultBusConfig(), 0),
			}, func(factory *Factory, key semdriver.InstanceKey) error {
				planned := factory.planned[key]
				planned.startupScan.enableStaticSeedTable = tt.seeded
				factory.planned[key] = planned
				return nil
			})
			devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Other", DeviceID: "BROKEN"})

			if tt.want == nil {
				key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: "query.devices"}
				if raw, err := registered.members[key](context.Background()); raw != nil || err == nil || !strings.Contains(err.Error(), "untemplated") {
					t.Fatalf("read without a startup inventory = %s, %v, want the named method error", raw, err)
				}
				return
			}
			held := readBusQuery[[]inventoryDevice](t, registered, "devices", nil)
			for _, id := range tt.want {
				if !slices.ContainsFunc(held, func(device inventoryDevice) bool { return device.DeviceID == id }) {
					t.Errorf("first read = %s, want device %s of the startup inventory", busQueryJSON(held), id)
				}
			}
			if slices.ContainsFunc(held, func(device inventoryDevice) bool { return device.DeviceID == "BROKEN" }) {
				t.Errorf("first read = %s, want no part of the failed inventory", busQueryJSON(held))
			}
			if device := readBusQuery[*inventoryDevice](t, registered, "device", semdriver.ViewInputs{"address": 0x50}); device == nil || device.DeviceID != "FIRST" {
				t.Errorf("selected device = %s, want the startup device", busQueryJSON(device))
			}
		})
	}
}

// inventoryBrokenDeviceProvider creates planes only for the device named BROKEN.
type inventoryBrokenDeviceProvider struct{ inventoryBreakableProvider }

func (*inventoryBrokenDeviceProvider) Match(info registry.DeviceInfo) bool {
	return info.DeviceID == "BROKEN"
}

func TestDeviceQuerySharesOneRegistrySnapshotPerCapture(t *testing.T) {
	devices := registry.NewDeviceRegistry(nil)
	devices.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Other", DeviceID: "FIRST"})
	generic, registered := deviceQueryCapture(t, devices, inventoryFixtureView{})
	captureOwnedBus(t, generic, registered, func(ctx context.Context) {
		if id := readOwnedCapture[string](t, ctx, registered, "device.device_id", 0); id != "FIRST" {
			t.Fatalf("device id = %s", id)
		}
		devices.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Other", DeviceID: "SECOND"})
		if held := readOwnedCapture[[]inventoryDevice](t, ctx, registered, "query.devices", 0); len(held) != 1 {
			t.Fatalf("capture holds %d devices, want the one it started with", len(held))
		}
	})
	captureOwnedBus(t, generic, registered, func(ctx context.Context) {
		if next := readOwnedCapture[[]inventoryDevice](t, ctx, registered, "query.devices", 0); len(next) != 2 {
			t.Fatalf("next capture holds %d devices, want 2", len(next))
		}
	})
}

func TestDeviceQuerySharesOneEnergyReadPerCapture(t *testing.T) {
	for _, first := range []string{"query.energy_totals", "energy_totals.gas", "query.devices"} {
		t.Run(first, func(t *testing.T) {
			devices := registry.NewDeviceRegistry(nil)
			for address, serial := range map[byte]string{0x15: "00-00-00-0010011541-0000-000001-N0", 0x35: "00-00-00-0010011541-0000-000002-N0"} {
				devices.Register(registry.DeviceInfo{Address: address, Manufacturer: "Vaillant", DeviceID: "CTL00", SerialNumber: serial})
			}
			retained := &inventoryChangingEnergyView{}
			generic, registered := deviceQueryCapture(t, devices, retained)
			check := func(ctx context.Context, today float64) {
				t.Helper()
				readOwnedCapture[json.RawMessage](t, ctx, registered, first, 0)
				root := readOwnedCapture[output.EnergyTotals](t, ctx, registered, "query.energy_totals", 0)
				gas := readOwnedCapture[output.EnergyChannel](t, ctx, registered, "energy_totals.gas", 0)
				if root.Gas.DHW.Today != today || !reflect.DeepEqual(gas, root.Gas) {
					t.Errorf("energy root = %v and gas member = %v, want %v", root.Gas.DHW.Today, gas.DHW.Today, today)
				}
				checkInventoryRegulatorEnergy(t, readOwnedCapture[[]inventoryDevice](t, ctx, registered, "query.devices", 0), root)
			}
			captureOwnedBus(t, generic, registered, func(ctx context.Context) { check(ctx, 1) })
			before := retained.today
			captureOwnedBus(t, generic, registered, func(ctx context.Context) { check(ctx, before+1) })

			// A direct read belongs to no capture; its regulators still share one retained value.
			direct := readOwnedCapture[[]inventoryDevice](t, context.Background(), registered, "query.devices", 0)
			if direct[0].EnergyTotals == nil {
				t.Fatal("direct read has no regulator energy")
			}
			checkInventoryRegulatorEnergy(t, direct, *direct[0].EnergyTotals)
		})
	}
}

func checkInventoryRegulatorEnergy(t *testing.T, devices []inventoryDevice, want output.EnergyTotals) {
	t.Helper()
	if len(devices) != 2 {
		t.Fatalf("devices = %d, want two regulators", len(devices))
	}
	for _, device := range devices {
		if device.EnergyTotals == nil || !reflect.DeepEqual(*device.EnergyTotals, want) {
			t.Errorf("regulator %d energy = %s, want %s", device.Address, busQueryJSON(device.EnergyTotals), busQueryJSON(want))
		}
	}
}

func TestDeviceQueryKeepsAbsentEnergyTotalsNull(t *testing.T) {
	registered := deviceQueryRegistry(t, "absent", nil, inventoryFixtureView{})
	if got := string(readBusQuery[json.RawMessage](t, registered, "energy_totals", nil)); got != "null" {
		t.Fatalf("absent energy totals = %s, want null", got)
	}
}

func deviceQueryCapture(t *testing.T, devices *registry.DeviceRegistry, view output.ViewSource) (*tree.Tree, *ownedCaptureRegistry) {
	t.Helper()
	generic := newOwnedCaptureTree(t)
	if err := generic.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{"held"}); err != nil {
		t.Fatal(err)
	}
	bound, err := generic.Registry.Bind("ebusreg", "held", 1)
	if err != nil {
		t.Fatal(err)
	}
	registered := &ownedCaptureRegistry{InstanceRegistry: bound, readers: make(map[string]semdriver.NativeReader)}
	acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{})
	if err := registerFactoryIndex(registered, "held", acquired, deviceQueryRoots(acquired, devices, view)...); err != nil {
		t.Fatal(err)
	}
	return generic, registered
}

func deviceQueryRoots(acquired *owner.Acquisition, devices *registry.DeviceRegistry, view output.ViewSource) []output.QueryViewRoot {
	bus := busViewSource{acquired: acquired, cadence: acquired.Schedule()["refresh_state"]}
	return append(bus.roots(context.Background()), newDeviceViewSource(devices, view).roots(context.Background())...)
}

func deviceQueryRegistry(t *testing.T, id semdriver.InstanceKey, devices *registry.DeviceRegistry, view output.ViewSource) *indexedRegistry {
	t.Helper()
	registered := newIndexedSession(id).registry.(*indexedRegistry)
	acquired := owner.NewAcquisition(owner.Config{}, owner.Substrate{})
	if err := registerFactoryIndex(registered, id, acquired, deviceQueryRoots(acquired, devices, view)...); err != nil {
		t.Fatal(err)
	}
	return registered
}

type inventoryFixtureView struct {
	output.ViewSource
	energy *output.EnergyTotals
}

func (v inventoryFixtureView) EnergyTotals() *output.EnergyTotals { return v.energy }

// inventoryChangingEnergyView retains a new energy value before every read.
type inventoryChangingEnergyView struct {
	output.ViewSource
	today float64
}

func (v *inventoryChangingEnergyView) EnergyTotals() *output.EnergyTotals {
	v.today++
	totals := inventoryFixtureEnergy()
	totals.Gas.DHW.Today = v.today
	return totals
}

type inventoryUntemplatedMethod struct{ inventoryFixtureMethod }

func (inventoryUntemplatedMethod) Template() registry.FrameTemplate { return nil }

type inventoryFixtureMethod struct {
	name               string
	readOnly           bool
	primary, secondary byte
	response           schema.SchemaSelector
}

func (m inventoryFixtureMethod) Name() string                          { return m.name }
func (m inventoryFixtureMethod) ReadOnly() bool                        { return m.readOnly }
func (m inventoryFixtureMethod) Template() registry.FrameTemplate      { return inventoryFixtureTemplate{m} }
func (m inventoryFixtureMethod) ResponseSchema() schema.SchemaSelector { return m.response }

type inventoryFixtureTemplate struct{ method inventoryFixtureMethod }

func (t inventoryFixtureTemplate) Primary() byte   { return t.method.primary }
func (t inventoryFixtureTemplate) Secondary() byte { return t.method.secondary }

type inventoryFixturePlane struct {
	name    string
	methods []registry.Method
}

func (p inventoryFixturePlane) Name() string               { return p.name }
func (p inventoryFixturePlane) Methods() []registry.Method { return p.methods }

type inventoryFixtureProvider struct{}

func (inventoryFixtureProvider) Name() string { return "fixture" }

func (inventoryFixtureProvider) Match(info registry.DeviceInfo) bool {
	return info.Address == 0x15 || info.Address == 0x08
}

func (inventoryFixtureProvider) CreatePlanes(registry.DeviceInfo) []registry.Plane {
	every := schema.Schema{Fields: []schema.SchemaField{
		{Name: "a", Type: types.DATA1b{}}, {Name: "b", Type: types.DATA2b{}}, {Name: "c", Type: types.DATA2c{}},
		{Name: "d", Type: types.EXP{}}, {Name: "e", Type: types.WORD{}}, {Name: "f", Type: types.BCD{}}, {Name: "g", Type: types.BITFIELD{}},
	}}
	return []registry.Plane{
		inventoryFixturePlane{name: "zeta", methods: []registry.Method{
			inventoryFixtureMethod{name: "write_value", primary: 0xB5, secondary: 0x09},
			inventoryFixtureMethod{name: "get_status", readOnly: true, primary: 0x07, secondary: 0x04, response: schema.SchemaSelector{
				Default: every,
				Conditions: []schema.SchemaCondition{
					{Target: 0x08, HasTarget: true, MinHW: 500, HasMinHW: true, Schema: schema.Schema{Fields: []schema.SchemaField{{Name: "boiler_only", Type: types.WORD{}}}}},
				},
			}},
		}},
		inventoryFixturePlane{name: "alpha"},
	}
}

func (inventoryFixtureProvider) CreateProjections(info registry.DeviceInfo, _ []registry.Plane) []registry.Projection {
	path := func(plane string, names ...string) registry.ProjectionPath {
		out := registry.ProjectionPath{Plane: plane}
		for i, name := range names {
			out.Segments = append(out.Segments, registry.PathSegment{Name: name, Location: i == 1})
		}
		return out
	}
	node := func(plane string, names ...string) registry.Node {
		canonical := path(registry.ServicePlane, names...)
		return registry.Node{ID: registry.NodeID(canonical.String()), Path: path(plane, append([]string{"seen"}, names...)...), CanonicalPath: canonical}
	}
	status, device := node("Observability", "ebus", info.DeviceID, "status"), node("Observability", "ebus", info.DeviceID)
	return []registry.Projection{
		{
			Plane: "Observability",
			Nodes: []registry.Node{status, device},
			Edges: []registry.Edge{{ID: "native-edge", From: device.ID, To: status.ID}},
		},
		{Plane: "Debug", Nodes: []registry.Node{node("Debug", "ebus", info.DeviceID)}},
	}
}

// inventoryFixtureRegistry registers synthetic devices out of address order, one per identity rule of the old query.
func inventoryFixtureRegistry() *registry.DeviceRegistry {
	devices := registry.NewDeviceRegistry([]registry.PlaneProvider{inventoryFixtureProvider{}})
	at := time.Date(2041, time.February, 3, 4, 5, 6, 0, time.UTC)
	devices.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTL00", SerialNumber: "00-00-00-0010011541-0000-000001-N0", MacAddress: "02:00:00:00:00:01", SoftwareVersion: "0102", HardwareVersion: "0304"})
	devices.RegisterStaticSeed(registry.DeviceInfo{Address: 0x04, Manufacturer: "vaillant", DeviceID: "NETX300"}, registry.SlotRoleUnknown, at)
	devices.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "0000000010002315000000000000", SoftwareVersion: "0202", HardwareVersion: "0600"})
	devices.RegisterPassiveObserved(registry.DeviceInfo{Address: 0xF1}, registry.SlotRoleUnknown, at)
	devices.Register(registry.DeviceInfo{Address: 0x26, Manufacturer: "Vaillant", DeviceID: "VR_71", SerialNumber: "00-00-00-0020184846-0000-000002-N0"})
	devices.Register(registry.DeviceInfo{Address: 0x76, Manufacturer: "Vaillant", DeviceID: "RCV00", SerialNumber: "00-00-00-0010005354-0000-000003-N0"})
	devices.Register(registry.DeviceInfo{Address: 0x25, Manufacturer: "Vaillant", DeviceID: "VR_71"})
	devices.Register(registry.DeviceInfo{Address: 0x35, Manufacturer: "Vaillant", DeviceID: "BASV0"})
	devices.Register(registry.DeviceInfo{Address: 0x18, Manufacturer: "Vaillant", DeviceID: "BAI01"})
	devices.Register(registry.DeviceInfo{Address: 0x52, Manufacturer: "Vaillant", DeviceID: "XYZ00", SerialNumber: "00-00-00-9999999999-0000-000004-N0"})
	devices.Register(registry.DeviceInfo{Address: 0x50, Manufacturer: "Other", DeviceID: "BAI02", SerialNumber: "00-00-00-0010011541-0000-000005-N0"})
	paired := registry.DeviceInfo{Address: 0x64, Manufacturer: "Vaillant", DeviceID: "PMP00", SerialNumber: "00-00-00-0010002778-0000-000006-N0"}
	devices.RegisterStaticSeed(paired, registry.SlotRoleUnknown, at)
	for _, address := range []byte{0x23, 0x05} {
		paired.Address = address
		devices.RegisterPassiveObserved(paired, registry.SlotRoleUnknown, at)
	}
	return devices
}

func inventoryFixtureEnergy() *output.EnergyTotals {
	unobserved := output.EnergyPointMeta{FreshnessState: "never_seen", Provenance: "none"}
	observed := output.EnergyPointMeta{FreshnessState: "stale", Provenance: "register", LastObservedUTC: "2041-02-03T04:05:06Z", AgeSeconds: 7.5, Stale: true}
	series := func(today float64) output.EnergySeries {
		return output.EnergySeries{
			Today: today, TodayMeta: observed, Yearly: []float64{today + 1, today + 2}, Monthly: []float64{0, today + 3},
			YearlyMeta: []output.EnergyPointMeta{observed, unobserved}, MonthlyMeta: []output.EnergyPointMeta{unobserved, observed},
		}
	}
	return &output.EnergyTotals{
		Gas:      output.EnergyChannel{DHW: series(1), Climate: series(10)},
		Electric: output.EnergyChannel{DHW: series(20), Climate: series(30)},
		Solar:    output.EnergyChannel{DHW: series(40), Climate: series(50)},
	}
}
