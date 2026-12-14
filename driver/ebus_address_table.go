package driver

import (
	"context"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AddressSlot describes an address observed or registered on the bus.
type AddressSlot struct {
	Addr              byte
	Role              string
	DiscoverySource   string
	VerificationState string
	PriorityTier      protocol.SourceAddressPriorityIndex
	FreeUse           bool
	RegistrySlot      *registry.AddressSlot
}

// CanonicalAddressView combines a canonical address with its discovery state.
type CanonicalAddressView struct {
	Address           byte
	Role              string
	PeerAddress       byte
	PriorityTier      protocol.SourceAddressPriorityIndex
	FreeUse           bool
	Description       string
	Observed          bool
	DiscoverySource   string
	VerificationState string
}

// CanonicalAddressTableSnapshot returns both faces of each canonical pair.
func (t *AddressTable) CanonicalAddressTableSnapshot() []CanonicalAddressView {
	if t == nil {
		return nil
	}
	rows := protocol.SourceAddressTableRows()
	out := make([]CanonicalAddressView, 0, len(rows)*2)
	for _, row := range rows {
		out = append(out,
			t.canonicalAddressView(row.Source, "initiator", row.Companion, string(row.CanonicalDescription), row.PriorityIndex, row.FreeUse),
			t.canonicalAddressView(row.Companion, "target", row.Source, string(row.CanonicalDescription), row.PriorityIndex, row.FreeUse),
		)
	}
	return out
}

func (t *AddressTable) canonicalAddressView(addr byte, role string, peer byte, desc string, tier protocol.SourceAddressPriorityIndex, free bool) CanonicalAddressView {
	view := CanonicalAddressView{
		Address:           addr,
		Role:              role,
		PeerAddress:       peer,
		PriorityTier:      tier,
		FreeUse:           free,
		Description:       desc,
		DiscoverySource:   "never_observed",
		VerificationState: "never_observed",
	}
	if slot, ok := t.Lookup(addr); ok && slot != nil {
		view.Observed = true
		if slot.DiscoverySource != "" {
			view.DiscoverySource = slot.DiscoverySource
		}
		if slot.VerificationState != "" {
			view.VerificationState = slot.VerificationState
		}
	}
	return view
}

func canonicalSlotMetadata(addr byte) (protocol.SourceAddressPriorityIndex, bool) {
	source := addr
	if !protocol.IsCanonicalSource(source) {
		canonicalSource, ok := protocol.SourceOfCompanion(addr)
		if !ok {
			return "", false
		}
		source = canonicalSource
	}
	tier, ok := protocol.SourceTier(source)
	if !ok {
		return "", false
	}
	free, _ := protocol.IsFreeUseSource(source)
	return tier, free
}

func projectDiscoverySourceLabel(source registry.DiscoverySource) string {
	switch source {
	case registry.DiscoverySourcePassiveObserved:
		return runtimeSourcePassiveObserved
	case registry.DiscoverySourceStaticSeed:
		return "static_seed"
	case registry.DiscoverySourceActiveConfirmed:
		return "active_confirmed"
	}
	return ""
}

func projectVerificationStateLabel(state registry.VerificationState) string {
	switch state {
	case registry.VerificationStateCandidate:
		return "candidate"
	case registry.VerificationStateCorroborated:
		return "corroborated"
	case registry.VerificationStateIdentityConfirmed:
		return "identity_confirmed"
	}
	return ""
}

// AddressTable projects passive, seeded and active addresses from a device registry.
type AddressTable struct {
	reg *registry.DeviceRegistry

	slotsMu sync.RWMutex
	slots   map[byte]*AddressSlot
}

// NewAddressTable wraps a device registry.
func NewAddressTable(regs ...*registry.DeviceRegistry) *AddressTable {
	var reg *registry.DeviceRegistry
	if len(regs) > 0 {
		reg = regs[0]
	}
	if reg == nil {
		reg = registry.NewDeviceRegistry(nil)
	}
	return &AddressTable{
		reg:   reg,
		slots: make(map[byte]*AddressSlot),
	}
}

// Lookup returns the slot at addr with its current registry labels.
func (t *AddressTable) Lookup(addr byte) (*AddressSlot, bool) {
	if t == nil {
		return nil, false
	}

	t.slotsMu.RLock()
	cached, hit := t.slots[addr]
	t.slotsMu.RUnlock()

	if hit && cached != nil {
		if t.reg != nil {
			if snap, snapOK := t.reg.LookupSlotSnapshot(addr); snapOK {
				view := *cached
				view.DiscoverySource = projectDiscoverySourceLabel(snap.DiscoverySource)
				view.VerificationState = projectVerificationStateLabel(snap.VerificationState)
				return &view, true
			}
		}
		return cached, true
	}

	if t.reg != nil {
		if snap, ok := t.reg.LookupSlotSnapshot(addr); ok {
			role := ""
			switch snap.Role {
			case registry.SlotRoleMaster:
				role = "initiator"
			case registry.SlotRoleSlave:
				role = "target"
			}
			tier, free := canonicalSlotMetadata(addr)

			regSlot, _ := t.reg.LookupSlot(addr)
			return &AddressSlot{
				Addr:              addr,
				Role:              role,
				DiscoverySource:   projectDiscoverySourceLabel(snap.DiscoverySource),
				VerificationState: projectVerificationStateLabel(snap.VerificationState),
				PriorityTier:      tier,
				FreeUse:           free,
				RegistrySlot:      regSlot,
			}, true
		}
	}
	return nil, false
}

const passiveCompanionCorroborationInterval = 5 * time.Second

// RuntimeStateObserver receives an eligible passive observation synchronously.
type RuntimeStateObserver func(addr byte, observedAt time.Time, source string)

type addressObservation struct {
	PositiveACKCount int
	FirstPositiveAt  time.Time
}

type addressTableSelf struct {
	source, companion byte
}

func (own addressTableSelf) contains(addr byte) bool {
	return addr == own.source || (own.companion != 0 && addr == own.companion)
}

// AddressTableInserter consumes classified passive events serially.
type AddressTableInserter struct {
	table                     *AddressTable
	self                      addressTableSelf
	corroborationInterval     time.Duration
	observationsByAddr        map[byte]addressObservation
	enrichmentRefreshFn       func()
	enrichmentIdentityProbeFn func(byte)
	runtimeStateObserver      RuntimeStateObserver
}

func newAddressTableInserter(table *AddressTable, source, companion byte) *AddressTableInserter {
	return &AddressTableInserter{
		table:                 table,
		self:                  addressTableSelf{source, companion},
		corroborationInterval: passiveCompanionCorroborationInterval,
		observationsByAddr:    make(map[byte]addressObservation),
	}
}

// BackfillUnidentifiedAddresses queues identity probes for existing unidentified devices.
func (i *AddressTableInserter) BackfillUnidentifiedAddresses() {
	if i == nil || i.enrichmentIdentityProbeFn == nil || i.table == nil || i.table.reg == nil {
		return
	}
	i.table.reg.IterateSnapshots(func(snap registry.DeviceEntrySnapshot) bool {
		if snap.Manufacturer != "" && (snap.Manufacturer != "Vaillant" || snap.SerialNumber != "") {
			return true
		}
		for _, addr := range snap.Addresses {
			if !i.self.contains(addr) {
				i.enrichmentIdentityProbeFn(addr)
			}
		}
		return true
	})
}

// OnPassiveClassifiedEvent updates the table using complete acknowledged exchanges and corroborated broadcasts.
func (i *AddressTableInserter) OnPassiveClassifiedEvent(event engine.PassiveClassifiedEvent) {
	if i == nil || i.table == nil || i.table.reg == nil {
		return
	}
	if event.Kind == engine.PassiveClassifiedEventBroadcastFrame {
		i.handleBroadcastFrameEvent(event)
		return
	}
	corr := event.ACKCorrelation
	if event.Kind != engine.PassiveClassifiedEventTransaction || !corr.CompleteRequest ||
		corr.Correlator != engine.PassiveACKCorrelatorM2A || corr.Position != engine.PassiveACKPositionRequestACK ||
		corr.Byte != protocol.SymbolAck {
		return
	}

	source, target := event.Request.Source, event.Request.Target
	if i.self.contains(source) {
		return
	}
	i.maybeInsert(source, "initiator", event.ObservedAt)
	if source == 0xFF {
		return
	}
	if target != source {
		i.maybeInsert(target, "target", event.ObservedAt)
	}
	companion, ok := protocol.CompanionOfSource(source)
	if !ok || i.self.contains(companion) || event.ObservedAt.IsZero() {
		return
	}
	witnessAdmitted := false
	if i.observationsByAddr[source].PositiveACKCount < 2 {
		witnessAdmitted = i.admitCompanionWithIdentityWitness(source, target, event.ObservedAt)
	}
	if i.recordQualifyingPositiveObservation(source, event.ObservedAt) && !witnessAdmitted && companion != target {
		i.maybeInsert(companion, "target", event.ObservedAt)
	}
}

func (i *AddressTableInserter) recordQualifyingPositiveObservation(source byte, observedAt time.Time) bool {
	if observedAt.IsZero() {
		return false
	}
	observation := i.observationsByAddr[source]
	if observation.PositiveACKCount == 0 {
		i.observationsByAddr[source] = addressObservation{PositiveACKCount: 1, FirstPositiveAt: observedAt}
		return false
	}
	if observation.PositiveACKCount >= 2 {
		return true
	}
	if observedAt.Sub(observation.FirstPositiveAt) < i.corroborationInterval {
		return false
	}
	observation.PositiveACKCount = 2
	i.observationsByAddr[source] = observation
	return true
}

func (i *AddressTableInserter) admitCompanionWithIdentityWitness(source, target byte, observedAt time.Time) bool {
	companion, admitted := i.table.reg.AdmitPassiveCompanionWithCurrentQualifiedIdentityWitness(source, observedAt)
	if !admitted {
		return false
	}
	if companion != target {
		i.reportObservation(companion, observedAt)
	}
	log.Printf("address_table_inserter companion_admitted addr=0x%02X source=0x%02X evidence=identity_witness admitted_src=0x%02X observed_at=%s",
		companion, source, i.self.source, observedAt.Format(time.RFC3339Nano))
	i.enrichNewSlot(companion)
	return true
}

func (i *AddressTableInserter) handleBroadcastFrameEvent(event engine.PassiveClassifiedEvent) {
	source := event.Request.Source
	if !event.HasRequest || event.FrameType != protocol.FrameTypeBroadcast || event.Request.Target != protocol.AddressBroadcast ||
		i.self.contains(source) || !protocol.IsCanonicalSource(source) ||
		!i.recordQualifyingPositiveObservation(source, event.ObservedAt) {
		return
	}
	i.maybeInsert(source, "initiator", event.ObservedAt)
	if companion, ok := protocol.CompanionOfSource(source); ok {
		i.maybeInsert(companion, "target", event.ObservedAt)
	}
}

func (i *AddressTableInserter) reportObservation(addr byte, observedAt time.Time) {
	if i.runtimeStateObserver != nil {
		i.runtimeStateObserver(addr, observedAt, runtimeSourcePassiveObserved)
	}
}

func (i *AddressTableInserter) maybeInsert(addr byte, role string, observedAt time.Time) {
	if i.self.contains(addr) || addr == protocol.AddressBroadcast {
		return
	}
	i.reportObservation(addr, observedAt)
	slotRole := registry.SlotRoleSlave
	if role == "initiator" {
		slotRole = registry.SlotRoleMaster
	}
	if _, exists := i.table.Lookup(addr); exists {
		i.table.reg.RefreshSlotPassiveObservation(addr, slotRole, observedAt)
		i.maybeAliasCanonicalCompanion(addr)
		if i.enrichmentIdentityProbeFn != nil {
			i.enrichmentIdentityProbeFn(addr)
		}
		return
	}

	i.table.reg.RegisterPassiveObserved(registry.DeviceInfo{Address: addr}, slotRole, observedAt)
	registrySlot, _ := i.table.reg.LookupSlot(addr)
	tier, free := canonicalSlotMetadata(addr)
	i.table.slotsMu.Lock()
	i.table.slots[addr] = &AddressSlot{
		Addr:              addr,
		Role:              role,
		DiscoverySource:   runtimeSourcePassiveObserved,
		VerificationState: "corroborated",
		PriorityTier:      tier,
		FreeUse:           free,
		RegistrySlot:      registrySlot,
	}
	i.table.slotsMu.Unlock()
	log.Printf("address_table_inserter insert addr=0x%02X role=%s admitted_src=0x%02X observed_at=%s",
		addr, role, i.self.source, observedAt.Format(time.RFC3339Nano))
	i.enrichNewSlot(addr)
}

func (i *AddressTableInserter) enrichNewSlot(addr byte) {
	if i.enrichmentRefreshFn != nil {
		i.enrichmentRefreshFn()
	}
	i.maybeAliasCanonicalCompanion(addr)
	if i.enrichmentIdentityProbeFn != nil {
		i.enrichmentIdentityProbeFn(addr)
	}
}

func (i *AddressTableInserter) maybeAliasCanonicalCompanion(addr byte) {
	companion, ok := protocol.Companion(addr)
	if !ok || i.self.contains(companion) {
		return
	}
	entry, exists := i.table.reg.LookupEntrySnapshot(companion)
	if !exists || SnapshotContainsAddress(entry, addr) {
		return
	}
	if err := i.table.reg.AliasAddresses(addr, companion); err != nil {
		log.Printf("address_table_inserter alias_failed addr=0x%02X companion=0x%02X err=%v", addr, companion, err)
		return
	}
	log.Printf("address_table_inserter alias addr=0x%02X companion=0x%02X", addr, companion)
}

// SnapshotContainsAddress reports whether an address is among the entry's faces.
func SnapshotContainsAddress(snap registry.DeviceEntrySnapshot, addr byte) bool {
	return slices.Contains(snap.Addresses, addr)
}

// SnapshotTargetAddressForRouting prefers a target face over the display address.
func SnapshotTargetAddressForRouting(snap registry.DeviceEntrySnapshot) byte {
	if addr, ok := snap.AddressByRole(registry.SlotRoleSlave); ok {
		return addr
	}
	return snap.PrimaryDisplayAddress()
}

// AttachRuntimeStateObserver sets the passive presence callback before Start.
// The callback must return before Stop can join the observer.
func (f *Factory) AttachRuntimeStateObserver(key semdriver.InstanceKey, observer RuntimeStateObserver) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.started {
		return fmt.Errorf("instance %q already started", key)
	}
	built.addressObserver = observer
	return nil
}

// AddressTable returns the running instance's address table.
func (f *Factory) AddressTable(key semdriver.InstanceKey) (*AddressTable, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil || built.addressTable == nil {
		return nil, fmt.Errorf("instance %q has no running address table", key)
	}
	return built.addressTable, nil
}

func (i *instance) withAddressTable(hooks startupSourceHooks) startupSourceHooks {
	if i.addressTable == nil {
		return hooks
	}
	notify := hooks.admitted
	hooks.admitted = func(source, companion byte, method string) {
		i.mu.Lock()
		if i.addressTableDone == nil {
			i.startAddressTableLocked(source, companion)
		}
		i.mu.Unlock()
		if notify != nil {
			notify(source, companion, method)
		}
	}
	return hooks
}

func (i *instance) startAddressTableLocked(source, companion byte) {
	if i.cancel == nil || i.addressTable == nil || i.passive == nil || i.admissionState != "active" {
		return
	}
	acquired := i.acquired
	// The admitted queues compare the generation context itself.
	var noCaller context.Context
	admission, _ := acquired.AdmissionContext(noCaller)
	if admission == nil || admission.Err() != nil {
		return
	}
	sub, err := i.passive.reconstructor.Subscribe("address_table_inserter", engine.PassiveSubscriberNonCritical, 0)
	if err != nil {
		log.Printf("address_table_inserter subscribe failed: %v", err)
		return
	}
	if companion == 0 {
		companion, _ = protocol.CompanionOfSource(source)
	}
	inserter := newAddressTableInserter(i.addressTable, source, companion)
	inserter.runtimeStateObserver = i.addressObserver
	if inserter.runtimeStateObserver == nil && i.runtimeState != nil {
		inserter.runtimeStateObserver = i.runtimeState.RefreshKnownBusMemberPresence
	}
	bootstrap := i.ownedBootstrapFor(i.runCtx)
	initialDiscovery := !i.stepped.enabled && !i.holdPolling && i.busAdmission.state != "degraded"
	done := make(chan struct{})
	previous := i.addressTableDone
	i.addressTableDone = done
	go func() {
		defer close(done)
		defer sub.Close()
		if previous != nil {
			<-previous
		}
		inserter.run(admission, sub.Events(), bootstrap, initialDiscovery, func() {
			acquired.EnqueueAdmittedDiscoveryRefresh(admission)
		}, func(addr byte) {
			acquired.EnqueueAdmittedAddressIdentityProbe(admission, addr)
		})
	}()
}

func (i *AddressTableInserter) run(admission context.Context, events <-chan engine.PassiveClassifiedEvent, bootstrap ownedBootstrap, initialDiscovery bool, refresh func(), probe func(byte)) {
	ready := bootstrap.ready
	pendingRefresh := false
	i.enrichmentRefreshFn = func() {
		if bootstrap.available() && admission.Err() == nil {
			pendingRefresh = false
			refresh()
		} else {
			pendingRefresh = true
		}
	}
	for bootstrap.ctx.Err() == nil && admission.Err() == nil {
		select {
		case <-bootstrap.ctx.Done():
			return
		case <-bootstrap.stopping:
			return
		case <-bootstrap.lost:
			return
		case <-bootstrap.busDone:
			return
		case <-admission.Done():
			return
		case <-ready:
			ready = nil
			if bootstrap.available() && admission.Err() == nil {
				if pendingRefresh && !initialDiscovery {
					refresh()
				}
				i.enrichmentIdentityProbeFn = func(addr byte) {
					if bootstrap.available() && admission.Err() == nil {
						probe(addr)
					}
				}
				i.BackfillUnidentifiedAddresses()
			}
		case event, open := <-events:
			if !open {
				return
			}
			if bootstrap.ctx.Err() == nil && admission.Err() == nil {
				i.OnPassiveClassifiedEvent(event)
			}
		}
	}
}
