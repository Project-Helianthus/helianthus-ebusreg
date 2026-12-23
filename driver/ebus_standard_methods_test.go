package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

var standardMethodNames = []string{
	"standard_command", "standard_commands", "standard_decode", "standard_responder_capability", "standard_services",
}

func documentValue(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return decodeMethodJSON(t, string(raw))
}

func TestStandardMethodsAreListedAndAnswerAsTheFactory(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	cut, listed := f.rootMethods(t)
	defer closeMethodCut(t, cut)
	for _, name := range standardMethodNames {
		at := slices.IndexFunc(listed, func(d tree.Descriptor) bool { return d.Local == name })
		if at < 0 || listed[at].Schema != semdriver.SchemaRef("ebusreg."+name) {
			t.Fatalf("the instance root node does not describe %s", name)
		}
	}
	factory := f.built.factory
	retainedCallsFrames(f.built)

	check := func(method, arguments string, want any) {
		t.Helper()
		if got := f.call(t, method, arguments); !reflect.DeepEqual(got, documentValue(t, want)) {
			t.Errorf("%s %s = %v, want %v", method, arguments, got, documentValue(t, want))
		}
	}
	check("standard_services", `{}`, factory.StandardServicesList())
	serviceData, burner, unused := uint8(3), uint8(5), uint8(0)
	for arguments, pb := range map[string]*uint8{`{}`: nil, `{"pb":null}`: nil, `{"pb":3}`: &serviceData, `{"pb":5}`: &burner, `{"pb":0}`: &unused} {
		want, err := factory.StandardCommandsList(pb)
		if err != nil {
			t.Fatal(err)
		}
		check("standard_commands", arguments, want)
	}
	for _, id := range []string{"ebus_standard.service_data.start_counts", "ebus_standard.burner.op_data_b2c_block1"} {
		want, err := factory.StandardCommandGet(id)
		if err != nil {
			t.Fatal(err)
		}
		check("standard_command", fmt.Sprintf(`{"id":%q}`, id), want)
	}
	for _, id := range []string{"", "ebus_standard.nope.nope"} {
		_, err := factory.StandardCommandGet(id)
		check("standard_command", fmt.Sprintf(`{"id":%q}`, id), standardFailureReply{standardFailure{"UNKNOWN_COMMAND", err.Error()}})
	}

	for _, tc := range []struct {
		pb, sb                        uint8
		direction, frameType, payload string
		kind                          string
	}{
		{3, 4, "request", "addressed", "0102", ""},
		{5, 3, "response", "addressed", "0105FF3C", ""},
		{5, 3, "response", "addressed", "0205FF3C", ""},
		{0xAB, 4, "request", "addressed", "0102", "UNKNOWN_COMMAND"},
		{3, 0xCD, "request", "addressed", "0102", "UNKNOWN_COMMAND"},
		{3, 4, "response", "addressed", "0102", "UNKNOWN_COMMAND"},
		{3, 4, "request", "broadcast", "0102", "UNKNOWN_COMMAND"},
		{3, 4, "", "addressed", "0102", "INVALID_PAYLOAD"},
		{3, 4, "request", "", "0102", "INVALID_PAYLOAD"},
		{3, 4, "request", "addressed", "zz", "INVALID_PAYLOAD"},
		{3, 4, "request", "addressed", "012", "INVALID_PAYLOAD"},
	} {
		want, err := factory.StandardDecode(tc.pb, tc.sb, tc.direction, tc.frameType, tc.payload)
		if kind := factory.StandardErrorKind(err); kind != tc.kind || (err == nil) != (tc.kind == "") {
			t.Fatalf("%+v: kind %q, %v", tc, kind, err)
		}
		given := map[string]any{"pb": tc.pb, "sb": tc.sb, "payload_hex": tc.payload}
		// An absent selector and an empty one reach the catalogue alike.
		if tc.direction != "" {
			given["direction"] = tc.direction
		}
		if tc.frameType != "" {
			given["frame_type"] = tc.frameType
		}
		arguments, marshalErr := json.Marshal(given)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if err != nil {
			check("standard_decode", string(arguments), standardFailureReply{standardFailure{tc.kind, err.Error()}})
			continue
		}
		check("standard_decode", string(arguments), want)
	}

	document, present, err := factory.StandardResponderCapability(f.built.key)
	if err != nil || present != (document != nil) {
		t.Fatalf("responder capability = %s, %t, %v", document, present, err)
	}
	check("standard_responder_capability", `{}`, standardCapabilityReply{document})

	for _, refused := range []struct{ method, arguments, names string }{
		{"standard_services", `{"pb":3}`, `unknown argument "pb"`},
		{"standard_responder_capability", `{"instance":"other"}`, `unknown argument "instance"`},
		{"standard_commands", `{"pb":256}`, "decode arguments"},
		{"standard_commands", `{"pb":-1}`, "decode arguments"},
		{"standard_commands", `{"pb":3.5}`, "decode arguments"},
		{"standard_commands", `{"pb":"3"}`, "decode arguments"},
		{"standard_command", `{}`, `"id" is required`},
		{"standard_command", `{"id":null}`, `"id" is required`},
		{"standard_decode", `{"sb":4,"payload_hex":""}`, `"pb" is required`},
		{"standard_decode", `{"pb":3,"payload_hex":""}`, `"sb" is required`},
		{"standard_decode", `{"pb":3,"sb":4}`, `"payload_hex" is required`},
		{"standard_decode", `{"pb":3,"sb":256,"payload_hex":""}`, "decode arguments"},
	} {
		if result, err := f.registry.methods[refused.method](context.Background(), []byte(refused.arguments)); err == nil || !strings.Contains(err.Error(), refused.names) {
			t.Errorf("%s %s = %s, %v, want an error naming %s", refused.method, refused.arguments, result, err, refused.names)
		}
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Fatalf("the standard methods sent %v", frames)
	}
}

func TestStandardResponderCapabilityMethodFollowsItsInstanceTransport(t *testing.T) {
	factory := NewFactory()
	answered := map[bool]bool{}
	for _, protocolName := range []string{"enh", "ens", "ebusd-tcp", "tcp-plain", "udp-plain"} {
		plans, err := factory.Plan(semdriver.Config{
			Instance: protocolName, Enabled: true,
			Transport: json.RawMessage(fmt.Sprintf(`{"protocol":%q,"network":"tcp","address":"fixture.invalid:0"}`, protocolName)),
		})
		if err != nil || len(plans) != 1 {
			t.Fatalf("plan %s: %v, %v", protocolName, plans, err)
		}
		constructed, err := factory.Construct(context.Background(), plans[0])
		if err != nil {
			t.Fatal(err)
		}
		methods := standardMethods(constructed.(*instance))
		at := slices.IndexFunc(methods, func(m instanceMethod) bool { return m.local == "standard_responder_capability" })
		if at < 0 {
			t.Fatal("no responder capability method")
		}
		document, present, err := factory.StandardResponderCapability(semdriver.InstanceKey(protocolName))
		if err != nil {
			t.Fatal(err)
		}
		answered[present] = true
		got, err := methods[at].invoke(context.Background(), []byte(`{}`))
		if err != nil || !reflect.DeepEqual(decodeMethodJSON(t, string(got)), documentValue(t, standardCapabilityReply{document})) {
			t.Errorf("%s capability = %s, %v, want %s", protocolName, got, err, document)
		}
	}
	if !answered[true] || !answered[false] {
		t.Fatalf("transports with and without a capability were not both covered: %v", answered)
	}
}

// withoutOmitted drops the members that the Go encoding leaves out when they are empty and the view serves
// as null or as an empty list.
func withoutOmitted(record any, names ...string) any {
	members := record.(map[string]any)
	for _, name := range names {
		if list, isList := members[name].([]any); members[name] == nil || isList && len(list) == 0 {
			delete(members, name)
		}
	}
	return members
}

func readQueryDocument(t *testing.T, registered *indexedRegistry, field string) (any, []byte) {
	t.Helper()
	key := semdriver.MemberKey{Namespace: "ebusreg", Instance: registered.instance, Node: semdriver.NodeID(registered.root.ID), Local: semdriver.MemberID("query." + field)}
	read := registered.members[key]
	if read == nil {
		t.Fatalf("missing reader query.%s", field)
	}
	raw, err := read(context.Background())
	if err != nil {
		t.Fatalf("read query.%s: %v", field, err)
	}
	return decodeMethodJSON(t, string(raw)), raw
}

func assertWatchSummaryMember(t *testing.T, registered *indexedRegistry, want engine.WatchSummary) {
	t.Helper()
	got, _ := readQueryDocument(t, registered, "watch_summary")
	document := withoutOmitted(got, "last_updated_at").(map[string]any)
	withoutOmitted(document["degraded"], "reasons")
	if wanted := documentValue(t, want); !reflect.DeepEqual(document, wanted) {
		t.Fatalf("query.watch_summary =\n%v, the Go function has\n%v", document, wanted)
	}
}

func TestWatchSummaryAndSpecimenQueryMembersAreDescribed(t *testing.T) {
	registered := busQueryRegistry(t, "described", owner.Config{}, owner.Substrate{})
	records := map[string][]string{}
	for _, record := range registered.view.Records {
		for _, field := range record.Fields {
			shape := field.Type.Name
			if field.Type.List {
				shape = "[]" + shape
			}
			if field.Type.Nullable {
				shape += "?"
			}
			for _, input := range field.Inputs {
				shape += fmt.Sprintf(" (%s %s)", input.Name, input.Type)
			}
			name := field.Name + " " + shape
			if record.Name != "ebusreg_query" || field.Name == "watch_summary" || field.Name == "bus_protocol_specimens" {
				records[record.Name] = append(records[record.Name], name)
			}
		}
	}
	for record, want := range map[string][]string{
		"ebusreg_query": {"bus_protocol_specimens []ebusreg_bus_protocol_specimen (family int32)", "watch_summary ebusreg_watch_summary"},
		"ebusreg_bus_protocol_specimen": {
			"count Float", "family String", "first_seen_at String", "frame_type String", "last_seen_at String", "outcome String",
			"request_hex String", "request_len Int", "response_hex String?", "response_len Int", "source Int", "target Int",
		},
		"ebusreg_watch_summary": {
			"activation_counts ebusreg_watch_summary_activation_counts", "degraded ebusreg_watch_summary_degraded",
			"direct_apply_eligibility_classes []ebusreg_watch_summary_class_count", "freshness_classes []ebusreg_watch_summary_class_count",
			"inventory ebusreg_watch_summary_inventory", "last_updated_at String?",
		},
		"ebusreg_watch_summary_activation_counts": {"active_keys Int", "catalog_descriptors Int", "source_classes []ebusreg_watch_summary_class_count"},
		"ebusreg_watch_summary_class_count":       {"class String", "count Int"},
		"ebusreg_watch_summary_degraded": {
			"active Boolean", "compactor_degraded Boolean", "pinned_budget_degraded Boolean", "reasons []String", "shadowing_enabled Boolean",
		},
		"ebusreg_watch_summary_inventory": {
			"evictable_entries Int", "pin_classes []ebusreg_watch_summary_class_count", "pinned_entries Int",
			"state_classes []ebusreg_watch_summary_class_count", "static_pinned_footprint Int", "total_entries Int", "write_confirm_pinned_active Int",
		},
	} {
		if !slices.Equal(records[record], want) {
			t.Errorf("%s = %q, want %q", record, records[record], want)
		}
	}
}

func TestWatchSummaryAndSpecimenQueryMembersAreEmptyWithoutSamples(t *testing.T) {
	// The fixture has no specimen store and no register read has been watched.
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	if got := readRootAttribute(t, f.tree, f.registry.Root(), "query.bus_protocol_specimens"); !reflect.DeepEqual(got, []any{}) {
		t.Errorf("query.bus_protocol_specimens = %v, want an empty list", got)
	}
	want, err := f.built.factory.WatchSummary(f.built.key)
	if err != nil {
		t.Fatal(err)
	}
	if want.Inventory.TotalEntries != 0 {
		t.Fatalf("the fixture already watches %d entries", want.Inventory.TotalEntries)
	}
	got := readRootAttribute(t, f.tree, f.registry.Root(), "query.watch_summary")
	inventory := got.(map[string]any)["inventory"].(map[string]any)
	if inventory["total_entries"] != float64(0) {
		t.Errorf("query.watch_summary inventory = %v", inventory)
	}
}

func TestWatchSummaryQueryMemberReturnsTheFactorySummary(t *testing.T) {
	steps := constructRetainedDiscovery(t, json.RawMessage(`{"observe_first":true,"passive_state_direct_apply":true}`))
	session := newIndexedSession(steps.key)
	startSteppedPassFixture(t, steps, session)
	registered := session.registry.(*indexedRegistry)
	before, err := steps.factory.WatchSummary(steps.key)
	if err != nil {
		t.Fatal(err)
	}
	assertWatchSummaryMember(t, registered, before)
	assertSteppedRefresh(t, steps.RunRefreshStep, "discovery")
	drainRetainedCalls(t, steps)
	after, err := steps.factory.WatchSummary(steps.key)
	if err != nil {
		t.Fatal(err)
	}
	if after.Inventory.TotalEntries <= before.Inventory.TotalEntries {
		t.Fatalf("discovery added no watched entry: %+v", after.Inventory)
	}
	assertWatchSummaryMember(t, registered, after)
}

func TestSpecimenQueryMemberReturnsTheFactorySpecimens(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	store := engine.NewBusObservabilityStore(cfg)
	built, registered := startBusQueryInstance(t, owner.Substrate{Observability: store}, nil)
	at := time.Now().UTC()
	for i, secondary := range []byte{4, 4, 5} {
		observeSyntheticTransaction(store, at.Add(time.Duration(i)*time.Second), secondary)
	}
	store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
		Kind: engine.PassiveClassifiedEventTransaction, ObservedAt: at.Add(3 * time.Second),
		HasRequest: true,
		Request:    protocol.Frame{Source: 0x31, Target: 0xFE, Primary: 0x12, Secondary: 0x3A, Data: []byte{7}},
	})

	all, retained := readQueryDocument(t, registered, "bus_protocol_specimens")
	var project semdriver.ViewProjector
	for _, field := range registered.view.Records[0].Fields {
		if field.Name == "bus_protocol_specimens" {
			project = field.Project
		}
	}
	if project == nil {
		t.Fatal("query.bus_protocol_specimens declares no projector")
	}
	compare := func(family string, got any) {
		t.Helper()
		raw, err := built.factory.BusProtocolSpecimens(string(built.key), family)
		if err != nil {
			t.Fatal(err)
		}
		want, _ := decodeMethodJSON(t, string(raw)).([]any)
		items := got.([]any)
		for _, item := range items {
			withoutOmitted(item, "response_hex")
		}
		if len(want) == 0 {
			t.Fatalf("no specimens of family %q", family)
		}
		if !reflect.DeepEqual(items, want) {
			t.Errorf("family %q =\n%v, the Go function has\n%v", family, items, want)
		}
	}
	compare("", all)
	if unchanged, err := project(retained, nil); err != nil || string(unchanged) != string(retained) {
		t.Errorf("an omitted family changed the retained list: %s, %v", unchanged, err)
	}
	for family, input := range map[string]int32{"0704": 0x0704, "0705": 0x0705, "123A": 0x123A} {
		projected, err := project(retained, semdriver.ViewInputs{"family": input})
		if err != nil {
			t.Fatal(err)
		}
		compare(family, decodeMethodJSON(t, string(projected)))
	}
	for _, input := range []int32{0, -1, 0x0706, 0x10704} {
		if projected, err := project(retained, semdriver.ViewInputs{"family": input}); err != nil || string(projected) != "[]" {
			t.Errorf("family %d = %s, %v, want an empty list", input, projected, err)
		}
	}
}

// Every field holds its own value, so a record that takes a member from another field differs.
func TestSampleQueryRecordsKeepEveryNativeField(t *testing.T) {
	at, later := time.Unix(100, 123).UTC(), time.Unix(200, 456).UTC()
	classes := func(name string, count int) []engine.WatchSummaryClassCount {
		return []engine.WatchSummaryClassCount{{Class: name, Count: count}}
	}
	summary := engine.WatchSummary{
		LastUpdatedAt: &at,
		Inventory: engine.WatchSummaryInventory{
			TotalEntries: 1, PinnedEntries: 2, EvictableEntries: 3, StaticPinnedFootprint: 4, WriteConfirmPinnedActive: 5,
			StateClasses: classes("state", 6), PinClasses: classes("pin", 7),
		},
		ActivationCounts:              engine.WatchSummaryActivationCounts{CatalogDescriptors: 8, ActiveKeys: 9, SourceClasses: classes("source", 10)},
		FreshnessClasses:              classes("freshness", 11),
		DirectApplyEligibilityClasses: classes("eligibility", 12),
		Degraded:                      engine.WatchSummaryDegraded{Active: true, Reasons: []string{"synthetic"}},
	}
	for flag := range 3 {
		summary.Degraded.ShadowingEnabled = flag == 0
		summary.Degraded.PinnedBudgetDegraded = flag == 1
		summary.Degraded.CompactorDegraded = flag == 2
		assertEncodedRecord(t, watchSummaryRecord(summary), summary)
	}
	specimens := []engine.ProtocolSpecimenExport{{
		Family: "123A", Source: 0x31, Target: 0x08, FrameType: "initiator_target", RequestHex: "01", ResponseHex: "02",
		RequestLen: 3, ResponseLen: 4, Outcome: "success", FirstSeenAt: at, LastSeenAt: later, Count: 1 << 40,
	}}
	assertEncodedRecord(t, busProtocolSpecimenRecords(specimens), specimens)
}

func assertEncodedRecord(t *testing.T, record, native any) {
	t.Helper()
	raw, err := output.EncodeQueryValue(record)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := decodeMethodJSON(t, string(raw)), documentValue(t, native); !reflect.DeepEqual(got, want) {
		t.Fatalf("record =\n%v, native\n%v", got, want)
	}
}

func TestSetBoilerConfigOnABoilerThatAnswersNoSerialNumber(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	wire := f.built.substrate.Transport.(*retainedCallsWire)
	answer := wire.reply
	// The boiler refuses the B5 09 identity reads 0x24 to 0x27 that carry its serial number.
	wire.reply = func(frame protocol.Frame) []byte {
		if frame.Target == 0x08 && frame.Primary == 0xB5 && frame.Secondary == 0x09 &&
			len(frame.Data) == 1 && frame.Data[0] >= 0x24 && frame.Data[0] <= 0x27 {
			return nil
		}
		return answer(frame)
	}
	f.admit(t, 0x31, 0x36)
	ctx, cancel := context.WithTimeout(context.Background(), steppedRefreshWatchdog)
	defer cancel()
	if serial, ok, _ := registry.ReadVaillantScanID(ctx, f.built.substrate.Bus, 0x31, 0x08); ok || serial != "" {
		t.Fatalf("the boiler answered the serial number %q", serial)
	}
	if boiler, ok := f.devices.Lookup(0x08); !ok || boiler.SerialNumber() != "" {
		t.Fatalf("the registry holds a serial number for the boiler")
	}
	retainedCallsFrames(f.built)

	got := f.call(t, "set_boiler_config", `{"field":"maximum_heating_flow_temperature_setpoint","value":"70"}`)
	if !reflect.DeepEqual(got, map[string]any{"success": true, "error": nil}) {
		t.Fatalf("set_boiler_config = %v", got)
	}
	// The register address is resolved by a read, then written and read back.
	want := []string{"31>08 b509:0d0e04", "31>08 b509:0e0e046004", "31>08 b509:0d0e04"}
	if frames := retainedCallsFrames(f.built); !slices.Equal(frames, want) {
		t.Fatalf("sent %q, want %q", frames, want)
	}
	status := readRootAttribute(t, f.tree, f.registry.Root(), "query.boiler_status").(map[string]any)
	config, _ := status["config"].(map[string]any)
	if config["maximum_heating_flow_temperature_setpoint"] != float64(70) {
		t.Fatalf("the query view holds the boiler configuration %v", config)
	}
}
