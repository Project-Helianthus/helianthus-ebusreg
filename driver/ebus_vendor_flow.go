package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// vendorFlow publishes the flow temperature a vendor heat generator reported.
// Its binding names the bus position; only an operator's link gives the
// binding a resource, and only then is the value published. The makers'
// identification has no serial number that could resolve it. The calls are
// serialized by the holds of the idle pass.
type vendorFlow struct {
	session   semdriver.Session
	instance  semdriver.InstanceKey
	start     time.Time
	published map[vendorDeviceKey]vendorFlowFact
}

// vendorFlowFact is the state of the fact last committed for one device. An
// empty resource means no fact is published.
type vendorFlowFact struct {
	resource semreg.ResourceID
	promoted bool
	received time.Time
	revision uint64
}

type vendorFlowValue struct {
	observation native.VendorObservation
	definition  semreg.DefinitionID
	kelvin      float64
}

func newVendorFlow(session semdriver.Session, instance semdriver.InstanceKey) *vendorFlow {
	return &vendorFlow{session: session, instance: instance, start: time.Now(),
		published: make(map[vendorDeviceKey]vendorFlowFact)}
}

func vendorFlowObservation(observations []native.VendorObservation) (vendorFlowValue, bool) {
	for _, observation := range observations {
		var value vendorFlowValue
		err := native.PublishVendorBinding(observation, true, func(definition semreg.DefinitionID, kelvin float64) error {
			value = vendorFlowValue{observation, definition, kelvin}
			return nil
		})
		if err == nil && value.definition != "" {
			return value, true
		}
	}
	return vendorFlowValue{}, false
}

func (f *vendorFlow) publish(ctx context.Context, device *vendorDevice, observations []native.VendorObservation, work owner.IdleWork) error {
	if f == nil || !device.profile.HeatGenerator(device.target) {
		return nil
	}
	value, ok := vendorFlowObservation(observations)
	if !ok || f.session == nil || f.session.Publisher() == nil || f.session.SemanticInput() == nil {
		return nil
	}
	cut, err := f.session.SemanticInput().Capture(ctx, semdriver.Filter{})
	if err != nil {
		return err
	}
	tx, err := f.session.Publisher().Begin(ctx)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Abort(ctx)
		}
	}()
	previous := f.published[device.vendorDeviceKey]
	next := previous
	batch, err := f.session.Prepare(func(batch *semreg.PublicationBatch) {
		var snapshot semreg.Snapshot
		for _, candidate := range cut.Snapshots {
			if candidate.AssetID == batch.AssetID {
				snapshot = candidate
			}
		}
		next = f.stage(batch, tx, snapshot, device.vendorDeviceKey, value, previous, work)
	})
	if err != nil {
		return err
	}
	if len(batch.SourceUpserts)+len(batch.BindingUpserts)+len(batch.IdentityLinkUpserts)+
		len(batch.FactUpserts)+len(batch.FactWithdrawals) == 0 {
		return nil
	}
	if err := tx.Stage(batch); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	committed = true
	f.published[device.vendorDeviceKey] = next
	return nil
}

func (f *vendorFlow) stage(batch *semreg.PublicationBatch, tx semdriver.PublicationTransaction, snapshot semreg.Snapshot,
	device vendorDeviceKey, value vendorFlowValue, previous vendorFlowFact, work owner.IdleWork) vendorFlowFact {
	position := vendorEvidence(fmt.Sprintf("instance=%s maker=%s position=address_%02x", f.instance, device.maker, device.address))
	// The source of the instance is declared by whichever publication of it is
	// committed first.
	if !slices.ContainsFunc(snapshot.Sources, func(source semreg.SourceDescriptor) bool {
		return source.SourceID == batch.SourceID && source.SourceEpochID == batch.SourceEpochID
	}) {
		batch.SourceUpserts = []semreg.SourceDescriptor{{
			SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, ProtocolID: "ebus.native",
			ProfileID: "ebusreg.native.vendor", ProfileVersion: "1",
			RegistryEvidence: position, StartedAt: batch.ObservedAt, State: semreg.SourceCurrent, Revision: "1",
		}}
	}
	binding := semreg.NativeBindingID(fmt.Sprintf("binding.native.%s.%s.address_%02x", device.maker, f.instance, device.address))
	upsert := semreg.NativeBinding{
		BindingID: binding, AssetID: batch.AssetID, SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID,
		DriverGeneration: batch.DriverGeneration, NativeResource: position, State: semreg.BindingCurrent, Revision: "1",
	}
	// The committed identifier of the binding may differ from the one the
	// driver names it by.
	current := binding
	at := slices.IndexFunc(snapshot.Bindings, func(known semreg.NativeBinding) bool {
		return known.NativeResource == position && known.SourceID == batch.SourceID &&
			known.SourceEpochID == batch.SourceEpochID && known.DriverGeneration == batch.DriverGeneration &&
			known.State == semreg.BindingCurrent
	})
	if at >= 0 {
		current = snapshot.Bindings[at].BindingID
	} else {
		batch.BindingUpserts = []semreg.NativeBinding{upsert}
	}
	var link *semreg.IdentityLink
	for _, known := range snapshot.IdentityLinks {
		if known.BindingID == current {
			link = &known
		}
	}
	pending := tx.OperatorLinks([]semreg.NativeBinding{upsert})
	if carried, ok := vendorOperatorLink(pending, binding, current); ok {
		carried.BindingID = binding
		batch.IdentityLinkUpserts = []semreg.IdentityLink{carried}
		link = &carried
	} else if slices.ContainsFunc(pending, func(change semreg.IdentityLink) bool { return change.BindingID == current }) {
		// Another publisher carries this change with the rest of the set. The
		// kernel refuses that batch while a fact rests on the replaced link, so
		// the fact ends now and returns once the change is committed.
		link = nil
	}
	var resource semreg.ResourceID
	if link != nil && link.State != semreg.LinkWithdrawn && link.Resource != nil {
		resource = *link.Resource
	}
	candidate := semreg.CandidateID("candidate." + string(binding) + ".flow_temperature")
	next := vendorFlowFact{revision: previous.revision}
	now := work.Now()
	age := max(now.Sub(value.observation.ObservedAt), 0)
	// The kernel takes the value for a current heat generator of the asset only.
	// A link to anything else is carried, and the value stays an observation.
	if !slices.ContainsFunc(snapshot.Resources, func(known semreg.Resource) bool {
		return known.ResourceID == resource && known.Kind == "resource.heat_generator" && known.State == semreg.ResourceCurrent
	}) {
		resource = ""
	}
	if resource != "" && age < work.FreshFor+work.RetainFor {
		next = vendorFlowFact{resource: resource, promoted: link.State == semreg.LinkQualified,
			received: value.observation.ObservedAt, revision: previous.revision}
		if next != previous {
			next.revision++
			// The row publishes the value only for a resolved heat generator.
			_ = native.PublishVendorBinding(value.observation, true, func(semreg.DefinitionID, float64) error {
				batch.FactUpserts = []semreg.FactCandidate{f.candidate(batch, candidate, binding, value, next, now, work)}
				return nil
			})
		}
	}
	if next.resource == "" && previous.resource != "" {
		batch.FactWithdrawals = []semreg.CandidateID{candidate}
	}
	return next
}

// vendorOperatorLink returns the pending operator link of the binding. A batch
// carries either the whole pending set or no operator link, so a pending link
// of another binding leaves the set to the publisher that carries all of it.
func vendorOperatorLink(pending []semreg.IdentityLink, declared, current semreg.NativeBindingID) (semreg.IdentityLink, bool) {
	var link semreg.IdentityLink
	found := false
	for _, candidate := range pending {
		if candidate.BindingID != declared && candidate.BindingID != current {
			return semreg.IdentityLink{}, false
		}
		if candidate.BindingID == current {
			link, found = candidate, true
		}
	}
	return link, found
}

func (f *vendorFlow) candidate(batch *semreg.PublicationBatch, id semreg.CandidateID, binding semreg.NativeBindingID,
	value vendorFlowValue, fact vendorFlowFact, now time.Time, work owner.IdleWork) semreg.FactCandidate {
	pack := thermal.New().Pack()
	resource := string(fact.resource)
	evidence := vendorEvidence(fmt.Sprintf("wolf 50/22 %x reply %x", value.observation.Selector, value.observation.Raw))
	freshness := semreg.FreshnessFresh
	if now.Sub(value.observation.ObservedAt) >= work.FreshFor {
		freshness = semreg.FreshnessStale
	}
	promotion := semreg.PromotionUnpromoted
	if fact.promoted {
		promotion = semreg.PromotionPromoted
	}
	clock := semreg.ClockEpochID("ebusreg.vendor." + string(batch.SourceEpochID))
	point := func(at time.Time) (semreg.TimePoint, semreg.MonotonicPoint) {
		return semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(at.UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
			semreg.MonotonicPoint{ClockEpochID: clock, Nanoseconds: semreg.Uint64(strconv.FormatInt(int64(max(at.Sub(f.start), 0)), 10))}
	}
	var times semreg.Times
	times.ReceivedAt, times.ReceiptMonotonic = point(value.observation.ObservedAt)
	times.EvaluatedAt, times.EvaluateMonotonic = point(now)
	// The reply has a resolution of a tenth of a degree, so two decimals are exact.
	number := strings.Replace(strconv.FormatFloat(value.kelvin, 'f', 2, 64), ".", "", 1)
	return semreg.FactCandidate{
		CandidateID: id,
		Key: semreg.FactKey{PackID: pack.ID, PackVersion: pack.Version, FactID: value.definition,
			Dimensions: []semreg.Dimension{{ID: "thermal.dimension.heat_generator", Value: semreg.Value{Kind: semreg.ValueText, Text: &resource}}}},
		Value: &semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{
			Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: number, Exponent10: -2}}},
		Quality: semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: semreg.QualificationCandidate, Promotion: promotion,
			Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: freshness, Reasons: []semreg.DefinitionID{}},
		Times: times,
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: "ebusreg.freshness.vendor.flow_temperature", Version: "1.0.0",
			FreshForNS:  semreg.Uint64(strconv.FormatInt(int64(work.FreshFor), 10)),
			RetainForNS: semreg.Uint64(strconv.FormatInt(int64(work.FreshFor+work.RetainFor), 10)), MaxWallUncertaintyNS: "0"},
		BindingID: &binding, SourceEpochID: &batch.SourceEpochID, DriverGeneration: &batch.DriverGeneration,
		Revision: semreg.Uint64(strconv.FormatUint(fact.revision, 10)),
		Origin: semreg.OriginRef{OriginID: semreg.OriginID("origin." + string(binding) + ".flow_temperature"), Kind: semreg.OriginNativeObservation,
			SourceID: &batch.SourceID, SourceEpochID: &batch.SourceEpochID, BindingID: &binding, Evidence: []semreg.EvidenceRef{evidence}},
		Evidence: []semreg.EvidenceRef{evidence},
	}
}

func vendorEvidence(statement string) semreg.EvidenceRef {
	sum := sha256.Sum256([]byte("ebus vendor " + statement))
	return semreg.EvidenceRef{
		Owner: "helianthus.ebus.native", Kind: "evidence.native.statement",
		Digest: semreg.Digest("sha256:" + hex.EncodeToString(sum[:])), Contract: semreg.ContractKernelV1,
		Access: semreg.EvidenceAccessPublic, Redaction: semreg.RedactionNone,
	}
}
