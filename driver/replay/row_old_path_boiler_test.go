package replay

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const pressureRow = "b509.boiler_b509_water_pressure"
const pressureMember = "boiler_state.water_pressure"

type boilerRead struct {
	Case, Row, Class string
	Attempts         []rowExchange
	FinalOK          bool            `json:"final_ok"`
	Final            json.RawMessage `json:"final_value"`
}

type boilerWrite struct {
	Case, Class, Row string
	Attempts         []rowExchange
	Value            string `json:"value_hex"`
	FinalError       string `json:"final_error"`
}

func validatePressureGaps(t *testing.T, vectors []boilerRead) map[string]map[string]string {
	t.Helper()
	report := loadJSON[struct {
		Format string
		Gaps   []struct {
			Row, Vector, Field, Old, Factory, Production string
		} `json:"factory_boundary_gaps"`
	}](t, "expected_differences.json")
	if report.Format != "ebusreg-row-replay-expected-differences/1" {
		t.Fatal("expected documented pressure boundary gaps")
	}
	sessionApproval(t)
	cases := make(map[string]bool)
	for _, v := range vectors {
		if v.Row == pressureRow && !v.FinalOK {
			cases[v.Case] = true
		}
	}
	gaps := make(map[string]map[string]string)
	for _, gap := range report.Gaps {
		if gap.Row != pressureRow || !cases[gap.Vector] || gaps[gap.Vector][gap.Field] != "" || gap.Factory != "unobservable" ||
			gap.Old == "" || gap.Production == "" || (gap.Field != "native_outcome" && gap.Field != "native_reason") {
			t.Fatalf("unexpected or incomplete boundary gap %+v", gap)
		}
		if gaps[gap.Vector] == nil {
			gaps[gap.Vector] = make(map[string]string)
		}
		gaps[gap.Vector][gap.Field] = gap.Old
		t.Logf("%s / %s / %s: %s (%s)", gap.Row, gap.Vector, gap.Field, gap.Factory, gap.Production)
	}
	for id := range cases {
		if gaps[id]["native_outcome"] == "" || gaps[id]["native_reason"] == "" {
			t.Errorf("missing native outcome or reason boundary gap for %s", id)
		}
	}
	return gaps
}

func checkPressure(t *testing.T, frozen frozenSession, vector boilerRead, baseline *boilerRead, result *resultObservation) {
	t.Helper()
	prefix, want, wantSends := "", vector.Final, len(vector.Attempts)
	if baseline != nil {
		prefix, want = "retained.", baseline.Final
		wantSends += len(baseline.Attempts)
		result.old.add("prior."+pressureMember, baseline.Final)
	}
	result.old.add(prefix+pressureMember, want)
	result.old.add(prefix+"request_count", wantSends)
	result.old.add(prefix+"unit", "bar")
	result.old.complete = true
	if len(vector.Attempts) == 0 {
		t.Fatal("vector has zero exchanges")
	}
	key := vector.Attempts[0].key()
	wire := &replayWire{
		replies: make(map[requestKey][]byte),
		respond: make(map[requestKey][]scriptReply),
		seen:    make(map[requestKey]int),
	}
	for _, frame := range frozen.Acquisitions {
		if frame.Step != "refresh_boiler_fast" || frame.Reply == nil {
			continue
		}
		frame.Source, frame.Request = key.source, frame.Data
		wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
	}
	script := scriptReplies(t, key, vector.Attempts)
	if baseline != nil {
		if len(baseline.Attempts) != 1 || baseline.Attempts[0].Reply == nil {
			t.Fatal("pressure baseline has no successful exchange")
		}
		script = append(scriptReplies(t, key, baseline.Attempts), script...)
	}
	wire.respond[key] = script
	ctx, cancel := context.WithTimeout(context.Background(), 72*time.Second)
	t.Cleanup(cancel)
	reg := startFactory(t, ctx, key.source, wire, registry.DeviceInfo{Address: key.target, Manufacturer: "Vaillant", DeviceID: "BAI00"})
	t.Cleanup(func() {
		if t.Failed() {
			wire.mu.Lock()
			defer wire.mu.Unlock()
			t.Logf("exchanges: %v", wire.seen)
		}
	})
	var unit string
	for _, record := range reg.view.Records {
		for _, field := range record.Fields {
			if field.Member.Local == pressureMember {
				unit = field.Unit
			}
		}
	}
	result.new.add(prefix+"unit", unit)
	if unit != "bar" {
		t.Fatalf("pressure unit = %q, want bar", unit)
	}
	waitBoilerView(t, ctx, reg, func(raw json.RawMessage) bool {
		// Flame is read after pressure in the same tier. Its publication proves
		// the result was read after this pass, including the no-value cases.
		var state struct {
			Flame *bool `json:"flame_active"`
		}
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		return state.Flame != nil && *state.Flame
	})
	if baseline != nil {
		result.new.add("prior."+pressureMember, assertRead(t, ctx, reg, pressureMember, baseline.Final))
		// Make the next publication distinguishable from the baseline while
		// the failed selector is in the same refresh.
		flame := requestKey{key.source, key.target, key.primary, key.secondary, "0d0500"}
		off := hexBytes(t, "0d0500f0")
		wire.mu.Lock()
		wire.replies[flame] = off
		wire.mu.Unlock()
		waitBoilerView(t, ctx, reg, func(raw json.RawMessage) bool {
			state := decodeJSON[struct {
				Flame *bool `json:"flame_active"`
			}](t, raw)
			return state.Flame != nil && !*state.Flame
		})
	}
	n := wire.count(key)
	result.new.add(prefix+"request_count", n)
	if n != wantSends {
		t.Fatalf("pressure sent %d times, want %d", n, wantSends)
	}
	result.new.add(prefix+pressureMember, assertRead(t, ctx, reg, pressureMember, want))
	result.new.complete = true
	if vector.FinalOK == bytes.Equal(vector.Final, []byte("null")) {
		t.Fatal("inconsistent recorded value and outcome")
	}
	t.Logf("case %s compared request count, retained value and unit (prior value: %t)", vector.Case, baseline != nil)
}

// The selector inventory supplies the old snapshot field names. The view
// schema is only used to locate those fields; each expected value comes from
// the recorded case.
func compareBoilerFields(t *testing.T, vectors []boilerRead, results *rowResultWriter) {
	t.Helper()
	fields := loadJSON[map[string]map[string]string](t, "../vaillant/output/testdata/graphql-go-fields.json")
	members := make(map[string]semdriver.MemberID)
	for _, record := range []string{"boiler_config", "boiler_state", "boiler_diagnostics"} {
		for field, goField := range fields[record] {
			members[goField] = semdriver.MemberID(record + "." + field)
		}
	}
	inventory := loadJSON[struct {
		Selectors []struct {
			ID, Service, Operation string
			NativeViewField        string `json:"native_view_field"`
		}
	}](t, "../vaillant/input/testdata/gateway_selectors.json")
	rowMember := make(map[string]semdriver.MemberID)
	for _, row := range inventory.Selectors {
		field, found := strings.CutPrefix(row.NativeViewField, "vaillantBoilerSnapshot.")
		if row.Service == "B509" && row.Operation == "read" && found {
			rowMember[row.ID] = members[field]
		}
	}
	wire := &replayWire{replies: make(map[requestKey][]byte), seen: make(map[requestKey]int)}
	selected := make(map[string]boilerRead)
	var source, target byte
	for _, v := range vectors {
		if v.Class != "value_opcode_echo" || v.Row == pressureRow || rowMember[v.Row] == "" {
			continue
		}
		if len(v.Attempts) != 1 || !v.FinalOK || v.Attempts[0].Reply == nil {
			t.Fatalf("case %s lacks the successful acquisition", v.Case)
		}
		exchange := v.Attempts[0]
		source, target = exchange.Source, exchange.Target
		wire.replies[exchange.key()] = hexBytes(t, *exchange.Reply)
		selected[v.Row] = v
	}
	if len(selected) == 0 {
		t.Fatal("no recorded B509 retained fields")
	}
	cases := make([]string, 0, len(selected))
	for row := range selected {
		cases = append(cases, row)
	}
	sort.Strings(cases)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	reg := startFactory(t, ctx, source, wire, registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00"})
	// Service time is the last selector in the slow tier, after the fast
	// and medium startup tasks. Wait for its publication before sampling.
	waitMember(t, ctx, reg, "boiler_config.service_time_remaining", func(raw []byte) bool {
		return len(raw) != 0 && !bytes.Equal(raw, []byte("null"))
	})
	for _, row := range cases {
		v := selected[row]
		t.Run(v.Case, func(t *testing.T) {
			member := rowMember[v.Row]
			result := results.record(t, v.Case, string(member), "request_seen")
			result.old.add(string(member), v.Final)
			result.old.add("request_seen", len(v.Attempts) > 0)
			result.old.complete = true
			seen := wire.count(v.Attempts[0].key()) > 0
			result.new.add("request_seen", seen)
			if !seen {
				t.Fatalf("no acquisition for %s", v.Row)
			}
			result.new.add(string(member), assertRead(t, ctx, reg, member, v.Final))
			result.new.complete = true
		})
	}
}

func compareBoilerFallback(t *testing.T, vectors []boilerRead, frozen frozenSession, results *rowResultWriter) {
	t.Helper()
	const row = "b509.boiler_b509_flowset_hc_max_c_fallback"
	for _, v := range vectors {
		if v.Row != row || v.Class != "value_opcode_echo" {
			continue
		}
		t.Run(v.Case, func(t *testing.T) {
			const ceiling = "boiler_config.maximum_heating_flow_temperature_setpoint"
			result := results.record(t, v.Case, ceiling, "primary_request_count", "fallback_request_count")
			if len(v.Attempts) < 2 {
				t.Fatal("no recorded primary and fallback exchanges")
			}
			fallback := v.Attempts[len(v.Attempts)-1]
			if fallback.Reply == nil || !v.FinalOK {
				t.Fatal("no successful recorded fallback exchange")
			}
			result.old.add(ceiling, v.Final)
			result.old.add("primary_request_count", len(v.Attempts)-1)
			result.old.add("fallback_request_count", 1)
			result.old.complete = true
			wire := boilerBus(t, frozen, fallback.Source)
			primary := v.Attempts[0].key()
			wire.respond[primary] = scriptReplies(t, primary, v.Attempts[:len(v.Attempts)-1])
			wire.replies[fallback.key()] = hexBytes(t, *fallback.Reply)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			t.Cleanup(cancel)
			reg := startFactory(t, ctx, fallback.Source, wire,
				registry.DeviceInfo{Address: fallback.Target, Manufacturer: "Vaillant", DeviceID: "BAI00"})
			waitMember(t, ctx, reg, ceiling, func(value []byte) bool {
				return !bytes.Equal(value, []byte("null"))
			})
			primaryCount, fallbackCount := wire.count(primary), wire.count(fallback.key())
			result.new.add("primary_request_count", primaryCount)
			result.new.add("fallback_request_count", fallbackCount)
			if primaryCount != len(v.Attempts)-1 || fallbackCount != 1 {
				t.Fatal("primary register rejection did not follow the recorded fallback sequence")
			}
			result.new.add(ceiling, assertRead(t, ctx, reg, ceiling, v.Final))
			result.new.complete = true
		})
		return
	}
	t.Fatal("missing recorded boiler fallback case")
}

func compareBoilerWrites(t *testing.T, vectors []boilerWrite, frozen frozenSession, results *rowResultWriter) {
	t.Helper()
	cases := []struct {
		reader                   string
		method                   semdriver.MemberID
		argument, result, denied string
		alternate                string
	}{
		{"flowset_hc_max_c", "maximum_heating_flow_temperature_setpoint", "55.05", "55", "81", "6003"},
		{"flowset_hwc_max_c", "maximum_dhw_flow_temperature_setpoint", "52.05", "52", "29", "3003"},
		{"partload_hc_kw", "heating_partial_load_power", "20", "20", "20.1", "15"},
		{"partload_hwc_kw", "dhw_partial_load_power", "24", "24", "41", "19"},
		{"phone_number", "set_installer_phone_number", `"012345"`, `"012345"`, `"00000000000000000"`, "214365ffffffffff"},
	}
	for _, c := range cases {
		t.Run(string(c.method), func(t *testing.T) {
			t.Parallel()
			row := "b509.write.boiler_b509_" + c.reader
			var selected *boilerWrite
			for i := range vectors {
				v := &vectors[i]
				if v.Row == row && v.Class == "ack_bare_nonzero" {
					selected = v
					break
				}
			}
			if selected == nil || len(selected.Attempts) != 1 || selected.FinalError != "" {
				t.Fatalf("no accepted write vector for %s", row)
			}
			result := results.record(t, selected.Case, "request", "success")
			result.old.add("request", selected.Attempts[0].key().result())
			result.old.add("success", selected.FinalError == "")
			result.old.complete = true
			send := selected.Attempts[0].key()
			// The qualified phone operation pads the old digits to the
			// specification vector's eight-byte representation.
			want := selected.Value
			if c.reader == "phone_number" {
				want += strings.Repeat("ff", 8-len(want)/2)
				send.data = strings.TrimSuffix(send.data, selected.Value) + want
			}
			read := send
			read.data = "0d" + send.data[2:6]
			wire := boilerBus(t, frozen, send.source)
			wire.replies[read] = hexBytes(t, want)
			wire.replies[send] = hexBytes(t, *selected.Attempts[0].Reply)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			t.Cleanup(cancel)
			reg := startFactory(t, ctx, send.source, wire, registry.DeviceInfo{
				Address: send.target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: t.Name(),
			})
			invoke := waitMethod(t, ctx, reg, c.method)
			if _, err := invoke(ctx, []byte(c.denied)); err == nil {
				t.Fatal("invalid argument was accepted")
			}
			if writes := wire.writes(); len(writes) != 0 {
				t.Fatalf("denied argument sent %v", writes)
			}
			got, err := invoke(ctx, []byte(c.argument))
			writes := wire.writes()
			for _, request := range writes {
				result.new.add("request", request.result())
			}
			result.new.add("success", err == nil)
			result.new.complete = err == nil
			if err != nil || string(got) != c.result {
				t.Fatalf("operation returned %s (%v), want %s", got, err, c.result)
			}
			if !reflect.DeepEqual(writes, []requestKey{send}) {
				t.Fatalf("written selector and payload %v, want %v", writes, send)
			}
			alternate := hexBytes(t, c.alternate)
			wire.mu.Lock()
			wire.replies[read] = alternate
			wire.mu.Unlock()
			if got, err := invoke(ctx, []byte(c.argument)); err == nil || !strings.Contains(err.Error(), "mismatch") {
				t.Fatalf("mismatching readback returned %s (%v)", got, err)
			}
			if writes := wire.writes(); !reflect.DeepEqual(writes, []requestKey{send, send}) {
				t.Fatalf("mismatching readback writes %v, want two %v", writes, send)
			}
			t.Logf("%s case %s: exact request, rejection with zero writes, mismatch", row, selected.Case)
		})
	}
}

func boilerBus(t *testing.T, frozen frozenSession, source byte) *replayWire {
	t.Helper()
	wire := &replayWire{
		replies: make(map[requestKey][]byte),
		respond: make(map[requestKey][]scriptReply),
		seen:    make(map[requestKey]int),
	}
	for _, frame := range frozen.Acquisitions {
		if frame.Secondary == 9 && frame.Step == "startup_discovery" && frame.Reply != nil {
			frame.Source, frame.Request = source, frame.Data
			wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
		}
	}
	return wire
}

func waitBoilerView(t *testing.T, ctx context.Context, reg *replayRegistry, ready func(json.RawMessage) bool) {
	t.Helper()
	waitMember(t, ctx, reg, "boiler_status.state", func(raw []byte) bool { return ready(raw) })
}
