package driver

import (
	"context"
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// StartFailure describes a failed open of a driver-owned transport.
type StartFailure struct {
	err error
}

func (failure *StartFailure) Error() string { return failure.err.Error() }

func (failure *StartFailure) Unwrap() error { return failure.err }

// Retryable reports whether the host may retry the open.
func (failure *StartFailure) Retryable() bool { return !failure.ConfigRejected() }

// ConfigRejected reports whether transport settings were rejected before dialing.
func (failure *StartFailure) ConfigRejected() bool { return engine.IsRejectedConfig(failure.err) }

// Category returns the transport engine's open failure category.
func (failure *StartFailure) Category() string { return engine.OpenFailureClass(failure.err) }

// Cause returns the transport engine's endpoint-free cause text.
func (failure *StartFailure) Cause() string { return engine.OpenFailureCause(failure.err) }

// Handshake returns the engine's handshake summary, if available.
func (failure *StartFailure) Handshake() string { return engine.HandshakeText(failure.err) }

// FailureDetail returns the host-visible class and cause, or empty detail for rejected settings.
func (failure *StartFailure) FailureDetail() semdriver.FailureDetail {
	if failure.ConfigRejected() {
		return semdriver.FailureDetail{}
	}
	return semdriver.FailureDetail{Class: failure.failureClass(), Cause: failure.Cause()}
}

func (failure *StartFailure) failureClass() semdriver.FailureClass {
	switch failure.Category() {
	case "dial_refused", "dial_unreachable", "dial_failed":
		return semdriver.FailureDialFailed
	case "dial_timeout", "handshake_timeout":
		return semdriver.FailureTimeout
	case "transport_closed":
		return semdriver.FailureTransportClosed
	case "canceled":
		if errors.Is(failure.err, context.DeadlineExceeded) {
			return semdriver.FailureTimeout
		}
	case "start_failed":
		if errors.Is(failure.err, ebuserrors.ErrAdapterReset) {
			return semdriver.FailureTransportClosed
		}
	}
	return semdriver.FailureOther
}
