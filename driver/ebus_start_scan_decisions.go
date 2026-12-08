package driver

import (
	"context"
	"errors"
	"expvar"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

const (
	startupScanMaxUnconfirmedPasses      = 5
	proxyObserveFirstStartupSource  byte = 0xF7
)

var semanticBusCollisionsTotal = sync.OnceValue(func() *expvar.Int {
	const name = "semantic_bus_collisions_total"
	if counter, ok := expvar.Get(name).(*expvar.Int); ok {
		return counter
	}
	return expvar.NewInt(name)
})

type timeoutBus struct {
	bus     registry.ScanBus
	timeout time.Duration
}

func (b *timeoutBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if b == nil || b.bus == nil {
		return nil, fmt.Errorf("scan timeout bus missing")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if b.timeout <= 0 {
		return b.bus.Send(ctx, frame)
	}
	if deadline, ok := ctx.Deadline(); ok {
		if time.Until(deadline) <= b.timeout {
			return b.bus.Send(ctx, frame)
		}
	}
	ctxTimeout, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.bus.Send(ctxTimeout, frame)
}

type scanStats struct {
	ok         int
	timeouts   int
	collisions int
	nacks      int
	crcErrors  int
	otherErrs  int
}

const scanAttemptLogCap = 8

type scanAttemptLog struct {
	source    byte
	target    byte
	resClass  string
	duration  time.Duration
	errStr    string
	probeKind string
	txnClass  string

	txnIDBefore  uint64
	txnIDAfter   uint64
	writePrefix  string
	readPrefix   string
	resultErrMsg string
}

const scanPrefixHexCap = 16

type activeTxnClassifier interface {
	LastTxnClass() string
}

type activeTxnSnapshotter interface {
	ActiveTxnSnapshotForScan() (id uint64, writePrefix []byte, readPrefix []byte, class string)
}

func hexN(b []byte, n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("%X", b[:min(n, len(b))])
}

type statsBus struct {
	bus        registry.ScanBus
	stats      scanStats
	source     byte
	attempts   []scanAttemptLog
	total      int
	classifier activeTxnClassifier
}

const maxErrStrLen = 96

func truncateErr(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	if len(s) > maxErrStrLen {
		return s[:maxErrStrLen] + "..."
	}
	return s
}

func scanProbeKind(frame protocol.Frame) string {
	switch {
	case frame.Primary == 0x07 && frame.Secondary == 0x04:
		return "scan_07_04"
	case frame.Primary == 0xB5 && frame.Secondary == 0x09:
		return "b509_identity"
	case frame.Primary == 0xB5 && frame.Secondary == 0x24:
		return "b524_register"
	default:
		return "other"
	}
}

func classifyScanErr(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ebuserrors.ErrTimeout) || errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ebuserrors.ErrBusCollision):
		return "collision"
	case errors.Is(err, ebuserrors.ErrNACK):
		return "nack"
	case errors.Is(err, ebuserrors.ErrCRCMismatch):
		return "crc"
	default:
		return "other"
	}
}

func (b *statsBus) Send(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if b == nil || b.bus == nil {
		return nil, fmt.Errorf("scan stats bus missing")
	}
	b.total++

	var (
		snap            activeTxnSnapshotter
		preID           uint64
		haveSnapshotter bool
	)
	if b.classifier != nil {
		if snap, haveSnapshotter = b.classifier.(activeTxnSnapshotter); haveSnapshotter {
			preID, _, _, _ = snap.ActiveTxnSnapshotForScan()
		}
	}

	start := time.Now()
	response, err := b.bus.Send(ctx, frame)
	dur := time.Since(start)

	class := classifyScanErr(err)
	switch class {
	case "ok":
		b.stats.ok++
	case "timeout":
		b.stats.timeouts++
	case "collision":
		b.stats.collisions++
		counter := semanticBusCollisionsTotal()
		counter.Add(1)
		log.Printf("semantic_bus_collision total=%d", counter.Value())
	case "nack":
		b.stats.nacks++
	case "crc":
		b.stats.crcErrors++
	default:
		b.stats.otherErrs++
	}

	entry := scanAttemptLog{
		source:    b.source,
		target:    frame.Target,
		resClass:  class,
		duration:  dur,
		errStr:    truncateErr(err),
		probeKind: scanProbeKind(frame),
	}
	if err != nil {
		entry.resultErrMsg = err.Error()
	}
	if haveSnapshotter {
		postID, wp, rp, cls := snap.ActiveTxnSnapshotForScan()
		entry.txnIDBefore = preID
		entry.txnIDAfter = postID
		entry.writePrefix = hexN(wp, scanPrefixHexCap/2)
		entry.readPrefix = hexN(rp, scanPrefixHexCap/2)
		entry.txnClass = cls
	} else if b.classifier != nil {
		entry.txnClass = b.classifier.LastTxnClass()
	}
	if len(b.attempts) < scanAttemptLogCap {
		b.attempts = append(b.attempts, entry)
	} else if class != "ok" {
		for i, existing := range b.attempts {
			if existing.resClass == "ok" {
				b.attempts[i] = entry
				break
			}
		}
	}
	return response, err
}

func (b *statsBus) logPassDiagnostics(sourceMode string, targetCount int, passTimeout time.Duration) {
	if b == nil {
		return
	}
	log.Printf(
		"startup scan pass: source=0x%02X sourceMode=%s targets=%d passTimeout=%s attempts=%d",
		b.source, sourceMode, targetCount, passTimeout, b.total,
	)
	for i, a := range b.attempts {
		if a.resClass == "ok" {
			log.Printf(
				"startup scan attempt %d/%d: src=0x%02X tgt=0x%02X probe=%s result=ok dur=%s txnClass=%s txnIDs=%d->%d wp=%s rp=%s",
				i+1, len(b.attempts), a.source, a.target, a.probeKind, a.duration,
				a.txnClass, a.txnIDBefore, a.txnIDAfter, a.writePrefix, a.readPrefix,
			)
		} else {
			log.Printf(
				"startup scan attempt %d/%d: src=0x%02X tgt=0x%02X probe=%s result=%s dur=%s txnClass=%s txnIDs=%d->%d wp=%s rp=%s err=%q",
				i+1, len(b.attempts), a.source, a.target, a.probeKind, a.resClass, a.duration,
				a.txnClass, a.txnIDBefore, a.txnIDAfter, a.writePrefix, a.readPrefix, a.errStr,
			)
		}
	}
}

func (b *statsBus) logStats() {
	log.Printf(
		"startup scan stats: ok=%d timeouts=%d collisions=%d nacks=%d crc=%d other=%d",
		b.stats.ok, b.stats.timeouts, b.stats.collisions, b.stats.nacks, b.stats.crcErrors, b.stats.otherErrs,
	)
}

func startupScanWithFullRangeGuard(ctx context.Context, bus registry.ScanBus, reg *registry.DeviceRegistry, source byte, targets []byte, admissionPath engine.TransportSourceSelectionPath, _, _ bool) ([]registry.DeviceEntry, error) {
	if admissionPath == engine.TransportSourceSelectionCapable {
		if len(targets) == 0 {
			return nil, fmt.Errorf("source selection: active probe requires explicit bounded targets")
		}
		return registry.ScanDirected(ctx, bus, reg, source, targets)
	}
	return registry.Scan(ctx, bus, reg, source, targets)
}

func isBoundedTargetsRequiredError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "active probe requires explicit bounded targets")
}

func aliasCanonicalCompanionsForDevices(reg *registry.DeviceRegistry, devices []registry.DeviceEntry) {
	if reg == nil || len(devices) == 0 {
		return
	}
	for _, entry := range devices {
		if entry == nil {
			continue
		}
		for _, addr := range entry.Addresses() {
			companion, ok := protocol.Companion(addr)
			if !ok {
				continue
			}
			if entryContainsAddress(entry, companion) {
				continue
			}
			if err := reg.AliasAddresses(companion, addr); err != nil {
				log.Printf("startup scan: alias canonical companion 0x%02X↔0x%02X failed: %v", companion, addr, err)
				continue
			}
			log.Printf("startup scan: aliased canonical companion 0x%02X↔0x%02X (mfr=%q devID=%q)",
				companion, addr, entry.Manufacturer(), entry.DeviceID())
		}
	}
}

func entryContainsAddress(entry registry.DeviceEntry, addr byte) bool {
	return entry != nil && slices.Contains(entry.Addresses(), addr)
}

func shouldStopDiscoveryScan(total int, confirmationPending bool, confirmationSatisfied bool, confirmationFallbackExhausted bool) bool {
	if total == 0 {
		return false
	}
	if confirmationFallbackExhausted {
		return true
	}
	if confirmationPending && !confirmationSatisfied {
		return false
	}
	return true
}

func sourceAdmissionProbeSatisfied(sourceSelectionActiveAdmission bool, activeConfirmed bool, confirmationSatisfied bool) bool {
	if confirmationSatisfied {
		return true
	}
	return sourceSelectionActiveAdmission && activeConfirmed
}

func shouldStopSourceAdmissionScan(sourceSelectionActiveAdmission bool, activeConfirmed bool, total int, confirmationPending bool, confirmationSatisfied bool, confirmationFallbackExhausted bool) bool {
	if sourceAdmissionProbeSatisfied(sourceSelectionActiveAdmission, activeConfirmed, confirmationSatisfied) {
		return true
	}
	return shouldStopDiscoveryScan(total, confirmationPending, confirmationSatisfied, confirmationFallbackExhausted)
}

func updateStartupScanConfirmationState(total int, imported int, confirmationPending bool, fullRangeRecoveryAttempted bool, confirmationSatisfied bool, requiresRootAwareConfirmation bool) (bool, bool) {
	if total == 0 || confirmationSatisfied {
		return false, false
	}
	if imported > 0 || confirmationPending || requiresRootAwareConfirmation {
		return true, fullRangeRecoveryAttempted
	}
	return false, fullRangeRecoveryAttempted
}

func startupScanConfirmationSatisfied(ctx context.Context, cfg owner.Config, reg *registry.DeviceRegistry, confirm func(context.Context, byte) bool, total int, activeConfirmation bool) bool {
	if total == 0 {
		return false
	}
	if startupScanHasVaillantInventory(reg) {
		return startupScanHasCoherentVaillantRoot(ctx, cfg, reg, confirm)
	}
	return activeConfirmation
}

func shouldRetryDiscoveryWithFullRange(ctx context.Context, cfg owner.Config, reg *registry.DeviceRegistry, confirm func(context.Context, byte) bool, usedRestrictedTargets, retryingFullRange bool) bool {
	if !usedRestrictedTargets || retryingFullRange || reg == nil {
		return false
	}
	admissionPath, _ := engine.ResolveSourceSelectionPath(cfg.TransportConfig.Protocol)
	if admissionPath == engine.TransportSourceSelectionCapable {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if !startupScanHasVaillantInventory(reg) {
		return false
	}
	return !startupScanHasCoherentVaillantRoot(ctx, cfg, reg, confirm)
}

func startupScanHasVaillantInventory(reg *registry.DeviceRegistry) bool {
	if reg == nil {
		return false
	}
	found := false
	reg.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		found = strings.EqualFold(entry.Manufacturer, "Vaillant")
		return !found
	})
	return found
}

func startupScanInventoryHasNoRegulatorIdentity(reg *registry.DeviceRegistry) bool {
	if reg == nil {
		return false
	}
	catalog, err := productids.LoadCatalog()
	if err != nil {
		return false
	}
	hasVaillant, classifiedNonRegulators := false, true
	reg.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		if !strings.EqualFold(entry.Manufacturer, "Vaillant") {
			return true
		}
		hasVaillant = true
		classifiedNonRegulators = catalog.ControllerCapability(extractPartNumberFromSerial(entry.SerialNumber)) == productids.ControllerNone
		return classifiedNonRegulators
	})
	return hasVaillant && classifiedNonRegulators
}

func startupScanHasCoherentVaillantRoot(ctx context.Context, cfg owner.Config, reg *registry.DeviceRegistry, confirm func(context.Context, byte) bool) bool {
	if reg == nil || confirm == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	targets, deviceCount := startupScanRootTargets(reg, cfg.ScanSource, cfg.StartupCompanionTarget)
	const capabilityProbeCount, probeRetryCount = 2, 3
	perProbe := max(cfg.SemanticRequestTimeout, cfg.ScanRequestTimeout, 5*time.Second)
	timeout := perProbe * time.Duration(max(deviceCount, 1)*capabilityProbeCount*probeRetryCount+1)
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, target := range targets {
		if confirm(probeCtx, target) {
			log.Printf("semantic_b524_root_discovery address=0x%02x probed=%d", target, len(targets))
			return true
		}
	}
	return false
}

func startupScanRootTargets(reg *registry.DeviceRegistry, source, companion byte) ([]byte, int) {
	var targets []byte
	deviceCount := 0
	reg.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		deviceCount++
		target, ok := entry.AddressByRole(registry.SlotRoleSlave)
		if !ok {
			target = entry.PrimaryDisplayAddress()
		}
		if target != source && (companion == 0 || target != companion) {
			targets = append(targets, target)
		}
		return true
	})
	slices.Sort(targets)
	targets = slices.Compact(targets)
	if preferred, ok := slices.BinarySearch(targets, 0x15); ok {
		copy(targets[1:preferred+1], targets[:preferred])
		targets[0] = 0x15
	}
	return targets, deviceCount
}

func extractPartNumberFromSerial(serial string) string {
	serial = strings.TrimSpace(serial)
	if serial == "" {
		return ""
	}

	parts := strings.Split(serial, "-")
	if len(parts) >= 4 {
		partNumber := strings.TrimSpace(parts[3])
		if len(partNumber) == 10 && isAllDigits(partNumber) {
			return partNumber
		}
	}

	compact := make([]byte, 0, len(serial))
	for i := 0; i < len(serial); i++ {
		ch := serial[i]
		if (ch >= '0' && ch <= '9') || (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') {
			compact = append(compact, ch)
		}
	}
	if len(compact) >= 16 {
		candidate := string(compact[6:16])
		if len(candidate) == 10 && isAllDigits(candidate) {
			return candidate
		}
	}

	return ""
}

func isAllDigits(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return value != ""
}

func startupScanSourceMode(original byte, auto bool, resolved byte) string {
	if auto && original == 0x00 && resolved == proxyObserveFirstStartupSource {
		return "auto-proxy"
	}
	if auto {
		return "auto"
	}
	if original != 0x00 {
		return "configured"
	}
	return "default"
}

func startupProbeTargetsFromSelection(selection protocol.SourceAddressSelection) []byte {
	return sanitizeStartupProbeTargets(selection.Metrics.ObservedProbableTargets, selection.Source, selection.Companion)
}

func startupProbeTargetsForSelection(selection protocol.SourceAddressSelection) []byte {
	targets := startupProbeTargetsFromSelection(selection)
	if len(targets) > 0 {
		return targets
	}
	return sanitizeStartupProbeTargets([]byte{0x08, 0x15, 0x26}, selection.Source, selection.Companion)
}

func startupProbeTargets(cfg owner.Config, configured []byte) []byte {
	return sanitizeStartupProbeTargets(configured, cfg.ScanSource, cfg.StartupCompanionTarget)
}

func ebusdScanTargetCandidates(config engine.TransportConfig) []engine.TransportConfig {
	if config.Protocol != engine.TransportEbusdTCP {
		return nil
	}
	if !strings.EqualFold(config.Network, "tcp") || config.Address == "" {
		return nil
	}
	return []engine.TransportConfig{config}
}
