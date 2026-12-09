package driver

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type startupFailureNotice struct {
	name, condition string
	err             error
}

func observeStartupFailures(t *testing.T, built *instance) <-chan startupFailureNotice {
	t.Helper()
	failures := make(chan startupFailureNotice, 4)
	if err := built.factory.AttachStartupUnitFailure(built.key, func(name string, err error) {
		failures <- startupFailureNotice{name, built.factory.Condition(built.key), err}
	}); err != nil {
		t.Fatal(err)
	}
	return failures
}

func expectStartupFailure(t *testing.T, failures <-chan startupFailureNotice, name, first string) startupFailureNotice {
	t.Helper()
	select {
	case got := <-failures:
		if got.name != name || got.condition != "generation task "+first+" failed" || got.err == nil {
			t.Fatalf("startup failure = %+v, want %s and condition naming %s with an error", got, name, first)
		}
		return got
	case <-time.After(5 * time.Second):
		t.Fatalf("missing startup failure for %s", name)
		return startupFailureNotice{}
	}
}

func expectNoStartupFailure(t *testing.T, failures <-chan startupFailureNotice) {
	t.Helper()
	select {
	case got := <-failures:
		t.Fatalf("unexpected startup failure: %+v", got)
	default:
	}
}

func TestStartupUnitFailureReportsRejectedProbe(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain","scan_source_auto":true}`,
		`{"scan":true,"startup_probe_targets":[8],"scan_interval":"1ms"}`, nil, func(protocol.Frame) []byte { return nil })
	failures := observeStartupFailures(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertScanFinished(t, built.scanSignals, false, true)
	const unit = "ebus.source-admission"
	if got := expectStartupFailure(t, failures, unit, unit); got.err.Error() != "startup source admission active probe failed" {
		t.Fatalf("failure error = %v", got.err)
	}
	assertSubstrateStop(t, built)
	expectNoStartupFailure(t, failures)
}

func TestStartupUnitFailureSurvivesSuccessfulScan(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain"}`,
		`{"scan":true,"startup_probe_targets":[8]}`, nil, func(protocol.Frame) []byte {
			return []byte{1, 'D', 'E', 'V', '0', '8', 1, 0, 1, 0}
		})
	failures := observeStartupFailures(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	const unit = "ebus.source-admission"
	if got := expectStartupFailure(t, failures, unit, unit); got.err.Error() != "startup source selection produced no candidate" {
		t.Fatalf("failure error = %v", got.err)
	}
	assertScanFinished(t, built.scanSignals, true, false)
	if got := built.factory.Condition(built.key); got != "generation task ebus.source-admission failed" {
		t.Fatalf("condition after successful scan = %q", got)
	}
	assertSubstrateStop(t, built)
	expectNoStartupFailure(t, failures)
}

func TestStartupUnitFailureReportsEnabledScanWithoutPrerequisites(t *testing.T) {
	for _, test := range []struct {
		name, options string
		bus, devices  bool
		wantFailure   bool
	}{
		{"enabled without bus", `{"scan":true,"startup_source_override":49}`, false, true, true},
		{"enabled without registry", `{"scan":true,"startup_source_override":49}`, true, false, true},
		{"disabled without prerequisites", `{"scan":false,"startup_source_override":49}`, false, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
				var substrate owner.Substrate
				if test.bus {
					wire := &retainedCallsWire{reply: func(protocol.Frame) []byte { return nil }}
					substrate.Bus, substrate.Transport = protocol.NewBus(wire, protocol.BusConfig{}, 0), wire
				}
				if test.devices {
					substrate.Registry = registry.NewDeviceRegistry(nil)
				}
				return substrate, nil
			})
			built, session := constructSubstrateFixture(t, factory, "scan", `{"protocol":"tcp-plain"}`, test.options)
			failures := observeStartupFailures(t, built)
			startSteppedPassFixture(t, built, session)
			if test.wantFailure {
				const unit = "ebus.startup-scan"
				expectStartupFailure(t, failures, unit, unit)
			} else if got := factory.Condition(built.key); got != "" {
				t.Fatalf("disabled scan condition = %q", got)
			}
			assertScanFinished(t, built.scanSignals, true, false)
			assertSubstrateStop(t, built)
			expectNoStartupFailure(t, failures)
		})
	}
}

func TestStartupUnitFailureReportsScanRefusalWithoutTargets(t *testing.T) {
	built := constructAdmissionFlow(t, `{"protocol":"tcp-plain"}`,
		`{"scan":true,"startup_source_override":49}`, nil, func(protocol.Frame) []byte { return nil })
	failures := observeStartupFailures(t, built)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	assertScanFinished(t, built.scanSignals, false, true)
	const unit = "ebus.startup-scan"
	if got := expectStartupFailure(t, failures, unit, unit); !isBoundedTargetsRequiredError(got.err) {
		t.Fatalf("failure hook error = %v, want bounded target refusal", got.err)
	}
	assertSubstrateStop(t, built)
	expectNoStartupFailure(t, failures)
}

func TestStartupUnitFailureReportsPassiveReconstructorStart(t *testing.T) {
	for _, test := range []struct{ name, options string }{
		{"observe-first lane", passiveStateOptions},
		{"owned broadcast lane", `{"broadcast_listen":true}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			factory := NewFactory()
			built, session := constructSubstrateFixture(t, factory, "passive", passiveFixtureTransport, test.options)
			active, peer := net.Pipe()
			t.Cleanup(func() { _ = active.Close() })
			t.Cleanup(func() { _ = peer.Close() })
			cause := errors.New("synthetic passive open failed")
			dials := 0
			built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
				dials++
				if dials == 1 {
					return active, nil
				}
				return nil, cause
			}
			failures := observeStartupFailures(t, built)
			if err := built.Start(context.Background(), session); !errors.Is(err, cause) || dials != 2 {
				t.Fatalf("Start = %v with %d dials, want passive open error on the second dial", err, dials)
			}
			const unit = "ebus.passive-observe-first"
			if got := expectStartupFailure(t, failures, unit, unit); !errors.Is(got.err, cause) {
				t.Fatalf("failure hook error = %v, want %v", got.err, cause)
			}
			assertSubstrateStop(t, built)
			expectNoStartupFailure(t, failures)
		})
	}
}

func TestStartupUnitFailuresRetainFirstFailureUntilRebuild(t *testing.T) {
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, nil
	})
	const endpoint = `{"protocol":"tcp-plain"}`
	plans, err := factory.Plan(semdriver.Config{
		Instance: "primary", Enabled: true, Transport: json.RawMessage(endpoint), Options: json.RawMessage(`{"scan":true}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan = %v, %v", plans, err)
	}
	built := constructHeld(t, factory, plans[0])
	other, otherSession := constructSubstrateFixture(t, factory, "secondary", endpoint, `{"scan":false,"startup_source_override":49}`)
	failures, otherFailures := observeStartupFailures(t, built), observeStartupFailures(t, other)
	startSteppedPassFixture(t, other, otherSession)
	startSteppedPassFixture(t, built, newIndexedSession(built.key))
	const first = "ebus.source-admission"
	expectStartupFailure(t, failures, first, first)
	expectStartupFailure(t, failures, "ebus.startup-scan", first)
	if got := factory.Condition(other.key); got != "" {
		t.Fatalf("condition leaked to another instance key: %q", got)
	}
	assertSubstrateStop(t, built)
	assertSubstrateStop(t, other)
	expectNoStartupFailure(t, failures)
	expectNoStartupFailure(t, otherFailures)

	rebuilt := constructHeld(t, factory, plans[0])
	if got := factory.Condition(rebuilt.key); got != "" {
		t.Fatalf("rebuilt instance retained condition %q", got)
	}
	rebuiltFailures := observeStartupFailures(t, rebuilt)
	startSteppedPassFixture(t, rebuilt, newIndexedSession(rebuilt.key))
	expectStartupFailure(t, rebuiltFailures, first, first)
	expectStartupFailure(t, rebuiltFailures, "ebus.startup-scan", first)
	assertSubstrateStop(t, rebuilt)
	expectNoStartupFailure(t, rebuiltFailures)
	expectNoStartupFailure(t, failures)
}
