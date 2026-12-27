package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/providers/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const instanceMethodsKey = "methods"

var instanceMethodNames = []string{
	"invoke",
	"set_boiler_config", "set_circuit_config", "set_circulation_time_program", "set_dhw_time_program", "set_silent_time_program",
	"set_system_config", "set_zone_config", "set_zone_time_program",
	"vaillant_capabilities", "vaillant_error_history", "vaillant_errors", "vaillant_errors_history",
	"vaillant_live_monitor", "vaillant_live_monitor_session", "vaillant_service_current", "vaillant_service_history",
}

// methodSite is the synthetic installation that the old GraphQL behaviour was recorded against.
type methodSite struct {
	mode      string
	registers map[string][]byte
	timers    map[string][]byte
	devices   []byte
	// records holds the history indexes that answer with a record of the category form.
	records map[byte][]byte
	hold    func(protocol.Frame)
	// route runs before the router hands a request of the instance to the bus.
	route        func()
	routeContext func(context.Context)
}

func (s *methodSite) reply(frame protocol.Frame) []byte {
	data := frame.Data
	if !slices.Contains(s.devices, frame.Target) {
		return nil
	}
	if s.hold != nil {
		s.hold(frame)
	}
	switch frame.Secondary {
	case 0x04, 0x05:
		if frame.Primary == 0xb5 && s.mode != "refuse write" {
			return append(slices.Clone(data), 0x01, 0x42, 0x03, 0x44, 0x05, 0x46, 0x07)
		}
		return nil
	case 0x24:
		if len(data) < 6 {
			return []byte{data[0], 6, 0, 24, 0}
		}
		key := string(data[2:6])
		if data[1] == 1 {
			return s.write(key, data[6:], []byte{0})
		}
		return s.read([]byte{3, data[2], data[4], data[5]}, key, []byte{0, 0, 0, 0})
	case 0x09:
		if data[0] == 0x0e {
			return s.write(string(data[1:3]), data[3:], []byte{})
		}
		return s.read(nil, string(data[1:3]), []byte{0, 0})
	case 0x55:
		return s.schedule(data)
	case 0x03:
		return s.monitor(data)
	}
	return []byte{0}
}

func (s *methodSite) write(key string, value, accepted []byte) []byte {
	switch s.mode {
	case "refuse write":
		return nil
	case "stuck":
	default:
		s.registers[key] = slices.Clone(value)
	}
	return accepted
}

func (s *methodSite) read(header []byte, key string, value []byte) []byte {
	if stored, ok := s.registers[key]; ok {
		value = stored
	}
	switch s.mode {
	case "refuse read":
		return nil
	case "short reply":
		return []byte{3}
	case "other selector":
		if len(header) != 0 {
			header[2]++
		}
	}
	return append(slices.Clone(header), value...)
}

func (s *methodSite) schedule(data []byte) []byte {
	key := string(data[1:3])
	switch data[0] {
	case 0xa3:
		return []byte{0, 1, 10, 10, 1, 1, 5, 30, 0}
	case 0xa4:
		return []byte{0, 1, 1, 1, 1, 1, 1, 1, 0, 0}
	case 0xa5:
		if slot, ok := s.timers[key]; ok {
			return append([]byte{0}, slot...)
		}
		return []byte{0, 0, 0, 24, 0, 200, 0}
	}
	switch s.mode {
	case "refuse write":
		return nil
	case "refuse slot":
		return []byte{6}
	case "stuck":
	default:
		s.timers[key] = slices.Clone(data[6:])
	}
	return []byte{0}
}

func (s *methodSite) monitor(data []byte) []byte {
	slots := []byte{0xff, 0xff, data[1], 0, 0, 0, 0xff, 0xff, 0x19, 0x01}
	switch {
	case s.mode == "refuse read":
		return nil
	case s.mode == "short b503", s.mode == "stop at 2" && len(data) == 3 && data[2] == 2:
		return []byte{1}
	case data[0] == 0 && data[1] == 3:
		return []byte{0xab, 0x01}
	case data[0] == 0:
		return slots
	case len(data) == 3 && s.records[data[2]] != nil:
		return s.records[data[2]]
	case len(data) == 3:
		return append([]byte{data[2]}, slots...)
	}
	return append([]byte{6}, slots...)
}

// methodRegistry is the tree registry of one instance that also keeps the root-node methods for direct calls.
type methodRegistry struct {
	*tree.InstanceRegistry
	methods map[string]semdriver.NativeMethod
	// enter runs at the entry of a root-node method that the tree calls.
	enter func()
}

func (r *methodRegistry) Method(node semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) error {
	return r.InstanceRegistry.Method(node, spec, r.recordMethod(node, spec, method))
}

func (r *methodRegistry) MethodWithTypedBinding(node semdriver.NodeRef, spec semdriver.MethodSpec, manual semdriver.NativeMethod, typed semdriver.TypedCallBinding) error {
	return r.InstanceRegistry.MethodWithTypedBinding(node, spec, r.recordMethod(node, spec, manual), typed)
}

func (r *methodRegistry) recordMethod(node semdriver.NodeRef, spec semdriver.MethodSpec, method semdriver.NativeMethod) semdriver.NativeMethod {
	if node == r.Root() {
		r.methods[string(spec.Local)] = method
		registered := method
		method = func(ctx context.Context, data []byte) ([]byte, error) {
			if r.enter != nil {
				r.enter()
			}
			return registered(ctx, data)
		}
	}
	return method
}

type methodFixture struct {
	built    *instance
	site     *methodSite
	devices  *registry.DeviceRegistry
	tree     *tree.Tree
	registry *methodRegistry
}

func newMethodFixture(t *testing.T, regulators []byte, device string) *methodFixture {
	t.Helper()
	f := &methodFixture{
		site:    &methodSite{registers: map[string][]byte{}, timers: map[string][]byte{}, devices: append([]byte{0x08}, regulators...)},
		devices: registry.NewDeviceRegistry(vaillant.Default()),
		tree:    newOwnedCaptureTree(t),
	}
	f.devices.Register(registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "BAI00", HardwareVersion: "7603"})
	for _, address := range regulators {
		f.devices.Register(registry.DeviceInfo{Address: address, Manufacturer: "Vaillant", DeviceID: device})
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &retainedCallsWire{reply: f.site.reply}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		bus.Run(ctx)
		return owner.Substrate{Bus: bus, Transport: wire, Registry: f.devices, Router: router.NewBusEventRouter(siteRouterBus{bus, f.site})}, nil
	})
	if err := f.tree.Registry.Reserve(semdriver.Namespace{Owner: Kind, Key: "ebusreg"}, []semdriver.InstanceKey{instanceMethodsKey}); err != nil {
		t.Fatal(err)
	}
	f.start(t, factory, 1)
	return f
}

// start constructs and starts the instance of one tree generation. It replaces a stopped earlier one.
func (f *methodFixture) start(t *testing.T, factory *Factory, generation uint64) {
	t.Helper()
	built := constructRetainedCalls(t, factory, instanceMethodsKey, 0x31)
	awaitFactoryAdmission(t, built)
	bound, err := f.tree.Registry.Bind("ebusreg", built.key, generation)
	if err != nil {
		t.Fatal(err)
	}
	f.built = built
	f.registry = &methodRegistry{InstanceRegistry: bound, methods: map[string]semdriver.NativeMethod{}}
	if err := built.Start(context.Background(), lentBusTreeSession{registry: f.registry}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })
}

func (f *methodFixture) admit(t *testing.T, source, companion byte) {
	t.Helper()
	admitFactoryInstance(t, f.built, source, companion)
	if err := f.built.RunRefreshStep(context.Background(), "discovery"); err != nil {
		t.Fatal(err)
	}
	retainedCallsFrames(f.built)
}

func (f *methodFixture) call(t *testing.T, method, arguments string) any {
	t.Helper()
	return callFixtureMethod(t, f.registry.methods[method], method, arguments)
}

func (f *methodFixture) recordedMethod(t *testing.T, method string) semdriver.NativeMethod {
	t.Helper()
	if method == "invoke" {
		cut, binding := f.bindTypedInvoke(t)
		return func(ctx context.Context, arguments []byte) ([]byte, error) {
			outcome, err := binding.Invoke(ctx, cut, arguments)
			if err != nil {
				return nil, err
			}
			if outcome.Error != "" {
				return nil, errors.New(outcome.Error)
			}
			return outcome.Native, nil
		}
	}
	return f.registry.methods[method]
}

func callFixtureMethod(t *testing.T, invoke semdriver.NativeMethod, method, arguments string) any {
	t.Helper()
	if invoke == nil {
		t.Fatalf("the instance root node has no method %s", method)
	}
	raw, err := invoke(context.Background(), []byte(arguments))
	if err != nil {
		t.Fatalf("%s %s: %v", method, arguments, err)
	}
	return decodeMethodJSON(t, string(raw))
}

func decodeMethodJSON(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	return value
}

// recordedResult is the native result that stands for one recorded GraphQL result.
// A B503 field failed with the text of a GraphQL error, which began with its code.
func recordedResult(recorded any) any {
	document, _ := recorded.(map[string]any)
	message, ok := document["graphql_error"].(string)
	if !ok {
		return recorded
	}
	code, _, _ := strings.Cut(strings.TrimPrefix(message, "b503mcp: "), ":")
	if strings.Contains(code, " ") {
		code = "INVALID_ARGUMENT"
	}
	return map[string]any{"error": map[string]any{"code": code, "message": message}}
}

type recordedMethodCall struct {
	method, name, mode, device string
	regulators                 []byte
	arguments, results         []string
	frames                     []string
}

func recordedMethodCalls(t *testing.T) []recordedMethodCall {
	t.Helper()
	var calls []recordedMethodCall
	for _, line := range strings.Split(strings.TrimSpace(recordedOldMethodBehaviour), "\n") {
		column := strings.Split(line, " | ")
		if len(column) != 8 {
			t.Fatalf("recorded line has %d columns: %s", len(column), line)
		}
		call := recordedMethodCall{
			method: column[0], name: column[1], mode: strings.Trim(column[2], "-"), device: column[4],
			arguments: strings.Split(column[5], " & "), results: strings.Split(column[7], " & "), frames: strings.Fields(column[6]),
		}
		for _, text := range strings.Split(column[3], ",") {
			address, err := strconv.ParseUint(text, 16, 8)
			if err != nil {
				t.Fatal(err)
			}
			call.regulators = append(call.regulators, byte(address))
		}
		calls = append(calls, call)
	}
	return calls
}

func TestInstanceMethodsMatchTheRecordedOldBehaviour(t *testing.T) {
	covered := map[string]bool{}
	for _, recorded := range recordedMethodCalls(t) {
		covered[recorded.method] = true
		t.Run(recorded.method+"/"+recorded.name, func(t *testing.T) {
			f := newMethodFixture(t, recorded.regulators, recorded.device)
			switch recorded.mode {
			case "unadmitted":
			case "stopped":
				f.built.Stop(context.Background())
			default:
				f.admit(t, 0x31, 0x36)
			}
			retainedCallsFrames(f.built)
			f.site.mode = recorded.mode
			for i, arguments := range recorded.arguments {
				got := callFixtureMethod(t, f.recordedMethod(t, recorded.method), recorded.method, arguments)
				want := recordedResult(decodeMethodJSON(t, recorded.results[i]))
				withoutEntries(t, recorded.method, got)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s returned\n%v, recorded\n%v", arguments, got, want)
				}
			}
			// Every frame, the read-back of a schedule write included, is sent when the call returns.
			var frames []string
			for _, frame := range retainedCallsFrames(f.built) {
				frames = append(frames, strings.ReplaceAll(frame, " ", "/"))
			}
			if !slices.Equal(frames, recorded.frames) {
				t.Errorf("sent %v, recorded %v", frames, recorded.frames)
			}
		})
	}
	for _, method := range instanceMethodNames {
		// The circulation and silent writes have no old field to compare with.
		if !covered[method] && method != "set_circulation_time_program" && method != "set_silent_time_program" {
			t.Errorf("no recorded behaviour of %s", method)
		}
	}
}

// withoutEntries takes the entry interpretation, which the old fields did not have, out of each error
// or history entry, so that the rest compares with the recording. It checks what it takes out.
func withoutEntries(t *testing.T, method string, result any) {
	t.Helper()
	category, listed := map[string]map[string]any{
		"vaillant_errors":          {"raw": 1.0, "grade": "Hypothesis"},
		"vaillant_error_history":   {"raw": 1.0, "grade": "Hypothesis"},
		"vaillant_errors_history":  {"raw": 1.0, "grade": "Hypothesis"},
		"vaillant_service_history": {"raw": 2.0, "grade": "Hypothesis", "label": "predictive maintenance"},
	}[method]
	if !listed {
		return
	}
	document := result.(map[string]any)
	entries := []any{document}
	if records, ok := document["records"].([]any); ok {
		entries = records
	}
	for _, value := range entries {
		entry := value.(map[string]any)
		slots, ok := entry["slots"].([]any)
		if !ok {
			continue // A failed call has no entry.
		}
		state := "no_item"
		if slices.ContainsFunc(slots, func(slot any) bool { return slot != nil }) {
			state = "code_only"
		}
		if entry["state"] != state || !reflect.DeepEqual(entry["category"], category) {
			t.Errorf("%s entry is %v of %v, want %s of %v", method, entry["state"], entry["category"], state, category)
		}
		delete(entry, "state")
		delete(entry, "category")
	}
}

// The history methods interpret the record that they just read, with one request for each record.
func TestInstanceHistoryMethodsSayWhatEachEntryHolds(t *testing.T) {
	const (
		failures    = `"category":{"raw":1,"grade":"Hypothesis"}`
		maintenance = `"category":{"raw":2,"grade":"Hypothesis","label":"predictive maintenance"}`
		slotless    = `"first_active_error":null,"slots":null,"grade":"Hypothesis"`
		absent      = `"state":"no_item","marker":0,"raw_hex":"00ffffffffffffff"`
		codeOnly    = `"state":"code_only","marker":1,"code":4660,"raw_hex":"01ffffffffff3412"`
		dated       = `"state":"calendar_components","marker":2,"code":281,"raw_hex":"0259233112261901","date":{` +
			`"minute":{"raw":89,"state":"candidate","value":59},"hour":{"raw":35,"state":"candidate","value":23},` +
			`"day":{"raw":49,"state":"candidate","value":31},"month":{"raw":18,"state":"candidate","value":12},` +
			`"year":{"raw":38,"state":"candidate","value":26}}`
		unnamed = `"marker":7,"raw_hex":"0700000000000100"`
	)
	entry := func(index int, category, parts string) string {
		return fmt.Sprintf(`{"index":%d,%s,%s,%s}`, index, slotless, category, parts)
	}
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	f.site.records = map[byte][]byte{
		0: {0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		1: {1, 0xff, 0xff, 0xff, 0xff, 0xff, 0x34, 0x12},
		2: {2, 0x59, 0x23, 0x31, 0x12, 0x26, 0x19, 0x01},
		3: {7, 0, 0, 0, 0, 0, 1, 0},
	}
	for _, tc := range []struct {
		method, arguments, want string
		requests                int
	}{
		{"vaillant_error_history", `{"index":0}`, entry(0, failures, absent), 1},
		{"vaillant_error_history", `{"index":1}`, entry(1, failures, codeOnly), 1},
		{"vaillant_error_history", `{"index":2}`, entry(2, failures, dated), 1},
		{"vaillant_error_history", `{"index":3}`, entry(3, failures, unnamed), 1},
		{"vaillant_service_history", `{"index":2}`, entry(2, maintenance, dated), 1},
		{"vaillant_errors_history", `{"limit":4}`, `{"failure":null,"records":[` + strings.Join([]string{
			entry(0, failures, absent), entry(1, failures, codeOnly), entry(2, failures, dated), entry(3, failures, unnamed),
		}, ",") + `]}`, 4},
	} {
		retainedCallsFrames(f.built)
		if got, want := f.call(t, tc.method, tc.arguments), decodeMethodJSON(t, tc.want); !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s returned\n%v, want\n%v", tc.method, tc.arguments, got, want)
		}
		if frames := retainedCallsFrames(f.built); len(frames) != tc.requests {
			t.Errorf("%s %s sent %v, want %d requests", tc.method, tc.arguments, frames, tc.requests)
		}
	}
}

func TestInstanceInvokeRecordingCoversEveryRouterMethod(t *testing.T) {
	covered := map[string]bool{}
	for _, recorded := range recordedMethodCalls(t) {
		if recorded.method == "invoke" {
			covered[recorded.name] = true
		}
	}
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	for _, address := range []byte{0x08, 0x15} {
		entry, ok := f.devices.Lookup(address)
		if !ok || len(entry.Planes()) == 0 {
			t.Fatalf("device %02x has no planes", address)
		}
		for _, plane := range entry.Planes() {
			for _, method := range plane.Methods() {
				if name := "method " + plane.Name() + " " + method.Name(); !covered[name] {
					t.Errorf("no recorded invoke of %q", name)
				}
			}
		}
	}
}

func TestInstanceRootNodeListsEachMethodOnce(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	cut, listed := f.rootMethods(t)
	defer closeMethodCut(t, cut)
	var names []string
	for _, method := range listed {
		names = append(names, method.Local)
		if want := semdriver.SchemaRef("ebusreg." + method.Local); method.Schema != want {
			t.Errorf("%s has the argument schema %q, want %q", method.Local, method.Schema, want)
		}
	}
	slices.Sort(names)
	// The standard service and Explorer methods have no old GraphQL field, so they are not in the recorded set.
	want := slices.Concat(instanceMethodNames, standardMethodNames, explorerMethodNames)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("the instance root node lists %v, want %v", names, want)
	}
}

const typedRegisterWrite = `{"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}}`

func TestInstanceInvokeRegistersTypedBinding(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	cut, binding := f.bindTypedInvoke(t)
	outcome, err := binding.Invoke(context.Background(), cut, []byte(typedRegisterWrite))
	if err != nil {
		requireManualFrames(t, f)
		t.Fatal(err)
	}
	const want = `{"ok":true,"error":null,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":1,"payload":"AA==","prefix":null,"reply_kind":0,"value":null}}`
	requireTypedInvokeOutcome(t, outcome, want)
	requireManualFrames(t, f, "31>15/b524:020102000f000000a03f")
}

func (f *methodFixture) bindTypedInvoke(t *testing.T) (*tree.TreeCut, *tree.TypedMethod) {
	t.Helper()
	return f.bindTypedMethod(t, "invoke", "ebusreg", "ebusreg.invoke.typed")
}

func (f *methodFixture) bindTypedMethod(t *testing.T, method string, scope semdriver.ScopeID, schema semdriver.SchemaRef) (*tree.TreeCut, *tree.TypedMethod) {
	t.Helper()
	cut, listed := f.rootMethods(t)
	t.Cleanup(func() { closeMethodCut(t, cut) })
	for _, entry := range listed {
		if entry.Local == method {
			binding, err := f.tree.BindTypedMethod(tree.MethodRef(entry.Ref), scope, schema)
			if err != nil {
				t.Fatal(err)
			}
			return cut, binding
		}
	}
	t.Fatalf("the instance root node does not list %s", method)
	return nil, nil
}

func requireTypedInvokeOutcome(t *testing.T, outcome tree.Outcome, want string) {
	t.Helper()
	if outcome.Error != "" || outcome.Receipt != "" || outcome.Operation != nil {
		t.Fatalf("typed outcome = %+v", outcome)
	}
	if got := decodeMethodJSON(t, string(outcome.Native)); !reflect.DeepEqual(got, decodeMethodJSON(t, want)) {
		t.Fatalf("typed result = %s, want %s", outcome.Native, want)
	}
}

func (f *methodFixture) rootMethods(t *testing.T) (*tree.TreeCut, []tree.Descriptor) {
	t.Helper()
	cut, err := f.tree.Capture(context.Background(), tree.CutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	page, err := cut.List(context.Background(), f.registry.Root(), tree.Page{Size: 100, Filter: tree.Filter{Kind: tree.EntryMethod}})
	if err != nil {
		t.Fatal(err)
	}
	return cut, page.Entries
}

func closeMethodCut(t *testing.T, cut *tree.TreeCut) {
	t.Helper()
	if err := cut.Close(); err != nil {
		t.Error(err)
	}
}

func TestInstanceInvokeKeepsErrorCodesAndCategories(t *testing.T) {
	for _, tc := range []struct {
		err            error
		code, category string
	}{
		{buserrors.ErrInvalidPayload, "INVALID_PAYLOAD", "INVALID"},
		{buserrors.ErrNoSuchDevice, "NO_SUCH_DEVICE", "DEFINITIVE"},
		{buserrors.ErrNACK, "NACK", "DEFINITIVE"},
		{buserrors.ErrTimeout, "TIMEOUT", "TRANSIENT"},
		{buserrors.ErrBusCollision, "BUS_COLLISION", "TRANSIENT"},
		{buserrors.ErrRetryExhausted, "RETRY_EXHAUSTED", "TRANSIENT"},
		{buserrors.ErrCRCMismatch, "CRC_MISMATCH", "TRANSIENT"},
		{buserrors.ErrTransportClosed, "TRANSPORT_CLOSED", "FATAL"},
		{errors.New("other"), "UNKNOWN", "UNKNOWN"},
		{errors.Join(buserrors.ErrTimeout, buserrors.ErrInvalidPayload), "INVALID_PAYLOAD", "INVALID"},
	} {
		failed := fmt.Errorf("send: %w", tc.err)
		if got, want := *classifyInvokeError(failed), (invokeError{failed.Error(), tc.code, tc.category}); got != want {
			t.Errorf("%v = %+v, want %+v", failed, got, want)
		}
	}
}

func TestInstanceLiveMonitorKeepsTheRecordedLifecycle(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x10, 0x19)
	releaseB503TestFence(t, f.built)
	token := ""
	for i, step := range []struct{ method, arguments, result, frame string }{
		{"vaillant_capabilities", `{}`, `{"vaillant_b503":{"available":true,"reason":"AVAILABLE"}}`, "10>08 b503:0001"},
		{"vaillant_live_monitor_session", `{}`, `{"owned":false,"state":"Idle"}`, ""},
		{"vaillant_live_monitor", `{"action":"enable","target_address":21}`, `{"disabled":false,"issuer_token":"TOKEN","raw_hex":null}`, "10>15 b503:0003"},
		{"vaillant_live_monitor_session", `{}`, `{"owned":true,"state":"Active"}`, ""},
		{"vaillant_capabilities", `{"target_address":21}`, `{"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}`, ""},
		{"vaillant_live_monitor", `{"action":"enable","target_address":21}`, `{"graphql_error":"b503mcp: UNKNOWN"}`, ""},
		{"vaillant_live_monitor", `{"action":"read","target_address":21}`, `{"disabled":false,"issuer_token":null,"raw_hex":"ab01"}`, "10>15 b503:0003"},
		{"vaillant_live_monitor", `{"action":"read"}`, `{"graphql_error":"b503mcp: SESSION_BUSY"}`, ""},
		{"vaillant_live_monitor", `{"action":"disable","issuer_token":"other","target_address":21}`, `{"graphql_error":"b503mcp: SESSION_BUSY"}`, ""},
		{"vaillant_live_monitor", `{"action":"disable","issuer_token":"TOKEN"}`, `{"graphql_error":"b503mcp: SESSION_BUSY"}`, ""},
		{"vaillant_live_monitor", `{"action":"disable","issuer_token":"TOKEN","target_address":21}`, `{"disabled":true,"issuer_token":null,"raw_hex":null}`, "10>15 b503:0003"},
		{"vaillant_live_monitor_session", `{}`, `{"owned":false,"state":"Idle"}`, ""},
		{"vaillant_live_monitor", `{"action":"read","target_address":21}`, `{"graphql_error":"b503mcp: SESSION_BUSY"}`, ""},
	} {
		got := f.call(t, step.method, strings.ReplaceAll(step.arguments, "TOKEN", token))
		if document := got.(map[string]any); document["issuer_token"] != nil {
			token = document["issuer_token"].(string)
		}
		want := recordedResult(decodeMethodJSON(t, strings.ReplaceAll(step.result, "TOKEN", token)))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("step %d %s %s = %v, recorded %v", i, step.method, step.arguments, got, want)
		}
		if frames := strings.Join(retainedCallsFrames(f.built), ","); frames != step.frame {
			t.Errorf("step %d %s %s sent %q, recorded %q", i, step.method, step.arguments, frames, step.frame)
		}
	}
	if token == "" {
		t.Error("enable issued no token")
	}
}

func TestInstanceMethodsRefuseUndecodableArguments(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	required := map[string]map[string]any{
		"set_boiler_config":            {"field": "heating_partial_load_power", "value": "20"},
		"set_system_config":            {"field": "room_humidity_limit_maximum", "value": "55"},
		"set_circuit_config":           {"index": 1, "field": "circuit_heating_curve_factor", "value": "1.2"},
		"set_zone_config":              {"index": 1, "field": "zone_quick_veto_time", "value": "1"},
		"set_zone_time_program":        {"kind": "heating", "zone": 0, "weekday": 1, "slots": "[]"},
		"set_dhw_time_program":         {"weekday": 1, "slots": "[]"},
		"set_circulation_time_program": {"weekday": 1, "slots": "[]"},
		"set_silent_time_program":      {"weekday": 1, "slots": "[]"},
		"invoke":                       {"address": 8, "plane": "system", "method": "get_register"},
		"vaillant_live_monitor":        {"action": "read"},
	}
	refuse := func(method, name string, arguments []byte) {
		t.Helper()
		if result, err := f.recordedMethod(t, method)(context.Background(), arguments); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s %s = %s, %v, want an error naming %q", method, arguments, result, err, name)
		}
	}
	for _, method := range instanceMethodNames {
		refuse(method, "decode arguments", []byte(`[]`))
		refuse(method, "decode arguments", []byte(`{"other":1}`))
		refuse(method, "decode arguments", []byte(`{}]`))
		for name := range required[method] {
			partial := map[string]any{}
			for other, value := range required[method] {
				if other != name {
					partial[other] = value
				}
			}
			for _, missing := range []bool{true, false} {
				if !missing {
					partial[name] = nil
				}
				arguments, err := json.Marshal(partial)
				if err != nil {
					t.Fatal(err)
				}
				refuse(method, strconv.Quote(name)+" is required", arguments)
			}
		}
	}
	circuit := `{"index":1,"field":"circuit_heating_curve_factor","value":"1.2"`
	refuse("set_circuit_config", `"VALUE"`, []byte(circuit+`,"VALUE":"2.0"}`))
	refuse("set_circuit_config", `"Index"`, []byte(`{"Index":2,`+circuit[1:]+`}`))
	refuse("vaillant_errors", `"Target_Address"`, []byte(`{"Target_Address":21}`))
	for _, number := range []string{`2147483648`, `-2147483649`, `"NaN"`, `"x"`, `""`, `[21]`, `{}`} {
		refuse("vaillant_errors", "not a 32-bit integer", []byte(`{"target_address":`+number+`}`))
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Errorf("refused arguments sent %v", frames)
	}
}

// Each argument has a form that the variables of the old GraphQL fields coerced to the plain argument.
func TestInstanceMethodsAcceptTheCoercedArgumentsOfTheOldFields(t *testing.T) {
	for _, tc := range []struct{ method, coerced, plain string }{
		{"vaillant_errors", `{"target_address":21.0}`, `{"target_address":21}`},
		{"vaillant_errors", `{"target_address":2.1e1}`, `{"target_address":21}`},
		{"vaillant_errors", `{"target_address":21.9}`, `{"target_address":21}`},
		{"vaillant_errors", `{"target_address":"21"}`, `{"target_address":21}`},
		{"vaillant_errors", `{"target_address":256.0}`, `{"target_address":256}`},
		{"vaillant_errors", `{"target_address":true}`, `{"target_address":1}`},
		{"vaillant_error_history", `{"target_address":21.0,"index":2.0}`, `{"target_address":21,"index":2}`},
		{"vaillant_service_history", `{"index":false}`, `{"index":0}`},
		{"vaillant_errors_history", `{"limit":2.0}`, `{"limit":2}`},
		{"vaillant_live_monitor", `{"action":7}`, `{"action":"7"}`},
		{"set_circuit_config", `{"index":1.0,"field":"circuit_heating_curve_factor","value":1.2}`, `{"index":1,"field":"circuit_heating_curve_factor","value":"1.2"}`},
		{"set_circuit_config", `{"index":1,"field":"circuit_cooling_enabled","value":true}`, `{"index":1,"field":"circuit_cooling_enabled","value":"true"}`},
		{"set_zone_config", `{"index":1.0,"field":"zone_quick_veto_time","value":2.0}`, `{"index":1,"field":"zone_quick_veto_time","value":"2"}`},
		{"set_system_config", `{"field":"room_humidity_limit_maximum","value":55}`, `{"field":"room_humidity_limit_maximum","value":"55"}`},
		{"set_boiler_config", `{"field":"maximum_heating_flow_temperature_setpoint","value":70}`, `{"field":"maximum_heating_flow_temperature_setpoint","value":"70"}`},
		{"set_zone_time_program", `{"kind":"cooling","zone":0.0,"weekday":9.0,"slots":"[]"}`, `{"kind":"cooling","zone":0,"weekday":9,"slots":"[]"}`},
		{"set_dhw_time_program", `{"weekday":9.0,"slots":"[]"}`, `{"weekday":9,"slots":"[]"}`},
		{"set_circulation_time_program", `{"weekday":9.0,"slots":"[]"}`, `{"weekday":9,"slots":"[]"}`},
		{"set_silent_time_program", `{"weekday":9.0,"slots":"[]"}`, `{"weekday":9,"slots":"[]"}`},
		{"invoke", `{"address":21.0,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}}`, `{"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}}`},
	} {
		t.Run(tc.method+" "+tc.coerced, func(t *testing.T) {
			run := func(arguments string) (any, []string) {
				f := newMethodFixture(t, []byte{0x15}, "XCTL0")
				f.admit(t, 0x31, 0x36)
				return callFixtureMethod(t, f.recordedMethod(t, tc.method), tc.method, arguments), retainedCallsFrames(f.built)
			}
			got, frames := run(tc.coerced)
			want, wantFrames := run(tc.plain)
			if !reflect.DeepEqual(got, want) || !slices.Equal(frames, wantFrames) {
				t.Errorf("returned %v after %v, want %v after %v", got, frames, want, wantFrames)
			}
		})
	}
}

// busMethodCalls is one valid call of every method that sends to the bus.
var busMethodCalls = []struct{ method, arguments string }{
	{"set_boiler_config", `{"field":"maximum_heating_flow_temperature_setpoint","value":"70"}`},
	{"set_system_config", `{"field":"room_humidity_limit_maximum","value":"55"}`},
	{"set_circuit_config", `{"index":1,"field":"circuit_heating_curve_factor","value":"1.2"}`},
	{"set_zone_config", `{"index":1,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"}`},
	{"set_zone_time_program", `{"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"}`},
	{"set_dhw_time_program", `{"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"}`},
	{"set_circulation_time_program", `{"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"}`},
	{"set_silent_time_program", `{"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"}`},
	{"invoke", manualWrite},
	{"vaillant_errors", `{}`},
	{"vaillant_errors_history", `{}`},
	{"vaillant_error_history", `{}`},
	{"vaillant_service_current", `{}`},
	{"vaillant_service_history", `{}`},
	{"vaillant_capabilities", `{}`},
	{"vaillant_live_monitor", `{"action":"enable"}`},
}

// Every method that waits for the bus is called through the tree while the bus withholds the reply.
// A capture then reads every member of the same instance.
func TestInstanceMethodsLeaveReadsFreeWhileTheBusIsSlow(t *testing.T) {
	for _, tc := range busMethodCalls {
		t.Run(tc.method, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x31, 0x36)
			releaseB503TestFence(t, f.built)
			waiting, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			held := false
			f.site.hold = func(protocol.Frame) {
				if !held {
					held = true
					close(waiting)
					<-resume
				}
			}
			outcome := f.callThroughTree(t, tc.method, tc.arguments)
			awaitMethodStep(t, "the method to reach the bus", waiting)
			captured := make(chan struct{})
			go func() {
				defer close(captured)
				cut, _ := f.rootMethods(t)
				closeMethodCut(t, cut)
				f.call(t, "vaillant_live_monitor_session", `{}`)
			}()
			awaitMethodStep(t, "a read during the slow call", captured)
			select {
			case got := <-outcome:
				t.Fatalf("the method finished without its reply: %+v", got)
			default:
			}
			release()
			select {
			case got := <-outcome:
				if got.Error != "" || len(got.Native) == 0 {
					t.Fatalf("outcome = %q, %q", got.Native, got.Error)
				}
			case <-time.After(steppedRefreshWatchdog):
				t.Fatal("the method did not finish after its reply")
			}
		})
	}
}

// A call that passed the tree's generation check waits at its entry while its instance is stopped and
// another one is started and admitted under the same key. The call must not reach the new instance.
func TestInstanceMethodsNeverReachAReplacementInstance(t *testing.T) {
	refusedWrite := `{"error":"source selection not active: ebus: payload does not match expected schema","success":false}`
	refusedField := `{"error":"source selection not active","success":false}`
	refusedSchedule := `{"error":"source selection not active","slot_results":[],"success":false}`
	transportDown := `{"error":{"code":"TRANSPORT_DOWN","message":"b503mcp: TRANSPORT_DOWN"}}`
	refusals := map[string]string{
		"set_boiler_config": refusedField, "set_system_config": refusedField,
		"set_circuit_config": refusedWrite, "set_zone_config": refusedWrite,
		"set_zone_time_program": refusedSchedule, "set_dhw_time_program": refusedSchedule,
		"set_circulation_time_program": refusedSchedule, "set_silent_time_program": refusedSchedule,
		"invoke":                   `{"error":{"code":"INVALID_ARGUMENT","message":"source selection not active","retriable":false},"ok":false,"result":null}`,
		"vaillant_errors":          transportDown,
		"vaillant_service_current": transportDown,
		"vaillant_error_history":   transportDown,
		"vaillant_service_history": transportDown,
		"vaillant_errors_history":  `{"failure":{"code":"TRANSPORT_DOWN","index":0,"message":"b503mcp: TRANSPORT_DOWN"},"records":[]}`,
		"vaillant_live_monitor":    `{"error":{"code":"UNKNOWN","message":"b503mcp: UNKNOWN"}}`,
		"vaillant_capabilities":    `{"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}`,
	}
	for _, tc := range busMethodCalls {
		t.Run(tc.method, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x31, 0x36)
			entered, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			f.registry.enter = func() {
				close(entered)
				<-resume
			}
			original := f.built
			outcome := f.callThroughTree(t, tc.method, tc.arguments)
			awaitMethodStep(t, "the entry of the method", entered)

			if report := original.Stop(context.Background()); report.Err != nil {
				t.Fatal(report.Err)
			}
			f.tree.Registry.Fence(tree.Fence{Instance: tree.InstanceRef{Driver: Kind, Instance: original.key}, Generation: 1})
			f.start(t, original.factory, 2)
			if f.built == original {
				t.Fatal("the instance was not replaced")
			}
			f.admit(t, 0x31, 0x36)
			releaseB503TestFence(t, f.built)

			release()
			select {
			case got := <-outcome:
				if got.Error != "" {
					t.Fatalf("outcome error = %q", got.Error)
				}
				if result, want := decodeMethodJSON(t, string(got.Native)), decodeMethodJSON(t, refusals[tc.method]); !reflect.DeepEqual(result, want) {
					t.Errorf("returned %v, want %v", result, want)
				}
			case <-time.After(steppedRefreshWatchdog):
				t.Fatal("the method did not finish")
			}
			if frames := retainedCallsFrames(f.built); len(frames) != 0 {
				t.Errorf("the replacement instance sent %v", frames)
			}
		})
	}
}

// Source address zero is a valid initiator: every write method sends from it while it is admitted,
// and refuses without a frame once that admission is withdrawn.
func TestInstanceWriteMethodsFollowAnAdmittedZeroSource(t *testing.T) {
	writes := 0
	for _, tc := range busMethodCalls {
		if !strings.HasPrefix(tc.method, "set_") && tc.method != "invoke" {
			continue
		}
		writes++
		t.Run(tc.method, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x00, 0x05)
			reply := f.call(t, tc.method, tc.arguments).(map[string]any)
			if reply["success"] != true && reply["ok"] != true {
				t.Errorf("admitted zero source returned %v", reply)
			}
			frames := retainedCallsFrames(f.built)
			if len(frames) == 0 || slices.ContainsFunc(frames, func(frame string) bool { return !strings.HasPrefix(frame, "00>") }) {
				t.Errorf("admitted zero source sent %v, want frames from 0x00 only", frames)
			}

			// Withdraw on a fresh instance, without the state of the first write.
			f = newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x00, 0x05)
			if err := f.built.factory.Withdraw(f.built.key); err != nil {
				t.Fatal(err)
			}
			retainedCallsFrames(f.built)
			refused, err := json.Marshal(f.call(t, tc.method, tc.arguments))
			if err != nil {
				t.Fatal(err)
			}
			if frames := retainedCallsFrames(f.built); !strings.Contains(string(refused), sourceNotAdmitted) || len(frames) != 0 {
				t.Errorf("withdrawn zero source returned %s after %v", refused, frames)
			}
		})
	}
	if writes != 9 {
		t.Fatalf("covered %d write methods, want 9", writes)
	}
}

func awaitMethodOutcome(t *testing.T, outcome <-chan tree.Outcome) any {
	t.Helper()
	select {
	case got := <-outcome:
		if got.Error != "" {
			t.Fatalf("outcome error = %q", got.Error)
		}
		return decodeMethodJSON(t, string(got.Native))
	case <-time.After(steppedRefreshWatchdog):
		t.Fatal("the method did not finish")
		return nil
	}
}

func awaitMethodStep(t *testing.T, step string, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(steppedRefreshWatchdog):
		t.Fatalf("timed out waiting for %s", step)
	}
}

func (f *methodFixture) callThroughTree(t *testing.T, method, arguments string) <-chan tree.Outcome {
	t.Helper()
	return f.callWithContext(t, context.Background(), method, arguments)
}

func (f *methodFixture) callWithContext(t *testing.T, ctx context.Context, method, arguments string) <-chan tree.Outcome {
	t.Helper()
	cut, listed := f.rootMethods(t)
	t.Cleanup(func() { closeMethodCut(t, cut) })
	at := slices.IndexFunc(listed, func(d tree.Descriptor) bool { return d.Local == method })
	if at < 0 {
		t.Fatalf("the instance root node does not list %s", method)
	}
	prepared, err := f.tree.Prepare(context.Background(), cut.ID(), tree.MethodRef(listed[at].Ref), tree.Input{Encoded: []byte(arguments)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan tree.Outcome, 1)
	go func() {
		var outcome tree.Outcome
		receipt, err := f.tree.Call(ctx, prepared, tree.CallOptions{})
		if err == nil {
			outcome, err = f.tree.Outcome(context.Background(), receipt.ID)
		}
		if err != nil {
			outcome.Error = err.Error()
		}
		done <- outcome
	}()
	return done
}

// recordedOldMethodBehaviour holds what the old GraphQL fields did for these arguments against methodSite.
// Columns: method, case, site mode, regulator addresses, regulator device ID, arguments, bus frames, result.
// " & " separates calls made one after another. The recording is not derived from the native methods.
const recordedOldMethodBehaviour = `
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"4.5"} |  | {"error":"value 4.5 out of range [0.1, 4]: ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"heating_circuit_flow_temperature_setpoint_maximum","value":"55"} | 31>15/b524:02010201100000005c42 31>15/b524:020002011000 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"heating_circuit_flow_temperature_setpoint_maximum","value":"81"} |  | {"error":"value 81 out of range [15, 80]: ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"heating_circuit_flow_temperature_setpoint_maximum","value":"55"} | 31>15/b524:02010201100000005c42 31>15/b524:020002011000 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"circuit_flow_temperature_setpoint_minimum","value":"21.5"} | 31>15/b524:0201020112000000ac41 31>15/b524:020002011200 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"circuit_flow_temperature_setpoint_minimum","value":"4"} |  | {"error":"value 4 out of range [5, 30]: ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"circuit_flow_temperature_setpoint_minimum","value":"21.5"} | 31>15/b524:0201020112000000ac41 31>15/b524:020002011200 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"heating_circuit_outdoor_temperature_limit_maximum","value":"18"} | 31>15/b524:02010201140000009041 31>15/b524:020002011400 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"heating_circuit_outdoor_temperature_limit_maximum","value":"warm"} |  | {"error":"invalid float value \"warm\": ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"heating_circuit_outdoor_temperature_limit_maximum","value":"18"} | 31>15/b524:02010201140000009041 31>15/b524:020002011400 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"circuit_room_temperature_influence_mode","value":"thermostat"} | 31>15/b524:0201020115000200 31>15/b524:020002011500 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"circuit_room_temperature_influence_mode","value":"on"} |  | {"error":"invalid enum value \"on\" (allowed: modulating, off, thermostat): ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"circuit_room_temperature_influence_mode","value":"thermostat"} | 31>15/b524:0201020115000200 31>15/b524:020002011500 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | success | - | 15 | XCTL0 | {"index":1,"field":"circuit_cooling_enabled","value":"true"} | 31>15/b524:02010201060001 31>15/b524:020002010600 | {"error":null,"success":true}
set_circuit_config | invalid value | - | 15 | XCTL0 | {"index":1,"field":"circuit_cooling_enabled","value":"maybe"} |  | {"error":"invalid boolean value \"maybe\" (expected true/false): ebus: payload does not match expected schema","success":false}
set_circuit_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":1,"field":"circuit_cooling_enabled","value":"true"} | 31>15/b524:02010201060001 31>15/b524:020002010600 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_circuit_config | unknown field | - | 15 | XCTL0 | {"index":1,"field":"zone_holiday_start_date","value":"1.2"} |  | {"error":"unknown circuit field \"zone_holiday_start_date\" (allowed: circuit_cooling_enabled, circuit_flow_temperature_setpoint_minimum, circuit_frost_protection_mode, circuit_heating_curve_factor, circuit_room_temperature_influence_mode, heating_circuit_flow_temperature_setpoint_maximum, heating_circuit_outdoor_temperature_limit_maximum): ebus: payload does not match expected schema","success":false}
set_circuit_config | negative index | - | 15 | XCTL0 | {"index":-1,"field":"circuit_heating_curve_factor","value":"1.2"} |  | {"error":"circuit index out of range: ebus: payload does not match expected schema","success":false}
set_circuit_config | index too large | - | 15 | XCTL0 | {"index":256,"field":"circuit_heating_curve_factor","value":"1.2"} |  | {"error":"circuit index out of range: ebus: payload does not match expected schema","success":false}
set_circuit_config | largest index | - | 15 | XCTL0 | {"index":255,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102ff0f009a99993f 31>15/b524:020002ff0f00 | {"error":null,"success":true}
set_circuit_config | write refused | refuse write | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f | {"error":"set_ext_register failed: router.Invoke send plane=system method=set_ext_register: bus send timeout: ebus: no response within timeout window","success":false}
set_circuit_config | read refused | refuse read | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 | {"error":"get_ext_register failed: router.Invoke send plane=system method=get_ext_register: bus send timeout: ebus: no response within timeout window","success":false}
set_circuit_config | other selector in reply | other selector | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 | {"error":"write confirm failed: read result missing value: ebus: payload does not match expected schema","success":false}
set_circuit_config | short reply | short reply | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 | {"error":"write confirm failed: read result missing value: ebus: payload does not match expected schema","success":false}
set_circuit_config | source not admitted | unadmitted | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} |  | {"error":"source selection not active: ebus: payload does not match expected schema","success":false}
set_circuit_config | unknown field without a source | unadmitted | 15 | XCTL0 | {"index":1,"field":"x","value":"1.2"} |  | {"error":"unknown circuit field \"x\" (allowed: circuit_cooling_enabled, circuit_flow_temperature_setpoint_minimum, circuit_frost_protection_mode, circuit_heating_curve_factor, circuit_room_temperature_influence_mode, heating_circuit_flow_temperature_setpoint_maximum, heating_circuit_outdoor_temperature_limit_maximum): ebus: payload does not match expected schema","success":false}
set_circuit_config | no regulator | - | 52 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} |  | {"error":"no heating regulator at canonical eBUS target addresses: ebus: payload does not match expected schema","success":false}
set_circuit_config | second write of the same field | - | 15 | XCTL0 | {"index":1,"field":"circuit_heating_curve_factor","value":"1.2"} & {"index":1,"field":"circuit_heating_curve_factor","value":"2"} | 31>15/b524:020102010f009a99993f 31>15/b524:020002010f00 31>15/b524:020102010f0000000040 | {"error":null,"success":true} & {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | success | - | 15 | XCTL0 | {"index":2,"field":"heating_zone_operating_mode","value":"manual"} | 31>15/b524:0201030206000200 31>15/b524:020003020600 | {"error":null,"success":true}
set_zone_config | invalid value | - | 15 | XCTL0 | {"index":2,"field":"heating_zone_operating_mode","value":"day"} |  | {"error":"invalid enum value \"day\" (allowed: auto, manual, off): ebus: payload does not match expected schema","success":false}
set_zone_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":2,"field":"heating_zone_operating_mode","value":"manual"} | 31>15/b524:0201030206000200 31>15/b524:020003020600 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | success | - | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_quick_veto","value":"22.5"} | 31>15/b524:0201030208000000b441 31>15/b524:020003020800 | {"error":null,"success":true}
set_zone_config | invalid value | - | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_quick_veto","value":"31"} |  | {"error":"value 31 out of range [5, 30]: ebus: payload does not match expected schema","success":false}
set_zone_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_quick_veto","value":"22.5"} | 31>15/b524:0201030208000000b441 31>15/b524:020003020800 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | success | - | 15 | XCTL0 | {"index":2,"field":"zone_quick_veto_time","value":"3.5"} | 31>15/b524:02010302260000006040 31>15/b524:020003022600 | {"error":null,"success":true}
set_zone_config | invalid value | - | 15 | XCTL0 | {"index":2,"field":"zone_quick_veto_time","value":"0"} |  | {"error":"value 0 out of range [0.5, 12]: ebus: payload does not match expected schema","success":false}
set_zone_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":2,"field":"zone_quick_veto_time","value":"3.5"} | 31>15/b524:02010302260000006040 31>15/b524:020003022600 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | success | - | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 | {"error":null,"success":true}
set_zone_config | invalid value | - | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"NaN"} |  | {"error":"numeric value \"NaN\" must be finite: ebus: payload does not match expected schema","success":false}
set_zone_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | success | - | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_holiday","value":"15"} | 31>15/b524:02010302050000007041 31>15/b524:020003020500 | {"error":null,"success":true}
set_zone_config | invalid value | - | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_holiday","value":""} |  | {"error":"invalid float value \"\": ebus: payload does not match expected schema","success":false}
set_zone_config | read-back mismatch | stuck | 15 | XCTL0 | {"index":2,"field":"zone_room_temperature_setpoint_at_holiday","value":"15"} | 31>15/b524:02010302050000007041 31>15/b524:020003020500 | {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_zone_config | unknown field | - | 15 | XCTL0 | {"index":2,"field":"zone_holiday_start_date","value":"20.5"} |  | {"error":"unknown zone field \"zone_holiday_start_date\" (allowed: heating_zone_operating_mode, heating_zone_room_manual_temperature_setpoint, zone_quick_veto_time, zone_room_temperature_setpoint_at_holiday, zone_room_temperature_setpoint_at_quick_veto): ebus: payload does not match expected schema","success":false}
set_zone_config | negative index | - | 15 | XCTL0 | {"index":-1,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} |  | {"error":"circuit index out of range: ebus: payload does not match expected schema","success":false}
set_zone_config | index too large | - | 15 | XCTL0 | {"index":256,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} |  | {"error":"circuit index out of range: ebus: payload does not match expected schema","success":false}
set_zone_config | largest index | - | 15 | XCTL0 | {"index":255,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:020103ff22000000a441 31>15/b524:020003ff2200 | {"error":null,"success":true}
set_zone_config | write refused | refuse write | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 | {"error":"set_ext_register failed: router.Invoke send plane=system method=set_ext_register: bus send timeout: ebus: no response within timeout window","success":false}
set_zone_config | read refused | refuse read | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 | {"error":"get_ext_register failed: router.Invoke send plane=system method=get_ext_register: bus send timeout: ebus: no response within timeout window","success":false}
set_zone_config | other selector in reply | other selector | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 | {"error":"write confirm failed: read result missing value: ebus: payload does not match expected schema","success":false}
set_zone_config | short reply | short reply | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 | {"error":"write confirm failed: read result missing value: ebus: payload does not match expected schema","success":false}
set_zone_config | source not admitted | unadmitted | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} |  | {"error":"source selection not active: ebus: payload does not match expected schema","success":false}
set_zone_config | unknown field without a source | unadmitted | 15 | XCTL0 | {"index":2,"field":"x","value":"20.5"} |  | {"error":"unknown zone field \"x\" (allowed: heating_zone_operating_mode, heating_zone_room_manual_temperature_setpoint, zone_quick_veto_time, zone_room_temperature_setpoint_at_holiday, zone_room_temperature_setpoint_at_quick_veto): ebus: payload does not match expected schema","success":false}
set_zone_config | no regulator | - | 52 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} |  | {"error":"no heating regulator at canonical eBUS target addresses: ebus: payload does not match expected schema","success":false}
set_zone_config | second write of the same field | - | 15 | XCTL0 | {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} & {"index":2,"field":"heating_zone_room_manual_temperature_setpoint","value":"21"} | 31>15/b524:0201030222000000a441 31>15/b524:020003022200 31>15/b524:0201030222000000a841 | {"error":null,"success":true} & {"error":"write confirm failed: read-back mismatch: ebus: payload does not match expected schema","success":false}
set_boiler_config | success | - | 15 | XCTL0 | {"field":"maximum_heating_flow_temperature_setpoint","value":"70"} | 31>08/b509:0d0e04 31>08/b509:0e0e046004 31>08/b509:0d0e04 | {"error":null,"success":true}
set_boiler_config | invalid value | - | 15 | XCTL0 | {"field":"maximum_heating_flow_temperature_setpoint","value":"200"} |  | {"error":"value 200 out of range [20, 80]","success":false}
set_boiler_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"maximum_heating_flow_temperature_setpoint","value":"70"} | 31>08/b509:0d0e04 31>08/b509:0e0e046004 31>08/b509:0d0e04 | {"error":"b509 write confirm failed: read-back mismatch","success":false}
set_boiler_config | write refused | refuse write | 15 | XCTL0 | {"field":"maximum_heating_flow_temperature_setpoint","value":"70"} | 31>08/b509:0d0e04 31>08/b509:0e0e046004 31>08/b509:0e0e046004 31>08/b509:0e0e046004 | {"error":"b509 write failed: bus send timeout: ebus: no response within timeout window","success":false}
set_boiler_config | source not admitted | unadmitted | 15 | XCTL0 | {"field":"maximum_heating_flow_temperature_setpoint","value":"70"} |  | {"error":"source selection not active","success":false}
set_boiler_config | unknown field | - | 15 | XCTL0 | {"field":"flow","value":"1"} |  | {"error":"unknown boiler field \"flow\" (allowed: central_heating_pump_mode, dhw_partial_load_power, heating_partial_load_power, installer_phone_number, maximum_dhw_flow_temperature_setpoint, maximum_heating_flow_temperature_setpoint)","success":false}
set_system_config | success | - | 15 | XCTL0 | {"field":"room_humidity_limit_maximum","value":"55"} | 31>15/b524:020100000e003700 31>15/b524:020000000e00 | {"error":null,"success":true}
set_system_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"room_humidity_limit_maximum","value":"55"} | 31>15/b524:020100000e003700 31>15/b524:020000000e00 | {"error":"b524 write confirm failed: read-back mismatch","success":false}
set_system_config | success | - | 15 | XCTL0 | {"field":"installer_name","value":"Synthetic"} | 31>15/b524:020100006c0053796e74686500 31>15/b524:020100006d0074696300000000 | {"error":null,"success":true}
set_system_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"installer_name","value":"Synthetic"} | 31>15/b524:020100006c0053796e74686500 31>15/b524:020100006d0074696300000000 | {"error":null,"success":true}
set_system_config | success | - | 15 | XCTL0 | {"field":"maintenance_date","value":"2027-03-04"} | 31>15/b524:020100002c0004031b 31>15/b524:020000002c00 | {"error":null,"success":true}
set_system_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"maintenance_date","value":"2027-03-04"} | 31>15/b524:020100002c0004031b 31>15/b524:020000002c00 | {"error":"b524 write confirm failed: read-back mismatch","success":false}
set_system_config | success | - | 15 | XCTL0 | {"field":"adaptive_heating_curve_enabled","value":"true"} | 31>15/b524:02010000140001 31>15/b524:020000001400 | {"error":null,"success":true}
set_system_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"adaptive_heating_curve_enabled","value":"true"} | 31>15/b524:02010000140001 31>15/b524:020000001400 | {"error":"b524 write confirm failed: read-back mismatch","success":false}
set_system_config | success | - | 15 | XCTL0 | {"field":"installer_access_code","value":"27"} | 31>15/b524:0201000076001b00 31>15/b524:020000007600 | {"error":null,"success":true}
set_system_config | read-back mismatch | stuck | 15 | XCTL0 | {"field":"installer_access_code","value":"27"} | 31>15/b524:0201000076001b00 31>15/b524:020000007600 | {"error":"b524 write confirm failed: read-back mismatch","success":false}
set_system_config | invalid value | - | 15 | XCTL0 | {"field":"room_humidity_limit_maximum","value":"5000"} |  | {"error":"value 5000 out of range [30, 80]: ebus: payload does not match expected schema","success":false}
set_system_config | invalid value | - | 15 | XCTL0 | {"field":"installer_phone_number","value":"12a"} |  | {"error":"invalid character 'a' at position 2 (allowed: digits, +, (, ), space)","success":false}
set_system_config | invalid value | - | 15 | XCTL0 | {"field":"maintenance_date","value":"2015-01-01"} |  | {"error":"sentinel date 2015-01-01 rejected: ebus: payload does not match expected schema","success":false}
set_system_config | invalid value | - | 15 | XCTL0 | {"field":"flow","value":"1"} |  | {"error":"unknown system field \"flow\" (allowed: adaptive_heating_curve_enabled, dhw_flow_temperature_setpoint_maximum, dhw_outdoor_bivalence_temperature_limit, frost_protection_delay_time, heating_flow_temperature_setpoint_maximum_at_heat_pump_fault, heating_outdoor_bivalence_temperature_limit, installer_access_code, installer_name, installer_phone_number, maintenance_date, room_humidity_limit_maximum): ebus: payload does not match expected schema","success":false}
set_system_config | write refused | refuse write | 15 | XCTL0 | {"field":"room_humidity_limit_maximum","value":"55"} | 31>15/b524:020100000e003700 31>15/b524:020100000e003700 31>15/b524:020100000e003700 | {"error":"b524 write failed: bus send timeout: ebus: no response within timeout window","success":false}
set_system_config | source not admitted | unadmitted | 15 | XCTL0 | {"field":"flow","value":"1"} |  | {"error":"source selection not active","success":false}
set_zone_time_program | success | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 31>15/b555:a60000020001051e1500cd00 31>15/b555:a30000 31>15/b555:a40000 31>15/b555:a500000200 | {"error":null,"slot_results":[{"accepted":true,"error_code":0,"error_description":"accepted","slot_index":0}],"success":true}
set_zone_time_program | read-back mismatch | stuck | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 31>15/b555:a60000020001051e1500cd00 31>15/b555:a30000 31>15/b555:a40000 31>15/b555:a500000200 | {"error":"B555 time program read back differs from the request","slot_results":[{"accepted":true,"error_code":0,"error_description":"accepted","slot_index":0}],"success":false}
set_zone_time_program | slot refused | refuse slot | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 31>15/b555:a60000020001051e1500cd00 31>15/b555:a30000 31>15/b555:a40000 31>15/b555:a500000200 | {"error":null,"slot_results":[{"accepted":false,"error_code":6,"error_description":"validation failure","slot_index":0}],"success":false}
set_zone_time_program | write refused | refuse write | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 31>15/b555:a60000020001051e1500cd00 31>15/b555:a30000 31>15/b555:a40000 31>15/b555:a500000200 | {"error":null,"slot_results":[{"accepted":false,"error_code":255,"error_description":"b555 timer write: no response","slot_index":0}],"success":false}
set_zone_time_program | invalid weekday | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":7,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} |  | {"error":"weekday must be 0-6","slot_results":[],"success":false}
set_zone_time_program | invalid hour | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":25,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 | {"error":"slot 0: start_hour 25 out of range 0-24","slot_results":[],"success":false}
set_zone_time_program | no slots | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[]"} |  | {"error":"slots array must not be empty","slot_results":[],"success":false}
set_zone_time_program | null slots | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"null"} |  | {"error":"slots array must not be empty","slot_results":[],"success":false}
set_zone_time_program | slots not JSON | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"monday"} |  | {"error":"invalid slots JSON: invalid character 'm' looking for beginning of value","slot_results":[],"success":false}
set_zone_time_program | slots not a list | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"{}"} |  | {"error":"invalid slots JSON: json: cannot unmarshal object into Go value of type []map[string]interface {}","slot_results":[],"success":false}
set_zone_time_program | fractional hour | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":20.5,\"end_minute\":0,\"temperature_c\":20.5}]"} |  | {"error":"slot 0: end_hour must be an integer, got 20.5","slot_results":[],"success":false}
set_zone_time_program | missing minute | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":1}]"} |  | {"error":"slot 0: start_minute is required","slot_results":[],"success":false}
set_zone_time_program | text temperature | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":\"20\"}]"} |  | {"error":"slot 0: temperature_c must be a number","slot_results":[],"success":false}
set_zone_time_program | no temperature | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} |  | {"error":"slot 0: temperature_c is required","slot_results":[],"success":false}
set_zone_time_program | two slots | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5},{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} | 31>15/b555:a30000 | {"error":"slot count 2 exceeds max_slots 1","slot_results":[],"success":false}
set_zone_time_program | source not admitted | unadmitted | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20.5}]"} |  | {"error":"source selection not active","slot_results":[],"success":false}
set_zone_time_program | slots not JSON without a source | unadmitted | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"x"} |  | {"error":"invalid slots JSON: invalid character 'x' looking for beginning of value","slot_results":[],"success":false}
set_dhw_time_program | success | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 31>15/b555:a6ff02060001051e1500ffff 31>15/b555:a3ff02 31>15/b555:a4ff02 31>15/b555:a5ff020600 | {"error":null,"slot_results":[{"accepted":true,"error_code":0,"error_description":"accepted","slot_index":0}],"success":true}
set_dhw_time_program | read-back mismatch | stuck | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 31>15/b555:a6ff02060001051e1500ffff 31>15/b555:a3ff02 31>15/b555:a4ff02 31>15/b555:a5ff020600 | {"error":"B555 time program read back differs from the request","slot_results":[{"accepted":true,"error_code":0,"error_description":"accepted","slot_index":0}],"success":false}
set_dhw_time_program | slot refused | refuse slot | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 31>15/b555:a6ff02060001051e1500ffff 31>15/b555:a3ff02 31>15/b555:a4ff02 31>15/b555:a5ff020600 | {"error":null,"slot_results":[{"accepted":false,"error_code":6,"error_description":"validation failure","slot_index":0}],"success":false}
set_dhw_time_program | write refused | refuse write | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 31>15/b555:a6ff02060001051e1500ffff 31>15/b555:a3ff02 31>15/b555:a4ff02 31>15/b555:a5ff020600 | {"error":null,"slot_results":[{"accepted":false,"error_code":255,"error_description":"b555 timer write: no response","slot_index":0}],"success":false}
set_dhw_time_program | invalid weekday | - | 15 | XCTL0 | {"weekday":7,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} |  | {"error":"weekday must be 0-6","slot_results":[],"success":false}
set_dhw_time_program | invalid hour | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":25,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 | {"error":"slot 0: start_hour 25 out of range 0-24","slot_results":[],"success":false}
set_dhw_time_program | no slots | - | 15 | XCTL0 | {"weekday":6,"slots":"[]"} |  | {"error":"slots array must not be empty","slot_results":[],"success":false}
set_dhw_time_program | null slots | - | 15 | XCTL0 | {"weekday":6,"slots":"null"} |  | {"error":"slots array must not be empty","slot_results":[],"success":false}
set_dhw_time_program | slots not JSON | - | 15 | XCTL0 | {"weekday":6,"slots":"monday"} |  | {"error":"invalid slots JSON: invalid character 'm' looking for beginning of value","slot_results":[],"success":false}
set_dhw_time_program | slots not a list | - | 15 | XCTL0 | {"weekday":6,"slots":"{}"} |  | {"error":"invalid slots JSON: json: cannot unmarshal object into Go value of type []map[string]interface {}","slot_results":[],"success":false}
set_dhw_time_program | fractional hour | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":20.5,\"end_minute\":0}]"} |  | {"error":"slot 0: end_hour must be an integer, got 20.5","slot_results":[],"success":false}
set_dhw_time_program | missing minute | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":1}]"} |  | {"error":"slot 0: start_minute is required","slot_results":[],"success":false}
set_dhw_time_program | text temperature | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":\"20\"}]"} |  | {"error":"slot 0: temperature_c must be a number","slot_results":[],"success":false}
set_dhw_time_program | no temperature | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 31>15/b555:a6ff02060001051e1500ffff 31>15/b555:a3ff02 31>15/b555:a4ff02 31>15/b555:a5ff020600 | {"error":null,"slot_results":[{"accepted":true,"error_code":0,"error_description":"accepted","slot_index":0}],"success":true}
set_dhw_time_program | two slots | - | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0},{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} | 31>15/b555:a3ff02 | {"error":"slot count 2 exceeds max_slots 1","slot_results":[],"success":false}
set_dhw_time_program | source not admitted | unadmitted | 15 | XCTL0 | {"weekday":6,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0}]"} |  | {"error":"source selection not active","slot_results":[],"success":false}
set_dhw_time_program | slots not JSON without a source | unadmitted | 15 | XCTL0 | {"weekday":6,"slots":"x"} |  | {"error":"invalid slots JSON: invalid character 'x' looking for beginning of value","slot_results":[],"success":false}
set_zone_time_program | zone out of range | - | 15 | XCTL0 | {"kind":"heating","zone":3,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":20}]"} |  | {"error":"zone must be 0-2","slot_results":[],"success":false}
set_zone_time_program | temperature out of range | - | 15 | XCTL0 | {"kind":"heating","zone":0,"weekday":2,"slots":"[{\"start_hour\":5,\"start_minute\":30,\"end_hour\":21,\"end_minute\":0,\"temperature_c\":35}]"} | 31>15/b555:a30000 | {"error":"slot 0: temperature_c 35.0 out of range [5, 30]","slot_results":[],"success":false}
invoke | set_ext_register | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} | 31>15/b524:020102000f000000a03f | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":1,"payload":"AA==","prefix":null,"reply_kind":0,"value":null}}
invoke | set_ext_register at the boiler | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} | 31>08/b524:020102000f000000a03f | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":1,"payload":"AA==","prefix":null,"reply_kind":0,"value":null}}
invoke | set_ext_register remote opcode | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":6,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} | 31>15/b524:060102000f000000a03f | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":6,"optype":1,"payload":"AA==","prefix":null,"reply_kind":0,"value":null}}
invoke | set_ext_register refused | refuse write | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} | 31>15/b524:020102000f000000a03f | {"error":{"category":"TRANSIENT","code":"TIMEOUT","message":"router.Invoke send plane=system method=set_ext_register: bus send timeout: ebus: no response within timeout window"},"ok":false,"result":null}
invoke | get_ext_register | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}} | 31>15/b524:020002000f00 | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":0,"payload":"AwIPAAAAAAA=","prefix":"AwIPAA==","reply_addr":15,"reply_addr_hex":"000F","reply_group":2,"reply_kind":3,"value":"AAAAAA=="}}
invoke | get_ext_register refused | refuse read | 15 | XCTL0 | {"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}} | 31>15/b524:020002000f00 | {"error":{"category":"TRANSIENT","code":"TIMEOUT","message":"router.Invoke send plane=system method=get_ext_register: bus send timeout: ebus: no response within timeout window"},"ok":false,"result":null}
invoke | get_ext_register other selector | other selector | 15 | XCTL0 | {"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}} | 31>15/b524:020002000f00 | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":0,"payload":"AwIQAAAAAAA=","prefix":"AwIQAA==","reply_addr":16,"reply_addr_hex":"0010","reply_group":2,"reply_kind":3,"value":null}}
invoke | get_ext_register twice | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}} & {"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15}} | 31>15/b524:020002000f00 | {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":0,"payload":"AwIPAAAAAAA=","prefix":"AwIPAA==","reply_addr":15,"reply_addr_hex":"000F","reply_group":2,"reply_kind":3,"value":"AAAAAA=="}} & {"error":null,"ok":true,"result":{"addr":15,"addr_hex":"000F","group":2,"instance":0,"opcode":2,"optype":0,"payload":"AwIPAAAAAAA=","prefix":"AwIPAA==","reply_addr":15,"reply_addr_hex":"000F","reply_group":2,"reply_kind":3,"value":"AAAAAA=="}}
invoke | invalid opcode | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":3,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke params invalid: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | fractional group | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":1.5,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke params invalid: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | missing params | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register"} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke params invalid: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | null params | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":null} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke params invalid: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | text params | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":"x"} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke invalid params: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | source param | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63],"source":16}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke field \"source\" unsupported: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | unknown device | - | 15 | XCTL0 | {"address":82,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke missing device 0x52: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | unknown plane | - | 15 | XCTL0 | {"address":21,"plane":"none","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke missing plane \"none\": ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | unknown method | - | 15 | XCTL0 | {"address":21,"plane":"system","method":"none","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke missing method \"none\": ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | address too large | - | 15 | XCTL0 | {"address":256,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql query invalid address: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | negative address | - | 15 | XCTL0 | {"address":-1,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql query invalid address: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | source not admitted | unadmitted | 15 | XCTL0 | {"address":-1,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"source selection not active: ebus: payload does not match expected schema"},"ok":false,"result":null}
vaillant_errors | default target | - | 15 | XCTL0 | {} | 31>08/b503:0001 | {"first_active_error":1,"slots":[null,1,0,null,281]}
vaillant_errors | target_address 21 | - | 15 | XCTL0 | {"target_address":21} | 31>15/b503:0001 | {"first_active_error":1,"slots":[null,1,0,null,281]}
vaillant_errors | target_address null | - | 15 | XCTL0 | {"target_address":null} | 31>08/b503:0001 | {"first_active_error":1,"slots":[null,1,0,null,281]}
vaillant_errors | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_errors | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_errors | refused | refuse read | 15 | XCTL0 | {} | 31>08/b503:0001 | {"graphql_error":"b503mcp: UPSTREAM_RPC_FAILED: b503dispatcher: upstream rpc failed: bus send timeout: ebus: no response within timeout window"}
vaillant_errors | short reply | short b503 | 15 | XCTL0 | {} | 31>08/b503:0001 | {"graphql_error":"b503mcp: DECODE_FAILED: b503: payload shorter than required for selector: Currenterror wants 10 bytes, got 1"}
vaillant_errors | source not admitted | unadmitted | 15 | XCTL0 | {} | 31>08/b503:0001 | {"first_active_error":1,"slots":[null,1,0,null,281]}
vaillant_errors | not running | stopped | 15 | XCTL0 | {} |  | {"graphql_error":"b503mcp: TRANSPORT_DOWN"}
vaillant_service_current | default target | - | 15 | XCTL0 | {} | 31>08/b503:0002 | {"first_active_error":2,"slots":[null,2,0,null,281]}
vaillant_service_current | target_address 21 | - | 15 | XCTL0 | {"target_address":21} | 31>15/b503:0002 | {"first_active_error":2,"slots":[null,2,0,null,281]}
vaillant_service_current | target_address null | - | 15 | XCTL0 | {"target_address":null} | 31>08/b503:0002 | {"first_active_error":2,"slots":[null,2,0,null,281]}
vaillant_service_current | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_service_current | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_service_current | refused | refuse read | 15 | XCTL0 | {} | 31>08/b503:0002 | {"graphql_error":"b503mcp: UPSTREAM_RPC_FAILED: b503dispatcher: upstream rpc failed: bus send timeout: ebus: no response within timeout window"}
vaillant_service_current | short reply | short b503 | 15 | XCTL0 | {} | 31>08/b503:0002 | {"graphql_error":"b503mcp: DECODE_FAILED: b503: payload shorter than required for selector: Currentservice wants 10 bytes, got 1"}
vaillant_service_current | source not admitted | unadmitted | 15 | XCTL0 | {} | 31>08/b503:0002 | {"first_active_error":2,"slots":[null,2,0,null,281]}
vaillant_service_current | not running | stopped | 15 | XCTL0 | {} |  | {"graphql_error":"b503mcp: TRANSPORT_DOWN"}
vaillant_error_history | default target | - | 15 | XCTL0 | {} | 31>08/b503:0101 | {"first_active_error":1,"index":6,"slots":[null,1,0,null,281]}
vaillant_error_history | target_address 21 | - | 15 | XCTL0 | {"target_address":21} | 31>15/b503:0101 | {"first_active_error":1,"index":6,"slots":[null,1,0,null,281]}
vaillant_error_history | target_address null | - | 15 | XCTL0 | {"target_address":null} | 31>08/b503:0101 | {"first_active_error":1,"index":6,"slots":[null,1,0,null,281]}
vaillant_error_history | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_error_history | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_error_history | refused | refuse read | 15 | XCTL0 | {} | 31>08/b503:0101 | {"graphql_error":"b503mcp: UPSTREAM_RPC_FAILED: b503dispatcher: upstream rpc failed: bus send timeout: ebus: no response within timeout window"}
vaillant_error_history | short reply | short b503 | 15 | XCTL0 | {} | 31>08/b503:0101 | {"graphql_error":"b503mcp: DECODE_FAILED: b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1"}
vaillant_error_history | source not admitted | unadmitted | 15 | XCTL0 | {} | 31>08/b503:0101 | {"first_active_error":1,"index":6,"slots":[null,1,0,null,281]}
vaillant_error_history | not running | stopped | 15 | XCTL0 | {} |  | {"graphql_error":"b503mcp: TRANSPORT_DOWN"}
vaillant_service_history | default target | - | 15 | XCTL0 | {} | 31>08/b503:0102 | {"first_active_error":2,"index":6,"slots":[null,2,0,null,281]}
vaillant_service_history | target_address 21 | - | 15 | XCTL0 | {"target_address":21} | 31>15/b503:0102 | {"first_active_error":2,"index":6,"slots":[null,2,0,null,281]}
vaillant_service_history | target_address null | - | 15 | XCTL0 | {"target_address":null} | 31>08/b503:0102 | {"first_active_error":2,"index":6,"slots":[null,2,0,null,281]}
vaillant_service_history | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_service_history | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_service_history | refused | refuse read | 15 | XCTL0 | {} | 31>08/b503:0102 | {"graphql_error":"b503mcp: UPSTREAM_RPC_FAILED: b503dispatcher: upstream rpc failed: bus send timeout: ebus: no response within timeout window"}
vaillant_service_history | short reply | short b503 | 15 | XCTL0 | {} | 31>08/b503:0102 | {"graphql_error":"b503mcp: DECODE_FAILED: b503: payload shorter than required for selector: Servicehistory wants 11 bytes, got 1"}
vaillant_service_history | source not admitted | unadmitted | 15 | XCTL0 | {} | 31>08/b503:0102 | {"first_active_error":2,"index":6,"slots":[null,2,0,null,281]}
vaillant_service_history | not running | stopped | 15 | XCTL0 | {} |  | {"graphql_error":"b503mcp: TRANSPORT_DOWN"}
vaillant_errors_history | default target | - | 15 | XCTL0 | {} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 31>08/b503:010103 31>08/b503:010104 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":3,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":4,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | target_address 21 | - | 15 | XCTL0 | {"target_address":21} | 31>15/b503:010100 31>15/b503:010101 31>15/b503:010102 31>15/b503:010103 31>15/b503:010104 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":3,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":4,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | target_address null | - | 15 | XCTL0 | {"target_address":null} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 31>08/b503:010103 31>08/b503:010104 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":3,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":4,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_errors_history | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_errors_history | refused | refuse read | 15 | XCTL0 | {} | 31>08/b503:010100 | {"failure":{"code":"UPSTREAM_RPC_FAILED","index":0,"message":"b503dispatcher: upstream rpc failed: bus send timeout: ebus: no response within timeout window"},"records":[]}
vaillant_errors_history | short reply | short b503 | 15 | XCTL0 | {} | 31>08/b503:010100 | {"failure":{"code":"DECODE_FAILED","index":0,"message":"b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1"},"records":[]}
vaillant_errors_history | source not admitted | unadmitted | 15 | XCTL0 | {} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 31>08/b503:010103 31>08/b503:010104 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":3,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":4,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | not running | stopped | 15 | XCTL0 | {} |  | {"failure":{"code":"TRANSPORT_DOWN","index":0,"message":"b503mcp: TRANSPORT_DOWN"},"records":[]}
vaillant_capabilities | default target | - | 15 | XCTL0 | {} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | target_address 21 | - | 15 | XCTL0 | {"target_address":21} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | target_address null | - | 15 | XCTL0 | {"target_address":null} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_capabilities | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_capabilities | refused | refuse read | 15 | XCTL0 | {} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | short reply | short b503 | 15 | XCTL0 | {} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | source not admitted | unadmitted | 15 | XCTL0 | {} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_capabilities | not running | stopped | 15 | XCTL0 | {} |  | {"vaillant_b503":{"available":false,"reason":"UNKNOWN"}}
vaillant_live_monitor_session | default target | - | 15 | XCTL0 | {} |  | {"owned":false,"state":"Idle"}
vaillant_live_monitor_session | target_address 21 | - | 15 | XCTL0 | {"target_address":21} |  | {"owned":false,"state":"Idle"}
vaillant_live_monitor_session | target_address null | - | 15 | XCTL0 | {"target_address":null} |  | {"owned":false,"state":"Idle"}
vaillant_live_monitor_session | target_address 256 | - | 15 | XCTL0 | {"target_address":256} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 256"}
vaillant_live_monitor_session | target_address -1 | - | 15 | XCTL0 | {"target_address":-1} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got -1"}
vaillant_live_monitor_session | source not admitted | unadmitted | 15 | XCTL0 | {} |  | {"owned":false,"state":"Idle"}
vaillant_live_monitor_session | not running | stopped | 15 | XCTL0 | {} |  | {"owned":false,"state":"Idle"}
vaillant_error_history | index 0 | - | 15 | XCTL0 | {"index":0} | 31>08/b503:010100 | {"first_active_error":1,"index":0,"slots":[null,1,0,null,281]}
vaillant_error_history | index 3 | - | 15 | XCTL0 | {"index":3} | 31>08/b503:010103 | {"first_active_error":1,"index":3,"slots":[null,1,0,null,281]}
vaillant_error_history | index 255 | - | 15 | XCTL0 | {"index":255} | 31>08/b503:0101ff | {"first_active_error":1,"index":255,"slots":[null,1,0,null,281]}
vaillant_error_history | index 256 | - | 15 | XCTL0 | {"index":256} |  | {"graphql_error":"INVALID_ARGUMENT: index must be 0-255, got 256"}
vaillant_error_history | index -1 | - | 15 | XCTL0 | {"index":-1} |  | {"graphql_error":"INVALID_ARGUMENT: index must be 0-255, got -1"}
vaillant_service_history | index 0 | - | 15 | XCTL0 | {"index":0} | 31>08/b503:010200 | {"first_active_error":2,"index":0,"slots":[null,2,0,null,281]}
vaillant_service_history | index 3 | - | 15 | XCTL0 | {"index":3} | 31>08/b503:010203 | {"first_active_error":2,"index":3,"slots":[null,2,0,null,281]}
vaillant_service_history | index 255 | - | 15 | XCTL0 | {"index":255} | 31>08/b503:0102ff | {"first_active_error":2,"index":255,"slots":[null,2,0,null,281]}
vaillant_service_history | index 256 | - | 15 | XCTL0 | {"index":256} |  | {"graphql_error":"INVALID_ARGUMENT: index must be 0-255, got 256"}
vaillant_service_history | index -1 | - | 15 | XCTL0 | {"index":-1} |  | {"graphql_error":"INVALID_ARGUMENT: index must be 0-255, got -1"}
vaillant_errors_history | limit 1 | - | 15 | XCTL0 | {"limit":1} | 31>08/b503:010100 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | limit 3 | - | 15 | XCTL0 | {"limit":3} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | limit 16 | - | 15 | XCTL0 | {"limit":16} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 31>08/b503:010103 31>08/b503:010104 31>08/b503:010105 31>08/b503:010106 31>08/b503:010107 31>08/b503:010108 31>08/b503:010109 31>08/b503:01010a 31>08/b503:01010b 31>08/b503:01010c 31>08/b503:01010d 31>08/b503:01010e 31>08/b503:01010f | {"failure":null,"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":2,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":3,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":4,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":5,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":6,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":7,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":8,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":9,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":10,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":11,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":12,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":13,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":14,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":15,"slots":[null,1,0,null,281]}]}
vaillant_errors_history | limit 0 | - | 15 | XCTL0 | {"limit":0} |  | {"graphql_error":"INVALID_ARGUMENT: limit must be between 1 and 16"}
vaillant_errors_history | limit 17 | - | 15 | XCTL0 | {"limit":17} |  | {"graphql_error":"INVALID_ARGUMENT: limit must be between 1 and 16"}
vaillant_errors_history | limit -1 | - | 15 | XCTL0 | {"limit":-1} |  | {"graphql_error":"INVALID_ARGUMENT: limit must be between 1 and 16"}
vaillant_errors_history | partial list | stop at 2 | 15 | XCTL0 | {"limit":4} | 31>08/b503:010100 31>08/b503:010101 31>08/b503:010102 | {"failure":{"code":"DECODE_FAILED","index":2,"message":"b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1"},"records":[{"first_active_error":1,"index":0,"slots":[null,1,0,null,281]},{"first_active_error":1,"index":1,"slots":[null,1,0,null,281]}]}
vaillant_live_monitor | restart fence {"action": "enable"} | - | 15 | XCTL0 | {"action":"enable"} |  | {"graphql_error":"b503mcp: UNKNOWN"}
vaillant_live_monitor | not running {"action": "enable"} | stopped | 15 | XCTL0 | {"action":"enable"} |  | {"graphql_error":"b503mcp: UNKNOWN"}
vaillant_live_monitor | restart fence {"action": "read"} | - | 15 | XCTL0 | {"action":"read"} |  | {"graphql_error":"b503mcp: SESSION_BUSY"}
vaillant_live_monitor | not running {"action": "read"} | stopped | 15 | XCTL0 | {"action":"read"} |  | {"graphql_error":"b503mcp: SESSION_BUSY"}
vaillant_live_monitor | restart fence {"action": "disable"} | - | 15 | XCTL0 | {"action":"disable"} |  | {"graphql_error":"issuer_token required for disable"}
vaillant_live_monitor | not running {"action": "disable"} | stopped | 15 | XCTL0 | {"action":"disable"} |  | {"graphql_error":"issuer_token required for disable"}
vaillant_live_monitor | restart fence {"action": "disable", "issuer_token": "other"} | - | 15 | XCTL0 | {"action":"disable","issuer_token":"other"} |  | {"graphql_error":"b503mcp: SESSION_BUSY"}
vaillant_live_monitor | not running {"action": "disable", "issuer_token": "other"} | stopped | 15 | XCTL0 | {"action":"disable","issuer_token":"other"} |  | {"graphql_error":"b503mcp: SESSION_BUSY"}
vaillant_live_monitor | restart fence {"action": "write"} | - | 15 | XCTL0 | {"action":"write"} |  | {"graphql_error":"invalid action (must be enable|read|disable)"}
vaillant_live_monitor | not running {"action": "write"} | stopped | 15 | XCTL0 | {"action":"write"} |  | {"graphql_error":"invalid action (must be enable|read|disable)"}
vaillant_live_monitor | restart fence {"action": "write", "target_address": 300} | - | 15 | XCTL0 | {"action":"write","target_address":300} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 300"}
vaillant_live_monitor | not running {"action": "write", "target_address": 300} | stopped | 15 | XCTL0 | {"action":"write","target_address":300} |  | {"graphql_error":"INVALID_ARGUMENT: target_address must be 0-255, got 300"}
set_circuit_config | regulator at 15 | - | 15 | XCTL0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>15/b524:020102000f009a99993f 31>15/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at 15 | - | 15 | XCTL0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>15/b524:0201030022000000a441 31>15/b524:020003002200 | {"error":null,"success":true}
set_circuit_config | regulator at 35 | - | 35 | CTLV0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>35/b524:020102000f009a99993f 31>35/b524:020002000f00 | {"error":null,"success":true}
set_circuit_config | regulators at f6 and 35 | - | f6,35 | CTLV0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>35/b524:020102000f009a99993f 31>35/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at 35 | - | 35 | CTLV0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>35/b524:0201030022000000a441 31>35/b524:020003002200 | {"error":null,"success":true}
set_zone_config | regulators at f6 and 35 | - | f6,35 | CTLV0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>35/b524:0201030022000000a441 31>35/b524:020003002200 | {"error":null,"success":true}
set_circuit_config | regulator at 75 | - | 75 | BASS0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>75/b524:020102000f009a99993f 31>75/b524:020002000f00 | {"error":null,"success":true}
set_circuit_config | regulators at f6 and 75 | - | f6,75 | BASS0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>75/b524:020102000f009a99993f 31>75/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at 75 | - | 75 | BASS0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>75/b524:0201030022000000a441 31>75/b524:020003002200 | {"error":null,"success":true}
set_zone_config | regulators at f6 and 75 | - | f6,75 | BASS0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>75/b524:0201030022000000a441 31>75/b524:020003002200 | {"error":null,"success":true}
set_circuit_config | regulator at f5 | - | f5 | CTLS0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>f5/b524:020102000f009a99993f 31>f5/b524:020002000f00 | {"error":null,"success":true}
set_circuit_config | regulators at f6 and f5 | - | f6,f5 | CTLS0 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>f5/b524:020102000f009a99993f 31>f5/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at f5 | - | f5 | CTLS0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>f5/b524:0201030022000000a441 31>f5/b524:020003002200 | {"error":null,"success":true}
set_zone_config | regulators at f6 and f5 | - | f6,f5 | CTLS0 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>f5/b524:0201030022000000a441 31>f5/b524:020003002200 | {"error":null,"success":true}
set_circuit_config | regulator at 76 | - | 76 | VRC70 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>76/b524:020102000f009a99993f 31>76/b524:020002000f00 | {"error":null,"success":true}
set_circuit_config | regulators at f6 and 76 | - | f6,76 | VRC70 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>76/b524:020102000f009a99993f 31>76/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at 76 | - | 76 | VRC70 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>76/b524:0201030022000000a441 31>76/b524:020003002200 | {"error":null,"success":true}
set_zone_config | regulators at f6 and 76 | - | f6,76 | VRC70 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>76/b524:0201030022000000a441 31>76/b524:020003002200 | {"error":null,"success":true}
set_circuit_config | regulator at f6 | - | f6 | XYZ99 | {"index":0,"field":"circuit_heating_curve_factor","value":"1.2"} | 31>f6/b524:020102000f009a99993f 31>f6/b524:020002000f00 | {"error":null,"success":true}
set_zone_config | regulator at f6 | - | f6 | XYZ99 | {"index":0,"field":"heating_zone_room_manual_temperature_setpoint","value":"20.5"} | 31>f6/b524:0201030022000000a441 31>f6/b524:020003002200 | {"error":null,"success":true}
invoke | method system get_operational_data | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"get_operational_data","params":{"op":1}} | 31>08/b504:01 | {"error":null,"ok":true,"result":{"op":1,"payload":"AQFCA0QFRgc="}}
invoke | method system set_operational_data | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"set_operational_data","params":{"op":1,"data":[5,6]}} | 31>08/b505:010506 | {"error":null,"ok":true,"result":{"op":1,"payload":"AQUGAUIDRAVGBw=="}}
invoke | method system get_register | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"get_register","params":{"addr":1027}} | 31>08/b509:0d0403 | {"error":null,"ok":true,"result":{"addr":1027,"addr_hex":"0403","cmd":13,"payload":"AAA=","value":"AAA="}}
invoke | method system set_register | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"set_register","params":{"addr":1027,"data":[9]}} | 31>08/b509:0e040309 | {"error":null,"ok":true,"result":{"addr":1027,"addr_hex":"0403","cmd":14,"payload":null,"value":null}}
invoke | method system get_ext_register | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"get_ext_register","params":{"opcode":6,"group":9,"instance":1,"addr":7}} | 31>08/b524:060009010700 | {"error":null,"ok":true,"result":{"addr":7,"addr_hex":"0007","group":9,"instance":1,"opcode":6,"optype":0,"payload":"AwkHAAAAAAA=","prefix":"AwkHAA==","reply_addr":7,"reply_addr_hex":"0007","reply_group":9,"reply_kind":3,"value":"AAAAAA=="}}
invoke | method system set_ext_register | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"set_ext_register","params":{"op":2,"group":3,"instance":2,"addr":34,"payload":[0,0,164,65]}} | 31>08/b524:0201030222000000a441 | {"error":null,"ok":true,"result":{"addr":34,"addr_hex":"0022","group":3,"instance":2,"opcode":2,"optype":1,"payload":"AA==","prefix":null,"reply_kind":0,"value":null}}
invoke | method system read_timer | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"read_timer","params":{"sel1":1,"sel2":2,"sel3":3,"weekday":4}} | 31>08/b524:0301020304 | {"error":null,"ok":true,"result":{"opcode":3,"payload":"AwYAGAA=","sel1":1,"sel2":2,"sel3":3,"value":"AwYAGAA=","weekday":4}}
invoke | method system read_raw | - | 15 | XCTL0 | {"address":8,"plane":"system","method":"read_raw","params":{"payload":[2,0,2,0,15,0]}} | 31>08/b524:020002000f00 | {"error":null,"ok":true,"result":{"request_payload":"AgACAA8A","response_payload":"AwIPAAAAAAA=","value":"AwIPAAAAAAA="}}
invoke | method heating get_status | - | 15 | XCTL0 | {"address":8,"plane":"heating","method":"get_status","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"heating\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method heating set_target_temp | - | 15 | XCTL0 | {"address":8,"plane":"heating","method":"set_target_temp"} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"heating\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method heating get_parameters | - | 15 | XCTL0 | {"address":8,"plane":"heating","method":"get_parameters","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"heating\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method heating get_energy_stats | - | 15 | XCTL0 | {"address":8,"plane":"heating","method":"get_energy_stats","params":{"period":1,"usage":2}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"heating\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method dhw get_status | - | 15 | XCTL0 | {"address":8,"plane":"dhw","method":"get_status","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"dhw\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method dhw set_target_temp | - | 15 | XCTL0 | {"address":8,"plane":"dhw","method":"set_target_temp"} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"dhw\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method dhw get_parameters | - | 15 | XCTL0 | {"address":8,"plane":"dhw","method":"get_parameters","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"dhw\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method dhw get_energy_stats | - | 15 | XCTL0 | {"address":8,"plane":"dhw","method":"get_energy_stats","params":{"period":1,"usage":2}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"dhw\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method solar get_status | - | 15 | XCTL0 | {"address":8,"plane":"solar","method":"get_status","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"solar\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method solar get_solar_yield | - | 15 | XCTL0 | {"address":8,"plane":"solar","method":"get_solar_yield","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"solar\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method solar get_parameters | - | 15 | XCTL0 | {"address":8,"plane":"solar","method":"get_parameters","params":{}} |  | {"error":{"category":"INVALID","code":"INVALID_PAYLOAD","message":"graphql invoke plane \"solar\" not routable: ebus: payload does not match expected schema"},"ok":false,"result":null}
invoke | method timer read_timer_config | - | 15 | XCTL0 | {"address":8,"plane":"timer","method":"read_timer_config","params":{"zone":0,"hc":0}} | 31>08/b555:a30000 | {"error":null,"ok":true,"result":{"available":true,"has_temperature":true,"hc":0,"max_slots":1,"max_temp_c":30,"min_duration":10,"min_temp_c":5,"opcode":163,"payload":"AAEKCgEBBR4A","status":0,"temp_slots":1,"time_resolution":10,"zone":0}}
invoke | method timer read_timer_slots | - | 15 | XCTL0 | {"address":8,"plane":"timer","method":"read_timer_slots","params":{"zone":0,"hc":0}} | 31>08/b555:a40000 | {"error":null,"ok":true,"result":{"available":true,"hc":0,"opcode":164,"payload":"AAEBAQEBAQEAAA==","slots_per_day":[1,1,1,1,1,1,1],"status":0,"zone":0}}
invoke | method timer read_timer | - | 15 | XCTL0 | {"address":8,"plane":"timer","method":"read_timer","params":{"zone":0,"hc":0,"weekday":3,"slot":0}} | 31>08/b555:a500000300 | {"error":null,"ok":true,"result":{"available":true,"end_hour":24,"end_minute":0,"hc":0,"opcode":165,"payload":"AAAAGADIAA==","slot":0,"start_hour":0,"start_minute":0,"status":0,"temperature_c":20,"temperature_raw":200,"weekday":3,"zone":0}}
invoke | method timer write_timer | - | 15 | XCTL0 | {"address":8,"plane":"timer","method":"write_timer","params":{"zone":0,"hc":0,"weekday":3,"slot":0,"slot_count":1,"start_hour":5,"start_minute":30,"end_hour":21,"end_minute":0,"temperature":205}} | 31>08/b555:a60000030001051e1500cd00 | {"error":null,"ok":true,"result":{"accepted":true,"error_code":0,"hc":0,"opcode":166,"payload":"AA==","slot":0,"weekday":3,"zone":0}}
`
