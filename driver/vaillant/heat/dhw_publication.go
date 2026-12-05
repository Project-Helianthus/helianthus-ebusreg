package heat

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// DHWReading carries a cylinder observation with its native address and acquisition evidence.
type DHWReading struct {
	Reading
	Reply       []byte
	ReceivedAt  time.Time
	EvaluatedAt time.Time
	ClockStart  time.Time
	FreshFor    time.Duration
	RetainFor   time.Duration
}

type publishedDHW struct {
	received  semreg.TimePoint
	evidence  semreg.Digest
	qualified bool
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

func (p *Publisher) stageDHW(batch *semreg.PublicationBatch, index graphIndex, binding semreg.NativeBindingID, readings []DHWReading) map[semreg.CandidateID]publishedDHW {
	current := make(map[semreg.CandidateID]publishedDHW)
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
			stamp := publishedDHW{received: candidate.Times.ReceivedAt, evidence: candidate.Evidence[0].Digest}
			current[candidate.CandidateID] = stageReading(batch, &candidate, stamp, p.dhw[candidate.CandidateID])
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
	return current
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
