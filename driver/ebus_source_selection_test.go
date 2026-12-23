package driver

import (
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestStartupSourceSelectionWithoutPassiveWarmup(t *testing.T) {
	tests := []struct {
		name, transport, options string
		want                     StartupSourceSelection
	}{
		{
			name:      "direct auto discards configured source and uses the default policy",
			transport: `{"protocol":"ens","scan_source":240,"scan_source_auto":true,"companion_target":38}`,
			options:   `{"startup_probe_targets":[21,4,132,21]}`,
			want:      StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x04, 0x08, 0x15, 0x26}, Method: "source_selection_warmup"},
		},
		{
			name:      "a direct adapter cannot passively validate even with broadcast enabled",
			transport: `{"protocol":"enh","network":"tcp","address":"synthetic-adapter:9999","scan_source_auto":true}`,
			options:   `{"broadcast_listen":true}`,
			want:      StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x08, 0x15, 0x26}, Method: "source_selection_warmup"},
		},
		{
			name:      "fixed source keeps the configured companion and target order",
			transport: `{"protocol":"tcp-plain","scan_source":240,"companion_target":38}`,
			options:   `{"startup_probe_targets":[21,8]}`,
			want:      StartupSourceSelection{Source: 0xF0, ScanSource: 0xF0, Companion: 0x26, ProbeTargets: []byte{0x15, 0x08}, Method: "source_selection_warmup"},
		},
		{
			name:      "fixed source derives the companion and leaves absent targets empty",
			transport: `{"protocol":"udp-plain","scan_source":17}`,
			want:      StartupSourceSelection{Source: 0x11, ScanSource: 0x11, Companion: 0x16, Method: "source_selection_warmup"},
		},
		{
			name:      "override without validation bypasses observe first",
			transport: `{"protocol":"enh","scan_source":49,"scan_source_auto":true}`,
			options:   `{"broadcast_listen":true,"startup_source_override":240,"startup_probe_targets":[21,8,21]}`,
			want:      StartupSourceSelection{Source: 0xF0, ScanSource: 0xF0, ProbeTargets: []byte{0x08, 0x15}, Method: "explicit_validate_only"},
		},
		{
			name:      "override validation requires observe first",
			transport: `{"protocol":"adapter-direct-ens","scan_source_auto":true,"companion_target":8}`,
			options:   `{"startup_source_override":49,"startup_source_override_validate":true,"startup_probe_targets":[21,8]}`,
			want:      StartupSourceSelection{Source: 0x31, ScanSource: 0x31, Companion: 0x08, ProbeTargets: []byte{0x15}, Method: "explicit_validate_only"},
		},
		{
			name:      "ebusd transport URI uses the configured source and ignores override",
			transport: `{"protocol":"ens","address":"ebusd://synthetic-ebusd:8888","scan_source":49}`,
			options:   `{"broadcast_listen":true,"startup_source_override":240,"startup_source_override_validate":true,"startup_probe_targets":[21,8]}`,
			want:      StartupSourceSelection{Source: 0x31, ScanSource: 0x31, ProbeTargets: []byte{0x08, 0x15}, Method: "ebusd-tcp-fallback"},
		},
		{
			name:      "ebusd auto separates the static source from the scan source",
			transport: `{"protocol":"ebusd-tcp","scan_source_auto":true,"companion_target":8}`,
			options:   `{"broadcast_listen":true,"startup_probe_targets":[21,8]}`,
			want:      StartupSourceSelection{Source: 0xF0, Companion: 0x08, ProbeTargets: []byte{0x15}, Method: "ebusd-tcp-fallback"},
		},
		{
			name:      "ebusd auto with a nonzero scan source has no admission candidate",
			transport: `{"protocol":"ebusd","scan_source_auto":true,"scan_source":49}`,
			want:      StartupSourceSelection{ScanSource: 0x31},
		},
		{
			name:      "unknown transport auto has no admission candidate",
			transport: `{"protocol":"unsupported","scan_source_auto":true,"scan_source":49}`,
			want:      StartupSourceSelection{ScanSource: 0xF7},
		},
		{
			name:      "direct source omitted with auto disabled has no candidate",
			transport: `{"protocol":"ens"}`,
			options:   `{"startup_probe_targets":[8]}`,
			want:      StartupSourceSelection{ProbeTargets: []byte{0x08}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := constructPassiveFixture(t, tt.options, tt.transport, nil)
			built := fixture.built
			if err := built.factory.AttachStartupSourceHint(built.key, func() (byte, bool) {
				t.Error("startup called the hint supplier without warmup")
				return 0x77, true
			}); err != nil {
				t.Fatal(err)
			}
			startSelectionFixture(t, built, fixture.session)
			got, err := built.factory.SelectStartupSource(context.Background(), built.key)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("SelectStartupSource = %+v, %v; want %+v", got, err, tt.want)
			}
			if len(got.ProbeTargets) > 0 {
				got.ProbeTargets[0] = 0x26
				again, err := built.factory.SelectStartupSource(context.Background(), built.key)
				if err != nil || !reflect.DeepEqual(again, tt.want) {
					t.Fatalf("changing a result affected later selection: %+v, %v; want %+v", again, err, tt.want)
				}
			}
			assertSelectionDidNotSend(t, fixture)
		})
	}
}

func TestStartupSourceWarmupValidatesOnTheInstanceBus(t *testing.T) {
	const automatic = `{"broadcast_listen":true,"startup_probe_targets":[21]}`
	const override = `{"broadcast_listen":true,"startup_source_override":119,"startup_source_override_validate":true,"startup_probe_targets":[21]}`
	tests := []struct {
		name, options string
		fixed         bool
		hint          byte
		hintSet       bool
		occupied      []byte
		target        byte
		want          StartupSourceSelection
	}{
		{"automatic without hint", automatic, false, 0x77, false, []byte{0x10}, 0x08,
			StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x08, 0x15}, Method: "source_selection_warmup"}},
		{"observe first validates even with a configured source", automatic, true, 0x77, false, []byte{0x10}, 0x08,
			StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x08, 0x15}, Method: "source_selection_warmup"}},
		{"free hint precedes default", automatic, false, 0x77, true, []byte{0x10}, 0x26,
			StartupSourceSelection{Source: 0x77, ScanSource: 0x77, Companion: 0x7C, ProbeTargets: []byte{0x15, 0x26}, Method: "source_selection_warmup"}},
		{"hinted source occupied", automatic, false, 0x77, true, []byte{0x77}, 0x08,
			StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x08, 0x15}, Method: "source_selection_warmup"}},
		{"hinted companion occupied", automatic, false, 0x77, true, []byte{0x10}, 0x7C,
			StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x15, 0x7C}, Method: "source_selection_warmup"}},
		{"zero hint is present", automatic, false, 0, true, []byte{0x10}, 0x08,
			StartupSourceSelection{Source: 0, ScanSource: 0, Companion: 0x05, ProbeTargets: []byte{0x08, 0x15}, Method: "source_selection_warmup"}},
		{"default and hint occupied", automatic, false, 0x77, true, []byte{0x77, 0x7F}, 0x08,
			StartupSourceSelection{Source: 0x3F, ScanSource: 0x3F, Companion: 0x44, ProbeTargets: []byte{0x08, 0x15}, Method: "source_selection_warmup"}},
		{"validating override agrees", override, false, 0x77, true, []byte{0x10}, 0x08,
			StartupSourceSelection{Source: 0x77, ScanSource: 0x77, ProbeTargets: []byte{0x15}, Method: "explicit_validate_only"}},
		{"validating override disagrees", override, false, 0x77, true, []byte{0x77}, 0x08,
			StartupSourceSelection{Source: 0x77, ScanSource: 0x77, ProbeTargets: []byte{0x15}, Method: "explicit_validate_only"}},
		{"no free source leaves only the scan fallback", automatic, false, 0x77, true, protocol.HelianthusGatewayDefaultPolicy(), 0x08,
			StartupSourceSelection{ScanSource: 0xF7, ProbeTargets: []byte{0x15}}},
		{"silent bus uses structural targets", `{"broadcast_listen":true}`, false, 0, false, nil, 0,
			StartupSourceSelection{Source: 0x7F, ScanSource: 0x7F, Companion: 0x84, ProbeTargets: []byte{0x08, 0x15, 0x26}, Method: "source_selection_warmup"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			stream := newPassiveFixtureStream()
			t.Cleanup(func() { _ = stream.Close() })
			transport := `{"protocol":"tcp-plain","scan_source":240,"scan_source_auto":true}`
			if tt.fixed {
				transport = `{"protocol":"tcp-plain","scan_source":240}`
			}
			fixture := constructPassiveFixture(t, tt.options, transport, stream)
			built := fixture.built
			built.listenWarmup = testListenWarmup
			hintRead := make(chan struct{})
			if err := built.factory.AttachStartupSourceHint(built.key, func() (byte, bool) {
				close(hintRead)
				return tt.hint, tt.hintSet
			}); err != nil {
				t.Fatal(err)
			}
			var notices atomic.Int32
			if err := built.factory.AttachAdmittedSourceNotifier(built.key, func(byte, byte, string) {
				notices.Add(1)
			}); err != nil {
				t.Fatal(err)
			}
			startSelectionFixture(t, built, fixture.session)
			got := selectOnStartupStream(t, fixture, stream, hintRead, tt.occupied, tt.target)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("SelectStartupSource = %+v; want %+v", got, tt.want)
			}
			if notices.Load() != 0 {
				t.Fatal("selection notified the host before admission")
			}
			assertSelectionDidNotSend(t, fixture)
		})
	}
}

func selectOnStartupStream(t *testing.T, fixture *passiveFixture, stream *passiveFixtureStream, hintRead <-chan struct{}, occupied []byte, target byte) StartupSourceSelection {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	type outcome struct {
		decision StartupSourceSelection
		err      error
	}
	done := make(chan outcome, 1)
	built := fixture.built
	go func() {
		decision, err := built.factory.SelectStartupSource(ctx, built.key)
		done <- outcome{decision, err}
	}()
	select {
	case <-hintRead:
	case result := <-done:
		t.Fatalf("selection ended before reading the registered hint: %+v", result)
	case <-ctx.Done():
		t.Fatal("selection did not read the registered hint")
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case result := <-done:
			if result.err != nil {
				t.Fatal(result.err)
			}
			return result.decision
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
			for _, source := range occupied {
				stream.exchange(t, protocol.Frame{Source: source, Target: target, Primary: 7, Secondary: 4}, []byte{0x11})
			}
		}
	}
}

func TestStartupSourceHookRegistrationIsPerInstanceAndBeforeStart(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	if err := factory.AttachStartupSourceHint("left", nil); err == nil {
		t.Fatal("nil hint supplier was accepted")
	}
	if err := factory.AttachAdmittedSourceNotifier("left", nil); err == nil {
		t.Fatal("nil notifier was accepted")
	}
	for _, tc := range []struct {
		key               semdriver.InstanceKey
		source, companion byte
		method            StartupSourceMethod
	}{
		{"left", 0x7F, 0x84, StartupSourceWarmup},
		{"right", 0x31, 0x36, StartupSourceExplicitValidateOnly},
	} {
		hint := func() (byte, bool) { return tc.source, true }
		calls := 0
		notify := func(source, companion byte, method string) {
			calls++
			if source != tc.source || companion != tc.companion || method != string(tc.method) {
				t.Errorf("notifier for %s got %02x/%02x %s", tc.key, source, companion, method)
			}
		}
		if err := factory.AttachStartupSourceHint(tc.key, hint); err != nil {
			t.Fatal(err)
		}
		built, session := constructSubstrateFixture(t, factory, string(tc.key), `{"protocol":"ens","scan_source":49}`, "")
		if err := factory.AttachAdmittedSourceNotifier(tc.key, notify); err != nil {
			t.Fatal(err)
		}
		if err := factory.AttachStartupSourceHint(tc.key, hint); err == nil {
			t.Fatal("duplicate hint was accepted")
		}
		if err := factory.AttachAdmittedSourceNotifier(tc.key, notify); err == nil {
			t.Fatal("duplicate notifier was accepted")
		}
		if _, err := factory.SelectStartupSource(context.Background(), tc.key); err == nil {
			t.Fatal("selection before Start was accepted")
		}
		startSelectionFixture(t, built, session)
		if got, set := built.sourceHooks.hint(); got != tc.source || !set {
			t.Fatalf("retained hint = %x/%t; want %x/true", got, set, tc.source)
		}
		if calls != 0 || built.sourceHooks.admitted == nil {
			t.Fatal("Start called or discarded the notifier")
		}
		built.sourceHooks.admitted(tc.source, tc.companion, string(tc.method))
		if calls != 1 {
			t.Fatal("instance did not retain its notifier")
		}
		if err := factory.AttachStartupSourceHint(tc.key, hint); err == nil {
			t.Fatal("late hint was accepted")
		}
		if err := factory.AttachAdmittedSourceNotifier(tc.key, notify); err == nil {
			t.Fatal("late notifier was accepted")
		}
		assertSubstrateStop(t, built)
		if _, err := factory.SelectStartupSource(context.Background(), tc.key); err == nil {
			t.Fatal("selection after Stop was accepted")
		}
	}
}

func TestStartupSourceOptionsDecodeStrictly(t *testing.T) {
	for _, tc := range []struct{ transport, options string }{
		{`{"scan_source_auto":"true"}`, ""},
		{`{"scan_source_auto_typo":true}`, ""},
		{"", `{"startup_source_override":0}`},
		{"", `{"startup_source_override":256}`},
		{"", `{"startup_source_override_validate":2}`},
		{"", `{"startup_probe_targets":[254]}`},
		{"", `{"startup_probe_targets":[256]}`},
		{"", `{"startup_probe_targets_typo":[8]}`},
	} {
		factory := NewFactory()
		if _, err := factory.Plan(semdriver.Config{
			Enabled: true, Instance: "invalid", Transport: json.RawMessage(tc.transport), Options: json.RawMessage(tc.options),
		}); err == nil {
			t.Errorf("accepted startup source document %s %s", tc.transport, tc.options)
		}
	}
}

func startSelectionFixture(t *testing.T, built *instance, session *indexedSession) {
	t.Helper()
	if err := built.factory.AwaitAdmission(built.key); err != nil {
		t.Fatal(err)
	}
	built.HoldPolling()
	startSteppedPassFixture(t, built, session)
}

func assertSelectionDidNotSend(t *testing.T, fixture *passiveFixture) {
	t.Helper()
	if requests := fixture.wire.drainRequests(); len(requests) != 0 {
		t.Fatalf("source selection sent active requests: %v", requests)
	}
}
