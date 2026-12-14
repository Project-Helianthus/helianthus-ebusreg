package driver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type recordedAttempt struct {
	kind, category, cause, handshake, trigger string
	rejected                                  bool
	generation                                int
}

type recordedAttempts []recordedAttempt

func (events *recordedAttempts) Started(generation int) {
	*events = append(*events, recordedAttempt{kind: "started", generation: generation})
}

func (events *recordedAttempts) Failed(category, cause, handshake string, rejected bool) {
	*events = append(*events, recordedAttempt{
		kind: "failed", category: category, cause: cause, handshake: handshake, rejected: rejected,
	})
}

func (events *recordedAttempts) Lost(trigger string, generation int) {
	*events = append(*events, recordedAttempt{kind: "lost", trigger: trigger, generation: generation})
}

func (events recordedAttempts) require(t *testing.T, want ...recordedAttempt) {
	t.Helper()
	for _, event := range events {
		for _, field := range []string{event.category, event.cause, event.handshake, event.trigger} {
			if strings.Contains(field, "attempt.invalid") || strings.Contains(field, "9999") {
				t.Errorf("observer text contains the synthetic endpoint: %q", field)
			}
		}
	}
	if !slices.Equal(events, want) {
		t.Fatalf("observer events = %+v, want %+v", events, want)
	}
}

func TestAttemptObserverFollowsInstanceRebuildsByKey(t *testing.T) {
	ctx := context.Background()
	factory := NewFactory()
	const key = "primary"
	const document = `{"protocol":"enh","address":"attempt.invalid:9999","scan_source":49}`
	var events, other recordedAttempts
	if err := factory.AttachAttemptObserver(key, &events); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachAttemptObserver("secondary", &other); err != nil {
		t.Fatal(err)
	}
	if err := factory.AttachAttemptObserver(key, &other); err == nil {
		t.Fatal("registered a second observer for the same key")
	}

	built, session := constructSubstrateFixture(t, factory, key, document, "")
	built.cfg.TransportConfig.Dial = func(_ context.Context, network, address string, _ time.Duration) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Addr: &net.UnixAddr{Name: address, Net: network}, Err: syscall.ECONNREFUSED}
	}
	if err := built.Start(ctx, session); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("refused Start = %v", err)
	}
	want := []recordedAttempt{{kind: "failed", category: "dial_refused", cause: "connection refused"}}
	events.require(t, want...)

	wire, peer := terminalFailurePipe(t)
	go func() {
		defer func() { _ = peer.Close() }()
		var init [2]byte
		if _, err := io.ReadFull(peer, init[:]); err != nil {
			return
		}
		reply := transport.EncodeENH(transport.ENHResErrorEBUS, 1)
		_, _ = peer.Write(reply[:])
	}()
	built, session = constructSubstrateFixture(t, factory, key, document, "")
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return wire, nil
	}
	if err := built.Start(ctx, session); err == nil {
		t.Fatal("Start accepted the rejected INIT")
	}
	want = append(want, recordedAttempt{kind: "failed", category: "invalid_payload",
		cause:     "ebus: payload does not match expected schema",
		handshake: "init_attempts=1, features_seen=none, payload_class=invalid_payload"})
	events.require(t, want...)

	built, session = constructSubstrateFixture(t, factory, key, `{"address":"unsupported://attempt.invalid:9999"}`, "")
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		t.Error("invalid transport settings reached the dialer")
		return nil, syscall.ECONNREFUSED
	}
	if err := built.Start(ctx, session); err == nil {
		t.Fatal("Start accepted invalid transport settings")
	}
	want = append(want, recordedAttempt{kind: "failed", category: "config_rejected", rejected: true,
		cause: "ebus: payload does not match expected schema"})
	events.require(t, want...)

	factory.open = func(context.Context, owner.Config) (owner.Substrate, error) { return owner.Substrate{}, nil }
	built, session = constructSubstrateFixture(t, factory, key, document, "")
	events.require(t, want...)
	startSteppedPassFixture(t, built, session)
	want = append(want, recordedAttempt{kind: "started", generation: 1})
	events.require(t, want...)

	secondary, secondarySession := constructSubstrateFixture(t, factory, "secondary", document, "")
	startSteppedPassFixture(t, secondary, secondarySession)
	other.require(t, recordedAttempt{kind: "started", generation: 1})
	events.require(t, want...)
	if err := built.Start(ctx, session); err == nil {
		t.Fatal("already started instance returned nil")
	}
	want = append(want, recordedAttempt{kind: "failed", category: "start_failed", cause: "instance already started"})
	events.require(t, want...)

	failure := built.failure.Load()
	adapterLost := make(chan transport.LossTrigger, 1)
	failure.attachAdapter(adapterLost)
	adapterLost <- transport.LossTriggerAdapterConnectionLost
	failure.report(transport.LossTriggerTransportClosed, errors.New("lost attempt.invalid:9999"))
	failure.adapterReported("proxy_listener_failed")
	want = append(want, recordedAttempt{kind: "lost", trigger: "adapter_connection_lost", generation: 1})
	events.require(t, want...)
	assertTerminalFailure(t, built, semdriver.FailureTransportClosed, "connection lost (adapter_connection_lost)")
	assertSubstrateStop(t, built)

	rebuilt, rebuiltSession := constructSubstrateFixture(t, factory, key, document, "")
	events.require(t, want...)
	startSteppedPassFixture(t, rebuilt, rebuiltSession)
	want = append(want, recordedAttempt{kind: "started", generation: 2})
	events.require(t, want...)
	rebuilt.failure.Load().report(transport.LossTriggerTransportClosed, nil)
	want = append(want, recordedAttempt{kind: "lost", trigger: "transport_closed", generation: 2})
	events.require(t, want...)
	other.require(t, recordedAttempt{kind: "started", generation: 1})
}

func TestAttemptObserverReportsEarlyLossAfterSuccessfulStart(t *testing.T) {
	factory := NewFactory()
	handshakeFailure := &engine.HandshakeFailure{
		Cause: fmt.Errorf("INIT on enh://attempt.invalid:9999: %w", ebuserrors.ErrInvalidPayload),
		Outcome: engine.HandshakeOutcome{
			Attempts: 5,
			Features: []byte{0, 0, 0},
			Payloads: []string{"invalid_payload", "invalid_payload"},
		},
	}
	var openErr error = handshakeFailure
	factory.open = func(ctx context.Context, _ owner.Config) (owner.Substrate, error) {
		failure := terminalFailureFromContext(ctx)
		failure.adapterReported("proxy_listener_failed")
		failure.report(transport.LossTriggerTransportClosed, nil)
		return owner.Substrate{}, openErr
	}
	built, session := constructSubstrateFixture(t, factory, "early-loss", ownedSubstrateDocument, "")
	var events recordedAttempts
	if err := factory.AttachAttemptObserver(built.key, &events); err != nil {
		t.Fatal(err)
	}
	if err := built.Start(context.Background(), session); !errors.Is(err, openErr) {
		t.Fatalf("Start = %v, want %v", err, openErr)
	}
	failed := recordedAttempt{kind: "failed", category: "invalid_payload",
		cause:     "ebus: payload does not match expected schema",
		handshake: "init_attempts=5, features_seen=0x00/0x00/0x00, payload_class=invalid_payload/invalid_payload"}
	events.require(t, failed)

	openErr = nil
	startSteppedPassFixture(t, built, session)
	events.require(t, failed, recordedAttempt{kind: "started", generation: 1},
		recordedAttempt{kind: "lost", trigger: "proxy_listener_failed", generation: 1})
}

func TestAttemptObserverRequiresRegistrationBeforeStart(t *testing.T) {
	factory := NewFactory()
	built, _ := constructSubstrateFixture(t, factory, "unobserved", ownedSubstrateDocument, "")
	if err := built.Start(context.Background(), nil); err == nil {
		t.Fatal("Start accepted a missing session")
	}
	var events recordedAttempts
	if err := factory.AttachAttemptObserver(built.key, &events); err == nil {
		t.Fatal("registered an observer after a Start attempt")
	}
}

// A loss that was decided before the start was reported is delivered inside the start's own callback
// sequence; stopping the failure reporting must not wait for it, and the loss follows the start once.
func TestAttemptObserverRegistrationLossDoesNotHoldTheFailureState(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	observer := &blockingLossObserver{entered: entered, release: release}
	registration := &attemptObserverRegistration{observer: observer}
	failure := &terminalFailure{done: make(chan struct{})}
	failure.report(transport.LossTriggerTransportClosed, nil)
	// Not attached yet: the loss is decided and delayed until the start is reported.
	startReported := make(chan struct{})
	go func() {
		failure.started(registration)
		close(startReported)
	}()
	waitStartupSignal(t, entered, "loss callback during registration")
	stopped := make(chan struct{})
	go func() {
		failure.stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		once.Do(func() { close(release) })
		t.Fatal("stopping the failure reporting waited for the loss callback")
	}
	once.Do(func() { close(release) })
	waitStartupSignal(t, startReported, "start report")
	if !slices.Equal(observer.events, []string{"started", "lost"}) {
		t.Fatalf("events = %v, want start then one loss", observer.events)
	}
}

type blockingLossObserver struct {
	entered, release chan struct{}
	events           []string
}

func (o *blockingLossObserver) Started(int)                         { o.events = append(o.events, "started") }
func (o *blockingLossObserver) Failed(string, string, string, bool) {}
func (o *blockingLossObserver) Lost(string, int) {
	o.events = append(o.events, "lost")
	close(o.entered)
	<-o.release
}
