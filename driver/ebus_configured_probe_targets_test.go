package driver

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

type configuredProbeRun struct {
	probed       []string
	observations []startupObservation
	transitions  []admissionTransition
}

func probedTargets(frames []string) []string {
	var probed []string
	for _, frame := range frames {
		if strings.HasSuffix(frame, " 0704:") {
			probed = append(probed, frame)
		}
	}
	return probed
}

func probeFrames(source byte, targets ...byte) []string {
	frames := make([]string, 0, len(targets))
	for _, target := range targets {
		frames = append(frames, fmt.Sprintf("%02x>%02x 0704:", source, target))
	}
	return frames
}

func runConfiguredProbeStart(t *testing.T, endpoint, options string, reply func(protocol.Frame) []byte, passes bool) configuredProbeRun {
	t.Helper()
	built := constructAdmissionFlow(t, endpoint, options, nil, reply)
	observer := newRecordingStartupObserver()
	if err := built.factory.AttachStartupSelectionObserver(built.key, observer); err != nil {
		t.Fatal(err)
	}
	transitions, _ := observeAdmissionFlow(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	var run configuredProbeRun
	final := "degraded"
	if passes {
		final = "active"
	}
	for len(run.transitions) == 0 || run.transitions[len(run.transitions)-1].state == "pending" {
		select {
		case transition := <-transitions:
			run.transitions = append(run.transitions, transition)
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s admission transition: %+v", final, run.transitions)
		}
	}
	assertScanFinished(t, built.scanSignals, passes, !passes)
	if last := run.transitions[len(run.transitions)-1].state; last != final {
		t.Fatalf("admission transitions = %+v, want final state %s", run.transitions, final)
	}
	run.probed = probedTargets(retainedCallsFrames(built))
	run.observations = observer.snapshot()
	return run
}

func TestConfiguredDirectSourceStartupProbesStructuralTargets(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		source         byte
		companion      byte
		targets        []byte
	}{
		{"low initiator whose derived companion is a structural target", `{"protocol":"tcp-plain","scan_source":3}`, 0x03, 0x08, []byte{0x15, 0x26}},
		{"mid initiator", `{"protocol":"tcp-plain","scan_source":49}`, 0x31, 0x36, []byte{0x08, 0x15, 0x26}},
		{"high initiator", `{"protocol":"tcp-plain","scan_source":247}`, 0xF7, 0xFC, []byte{0x08, 0x15, 0x26}},
		{"configured companion that is a structural target", `{"protocol":"tcp-plain","scan_source":49,"companion_target":38}`, 0x31, 0x26, []byte{0x08, 0x15}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := runConfiguredProbeStart(t, tc.endpoint, `{"scan":true}`, startupProbeReply, true)
			if want := probeFrames(tc.source, tc.targets...); !slices.Equal(run.probed, want) {
				t.Fatalf("active probes = %v, want exactly %v", run.probed, want)
			}
			if want := (admissionTransition{"pending", tc.source, tc.companion, "active_probe_pending"}); run.transitions[0] != want {
				t.Fatalf("first transition = %+v, want %+v", run.transitions[0], want)
			}
			if want := (admissionTransition{"active", tc.source, tc.companion, "active_probe_passed"}); run.transitions[len(run.transitions)-1] != want {
				t.Fatalf("final transition = %+v, want %+v", run.transitions[len(run.transitions)-1], want)
			}
			want := startupObservation{finished: true, attempt: 1, provenance: StartupSelectionConfiguredSource,
				outcome: StartupSelectorNotRun, conflict: StartupConflictNotRequested, probeTargets: len(tc.targets)}
			if len(run.observations) != 1 {
				t.Fatalf("observations = %+v, want one finish", run.observations)
			}
			got := run.observations[0]
			got.at = want.at
			if got != want {
				t.Fatalf("diagnostics = %+v, want effective targets %+v with no selector duration", got, want)
			}
		})
	}
}

func TestConfiguredDirectSourceKeepsSuppliedTargetListsAndRefusesAnUnboundedScan(t *testing.T) {
	const endpoint = `{"protocol":"tcp-plain","scan_source":49,"companion_target":8}`
	for _, tc := range []struct {
		name, options string
		want          []byte
	}{
		{"an explicit list is not extended with defaults", `{"scan":true,"startup_probe_targets":[38]}`, []byte{0x26}},
		{"an explicit list is sanitized and deduplicated only", `{"scan":true,"startup_probe_targets":[38,21,38,8]}`, []byte{0x15, 0x26}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runConfiguredProbeStart(t, endpoint, tc.options, startupProbeReply, true)
			if want := probeFrames(0x31, tc.want...); !slices.Equal(run.probed, want) {
				t.Fatalf("active probes = %v, want exactly %v", run.probed, want)
			}
			if len(run.observations) != 1 || run.observations[0].probeTargets != len(tc.want) {
				t.Fatalf("diagnostics = %+v, want %d effective targets", run.observations, len(tc.want))
			}
		})
	}
	t.Run("a supplied list that sanitizes to nothing is not masked", func(t *testing.T) {
		run := runConfiguredProbeStart(t, endpoint, `{"scan":true,"startup_probe_targets":[8]}`, startupProbeReply, false)
		if len(run.probed) != 0 {
			t.Fatalf("an unbounded list still probed %v", run.probed)
		}
		if len(run.observations) != 1 || run.observations[0].probeTargets != 0 {
			t.Fatalf("diagnostics = %+v, want zero effective targets", run.observations)
		}
		if last := run.transitions[len(run.transitions)-1]; last != (admissionTransition{"degraded", 0x31, 0x08, "active_probe_failed"}) {
			t.Fatalf("final transition = %+v", last)
		}
	})
}

func TestConfiguredProbeTargetFallbackIsLimitedToTheEffectiveConfiguredSelection(t *testing.T) {
	configuredSource := func(kind string, source, companion byte) owner.Config {
		cfg := owner.Config{ScanSource: source, StartupCompanionTarget: companion}
		cfg.TransportConfig.Protocol = engine.TransportProtocol(kind)
		return cfg
	}
	for _, tc := range []struct {
		name      string
		cfg       owner.Config
		opts      startupSourceOptions
		raw, want []byte
		method    StartupSourceMethod
	}{
		{"configured without targets", configuredSource("tcp-plain", 0x31, 0), startupSourceOptions{},
			nil, []byte{0x08, 0x15, 0x26}, StartupSourceWarmup},
		{"configured companion is excluded", configuredSource("tcp-plain", 0x03, 0), startupSourceOptions{},
			nil, []byte{0x15, 0x26}, StartupSourceWarmup},
		{"supplied list is kept as given", configuredSource("tcp-plain", 0x31, 0), startupSourceOptions{probeTargets: []byte{0x26, 0x15, 0x26}},
			[]byte{0x26, 0x15, 0x26}, []byte{0x26, 0x15, 0x26}, StartupSourceWarmup},
		{"explicit override stays unbounded", configuredSource("tcp-plain", 0x31, 0), startupSourceOptions{override: new(byte)},
			nil, nil, StartupSourceExplicitValidateOnly},
		{"a transport without a selector keeps its fallback", configuredSource("ebusd-tcp", 0x31, 0), startupSourceOptions{},
			nil, nil, StartupSourceEbusdTCPFallback},
		{"no source stays without a candidate", configuredSource("tcp-plain", 0, 0), startupSourceOptions{},
			nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			passive := startupSourceEngineConfig(tc.cfg, owner.Substrate{})
			raw, err := chooseStartupSource(context.Background(), tc.cfg, tc.opts, passive, nil, nil, nil)
			if err != nil || raw.Method != tc.method || !reflect.DeepEqual(raw.ProbeTargets, tc.raw) {
				t.Fatalf("preview = %+v, %v; want method %q targets %v", raw, err, tc.method, tc.raw)
			}
			effective, err := selectStartupSource(context.Background(), tc.cfg, tc.opts, passive, nil, nil, nil)
			if err != nil || effective.Method != tc.method || !reflect.DeepEqual(effective.ProbeTargets, tc.want) {
				t.Fatalf("effective = %+v, %v; want method %q targets %v", effective, err, tc.method, tc.want)
			}
		})
	}
}

func TestConfiguredProbeTargetFallbackKeepsTargetsAnotherPathAlreadySelected(t *testing.T) {
	observed := StartupSourceSelection{Source: 0x31, ScanSource: 0x31, Companion: 0x36, ProbeTargets: []byte{0x15}, Method: StartupSourceWarmup}
	bare := StartupSourceSelection{Source: 0x31, ScanSource: 0x31, Companion: 0x36, Method: StartupSourceWarmup}
	for _, tc := range []struct {
		name     string
		decision StartupSourceSelection
		opts     startupSourceOptions
		kind     engine.TransportProtocol
		want     []byte
	}{
		{"targets selected by observation are kept", observed, startupSourceOptions{}, "tcp-plain", []byte{0x15}},
		{"an automatic selection is not rebuilt here", bare, startupSourceOptions{auto: true}, "tcp-plain", nil},
		{"a supplied list is not replaced", bare, startupSourceOptions{probeTargets: []byte{0x36}}, "tcp-plain", nil},
		{"an override is not bounded here", bare, startupSourceOptions{override: new(byte)}, "tcp-plain", nil},
		{"a static fallback transport is not bounded here", bare, startupSourceOptions{}, "ebusd-tcp", nil},
		{"a configured direct source is bounded", bare, startupSourceOptions{}, "tcp-plain", []byte{0x08, 0x15, 0x26}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := withConfiguredProbeTargets(tc.decision, tc.opts, tc.kind)
			if !reflect.DeepEqual(got.ProbeTargets, tc.want) {
				t.Fatalf("targets = %v, want %v", got.ProbeTargets, tc.want)
			}
			if len(tc.decision.ProbeTargets) == 0 && tc.decision.ProbeTargets != nil {
				t.Fatal("input decision was modified")
			}
		})
	}
}
