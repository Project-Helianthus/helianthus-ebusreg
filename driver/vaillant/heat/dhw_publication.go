package heat

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// DHWReading carries a cylinder observation with its native address and acquisition evidence.
type DHWReading struct {
	Reading
	Reply        []byte
	ReceivedAt   time.Time
	EvaluatedAt  time.Time
	ClockStart   time.Time
	FreshFor     time.Duration
	RetainFor    time.Duration
	ModeExecutor semdriver.Executor
}

type publishedDHW struct {
	received  semreg.TimePoint
	evidence  semreg.Digest
	qualified bool
	promoted  bool
	revision  semreg.Uint64
}

func appendDHWBinding(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, readings []DHWReading) semreg.NativeBindingID {
	if index.hotWater == "" || len(readings) == 0 {
		return ""
	}
	return appendPositionedBinding(batch, links, index.hotWater, index.rootEvidence, groupSlot(1, 0))
}

func appendThermalBindings(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, resources map[byte]semreg.ResourceID, rootEvidence string, group byte, instances []byte) {
	ordered := slices.Clone(instances)
	slices.Sort(ordered)
	for _, instance := range slices.Compact(ordered) {
		if resource := resources[instance]; resource != "" {
			appendPositionedBinding(batch, links, resource, rootEvidence, groupSlot(group, instance))
		}
	}
}

func appendPositionedBinding(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, resource semreg.ResourceID, rootEvidence, slot string) semreg.NativeBindingID {
	binding := semreg.NativeBindingID("binding." + string(resource))
	basis := evidenceRef(rootEvidence + " native-position " + slot)
	batch.BindingUpserts = append(batch.BindingUpserts, semreg.NativeBinding{
		BindingID: binding, AssetID: batch.AssetID, SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID,
		DriverGeneration: batch.DriverGeneration, NativeResource: basis, State: semreg.BindingCurrent, Revision: "1",
	})
	*links = append(*links, semreg.IdentityLink{
		BindingID: binding, AssetID: batch.AssetID, State: semreg.LinkCandidate,
		Basis: []semreg.EvidenceRef{basis}, Resource: &resource, Revision: "1",
	})
	return binding
}

func (p *Publisher) stageDHW(batch *semreg.PublicationBatch, index graphIndex, binding semreg.NativeBindingID, readings []DHWReading, producer semdriver.NodeRef, promotion semreg.Promotion) (map[semreg.CandidateID]publishedDHW, dhwModePublication) {
	current := make(map[semreg.CandidateID]publishedDHW)
	var mode dhwModePublication
	if index.hotWater != "" {
		for _, feed := range DhwFeeds() {
			reading, ok := matchDHW(feed, readings)
			if !ok {
				continue
			}
			reading.Resource = string(index.hotWater)
			outcome := Apply(feed, reading.Reading)
			if outcome.Status != StatusFed || outcome.Value == nil {
				continue
			}
			candidate := dhwCandidate(batch, binding, outcome, reading)
			candidate.Quality.Promotion = promotion
			managed := feed.ID == "dhw.mode" && producer != (semdriver.NodeRef{}) && reading.ModeExecutor != nil && candidate.Quality.Freshness == semreg.FreshnessFresh
			if managed {
				candidate.Quality.Qualification = semreg.QualificationQualified
				candidate.Quality.Promotion = semreg.PromotionPromoted
			}
			stamp := publicationStamp(candidate, managed)
			current[candidate.CandidateID] = stageReading(batch, &candidate, stamp, p.dhw[candidate.CandidateID])
			if managed {
				mode = p.stageDHWMode(batch, current, producer, index.hotWater, candidate, reading.ModeExecutor)
			}
		}
	}
	for id := range p.dhw {
		if _, ok := current[id]; !ok {
			batch.FactWithdrawals = append(batch.FactWithdrawals, id)
		}
	}
	slices.Sort(batch.FactWithdrawals)
	slices.SortFunc(batch.FactUpserts, func(a, b semreg.FactCandidate) int {
		return strings.Compare(string(a.CandidateID), string(b.CandidateID))
	})
	if previous := p.dhwMode.capability.InstanceID; previous != "" && mode.capability.InstanceID != previous {
		batch.CapabilityWithdrawals = append(batch.CapabilityWithdrawals, previous)
	}
	return current, mode
}

type dhwModePublication struct {
	setting    managedSetting
	capability semreg.CapabilityInstance
	unregister func()
}

func (p *Publisher) stageDHWMode(batch *semreg.PublicationBatch, current map[semreg.CandidateID]publishedDHW, producer semdriver.NodeRef, resource semreg.ResourceID, candidate semreg.FactCandidate, executor semdriver.Executor) dhwModePublication {
	const choicesID = "thermal.mode.dhw_supported"
	choices := semreg.Value{Kind: semreg.ValueSymbols, Symbols: []semreg.Symbol{
		{Namespace: choicesID, Token: "auto", Known: true},
		{Namespace: choicesID, Token: "manual", Known: true},
		{Namespace: choicesID, Token: "off", Known: true},
	}}
	supported := candidate
	supported.Key.FactID = choicesID
	supported.CandidateID += ".supported"
	supported.Origin.OriginID += ".supported"
	supported.Value = &choices
	stamp := publicationStamp(supported, true)
	current[supported.CandidateID] = stageReading(batch, &supported, stamp, p.dhw[supported.CandidateID])

	element := semdriver.Element{Subject: semdriver.NodeRef{Bridge: producer.Bridge, ID: resource}, Key: candidate.Key}
	route := semdriver.SettingRoute{
		For: element, Owner: semdriver.SourceRef{For: element, Producer: producer, PathKey: "dhw.mode"},
		Operation: thermalDefinition("thermal.operation.set_dhw_mode"),
		Route: operation.Route{BindingID: *candidate.BindingID, ServiceInstance: semreg.ServiceInstanceID("service." + string(resource)),
			SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration},
	}
	previous := p.dhwMode
	route.Route.CapabilityInstance = previous.capability.InstanceID
	if route.Route.CapabilityInstance == "" || !reflect.DeepEqual(previous.setting.route, route) || !reflect.DeepEqual(previous.setting.executor, executor) {
		route.Route.CapabilityInstance = semreg.CapabilityInstanceID("capability.dhw_mode." + string(resource) + "." + string(batch.Sequence))
	}
	stageSettingService(batch, route.Route, resource, "thermal.service.dhw")
	capability := semreg.CapabilityInstance{
		InstanceID: route.Route.CapabilityInstance, AssetID: batch.AssetID, Definition: thermalDefinition("thermal.capability.set_dhw_mode"),
		ServiceInstance: route.Route.ServiceInstance, BindingID: route.Route.BindingID, SourceEpochID: route.Route.SourceEpochID,
		DriverGeneration: route.Route.DriverGeneration, Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable,
		Constraints: []semreg.TypedField{{ID: choicesID, Value: choices}}, ActivationEvidence: previous.capability.ActivationEvidence, Revision: "1",
	}
	if capability.InstanceID != previous.capability.InstanceID {
		capability.ActivationEvidence = candidate.Evidence
	}
	batch.CapabilityUpserts = append(batch.CapabilityUpserts, capability)
	return dhwModePublication{setting: managedSetting{route: route, executor: executor, candidate: candidate}, capability: capability}
}

func (p *Publisher) declareDHWMode(session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, mode *dhwModePublication) error {
	if mode.capability.InstanceID == "" {
		return nil
	}
	previous := p.dhwMode
	source := mode.setting.route.Owner
	known := slices.ContainsFunc(p.dhwModeSources, func(ref semdriver.SourceRef) bool { return reflect.DeepEqual(ref, source) })
	if err := declareSetting(tx, facts, mode.setting, known, previous.capability.InstanceID); err != nil {
		return err
	}
	if mode.capability.InstanceID == previous.capability.InstanceID {
		return nil
	}
	unregister, err := session.RegisterExecutor(mode.setting.route, mode.setting.executor)
	mode.unregister = unregister
	return err
}

func (p *Publisher) commitDHWMode(mode dhwModePublication) {
	previous := p.dhwMode
	if previous.capability.InstanceID == mode.capability.InstanceID {
		return
	}
	if previous.unregister != nil {
		previous.unregister()
	}
	if mode.capability.InstanceID != "" {
		source := mode.setting.route.Owner
		if !slices.ContainsFunc(p.dhwModeSources, func(ref semdriver.SourceRef) bool { return reflect.DeepEqual(ref, source) }) {
			p.dhwModeSources = append(p.dhwModeSources, source)
		}
	}
	p.dhwMode = mode
}

func qualifyDHWMode(registry semdriver.NativeRegistry, binding semreg.NativeBindingID, resource semreg.ResourceID, readings []DHWReading, links, pending []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID, qualified map[semreg.NativeBindingID]semreg.Uint64) semdriver.NodeRef {
	rooted, ok := registry.(interface{ Root() semdriver.NodeRef })
	if !ok || binding == "" {
		return semdriver.NodeRef{}
	}
	feed, _ := FindFeed(DhwFeeds(), "dhw.mode")
	reading, ok := matchDHW(feed, readings)
	if !ok || reading.ModeExecutor == nil || reading.EvaluatedAt.Sub(reading.ReceivedAt) >= reading.FreshFor {
		return semdriver.NodeRef{}
	}
	reading.Resource = string(resource)
	if outcome := Apply(feed, reading.Reading); outcome.Status != StatusFed ||
		!qualifySettingBinding(links, pending, committed, binding, resource, qualified) {
		return semdriver.NodeRef{}
	}
	return rooted.Root()
}

func publicationStamp(candidate semreg.FactCandidate, managed bool) publishedDHW {
	return publishedDHW{received: candidate.Times.ReceivedAt, evidence: candidate.Evidence[0].Digest,
		qualified: managed, promoted: candidate.Quality.Promotion == semreg.PromotionPromoted}
}

func stageReading(batch *semreg.PublicationBatch, candidate *semreg.FactCandidate, stamp, previous publishedDHW) publishedDHW {
	stamp.revision = previous.revision
	if stamp != previous {
		stamp.revision = nextObjectRevision(previous.revision)
		candidate.Revision = stamp.revision
		batch.FactUpserts = append(batch.FactUpserts, *candidate)
	}
	return stamp
}

func nextObjectRevision(previous semreg.Uint64) semreg.Uint64 {
	revision, _ := strconv.ParseUint(string(previous), 10, 64)
	return semreg.Uint64(strconv.FormatUint(revision+1, 10))
}

func matchDHW(feed Feed, readings []DHWReading) (DHWReading, bool) {
	var match DHWReading
	for _, read := range readings {
		if !matchesThermalReading(feed, read) {
			continue
		}
		if match.Present {
			return DHWReading{}, false
		}
		match = read
	}
	return match, match.Present
}

func matchesThermalReading(feed Feed, read DHWReading) bool {
	age := read.EvaluatedAt.Sub(read.ReceivedAt)
	return read.Present && feed.Matches(read.Reading) && !read.ReceivedAt.Before(read.ClockStart) &&
		read.FreshFor > 0 && read.FreshFor < read.RetainFor && age >= 0 && age < read.RetainFor
}

func dhwCandidate(batch *semreg.PublicationBatch, binding semreg.NativeBindingID, outcome Outcome, reading DHWReading) semreg.FactCandidate {
	return readCandidate(batch, binding, outcome, reading, "ebusreg.dhw.")
}

func readCandidate(batch *semreg.PublicationBatch, binding semreg.NativeBindingID, outcome Outcome, reading DHWReading, clockPrefix string) semreg.FactCandidate {
	path := string(binding) + "." + outcome.Feed.ID
	evidence := evidenceRef(fmt.Sprintf("%s %02x/%02x/%04x %x", outcome.Evidence, reading.Group, reading.Instance, reading.Register, reading.Reply))
	qualification := semreg.QualificationCandidate
	if outcome.Grade == "Proven" {
		qualification = semreg.QualificationQualified
	}
	freshness := semreg.FreshnessFresh
	age := reading.EvaluatedAt.Sub(reading.ReceivedAt)
	if age >= reading.FreshFor {
		freshness = semreg.FreshnessStale
	}
	received := reading.ReceivedAt.UnixNano()
	clock := semreg.ClockEpochID(clockPrefix + string(batch.SourceEpochID))
	return semreg.FactCandidate{
		CandidateID: semreg.CandidateID("candidate." + path), Key: outcome.Key, Value: outcome.Value,
		Quality: semreg.Quality{Assertion: semreg.AssertionObserved, Qualification: qualification, Promotion: semreg.PromotionUnpromoted,
			Validity: semreg.ValidityGood, Availability: semreg.AvailabilityAvailable, Freshness: freshness, Reasons: []semreg.DefinitionID{}},
		Times: semreg.Times{
			ReceivedAt:        semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(received, 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
			EvaluatedAt:       semreg.TimePoint{UnixNanoseconds: semreg.Int64(strconv.FormatInt(reading.EvaluatedAt.UnixNano(), 10)), ClockID: "clock.utc", UncertaintyNS: "0"},
			ReceiptMonotonic:  semreg.MonotonicPoint{ClockEpochID: clock, Nanoseconds: semreg.Uint64(strconv.FormatInt(int64(reading.ReceivedAt.Sub(reading.ClockStart)), 10))},
			EvaluateMonotonic: semreg.MonotonicPoint{ClockEpochID: clock, Nanoseconds: semreg.Uint64(strconv.FormatInt(int64(reading.EvaluatedAt.Sub(reading.ClockStart)), 10))},
		},
		FreshnessPolicy: semreg.FreshnessPolicy{PolicyID: semreg.PolicyID("ebusreg.freshness." + outcome.Feed.ID), Version: "1.0.0",
			FreshForNS: semreg.Uint64(strconv.FormatInt(int64(reading.FreshFor), 10)), RetainForNS: semreg.Uint64(strconv.FormatInt(int64(reading.RetainFor), 10)), MaxWallUncertaintyNS: "0"},
		BindingID: &binding, SourceEpochID: &batch.SourceEpochID, DriverGeneration: &batch.DriverGeneration, Revision: "1",
		Origin: semreg.OriginRef{OriginID: semreg.OriginID("origin." + path), Kind: semreg.OriginNativeObservation,
			SourceID: &batch.SourceID, SourceEpochID: &batch.SourceEpochID, BindingID: &binding, Evidence: []semreg.EvidenceRef{evidence}},
		Evidence: []semreg.EvidenceRef{evidence},
	}
}
