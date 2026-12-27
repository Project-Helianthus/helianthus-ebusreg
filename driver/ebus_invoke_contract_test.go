package driver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const manualWrite = `{"address":21,"plane":"system","method":"set_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15,"data":[0,0,160,63]},"intent":"MUTATE","allow_dangerous":true,"idempotency_key":"synthetic"}`
const manualRead = `{"address":21,"plane":"system","method":"get_ext_register","params":{"opcode":2,"group":2,"instance":0,"addr":15},"intent":"READ_ONLY","allow_dangerous":false}`

func manualCall(t *testing.T, f *methodFixture, ctx context.Context, args string) manualInvokeReply {
	t.Helper()
	output := awaitMethodOutcome(t, f.callWithContext(t, ctx, "invoke", args))
	raw, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	var reply manualInvokeReply
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func requireManualError(t *testing.T, reply manualInvokeReply, code, message string) {
	t.Helper()
	if reply.OK || reply.Result != nil || reply.Error == nil || reply.Error.Code != code || !strings.Contains(reply.Error.Message, message) {
		t.Fatalf("invoke reply = %+v, error = %+v, want %s containing %q", reply, reply.Error, code, message)
	}
}

func requireManualFrames(t *testing.T, f *methodFixture, want ...string) {
	t.Helper()
	frames := retainedCallsFrames(f.built)
	for i, frame := range frames {
		frames[i] = strings.ReplaceAll(frame, " ", "/")
	}
	if !slices.Equal(frames, want) {
		t.Fatalf("sent %v (%d frames), want %v (%d frames)", frames, len(frames), want, len(want))
	}
}

func TestManualInvokeClassifiesBeforeDispatch(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	ctx := context.Background()
	for _, tc := range []struct {
		name, args, code, message string
	}{
		{"missing intent", strings.Replace(manualWrite, `"intent":"MUTATE",`, "", 1), "INVALID_ARGUMENT", "invalid intent"},
		{"invalid intent precedes lookup", strings.ReplaceAll(strings.ReplaceAll(manualWrite, `"address":21`, `"address":99`), "MUTATE", "read_only"), "INVALID_ARGUMENT", "invalid intent"},
		{"missing confirmation", strings.Replace(manualWrite, `"allow_dangerous":true,`, "", 1), "INVALID_ARGUMENT", "invalid allow_dangerous"},
		{"nonboolean confirmation", strings.Replace(manualWrite, `"allow_dangerous":true`, `"allow_dangerous":"true"`, 1), "INVALID_ARGUMENT", "invalid allow_dangerous"},
		{"unconfirmed mutation", strings.Replace(manualWrite, `"allow_dangerous":true`, `"allow_dangerous":false`, 1), "PERMISSION_DENIED", "allow_dangerous=true"},
		{"missing replay key", strings.Replace(manualWrite, `,"idempotency_key":"synthetic"`, "", 1), "PERMISSION_DENIED", "idempotency_key"},
		{"whitespace replay key", strings.Replace(manualWrite, "synthetic", " ", 1), "PERMISSION_DENIED", "idempotency_key"},
		{"read intent on write", strings.ReplaceAll(manualWrite, "MUTATE", "READ_ONLY"), "PERMISSION_DENIED", "mutating/unknown method"},
		{"read intent on unknown", strings.ReplaceAll(manualRead, "get_ext_register", "unknown"), "PERMISSION_DENIED", "mutating/unknown method"},
		{"confirmed intent on unknown", strings.ReplaceAll(manualWrite, "set_ext_register", "unknown"), "INVALID_ARGUMENT", `router.Invoke missing method "unknown"`},
		{"unknown target", strings.ReplaceAll(manualRead, `"address":21`, `"address":99`), "NOT_FOUND", "unknown device"},
		{"unknown plane", strings.ReplaceAll(manualRead, `"system"`, `" system "`), "INVALID_ARGUMENT", "unknown plane"},
		{"fractional address", strings.ReplaceAll(manualRead, `"address":21`, `"address":21.5`), "INVALID_ARGUMENT", "invalid address"},
		{"negative timeout", strings.TrimSuffix(manualRead, "}") + `,"timeout_ms":-1}`, "INVALID_ARGUMENT", "invalid timeout_ms"},
		{"fractional timeout", strings.TrimSuffix(manualRead, "}") + `,"timeout_ms":1.5}`, "INVALID_ARGUMENT", "invalid timeout_ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireManualError(t, manualCall(t, f, ctx, tc.args), tc.code, tc.message)
			requireManualFrames(t, f)
		})
	}
	reply := manualCall(t, f, ctx, manualRead)
	if !reply.OK || reply.Error != nil || !reflect.DeepEqual(reply.Result.(map[string]any)["value"], map[string]any{"Valid": true, "Value": "AAAAAA=="}) {
		t.Fatalf("classified read = %+v", reply)
	}
	requireManualFrames(t, f, "31>15/b524:020002000f00")
}

type manualClassificationPlane struct {
	registry.Plane
	methods []registry.Method
}

func (p manualClassificationPlane) Methods() []registry.Method { return p.methods }

type manualClassificationMethod struct {
	registry.Method
	readOnly bool
}

func (manualClassificationMethod) Name() string     { return "same" }
func (m manualClassificationMethod) ReadOnly() bool { return m.readOnly }

func TestManualInvokeClassifiesTheFirstMatchingMethod(t *testing.T) {
	call := manualInvocation{method: "same", readOnly: true}
	write := manualClassificationMethod{}
	read := manualClassificationMethod{readOnly: true}
	if err := call.authorize(manualClassificationPlane{methods: []registry.Method{write, read}}); !errors.Is(err, errInvokePermission) {
		t.Fatalf("mutating first match returned %v, want permission denial", err)
	}
	if err := call.authorize(manualClassificationPlane{methods: []registry.Method{read, write}}); err != nil {
		t.Fatalf("read-only first match returned %v", err)
	}
}

func TestManualInvokeKeepsNativeCommandsAndResults(t *testing.T) {
	mutations := map[string]bool{
		"set_operational_data": true, "set_register": true, "set_ext_register": true,
		"read_raw": true, "write_timer": true, "set_target_temp": true,
	}
	for _, recorded := range recordedMethodCalls(t) {
		if recorded.method != "invoke" || !strings.HasPrefix(recorded.name, "method ") {
			continue
		}
		t.Run(recorded.name, func(t *testing.T) {
			f := newMethodFixture(t, recorded.regulators, recorded.device)
			f.admit(t, 0x31, 0x36)
			arguments := decodeMethodJSON(t, recorded.arguments[0]).(map[string]any)
			arguments["intent"], arguments["allow_dangerous"] = "READ_ONLY", false
			if mutations[arguments["method"].(string)] {
				arguments["intent"], arguments["allow_dangerous"], arguments["idempotency_key"] = "MUTATE", true, "native"
			}
			raw, err := json.Marshal(arguments)
			if err != nil {
				t.Fatal(err)
			}
			reply := manualCall(t, f, context.Background(), string(raw))
			want := decodeMethodJSON(t, recorded.results[0]).(map[string]any)
			if want["ok"] == true {
				expected := map[string]any{}
				for name, value := range want["result"].(map[string]any) {
					valid := arguments["method"] != "set_ext_register" || (name != "prefix" && name != "value")
					expected[name] = map[string]any{"Valid": valid, "Value": value}
				}
				if !reply.OK || reply.Error != nil || !reflect.DeepEqual(reply.Result, expected) {
					t.Fatalf("invoke reply = %+v, want native result %v", reply, expected)
				}
			} else {
				requireManualError(t, reply, "INVALID_ARGUMENT", "not invokable")
			}
			requireManualFrames(t, f, recorded.frames...)
		})
	}
}

func TestManualInvokeReplaysOnlyTheSameMutation(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	ctx := context.Background()
	initial := manualCall(t, f, ctx, manualWrite)
	if !initial.OK || initial.Error != nil || !reflect.DeepEqual(initial.Result.(map[string]any)["optype"], map[string]any{"Valid": true, "Value": float64(1)}) {
		t.Fatalf("confirmed mutation = %+v", initial)
	}
	requireManualFrames(t, f, "31>15/b524:020102000f000000a03f")

	reordered := `{"allow_dangerous":true,"intent":"MUTATE","idempotency_key":" synthetic ","params":{"source":49,"data":[0,0,160,63],"addr":15,"instance":0,"group":2,"opcode":2},"method":"set_ext_register","plane":"system","address":21,"timeout_ms":500}`
	assertReplay := func(input string) {
		t.Helper()
		reply := manualCall(t, f, ctx, input)
		got, gotErr := json.Marshal(reply)
		want, wantErr := json.Marshal(initial)
		if gotErr != nil || wantErr != nil || string(got) != string(want) {
			t.Fatalf("replayed result = %s (%v), want %s (%v)", got, gotErr, want, wantErr)
		}
		requireManualFrames(t, f)
	}
	assertReplay(manualWrite)
	assertReplay(reordered)

	for _, change := range []struct{ field, old, updated string }{
		{"address", `"address":21`, `"address":8`},
		{"plane", `"system"`, `"timer"`},
		{"method", `"set_ext_register"`, `"set_register"`},
		{"params", `[0,0,160,63]`, `[0,0,128,63]`},
		{"intent", `"MUTATE"`, `" MUTATE "`},
	} {
		t.Run(change.field, func(t *testing.T) {
			args := strings.Replace(manualWrite, change.old, change.updated, 1)
			requireManualError(t, manualCall(t, f, ctx, args), "CONFLICT", "different payload")
			requireManualFrames(t, f)
		})
	}

	f.admit(t, 0, 5)
	requireManualError(t, manualCall(t, f, ctx, manualWrite), "CONFLICT", "different payload")
	requireManualFrames(t, f)
	if reply := manualCall(t, f, ctx, strings.Replace(manualWrite, "synthetic", "second", 1)); !reply.OK {
		t.Fatalf("different key = %+v, error %+v", reply, reply.Error)
	}
	requireManualFrames(t, f, "00>15/b524:020102000f000000a03f")
}

func TestManualInvokeUsesOnlyItsInstanceSource(t *testing.T) {
	left := newMethodFixture(t, []byte{0x15}, "XCTL0")
	right := newMethodFixture(t, []byte{0x15}, "XCTL0")
	left.admit(t, 0x31, 0x36)
	right.admit(t, 0, 5)
	ctx := context.Background()
	explicitLeft := strings.Replace(manualWrite, `"opcode":2`, `"source":49,"opcode":2`, 1)
	for _, input := range []string{explicitLeft, strings.ReplaceAll(explicitLeft, `"source":49`, `"source":0.5`)} {
		requireManualError(t, manualCall(t, right, ctx, input), "INVALID_ARGUMENT", "admitted source")
		requireManualFrames(t, right)
	}
	if reply := manualCall(t, left, ctx, explicitLeft); !reply.OK {
		t.Fatalf("left invoke = %+v, error %+v", reply, reply.Error)
	}
	requireManualFrames(t, left, "31>15/b524:020102000f000000a03f")
	if reply := manualCall(t, right, ctx, manualWrite); !reply.OK {
		t.Fatalf("right invoke = %+v, error %+v", reply, reply.Error)
	}
	requireManualFrames(t, right, "00>15/b524:020102000f000000a03f")
	if err := right.built.factory.Withdraw(right.built.key); err != nil {
		t.Fatal(err)
	}
	requireManualError(t, manualCall(t, right, ctx, manualWrite), "INVALID_ARGUMENT", sourceNotAdmitted)
	requireManualFrames(t, right)
}

func TestManualInvokeKeepsOneContract(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	legacy := typedRegisterWrite
	typed := semdriver.MemberKey{Namespace: "ebusreg", Instance: f.built.key, Node: semdriver.NodeID(f.registry.Root().ID), Local: "invoke"}
	ctx := context.WithValue(context.Background(), semdriver.SchemaRef("ebusreg.invoke"), typed)
	for _, tc := range []struct{ name, args, code, message string }{
		{"missing intent", legacy, "INVALID_ARGUMENT", "invalid intent"},
		{"unconfirmed", strings.Replace(manualWrite, `"allow_dangerous":true`, `"allow_dangerous":false`, 1), "PERMISSION_DENIED", "allow_dangerous=true"},
		{"advisory binding", strings.TrimSuffix(legacy, "}") + `,"binding":"typed"}`, "INVALID_ARGUMENT", `unknown argument "binding"`},
		{"malformed confirmation", strings.Replace(manualWrite, `"allow_dangerous":true`, `"allow_dangerous":[]`, 1), "INVALID_ARGUMENT", "invalid allow_dangerous"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireManualError(t, manualCall(t, f, ctx, tc.args), tc.code, tc.message)
			requireManualFrames(t, f)
		})
	}
	if reply := manualCall(t, f, ctx, manualWrite); !reply.OK || reply.Error != nil {
		t.Errorf("confirmed manual set_ext_register = %+v, error %+v", reply, reply.Error)
	}
	requireManualFrames(t, f, "31>15/b524:020102000f000000a03f")

	for _, vary := range []struct {
		name   string
		change func(*semdriver.MemberKey)
	}{
		{"namespace", func(key *semdriver.MemberKey) { key.Namespace = "other" }},
		{"instance", func(key *semdriver.MemberKey) { key.Instance = "other" }},
		{"node", func(key *semdriver.MemberKey) { key.Node += "/other" }},
		{"member", func(key *semdriver.MemberKey) { key.Local = "other" }},
	} {
		t.Run(vary.name, func(t *testing.T) {
			other := typed
			vary.change(&other)
			ctx := context.WithValue(context.Background(), semdriver.SchemaRef("ebusreg.invoke"), other)
			requireManualError(t, manualCall(t, f, ctx, legacy), "INVALID_ARGUMENT", "invalid intent")
			requireManualFrames(t, f)
		})
	}
	requireManualError(t, manualCall(t, f, context.Background(), legacy), "INVALID_ARGUMENT", "invalid intent")
	requireManualFrames(t, f)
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

func TestTypedInvokeRefusesInvalidArgumentsAndUnavailableBindings(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	ctx := context.Background()
	cut, binding := f.bindTypedInvoke(t)

	input := strings.TrimSuffix(typedRegisterWrite, "}") + `,"intent":"MUTATE"}`
	outcome, err := binding.Invoke(ctx, cut, []byte(input))
	if err != nil || outcome.Error != `decode arguments: unknown argument "intent"` || len(outcome.Native) != 0 || outcome.Receipt != "" || outcome.Operation != nil {
		t.Fatalf("typed call with manual argument = %+v, %v", outcome, err)
	}
	requireManualFrames(t, f)
	input = strings.Replace(typedRegisterWrite, `"opcode":2`, `"opcode":3`, 1)
	outcome, err = binding.Invoke(ctx, cut, []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	requireTypedInvokeOutcome(t, outcome, `{"ok":false,"error":{"message":"graphql invoke params invalid: ebus: payload does not match expected schema","code":"INVALID_PAYLOAD","category":"INVALID"},"result":null}`)
	requireManualFrames(t, f)

	for _, tc := range []struct {
		name, method string
		scope        semdriver.ScopeID
		schema       semdriver.SchemaRef
		input        string
	}{
		{"missing typed callback", "set_system_config", "ebusreg", "ebusreg.set_system_config", `{"field":"room_humidity_limit_maximum","value":"55"}`},
		{"wrong schema", "invoke", "ebusreg", "ebusreg.invoke", manualWrite},
		{"wrong scope", "invoke", "other", "ebusreg.invoke.typed", typedRegisterWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut, unavailable := f.bindTypedMethod(t, tc.method, tc.scope, tc.schema)
			outcome, err := unavailable.Invoke(ctx, cut, []byte(tc.input))
			requireUnavailableInvoke(t, outcome, err, "does not provide the selected typed schema and scope")
			requireManualFrames(t, f)
		})
	}
}

func TestTypedInvokeRefusesWithdrawnAndStaleGenerations(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	ctx := context.Background()
	cut, binding := f.bindTypedInvoke(t)
	f.fenceInvokeGeneration()
	outcome, err := binding.Invoke(ctx, cut, []byte(typedRegisterWrite))
	requireUnavailableInvoke(t, outcome, err, "withdrawn")
	requireManualFrames(t, f)

	original := f.built
	if report := original.Stop(ctx); report.Err != nil {
		t.Fatal(report.Err)
	}
	f.start(t, original.factory, 2)
	f.admit(t, 0x31, 0x36)
	outcome, err = binding.Invoke(ctx, cut, []byte(typedRegisterWrite))
	requireUnavailableInvoke(t, outcome, err, "replaced by another generation")
	requireManualFrames(t, f)
}

func (f *methodFixture) fenceInvokeGeneration() {
	f.tree.Registry.Fence(tree.Fence{Instance: tree.InstanceRef{Driver: Kind, Instance: f.built.key}, Generation: 1})
}

func requireUnavailableInvoke(t *testing.T, outcome tree.Outcome, err error, message string) {
	t.Helper()
	if !errors.Is(err, tree.ErrUnavailable) || !strings.Contains(err.Error(), message) || !reflect.DeepEqual(outcome, tree.Outcome{}) {
		t.Fatalf("refused typed call = %+v, %v, want unavailable with %q", outcome, err, message)
	}
}

func TestTypedInvokeCancellationPreventsNativeSend(t *testing.T) {
	for _, reason := range []string{"caller cancellation", "generation fence"} {
		t.Run(reason, func(t *testing.T) {
			f := newMethodFixture(t, []byte{0x15}, "XCTL0")
			f.admit(t, 0x31, 0x36)
			cut, binding := f.bindTypedInvoke(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			entered, resume := make(chan struct{}), make(chan struct{})
			defer close(resume)
			f.site.routeContext = func(ctx context.Context) {
				close(entered)
				select {
				case <-ctx.Done():
				case <-resume:
				}
			}
			done := make(chan tree.Outcome, 1)
			go func() {
				outcome, err := binding.Invoke(ctx, cut, []byte(typedRegisterWrite))
				if err != nil {
					outcome.Error = err.Error()
				}
				done <- outcome
			}()
			awaitMethodStep(t, "the typed request before send", entered)
			if reason == "caller cancellation" {
				cancel()
			} else {
				f.fenceInvokeGeneration()
			}
			select {
			case outcome := <-done:
				var reply invokeReply
				if err := json.Unmarshal(outcome.Native, &reply); err != nil || reply.OK || reply.Result != nil ||
					reply.Error == nil || !strings.Contains(reply.Error.Message, "context canceled") ||
					outcome.Error != "" || outcome.Receipt != "" || outcome.Operation != nil {
					t.Fatalf("canceled typed call = %+v, result %s", outcome, outcome.Native)
				}
			case <-time.After(steppedRefreshWatchdog):
				t.Fatal("the typed request did not observe cancellation")
			}
			requireManualFrames(t, f)
		})
	}
}

func TestManualInvokeCancellationAndTimeoutDoNotDispatchAgain(t *testing.T) {
	f := newMethodFixture(t, []byte{0x15}, "XCTL0")
	f.admit(t, 0x31, 0x36)
	var attempts atomic.Int32
	f.site.route = func() { attempts.Add(1) }

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	requireManualError(t, manualCall(t, f, canceled, manualWrite), "INTERNAL", "context canceled")
	expired, expire := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer expire()
	requireManualError(t, manualCall(t, f, expired, manualWrite), "TIMEOUT", "context deadline exceeded")
	requireManualFrames(t, f)
	if got := attempts.Load(); got != 0 {
		t.Fatalf("pre-dispatch cancellation attempts = %d, want 0", got)
	}

	f.site.routeContext = func(ctx context.Context) {
		if attempts.Load() == 1 {
			<-ctx.Done()
		}
	}
	short := strings.TrimSuffix(manualWrite, "}") + `,"timeout_ms":50}`
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	reply := manualCall(t, f, ctx, short)
	if ctx.Err() != nil {
		t.Fatal("invoke used the caller deadline instead of timeout_ms")
	}
	if failure := reply.Error; failure == nil || failure.Code != "TIMEOUT" || !failure.Retriable {
		t.Fatalf("timed out invoke = %v", reply)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("timed out dispatch attempts = %d, want 1", got)
	}
	requireManualFrames(t, f)

	if reply := manualCall(t, f, context.Background(), manualWrite); !reply.OK {
		t.Fatalf("retry after failed dispatch = %+v, error %+v", reply, reply.Error)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("total dispatch attempts = %d, want 2", got)
	}
	requireManualFrames(t, f, "31>15/b524:020102000f000000a03f")
}

type replayWaitingContext struct {
	context.Context
	onWait func()
}

func (ctx replayWaitingContext) Done() <-chan struct{} {
	ctx.onWait()
	return ctx.Context.Done()
}

func TestManualInvokeConcurrentReplayKeepsOneDispatch(t *testing.T) {
	replays := invokeReplays{entries: map[string]*invokeReplay{}}
	ctx := context.Background()
	active, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	var sends atomic.Int32
	run := func() ([]byte, error) {
		if sends.Add(1) == 1 {
			close(active)
		}
		<-resume
		return []byte("result"), nil
	}

	type outcome struct {
		result []byte
		err    error
	}
	invoke := func(ctx context.Context, payload string) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			result, err := replays.invoke(ctx, "key", []byte(payload), run)
			done <- outcome{result, err}
		}()
		return done
	}
	first := invoke(ctx, "same")
	awaitMethodStep(t, "first dispatch", active)
	_, conflict := replays.invoke(ctx, "key", []byte("different"), run)
	if !errors.Is(conflict, errInvokeConflict) {
		t.Fatalf("different in-flight payload = %v, want conflict", conflict)
	}

	waiting, waitingCanceled := make(chan struct{}), make(chan struct{})
	waiter, cancel := context.WithCancel(ctx)
	defer cancel()
	second := invoke(replayWaitingContext{ctx, sync.OnceFunc(func() { close(waiting) })}, "same")
	third := invoke(replayWaitingContext{waiter, sync.OnceFunc(func() { close(waitingCanceled) })}, "same")
	awaitMethodStep(t, "same-payload replay", waiting)
	awaitMethodStep(t, "cancelable replay", waitingCanceled)
	cancel()
	if reply := <-third; !errors.Is(reply.err, context.Canceled) || reply.result != nil {
		t.Fatalf("canceled waiter = %+v", reply)
	}
	unblock()
	result, replay := <-first, <-second
	if result.err != nil || replay.err != nil || string(result.result) != "result" || string(replay.result) != "result" {
		t.Fatalf("concurrent replies = %+v and %+v", result, replay)
	}
	result.result[0] = 'X'
	replay.result[0] = 'X'
	cached, err := replays.invoke(ctx, "key", []byte("same"), run)
	if err != nil || string(cached) != "result" || sends.Load() != 1 {
		t.Fatalf("cached reply = %q, %v after %d dispatches, want result after one", cached, err, sends.Load())
	}
}

func TestManualInvokeReleasesExpiredKeys(t *testing.T) {
	expired := &invokeReplay{
		signature: []byte("old"), expires: time.Now().Add(-time.Second),
	}
	replays := invokeReplays{entries: map[string]*invokeReplay{"key": expired}}
	calls := 0
	result, err := replays.invoke(context.Background(), "key", []byte("new"), func() ([]byte, error) {
		calls++
		return []byte("fresh"), nil
	})
	if err != nil || string(result) != "fresh" || calls != 1 {
		t.Fatalf("expired key returned %q, %v after %d dispatches", result, err, calls)
	}
}
