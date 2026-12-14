package driver

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestBusRolloutTotalsFollowOwnedGenerations(t *testing.T) {
	wire := &rolloutEchoWire{}
	closeEntered, closeRelease := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(closeRelease) })
	defer release()
	opened := 0
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		opened++
		substrate := newRolloutSubstrate(wire)
		if opened == 1 {
			substrate.CloseTransport = func() error {
				close(closeEntered)
				<-closeRelease
				return nil
			}
		}
		return substrate, nil
	})
	plan := planInstance(t, factory, "primary", 0x31, time.Hour)
	views := requireAdapterDiagnostics(t, factory, "primary")
	assertRolloutTotals(t, views, BusRolloutCounters{})
	first, firstRegistry := startRolloutInstance(t, factory, plan)
	if first.adapterMux != nil {
		t.Fatal("owned bus fixture unexpectedly uses an adapter multiplexer")
	}

	cases := []struct {
		echo []bool
		err  error
		want BusRolloutCounters
	}{
		{[]bool{false}, buserrors.ErrTimeout, BusRolloutCounters{Round9AbsorbEntered: 1}},
		{[]bool{false, true}, nil, BusRolloutCounters{Round9AbsorbEntered: 2, PayloadAaAutoSynAbsorbed: 1, PayloadAaAutoSynRecovered: 1}},
		{[]bool{false, false, true}, nil, BusRolloutCounters{Round9AbsorbEntered: 3, PayloadAaAutoSynAbsorbed: 3, PayloadAaAutoSynRecovered: 2}},
		{[]bool{false, false, false, false}, buserrors.ErrBusCollision, BusRolloutCounters{
			Round9AbsorbEntered: 4, PayloadAaAutoSynAbsorbed: 6, PayloadAaAutoSynRecovered: 2, PayloadAaAutoSynDrainExhausted: 1,
		}},
	}
	for _, tc := range cases {
		exerciseRolloutBus(t, first.substrate.Bus, wire, tc.echo, tc.err)
		assertRolloutTotals(t, views, tc.want)
	}
	firstTotals := cases[len(cases)-1].want
	at := time.Unix(1, 0)
	fillBusQueryFixture(t, first.substrate.Observability, engine.NewIdentificationEvidenceStore(nil), at, &at)
	if summary := readBusQuery[busSummary](t, firstRegistry, "bus_summary", nil); summary.Messages.Count != 4 {
		t.Fatalf("first session bus summary messages = %d, want 4", summary.Messages.Count)
	}

	writes := wire.writes.Load()
	endReads := observeStableRolloutTotals(t, views, firstTotals)
	defer endReads()
	stopped := stopInBackground(first)
	waitStartupSignal(t, closeEntered, "transport closing")
	assertRolloutTotals(t, views, firstTotals)
	release()
	if report := receiveStopReport(t, stopped); !report.Confirmed || report.Err != nil {
		t.Fatalf("Stop = %+v", report)
	}
	assertSubstrateStop(t, first)
	assertRolloutTotals(t, views, firstTotals)
	endReads()
	if opened != 1 || wire.writes.Load() != writes {
		t.Fatalf("diagnostics opened %d transports and changed writes from %d to %d", opened, writes, wire.writes.Load())
	}

	next, nextRegistry := startRolloutInstance(t, factory, plan)
	assertRolloutTotals(t, views, firstTotals)
	if summary := readBusQuery[busSummary](t, nextRegistry, "bus_summary", nil); summary.Messages.Count != 0 {
		t.Fatalf("replacement bus summary messages = %d, want 0", summary.Messages.Count)
	}
	exerciseRolloutBus(t, next.substrate.Bus, wire, []bool{false, false, true}, nil)
	combined := BusRolloutCounters{
		Round9AbsorbEntered: 5, PayloadAaAutoSynAbsorbed: 8, PayloadAaAutoSynRecovered: 3, PayloadAaAutoSynDrainExhausted: 1,
	}
	assertRolloutTotals(t, views, combined)
	assertSubstrateStop(t, next)
	assertRolloutTotals(t, views, combined)
}

func TestBusRolloutTotalsAreScopedToFactoryAndKey(t *testing.T) {
	wire := &rolloutEchoWire{}
	open := func(context.Context, owner.Config) (owner.Substrate, error) {
		return newRolloutSubstrate(wire), nil
	}
	factory, otherFactory := NewFactoryWithTransport(open), NewFactoryWithTransport(open)
	primary := planInstance(t, factory, "primary", 0x31, time.Hour)
	secondary := planInstance(t, factory, "secondary", 0x31, time.Hour)
	sameKey := planInstance(t, otherFactory, "primary", 0x31, time.Hour)
	for _, tc := range []struct {
		factory *Factory
		plan    semdriver.InstancePlan
		echo    []bool
		err     error
		want    BusRolloutCounters
	}{
		{factory, primary, []bool{false}, buserrors.ErrTimeout, BusRolloutCounters{Round9AbsorbEntered: 1}},
		{factory, secondary, []bool{false, true}, nil, BusRolloutCounters{
			Round9AbsorbEntered: 1, PayloadAaAutoSynAbsorbed: 1, PayloadAaAutoSynRecovered: 1,
		}},
		{otherFactory, sameKey, []bool{false, false, false, false}, buserrors.ErrBusCollision, BusRolloutCounters{
			Round9AbsorbEntered: 1, PayloadAaAutoSynAbsorbed: 3, PayloadAaAutoSynDrainExhausted: 1,
		}},
	} {
		views := requireAdapterDiagnostics(t, tc.factory, string(tc.plan.Instance))
		assertRolloutTotals(t, views, BusRolloutCounters{})
		built, _ := startRolloutInstance(t, tc.factory, tc.plan)
		exerciseRolloutBus(t, built.substrate.Bus, wire, tc.echo, tc.err)
		assertRolloutTotals(t, views, tc.want)
		assertSubstrateStop(t, built)
		assertRolloutTotals(t, views, tc.want)
	}
	assertRolloutTotals(t, requireAdapterDiagnostics(t, factory, "primary"), BusRolloutCounters{Round9AbsorbEntered: 1})
}

func TestBusRolloutTotalsAcrossFailedStarts(t *testing.T) {
	t.Run("with concurrent stop", func(t *testing.T) { exerciseRolloutStartFailure(t, true) })
	t.Run("without stop", func(t *testing.T) { exerciseRolloutStartFailure(t, false) })
}

func exerciseRolloutStartFailure(t *testing.T, stopDuringStart bool) {
	t.Helper()
	wire := &rolloutEchoWire{}
	startErr := errors.New("synthetic start rejection")
	opened := 0
	substrate := newRolloutSubstrate(wire)
	busCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	substrate.Bus.Run(busCtx)
	exerciseRolloutBus(t, substrate.Bus, wire, []bool{false, false, true}, nil)
	substrate.CloseTransport = func() error {
		cancel()
		<-substrate.Bus.Done()
		return nil
	}
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		opened++
		switch opened {
		case 1:
			return owner.Substrate{}, startErr
		case 2:
			return substrate, nil
		default:
			return newRolloutSubstrate(wire), nil
		}
	})
	plan := planInstance(t, factory, "primary", 0x31, time.Hour)
	built := constructHeld(t, factory, plan)
	views := requireAdapterDiagnostics(t, factory, "primary")
	if err := built.Start(context.Background(), newIndexedSession(built.key)); !errors.Is(err, startErr) {
		t.Fatalf("Start before bus creation = %v, want %v", err, startErr)
	}
	assertRolloutTotals(t, views, BusRolloutCounters{})

	entered, unblock := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	defer release()
	session := newIndexedSession(built.key)
	session.registry = rolloutRejectedRegistry{NativeRegistry: session.registry, reject: func() error {
		close(entered)
		<-unblock
		return startErr
	}}
	started := make(chan error, 1)
	go func() { started <- built.Start(context.Background(), session) }()
	waitStartupSignal(t, entered, "startup registration")
	want := BusRolloutCounters{Round9AbsorbEntered: 1, PayloadAaAutoSynAbsorbed: 2, PayloadAaAutoSynRecovered: 1}
	assertRolloutTotals(t, views, want)
	endReads := observeStableRolloutTotals(t, views, want)
	defer endReads()
	if stopDuringStart {
		stopCtx, cancelStop := context.WithCancel(context.Background())
		cancelStop()
		if report := built.Stop(stopCtx); report.Confirmed || !errors.Is(report.Err, context.Canceled) {
			t.Fatalf("Stop during Start = %+v", report)
		}
	}
	release()
	select {
	case err := <-started:
		if !errors.Is(err, startErr) {
			t.Fatalf("Start after bus creation = %v, want %v", err, startErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("failed Start did not return")
	}
	if stopDuringStart {
		assertSubstrateStop(t, built)
	}
	assertRolloutTotals(t, views, want)
	startRolloutInstance(t, factory, plan)
	assertRolloutTotals(t, views, want)
	endReads()
}

func TestBusRolloutTotalsWithAdapterDirect(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "shadow")
	wire := &rolloutEchoWire{}
	factory := NewFactory()
	factory.open = func(ctx context.Context, cfg owner.Config) (owner.Substrate, error) {
		substrate, err := openOwnedSubstrate(ctx, cfg)
		if err == nil {
			// Supply deterministic bus echoes while keeping the real adapter mux and classifier.
			substrate.Bus = protocol.NewBus(wire, protocol.BusConfig{}, 0)
		}
		return substrate, err
	}
	built, peer := constructAdapterViewFixture(t, factory, "primary", false)
	views := requireAdapterDiagnostics(t, factory, "primary")
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	peer()
	recordAdapterShadowFaults(t, built, time.Unix(1, 0), 2)
	exerciseRolloutBus(t, built.substrate.Bus, wire, []bool{false, false, true}, nil)
	want := BusRolloutCounters{Round9AbsorbEntered: 1, PayloadAaAutoSynAbsorbed: 2, PayloadAaAutoSynRecovered: 1}
	assertRolloutTotals(t, views, want)
	assertAdapterTotals(t, views, 0, 2)
	assertSubstrateStop(t, built)
	assertRolloutTotals(t, views, want)
	assertAdapterTotals(t, views, 0, 2)
}

func TestBusRolloutTotalsDoNotRetainLentBusActivity(t *testing.T) {
	wire := &rolloutEchoWire{}
	substrate := newRolloutSubstrate(wire)
	substrate.Lent = true
	substrate.Observability = nil
	busCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	substrate.Bus.Run(busCtx)
	defer func() { cancel(); <-substrate.Bus.Done() }()
	exerciseRolloutBus(t, substrate.Bus, wire, []bool{false, true}, nil)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return substrate, nil
	})
	plan := planInstance(t, factory, "primary", 0x31, time.Hour)
	views := requireAdapterDiagnostics(t, factory, "primary")
	for range 2 {
		built, _ := startRolloutInstance(t, factory, plan)
		assertAdapterViewState(t, factory, "primary", false, true)
		assertRolloutTotals(t, views, BusRolloutCounters{})
		assertSubstrateStop(t, built)
		assertRolloutTotals(t, views, BusRolloutCounters{})
	}
}

type rolloutRejectedRegistry struct {
	semdriver.NativeRegistry
	reject func() error
}

func (r rolloutRejectedRegistry) View(semdriver.ViewSpec) error { return r.reject() }

func startRolloutInstance(t *testing.T, factory *Factory, plan semdriver.InstancePlan) (*instance, *indexedRegistry) {
	t.Helper()
	built := constructHeld(t, factory, plan)
	session := newIndexedSession(built.key)
	startSteppedPassFixture(t, built, session)
	return built, session.registry.(*indexedRegistry)
}

func assertRolloutTotals(t *testing.T, views AdapterDiagnostics, want BusRolloutCounters) {
	t.Helper()
	if got := views.BusRolloutTotals(); got != want {
		t.Fatalf("rollout totals for %s = %+v, want %+v", views.key, got, want)
	}
}

func observeStableRolloutTotals(t *testing.T, views AdapterDiagnostics, want BusRolloutCounters) func() {
	t.Helper()
	stop, done, ready := make(chan struct{}), make(chan struct{}), make(chan struct{})
	result := make(chan BusRolloutCounters, 1)
	go func() {
		defer close(done)
		got := views.BusRolloutTotals()
		close(ready)
		for {
			if got != want {
				result <- got
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			got = views.BusRolloutTotals()
		}
	}()
	<-ready
	return sync.OnceFunc(func() {
		close(stop)
		<-done
		select {
		case got := <-result:
			t.Errorf("concurrent rollout totals = %+v, want %+v", got, want)
		default:
		}
	})
}

func newRolloutSubstrate(wire *rolloutEchoWire) owner.Substrate {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	return owner.Substrate{Bus: protocol.NewBus(wire, protocol.BusConfig{}, 0), Transport: wire,
		Observability: engine.NewBusObservabilityStore(cfg)}
}

func exerciseRolloutBus(t *testing.T, bus *protocol.Bus, wire *rolloutEchoWire, echo []bool, wantErr error) {
	t.Helper()
	wire.payloadEcho = echo
	// A broadcast fixture needs no synthetic responder or collision retry.
	_, err := bus.Send(context.Background(), protocol.Frame{
		Source: 0x31, Target: protocol.AddressBroadcast, Primary: 7, Secondary: 4, Data: []byte{protocol.SymbolSyn},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("fixture send = %v, want %v", err, wantErr)
	}
}

type rolloutEchoWire struct {
	payloadEcho []bool
	pending     []bool
	value       byte
	structural  bool
	writes      atomic.Int32
}

func (*rolloutEchoWire) Close() error                      { return nil }
func (*rolloutEchoWire) BytesAreUnescaped() bool           { return true }
func (*rolloutEchoWire) StartArbitration(byte) error       { return nil }
func (w *rolloutEchoWire) SignalNextWriteIsStructuralSyn() { w.structural = true }

func (w *rolloutEchoWire) ReadByte() (byte, error) {
	value, _, err := w.ReadByteWithEscape()
	return value, err
}

func (w *rolloutEchoWire) ReadByteWithEscape() (byte, bool, error) {
	if len(w.pending) == 0 {
		return 0, false, buserrors.ErrTimeout
	}
	escaped := w.pending[0]
	w.pending = w.pending[1:]
	return w.value, escaped, nil
}

func (w *rolloutEchoWire) Write(p []byte) (int, error) {
	w.writes.Add(1)
	w.value = p[0]
	w.pending = []bool{false}
	if w.value == protocol.SymbolSyn && !w.structural {
		w.pending = w.payloadEcho
	}
	w.structural = false
	return len(p), nil
}
