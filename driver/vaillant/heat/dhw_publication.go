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
	// SetpointExecutor writes the target temperature of this reading's register.
	// SetpointLimits is nil when the controller states no range.
	SetpointExecutor semdriver.Executor
	SetpointLimits   *semdriver.ValueLimits
	// PumpSerial names the heat pump of a refrigerant or compressor reading.
	PumpSerial string
}

type publishedDHW struct {
	received  semreg.TimePoint
	evidence  semreg.Digest
	qualified bool
	promoted  bool
	revision  semreg.Uint64
}

func appendDHWBinding(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, readings []DHWReading, sources dhwSources) semreg.NativeBindingID {
	if index.hotWater == "" || len(readings) == 0 && sources.empty() {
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

func (p *Publisher) stageDHW(batch *semreg.PublicationBatch, index graphIndex, binding semreg.NativeBindingID, readings []DHWReading, sources dhwSources, producer semdriver.NodeRef, promotion semreg.Promotion) (map[semreg.CandidateID]publishedDHW, dhwSettings) {
	current := make(map[semreg.CandidateID]publishedDHW)
	var settings dhwSettings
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
			writable := producer != (semdriver.NodeRef{}) && candidate.Quality.Freshness == semreg.FreshnessFresh
			mode := writable && feed.ID == "dhw.mode" && reading.ModeExecutor != nil
			setpoint := writable && feed.ID == "dhw.setpoint" && reading.SetpointExecutor != nil
			managed := mode || setpoint
			if managed {
				candidate.Quality.Qualification = semreg.QualificationQualified
				candidate.Quality.Promotion = semreg.PromotionPromoted
			}
			stamp := publicationStamp(candidate, managed)
			current[candidate.CandidateID] = stageReading(batch, &candidate, stamp, p.dhw[candidate.CandidateID])
			switch {
			case mode:
				settings.mode = p.stageDHWMode(batch, current, producer, index.hotWater, candidate, reading.ModeExecutor)
			case setpoint:
				settings.setpoint = p.stageDHWSetpoint(batch, producer, index.hotWater, candidate, reading)
			}
		}
		p.stageDHWSources(batch, current, binding, index.hotWater, sources, promotion)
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
	for previous, staged := range map[semreg.CapabilityInstanceID]semreg.CapabilityInstanceID{
		p.dhwMode.capability.InstanceID:     settings.mode.capability.InstanceID,
		p.dhwSetpoint.capability.InstanceID: settings.setpoint.capability.InstanceID,
	} {
		if previous != "" && staged != previous {
			batch.CapabilityWithdrawals = append(batch.CapabilityWithdrawals, previous)
		}
	}
	return current, settings
}

type dhwSettingPublication struct {
	setting    managedSetting
	capability semreg.CapabilityInstance
	unregister func()
}

type dhwSettings struct {
	mode, setpoint dhwSettingPublication
}

func (s *dhwSettings) abort() {
	for _, unregister := range []func(){s.mode.unregister, s.setpoint.unregister} {
		if unregister != nil {
			unregister()
		}
	}
}

func (p *Publisher) stageDHWMode(batch *semreg.PublicationBatch, current map[semreg.CandidateID]publishedDHW, producer semdriver.NodeRef, resource semreg.ResourceID, candidate semreg.FactCandidate, executor semdriver.Executor) dhwSettingPublication {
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

	return stageDHWSetting(batch, p.dhwMode, producer, resource, candidate, executor, nil, dhwSettingKind{
		operation: "thermal.operation.set_dhw_mode", capability: "thermal.capability.set_dhw_mode",
		name: "dhw_mode", path: "dhw.mode", constraints: []semreg.TypedField{{ID: choicesID, Value: choices}},
	})
}

func (p *Publisher) stageDHWSetpoint(batch *semreg.PublicationBatch, producer semdriver.NodeRef, resource semreg.ResourceID, candidate semreg.FactCandidate, reading DHWReading) dhwSettingPublication {
	return stageDHWSetting(batch, p.dhwSetpoint, producer, resource, candidate, reading.SetpointExecutor, reading.SetpointLimits, dhwSettingKind{
		operation: "thermal.operation.set_dhw_temperature", capability: "thermal.capability.set_dhw_temperature",
		name: "dhw_temperature", path: "dhw.setpoint",
		constraints: []semreg.TypedField{{ID: candidate.Key.FactID, Value: *candidate.Value}},
	})
}

type dhwSettingKind struct {
	operation, capability semreg.DefinitionID
	name, path            string
	constraints           []semreg.TypedField
}

func stageDHWSetting(batch *semreg.PublicationBatch, previous dhwSettingPublication, producer semdriver.NodeRef, resource semreg.ResourceID, candidate semreg.FactCandidate, executor semdriver.Executor, limits *semdriver.ValueLimits, kind dhwSettingKind) dhwSettingPublication {
	element := semdriver.Element{Subject: semdriver.NodeRef{Bridge: producer.Bridge, ID: resource}, Key: candidate.Key}
	route := semdriver.SettingRoute{
		For: element, Owner: semdriver.SourceRef{For: element, Producer: producer, PathKey: kind.path},
		Operation: thermalDefinition(kind.operation), Limits: limits,
		Route: operation.Route{BindingID: *candidate.BindingID, ServiceInstance: semreg.ServiceInstanceID("service." + string(resource)),
			SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration},
	}
	route.Route.CapabilityInstance = previous.capability.InstanceID
	if route.Route.CapabilityInstance == "" || !reflect.DeepEqual(previous.setting.route, route) || !reflect.DeepEqual(previous.setting.executor, executor) {
		route.Route.CapabilityInstance = semreg.CapabilityInstanceID("capability." + kind.name + "." + string(resource) + "." + string(batch.Sequence))
	}
	stageSettingService(batch, route.Route, resource, "thermal.service.dhw")
	capability := semreg.CapabilityInstance{
		InstanceID: route.Route.CapabilityInstance, AssetID: batch.AssetID, Definition: thermalDefinition(kind.capability),
		ServiceInstance: route.Route.ServiceInstance, BindingID: route.Route.BindingID, SourceEpochID: route.Route.SourceEpochID,
		DriverGeneration: route.Route.DriverGeneration, Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable,
		Constraints: kind.constraints, ActivationEvidence: previous.capability.ActivationEvidence, Revision: "1",
	}
	if capability.InstanceID != previous.capability.InstanceID {
		capability.ActivationEvidence = candidate.Evidence
	} else {
		capability.Revision = previous.capability.Revision
		if !reflect.DeepEqual(capability, previous.capability) {
			capability.Revision = nextObjectRevision(previous.capability.Revision)
		}
	}
	batch.CapabilityUpserts = append(batch.CapabilityUpserts, capability)
	return dhwSettingPublication{setting: managedSetting{route: route, executor: executor, candidate: candidate}, capability: capability}
}

func (p *Publisher) declareDHWSettings(session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, settings *dhwSettings) error {
	if err := p.declareDHWSetting(session, tx, facts, p.dhwMode, &settings.mode); err != nil {
		return err
	}
	return p.declareDHWSetting(session, tx, facts, p.dhwSetpoint, &settings.setpoint)
}

func (p *Publisher) declareDHWSetting(session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, previous dhwSettingPublication, staged *dhwSettingPublication) error {
	if staged.capability.InstanceID == "" {
		return nil
	}
	source := staged.setting.route.Owner
	known := slices.ContainsFunc(p.dhwSources, func(ref semdriver.SourceRef) bool { return reflect.DeepEqual(ref, source) })
	if err := declareSetting(tx, facts, staged.setting, known, previous.capability.InstanceID); err != nil {
		return err
	}
	if staged.capability.InstanceID == previous.capability.InstanceID {
		return nil
	}
	unregister, err := session.RegisterExecutor(staged.setting.route, staged.setting.executor)
	staged.unregister = unregister
	return err
}

func (p *Publisher) commitDHWSettings(settings dhwSettings) {
	p.commitDHWSetting(&p.dhwMode, settings.mode)
	p.commitDHWSetting(&p.dhwSetpoint, settings.setpoint)
}

func (p *Publisher) commitDHWSetting(held *dhwSettingPublication, staged dhwSettingPublication) {
	if held.capability.InstanceID == staged.capability.InstanceID {
		// The route keeps its executor, but the committed capability may
		// have a new constraint and revision.
		staged.unregister = held.unregister
		*held = staged
		return
	}
	if held.unregister != nil {
		held.unregister()
	}
	if staged.capability.InstanceID != "" {
		source := staged.setting.route.Owner
		if !slices.ContainsFunc(p.dhwSources, func(ref semdriver.SourceRef) bool { return reflect.DeepEqual(ref, source) }) {
			p.dhwSources = append(p.dhwSources, source)
		}
	}
	*held = staged
}

// qualifyDHWSettings returns the producer of the hot-water settings when a
// fresh reading has a writer and the binding names the resource.
func qualifyDHWSettings(registry semdriver.NativeRegistry, binding semreg.NativeBindingID, resource semreg.ResourceID, readings []DHWReading, links, pending []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID, qualified map[semreg.NativeBindingID]semreg.Uint64) semdriver.NodeRef {
	rooted, ok := registry.(interface{ Root() semdriver.NodeRef })
	if !ok || binding == "" {
		return semdriver.NodeRef{}
	}
	for _, id := range []string{"dhw.mode", "dhw.setpoint"} {
		feed, _ := FindFeed(DhwFeeds(), id)
		reading, ok := matchDHW(feed, readings)
		writer := reading.ModeExecutor
		if id == "dhw.setpoint" {
			writer = reading.SetpointExecutor
		}
		if !ok || writer == nil || reading.EvaluatedAt.Sub(reading.ReceivedAt) >= reading.FreshFor {
			continue
		}
		reading.Resource = string(resource)
		if outcome := Apply(feed, reading.Reading); outcome.Status == StatusFed &&
			qualifySettingBinding(links, pending, committed, binding, resource, qualified) {
			return rooted.Root()
		}
	}
	return semdriver.NodeRef{}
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
