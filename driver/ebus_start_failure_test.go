package driver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestPlanCarriesTheGatewayRetryPolicy(t *testing.T) {
	plans, err := NewFactory().Plan(semdriver.Config{Instance: "retry", Enabled: true})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan: %v, %v", plans, err)
	}
	want := semdriver.RetryPolicy{
		Budget:       5,
		InitialDelay: time.Second,
		MaxDelay:     30 * time.Second,
		JitterRatio:  0.2,
		Persistent: semdriver.PersistentRetry{
			Enabled:      true,
			InitialDelay: time.Second,
			MaxDelay:     5 * time.Minute,
		},
	}
	if got := plans[0].RetryPolicy; got != want {
		t.Fatalf("retry policy = %+v, want %+v", got, want)
	}
}

func TestStartFailureRetryableTable(t *testing.T) {
	for _, test := range []struct {
		name     string
		openErr  error
		rejected bool
	}{
		{name: "dial refused", openErr: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}},
		{name: "dial timeout", openErr: &net.OpError{Op: "dial", Err: &net.DNSError{IsTimeout: true}}},
		{name: "handshake timeout", openErr: fmt.Errorf("INIT: %w", ebuserrors.ErrTimeout)},
		{name: "deadline", openErr: context.DeadlineExceeded},
		{name: "closed transport", openErr: ebuserrors.ErrTransportClosed},
		{name: "proxy listen", openErr: &net.OpError{Op: "listen", Err: syscall.EADDRINUSE}},
		{name: "INIT rejected", openErr: fmt.Errorf("INIT: %w", ebuserrors.ErrInvalidPayload)},
		{name: "rejected endpoint", openErr: engine.RejectConfig(ebuserrors.ErrInvalidPayload), rejected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := startWithOpenFailure(t, test.openErr)
			if got := failure.Retryable(); got == test.rejected {
				t.Errorf("Retryable = %t, want %t", got, !test.rejected)
			}
			if got := failure.ConfigRejected(); got != test.rejected {
				t.Errorf("ConfigRejected = %t, want %t", got, test.rejected)
			}
			if failure.Handshake() != "" {
				t.Errorf("Handshake = %q for an error without a handshake outcome", failure.Handshake())
			}
		})
	}
}

func TestStartFailureClassTable(t *testing.T) {
	for _, test := range []struct {
		name     string
		openErr  error
		category string
		class    semdriver.FailureClass
	}{
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, "dial_refused", semdriver.FailureDialFailed},
		{"host unreachable", &net.OpError{Op: "dial", Err: syscall.EHOSTUNREACH}, "dial_unreachable", semdriver.FailureDialFailed},
		{"network unreachable", &net.OpError{Op: "dial", Err: syscall.ENETUNREACH}, "dial_unreachable", semdriver.FailureDialFailed},
		{"other dial error", &net.OpError{Op: "dial", Err: errors.New("bad route to adapter.invalid:9999")}, "dial_failed", semdriver.FailureDialFailed},
		{"dial timeout", &net.OpError{Op: "dial", Err: &net.DNSError{Err: "i/o timeout", Name: "adapter.invalid", IsTimeout: true}}, "dial_timeout", semdriver.FailureTimeout},
		{"INIT timeout", ebuserrors.ErrTimeout, "handshake_timeout", semdriver.FailureTimeout},
		{"closed", ebuserrors.ErrTransportClosed, "transport_closed", semdriver.FailureTransportClosed},
		{"invalid payload", ebuserrors.ErrInvalidPayload, "invalid_payload", semdriver.FailureOther},
		{"proxy listen", &net.OpError{Op: "listen", Err: syscall.EADDRINUSE}, "proxy_listen_failed", semdriver.FailureOther},
		{"runtime unavailable", transport.ErrDriverUnavailable, "runtime_unavailable", semdriver.FailureOther},
		{"other start failure", errors.New("failed at enh://adapter.invalid:9999"), "start_failed", semdriver.FailureOther},
		{"canceled", context.Canceled, "canceled", semdriver.FailureOther},
		{"drain timeout", transport.ErrDriverStopTimeout, "drain_timeout", semdriver.FailureOther},
		{"close unconfirmed", transport.ErrDriverSafetyQuarantined, "close_unconfirmed", semdriver.FailureOther},
		{"config rejected", engine.RejectConfig(ebuserrors.ErrInvalidPayload), "config_rejected", semdriver.FailureOther},
		{"no error", nil, "none", semdriver.FailureOther},
		{"deadline", fmt.Errorf("attempt: %w", context.DeadlineExceeded), "canceled", semdriver.FailureTimeout},
		{"adapter reset", fmt.Errorf("INIT: %w", ebuserrors.ErrAdapterReset), "start_failed", semdriver.FailureTransportClosed},
	} {
		t.Run(test.name, func(t *testing.T) {
			failure := &StartFailure{err: test.openErr}
			if got := failure.Category(); got != test.category {
				t.Errorf("Category = %q, want %q", got, test.category)
			}
			if got := failure.failureClass(); got != test.class {
				t.Errorf("class = %q, want %q", got, test.class)
			}
			if test.openErr == nil {
				return
			}
			if got := failure.Cause(); got == "" || strings.Contains(got, "adapter.invalid") || strings.Contains(got, "9999") {
				t.Errorf("Cause = %q, want nonempty text without the endpoint", got)
			}
			want := semdriver.FailureDetail{Class: test.class, Cause: failure.Cause()}
			if test.category == "config_rejected" {
				want = semdriver.FailureDetail{}
			}
			if got := failure.FailureDetail(); got != want {
				t.Errorf("FailureDetail = %+v, want %+v", got, want)
			}
		})
	}
}

func TestStartFailurePreservesHandshakeOutcome(t *testing.T) {
	openErr := &engine.HandshakeFailure{
		Cause: ebuserrors.ErrTimeout,
		Outcome: engine.HandshakeOutcome{
			Attempts: 2,
			Features: []byte{0},
			Payloads: []string{"timeout"},
		},
	}
	failure := startWithOpenFailure(t, openErr)
	const want = ", handshake=(init_attempts=2, features_seen=0x00, payload_class=timeout)"
	if got := failure.Handshake(); got != want {
		t.Errorf("Handshake = %q, want %q", got, want)
	}
}

func TestInvalidTransportURIIsImmediateConfigFailure(t *testing.T) {
	assertConfigRejectedBeforeDial(t, `{"address":"unsupported://adapter.invalid:9999"}`)
}

func TestTCPFamilyURIWithoutPortFailsBeforeDial(t *testing.T) {
	assertConfigRejectedBeforeDial(t, `{"address":"tcp-plain://adapter.invalid"}`)
}

func TestStartValidatesNormalizedTransportSettingsBeforeDial(t *testing.T) {
	assertConfigRejectedBeforeDial(t, `{"protocol":"udp-plain","network":"tcp","address":"adapter.invalid:9999"}`)
}

func startWithOpenFailure(t *testing.T, openErr error) *StartFailure {
	t.Helper()
	factory := NewFactory()
	factory.open = func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{}, openErr
	}
	built, session := constructSubstrateFixture(t, factory, "retry", "", "")
	err := built.Start(context.Background(), session)
	var failure *StartFailure
	if !errors.As(err, &failure) || !errors.Is(err, openErr) || failure.Error() != openErr.Error() {
		t.Fatalf("Start = %v, want StartFailure wrapping %v", err, openErr)
	}
	return failure
}

func assertConfigRejectedBeforeDial(t *testing.T, document string) {
	t.Helper()
	built, session := constructSubstrateFixture(t, NewFactory(), "retry", document, "")
	dials := 0
	built.cfg.TransportConfig.Dial = func(context.Context, string, string, time.Duration) (net.Conn, error) {
		dials++
		return nil, errors.New("unexpected dial")
	}
	err := built.Start(context.Background(), session)
	var rejected semdriver.RejectedConfiguration
	var detailed semdriver.DetailedFailure
	var failure *StartFailure
	if !errors.As(err, &rejected) || !rejected.ConfigRejected() ||
		!errors.As(err, &detailed) || detailed.FailureDetail() != (semdriver.FailureDetail{}) ||
		!errors.As(err, &failure) || failure.Retryable() || failure.Category() != "config_rejected" ||
		!errors.Is(err, ebuserrors.ErrInvalidPayload) {
		t.Errorf("Start = %v, want an unwrapped invalid-payload cause and a terminal configuration rejection without detail", err)
	}
	if dials != 0 {
		t.Errorf("dial calls = %d, want 0", dials)
	}
}
