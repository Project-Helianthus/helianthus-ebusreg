package replay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const pressureRow = "b509.boiler_b509_water_pressure"

type rowExchange struct {
	Source, Target, Primary, Secondary byte
	Request                            string  `json:"request_hex"`
	Reply                              *string `json:"reply_hex"`
	SendError                          string  `json:"send_error"`
}

type requestKey struct {
	source, target, primary, secondary byte
	data                               string
}

func (e rowExchange) key() requestKey {
	return requestKey{e.Source, e.Target, e.Primary, e.Secondary, e.Request}
}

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

type sessionExchange struct {
	rowExchange
	Data string `json:"data_hex"`
	Step string
}

type sessionOutcome struct {
	Step         string
	WriterResult struct {
		Success bool
		Error   string
	} `json:"writer_result"`
}

type frozenSession struct {
	InputDigest   string `json:"session_sha256"`
	Acquisitions  []sessionExchange
	Sends         []sessionExchange
	Outcomes      []sessionOutcome
	PublicOutputs []struct {
		Step string
		MCP  map[string]json.RawMessage
	} `json:"public_outputs"`
}

func TestEbusRowOldPath(t *testing.T) {
	boiler := loadJSON[struct {
		Reads  []boilerRead
		Writes []boilerWrite
	}](t, "../vaillant/input/testdata/vectors/boiler_register.json")
	frozen := loadFrozenSession(t)
	t.Run("B509_retained_fields", func(t *testing.T) {
		t.Parallel()
		compareBoilerFields(t, boiler.Reads)
		compareBoilerFallback(t, boiler.Reads, frozen)
	})
	t.Run("controller", func(t *testing.T) {
		t.Parallel()
		compareControllerFields(t, frozen)
	})
	t.Run("registered_catalogues", func(t *testing.T) {
		t.Parallel()
		compareCatalogues(t, frozen)
	})
	t.Run("B509_registered_writes", func(t *testing.T) {
		t.Parallel()
		compareBoilerWrites(t, boiler.Writes, frozen)
	})
	validatePressureGaps(t, boiler.Reads)
	baseline := slices.IndexFunc(boiler.Reads, func(v boilerRead) bool {
		return v.Row == pressureRow && v.Class == "value_opcode_echo" && v.FinalOK
	})
	if baseline < 0 {
		t.Fatal("compared zero indexed pressure rows: missing successful baseline")
	}
	var count int
	for _, v := range boiler.Reads {
		if v.Row != pressureRow {
			continue
		}
		count++
		t.Run(v.Case, func(t *testing.T) {
			t.Parallel()
			t.Run("cold", func(t *testing.T) { checkPressure(t, frozen, v, nil) })
			if !v.FinalOK {
				t.Run("retained", func(t *testing.T) { checkPressure(t, frozen, v, &boiler.Reads[baseline]) })
			}
		})
	}
	if count == 0 {
		t.Fatal("compared zero indexed rows")
	}
	t.Logf("%s: %d recorded cases", pressureRow, count)
}

func validatePressureGaps(t *testing.T, vectors []boilerRead) {
	t.Helper()
	report := loadJSON[struct {
		Format string
		Paired []json.RawMessage `json:"paired_differences"`
		Gaps   []struct {
			Row, Vector, Field, Old, Factory, Production string
		} `json:"factory_boundary_gaps"`
	}](t, "expected_differences.json")
	if report.Format != "ebusreg-row-replay-expected-differences/1" || len(report.Paired) != 0 {
		t.Fatal("expected documented boundary gaps and zero approved changes to paired values")
	}
	cases := make(map[string]bool)
	for _, v := range vectors {
		if v.Row == pressureRow && !v.FinalOK {
			cases[v.Case] = true
		}
	}
	seen := make(map[[2]string]bool)
	for _, gap := range report.Gaps {
		key := [2]string{gap.Vector, gap.Field}
		if gap.Row != pressureRow || !cases[gap.Vector] || seen[key] || gap.Factory != "unobservable" ||
			gap.Old == "" || gap.Production == "" || (gap.Field != "native_outcome" && gap.Field != "native_reason") {
			t.Fatalf("unexpected or incomplete boundary gap %+v", gap)
		}
		seen[key] = true
		t.Logf("%s / %s / %s: %s (%s)", gap.Row, gap.Vector, gap.Field, gap.Factory, gap.Production)
	}
	for id := range cases {
		if !seen[[2]string{id, "native_outcome"}] || !seen[[2]string{id, "native_reason"}] {
			t.Errorf("missing native outcome or reason boundary gap for %s", id)
		}
	}
}

func loadJSON[T any](t *testing.T, path string) T {
	t.Helper()
	return decodeJSON[T](t, readFile(t, path))
}

func decodeJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func loadFrozenSession(t *testing.T) frozenSession {
	t.Helper()
	root, rootSet := os.LookupEnv("QQ01_ROOT")
	session, sessionSet := os.LookupEnv("QQ01_SESSION")
	if !rootSet && !sessionSet {
		// The package test replays the committed per-selector vectors. A
		// provisioned acceptance run also compares the indexed public fields.
		record := loadJSON[struct {
			Acquisitions []struct {
				rowExchange
				Class, Step string
			}
		}](t, "../vaillant/input/testdata/session/poller-full-site/native.json")
		var result frozenSession
		for _, frame := range record.Acquisitions {
			exchange := sessionExchange{rowExchange: frame.rowExchange, Data: frame.Request, Step: frame.Step}
			switch frame.Class {
			case "acquisition":
				result.Acquisitions = append(result.Acquisitions, exchange)
			case "send":
				result.Sends = append(result.Sends, exchange)
			}
		}
		if len(result.Acquisitions) == 0 {
			t.Fatal("committed native record contains zero acquisitions")
		}
		t.Log("QQ01_ROOT and QQ01_SESSION are unset; running committed vectors without indexed session digest checks")
		return result
	}
	const prefix = "acceptance/vectors/"
	if !filepath.IsAbs(root) || !filepath.IsLocal(session) || !strings.HasPrefix(session, prefix+"current/sessions/vaillant/") {
		t.Fatal("set QQ01_ROOT to the absolute reference root and QQ01_SESSION to the indexed Vaillant session path")
	}
	index := loadJSON[struct {
		Vectors []struct {
			Path, Role, Reference, SHA256 string
		}
	}](t, filepath.Join(root, prefix, "index.json"))
	verify := func(path, role string) ([]byte, string) {
		t.Helper()
		var digest string
		for _, v := range index.Vectors {
			if v.Path == strings.TrimPrefix(path, prefix) && v.Role == role && v.Reference == "current" {
				if digest != "" {
					t.Fatalf("duplicate current %s entry for %s", role, path)
				}
				digest = v.SHA256
			}
		}
		data := readFile(t, filepath.Join(root, path))
		if actual := fmt.Sprintf("%x", sha256.Sum256(data)); actual != digest {
			t.Fatalf("%s differs from its indexed %s digest", path, role)
		}
		return data, digest
	}
	_, digest := verify(session, "input")
	data, _ := verify(filepath.Join(filepath.Dir(session), "output.json"), "expected-output")
	result := decodeJSON[frozenSession](t, data)
	if result.InputDigest != digest || len(result.Acquisitions) == 0 {
		t.Fatal("frozen output is not bound to the indexed input or has zero acquisitions")
	}
	t.Log("verified indexed Vaillant input and frozen output digests")
	return result
}

type replayRegistry struct {
	mu      sync.Mutex
	methods map[semdriver.MemberID]semdriver.NativeMethod
	readers map[semdriver.MemberID]semdriver.NativeReader
	view    semdriver.ViewSpec
}

func (*replayRegistry) Root() semdriver.NodeRef {
	return semdriver.NodeRef{Bridge: "replay", ID: "replay"}
}

func (r *replayRegistry) Node(spec semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{Bridge: "replay", ID: semreg.ResourceID(spec.Local)}, nil
}

func (r *replayRegistry) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, invoke semdriver.NativeMethod) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.methods[spec.Local] = invoke
	return nil
}

func (r *replayRegistry) method(id semdriver.MemberID) semdriver.NativeMethod {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.methods[id]
}

func (r *replayRegistry) ReadMember(_ semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	if r.readers[spec.Local] != nil {
		return fmt.Errorf("duplicate member %s", spec.Local)
	}
	r.readers[spec.Local] = read
	return nil
}

func (r *replayRegistry) View(spec semdriver.ViewSpec) error {
	r.view = spec
	return nil
}

type replaySession struct {
	reg *replayRegistry
}

func (s replaySession) Native() semdriver.NativeRegistry           { return s.reg }
func (replaySession) SemanticInput() semdriver.SemanticInput       { return nil }
func (replaySession) ScopedOperations() semdriver.ScopedOperations { return nil }
func (replaySession) Calendar() semdriver.Calendar                 { return nil }
func (replaySession) Publisher() semdriver.Publisher               { return replayPublisher{} }
func (replaySession) Prepare(mutate func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	// The registry fixture acknowledges the batch without applying it to a
	// kernel. Give the fixture's batches a stamp so the publisher can hand
	// off its native device registrations.
	batch := semreg.PublicationBatch{
		AssetID: "replay", SourceID: "replay", SourceEpochID: "replay",
		BatchDigest: semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("row replay publication fixture")))),
	}
	mutate(&batch)
	return batch, nil
}
func (replaySession) RegisterExecutor(semdriver.SettingRoute, semdriver.Executor) (func(), error) {
	return nil, fmt.Errorf("no executor registration in this session")
}

// Acknowledge native publications so the owner can register its device
// methods. No operator links or setting authority are supplied.
type replayPublisher struct{}

func (replayPublisher) Begin(context.Context) (semdriver.PublicationTransaction, error) {
	return replayTransaction{}, nil
}

type replayTransaction struct {
	semdriver.PublicationTransaction
}

func (replayTransaction) OperatorLinks([]semreg.NativeBinding) []semreg.IdentityLink { return nil }
func (replayTransaction) Stage(semreg.PublicationBatch) error                        { return nil }
func (replayTransaction) Commit(context.Context) error                               { return nil }
func (replayTransaction) Abort(context.Context) error                                { return nil }

func startFactory(t *testing.T, ctx context.Context, source byte, wire *replayWire, inventory ...registry.DeviceInfo) *replayRegistry {
	t.Helper()
	busCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
	bus.Run(busCtx)
	devices := registry.NewDeviceRegistry(nil)
	for _, device := range inventory {
		devices.Register(device)
	}
	factory := driver.NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Registry: devices, Bus: bus, Transport: wire}, nil
	})
	transport, err := json.Marshal(map[string]byte{"scan_source": source})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := factory.Plan(semdriver.Config{
		Instance: "replay", Enabled: true, Transport: transport,
		Options: json.RawMessage(`{"request_timeout":"250ms","read_breaker_failure_budget":10}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("factory plan: %v, %v", plans, err)
	}
	instance, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	native := &replayRegistry{readers: make(map[semdriver.MemberID]semdriver.NativeReader), methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
	if err := instance.Start(ctx, replaySession{reg: native}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closed := instance.Stop(ctx); !closed.Confirmed || closed.Err != nil {
			t.Errorf("stop factory: %+v", closed)
		}
	})
	return native
}

func checkPressure(t *testing.T, frozen frozenSession, vector boilerRead, baseline *boilerRead) {
	t.Helper()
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
			if field.Member.Local == "boiler_state.water_pressure" {
				unit = field.Unit
			}
		}
	}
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
	want := vector.Final
	wantSends := len(vector.Attempts)
	if baseline != nil {
		assertRead(t, ctx, reg, "boiler_state.water_pressure", baseline.Final)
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
		want, wantSends = baseline.Final, wantSends+len(baseline.Attempts)
	}
	if n := wire.count(key); n != wantSends {
		t.Fatalf("pressure sent %d times, want %d", n, wantSends)
	}
	assertRead(t, ctx, reg, "boiler_state.water_pressure", want)
	if vector.FinalOK == bytes.Equal(vector.Final, []byte("null")) {
		t.Fatal("inconsistent recorded value and outcome")
	}
	t.Logf("case %s compared request count, retained value and unit (prior value: %t)", vector.Case, baseline != nil)
}

// The selector inventory supplies the old snapshot field names. The view
// schema is only used to locate those fields; each expected value comes from
// the recorded case.
func compareBoilerFields(t *testing.T, vectors []boilerRead) {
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
			if n := wire.count(v.Attempts[0].key()); n == 0 {
				t.Fatalf("no acquisition for %s", v.Row)
			}
			assertRead(t, ctx, reg, rowMember[v.Row], v.Final)
		})
	}
}

func compareBoilerFallback(t *testing.T, vectors []boilerRead, frozen frozenSession) {
	t.Helper()
	const row = "b509.boiler_b509_flowset_hc_max_c_fallback"
	for _, v := range vectors {
		if v.Row != row || v.Class != "value_opcode_echo" {
			continue
		}
		t.Run(v.Case, func(t *testing.T) {
			if len(v.Attempts) < 2 {
				t.Fatal("no recorded primary and fallback exchanges")
			}
			fallback := v.Attempts[len(v.Attempts)-1]
			if fallback.Reply == nil || !v.FinalOK {
				t.Fatal("no successful recorded fallback exchange")
			}
			wire := boilerBus(t, frozen, fallback.Source)
			primary := v.Attempts[0].key()
			wire.respond[primary] = scriptReplies(t, primary, v.Attempts[:len(v.Attempts)-1])
			wire.replies[fallback.key()] = hexBytes(t, *fallback.Reply)
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			t.Cleanup(cancel)
			reg := startFactory(t, ctx, fallback.Source, wire,
				registry.DeviceInfo{Address: fallback.Target, Manufacturer: "Vaillant", DeviceID: "BAI00"})
			const ceiling = "boiler_config.maximum_heating_flow_temperature_setpoint"
			waitMember(t, ctx, reg, ceiling, func(value []byte) bool {
				return !bytes.Equal(value, []byte("null"))
			})
			if wire.count(primary) != len(v.Attempts)-1 || wire.count(fallback.key()) != 1 {
				t.Fatal("primary register rejection did not follow the recorded fallback sequence")
			}
			assertRead(t, ctx, reg, ceiling, v.Final)
		})
		return
	}
	t.Fatal("missing recorded boiler fallback case")
}

func waitMember(t *testing.T, ctx context.Context, reg *replayRegistry, id semdriver.MemberID, ready func([]byte) bool) {
	t.Helper()
	read := reg.readers[id]
	if read == nil {
		t.Fatalf("missing retained member %s", id)
	}
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		raw, err := read(ctx)
		if err == nil && ready(raw) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s did not publish: %s (%v)", id, raw, err)
		case <-tick.C:
		}
	}
}

func compareCatalogues(t *testing.T, frozen frozenSession) {
	t.Helper()
	const source, target = 113, 8
	wire := boilerBus(t, frozen, source)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	reg := startFactory(t, ctx, source, wire,
		registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: t.Name()})
	guard := waitMethod(t, ctx, reg, "decode_b517_local_guard")
	vectors := loadJSON[[]struct {
		ID, State         string
		Input             json.RawMessage
		Eligible          *bool
		False, Incomplete []string
	}](t, "../../catalog/vaillant/testdata/ab11aq11_b517_local_guard.json")
	if len(vectors) == 0 {
		t.Fatal("no local guard specification vectors")
	}
	for _, v := range vectors {
		t.Run(v.ID, func(t *testing.T) {
			raw, err := guard(ctx, v.Input)
			if err != nil {
				t.Fatal(err)
			}
			actual := decodeJSON[map[string]json.RawMessage](t, raw)
			if string(actual["state"]) != fmt.Sprintf("%q", v.State) {
				t.Errorf("guard state %s, expected %s", actual["state"], v.State)
			}
			checkGuardPredicates(t, actual["results"], v.Eligible, v.False, v.Incomplete)
			for key, before := range decodeJSON[map[string]any](t, v.Input) {
				if after, present := actual[key]; !present || !reflect.DeepEqual(before, decodeJSON[any](t, after)) {
					t.Errorf("guard did not retain %s", key)
				}
			}
			if string(actual["physical"]) != `"Unknown"` || string(actual["qualified"]) != "false" {
				t.Errorf("guard changed its physical or qualification disposition: %s", raw)
			}
		})
	}
	decode := waitMethod(t, ctx, reg, "decode_vaillant_catalogue")
	// The specification cases assert selection, byte retention and the
	// projection field at the registered method boundary.
	for _, v := range []struct {
		name, logical string
		subselector   *byte
		field, value  string
	}{
		{"B503_history_empty", "b5030100ffffffffffffff", bytePtr(2), "state", `"no-item"`},
		{"B503_history_short", "b5030100", bytePtr(2), "state", `"unknown-branch"`},
		{"B507_load", "b5070980", bytePtr(0x31), "percent", "-64"},
		{"B507_neighbour", "b5070980", bytePtr(0), "", ""},
		{"B516_statistics", "b51610020000030400000050c347aa", nil, "value_kwh", "100"},
		{"B516_unknown_period", "b516100a0000030400000050c347", nil, "grade", `"Hypothesis"`},
	} {
		t.Run(v.name, func(t *testing.T) {
			logical := hexBytes(t, v.logical)
			args, err := json.Marshal(map[string]any{
				"primary": logical[0], "secondary": logical[1], "operation": logical[2],
				"logical": logical, "subselector": v.subselector,
			})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := decode(ctx, args)
			if err != nil {
				t.Fatal(err)
			}
			result := decodeJSON[struct {
				Found  bool
				Raw    []byte
				Decode map[string]json.RawMessage
			}](t, raw)
			if !bytes.Equal(result.Raw, logical) || result.Found != (v.field != "") ||
				string(result.Decode[v.field]) != v.value {
				t.Errorf("catalogue result %s", raw)
			}
		})
	}
	if len(wire.writes()) != 0 {
		t.Fatal("catalogue methods sent writes")
	}
}

func checkGuardPredicates(t *testing.T, data json.RawMessage, eligible *bool, falseFlags, incomplete []string) {
	t.Helper()
	predicates := decodeJSON[map[string]struct {
		State, Grade string
		Raw          json.RawMessage
		Flags        struct{ Value bool }
	}](t, data)
	if len(predicates) != 8 {
		t.Fatalf("guard returned %d predicates, want 8", len(predicates))
	}
	for name, p := range predicates {
		state := "complete"
		if slices.Contains(incomplete, name) {
			state = "incomplete"
		}
		value := !slices.Contains(falseFlags, name)
		if name == "eligible" && eligible != nil {
			value = *eligible
		}
		if p.State != state || p.Flags.Value != value || p.Grade != "Hypothesis" || p.Raw == nil {
			t.Errorf("guard predicate %s: %+v, want %s and %t", name, p, state, value)
		}
	}
}

func bytePtr(b byte) *byte { return &b }

func compareControllerFields(t *testing.T, frozen frozenSession) {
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
		compareControllerViews(t, ctx, reg, frozen)
	})
	t.Run("room_humidity_limit_maximum", func(t *testing.T) {
		if frozen.InputDigest == "" {
			t.Skip("recorded write comparison requires QQ01_ROOT and QQ01_SESSION")
		}
		compareControllerWrite(t, ctx, reg, wire, frozen, false)
	})
	t.Run("indexed_write_gaps", func(t *testing.T) {
		checkIndexedWriteGaps(t, ctx, reg)
	})
	t.Run("B555_registered_writes", func(t *testing.T) {
		compareScheduleWrites(t, ctx, reg, wire, frozen)
	})
	t.Run("qualified_humidity_write", func(t *testing.T) {
		t.Parallel()
		wire := sessionBus(t, frozen)
		// A separate synthetic reply carries the four-byte qualified header
		// and a different value so the first readback must fail.
		wire.replies[requestKey{source, target, 0xb5, 0x24, "020000000e00"}] = hexBytes(t, "03000e003c00")
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		reg := startFactory(t, ctx, source, wire, inventory...)
		compareControllerWrite(t, ctx, reg, wire, frozen, true)
	})
}

func compareControllerViews(t *testing.T, ctx context.Context, reg *replayRegistry, frozen frozenSession) {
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
			step := "refresh_fm5"
			if plane.root == "DHW" {
				step = "startup_discovery"
			}
			old := frozen.record(t, plane.root, plane.field, step)
			var values map[string]json.RawMessage
			waitMember(t, ctx, reg, plane.reader, func(raw []byte) bool {
				values = decodeJSON[map[string]json.RawMessage](t, raw)
				probe := values[plane.marker]
				return len(probe) > 0 && !bytes.Equal(probe, []byte("null"))
			})
			compareViewFields(t, values, fields[plane.record], old, fields["system_config_bound"])
		})
	}
	t.Run("retained_controller_records", func(t *testing.T) {
		compareControllerRecords(t, ctx, reg, frozen, fields)
	})
}

func compareControllerRecords(t *testing.T, ctx context.Context, reg *replayRegistry, frozen frozenSession, fields map[string]map[string]string) {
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
			var observed, recorded json.RawMessage
			for _, event := range frozen.PublicOutputs {
				if event.Step == root.step {
					recorded = event.MCP[root.oldName]
				}
			}
			if len(recorded) == 0 || bytes.Equal(recorded, []byte("null")) {
				t.Fatal("frozen plane is absent")
			}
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
			compareViewShape(t, string(root.reader), viewTypes[root.reader], observed, recorded, viewTypes, fields)
		})
	}
}

func compareViewShape(t *testing.T, path string, shape semdriver.ViewType, got, want json.RawMessage,
	types map[semdriver.MemberID]semdriver.ViewType, fields map[string]map[string]string) {
	t.Helper()
	if bytes.Equal(got, []byte("null")) || bytes.Equal(want, []byte("null")) || (!shape.Record && !shape.List) {
		if !reflect.DeepEqual(decodeJSON[any](t, got), decodeJSON[any](t, want)) {
			t.Errorf("%s emitted %s, recorded %s", path, got, want)
		}
		return
	}
	if shape.List {
		current, old := decodeJSON[[]json.RawMessage](t, got), decodeJSON[[]json.RawMessage](t, want)
		if len(current) != len(old) {
			t.Errorf("%s has %d records, recorded %d", path, len(current), len(old))
			return
		}
		shape.List = false
		for i := range current {
			compareViewShape(t, fmt.Sprintf("%s[%d]", path, i), shape, current[i], old[i], types, fields)
		}
		return
	}
	current := decodeJSON[map[string]json.RawMessage](t, got)
	old := decodeJSON[map[string]json.RawMessage](t, want)
	compared := 0
	names := make([]string, 0, len(fields[shape.Name]))
	for name := range fields[shape.Name] {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		oldField, paired := old[fields[shape.Name][name]]
		if !paired {
			continue
		}
		compared++
		childPath := path + "." + name
		if current[name] == nil {
			t.Errorf("%s disappeared from the factory view", childPath)
			continue
		}
		compareViewShape(t, childPath, types[semdriver.MemberID(shape.Name+"."+name)], current[name], oldField, types, fields)
	}
	if compared == 0 {
		t.Errorf("%s compared zero paired fields", path)
	}
}

func checkIndexedWriteGaps(t *testing.T, ctx context.Context, reg *replayRegistry) {
	t.Helper()
	waitMethod(t, ctx, reg, "ebusreg.operation.room_humidity_limit_maximum")
	gaps := map[semdriver.MemberID]string{
		"ebusreg.operation.boiler_installer_menu":         "B509 value semantics",
		"ebusreg.operation.circuit_special_function_mode": "B524 circuit write selector",
		"ebusreg.operation.zone_holiday_start_date":       "start-date inverse",
		"ebusreg.operation.zone_holiday_end_date":         "end-date inverse",
		"ebusreg.operation.zone_holiday_start_clock_time": "start-time inverse",
		"ebusreg.operation.zone_holiday_end_clock_time":   "end-time inverse",
		"thermal.operation.set_zone_mode":                 "family-specific mode semantics",
		"thermal.operation.set_dhw_mode":                  "DHW instance",
		"thermal.operation.set_dhw_temperature":           "DHW temperature inverse",
	}
	index := string(readFile(t, "../ebus_factory_index.go"))
	for _, name := range strings.Fields(index) {
		id := semdriver.MemberID(name)
		if reason := gaps[id]; reason != "" {
			if reg.method(id) != nil {
				t.Errorf("registered %s despite unresolved %s", id, reason)
			}
			t.Logf("%s: no registered method, #578 %s", id, reason)
			delete(gaps, id)
		}
	}
	if len(gaps) != 0 {
		t.Errorf("expected gaps absent from the source index: %v", gaps)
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

func compareScheduleWrites(t *testing.T, ctx context.Context, reg *replayRegistry, wire *replayWire, frozen frozenSession) {
	t.Helper()
	for _, v := range []struct {
		step          string
		method        semdriver.MemberID
		args, invalid string
	}{
		{"write_zone_time_program", "ebus_v1_semantic_schedules_set_zone_time_program",
			`{"zone":0,"weekday":2,"slots":[{"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0,"temperature_c":20.5}]}`,
			`{"zone":0,"weekday":2,"slots":[{"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0}]}`},
		{"write_dhw_time_program", "ebus_v1_semantic_schedules_set_dhw_time_program",
			`{"weekday":6,"slots":[{"start_hour":7,"start_minute":0,"end_hour":9,"end_minute":30}]}`,
			`{"zone":0,"weekday":6,"slots":[{"start_hour":7,"start_minute":0,"end_hour":9,"end_minute":30}]}`},
	} {
		t.Run(v.step, func(t *testing.T) {
			want := frozen.writeKey(t, v.step)
			wire.mu.Lock()
			wire.replies[want] = []byte{0}
			wire.mu.Unlock()
			invoke := waitMethod(t, ctx, reg, v.method)
			before := len(wire.writes())
			if _, err := invoke(ctx, []byte(v.invalid)); err == nil || len(wire.writes()) != before {
				t.Fatalf("rejected argument sent or passed: %v", err)
			}
			raw, err := invoke(ctx, []byte(v.args))
			if err != nil {
				t.Fatal(err)
			}
			result := decodeJSON[struct {
				Success bool
				Slots   []struct {
					Accepted bool
					Index    int `json:"slot_index"`
					Code     int `json:"error_code"`
				} `json:"slot_results"`
			}](t, raw)
			if !result.Success || len(result.Slots) != 1 || !result.Slots[0].Accepted ||
				result.Slots[0].Index != 0 || result.Slots[0].Code != 0 {
				t.Errorf("schedule outcome %s differs from recorded accepted slot 0", raw)
			}
			if got := wire.writes()[before:]; !reflect.DeepEqual(got, []requestKey{want}) {
				t.Errorf("sent %v, frozen send %v", got, want)
			}
		})
	}
}

func compareControllerWrite(t *testing.T, ctx context.Context, reg *replayRegistry, wire *replayWire, frozen frozenSession, qualified bool) {
	t.Helper()
	const step = "write_system_config"
	send := frozen.writeKey(t, step)
	read := requestKey{send.source, send.target, send.primary, send.secondary, "020000000e00"}
	invoke := waitMethod(t, ctx, reg, "ebusreg.operation.room_humidity_limit_maximum")
	waitMember(t, ctx, reg, "system_config.room_humidity_limit_maximum", func(raw []byte) bool {
		return bytes.Equal(raw, []byte("60"))
	})
	initialWrites := len(wire.writes())
	for _, input := range []string{`{"value":"101"}`, `{"field":"installer_access_code","value":"55"}`} {
		if _, err := invoke(ctx, []byte(input)); err == nil || len(wire.writes()) != initialWrites {
			t.Fatalf("invalid input %s: result %v, writes %v", input, err, wire.writes()[initialWrites:])
		}
	}
	if !qualified {
		i := slices.IndexFunc(frozen.Outcomes, func(outcome sessionOutcome) bool { return outcome.Step == step })
		if i < 0 || !frozen.Outcomes[i].WriterResult.Success || frozen.Outcomes[i].WriterResult.Error != "" {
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
		if got := wire.writes()[initialWrites:]; !slices.Equal(got, []requestKey{send}) || err != nil ||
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

func sessionBus(t *testing.T, frozen frozenSession) *replayWire {
	t.Helper()
	wire := &replayWire{replies: make(map[requestKey][]byte), seen: make(map[requestKey]int)}
	for _, frame := range frozen.Sends {
		if frame.Reply != nil {
			frame.Request = frame.Data
			wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
		}
	}
	for _, frame := range frozen.Acquisitions {
		if frame.Reply == nil || strings.HasPrefix(frame.Step, "write_") {
			continue
		}
		frame.Request = frame.Data
		wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
	}
	return wire
}

func compareBoilerWrites(t *testing.T, vectors []boilerWrite, frozen frozenSession) {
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
			if err != nil || string(got) != c.result {
				t.Fatalf("operation returned %s (%v), want %s", got, err, c.result)
			}
			if writes := wire.writes(); !reflect.DeepEqual(writes, []requestKey{send}) {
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

func waitMethod(t *testing.T, ctx context.Context, reg *replayRegistry, name semdriver.MemberID) semdriver.NativeMethod {
	t.Helper()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		if method := reg.method(name); method != nil {
			return method
		}
		select {
		case <-ctx.Done():
			t.Fatalf("factory did not register method %s", name)
		case <-tick.C:
		}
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

type scriptReply struct {
	data []byte
	err  error
}

func scriptReplies(t *testing.T, key requestKey, attempts []rowExchange) []scriptReply {
	t.Helper()
	var replies []scriptReply
	for _, attempt := range attempts {
		if got := attempt.key(); got != key {
			t.Fatalf("recorded request changed within case: %v != %v", got, key)
		}
		var reply scriptReply
		if attempt.SendError != "" {
			reply.err = errors.New(attempt.SendError)
		}
		if attempt.Reply != nil {
			reply.data = hexBytes(t, *attempt.Reply)
		}
		replies = append(replies, reply)
	}
	return replies
}

func hexBytes(t *testing.T, data string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func waitBoilerView(t *testing.T, ctx context.Context, reg *replayRegistry, ready func(json.RawMessage) bool) {
	t.Helper()
	waitMember(t, ctx, reg, "boiler_status.state", func(raw []byte) bool { return ready(raw) })
}

func assertRead(t *testing.T, ctx context.Context, reg *replayRegistry, id semdriver.MemberID, want json.RawMessage) {
	t.Helper()
	read := reg.readers[id]
	if read == nil {
		t.Fatalf("missing retained member %s", id)
	}
	got, err := read(ctx)
	if err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	if !reflect.DeepEqual(decodeJSON[any](t, got), decodeJSON[any](t, want)) {
		t.Errorf("%s emitted %s, recorded %s", id, got, want)
	}
}

type replayWire struct {
	mu                sync.Mutex
	pending, frame    []byte
	escaped, complete bool
	replies           map[requestKey][]byte
	respond           map[requestKey][]scriptReply
	readError         error
	seen              map[requestKey]int
	written           []requestKey
}

func (w *replayWire) ReadByte() (byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		if w.readError != nil {
			err := w.readError
			w.readError = nil
			return 0, err
		}
		return 0, buserrors.ErrTimeout
	}
	b := w.pending[0]
	w.pending = w.pending[1:]
	return b, nil
}

func (w *replayWire) Write(payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, symbol := range payload {
		w.pending = append(w.pending, symbol)
		w.feed(symbol)
	}
	return len(payload), nil
}

func (w *replayWire) StartArbitration(byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frame, w.escaped, w.complete = w.frame[:0], false, false
	return nil
}

func (*replayWire) ArbitrationSendsSource() bool { return false }
func (*replayWire) Close() error                 { return nil }

func (w *replayWire) writes() []requestKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]requestKey(nil), w.written...)
}

func (w *replayWire) count(key requestKey) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[key]
}

func (w *replayWire) feed(symbol byte) {
	if symbol == protocol.SymbolSyn {
		w.frame, w.escaped, w.complete = w.frame[:0], false, false
		return
	}
	if w.complete {
		return
	}
	if w.escaped {
		w.escaped = false
		if symbol == 0 {
			symbol = protocol.SymbolEscape
		} else {
			symbol = protocol.SymbolSyn
		}
	} else if symbol == protocol.SymbolEscape {
		w.escaped = true
		return
	}
	w.frame = append(w.frame, symbol)
	if len(w.frame) < 6 || len(w.frame) != 6+int(w.frame[4]) {
		return
	}
	w.complete = true
	frame := w.frame
	key := requestKey{frame[0], frame[1], frame[2], frame[3], hex.EncodeToString(frame[5 : len(frame)-1])}
	if key.secondary == 9 && strings.HasPrefix(key.data, "0e") ||
		key.secondary == 0x24 && strings.HasPrefix(key.data, "0201") ||
		key.secondary == 0x55 && strings.HasPrefix(key.data, "a6") {
		w.written = append(w.written, key)
	}
	reply := w.replies[key]
	attempt := w.seen[key]
	w.seen[key]++
	if script, scripted := w.respond[key]; scripted {
		reply = nil
		if attempt < len(script) {
			if script[attempt].err != nil {
				w.readError = script[attempt].err
				return
			}
			reply = script[attempt].data
		}
	}
	if reply == nil {
		w.pending = append(w.pending, protocol.SymbolSyn)
		return
	}
	segment := append([]byte{byte(len(reply))}, reply...)
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, b := range append(segment, protocol.CRC(segment)) {
		switch b {
		case protocol.SymbolEscape:
			w.pending = append(w.pending, protocol.SymbolEscape, 0)
		case protocol.SymbolSyn:
			w.pending = append(w.pending, protocol.SymbolEscape, 1)
		default:
			w.pending = append(w.pending, b)
		}
	}
}
