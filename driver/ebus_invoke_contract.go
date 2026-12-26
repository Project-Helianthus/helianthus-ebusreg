package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const (
	invokeTimeout   = 3 * time.Second
	invokeReplayTTL = 30 * time.Second
	readOnlyIntent  = "READ_ONLY"
	mutateIntent    = "MUTATE"
)

var (
	errInvokePermission        = errors.New("invoke permission denied")
	errInvokeConflict          = errors.New("invoke idempotency conflict")
	errInvokeSourceUnavailable = errors.New(sourceNotAdmitted)
)

type manualInvokeArguments struct {
	Address      any `json:"address"`
	Plane        any `json:"plane"`
	Method       any `json:"method"`
	Params       any `json:"params"`
	Intent       any `json:"intent"`
	Confirmation any `json:"allow_dangerous"`
	Key          any `json:"idempotency_key"`
	Timeout      any `json:"timeout_ms"`
}

type manualInvocation struct {
	address             byte
	plane, method       string
	params              map[string]any
	intent              string
	readOnly, confirmed bool
	key                 string
	timeout             time.Duration
}

func parseManualInvocation(raw []byte) (manualInvocation, error) {
	var args manualInvokeArguments
	if err := decodeMethodArguments(raw, &args); err != nil {
		return manualInvocation{}, fmt.Errorf("%s: %w", err, buserrors.ErrInvalidPayload)
	}
	address, ok := invokeByte(args.Address)
	if !ok {
		return manualInvocation{}, fmt.Errorf("invalid address: expected integer in range [0,255]: %w", buserrors.ErrInvalidPayload)
	}
	plane, _ := args.Plane.(string)
	if strings.TrimSpace(plane) == "" {
		return manualInvocation{}, fmt.Errorf("invalid plane: expected non-empty string: %w", buserrors.ErrInvalidPayload)
	}
	method, _ := args.Method.(string)
	if strings.TrimSpace(method) == "" {
		return manualInvocation{}, fmt.Errorf("invalid method: expected non-empty string: %w", buserrors.ErrInvalidPayload)
	}
	intent, _ := args.Intent.(string)
	normalizedIntent := strings.TrimSpace(intent)
	if normalizedIntent != readOnlyIntent && normalizedIntent != mutateIntent {
		return manualInvocation{}, fmt.Errorf("invalid intent: expected READ_ONLY or MUTATE: %w", buserrors.ErrInvalidPayload)
	}
	confirmed, ok := args.Confirmation.(bool)
	if !ok {
		return manualInvocation{}, fmt.Errorf("invalid allow_dangerous: expected boolean: %w", buserrors.ErrInvalidPayload)
	}
	timeout, err := manualInvokeTimeout(args.Timeout)
	if err != nil {
		return manualInvocation{}, err
	}
	params, _ := args.Params.(map[string]any)
	key, _ := args.Key.(string)
	return manualInvocation{
		address: address, plane: plane, method: method, params: params,
		intent: intent, readOnly: normalizedIntent == readOnlyIntent, confirmed: confirmed,
		key: strings.TrimSpace(key), timeout: timeout,
	}, nil
}

func invokeByte(raw any) (byte, bool) {
	number, ok := raw.(float64)
	if !ok || number < 0 || number > 255 || number != float64(byte(number)) {
		return 0, false
	}
	return byte(number), true
}

func manualInvokeTimeout(raw any) (time.Duration, error) {
	if raw == nil {
		return invokeTimeout, nil
	}
	ms, ok := raw.(float64)
	const maxMillis = (1<<63 - 1) / int64(time.Millisecond)
	if !ok || ms <= 0 || ms > float64(maxMillis) || ms != float64(int64(ms)) {
		return 0, fmt.Errorf("invalid timeout_ms: %w", buserrors.ErrInvalidPayload)
	}
	return time.Duration(int64(ms)) * time.Millisecond, nil
}

type typedInvokeContextKey struct{}

// WithTypedInvoke selects the typed argument and result contract for the resolved
// invoke member. A host uses it when dispatching a typed operation through the tree.
func WithTypedInvoke(ctx context.Context, member semdriver.MemberKey) context.Context {
	return context.WithValue(ctx, typedInvokeContextKey{}, member)
}

func (m instanceMethods) invokeContract(root semdriver.NodeRef) semdriver.NativeMethod {
	member := semdriver.MemberKey{
		Namespace: semdriver.NamespaceID(Kind), Instance: m.key, Node: semdriver.NodeID(root.ID), Local: "invoke",
	}
	replays := invokeReplays{entries: map[string]*invokeReplay{}}
	return func(ctx context.Context, data []byte) ([]byte, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		if typed, _ := ctx.Value(typedInvokeContextKey{}).(semdriver.MemberKey); typed == member {
			return m.invokeTyped(ctx, data)
		}
		result, err := m.invokeManual(ctx, &replays, data)
		if err != nil {
			return json.Marshal(manualInvokeReply{Error: classifyManualInvoke(err)})
		}
		return result, nil
	}
}

func (m instanceMethods) invokeManual(ctx context.Context, replays *invokeReplays, data []byte) ([]byte, error) {
	args, err := parseManualInvocation(data)
	if err != nil {
		return nil, err
	}
	devices, native, err := m.factory.runningViews(m.key)
	if err != nil {
		return nil, errInvokeSourceUnavailable
	}
	if devices == nil || native == nil {
		return nil, fmt.Errorf("invoke missing dependencies: %w", buserrors.ErrInvalidPayload)
	}
	plane, err := args.resolve(devices)
	if err != nil {
		return nil, err
	}
	call, cancel := context.WithTimeout(ctx, args.timeout)
	defer cancel()
	if err := call.Err(); err != nil {
		return nil, err
	}
	acquired, dispatch, release := m.dispatch(call)
	defer release()
	if acquired == nil {
		return nil, errInvokeSourceUnavailable
	}
	params, err := args.admittedParams(acquired.Source())
	if err != nil {
		return nil, err
	}
	if err := dispatch.Err(); err != nil {
		return nil, err
	}
	run := func() ([]byte, error) {
		if err := dispatch.Err(); err != nil {
			return nil, err
		}
		result, err := native.Invoke(dispatch, plane, args.method, params)
		if err != nil {
			if cause := call.Err(); cause != nil {
				return nil, cause
			}
			return nil, err
		}
		return json.Marshal(manualInvokeReply{OK: true, Result: result})
	}
	if args.readOnly {
		return run()
	}
	signature, err := json.Marshal([]any{args.address, args.plane, args.method, params, args.intent})
	if err != nil {
		return nil, fmt.Errorf("failed to canonicalize idempotency payload: %w", buserrors.ErrInvalidPayload)
	}
	return replays.invoke(dispatch, args.key, signature, run)
}

func (args manualInvocation) resolve(devices *registry.DeviceRegistry) (router.Plane, error) {
	entry, ok := devices.Lookup(args.address)
	if !ok || entry == nil {
		return nil, fmt.Errorf("unknown device 0x%02x: %w", args.address, buserrors.ErrNoSuchDevice)
	}
	for _, plane := range entry.Planes() {
		if plane == nil || plane.Name() != args.plane {
			continue
		}
		if err := args.authorize(plane); err != nil {
			return nil, err
		}
		routed, ok := plane.(router.Plane)
		if !ok {
			return nil, fmt.Errorf("plane %q not invokable: %w", args.plane, buserrors.ErrInvalidPayload)
		}
		return routed, nil
	}
	return nil, fmt.Errorf("unknown plane %q: %w", args.plane, buserrors.ErrInvalidPayload)
}

func (args manualInvocation) authorize(plane registry.Plane) error {
	if args.readOnly {
		for _, method := range plane.Methods() {
			if method != nil && method.Name() == args.method {
				if method.ReadOnly() {
					return nil
				}
				break
			}
		}
		return fmt.Errorf("READ_ONLY intent denied for mutating/unknown method: %w", errInvokePermission)
	}
	if !args.confirmed {
		return fmt.Errorf("MUTATE intent requires allow_dangerous=true: %w", errInvokePermission)
	}
	if args.key == "" {
		return fmt.Errorf("MUTATE intent requires idempotency_key: %w", errInvokePermission)
	}
	return nil
}

func (args manualInvocation) admittedParams(source byte) (map[string]any, error) {
	if raw, present := args.params["source"]; present {
		requested, ok := invokeByte(raw)
		if !ok || requested != source {
			return nil, fmt.Errorf("params.source must match the instance's admitted source: %w", buserrors.ErrInvalidPayload)
		}
	}
	params := maps.Clone(args.params)
	if params == nil {
		params = map[string]any{}
	}
	params["source"] = int(source)
	return params, nil
}

type invokeReplays struct {
	mu      sync.Mutex
	entries map[string]*invokeReplay
}

type invokeReplay struct {
	signature []byte
	done      chan struct{}
	result    []byte
	err       error
	expires   time.Time
}

func (r *invokeReplays) invoke(ctx context.Context, key string, signature []byte, run func() ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	now := time.Now()
	for key, entry := range r.entries {
		if !entry.expires.IsZero() && now.After(entry.expires) {
			delete(r.entries, key)
		}
	}
	if entry := r.entries[key]; entry != nil {
		r.mu.Unlock()
		if !bytes.Equal(entry.signature, signature) {
			return nil, fmt.Errorf("idempotency key reused with different payload: %w", errInvokeConflict)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-entry.done:
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return bytes.Clone(entry.result), entry.err
		}
	}
	entry := &invokeReplay{signature: signature, done: make(chan struct{})}
	r.entries[key] = entry
	r.mu.Unlock()

	result, err := run()

	r.mu.Lock()
	if err == nil {
		entry.result = bytes.Clone(result)
		entry.expires = time.Now().Add(invokeReplayTTL)
	} else {
		entry.err = err
		delete(r.entries, key)
	}
	close(entry.done)
	r.mu.Unlock()
	return result, err
}

type manualInvokeReply struct {
	OK     bool               `json:"ok"`
	Error  *manualInvokeError `json:"error"`
	Result any                `json:"result"`
}

type manualInvokeError struct {
	Message   string `json:"message"`
	Code      string `json:"code"`
	Retriable bool   `json:"retriable"`
}

func classifyManualInvoke(err error) *manualInvokeError {
	for _, class := range []struct {
		err       error
		code      string
		retriable bool
	}{
		{context.DeadlineExceeded, "TIMEOUT", true},
		{errInvokePermission, "PERMISSION_DENIED", false},
		{errInvokeConflict, "CONFLICT", false},
		{errInvokeSourceUnavailable, "INVALID_ARGUMENT", false},
		{buserrors.ErrInvalidPayload, "INVALID_ARGUMENT", false},
		{buserrors.ErrNoSuchDevice, "NOT_FOUND", false},
		{buserrors.ErrNACK, "PROTOCOL_ERROR", false},
		{buserrors.ErrTimeout, "TIMEOUT", true},
		{buserrors.ErrCRCMismatch, "PROTOCOL_ERROR", true},
		{buserrors.ErrTransportClosed, "BUS_UNAVAILABLE", false},
		{buserrors.ErrBusCollision, "BUS_UNAVAILABLE", true},
		{buserrors.ErrRetryExhausted, "BUS_UNAVAILABLE", true},
	} {
		if errors.Is(err, class.err) {
			return &manualInvokeError{err.Error(), class.code, class.retriable}
		}
	}
	return &manualInvokeError{Message: err.Error(), Code: "INTERNAL"}
}
