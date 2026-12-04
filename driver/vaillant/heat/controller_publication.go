package heat

import (
	"slices"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

var controllerFeeds = slices.Concat(SystemFeeds(), CircuitFeeds(), ZoneFeeds())

// ControllerFactRead identifies B524 reads that can feed a thermal fact.
func ControllerFactRead(reading Reading) bool {
	for _, feed := range controllerFeeds {
		if isControllerFact(feed) && feed.Group == reading.Group && feed.Register == reading.Register &&
			reading.Instance >= feed.InstanceMin && reading.Instance <= feed.InstanceMax {
			return true
		}
	}
	return false
}

func isControllerFact(feed Feed) bool {
	return feed.Element != "" && feed.Gap == "" && feed.Conversion != "capability" && feed.Conversion != "namespace"
}

func appendControllerBindings(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, readings []DHWReading, zones, circuits []byte) {
	for _, reading := range readings {
		if reading.Group == 0 && reading.Instance == 0 {
			appendPositionedBinding(batch, links, index.system, index.rootEvidence, groupSlot(0, 0))
			break
		}
	}
	for instance, valve := range index.valves {
		if slices.Contains(zones, instance) && slices.ContainsFunc(readings, func(r DHWReading) bool {
			return r.Group == 3 && r.Instance == instance && r.Register == 0x0012
		}) {
			appendPositionedBinding(batch, links, valve, index.rootEvidence, groupSlot(3, instance)+"/valve")
		}
	}
	appendThermalBindings(batch, links, index.zones, index.rootEvidence, 3, zones)
	appendThermalBindings(batch, links, index.circuits, index.rootEvidence, 2, circuits)
}

func controllerReadResource(feed Feed, instance byte, index graphIndex) semreg.ResourceID {
	switch feed.Subject {
	case "system":
		return index.system
	case "circuit":
		return index.circuits[instance]
	case "zone":
		return index.zones[instance]
	case "terminal":
		return index.valves[instance]
	default:
		return ""
	}
}

func (p *Publisher) stageControllerFacts(batch *semreg.PublicationBatch, index graphIndex, readings []DHWReading, links []semreg.IdentityLink, committedLinks map[semreg.NativeBindingID]semreg.ResourceID) map[semreg.CandidateID]publishedDHW {
	current := make(map[semreg.CandidateID]publishedDHW)
	for _, reading := range readings {
		for _, feed := range controllerFeeds {
			if !isControllerFact(feed) {
				continue
			}
			if !matchesThermalReading(feed, reading) {
				continue
			}
			read := reading
			resource := controllerReadResource(feed, read.Instance, index)
			if resource == "" {
				continue
			}
			binding := semreg.NativeBindingID("binding." + string(resource))
			if !slices.ContainsFunc(batch.BindingUpserts, func(row semreg.NativeBinding) bool {
				return row.BindingID == binding
			}) || effectiveResource(binding, links, committedLinks) != resource {
				continue
			}
			read.Resource = string(resource)
			outcome := Apply(feed, read.Reading)
			if outcome.Status != StatusFed || outcome.Value == nil {
				continue
			}
			candidate := readCandidate(batch, binding, outcome, read, "ebusreg.controller.")
			stamp := publishedDHW{received: candidate.Times.ReceivedAt, evidence: candidate.Evidence[0].Digest}
			current[candidate.CandidateID] = stamp
			if p.controllerFacts[candidate.CandidateID] != stamp {
				batch.FactUpserts = append(batch.FactUpserts, candidate)
			}
		}
	}
	for id := range p.controllerFacts {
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
