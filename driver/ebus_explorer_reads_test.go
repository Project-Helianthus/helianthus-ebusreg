package driver

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func explorerReplyEcho(frame protocol.Frame) []byte {
	return append([]byte{frame.Source, frame.Target}, frame.Data...)
}

func TestFactoryExplorerReadsSendTheExistingRequestsOnTheAdmittedInstance(t *testing.T) {
	var factory *Factory
	factory = retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		key := semdriver.InstanceKey("first")
		if frame.Source == 0x33 {
			key = "second"
		}
		built, err := factory.admissionInstance(key)
		if err != nil {
			t.Error(err)
		} else if !built.mu.TryLock() {
			t.Errorf("instance %q held its lock during the bus send", key)
		} else {
			built.mu.Unlock()
		}
		return explorerReplyEcho(frame)
	})
	first := startAdmittedRetainedCalls(t, factory, "first", 0x10, 0x19)
	second := startAdmittedRetainedCalls(t, factory, "second", 0x33, 0x38)
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		read  func() ([]byte, error)
		frame string
		reply []byte
		owner *instance
	}{
		{"group descriptor", func() ([]byte, error) { return factory.ExplorerB524GroupDescriptor("first", ctx, 0, 0x15, 0x02, 0x0B) },
			"10>15 b524:02000b000000", []byte{0x10, 0x15, 0x02, 0x00, 0x0B, 0x00, 0x00, 0x00}, first},
		{"group descriptor with the admitted source", func() ([]byte, error) {
			return factory.ExplorerB524GroupDescriptor("second", ctx, 0x33, 0x08, 0x06, 0x01)
		},
			"33>08 b524:060001000000", []byte{0x33, 0x08, 0x06, 0x00, 0x01, 0x00, 0x00, 0x00}, second},
		{"instance", func() ([]byte, error) { return factory.ExplorerB524Instance("second", ctx, 0, 0x15, 0x06, 0x0C, 0x07) },
			"33>15 b524:06000c070000", []byte{0x33, 0x15, 0x06, 0x00, 0x0C, 0x07, 0x00, 0x00}, second},
		{"register", func() ([]byte, error) {
			return factory.ExplorerB524Register("first", ctx, 0, 0x08, 0x02, 0x09, 0x04, 0x1234)
		},
			"10>08 b524:020009043412", []byte{0x10, 0x08, 0x02, 0x00, 0x09, 0x04, 0x34, 0x12}, first},
		{"b509 register", func() ([]byte, error) { return factory.ExplorerB509Register("second", ctx, 0, 0x08, 0x0D, 0x1234) },
			"33>08 b509:0d1234", []byte{0x33, 0x08, 0x0D, 0x12, 0x34}, second},
		{"b509 passive register", func() ([]byte, error) { return factory.ExplorerB509Register("first", ctx, 0x10, 0x15, 0x29, 0x00A5) },
			"10>15 b509:2900a5", []byte{0x10, 0x15, 0x29, 0x00, 0xA5}, first},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retainedCallsFrames(first)
			retainedCallsFrames(second)
			got, err := tc.read()
			if err != nil || !slices.Equal(got, tc.reply) {
				t.Fatalf("response = %x, error = %v, want %x", got, err, tc.reply)
			}
			other := first
			if tc.owner == first {
				other = second
			}
			if frames, want := retainedCallsFrames(tc.owner), []string{tc.frame}; !slices.Equal(frames, want) {
				t.Errorf("owner frames = %v, want %v", frames, want)
			}
			if frames := retainedCallsFrames(other); len(frames) != 0 {
				t.Errorf("independent instance saw %v", frames)
			}
		})
	}
}

func TestFactoryExplorerIdentificationChunksAreSeparateFromRegisterReads(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		return append([]byte{0x00}, strings.Repeat(string([]byte{frame.Data[0]}), 8)...)
	})
	built := startAdmittedRetainedCalls(t, factory, "ident", 0x10, 0x19)
	ctx := context.Background()
	var frames []string
	for chunk := byte(0x24); chunk <= 0x27; chunk++ {
		got, err := factory.ExplorerIdentificationChunk("ident", ctx, 0, 0x15, chunk)
		want := append([]byte{0x00}, strings.Repeat(string([]byte{chunk}), 8)...)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("chunk 0x%02x = %x, error = %v, want %x", chunk, got, err, want)
		}
		frames = append(frames, retainedCallsFrames(built)...)
	}
	if want := []string{"10>15 b509:24", "10>15 b509:25", "10>15 b509:26", "10>15 b509:27"}; !slices.Equal(frames, want) {
		t.Fatalf("chunk frames = %v, want %v", frames, want)
	}
	for _, chunk := range []byte{0x00, 0x23, 0x28, 0x0D} {
		if _, err := factory.ExplorerIdentificationChunk("ident", ctx, 0, 0x15, chunk); !errors.Is(err, ErrExplorerReadProfile) || ExplorerSourceUnavailable(err) {
			t.Errorf("chunk 0x%02x error = %v, want a read profile error", chunk, err)
		}
	}
	if _, err := factory.ExplorerB509Register("ident", ctx, 0, 0x15, 0x24, 0x0001); !errors.Is(err, ErrExplorerReadProfile) {
		t.Errorf("a register read with a chunk selector as its opcode: %v", err)
	}
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("rejected profiles sent %v", got)
	}
}

func TestFactoryExplorerReadsPreserveEmptyResponsesAndFailures(t *testing.T) {
	mode := "empty"
	factory := retainedCallsFactory(t, func(protocol.Frame) []byte {
		if mode == "empty" {
			return []byte{}
		}
		return nil
	})
	built := startAdmittedRetainedCalls(t, factory, "replies", 0x10, 0x19)
	ctx := context.Background()
	got, err := factory.ExplorerB524Register("replies", ctx, 0, 0x15, 0x02, 1, 0, 3)
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty response = %#v, error = %v", got, err)
	}
	if frames := retainedCallsFrames(built); len(frames) != 1 {
		t.Fatalf("empty response frames = %v", frames)
	}

	mode = "nack"
	probe := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x10, Target: 0x15, Primary: 0xB5, Secondary: 0x09, Data: []byte{0x0D, 0x00, 0x01}}
	_, direct := built.substrate.Bus.Send(ctx, probe)
	directFrames := retainedCallsFrames(built)
	if direct == nil || len(directFrames) == 0 {
		t.Fatalf("direct bus send = %v with %v", direct, directFrames)
	}
	got, err = factory.ExplorerB509Register("replies", ctx, 0, 0x15, 0x0D, 0x0001)
	if got != nil || err == nil || ExplorerSourceUnavailable(err) || errors.Is(err, ErrExplorerEmptyResponse) {
		t.Fatalf("failed read = %x, error = %v; want an ordinary transport failure", got, err)
	}
	if frames := retainedCallsFrames(built); len(frames) != len(directFrames) {
		t.Fatalf("a failed read produced %d wire frames, one direct bus send produces %d", len(frames), len(directFrames))
	}
}

func TestFactoryExplorerReadsAreUnavailableWithoutARunningAdmittedInstance(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte { return explorerReplyEcho(frame) })
	built := constructRetainedCalls(t, factory, "known", 0)
	ctx := context.Background()
	assertUnavailable := func(label, key string, source byte, ctx context.Context) {
		t.Helper()
		for name, err := range map[string]error{
			"group":    explorerSecond(factory.ExplorerB524GroupDescriptor(key, ctx, source, 0x15, 0x02, 1)),
			"instance": explorerSecond(factory.ExplorerB524Instance(key, ctx, source, 0x15, 0x02, 1, 0)),
			"register": explorerSecond(factory.ExplorerB524Register(key, ctx, source, 0x15, 0x02, 1, 0, 3)),
			"b509":     explorerSecond(factory.ExplorerB509Register(key, ctx, source, 0x15, 0x0D, 3)),
			"chunk":    explorerSecond(factory.ExplorerIdentificationChunk(key, ctx, source, 0x15, 0x24)),
		} {
			if !errors.Is(err, ErrExplorerSourceUnavailable) || !ExplorerSourceUnavailable(err) || errors.Is(err, context.Canceled) {
				t.Errorf("%s: %s error = %v, want source unavailable", label, name, err)
			}
		}
	}
	assertUnavailable("unknown", "unknown", 0, ctx)
	assertUnavailable("constructed, not started", "known", 0, ctx)
	awaitFactoryAdmission(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertUnavailable("started, not admitted", "known", 0, ctx)
	admitFactoryInstance(t, built, 0x10, 0x19)
	assertUnavailable("mismatched source", "known", 0x33, ctx)
	assertUnavailable("another instance's source", "known", 0x31, ctx)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("unavailable reads sent %v", got)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	for name, err := range map[string]error{
		"group":    explorerSecond(factory.ExplorerB524GroupDescriptor("known", cancelled, 0, 0x15, 0x02, 1)),
		"instance": explorerSecond(factory.ExplorerB524Instance("known", cancelled, 0, 0x15, 0x02, 1, 0)),
		"register": explorerSecond(factory.ExplorerB524Register("known", cancelled, 0, 0x15, 0x02, 1, 0, 3)),
		"b509":     explorerSecond(factory.ExplorerB509Register("known", cancelled, 0, 0x15, 0x0D, 3)),
		"chunk":    explorerSecond(factory.ExplorerIdentificationChunk("known", cancelled, 0, 0x15, 0x24)),
	} {
		if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Errorf("cancelled caller: %s error = %v, want context.Canceled", name, err)
		}
	}
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("a cancelled caller sent %v", got)
	}
	if data, err := factory.ExplorerB509Register("known", ctx, 0, 0x15, 0x0D, 3); err != nil || len(data) == 0 {
		t.Fatalf("admitted read = %x, error = %v", data, err)
	}
	retainedCallsFrames(built)

	if err := factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	assertUnavailable("withdrawn", "known", 0, ctx)
	admitFactoryInstance(t, built, 0x10, 0x19)
	if _, err := factory.ExplorerB509Register("known", ctx, 0, 0x15, 0x0D, 3); err != nil {
		t.Fatalf("read after readmission: %v", err)
	}
	retainedCallsFrames(built)

	if report := built.Stop(ctx); !report.Confirmed || report.Err != nil {
		t.Fatalf("stop = %+v", report)
	}
	assertUnavailable("stopped", "known", 0, ctx)
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("stopped reads sent %v", got)
	}
}

func explorerSecond(_ []byte, err error) error { return err }

func TestFactoryExplorerReadWithdrawnDuringTheExchangeIsUnavailableAndSendsOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		once.Do(func() { close(entered) })
		<-release
		return explorerReplyEcho(frame)
	})
	built := startAdmittedRetainedCalls(t, factory, "busy", 0x10, 0x19)
	type outcome struct {
		data []byte
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		data, err := factory.ExplorerB509Register("busy", context.Background(), 0, 0x15, 0x0D, 7)
		done <- outcome{data, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the read never reached the wire")
	}
	if err := factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case got := <-done:
		if got.data != nil || !errors.Is(got.err, ErrExplorerSourceUnavailable) {
			t.Fatalf("read = %x, error = %v; want no data and source unavailable", got.data, got.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the withdrawn read did not return")
	}
	if frames, want := retainedCallsFrames(built), []string{"10>15 b509:0d0007"}; !slices.Equal(frames, want) {
		t.Fatalf("frames = %v, want exactly %v", frames, want)
	}
	if _, err := factory.ExplorerB509Register("busy", context.Background(), 0, 0x15, 0x0D, 7); !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("read after withdrawal: %v", err)
	}
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("read after withdrawal sent %v", frames)
	}
}

func TestFactoryExplorerReadsHonorTheCallerDeadlineWhileTheInstanceMutexIsHeld(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte { return explorerReplyEcho(frame) })
	built := startAdmittedRetainedCalls(t, factory, "starting", 0x10, 0x19)
	built.mu.Lock()
	released := false
	release := func() {
		if !released {
			released = true
			built.mu.Unlock()
		}
	}
	defer release()
	reads := map[string]func(ctx context.Context) ([]byte, error){
		"group": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524GroupDescriptor("starting", ctx, 0, 0x15, 0x02, 1)
		},
		"instance": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524Instance("starting", ctx, 0, 0x15, 0x02, 1, 0)
		},
		"register": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524Register("starting", ctx, 0, 0x15, 0x02, 1, 0, 3)
		},
		"b509": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB509Register("starting", ctx, 0, 0x15, 0x0D, 3)
		},
		"chunk": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerIdentificationChunk("starting", ctx, 0, 0x15, 0x24)
		},
	}
	for name, read := range reads {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		done := make(chan error, 1)
		go func() {
			_, err := read(ctx)
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) || ExplorerSourceUnavailable(err) {
				t.Errorf("%s: error = %v, want context.DeadlineExceeded while the instance mutex is held", name, err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: the read waited on the instance mutex past the caller's deadline", name)
		}
		cancel()
	}
	release()
	if got := retainedCallsFrames(built); len(got) != 0 {
		t.Fatalf("abandoned reads sent %v", got)
	}
	if _, err := factory.ExplorerB509Register("starting", context.Background(), 0, 0x15, 0x0D, 3); err != nil {
		t.Fatalf("read after the mutex was released: %v", err)
	}
}

func TestFactoryExplorerReadCancelledByTheCallerDuringTheExchangeIsNotUnavailable(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		once.Do(func() { close(entered) })
		<-release
		return explorerReplyEcho(frame)
	})
	built := startAdmittedRetainedCalls(t, factory, "busy", 0x10, 0x19)
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := factory.ExplorerB524Register("busy", caller, 0, 0x15, 0x02, 1, 0, 3)
		done <- err
	}()
	<-entered
	cancel()
	close(release)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Fatalf("error = %v, want context.Canceled and not unavailable", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled read did not return")
	}
	if frames := retainedCallsFrames(built); len(frames) != 1 {
		t.Fatalf("frames = %v, want one", frames)
	}
	if _, err := factory.ExplorerB509Register("busy", context.Background(), 0, 0x15, 0x0D, 3); err != nil {
		t.Fatalf("a caller cancellation ended the admission: %v", err)
	}
}

func TestFactoryExplorerReadsFollowTheCurrentGenerationAtTheSameKey(t *testing.T) {
	var gate sync.Mutex
	var blocked chan struct{}
	var entered chan struct{}
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		gate.Lock()
		wait, signal := blocked, entered
		gate.Unlock()
		if wait != nil && frame.Source == 0x10 {
			close(signal)
			<-wait
		}
		return explorerReplyEcho(frame)
	})
	ctx := context.Background()
	older := startAdmittedRetainedCalls(t, factory, "slot", 0x10, 0x19)
	other := startAdmittedRetainedCalls(t, factory, "other", 0x33, 0x38)

	gate.Lock()
	blocked, entered = make(chan struct{}), make(chan struct{})
	release, signal := blocked, entered
	gate.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := factory.ExplorerB509Register("slot", ctx, 0, 0x15, 0x0D, 9)
		done <- err
	}()
	<-signal
	stopped := make(chan semdriver.CloseReport, 1)
	go func() { stopped <- older.Stop(ctx) }()
	close(release)
	if report := <-stopped; !report.Confirmed || report.Err != nil {
		t.Fatalf("stop = %+v", report)
	}
	if err := <-done; err != nil && !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("read in flight when its generation stopped: %v", err)
	}
	gate.Lock()
	blocked = nil
	gate.Unlock()
	retainedCallsFrames(older)

	if _, err := factory.ExplorerB509Register("slot", ctx, 0, 0x15, 0x0D, 9); !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("read between generations: %v", err)
	}
	plans, err := factory.Plan(semdriver.Config{
		Instance: "slot", Enabled: true, SecretRef: "hidden-secret",
		Transport: []byte(`{"scan_source":49}`), Options: []byte(`{"state_interval":"1h0m0s"}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan: %v", err)
	}
	newer := constructHeld(t, factory, plans[0])
	newer.HoldPolling()
	newer.SetPollTiming(nil, func(context.Context, time.Duration) bool { return true })
	awaitFactoryAdmission(t, newer)
	startSteppedPassFixture(t, newer, newIndexedSession(newer.key))
	if newer == older {
		t.Fatal("the key was not replaced")
	}
	if _, err := factory.ExplorerB509Register("slot", ctx, 0, 0x15, 0x0D, 9); !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("read on the replacement before its admission: %v", err)
	}
	admitFactoryInstance(t, newer, 0x71, 0x76)
	if _, err := factory.ExplorerB509Register("slot", ctx, 0x10, 0x15, 0x0D, 9); !errors.Is(err, ErrExplorerSourceUnavailable) {
		t.Fatalf("read with the previous generation's source: %v", err)
	}
	if got, err := factory.ExplorerB509Register("slot", ctx, 0, 0x15, 0x0D, 9); err != nil || len(got) == 0 || got[0] != 0x71 {
		t.Fatalf("read on the replacement = %x, error = %v", got, err)
	}
	if frames, want := retainedCallsFrames(newer), []string{"71>15 b509:0d0009"}; !slices.Equal(frames, want) {
		t.Fatalf("replacement frames = %v, want %v", frames, want)
	}
	if frames := retainedCallsFrames(older); len(frames) != 0 {
		t.Fatalf("the replaced generation sent %v", frames)
	}
	if got, err := factory.ExplorerB509Register("other", ctx, 0, 0x15, 0x0D, 9); err != nil || len(got) == 0 || got[0] != 0x33 {
		t.Fatalf("independent key = %x, error = %v", got, err)
	}
	if frames, want := retainedCallsFrames(other), []string{"33>15 b509:0d0009"}; !slices.Equal(frames, want) {
		t.Fatalf("independent key frames = %v, want %v", frames, want)
	}
}

func TestFactoryExplorerReadsExposeOnlyTypedReadOperations(t *testing.T) {
	factory := reflect.TypeFor[*Factory]()
	str, ctxType, b, wide := reflect.TypeFor[string](), reflect.TypeFor[context.Context](), reflect.TypeFor[byte](), reflect.TypeFor[uint16]()
	want := map[string][]reflect.Type{
		"ExplorerB524GroupDescriptor": {factory, str, ctxType, b, b, b, b},
		"ExplorerB524Instance":        {factory, str, ctxType, b, b, b, b, b},
		"ExplorerB524Register":        {factory, str, ctxType, b, b, b, b, b, wide},
		"ExplorerB509Register":        {factory, str, ctxType, b, b, b, wide},
		"ExplorerIdentificationChunk": {factory, str, ctxType, b, b, b},
	}
	var found []string
	for index := 0; index < factory.NumMethod(); index++ {
		method := factory.Method(index)
		if !strings.HasPrefix(method.Name, "Explorer") || method.Name == "ExplorerSourceUnavailable" {
			continue
		}
		found = append(found, method.Name)
		inputs, ok := want[method.Name]
		if !ok {
			t.Errorf("unexpected explorer operation %s", method.Name)
			continue
		}
		signature := method.Type
		if signature.IsVariadic() || signature.NumIn() != len(inputs) || signature.NumOut() != 2 ||
			signature.Out(0) != reflect.TypeFor[[]byte]() || signature.Out(1) != reflect.TypeFor[error]() {
			t.Errorf("%s has an unexpected signature %v", method.Name, signature)
			continue
		}
		for index, input := range inputs {
			if signature.In(index) != input {
				t.Errorf("%s input %d = %v, want %v", method.Name, index, signature.In(index), input)
			}
		}
	}
	slices.Sort(found)
	if len(found) != len(want) {
		t.Errorf("explorer operations = %v, want %d", found, len(want))
	}
}

// explorerFlipCaller is a caller whose cancellation becomes visible through Err after the first call
// while its Done channel never closes, so a lookup result and the caller's end are both ready
// exactly when the explorer reads the caller again.
type explorerFlipCaller struct {
	context.Context
	err   error
	calls int
	mu    sync.Mutex
}

func (c *explorerFlipCaller) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.calls > 1 {
		return c.err
	}
	return nil
}

func (c *explorerFlipCaller) Done() <-chan struct{} { return nil }

func explorerAllReads(factory *Factory, key string) map[string]func(ctx context.Context) ([]byte, error) {
	return map[string]func(ctx context.Context) ([]byte, error){
		"group": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524GroupDescriptor(key, ctx, 0, 0x15, 0x02, 1)
		},
		"instance": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524Instance(key, ctx, 0, 0x15, 0x02, 1, 0)
		},
		"register": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524Register(key, ctx, 0, 0x15, 0x02, 1, 0, 3)
		},
		"b509": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB509Register(key, ctx, 0, 0x15, 0x0D, 3)
		},
		"chunk": func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerIdentificationChunk(key, ctx, 0, 0x15, 0x24)
		},
	}
}

func TestFactoryExplorerReadsReportTheCallerWhenItEndsWithAFailedLookup(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte { return explorerReplyEcho(frame) })
	built := startAdmittedRetainedCalls(t, factory, "gone", 0x10, 0x19)
	if err := factory.Withdraw(built.key); err != nil {
		t.Fatal(err)
	}
	for _, callerErr := range []error{context.Canceled, context.DeadlineExceeded} {
		for _, key := range []string{"unknown", "gone"} {
			for name, read := range explorerAllReads(factory, key) {
				caller := &explorerFlipCaller{Context: context.Background(), err: callerErr}
				data, err := read(caller)
				if data != nil || !errors.Is(err, callerErr) || ExplorerSourceUnavailable(err) {
					t.Errorf("%s on %q: data = %x, err = %v, want the caller's %v", name, key, data, err, callerErr)
				}
			}
		}
	}
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("reads sent %v", frames)
	}
}

func TestFactoryExplorerReadsReportTheCallerWhenItEndsWithASuccessfulLookup(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte { return explorerReplyEcho(frame) })
	built := startAdmittedRetainedCalls(t, factory, "live", 0x10, 0x19)
	for name, read := range explorerAllReads(factory, "live") {
		caller := &explorerFlipCaller{Context: context.Background(), err: context.Canceled}
		data, err := read(caller)
		if data != nil || !errors.Is(err, context.Canceled) || ExplorerSourceUnavailable(err) {
			t.Errorf("%s: data = %x, err = %v, want the caller's cancellation", name, data, err)
		}
	}
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("reads sent %v", frames)
	}
	if _, err := factory.ExplorerB509Register("live", context.Background(), 0, 0x15, 0x0D, 3); err != nil {
		t.Fatalf("an outranked lookup ended the admission: %v", err)
	}
}

// explorerStoppingRun gives the instance a generation whose stopping signal the test controls, so a
// lent generation that began stopping can be observed while its admission is still live.
func explorerStoppingRun(t *testing.T, built *instance) (stopping chan struct{}) {
	t.Helper()
	original := built.run
	stopping = make(chan struct{})
	fake := &instanceRun{ready: make(chan struct{}), stopping: stopping, reported: make(chan struct{}), joined: make(chan struct{})}
	close(fake.ready)
	built.factory.mu.Lock()
	built.run = fake
	built.factory.mu.Unlock()
	t.Cleanup(func() {
		built.factory.mu.Lock()
		built.run = original
		built.factory.mu.Unlock()
	})
	return stopping
}

func TestFactoryExplorerReadsOnAStoppingGenerationSendNothingWhileTheAdmissionIsLive(t *testing.T) {
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte { return explorerReplyEcho(frame) })
	built := startAdmittedRetainedCalls(t, factory, "stopping", 0x10, 0x19)
	stopping := explorerStoppingRun(t, built)
	close(stopping)
	for name, read := range explorerAllReads(factory, "stopping") {
		data, err := read(context.Background())
		if data != nil || !errors.Is(err, ErrExplorerSourceUnavailable) {
			t.Errorf("%s: data = %x, err = %v, want no data and source unavailable", name, data, err)
		}
	}
	if frames := retainedCallsFrames(built); len(frames) != 0 {
		t.Fatalf("stopping generation sent %v", frames)
	}
}

func TestFactoryExplorerQueuedReadSendsNothingWhenTheLentGenerationBeganStopping(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	factory := retainedCallsFactory(t, func(frame protocol.Frame) []byte {
		once.Do(func() { close(entered) })
		<-release
		return explorerReplyEcho(frame)
	})
	built := startAdmittedRetainedCalls(t, factory, "queued", 0x10, 0x19)
	stopping := explorerStoppingRun(t, built)
	type outcome struct {
		data []byte
		err  error
	}
	first, second := make(chan outcome, 1), make(chan outcome, 1)
	go func() {
		data, err := factory.ExplorerB509Register("queued", context.Background(), 0, 0x15, 0x0D, 7)
		first <- outcome{data, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the first read never reached the wire")
	}
	go func() {
		data, err := factory.ExplorerB509Register("queued", context.Background(), 0, 0x15, 0x0D, 8)
		second <- outcome{data, err}
	}()
	time.Sleep(20 * time.Millisecond)
	// The lent generation begins stopping while the first exchange is in flight and the admission is live.
	close(stopping)
	close(release)
	for name, ch := range map[string]chan outcome{"first": first, "second": second} {
		select {
		case got := <-ch:
			if got.data != nil || !errors.Is(got.err, ErrExplorerSourceUnavailable) {
				t.Errorf("%s read = %x, error = %v; want no data and source unavailable", name, got.data, got.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s read did not return", name)
		}
	}
	if frames, want := retainedCallsFrames(built), []string{"10>15 b509:0d0007"}; !slices.Equal(frames, want) {
		t.Fatalf("frames = %v, want exactly %v", frames, want)
	}
}
