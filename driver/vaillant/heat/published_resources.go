package heat

import (
	"slices"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// PublishedResources names the resource of each heating record in the last
// committed publication, after operator links. A record without a published
// resource has no entry or an empty identifier. The maps are never changed
// after the commit that produced them, so callers must only read them.
type PublishedResources struct {
	Zones     map[byte]semreg.ResourceID
	Circuits  map[byte]semreg.ResourceID
	Cylinders map[byte]semreg.ResourceID
	// Pumps is keyed by the instance of the circuit that contains the pump.
	Pumps    map[byte]semreg.ResourceID
	HotWater semreg.ResourceID
	Boiler   semreg.ResourceID
	System   semreg.ResourceID
}

// PublishedResources returns the resources of the last committed publication.
// A failed publication keeps them. A statement without a root identity clears
// them.
func (p *Publisher) PublishedResources() PublishedResources {
	if p == nil {
		return PublishedResources{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.published
}

func (p *Publisher) notePublishedResources(published PublishedResources) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.published = published
}

func publishedResources(statement Statement, index graphIndex, resources []semreg.Resource, carried, pending []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) PublishedResources {
	effective := func(resource semreg.ResourceID) semreg.ResourceID {
		bindings := []semreg.NativeBindingID{semreg.NativeBindingID("binding." + string(resource))}
		if resource == index.root {
			bindings = append(bindings, rootBinding(resource))
		}
		for _, binding := range bindings {
			if linkKnown(binding, carried, committed) {
				return effectiveResource(binding, carried, committed)
			}
		}
		return resource
	}
	effectiveByInstance := func(resources map[byte]semreg.ResourceID) map[byte]semreg.ResourceID {
		out := make(map[byte]semreg.ResourceID, len(resources))
		for instance, resource := range resources {
			out[instance] = effective(resource)
		}
		return out
	}
	stores := make(map[byte]semreg.ResourceID, len(statement.Cylinders))
	for _, cylinder := range statement.Cylinders {
		slot := groupSlot(5, cylinder.Instance)
		for _, member := range index.members {
			if member.role == "store" && member.slot == slot {
				stores[cylinder.Instance] = member.id
			}
		}
	}
	published := PublishedResources{
		Zones: effectiveByInstance(index.zones), Circuits: effectiveByInstance(index.circuits), Cylinders: effectiveByInstance(stores),
		Pumps: effectiveByInstance(index.pumps), System: effective(index.system),
	}
	if index.hotWater != "" {
		published.HotWater = effective(index.hotWater)
	}
	generator, _, resolved := DeviceResource(statement, false)
	if resolved && slices.ContainsFunc(resources, func(row semreg.Resource) bool { return row.ResourceID == generator }) {
		published.Boiler = effective(generator)
		// A binding added for the fault alone must respect the operator's link on the boiler root.
		if root := rootBinding(generator); generator == index.root && len(statement.BoilerCeilings) == 0 && linkKnown(root, pending, committed) {
			published.Boiler = effectiveResource(root, carried, committed)
		}
	}
	return published
}

func rootBinding(root semreg.ResourceID) semreg.NativeBindingID {
	return semreg.NativeBindingID("binding.thermal." + digestParts("binding", string(root)))
}

func linkKnown(binding semreg.NativeBindingID, carried []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) bool {
	if _, known := committed[binding]; known {
		return true
	}
	return slices.ContainsFunc(carried, func(link semreg.IdentityLink) bool { return link.BindingID == binding })
}

// qualifyPositionLinks qualifies the link of each native position under a
// root that a device serial anchors. A position under an operator-labelled
// root has no device identity, so its link stays a candidate.
func qualifyPositionLinks(statement Statement, links []semreg.IdentityLink) {
	if chooseRoot(statement).operator {
		return
	}
	for i := range links {
		links[i].State = semreg.LinkQualified
	}
}

// promotion is promoted only when the binding observes the resource through a
// qualified link. It says nothing about the qualification of the fact.
func (p *Publisher) promotion(binding semreg.NativeBindingID, resource semreg.ResourceID, carried []semreg.IdentityLink, committed map[semreg.NativeBindingID]semreg.ResourceID) semreg.Promotion {
	qualified := false
	at := slices.IndexFunc(carried, func(link semreg.IdentityLink) bool { return link.BindingID == binding })
	if at >= 0 {
		qualified = carried[at].State == semreg.LinkQualified && linkedResource(carried[at]) == resource
	} else if linked, known := committed[binding]; known && linked == resource {
		p.mu.Lock()
		qualified = !p.unqualified[binding]
		p.mu.Unlock()
	}
	if qualified {
		return semreg.PromotionPromoted
	}
	return semreg.PromotionUnpromoted
}
