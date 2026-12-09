package driver

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestLentStartupScanBarrierGatesAdapterInfoPerInstance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var wires []*lentStartupWire
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		wire := wires[0]
		wires = wires[1:]
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 1)
		bus.Run(ctx)
		return registry.NewDeviceRegistry(nil), bus, wire, nil, nil, nil, nil
	})
	temp := 42.0
	cachePath := filepath.Join(t.TempDir(), "semantic.json")
	if err := output.NewSemanticCacheStore(cachePath, t.Logf).Save(output.SemanticCacheSnapshot{
		DHW: &output.DhwStatus{State: output.DhwState{CurrentTempC: &temp}},
	}); err != nil {
		t.Fatal(err)
	}
	options := fmt.Sprintf(`{"scan":false,"observe_first":true,"passive_state_direct_apply":true,"broadcast_listen":true,"semantic_cache_path":%q}`, cachePath)
	start := func(key string, release <-chan struct{}) (*instance, *lentStartupWire, func(any)) {
		t.Helper()
		wire := &lentStartupWire{simulatedTransport: newSimulatedTransport(), lentStartupInfo: make(lentStartupInfo, 8)}
		wires = append(wires, wire)
		t.Cleanup(func() { _ = wire.Close() })
		built, session := constructSubstrateFixture(t, factory, key, passiveFixtureTransport, options)
		built.holdPolling = false
		awaitFactoryAdmission(t, built)
		if release != nil {
			if err := factory.AttachLentStartupScanBarrier(key, release); err != nil {
				t.Fatal(err)
			}
		}
		var symbol func(any)
		if err := factory.AttachLentPassive(built.key, func(_ func(any) error, receive func(any)) func() {
			symbol = receive
			return func() {}
		}); err != nil {
			t.Fatal(err)
		}
		if err := built.Start(ctx, session); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { assertSubstrateStop(t, built) })
		return built, wire, symbol
	}

	hostRelease, stoppedRelease := make(chan struct{}), make(chan struct{})
	built, wire, symbol := start("lent-release", hostRelease)
	stopped, stoppedWire, _ := start("lent-stop", stoppedRelease)
	_, unattachedWire, _ := start("lent-unattached", nil)
	receiveAdmissionEvent(t, unattachedWire.lentStartupInfo, transport.AdapterInfoVersion)

	signals, err := factory.StartupScanSignals(built.key)
	if err != nil {
		t.Fatal(err)
	}
	waitStartupSignal(t, signals.SemanticBootstrapReady, "local semantic bootstrap")
	assertLentStartupResources(t, built, symbol, temp)
	assertLentStartupQuiet(t, wire)

	if err := factory.AttachLentStartupScanBarrier(string(built.key), stoppedRelease); err == nil {
		t.Fatal("attached a release signal after Start")
	}
	close(hostRelease)
	receiveAdmissionEvent(t, wire.lentStartupInfo, transport.AdapterInfoVersion)
	assertLentStartupQuiet(t, wire)
	assertLentStartupQuiet(t, stoppedWire)

	assertSubstrateStop(t, stopped)
	close(stoppedRelease)
	assertLentStartupQuiet(t, stoppedWire)
	if stoppedWire.closed() {
		t.Fatal("Stop closed the host transport")
	}
}

func TestLentStartupScanBarrierGatesAdapterInfoAfterAutomaticAdmission(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wire := &lentStartupAdmissionWire{
		retainedCallsWire: retainedCallsWire{reply: func(frame protocol.Frame) []byte {
			if frame.Target == 0x08 && frame.Primary == 0x07 && frame.Secondary == 0x04 {
				return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
			}
			return nil
		}},
		lentStartupInfo: make(lentStartupInfo, 8),
	}
	factory := NewLentFactory(func(context.Context) (any, any, any, any, func() int, func() string, error) {
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		bus.Run(ctx)
		return registry.NewDeviceRegistry(nil), bus, wire, nil, nil, nil, nil
	})
	built, session := constructSubstrateFixture(t, factory, "lent-auto", `{"protocol":"tcp-plain","scan_source_auto":true}`,
		`{"scan":true,"startup_probe_targets":[8]}`)
	built.holdPolling = false
	hostRelease := make(chan struct{})
	if err := factory.AttachLentStartupScanBarrier(string(built.key), hostRelease); err != nil {
		t.Fatal(err)
	}
	transitions, notices := observeAdmissionFlow(t, built)
	if err := built.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { assertSubstrateStop(t, built) })
	receiveAdmissionEvent(t, transitions, admissionTransition{"pending", 0x7f, 0x84, "active_probe_pending"})
	receiveAdmissionEvent(t, transitions, admissionTransition{"active", 0x7f, 0x84, "active_probe_passed"})
	receiveAdmissionEvent(t, notices, admissionNotice{0x7f, 0x84, string(StartupSourceWarmup)})
	assertScanFinished(t, built.scanSignals, true, false)
	waitStartupSignal(t, built.admissionDone, "automatic admission follow-up")
	assertLentStartupInfoQuiet(t, wire.lentStartupInfo)

	close(hostRelease)
	receiveAdmissionEvent(t, wire.lentStartupInfo, transport.AdapterInfoVersion)
	assertLentStartupInfoQuiet(t, wire.lentStartupInfo)
}

func TestLentStartupScanBarrierRetainsLocalBootstrap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	local, host := make(chan struct{}), make(chan struct{})
	built := instance{lentStartupScan: host}
	if got := built.startupScanBarrier(ctx, false, local); got != local {
		t.Fatal("owned substrate did not use its local bootstrap")
	}
	ready := built.startupScanBarrier(ctx, true, local)
	close(host)
	select {
	case <-ready:
		t.Fatal("host release bypassed local bootstrap")
	case <-time.After(50 * time.Millisecond):
	}
	close(local)
	waitStartupSignal(t, ready, "combined startup barrier")
	built.scanDelayed.Wait()
}

func TestLentStartupScanBarrierRetiresOnCancellation(t *testing.T) {
	for _, localReady := range []bool{false, true} {
		t.Run(fmt.Sprintf("local-ready=%t", localReady), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			local, host := make(chan struct{}), make(chan struct{})
			if localReady {
				close(local)
			}
			built := instance{lentStartupScan: host}
			ready := built.startupScanBarrier(ctx, true, local)
			cancel()
			built.scanDelayed.Wait()
			if !localReady {
				close(local)
			}
			close(host)
			if scanSignalClosed(ready) {
				t.Fatal("cancelled startup released the polling loops")
			}
		})
	}
}

func assertLentStartupResources(t *testing.T, built *instance, symbol func(any), wantTemp float64) {
	t.Helper()
	if !built.running() || built.passive == nil || symbol == nil {
		t.Fatal("instance or passive observation unavailable during the host scan")
	}
	dhw := built.acquired.RetainedView().DHW()
	if dhw == nil || dhw.State.CurrentTempC == nil || *dhw.State.CurrentTempC != wantTemp {
		t.Fatalf("retained hot-water cache = %+v, want temperature %v", dhw, wantTemp)
	}
	witness, err := built.passive.reconstructor.Subscribe("lent-startup-witness", engine.PassiveSubscriberNonCritical, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()
	broadcast := protocol.Frame{Source: 0x10, Target: 0xfe, Primary: 0x07, Secondary: 0x00, Data: []byte{1}}
	emitLentExchange(symbol, broadcast, nil)
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event, open := <-witness.Events():
			if !open {
				t.Fatal("passive observation closed during the host scan")
			}
			if event.Kind == engine.PassiveClassifiedEventBroadcastFrame && event.HasRequest && event.Request.Source == broadcast.Source {
				return
			}
		case <-timer.C:
			t.Fatal("passive observation missed the synthetic broadcast during the host scan")
		}
	}
}

func assertLentStartupQuiet(t *testing.T, wire *lentStartupWire) {
	t.Helper()
	assertLentStartupInfoQuiet(t, wire.lentStartupInfo)
	if writes := wire.Writes(); writes != 0 {
		t.Fatalf("unexpected active bus writes: %d", writes)
	}
}

func assertLentStartupInfoQuiet(t *testing.T, info <-chan transport.AdapterInfoID) {
	t.Helper()
	select {
	case id := <-info:
		t.Fatalf("unexpected adapter INFO request %v", id)
	case <-time.After(50 * time.Millisecond):
	}
}

type lentStartupWire struct {
	*simulatedTransport
	lentStartupInfo
}

type lentStartupAdmissionWire struct {
	retainedCallsWire
	lentStartupInfo
}

type lentStartupInfo chan transport.AdapterInfoID

func (info lentStartupInfo) RequestInfo(id transport.AdapterInfoID) ([]byte, error) {
	info <- id
	return []byte{0x32, 0x00}, nil
}
