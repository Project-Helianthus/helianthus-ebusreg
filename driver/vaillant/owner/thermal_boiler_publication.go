package owner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

type boilerFlowRoute struct {
	source, companion, target byte
	admission                 *admissionDispatch
	continuity                registry.QualifiedIdentityContinuity
	serial                    string
}

type boilerFlowSample struct {
	route    boilerFlowRoute
	quantity semreg.Quantity
	reply    []byte
	received time.Time
}

func (p *vaillantSemanticPoller) boilerFlowRoute(request protocol.Frame) (boilerFlowRoute, bool) {
	p.mu.Lock()
	route := boilerFlowRoute{source: p.source, companion: p.companion, target: request.Target, admission: p.sourceAdmission}
	available := p.installationSession != nil && request.Target != 0 && p.boilerAddress == request.Target && p.controller != request.Target
	p.mu.Unlock()
	if !available || p.reg == nil || route.admission == nil || route.admission.generation.Err() != nil ||
		route.source != request.Source || request.EffectiveFrameType() != protocol.FrameTypeInitiatorTarget ||
		request.Primary != vaillantB509Primary || request.Secondary != vaillantB509Secondary ||
		!bytes.Equal(request.Data, []byte{0x0d, 0x18, 0x00}) {
		return boilerFlowRoute{}, false
	}
	device, found := p.reg.LookupEntrySnapshot(route.target)
	if !found || snapshotTargetAddressForRouting(device) != route.target {
		return boilerFlowRoute{}, false
	}
	if !system.DeclareBoilerTarget(registry.DeviceInfo{Manufacturer: device.Manufacturer, DeviceID: device.DeviceID}).Declared {
		return boilerFlowRoute{}, false
	}
	p.reg.WithCurrentQualifiedIdentityContinuity(route.target, func(witness registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
		identity := witness.IdentityAuthority
		if strings.EqualFold(identity.Manufacturer, device.Manufacturer) && strings.EqualFold(identity.DeviceID, device.DeviceID) &&
			strings.EqualFold(identity.SerialNumber, device.SerialNumber) {
			route.serial, route.continuity = identity.SerialNumber, continuity
		}
	})
	return route, route.serial != ""
}

func (r boilerFlowRoute) current(p *vaillantSemanticPoller) bool {
	if r.admission.generation.Err() != nil {
		return false
	}
	p.mu.Lock()
	routed := p.sourceAdmission == r.admission && p.source == r.source && p.companion == r.companion &&
		p.boilerAddress == r.target && p.controller != r.target
	p.mu.Unlock()
	if !routed {
		return false
	}
	current := false
	p.reg.WithCurrentQualifiedIdentityContinuity(r.target, func(_ registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
		current = continuity == r.continuity
	})
	return current
}

func (p *vaillantSemanticPoller) retainMeasuredBoilerFlow(route boilerFlowRoute, reply *protocol.Frame, err error) {
	if err != nil || reply == nil || !route.current(p) {
		return
	}
	quantity, valid := measuredBoilerFlowValue(reply.Data)
	if !valid {
		return
	}
	sample := &boilerFlowSample{route: route, quantity: quantity, reply: bytes.Clone(reply.Data), received: p.now()}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boilerMeasuredFlowClock.IsZero() {
		p.boilerMeasuredFlowClock = sample.received
	}
	p.boilerMeasuredFlow = sample
}

func measuredBoilerFlowValue(reply []byte) (semreg.Quantity, bool) {
	switch {
	case len(reply) == 5 && bytes.HasPrefix(reply, []byte{0x0d, 0x18, 0x00}):
		return boilerFlowQuantity(reply[3:])
	case len(reply) == 4 && bytes.HasPrefix(reply, []byte{0x18, 0x00}):
		return boilerFlowQuantity(reply[2:])
	default:
		return semreg.Quantity{}, false
	}
}

func (p *vaillantSemanticPoller) thermalBoilerFlow(target byte, serial string) *heat.GeneratorFlow {
	p.mu.Lock()
	sample, start := p.boilerMeasuredFlow, p.boilerMeasuredFlowClock
	p.mu.Unlock()
	if sample == nil || sample.route.target != target || sample.route.serial != strings.ToUpper(strings.TrimSpace(serial)) {
		return nil
	}
	current := func() bool {
		p.mu.Lock()
		same := p.boilerMeasuredFlow == sample
		p.mu.Unlock()
		return same && sample.route.current(p)
	}
	if !sample.route.current(p) {
		return nil
	}
	return &heat.GeneratorFlow{
		Quantity: sample.quantity, Reply: sample.reply, ReceivedAt: sample.received, EvaluatedAt: p.now(), ClockStart: start,
		RouteEvidence: fmt.Sprintf("B509 0D 18 00 %02x to %02x", sample.route.source, sample.route.target),
		Admission:     sample.route.admission.generation, Current: current,
	}
}

func (p *vaillantSemanticPoller) withdrawMeasuredBoilerFlow(admission context.Context) error {
	p.mu.Lock()
	publisher, ok := p.thermalGraph.(interface {
		WithdrawHeatGeneratorFlow(context.Context, semdriver.Session, context.Context) error
	})
	ctx, session := p.installationCtx, p.installationSession
	if sample := p.boilerMeasuredFlow; sample != nil && sample.route.admission.generation == admission {
		p.boilerMeasuredFlow = nil
	}
	p.mu.Unlock()
	if !ok || session == nil || ctx == nil || admission == nil {
		return nil
	}
	return publisher.WithdrawHeatGeneratorFlow(context.WithoutCancel(ctx), session, admission)
}

func (p *vaillantSemanticPoller) lastBoilerFlowAdmission() context.Context {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sourceAdmission == nil {
		return nil
	}
	return p.sourceAdmission.generation
}

type boilerThermalIdentity struct {
	Asset                                           semreg.AssetID
	Source                                          semreg.SourceID
	Epoch                                           semreg.SourceEpochID
	Generation                                      semreg.Uint64
	Binding                                         semreg.NativeBindingID
	Service                                         semreg.ServiceInstanceID
	Product, Profile, Revision, Codec, ResponseForm string
	Initiator, Target, PB, SB, Operation            byte
	Selector                                        [2]byte
}

type boilerThermalBinding struct {
	Identity  boilerThermalIdentity
	Qualified bool
	Basis     []semreg.EvidenceRef
	Policy    semreg.FreshnessPolicy
}

type boilerThermalObservation struct {
	Identity       boilerThermalIdentity
	Request, Reply []byte
	Received       semreg.TimePoint
	Receipt        semreg.MonotonicPoint
	Valid          bool
}

type boilerThermalPublisher struct {
	mu     sync.Mutex
	hub    BoilerThermalHub
	handle func() (BoilerThermalHandle, error)
	// No runtime qualification is inferred from family discovery or controller identity.
	binding       *boilerThermalBinding
	attempt, good *boilerThermalObservation
	now           func() (semreg.TimePoint, semreg.MonotonicPoint)
	lastError     error
	published     *boilerThermalBinding
	onControl     func() error
	onFenced      func(semreg.Snapshot) error
	onWithheld    func()
	suspended     func() bool
	// ended reports that the source admission this publisher was installed on ended. It gates upserts
	// only, at every point before the host commits, and is nil for a publisher without a bound admission.
	ended          func() bool
	withheldNative *boilerThermalObservation
}

func (p *vaillantSemanticPoller) attachBoilerThermal(hub BoilerThermalHub, handle func() (BoilerThermalHandle, error)) *boilerThermalPublisher {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.boilerThermal != nil {
		return p.boilerThermal
	}
	start := p.now()
	pub := &boilerThermalPublisher{hub: hub, handle: handle, onControl: func() error { return nil }}
	pub.onFenced = func(snapshot semreg.Snapshot) error {
		lock := p.boilerPublishLock()
		lock.Lock()
		defer lock.Unlock()
		pub.mu.Lock()
		defer pub.mu.Unlock()
		if pub.binding != nil && pub.binding.fencedBy(snapshot) ||
			pub.published != nil && pub.published.fencedBy(snapshot) {
			pub.published = nil
			pub.clearAdmission()
			p.clearBoilerThermalScalar()
		}
		return nil
	}
	pub.now = func() (semreg.TimePoint, semreg.MonotonicPoint) {
		now := p.now()
		return semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(now.UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"}, semreg.MonotonicPoint{ClockEpochID: semreg.ClockEpochID("clock:boiler:" + strconv.FormatInt(start.UnixNano(), 10)), Nanoseconds: semreg.Uint64(strconv.FormatInt(now.Sub(start).Nanoseconds(), 10))}
	}
	p.boilerThermal = pub
	return pub
}

func (p *vaillantSemanticPoller) clearBoilerThermalScalar() {
	p.mu.Lock()
	if p.boiler != nil {
		p.boiler.FlowTemperatureC = nil
	}
	p.boilerFlowCached = false
	p.boilerFlowObservedAt = time.Time{}
	p.mu.Unlock()
	p.publication.withdrawBoilerFlowTemperature()
}

func (p *boilerThermalPublisher) clearAdmission() {
	if p.good != nil {
		p.withheldNative = p.good
	}
	p.binding = nil
	p.good, p.attempt = nil, nil
	if p.published == nil {
		p.handle = nil
	}
}

// Called only inside an actual existing scheduler fetch. Cache hits never
// acquire a new receipt or replace retained evidence.
func (p *vaillantSemanticPoller) retainBoilerThermalRead(request protocol.Frame, reply *protocol.Frame, err error) {
	p.mu.Lock()
	pub := p.boilerThermal
	p.mu.Unlock()
	if pub == nil {
		return
	}
	pub.mu.Lock()
	defer pub.mu.Unlock()
	wall, mono := pub.now()
	id := boilerThermalIdentity{Initiator: request.Source, Target: request.Target, PB: request.Primary, SB: request.Secondary, Operation: vaillantB509OpcodeRead, Selector: [2]byte{0x18, 0}}
	if pub.binding != nil {
		id = pub.binding.Identity
		id.Initiator, id.Target, id.PB, id.SB = request.Source, request.Target, request.Primary, request.Secondary
	}
	o := &boilerThermalObservation{Identity: id, Request: append([]byte(nil), request.Data...), Received: wall, Receipt: mono}
	if reply != nil {
		o.Reply = append([]byte(nil), reply.Data...)
	}
	o.Valid = err == nil && reply != nil && request.EffectiveFrameType() == protocol.FrameTypeInitiatorTarget && request.Primary == 0xb5 && request.Secondary == 9
	pub.attempt = o
}

func (b *boilerThermalBinding) matches(handle BoilerThermalHandle) bool {
	return handle != nil && handle.Source() == b.Identity.Source && handle.Epoch() == b.Identity.Epoch && handle.GenerationID() == b.Identity.Generation
}

func (b *boilerThermalBinding) valid() bool {
	if b == nil || !b.Qualified || len(b.Basis) == 0 || b.Policy.Validate() != nil {
		return false
	}
	id := b.Identity
	if id.Asset.Validate() != nil || id.Source.Validate() != nil || id.Epoch.Validate() != nil || id.Generation.Validate() != nil || id.Generation == "0" || id.Binding.Validate() != nil || id.Service.Validate() != nil || id.Product == "" || id.Profile == "" || semreg.Uint64(id.Revision).Validate() != nil || id.Revision == "0" || id.Codec != "DATA2c" || id.Target == 0 || id.PB != 0xb5 || id.SB != 9 || id.Operation != 0x0d || id.Selector != [2]byte{0x18, 0} {
		return false
	}
	for _, e := range b.Basis {
		if e.Validate() != nil {
			return false
		}
	}
	return id.ResponseForm == "payload" || id.ResponseForm == "selector" || id.ResponseForm == "operation_selector"
}

func boilerThermalValue(o *boilerThermalObservation, b *boilerThermalBinding) (*semreg.Value, bool) {
	if o == nil || !b.valid() || !o.Valid || o.Identity != b.Identity || o.Received.Validate() != nil || o.Receipt.Validate() != nil {
		return nil, false
	}
	id := b.Identity
	if !bytes.Equal(o.Request, []byte{0x0d, 0x18, 0}) {
		return nil, false
	}
	prefix := []byte{0x18, 0}
	switch id.ResponseForm {
	case "payload":
		prefix = nil
	case "selector":
	case "operation_selector":
		prefix = []byte{0x0d, 0x18, 0}
	default:
		return nil, false
	}
	if len(o.Reply) != len(prefix)+2 || !bytes.Equal(o.Reply[:len(prefix)], prefix) {
		return nil, false
	}
	quantity, ok := boilerFlowQuantity(o.Reply[len(prefix):])
	if !ok {
		return nil, false
	}
	value := &semreg.Value{Kind: semreg.ValueQuantity, Quantity: &quantity}
	if thermal.New().ValidateFact(boilerThermalKey(), value) != nil {
		return nil, false
	}
	return value, true
}

func boilerFlowQuantity(raw []byte) (semreg.Quantity, bool) {
	n := int64(int16(binary.LittleEndian.Uint16(raw)))
	if n < -100*16 || n > 200*16 {
		return semreg.Quantity{}, false
	}
	kelvin, ok := thermalKelvinFromCelsius(thermalDecimal(big.NewInt(n*625), -4))
	return semreg.Quantity{Number: kelvin, Unit: thermalKelvin}, ok
}

// boilerThermalField is the boiler flow field of the accepted thermal
// placement; its subject is the heat generator.
const boilerThermalField semreg.DefinitionID = "thermal.measurement.heat_generator_flow_temperature"

// boilerThermalKey keys the boiler flow by the field's one resource dimension.
// Its value is the native identity text; resource identifiers belong to the
// graph publication of the thermal family.
func boilerThermalKey() semreg.FactKey {
	identity := "temperature:boiler_flow"
	pack := thermal.New().Pack()
	field, _ := thermalPlacement(boilerThermalField)
	return semreg.FactKey{PackID: pack.ID, PackVersion: pack.Version, FactID: boilerThermalField, Dimensions: []semreg.Dimension{{ID: field.Dimension.ID, Value: semreg.Value{Kind: semreg.ValueText, Text: &identity}}}}
}

// The registry's thermal units are SI. A mapper converts a native quantity
// once, at its source boundary; the native value and its unit stay in the
// native evidence. Native units carry the native prefix: they are evidence
// vocabulary, never registry units.
const (
	thermalKelvin        semreg.DefinitionID = "unit.kelvin"
	thermalRatio         semreg.DefinitionID = "unit.ratio"
	thermalNativeCelsius semreg.DefinitionID = "native.celsius"
)

// thermalPlacement returns the pinned thermal pack's metadata of a field: its
// definition, its one resource dimension and its canonical unit.
func thermalPlacement(field semreg.DefinitionID) (semreg.FieldMetadata, bool) {
	for _, metadata := range thermal.Metadata().Fields {
		if metadata.Ref.ID == field {
			return metadata, true
		}
	}
	return semreg.FieldMetadata{}, false
}

// thermalDecimal normalizes coefficient*10^exponent to the registry's
// canonical decimal; the caller validates the exponent range.
func thermalDecimal(coefficient *big.Int, exponent int32) semreg.Decimal {
	c := new(big.Int).Set(coefficient)
	if c.Sign() == 0 {
		return semreg.Decimal{Coefficient: "0"}
	}
	ten, remainder := big.NewInt(10), new(big.Int)
	for {
		quotient, mod := new(big.Int).QuoRem(c, ten, remainder)
		if mod.Sign() != 0 {
			break
		}
		c, exponent = quotient, exponent+1
	}
	return semreg.Decimal{Coefficient: c.String(), Exponent10: exponent}
}

// thermalShift returns d + offset*10^offsetExponent, exactly.
func thermalShift(d semreg.Decimal, offset int64, offsetExponent int32) (semreg.Decimal, bool) {
	coefficient, ok := new(big.Int).SetString(d.Coefficient, 10)
	if !ok || d.Validate() != nil {
		return semreg.Decimal{}, false
	}
	exponent := d.Exponent10
	if offsetExponent < exponent {
		exponent = offsetExponent
	}
	scale := func(value *big.Int, from int32) *big.Int {
		return new(big.Int).Mul(value, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(from-exponent)), nil))
	}
	result := thermalDecimal(new(big.Int).Add(scale(coefficient, d.Exponent10), scale(big.NewInt(offset), offsetExponent)), exponent)
	return result, result.Validate() == nil
}

// thermalKelvinFromCelsius converts degree Celsius + 273.15, exactly.
func thermalKelvinFromCelsius(celsius semreg.Decimal) (semreg.Decimal, bool) {
	return thermalShift(celsius, 27315, -2)
}

// thermalCelsiusFromKelvin is the exact inverse; only native compatibility
// scalars that stay in degree Celsius use it.
func thermalCelsiusFromKelvin(kelvin semreg.Decimal) (semreg.Decimal, bool) {
	return thermalShift(kelvin, -27315, -2)
}

// ThermalRatioFromPercent converts percent / 100 to a 0 to 1 ratio, exactly.
func ThermalRatioFromPercent(percent semreg.Decimal) (semreg.Decimal, bool) {
	if percent.Validate() != nil {
		return semreg.Decimal{}, false
	}
	if percent.Coefficient == "0" {
		return percent, true
	}
	ratio := semreg.Decimal{Coefficient: percent.Coefficient, Exponent10: percent.Exponent10 - 2}
	return ratio, ratio.Validate() == nil
}

// Same-epoch monotonic evaluation is conservative: stale observations retain
// their native evidence but this scalar policy publishes only fresh values.
func boilerThermalFresh(o *boilerThermalObservation, b *boilerThermalBinding, mono semreg.MonotonicPoint) bool {
	if _, ok := boilerThermalValue(o, b); !ok || mono.Validate() != nil || o.Receipt.ClockEpochID != mono.ClockEpochID {
		return false
	}
	receipt, errReceipt := strconv.ParseUint(string(o.Receipt.Nanoseconds), 10, 64)
	now, errNow := strconv.ParseUint(string(mono.Nanoseconds), 10, 64)
	fresh, errFresh := strconv.ParseUint(string(b.Policy.FreshForNS), 10, 64)
	retain, errRetain := strconv.ParseUint(string(b.Policy.RetainForNS), 10, 64)
	return errReceipt == nil && errNow == nil && errFresh == nil && errRetain == nil && now >= receipt && now-receipt < fresh && now-receipt < retain
}

func boilerThermalEvidence(o *boilerThermalObservation) semreg.EvidenceRef {
	h := sha256.New()
	// hash.Hash.Write always succeeds; formatting directly preserves the digest bytes.
	_, _ = fmt.Fprintf(h, "%#v", o.Identity)
	h.Write(o.Request)
	h.Write(o.Reply)
	return semreg.EvidenceRef{Owner: "helianthus.gateway.runtime", Kind: "boiler.native.observation", Digest: semreg.Digest(fmt.Sprintf("sha256:%x", h.Sum(nil))), Contract: semreg.ContractKernelV1, Access: semreg.EvidenceAccessAuthorized, Redaction: semreg.RedactionMetadataOnly}
}

// scalar returns the Celsius value of the qualified fact together with the end predicate of the
// admission lifetime that value belongs to (nil for a lent publisher, which has none), as one result.
// A withheld scalar returns neither.
func (p *boilerThermalPublisher) scalar(target byte) (*float64, func() bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if flow := p.scalarLocked(target); flow != nil {
		return flow, p.ended
	}
	if p.onWithheld != nil {
		p.onWithheld()
	}
	return nil, nil
}

func (p *boilerThermalPublisher) scalarLocked(target byte) *float64 {
	if p.suspended != nil && p.suspended() {
		return nil
	}
	wall, mono := p.now()
	b := p.binding
	handle := p.currentHandle()
	if b == nil || !b.valid() || b.Identity.Target != target || !b.matches(handle) {
		p.withdrawPublished(handle, wall, mono)
		if p.good != nil {
			p.withheldNative = p.good
		}
		p.attempt, p.good = nil, nil
		return nil
	}
	if boilerThermalFresh(p.attempt, b, mono) {
		if p.good == nil || p.good.Receipt.ClockEpochID != p.attempt.Receipt.ClockEpochID || circuitTemperatureNS(p.attempt.Receipt.Nanoseconds) > circuitTemperatureNS(p.good.Receipt.Nanoseconds) {
			copy := *p.attempt
			copy.Request = append([]byte(nil), copy.Request...)
			copy.Reply = append([]byte(nil), copy.Reply...)
			p.good = &copy
		}
	}
	eligible := boilerThermalFresh(p.good, b, mono)
	if !eligible {
		p.withdrawPublished(handle, wall, mono)
		return nil
	}
	attempted, err := p.publish(handle, b, wall, mono, true)
	p.lastError = err
	copy := *b
	copy.Basis = append([]semreg.EvidenceRef(nil), b.Basis...)
	if err != nil {
		// A commit that was entered cannot be recalled: its error is ambiguous whether the admission is
		// still live or ended meanwhile, so the host may have committed the candidate and it stays known
		// for the serialized cleanup. A failure before the commit leaves nothing uncertain. No scalar is
		// exposed. A lent publisher, which has no admission to end, keeps its earlier behaviour.
		if attempted && p.ended != nil {
			p.published = &copy
		}
		return nil
	}
	p.published = &copy
	if p.admissionEnded() || !p.hub.ReadAdmitted(b.Identity.Asset) || p.suspendedNow() {
		return nil
	}
	snapshot, err := p.hub.Snapshot(b.Identity.Asset)
	// The snapshot callback may block while a fence ends the admission: no ended value is returned.
	if err != nil || p.admissionEnded() || p.suspendedNow() {
		return nil
	}
	for _, envelope := range snapshot.Facts {
		for _, fact := range envelope.Candidates {
			if fact.CandidateID == b.candidateID() && fact.SourceEpochID != nil && *fact.SourceEpochID == b.Identity.Epoch &&
				fact.DriverGeneration != nil && *fact.DriverGeneration == b.Identity.Generation &&
				fact.Value != nil && fact.Value.Quantity != nil && fact.Value.Quantity.Unit == thermalKelvin && fact.Quality.Availability == semreg.AvailabilityAvailable {
				// The legacy native scalar stays in degree Celsius; the admitted
				// registry value is kelvin.
				celsius, ok := thermalCelsiusFromKelvin(fact.Value.Quantity.Number)
				if !ok {
					return nil
				}
				n, _ := strconv.ParseFloat(celsius.Coefficient, 64)
				for exp := celsius.Exponent10; exp < 0; exp++ {
					n /= 10
				}
				for exp := celsius.Exponent10; exp > 0; exp-- {
					n *= 10
				}
				return &n
			}
		}
	}
	return nil
}

func (p *boilerThermalPublisher) admissionEnded() bool {
	return p.ended != nil && p.ended()
}

func (p *boilerThermalPublisher) suspendedNow() bool {
	return p.suspended != nil && p.suspended()
}

var errBoilerThermalAdmissionEnded = errors.New("the source admission of the boiler flow binding ended")

func (p *boilerThermalPublisher) currentHandle() BoilerThermalHandle {
	if p.handle == nil {
		return nil
	}
	handle, err := p.handle()
	if err != nil {
		return nil
	}
	return handle
}

func (p *boilerThermalPublisher) withdrawPublished(handle BoilerThermalHandle, wall semreg.TimePoint, mono semreg.MonotonicPoint) {
	b := p.published
	if b == nil || !b.matches(handle) {
		return
	}
	_, p.lastError = p.publish(handle, b, wall, mono, false)
	if p.lastError == nil {
		p.published = nil
	}
}

func (b *boilerThermalBinding) candidateID() semreg.CandidateID {
	return semreg.CandidateID("candidate:boiler-flow:" + string(b.Identity.Binding))
}

// emptyBoilerThermalBatch is the next batch of the binding's source with every list empty.
func emptyBoilerThermalBatch(id boilerThermalIdentity, tx BoilerThermalTransaction, wall semreg.TimePoint, expected semreg.Uint64) semreg.PublicationBatch {
	sequence := tx.NextSequence()
	batch := semreg.PublicationBatch{Contract: semreg.ContractKernelV1, BatchID: semreg.BatchID("batch:boiler-flow:" + string(id.Epoch) + ":" + string(id.Generation) + ":" + string(sequence)), AssetID: id.Asset, SourceID: id.Source, SourceEpochID: id.Epoch, DriverGeneration: id.Generation, Sequence: sequence, ExpectedSemanticRevision: expected, ObservedAt: wall, SourceRetirements: tx.SourceRetirements()}
	batch.SourceUpserts = []semreg.SourceDescriptor{}
	batch.BindingUpserts = []semreg.NativeBinding{}
	batch.IdentityLinkUpserts = []semreg.IdentityLink{}
	batch.FactUpserts = []semreg.FactCandidate{}
	batch.FactWithdrawals = []semreg.CandidateID{}
	batch.ServiceUpserts = []semreg.ServiceInstance{}
	batch.ServiceWithdrawals = []semreg.ServiceInstanceID{}
	batch.CapabilityUpserts = []semreg.CapabilityInstance{}
	batch.CapabilityWithdrawals = []semreg.CapabilityInstanceID{}
	batch.GenerationFences = []semreg.GenerationFence{}
	return batch
}

// publish reports whether the host's Commit was entered. Upserts (eligible) are refused at every point
// before that, whenever the source admission ended; a withdrawal is never refused for that reason.
func (p *boilerThermalPublisher) publish(handle BoilerThermalHandle, b *boilerThermalBinding, wall semreg.TimePoint, mono semreg.MonotonicPoint, eligible bool) (attempted bool, err error) {
	id := b.Identity
	refused := func() bool { return eligible && p.admissionEnded() }
	if refused() {
		return false, errBoilerThermalAdmissionEnded
	}
	if err := p.hub.Declare(BoilerThermalAssetSpec{AssetID: id.Asset, SourceID: id.Source, Validators: []semreg.PackValidator{thermal.New()}, OnControl: p.onControl, OnFenced: p.onFenced}); err != nil {
		return false, err
	}
	if refused() {
		return false, errBoilerThermalAdmissionEnded
	}
	tx, err := p.hub.Begin(handle, id.Asset)
	if err != nil {
		return false, err
	}
	// An uncommitted transaction is aborted on every refusal below.
	defer tx.Abort()
	if refused() {
		return false, errBoilerThermalAdmissionEnded
	}
	current, exists := tx.Current()
	expected := semreg.Uint64("0")
	if exists {
		expected = current.Revisions.Semantic
	}
	batch := emptyBoilerThermalBatch(id, tx, wall, expected)
	var prior *semreg.FactCandidate
	for _, envelope := range current.Facts {
		for _, fact := range envelope.Candidates {
			if fact.CandidateID == b.candidateID() {
				copy := fact
				prior = &copy
			}
		}
	}
	if eligible && prior != nil && prior.Times.ReceivedAt == p.good.Received && prior.Times.ReceiptMonotonic == p.good.Receipt && reflect.DeepEqual(prior.Evidence, []semreg.EvidenceRef{boilerThermalEvidence(p.good)}) {
		return false, nil
	}
	if !eligible {
		if prior == nil {
			return false, nil
		}
		batch.FactWithdrawals = []semreg.CandidateID{prior.CandidateID}
	} else {
		o := p.good
		evidence := boilerThermalEvidence(o)
		hasSource, hasBinding := false, false
		for _, s := range current.Sources {
			hasSource = hasSource || s.SourceID == id.Source && s.SourceEpochID == id.Epoch
		}
		for _, v := range current.Bindings {
			hasBinding = hasBinding || v.BindingID == id.Binding
		}
		if !hasSource {
			batch.SourceUpserts = []semreg.SourceDescriptor{{SourceID: id.Source, SourceEpochID: id.Epoch, ProtocolID: "ebus.native", ProfileID: semreg.DefinitionID(id.Profile), ProfileVersion: "1", RegistryEvidence: b.Basis[0], StartedAt: o.Received, State: semreg.SourceCurrent, Revision: "1"}}
		}
		if !hasBinding {
			batch.BindingUpserts = []semreg.NativeBinding{{BindingID: id.Binding, AssetID: id.Asset, SourceID: id.Source, SourceEpochID: id.Epoch, DriverGeneration: id.Generation, NativeResource: evidence, State: semreg.BindingCurrent, Revision: "1"}}
			batch.IdentityLinkUpserts = []semreg.IdentityLink{{AssetID: id.Asset, BindingID: id.Binding, State: semreg.LinkQualified, Basis: b.Basis, Revision: "1"}}
		}
		value, _ := boilerThermalValue(o, b)
		revision := semreg.Uint64("1")
		if prior != nil {
			n, _ := strconv.ParseUint(string(prior.Revision), 10, 64)
			revision = semreg.Uint64(strconv.FormatUint(n+1, 10))
		}
		batch.FactUpserts = []semreg.FactCandidate{{CandidateID: b.candidateID(), Key: boilerThermalKey(), Value: value, Quality: semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationQualified, Promotion: semreg.PromotionPromoted, Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: semreg.FreshnessFresh, Reasons: []semreg.DefinitionID{}}, Times: semreg.Times{ReceivedAt: o.Received, ReceiptMonotonic: o.Receipt, EvaluatedAt: wall, EvaluateMonotonic: mono}, FreshnessPolicy: b.Policy, BindingID: &id.Binding, SourceEpochID: &id.Epoch, DriverGeneration: &id.Generation, Origin: semreg.OriginRef{OriginID: semreg.OriginID("origin:boiler-flow:" + string(id.Binding)), Kind: semreg.OriginNativeObservation, SourceID: &id.Source, SourceEpochID: &id.Epoch, BindingID: &id.Binding, Evidence: []semreg.EvidenceRef{evidence}}, Evidence: []semreg.EvidenceRef{evidence}, Revision: revision}}
	}
	batch.BatchDigest, err = batch.ComputedDigest()
	if err != nil {
		return false, err
	}
	if refused() {
		return false, errBoilerThermalAdmissionEnded
	}
	if err = tx.Apply(batch, mono); err != nil {
		return false, err
	}
	// The last refusal point is the entry to the host's Commit.
	if refused() {
		return false, errBoilerThermalAdmissionEnded
	}
	return true, tx.Commit()
}
