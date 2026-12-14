package driver

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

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
