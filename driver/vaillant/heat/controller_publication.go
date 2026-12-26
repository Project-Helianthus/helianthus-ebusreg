package heat

import (
	"slices"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

var controllerFeeds = slices.Concat(SystemFeeds(), CircuitFeeds(), ZoneFeeds(), OverrunFeeds(), sensorStoreFeeds(), PumpFeeds())

// ControllerFactRead identifies B524 reads that can feed a thermal fact.
func ControllerFactRead(reading Reading) bool {
	for _, feed := range controllerFeeds {
		// A feed with a selector is not a B524 register of the controller.
		if isControllerFact(feed) && feed.Selector == "" && feed.Group == reading.Group && feed.Register == reading.Register &&
			reading.Instance >= feed.InstanceMin && reading.Instance <= feed.InstanceMax {
			return true
		}
	}
	return false
}

func isControllerFact(feed Feed) bool {
	if feed.Gap != "" || feed.Hold != "" || feed.Conversion == "capability" || feed.Conversion == "namespace" {
		return false
	}
	if feed.Element != "" {
		return true
	}
	for _, codes := range feed.Codes {
		for _, code := range codes {
			if code.Element != "" {
				return true
			}
		}
	}
	return false
}

func appendControllerBindings(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, readings []DHWReading, zones, circuits []byte) {
	for _, reading := range readings {
		// The store sensors are read in group 0 but do not observe the system.
		if reading.Group == 0 && reading.Instance == 0 && sensorStoreName(reading.Group, reading.Register) == "" {
			appendPositionedBinding(batch, links, index.system, index.rootEvidence, groupSlot(0, 0))
			break
		}
	}
	for name, store := range index.sensorStores {
		appendPositionedBinding(batch, links, store, index.rootEvidence, sensorStoreSlot(name))
	}
	for instance, valve := range index.valves {
		if slices.Contains(zones, instance) && slices.ContainsFunc(readings, func(r DHWReading) bool {
			return r.Group == 3 && r.Instance == instance && r.Register == 0x0012
		}) {
			appendPositionedBinding(batch, links, valve, index.rootEvidence, groupSlot(3, instance)+"/valve")
		}
	}
	for instance, pump := range index.pumps {
		if slices.Contains(circuits, instance) {
			appendPositionedBinding(batch, links, pump, index.rootEvidence, groupSlot(2, instance)+"/pump")
		}
	}
	appendThermalBindings(batch, links, index.zones, index.rootEvidence, 3, zones)
	appendThermalBindings(batch, links, index.circuits, index.rootEvidence, 2, circuits)
}

// appendPumpBindings binds the refrigerant circuit and the compressor of a heat
// pump once a reading of theirs can feed a fact.
func appendPumpBindings(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, readings []DHWReading) {
	bound := make(map[semreg.ResourceID]bool)
	for _, reading := range readings {
		for _, feed := range PumpFeeds() {
			if !isControllerFact(feed) || !matchesThermalReading(feed, reading) {
				continue
			}
			resource := controllerReadResource(feed, reading, index)
			if resource == "" || bound[resource] {
				continue
			}
			bound[resource] = true
			appendPositionedBinding(batch, links, resource, index.rootEvidence, feed.Subject+"/"+reading.PumpSerial)
		}
	}
}

func controllerReadResource(feed Feed, reading DHWReading, index graphIndex) semreg.ResourceID {
	instance := reading.Instance
	switch feed.Subject {
	case "refrigerant":
		return index.refrigerants[reading.PumpSerial]
	case "compressor":
		return index.compressors[reading.PumpSerial]
	case "system":
		return index.system
	case "circuit":
		return index.circuits[instance]
	case "zone":
		return index.zones[instance]
	case "pump":
		return index.pumps[instance]
	case "terminal":
		return index.valves[instance]
	case "store":
		return index.sensorStores[sensorStoreName(feed.Group, feed.Register)]
	default:
		return ""
	}
}

func controllerReadingBound(feed Feed, instance byte, index graphIndex, batch *semreg.PublicationBatch) bool {
	// Controller-level overruns can come from an addressed zone or circuit.
	// Their source position must exist in the same batch as the system fact.
	if feed.Subject != "system" {
		return true
	}
	var source semreg.ResourceID
	switch feed.Group {
	case 2:
		source = index.circuits[instance]
	case 3:
		source = index.zones[instance]
	default:
		return true
	}
	return source != "" && slices.ContainsFunc(batch.BindingUpserts, func(row semreg.NativeBinding) bool {
		return row.BindingID == semreg.NativeBindingID("binding."+string(source))
	})
}

func (p *Publisher) stageControllerFacts(batch *semreg.PublicationBatch, index graphIndex, readings []DHWReading, links []semreg.IdentityLink, committedLinks map[semreg.NativeBindingID]semreg.ResourceID, settings map[zoneSettingKey]managedSetting) map[semreg.CandidateID]publishedDHW {
	current := make(map[semreg.CandidateID]publishedDHW)
	for _, reading := range readings {
		for _, feed := range controllerFeeds {
			if !isControllerFact(feed) {
				continue
			}
			if !matchesThermalReading(feed, reading) || !controllerReadingBound(feed, reading.Instance, index, batch) {
				continue
			}
			read := reading
			resource := controllerReadResource(feed, read, index)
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
			clock := "ebusreg.controller."
			if read.PumpSerial != "" {
				clock = "ebusreg.heatpump."
			}
			candidate := readCandidate(batch, binding, outcome, read, clock)
			// A reading whose next read got no value is not fresh.
			if read.Stale {
				candidate.Quality.Freshness = semreg.FreshnessStale
			}
			candidate.Quality.Promotion = p.promotion(binding, resource, links, committedLinks)
			key := zoneSettingKey{read.Instance, candidate.Key.FactID}
			setting, managed := settings[key]
			managed = managed && binding == setting.route.Route.BindingID
			if managed {
				candidate.Quality.Qualification = semreg.QualificationQualified
				candidate.Quality.Promotion = semreg.PromotionPromoted
			}
			stamp := publicationStamp(candidate, managed)
			current[candidate.CandidateID] = stageReading(batch, &candidate, stamp, p.controllerFacts[candidate.CandidateID])
			if managed {
				setting.candidate = candidate
				settings[key] = setting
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
