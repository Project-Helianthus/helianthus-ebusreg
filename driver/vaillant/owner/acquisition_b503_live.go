package owner

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
)

// B503LiveMonitor contains the result of the requested monitor action.
type B503LiveMonitor struct {
	IssuerToken string
	RawHex      string
	Disabled    bool
}

// B503LiveMonitorSession reports the state and ownership of the shared session.
type B503LiveMonitorSession struct {
	State string
	Owned bool
}

// B503Availability is the public capability reason for the B503 probe.
type B503Availability string

const (
	// AvailabilityAvailable means the fixed probe received a response.
	AvailabilityAvailable B503Availability = "AVAILABLE"
	// AvailabilityNotSupported is the public reason for an unsupported capability.
	AvailabilityNotSupported B503Availability = "NOT_SUPPORTED"
	// AvailabilityTransportDown means the transport or admitted source is unavailable.
	AvailabilityTransportDown B503Availability = "TRANSPORT_DOWN"
	// AvailabilitySessionBusy means a session is holding the owner gate.
	AvailabilitySessionBusy B503Availability = "SESSION_BUSY"
	// AvailabilityUnknown means the probe cannot establish availability.
	AvailabilityUnknown B503Availability = "UNKNOWN"
)

// LiveMonitor enables, reads, or disables the fixed B503 monitor operation.
func (a *Acquisition) LiveMonitor(ctx context.Context, action, issuerToken string, target byte) (B503LiveMonitor, *B503ReadError) {
	switch action {
	case "enable", "read", "disable":
	default:
		return B503LiveMonitor{}, b503ReadError("INVALID_ARGUMENT", fmt.Errorf("action must be one of enable|read|disable, got %q", action))
	}
	if a == nil || a.manager == nil {
		return B503LiveMonitor{}, b503ReadError("NOT_SUPPORTED", nil)
	}
	switch action {
	case "enable":
		key, err := a.manager.EnableOperation(ctx, target, a.dispatchLiveMonitor)
		// A successful enable retains a cleanup obligation while the session is active.
		if errors.Is(err, b503session.ErrCleanupPending) && a.manager.State() == b503session.Active {
			err = b503session.ErrSessionBusy
		}
		if err != nil {
			return B503LiveMonitor{}, b503OperationError(err)
		}
		return B503LiveMonitor{IssuerToken: key.IssuerToken}, nil
	case "read":
		response, err := a.manager.ReadOperation(ctx, target, a.dispatchLiveMonitor)
		if err != nil {
			return B503LiveMonitor{}, b503OperationError(err)
		}
		return B503LiveMonitor{RawHex: hex.EncodeToString(response)}, nil
	default: // "disable"
		if issuerToken == "" {
			return B503LiveMonitor{}, b503ReadError("INVALID_ARGUMENT", errors.New("issuer_token must be non-empty"))
		}
		key := b503session.SessionKey{Transport: a.manager.TransportKey(), IssuerToken: issuerToken}
		if err := a.manager.DisableOperation(ctx, key, target, a.dispatchLiveMonitor); err != nil {
			return B503LiveMonitor{}, b503OperationError(err)
		}
		return B503LiveMonitor{Disabled: true}, nil
	}
}

func (a *Acquisition) dispatchLiveMonitor(ctx context.Context, target byte) b503session.DispatchOutcome {
	return InvokeB503Operation(ctx, a.dispatcher, target, b503.EncodeLiveMonitorMain())
}

// LiveMonitorSession reports the acquisition's shared session for any target.
func (a *Acquisition) LiveMonitorSession(_ byte) B503LiveMonitorSession {
	if a == nil || a.manager == nil {
		return B503LiveMonitorSession{State: b503session.Idle.String()}
	}
	snapshot := a.manager.StatusSnapshot()
	return B503LiveMonitorSession{State: snapshot.State.String(), Owned: snapshot.Owned}
}

// Availability probes B503 on the configured monitor target.
func (a *Acquisition) Availability(ctx context.Context) B503Availability {
	return a.AvailabilityAt(ctx, ConfiguredMonitorTarget)
}

// AvailabilityAt probes B503 on the selected target if the session permits it.
func (a *Acquisition) AvailabilityAt(ctx context.Context, target byte) B503Availability {
	if a == nil || a.dispatcher == nil || a.manager == nil {
		return AvailabilityUnknown
	}
	a.manager.MarkQualifiedTarget(target)
	snapshot := a.manager.StatusSnapshot()
	if snapshot.State == b503session.Refreshing {
		return AvailabilityUnknown
	}
	if snapshot.Owned {
		return AvailabilitySessionBusy
	}
	if a.manager.TargetBlocked(target) {
		return AvailabilityUnknown
	}
	if a.manager.LastRefreshTransportDown() {
		return AvailabilityTransportDown
	}
	_, err := a.dispatcher.Invoke(ctx, target, b503.EncodeCurrentError())
	if err == nil {
		return AvailabilityAvailable
	}
	if errors.Is(err, b503session.ErrTransportDown) {
		return AvailabilityTransportDown
	}
	return AvailabilityUnknown
}
