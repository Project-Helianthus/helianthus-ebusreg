package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func compareControllerFields(t *testing.T, frozen frozenSession, results *rowResultWriter) {
	t.Helper()
	const source, target = 240, 21
	inventory := []registry.DeviceInfo{
		{Address: target, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: t.Name()},
		{Address: 8, Manufacturer: "Vaillant", DeviceID: "BAI00"},
		{Address: 38, Manufacturer: "Vaillant", DeviceID: "FM500"},
	}
	wire := sessionBus(t, frozen)
	loadScheduleReplies(t, wire, source, target)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	reg := startFactory(t, ctx, source, wire, inventory...)
	t.Run("retained_controller_fields", func(t *testing.T) {
		if frozen.InputDigest == "" {
			t.Skip("retained field comparison requires QQ01_ROOT and QQ01_SESSION")
		}
		compareControllerViews(t, ctx, reg, frozen, results)
	})
	t.Run("room_humidity_limit_maximum", func(t *testing.T) {
		if frozen.InputDigest == "" {
			t.Skip("recorded write comparison requires QQ01_ROOT and QQ01_SESSION")
		}
		compareControllerWrite(t, ctx, reg, wire, frozen, false, results)
	})
	t.Run("indexed_write_gaps", func(t *testing.T) {
		checkIndexedWriteGaps(t, ctx, reg)
	})
	t.Run("registered_dhw_writes", func(t *testing.T) {
		waitMethod(t, ctx, reg, "thermal.operation.set_dhw_mode")
		waitMethod(t, ctx, reg, "ebusreg.operation.dhw_temperature_setpoint")
	})
	t.Run("B555_registered_writes", func(t *testing.T) {
		compareScheduleWrites(t, ctx, reg, wire, frozen, results)
	})
	t.Run("qualified_humidity_write", func(t *testing.T) {
		t.Parallel()
		wire := sessionBus(t, frozen)
		// A separate synthetic reply carries the four-byte qualified header
		// and a different value so the first readback must fail.
		wire.replies[requestKey{source, target, 0xb5, 0x24, "020000000e00"}] = hexBytes(t, "03000e003c00")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		reg := startQualifiedControllerFixture(t, ctx, source, wire, inventory)
		compareControllerWrite(t, ctx, reg, wire, frozen, true, nil)
	})
}

func startQualifiedControllerFixture(t *testing.T, ctx context.Context, source byte, wire *replayWire, inventory []registry.DeviceInfo) *replayRegistry {
	t.Helper()
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	for _, device := range inventory {
		devices.Register(device)
	}
	factory := driver.NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Registry: devices, Bus: bus, Transport: wire}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: "replay", Enabled: true, Transport: json.RawMessage(fmt.Sprintf(`{"scan_source":%d}`, source)),
		Options: json.RawMessage(`{"request_timeout":"250ms","read_breaker_failure_budget":10}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("factory plan: %v, %v", plans, err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	steps := instance.(sessionControls)
	steps.HoldPolling()
	steps.SetPollTiming(nil, func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil })
	reg := &replayRegistry{readers: make(map[semdriver.MemberID]semdriver.NativeReader), methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := instance.Start(ctx, replaySession{reg: reg}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if report := instance.Stop(ctx); !report.Confirmed || report.Err != nil {
			t.Errorf("stop factory: %+v", report)
		}
	})
	// Discovery registers the controller. The system refresh publishes its humidity configuration.
	for _, step := range []string{"discovery", "system"} {
		if err := steps.RunRefreshStep(ctx, step); err != nil || ctx.Err() != nil {
			t.Fatalf("controller fixture %s: %v (context: %v)", step, err, ctx.Err())
		}
	}
	return reg
}

func compareControllerViews(t *testing.T, ctx context.Context, reg *replayRegistry, frozen frozenSession, results *rowResultWriter) {
	t.Helper()
	fields := loadJSON[map[string]map[string]string](t, "../vaillant/output/testdata/graphql-go-fields.json")
	// The polled native members have explicit matches in the frozen public
	// record. The selected markers prove that the corresponding plane ran.
	for _, plane := range []struct {
		reader                      semdriver.MemberID
		root, record, field, marker string
	}{
		{"system_status.state", "System", "system_state", "State", "flow_temperature"},
		{"system_status.config", "System", "system_config", "Config", "room_humidity_limit_maximum"},
		{"dhw_status.state", "DHW", "dhw_state", "State", "dhw_temperature"},
		{"dhw_status.config", "DHW", "dhw_config", "Config", "dhw_temperature_setpoint"},
	} {
		t.Run(plane.record, func(t *testing.T) {
			result := results.record(t, plane.record, "retained_members")
			step := "refresh_fm5"
			if plane.root == "DHW" {
				step = "startup_discovery"
			}
			old := frozen.record(t, plane.root, plane.field, step)
			result.old.complete = true
			var values map[string]json.RawMessage
			defer func() {
				recordViewFields(result, plane.record, values, fields[plane.record], old, fields["system_config_bound"])
			}()
			waitMember(t, ctx, reg, plane.reader, func(raw []byte) bool {
				candidate := decodeJSON[map[string]json.RawMessage](t, raw)
				probe := candidate[plane.marker]
				if len(probe) == 0 || bytes.Equal(probe, []byte("null")) {
					return false
				}
				values = candidate
				return true
			})
			result.new.complete = true
			compareViewFields(t, values, fields[plane.record], old, fields["system_config_bound"])
		})
	}
	t.Run("retained_controller_records", func(t *testing.T) {
		compareControllerRecords(t, ctx, reg, frozen, fields, results)
	})
}

func compareControllerRecords(t *testing.T, ctx context.Context, reg *replayRegistry, frozen frozenSession, fields map[string]map[string]string, results *rowResultWriter) {
	t.Helper()
	viewTypes := make(map[semdriver.MemberID]semdriver.ViewType)
	for _, record := range reg.view.Records {
		for _, field := range record.Fields {
			viewTypes[field.Member.Local] = field.Type
		}
	}
	for _, root := range []struct {
		reader               semdriver.MemberID
		oldName, step, ready string
	}{
		{"query.zones", "Zones", "startup_discovery", ""},
		{"query.circuits", "Circuits", "startup_discovery", ""},
		{"query.solar", "Solar", "startup_discovery", "pump_hours"},
		{"query.cylinders", "Cylinders", "startup_discovery", "max_setpoint_c"},
	} {
		t.Run(root.oldName, func(t *testing.T) {
			result := results.record(t, root.oldName, "retained_members", "record_shape")
			var observed, recorded json.RawMessage
			for _, event := range frozen.PublicOutputs {
				if event.Step == root.step {
					recorded = event.MCP[root.oldName]
				}
			}
			if len(recorded) == 0 || bytes.Equal(recorded, []byte("null")) {
				t.Fatal("frozen plane is absent")
			}
			result.old.complete = true
			defer func() {
				if result.old.fields != nil && !result.new.complete {
					compareViewShape(t, string(root.reader), viewTypes[root.reader], nil, recorded, viewTypes, fields, result)
				}
			}()
			waitMember(t, ctx, reg, root.reader, func(value []byte) bool {
				observed = value
				if bytes.Equal(value, []byte("null")) || bytes.Equal(value, []byte("[]")) {
					return false
				}
				if root.ready == "" {
					return true
				}
				var fields map[string]json.RawMessage
				if viewTypes[root.reader].List {
					records := decodeJSON[[]map[string]json.RawMessage](t, value)
					fields = records[0]
				} else {
					fields = decodeJSON[map[string]json.RawMessage](t, value)
				}
				marker := fields[root.ready]
				return len(marker) > 0 && !bytes.Equal(marker, []byte("null"))
			})
			result.new.complete = true
			compareViewShape(t, string(root.reader), viewTypes[root.reader], observed, recorded, viewTypes, fields, result)
		})
	}
}

func compareViewShape(t *testing.T, path string, shape semdriver.ViewType, got, want json.RawMessage,
	types map[semdriver.MemberID]semdriver.ViewType, fields map[string]map[string]string, result *resultObservation) {
	t.Helper()
	if bytes.Equal(got, []byte("null")) || bytes.Equal(want, []byte("null")) || (!shape.Record && !shape.List) {
		result.old.add(path, want)
		if got == nil {
			return
		}
		result.new.add(path, got)
		if !reflect.DeepEqual(decodeJSON[any](t, got), decodeJSON[any](t, want)) {
			t.Errorf("%s emitted %s, recorded %s", path, got, want)
		}
		return
	}
	if shape.List {
		old := decodeJSON[[]json.RawMessage](t, want)
		result.old.add(path+".count", len(old))
		var current []json.RawMessage
		if got != nil {
			current = decodeJSON[[]json.RawMessage](t, got)
			result.new.add(path+".count", len(current))
			if len(current) != len(old) {
				t.Errorf("%s has %d records, recorded %d", path, len(current), len(old))
				return
			}
		}
		shape.List = false
		for i := range current {
			compareViewShape(t, fmt.Sprintf("%s.%d", path, i), shape, current[i], old[i], types, fields, result)
		}
		for i := len(current); i < len(old); i++ {
			compareViewShape(t, fmt.Sprintf("%s.%d", path, i), shape, nil, old[i], types, fields, result)
		}
		return
	}
	old := decodeJSON[map[string]json.RawMessage](t, want)
	var current map[string]json.RawMessage
	if got != nil {
		current = decodeJSON[map[string]json.RawMessage](t, got)
	}
	// The view qualifies record names, while the field mapping and Member.Local use local names.
	localRecord := strings.TrimPrefix(shape.Name, "ebusreg_")
	recordFields := fields[localRecord]
	compared := 0
	names := make([]string, 0, len(recordFields))
	for name := range recordFields {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		oldField, paired := old[recordFields[name]]
		if !paired {
			continue
		}
		compared++
		childPath := path + "." + name
		if got != nil && current[name] == nil {
			t.Errorf("%s disappeared from the factory view", childPath)
			if result.old.fields == nil {
				continue
			}
		}
		compareViewShape(t, childPath, types[semdriver.MemberID(localRecord+"."+name)], current[name], oldField, types, fields, result)
	}
	if got != nil && compared == 0 {
		t.Errorf("%s compared zero paired fields", path)
	}
}

func checkIndexedWriteGaps(t *testing.T, ctx context.Context, reg *replayRegistry) {
	t.Helper()
	waitMethod(t, ctx, reg, "ebusreg.operation.room_humidity_limit_maximum")
	gaps := map[semdriver.MemberID]struct {
		reason  string
		indexed bool
	}{
		"ebusreg.operation.boiler_installer_menu":         {"B509 4904 value semantics", true},
		"ebusreg.operation.circuit_special_function_mode": {"B524 circuit 001D write selector", true},
		// The pre-port row indexes the driver operation for this register.
		"thermal.operation.set_dhw_temperature": {"the Session admits a caller-selected target only on a route with source-qualified limits, and none is established for the hot water target", false},
	}
	index := strings.Fields(string(readFile(t, "../ebus_factory_index.go")))
	for id, gap := range gaps {
		if indexed := slices.Contains(index, string(id)); indexed != gap.indexed {
			t.Errorf("%s in the source index = %v, want %v", id, indexed, gap.indexed)
		}
		if reg.method(id) != nil {
			t.Errorf("registered %s despite unresolved %s", id, gap.reason)
		}
		t.Logf("%s: no registered method (%s)", id, gap.reason)
	}
}

func loadScheduleReplies(t *testing.T, wire *replayWire, source, target byte) {
	t.Helper()
	vectors := loadJSON[struct {
		Cases []struct {
			Case    string
			Request string `json:"request_hex"`
			Reply   string `json:"reply_hex"`
		}
	}](t, "../vaillant/input/testdata/vectors/schedule.json")
	for _, v := range vectors.Cases {
		switch v.Case {
		case "config_ok", "config_ok_hot_water_program", "config_no_temperature", "slots_ok", "timer_ok", "timer_hot_water_no_temperature":
			wire.replies[requestKey{source, target, 0xb5, 0x55, v.Request}] = hexBytes(t, v.Reply)
			if v.Case == "slots_ok" {
				wire.replies[requestKey{source, target, 0xb5, 0x55, "a4ff02"}] = hexBytes(t, v.Reply)
			}
		}
	}
}

type scheduleResult struct {
	Success bool `json:"success"`
	Slots   []struct {
		Accepted bool `json:"accepted"`
		Index    int  `json:"slot_index"`
		Code     int  `json:"error_code"`
	} `json:"slot_results"`
}

func compareScheduleWrites(t *testing.T, ctx context.Context, reg *replayRegistry, wire *replayWire, frozen frozenSession, results *rowResultWriter) {
	t.Helper()
	for _, v := range []struct {
		step          string
		method        semdriver.MemberID
		args, invalid string
		// The requests and replies that read the written day back.
		counts, slot, stored string
	}{
		{"write_zone_time_program", "ebus_v1_semantic_schedules_set_zone_time_program",
			`{"kind":"heating","zone":0,"weekday":2,"slots":[{"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0,"temperature_c":20.5}]}`,
			`{"kind":"heating","zone":0,"weekday":2,"slots":[{"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0}]}`,
			"a40000", "a500000200", "00051e1500cd00"},
		{"write_dhw_time_program", "ebus_v1_semantic_schedules_set_dhw_time_program",
			`{"weekday":6,"slots":[{"start_hour":7,"start_minute":0,"end_hour":9,"end_minute":30}]}`,
			`{"zone":0,"weekday":6,"slots":[{"start_hour":7,"start_minute":0,"end_hour":9,"end_minute":30}]}`,
			"a4ff02", "a5ff020600", "000700091effff"},
	} {
		t.Run(v.step, func(t *testing.T) {
			receipt := results.record(t, v.step, "request", "success", "slot_results")
			want := frozen.writeKey(t, v.step)
			receipt.old.add("request", want.result())
			recordScheduleOutcome(&receipt.old, frozen, v.step)
			wire.mu.Lock()
			wire.replies[want] = []byte{0}
			wire.replies[requestKey{want.source, want.target, want.primary, want.secondary, v.counts}] = hexBytes(t, "000101010101010100")
			wire.replies[requestKey{want.source, want.target, want.primary, want.secondary, v.slot}] = hexBytes(t, v.stored)
			wire.mu.Unlock()
			invoke := waitMethod(t, ctx, reg, v.method)
			before := len(wire.writes())
			if _, err := invoke(ctx, []byte(v.invalid)); err == nil || len(wire.writes()) != before {
				t.Fatalf("rejected argument sent or passed: %v", err)
			}
			raw, err := invoke(ctx, []byte(v.args))
			writes := wire.writes()[before:]
			for _, request := range writes {
				receipt.new.add("request", request.result())
			}
			if err != nil {
				t.Fatal(err)
			}
			result := decodeJSON[scheduleResult](t, raw)
			receipt.new.add("success", result.Success)
			receipt.new.add("slot_results", result.Slots)
			receipt.new.complete = true
			if !result.Success || len(result.Slots) != 1 || !result.Slots[0].Accepted ||
				result.Slots[0].Index != 0 || result.Slots[0].Code != 0 {
				t.Errorf("schedule outcome %s differs from recorded accepted slot 0", raw)
			}
			if !reflect.DeepEqual(writes, []requestKey{want}) {
				t.Errorf("sent %v, frozen send %v", writes, want)
			}
		})
	}
}

func recordScheduleOutcome(side *resultSide, frozen frozenSession, step string) {
	for _, outcome := range frozen.Outcomes {
		recorded := outcome.WriterResult.Result
		if outcome.Step != step || recorded == nil {
			continue
		}
		slots := make([]map[string]any, 0, len(recorded.SlotResults))
		for _, slot := range recorded.SlotResults {
			slots = append(slots, map[string]any{
				"accepted": slot.Accepted, "slot_index": slot.SlotIndex, "error_code": slot.ErrorCode,
			})
		}
		side.add("success", recorded.Success)
		side.add("slot_results", slots)
		side.complete = true
		return
	}
}

func compareControllerWrite(t *testing.T, ctx context.Context, reg *replayRegistry, wire *replayWire, frozen frozenSession, qualified bool, results *rowResultWriter) {
	t.Helper()
	const step = "write_system_config"
	var receipt *resultObservation
	var recordedIndex int
	if !qualified {
		receipt = results.record(t, step, "request", "outcome")
		recordedIndex = slices.IndexFunc(frozen.Outcomes, func(outcome sessionOutcome) bool { return outcome.Step == step })
		if recordedIndex >= 0 {
			receipt.old.add("outcome", map[string]bool{"success": frozen.Outcomes[recordedIndex].WriterResult.Success})
		}
	}
	send := frozen.writeKey(t, step)
	if !qualified {
		receipt.old.add("request", send.result())
		receipt.old.complete = recordedIndex >= 0
	}
	read := requestKey{send.source, send.target, send.primary, send.secondary, "020000000e00"}
	const (
		humidityMethod = "ebusreg.operation.room_humidity_limit_maximum"
		humidityMember = "system_config.room_humidity_limit_maximum"
	)
	var invoke semdriver.NativeMethod
	if qualified {
		invoke = reg.method(humidityMethod)
		if invoke == nil {
			t.Fatalf("factory did not register method %s during discovery", humidityMethod)
		}
		readHumidity := reg.readers[humidityMember]
		if readHumidity == nil {
			t.Fatalf("missing retained member %s", humidityMember)
		}
		if raw, err := readHumidity(ctx); err != nil || !bytes.Equal(raw, []byte("60")) {
			t.Fatalf("%s did not publish: %s (%v)", humidityMember, raw, err)
		}
	} else {
		invoke = waitMethod(t, ctx, reg, humidityMethod)
		waitMember(t, ctx, reg, humidityMember, func(raw []byte) bool {
			return bytes.Equal(raw, []byte("60"))
		})
	}
	initialWrites := len(wire.writes())
	for _, input := range []string{`{"value":"101"}`, `{"field":"installer_access_code","value":"55"}`} {
		if _, err := invoke(ctx, []byte(input)); err == nil || len(wire.writes()) != initialWrites {
			t.Fatalf("invalid input %s: result %v, writes %v", input, err, wire.writes()[initialWrites:])
		}
	}
	if !qualified {
		if recordedIndex < 0 || !frozen.Outcomes[recordedIndex].WriterResult.Success || frozen.Outcomes[recordedIndex].WriterResult.Error != "" {
			t.Fatal("expected recorded successful controller write outcome")
		}
		readback := slices.IndexFunc(frozen.Acquisitions, func(frame sessionExchange) bool {
			frame.Request = frame.Data
			return frame.Step == step && frame.key() == read
		})
		if readback < 0 || frozen.Acquisitions[readback].Reply == nil {
			t.Fatal("expected recorded controller write readback")
		}
		reply := hexBytes(t, *frozen.Acquisitions[readback].Reply)
		wire.mu.Lock()
		wire.replies[read] = reply
		wire.mu.Unlock()
		result, err := invoke(ctx, []byte(`{"value":"55"}`))
		got := wire.writes()[initialWrites:]
		for _, request := range got {
			receipt.new.add("request", request.result())
		}
		if err == nil && json.Valid(result) {
			receipt.new.add("outcome", json.RawMessage(result))
			receipt.new.complete = true
		}
		if !slices.Equal(got, []requestKey{send}) || err != nil ||
			string(result) != `{"success":true}` {
			t.Fatalf("old path sent %v and succeeded; factory returned %s, %v with writes %v", send, result, err, got)
		}
		return
	}
	if _, err := invoke(ctx, []byte(`{"value":"55"}`)); err == nil || !strings.Contains(err.Error(), "readback mismatch") {
		t.Fatalf("qualified write should fail on the mismatching value: %v", err)
	}
	wire.mu.Lock()
	wire.replies[read] = hexBytes(t, "03000e003700")
	wire.mu.Unlock()
	result, err := invoke(ctx, []byte(`{"value":"55"}`))
	if err != nil || string(result) != `{"success":true}` {
		t.Fatalf("operation returned %s, %v", result, err)
	}
	if got := wire.writes()[initialWrites:]; !reflect.DeepEqual(got, []requestKey{send, send}) {
		t.Errorf("sent %v, want %v on each invocation", got, send)
	}
}

func recordViewFields(result *resultObservation, path string, current map[string]json.RawMessage, fields map[string]string, old map[string]json.RawMessage, boundFields map[string]string) {
	for name, goField := range fields {
		want, paired := old[goField]
		if !paired {
			continue
		}
		got := current[name]
		member := path + "." + name
		if name == "dhw_outdoor_bivalence_temperature_limit_bound" {
			var oldBound, newBound map[string]json.RawMessage
			if json.Unmarshal(want, &oldBound) == nil && oldBound != nil &&
				json.Unmarshal(got, &newBound) == nil && newBound != nil {
				recordViewFields(result, member, newBound, boundFields, oldBound, nil)
				continue
			}
		}
		result.old.add(member, want)
		if got != nil {
			result.new.add(member, got)
		}
	}
}

func (f frozenSession) writeKey(t *testing.T, step string) requestKey {
	t.Helper()
	for _, frame := range f.Sends {
		if step == frame.Step {
			frame.Request = frame.Data
			return frame.key()
		}
	}
	t.Fatalf("no frozen send at %s", step)
	return requestKey{}
}

func (f frozenSession) record(t *testing.T, plane, record, at string) map[string]json.RawMessage {
	t.Helper()
	var old map[string]json.RawMessage
	for _, event := range f.PublicOutputs {
		raw := event.MCP[plane]
		if bytes.HasPrefix(raw, []byte("{")) {
			object := decodeJSON[map[string]json.RawMessage](t, raw)
			old = decodeJSON[map[string]json.RawMessage](t, object[record])
		}
		if event.Step == at {
			break
		}
	}
	if len(old) == 0 {
		t.Fatalf("no frozen fields for %s.%s at %s", plane, record, at)
	}
	return old
}

func compareViewFields(t *testing.T, current map[string]json.RawMessage, fields map[string]string, old map[string]json.RawMessage, boundFields map[string]string) {
	t.Helper()
	compared := 0
	for name, goField := range fields {
		want, ok := old[goField]
		if !ok {
			continue
		}
		got, ok := current[name]
		if !ok {
			t.Errorf("missing native member %s", name)
			continue
		}
		compared++
		t.Run(name, func(t *testing.T) {
			if name == "dhw_outdoor_bivalence_temperature_limit_bound" {
				compareViewFields(t, decodeJSON[map[string]json.RawMessage](t, got), boundFields,
					decodeJSON[map[string]json.RawMessage](t, want), nil)
				return
			}
			if !reflect.DeepEqual(decodeJSON[any](t, got), decodeJSON[any](t, want)) {
				t.Errorf("emitted %s, recorded %s", got, want)
			}
		})
	}
	if compared == 0 {
		t.Fatal("compared zero fields for the retained plane")
	}
}
