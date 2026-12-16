package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

const (
	scanPrimary   = byte(0x07)
	scanSecondary = byte(0x04)
)

const (
	vaillantPrimary         = byte(0xB5)
	vaillantScanIDSecondary = byte(0x09)
)

var errScanResponsePayload = errors.New("scan: invalid response payload")

// ErrScanDirectedEmptyTargets is returned by ScanDirected when it is
// invoked with a nil or empty targets slice. ScanDirected requires an
// explicit, bounded target list; the historical full-range fall-through
// that Scan performs when targets is nil is deliberately not available
// via this API.
var ErrScanDirectedEmptyTargets = errors.New("scan: directed scan requires explicit non-empty targets")

// ScanBus sends one directed request frame and returns the target's
// response. Scan treats a collision as a reason to retry the address in a
// later pass, and a nil response as an invalid payload.
type ScanBus interface {
	Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error)
}

const scanCollisionMaxPasses = 3

// scanProbeDelay is the pause between scan probes. The eBUS supports ~10
// frames/second; 100 ms per probe uses ~10 % of bus capacity for scanning
// while leaving 90 % for semantic B524 polling traffic.
const scanProbeDelay = 100 * time.Millisecond

// ScanDirected performs a 07 04 identification scan over an explicit,
// bounded set of targets. Unlike Scan, it refuses to fall through to
// DefaultScanTargets: callers MUST supply a non-empty targets slice.
// Nil or empty input returns ErrScanDirectedEmptyTargets and the bus is
// not touched.
//
// Behaviour when targets is non-empty is identical to Scan. The same
// target-capability rules apply (FrameTypeForTarget, initiator-capable
// exclusion, SYN/ESC via FrameTypeUnknown), dedupe is consistent, and
// the collision-retry loop is shared.
//
// This API is intended for startup admission on non-ebusd-tcp direct
// transports where the gateway MUST probe only promoted suspects —
// never the full 0x01..0xFD address range. Callers on the ebusd-tcp
// sanctioned bounded-retry path should continue to use Scan directly
// so that Scan(ctx, bus, registry, source, nil) retains its
// fall-through semantics.
func ScanDirected(ctx context.Context, bus ScanBus, registry *DeviceRegistry, source byte, targets []byte) ([]DeviceEntry, error) {
	if len(targets) == 0 {
		return nil, ErrScanDirectedEmptyTargets
	}
	return Scan(ctx, bus, registry, source, targets)
}

// Scan performs a 07 04 identification scan over the provided targets.
func Scan(ctx context.Context, bus ScanBus, registry *DeviceRegistry, source byte, targets []byte) ([]DeviceEntry, error) {
	return scan(ctx, bus, registry, source, targets, nil)
}

// DirectedScanOutcome is the presence evidence from a single target scan.
type DirectedScanOutcome uint8

// DirectedScanInconclusive means the scan could not establish whether the target is present.
const (
	DirectedScanInconclusive DirectedScanOutcome = iota
	DirectedScanNoReply
	DirectedScanResponded
)

// ScanDirectedTarget runs the shared directed scan for one target and reports
// whether it responded, failed to reply, or could not be assessed.
func ScanDirectedTarget(ctx context.Context, bus ScanBus, registry *DeviceRegistry, source, target byte) (DirectedScanOutcome, error) {
	var before qualifiedIdentityWitnessRecord
	var lastSeen time.Time
	if registry != nil {
		registry.mu.RLock()
		before = registry.qualifiedWitnesses[target]
		if slot := registry.addressTable[target]; slot != nil {
			lastSeen = slot.LastObservedAt
		}
		registry.mu.RUnlock()
	}
	var result directedScanResult
	_, err := scan(ctx, bus, registry, source, []byte{target}, &result)
	if err != nil {
		return DirectedScanInconclusive, err
	}
	if result.outcome == DirectedScanNoReply && before.continuity.firstProof != 0 {
		registry.mu.Lock()
		slot := registry.addressTable[target]
		if (ctx == nil || ctx.Err() == nil) && registry.qualifiedWitnesses[target] == before &&
			slot != nil && slot.LastObservedAt.Equal(lastSeen) {
			registry.qualifiedWitnesses[target].continuity = QualifiedIdentityContinuity{}
		}
		registry.mu.Unlock()
	}
	return result.outcome, nil
}

type directedScanResult struct {
	outcome      DirectedScanOutcome
	invalidReply bool
}

func (r *directedScanResult) recordError(err error) {
	r.outcome = DirectedScanInconclusive
	switch {
	case errors.Is(err, ebuserrors.ErrBusCollision):
	case errors.Is(err, ebuserrors.ErrCRCMismatch), errors.Is(err, errScanResponsePayload):
		r.invalidReply = true
	case errors.Is(err, ebuserrors.ErrNoSuchDevice), errors.Is(err, ebuserrors.ErrNACK),
		!r.invalidReply && errors.Is(err, ebuserrors.ErrTimeout):
		r.outcome = DirectedScanNoReply
	}
}

func scan(ctx context.Context, bus ScanBus, registry *DeviceRegistry, source byte, targets []byte, result *directedScanResult) ([]DeviceEntry, error) {
	if bus == nil {
		return nil, fmt.Errorf("scan missing bus: %w", ebuserrors.ErrInvalidPayload)
	}
	if registry == nil {
		return nil, fmt.Errorf("scan missing registry: %w", ebuserrors.ErrInvalidPayload)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if len(targets) == 0 {
		targets = DefaultScanTargets()
	}

	entries := make([]DeviceEntry, 0)
	registered := make(map[byte]struct{})
	pending := dedupeScanTargets(targets)
	for pass := 0; pass <= scanCollisionMaxPasses && len(pending) > 0; pass++ {
		collisions := make([]byte, 0)
		retries := make([]byte, 0)

		for _, target := range pending {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			frameType := protocol.FrameTypeForTarget(target)
			if frameType == protocol.FrameTypeUnknown || isInitiatorCapableAddress(target) {
				continue
			}
			if result != nil && (frameType == protocol.FrameTypeBroadcast || target == source) {
				continue
			}

			request := protocol.Frame{
				Source:    source,
				Target:    target,
				Primary:   scanPrimary,
				Secondary: scanSecondary,
			}
			response, err := bus.Send(ctx, request)

			// Pace every probe — whether it succeeded, timed out, or got
			// a NACK — so scan traffic never monopolises the bus.runLoop
			// queue.  Context cancellation still returns immediately.
			select {
			case <-time.After(scanProbeDelay):
			case <-ctx.Done():
				return nil, ctx.Err()
			}

			var info DeviceInfo
			if err == nil {
				info, err = scanResponseInfo(request, response)
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if result != nil {
					result.recordError(err)
				}
				// Arbitration collisions are transient and do not imply a missing device.
				// ebusd retries later; mimic that by deferring the address to a later pass.
				if errors.Is(err, ebuserrors.ErrBusCollision) {
					collisions = append(collisions, target)
					continue
				}
				if shouldRetryScanError(err) {
					retries = append(retries, target)
					continue
				}
				if shouldSkipScanError(err) {
					continue
				}
				return nil, fmt.Errorf("scan target %02x: %w", target, err)
			}
			entry, err := registerScanResponse(ctx, bus, registry, source, target, info)
			if err != nil {
				return nil, err
			}
			if result != nil {
				result.outcome = DirectedScanResponded
				return nil, nil
			}
			canonicalAddress := entry.PrimaryDisplayAddress()
			if _, ok := registered[canonicalAddress]; !ok {
				registered[canonicalAddress] = struct{}{}
				entries = append(entries, entry)
			}
		}

		if len(collisions) == 0 && len(retries) == 0 {
			break
		}
		if pass == scanCollisionMaxPasses {
			break
		}
		pending = dedupeScanTargets(append(collisions, retries...))

		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	return canonicalizeScanEntries(registry, entries), nil
}

func scanResponseInfo(request protocol.Frame, response *protocol.Frame) (DeviceInfo, error) {
	if response == nil {
		return DeviceInfo{}, fmt.Errorf("empty response: %w", errors.Join(errScanResponsePayload, ebuserrors.ErrInvalidPayload))
	}
	if !isDirectedScanResponse(request, response) {
		return DeviceInfo{}, fmt.Errorf("invalid directed response: %w", errors.Join(errScanResponsePayload, ebuserrors.ErrInvalidPayload))
	}
	info, err := parseDeviceInfo(response.Source, response.Data)
	if err != nil {
		return DeviceInfo{}, fmt.Errorf("parse: %w", err)
	}
	return info, nil
}

func registerScanResponse(ctx context.Context, bus ScanBus, registry *DeviceRegistry, source, target byte, info DeviceInfo) (DeviceEntry, error) {
	address := info.Address
	if info.Manufacturer == "Vaillant" && info.SerialNumber == "" {
		serial, ok, err := readVaillantScanID(ctx, bus, source, address)
		if err != nil {
			return nil, err
		}
		if ok {
			info.SerialNumber = serial
		}
	}
	entry := registry.Register(info)
	if address != target {
		alias := info
		alias.Address = target
		registry.register(alias, false)
		// The scan response's source address is direct address-topology
		// evidence for the probed target. Keep that explicit relation even
		// before an identity read yields a qualified triple; Register only
		// performs cross-address merges after such a triple is complete.
		if err := registry.AliasAddresses(address, target); err != nil {
			return nil, fmt.Errorf("scan target %02x alias %02x: %w", target, address, err)
		}
		entry, _ = registry.Lookup(address)
	}
	// A valid directed 07/04 response is current-session verification
	// of its responding face even though it carries no serial. Keep this
	// separate from Register's qualified-triple merge gate; after an
	// explicit response-source/probed-target alias is recorded, the
	// registry may carry confirmation only through that current topology.
	registry.confirmScanIdentity(address)
	if confirmed, ok := registry.Lookup(address); ok {
		entry = confirmed
	}
	return entry, nil
}

// RefreshSlotPassiveObservation corroborates an existing slot without
// replacing its discovery source or letting a delayed observation age it.
func (r *DeviceRegistry) RefreshSlotPassiveObservation(address byte, role SlotRole, observedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	slot := r.addressTable[address]
	if slot == nil {
		return
	}
	if observedAt.Before(slot.LastObservedAt) {
		observedAt = slot.LastObservedAt
	}
	r.markSlotPassiveObservedLocked(slot, role, observedAt)
	r.syncEntryFacesLocked(slot.Device)
	r.observationGeneration++
}

// isDirectedScanResponse verifies the response context before a scan can
// register or confirm a face. A response from a different direction, service,
// or an unspecified source cannot be evidence for the current 07/04 probe.
func isDirectedScanResponse(request protocol.Frame, response *protocol.Frame) bool {
	return response != nil && response.Source != 0 &&
		response.Target == request.Source &&
		response.Primary == request.Primary &&
		response.Secondary == request.Secondary
}

// canonicalizeScanEntries resolves every retained observation against the
// registry after the scan finishes. A later stable-identity observation can
// merge an earlier source group into another entry; the earlier DeviceEntry
// handle is then obsolete even though its addresses now resolve to the
// destination. Keep first-observation order while returning each final
// canonical entry once.
func canonicalizeScanEntries(registry *DeviceRegistry, entries []DeviceEntry) []DeviceEntry {
	canonical := make([]DeviceEntry, 0, len(entries))
	seen := make(map[byte]struct{}, len(entries))
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		resolved, ok := registry.Lookup(entry.PrimaryDisplayAddress())
		if !ok || resolved == nil {
			continue
		}
		address := resolved.PrimaryDisplayAddress()
		if _, ok := seen[address]; ok {
			continue
		}
		seen[address] = struct{}{}
		canonical = append(canonical, resolved)
	}
	return canonical
}

// DefaultScanTargets returns the default address range for scanning.
func DefaultScanTargets() []byte {
	targets := make([]byte, 0, 0xFD)
	for address := 0x01; address < 0xFE; address++ {
		targets = append(targets, byte(address))
	}
	return targets
}

func parseDeviceInfo(address byte, payload []byte) (DeviceInfo, error) {
	if len(payload) < 10 {
		return DeviceInfo{}, fmt.Errorf("short device info payload: %w", errors.Join(errScanResponsePayload, ebuserrors.ErrInvalidPayload))
	}

	manufacturer := fmt.Sprintf("0x%02X", payload[0])
	if payload[0] == 0xB5 {
		manufacturer = "Vaillant"
	}

	return DeviceInfo{
		Address:         address,
		Manufacturer:    manufacturer,
		DeviceID:        strings.Trim(string(payload[1:6]), " \x00"),
		SoftwareVersion: fmt.Sprintf("%02X%02X", payload[6], payload[7]),
		HardwareVersion: fmt.Sprintf("%02X%02X", payload[8], payload[9]),
	}, nil
}

// ReadVaillantScanID sends B5.09 identity reads (chunks 0x24..0x27) and
// returns the formatted Vaillant serial number.  It is the exported twin of
// the internal readVaillantScanID so that callers outside this package (e.g.
// the gateway's ebusd-tcp preload enrichment) can invoke it.
func ReadVaillantScanID(ctx context.Context, bus ScanBus, source byte, target byte) (string, bool, error) {
	return readVaillantScanID(ctx, bus, source, target)
}

func readVaillantScanID(ctx context.Context, bus ScanBus, source byte, target byte) (string, bool, error) {
	if bus == nil {
		return "", false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	chunks := make([][]byte, 0, 4)
	for qq := byte(0x24); qq <= byte(0x27); qq++ {
		request := protocol.Frame{
			Source:    source,
			Target:    target,
			Primary:   vaillantPrimary,
			Secondary: vaillantScanIDSecondary,
			Data:      []byte{qq},
		}
		response, err := bus.Send(ctx, request)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return "", false, err
			}
			if errors.Is(err, context.DeadlineExceeded) {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return "", false, ctxErr
				}
				return "", false, nil
			}
			return "", false, nil
		}
		if response == nil {
			return "", false, nil
		}
		if len(response.Data) == 0 {
			return "", false, nil
		}
		chunks = append(chunks, append([]byte(nil), response.Data...))
	}

	statusRaw := make([]byte, 0, 32)
	statusOK := true
	for _, chunk := range chunks {
		if len(chunk) != 9 || chunk[0] != 0x00 {
			statusOK = false
			break
		}
		statusRaw = append(statusRaw, chunk[1:]...)
	}
	if statusOK {
		trimmed := trimScanIDBytes(statusRaw)
		if len(trimmed) > 0 {
			formatted := formatVaillantSerial(string(trimmed))
			if formatted != "" {
				return formatted, true, nil
			}
		}
	}

	fullRaw := make([]byte, 0, 36)
	for _, chunk := range chunks {
		fullRaw = append(fullRaw, normalizeScanIDChunk(chunk)...)
	}

	trimmed := trimScanIDBytes(fullRaw)
	if len(trimmed) == 0 {
		return "", false, nil
	}

	formatted := formatVaillantSerial(string(trimmed))
	if formatted == "" {
		return "", false, nil
	}
	return formatted, true, nil
}

func normalizeScanIDChunk(chunk []byte) []byte {
	if len(chunk) == 9 && chunk[0] == 0x00 {
		return chunk[1:]
	}
	return chunk
}

func trimScanIDBytes(data []byte) []byte {
	start := 0
	for start < len(data) {
		first := data[start]
		if first == 0x00 || first == 0x20 || first == 0xFF {
			start++
			continue
		}
		break
	}

	end := len(data)
	for end > start {
		last := data[end-1]
		if last == 0x00 || last == 0x20 || last == 0xFF {
			end--
			continue
		}
		break
	}
	return data[start:end]
}

func formatVaillantSerial(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) < 28 {
		return raw
	}
	candidate := raw[:28]
	for i := 0; i < 26; i++ {
		if candidate[i] < '0' || candidate[i] > '9' {
			return raw
		}
	}
	return fmt.Sprintf(
		"%s-%s-%s-%s-%s-%s-%s",
		candidate[0:2],
		candidate[2:4],
		candidate[4:6],
		candidate[6:16],
		candidate[16:20],
		candidate[20:26],
		candidate[26:28],
	)
}

func shouldSkipScanError(err error) bool {
	return errors.Is(err, ebuserrors.ErrNoSuchDevice) ||
		errors.Is(err, ebuserrors.ErrTimeout) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ebuserrors.ErrNACK) ||
		errors.Is(err, ebuserrors.ErrCRCMismatch) ||
		errors.Is(err, errScanResponsePayload)
}

func shouldRetryScanError(err error) bool {
	return errors.Is(err, ebuserrors.ErrTimeout) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ebuserrors.ErrCRCMismatch) ||
		errors.Is(err, errScanResponsePayload)
}

func dedupeScanTargets(targets []byte) []byte {
	if len(targets) == 0 {
		return nil
	}
	seen := make(map[byte]struct{}, len(targets))
	out := make([]byte, 0, len(targets))
	for _, target := range targets {
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		out = append(out, target)
	}
	return out
}

func isInitiatorCapableAddress(address byte) bool {
	return initiatorPartIndex(address&0x0F) > 0 && initiatorPartIndex((address&0xF0)>>4) > 0
}

func initiatorPartIndex(bits byte) byte {
	switch bits {
	case 0x0:
		return 1
	case 0x1:
		return 2
	case 0x3:
		return 3
	case 0x7:
		return 4
	case 0xF:
		return 5
	default:
		return 0
	}
}
