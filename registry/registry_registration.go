package registry

import "time"

// Register records an identification response for info.Address and returns
// the entry that address now resolves to. Fields left empty in info keep
// their stored values, and providers are matched against the merged result.
// A complete identity may join this address to another entry with the same
// identity, or split it from an entry whose identity differs; an incomplete
// one only refreshes the address's own entry. When info conflicts with a
// qualified identity bound elsewhere and the address already has an entry,
// that entry is returned unchanged; otherwise the slot is stamped as
// actively confirmed.
func (r *DeviceRegistry) Register(info DeviceInfo) DeviceEntry {
	return r.register(info, true)
}

func (r *DeviceRegistry) register(info DeviceInfo, direct bool) DeviceEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, retainedConflict := r.registerLocked(info)
	if retainedConflict {
		return entry
	}
	state := VerificationStateCandidate
	if canonicalPhysicalIdentity(info).isQualified() {
		state = VerificationStateIdentityConfirmed
	}
	r.observeAddressSlotLocked(info.Address, entry, DiscoverySourceActiveConfirmed, state)
	if state == VerificationStateIdentityConfirmed {
		r.confirmTopologyIdentitySlotsLocked(info.Address, entry)
	}
	r.syncEntryFacesLocked(entry)
	r.observationGeneration++
	r.reconcileQualifiedIdentityWitnessesLocked()
	if state == VerificationStateIdentityConfirmed {
		r.recordDirectQualifiedIdentityWitnessLocked(info, entry)
	}
	if !direct || (state != VerificationStateIdentityConfirmed &&
		(info.Manufacturer != "" || info.DeviceID != "" || info.SerialNumber != "")) {
		r.qualifiedWitnesses[info.Address].continuity = QualifiedIdentityContinuity{}
	}
	return entry
}

// confirmScanIdentity records a successful parsed directed 07/04 response as
// current-session confirmation of its responding face. 07/04 has no serial,
// so this deliberately does not alter Register's qualified-triple identity
// gate or identity index. Existing topology may propagate only while every
// traversed address still resolves to this entry.
//
// Scan calls this only after response validation, parsing, and optional serial
// enrichment have succeeded or the optional read has become unavailable.
func (r *DeviceRegistry) confirmScanIdentity(address byte) {
	r.mu.Lock()
	defer r.mu.Unlock()

	entry := r.entries[address]
	if entry == nil {
		return
	}
	r.observeAddressSlotLocked(address, entry, DiscoverySourceActiveConfirmed, VerificationStateIdentityConfirmed)
	r.confirmTopologyIdentitySlotsLocked(address, entry)
	r.syncEntryFacesLocked(entry)
	r.observationGeneration++
}

// registerLocked performs the core identity-merge / planes / projections /
// index work for an incoming DeviceInfo without stamping a discovery
// label on the AddressSlot. It is the primitive shared by the
// active-discovery path (Register, which stamps
// DiscoverySourceActiveConfirmed / VerificationStateIdentityConfirmed)
// and the static-seed path (RegisterStaticSeed, which stamps
// DiscoverySourceStaticSeed / VerificationStateCandidate).
//
// Lock contract: the caller MUST hold r.mu. registerLocked does NOT
// acquire the lock itself. This mirrors the file's existing *Locked
// suffix convention (observeAddressSlotLocked, ensureAddressSlotLocked,
// syncEntryFacesLocked, detachAddressLocked).
//
// Both callers are responsible for stamping the AddressSlot
// (observeAddressSlotLocked) and refreshing entry.Faces
// (syncEntryFacesLocked) after the call.
func (r *DeviceRegistry) registerLocked(info DeviceInfo) (*deviceEntry, bool) {
	incomingPhysical := canonicalPhysicalIdentity(info)
	incomingIdentityKey := incomingPhysical.key()
	planes := make([]Plane, 0)
	matched := make([]PlaneProvider, 0, len(r.providers))

	existingByAddress := r.entries[info.Address]
	incomingHasStableIdentity := incomingPhysical.isQualified()

	existingByIdentity := (*deviceEntry)(nil)
	identityCandidateConflict := false
	// Only a complete triple carried by this observation may select another
	// address group. Stored same-address LKG is useful local state, but it is
	// not incoming authority and must never be composed into a lookup key.
	if incomingIdentityKey != "" {
		existingByIdentity, identityCandidateConflict = admitIdentityCandidate(
			info, r.currentIdentityEntryLocked(incomingIdentityKey),
		)
	}
	// Contradictory qualified evidence must not alter an address group already
	// attached to the registry. In particular, do not re-stamp its provenance
	// as if the rejected observation had confirmed it.
	if identityCandidateConflict {
		r.qualifiedWitnesses[info.Address].continuity = QualifiedIdentityContinuity{}
		if existingByAddress != nil {
			return existingByAddress, true
		}
	}
	if existingByAddress != nil && !canMergeIdentity(info, existingByAddress.info) {
		r.qualifiedWitnesses[info.Address].continuity = QualifiedIdentityContinuity{}
	}

	entry := existingByIdentity
	if entry == nil {
		entry = existingByAddress
	}
	// Incomplete observations refresh only their existing local address group.
	// Even when a supplied triple member or model field disagrees, LKG may keep
	// omitted values locally, while the authority path below clears any
	// cross-address binding rather than composing a replacement identity. Only
	// a complete incoming triple may detach this address for a new identity.
	if entry == existingByAddress && existingByAddress != nil && incomingHasStableIdentity &&
		!canMergeIdentity(info, existingByAddress.info) {
		entry = nil
	}
	// A model signature cannot disband an already-evidenced alias group.
	// Keep it together while a later serial/MAC observation establishes
	// whether it belongs to another physical entry.
	if existingByAddress != nil && len(existingByAddress.addresses) > 1 &&
		entry != existingByAddress && !incomingHasStableIdentity &&
		compatibleAliasEnrichment(info, existingByAddress) {
		entry = existingByAddress
		existingByIdentity = nil
	}

	if existingByAddress != nil && existingByAddress != entry {
		if existingByIdentity != nil && isStableIdentityKey(incomingIdentityKey) &&
			compatibleAliasEnrichment(info, existingByAddress) &&
			compatibleAliasEnrichment(entry.info, existingByAddress) {
			r.mergeRegisteredAliasesLocked(entry, existingByAddress)
		} else {
			r.detachAddressLocked(existingByAddress, info.Address)
		}
	}

	if entry == nil {
		entry = &deviceEntry{
			primaryAddress: info.Address,
			addresses:      []byte{info.Address},
		}
		r.order = append(r.order, entry)
	} else if !containsAddress(entry.addresses, info.Address) {
		entry.addresses = append(entry.addresses, info.Address)
	}

	storedInfo := info
	if storedInfo.Manufacturer == "" {
		storedInfo.Manufacturer = entry.info.Manufacturer
	}
	preserveExistingDeviceID := existingByIdentity != nil && existingByIdentity != existingByAddress
	if preserveExistingDeviceID && entry.info.DeviceID != "" && storedInfo.DeviceID != entry.info.DeviceID {
		storedInfo.DeviceID = entry.info.DeviceID
	} else if storedInfo.DeviceID == "" {
		storedInfo.DeviceID = entry.info.DeviceID
	}
	if storedInfo.SoftwareVersion == "" {
		storedInfo.SoftwareVersion = entry.info.SoftwareVersion
	}
	if storedInfo.HardwareVersion == "" {
		storedInfo.HardwareVersion = entry.info.HardwareVersion
	}
	if storedInfo.SerialNumber == "" {
		storedInfo.SerialNumber = entry.info.SerialNumber
	}
	if storedInfo.MacAddress == "" {
		storedInfo.MacAddress = entry.info.MacAddress
	}
	storedInfo.Address = entry.primaryAddress
	physical := canonicalPhysicalIdentity(storedInfo)
	authorityKey := incomingIdentityKey
	if identityCandidateConflict {
		// Preserve the incumbent binding. The disputed observation remains
		// address-local until a later non-conflicting observation can use the
		// qualified identity candidate normally.
		authorityKey = ""
	} else if authorityKey == "" && preservesCurrentIdentityAuthority(info, entry) {
		// A wholly sparse refresh may retain an already-legitimate current
		// binding. A partial model/manufacturer/serial change cannot: although
		// LKG may keep the other fields in storedInfo, that composite was not
		// observed and is not cross-address authority.
		authorityKey = entry.identityKey
	}

	for _, provider := range r.providers {
		if provider.Match(storedInfo) {
			matched = append(matched, provider)
			planes = append(planes, provider.CreatePlanes(storedInfo)...)
		}
	}

	projections := make([]Projection, 0)
	for _, provider := range matched {
		projectionProvider, ok := provider.(ProjectionProvider)
		if !ok {
			continue
		}
		projections = append(projections, projectionProvider.CreateProjections(storedInfo, planes)...)
	}

	index, projectionErr := BuildCanonicalIndex(projections)
	if projectionErr != nil {
		projections = nil
	}

	entry.info = storedInfo
	entry.physical = physical
	entry.planes = planes
	entry.projections = projections
	entry.index = index
	entry.indexErr = projectionErr

	// A complete current observation may rotate any triple member. The shared
	// publisher retires older bindings and refuses to overwrite a conflicting
	// current owner. Partial observations can preserve only an unchanged
	// existing authority, never a retained-field composite.
	r.publishCurrentIdentityBindingLocked(entry, authorityKey)
	r.entries[info.Address] = entry

	return entry, false
}

// RegisterStaticSeed plants identity for an address known from a
// product taxonomy table BEFORE any wire traffic has been observed.
// Mirrors Register's identity-merge behavior but stamps the AddressSlot
// with DiscoverySourceStaticSeed / VerificationStateCandidate so the
// observability surface (`/metrics`, MCP `bus.summary.get`,
// address-table snapshots) correctly shows the slot's provenance as a
// pre-known seed rather than active confirmation.
//
// Later passive or active observation retains StaticSeed as this face's
// original native source. VerificationState advances independently from
// Candidate through Corroborated to IdentityConfirmed when evidence permits.
//
// Single lock acquisition — composes registerLocked, then the
// shared static-seed stamping primitive, then syncEntryFacesLocked.
func (r *DeviceRegistry) RegisterStaticSeed(info DeviceInfo, role SlotRole, seededAt time.Time) DeviceEntry {
	r.mu.Lock()
	defer r.mu.Unlock()

	entry, retainedConflict := r.registerLocked(info)
	if retainedConflict {
		return entry
	}
	slot := r.ensureAddressSlotLocked(info.Address)
	slot.Device = entry
	r.markSlotStaticSeedLocked(slot, role, seededAt)
	r.syncEntryFacesLocked(entry)
	r.observationGeneration++
	r.reconcileQualifiedIdentityWitnessesLocked()
	return entry
}

// confirmTopologyIdentitySlotsLocked promotes only faces joined to address by
// explicit source-target or canonical-companion topology evidence. Qualified
// identity membership alone is deliberately insufficient: it can join two
// independently observed addresses, whose static or passive provenance must
// remain per-face until each is observed in the current session.
//
// The caller has just stamped address as identity-confirmed and holds r.mu.
// Traverse only topology edges whose endpoints still resolve to entry, so a
// later identity split cannot let stale topology evidence promote another
// device's face.
func (r *DeviceRegistry) confirmTopologyIdentitySlotsLocked(address byte, entry *deviceEntry) {
	if entry == nil {
		return
	}
	seen := map[byte]struct{}{address: {}}
	pending := []byte{address}
	for len(pending) > 0 {
		current := pending[0]
		pending = pending[1:]
		if r.entries[current] != entry {
			continue
		}
		slot := r.ensureAddressSlotLocked(current)
		if slot.VerificationState < VerificationStateIdentityConfirmed {
			slot.VerificationState = VerificationStateIdentityConfirmed
		}
		for companion := range r.topology[current] {
			if _, ok := seen[companion]; ok || r.entries[companion] != entry {
				continue
			}
			seen[companion] = struct{}{}
			pending = append(pending, companion)
		}
	}
}

// MarkSlotStaticSeed updates an AddressSlot for an address known from
// a product taxonomy seed table, mirroring MarkSlotPassiveObserved
// (lock discipline, independent verification progression, idempotence) but
// stamping DiscoverySourceStaticSeed / VerificationStateCandidate.
//
// SCOPE: this API only mutates the AddressSlot. It does NOT attach
// the slot to a device entry; if `slot.Device` is nil at call time
// it stays nil, the address is NOT added to `r.entries`, and the
// device's `addresses` / `Faces` lists are NOT updated. Therefore:
//
//   - To plant a NEW seeded address with identity attached, use
//     RegisterStaticSeed (which composes registerLocked + this
//     stamp). Each face that should appear in `Lookup` /
//     `AddressByRole` needs its own RegisterStaticSeed call; the
//     identity-merge in registerLocked joins them when DeviceInfo
//     identity matches, or they can be aliased post-hoc via
//     AliasAddresses.
//
//   - MarkSlotStaticSeed records static provenance only for a previously
//     unknown slot. It never rewrites an existing native discovery source,
//     even when later taxonomy knowledge is available.
//
// Idempotent. Re-calling on an established slot retains its discovery source
// and may only advance VerificationState when the existing state is below
// Candidate.
func (r *DeviceRegistry) MarkSlotStaticSeed(address byte, role SlotRole, seededAt time.Time) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	slot := r.ensureAddressSlotLocked(address)
	r.markSlotStaticSeedLocked(slot, role, seededAt)
	if slot.Device != nil {
		r.syncEntryFacesLocked(slot.Device)
	}
	r.observationGeneration++
}

// markSlotStaticSeedLocked is the shared slot-stamping primitive used
// by both MarkSlotStaticSeed and RegisterStaticSeed. Caller MUST hold
// r.mu and is responsible for any subsequent syncEntryFacesLocked
// call. Centralising the stamping rules here prevents drift between
// the two public entry points (Codex P3.5 review NIT FINDING_3).
func (r *DeviceRegistry) markSlotStaticSeedLocked(slot *AddressSlot, role SlotRole, seededAt time.Time) {
	recordDiscoverySource(slot, DiscoverySourceStaticSeed)
	if slot.VerificationState < VerificationStateCandidate {
		slot.VerificationState = VerificationStateCandidate
	}
	if role != SlotRoleUnknown && slot.Role == SlotRoleUnknown {
		slot.Role = role
	}
	if slot.FirstObservedAt.IsZero() && !seededAt.IsZero() {
		slot.FirstObservedAt = seededAt
	}
	if !seededAt.IsZero() {
		slot.LastObservedAt = seededAt
	}
}

// mergeRegisteredAliasesLocked joins an already-evidenced address group after
// a stable identity match. Moving just the enriched address would strand its
// companion and discard the address slot's observation history. The caller
// holds r.mu and has rejected conflicting identities and model signatures.
func (r *DeviceRegistry) mergeRegisteredAliasesLocked(dst, src *deviceEntry) {
	r.absorbIdentityLocked(dst, src)
	for _, address := range src.addresses {
		if !containsAddress(dst.addresses, address) {
			dst.addresses = append(dst.addresses, address)
		}
		r.entries[address] = dst
		r.ensureAddressSlotLocked(address).Device = dst
	}
	// src may contain legacy retired or explicit-alias bindings. Its addresses
	// have moved, but only dst's current triple remains selectable.
	r.removeIdentityBindingsLocked(src)
	r.order = removeEntry(r.order, src)
}

func compatibleAliasEnrichment(info DeviceInfo, previous *deviceEntry) bool {
	manufacturer := normalizeIdentityPart(info.Manufacturer)
	return canMergeIdentity(info, previous.info) &&
		!hasConflictingModelSignature(info, previous.info) &&
		(manufacturer == "" || previous.physical.manufacturer == "" || manufacturer == previous.physical.manufacturer)
}
