package heat

import (
	"reflect"
	"slices"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

const zoneSetpointField = "thermal.setpoint.temperature_setpoint"

// ZoneSetpoint holds the limits and the owner for a currently writable zone.
type ZoneSetpoint struct {
	Limits   *semdriver.ValueLimits
	Executor semdriver.Executor
}

type managedSetting struct {
	route     semdriver.SettingRoute
	executor  semdriver.Executor
	candidate semreg.FactCandidate
}

type settingExecutorRegistration struct {
	route      semdriver.SettingRoute
	executor   semdriver.Executor
	unregister func()
}

func thermalDefinition(id semreg.DefinitionID) semreg.DefinitionRef {
	return semreg.DefinitionRef{Pack: semreg.PackRef{ID: "helianthus.pack.thermal", Version: "1.0.0"}, ID: id, Version: "1.0.0"}
}

func (p *Publisher) zoneSettings(batch *semreg.PublicationBatch, registry semdriver.NativeRegistry, index graphIndex, statement Statement, links, pending []semreg.IdentityLink, operator map[semreg.NativeBindingID]semreg.ResourceID, qualified map[semreg.NativeBindingID]semreg.Uint64) map[byte]managedSetting {
	for i := range links {
		if revision, ok := qualified[links[i].BindingID]; ok {
			links[i].State, links[i].Revision = semreg.LinkQualified, revision
		}
	}
	if len(statement.ZoneSetpoints) == 0 || registry == nil {
		return nil
	}
	rooted, ok := registry.(interface{ Root() semdriver.NodeRef })
	if !ok {
		return nil
	}
	producer := rooted.Root()
	settings := make(map[byte]managedSetting)
	for _, read := range statement.ControllerReadings {
		setting, ok := statement.ZoneSetpoints[read.Instance]
		if !ok || read.Group != 3 || read.Register != 0x0022 || read.EvaluatedAt.Sub(read.ReceivedAt) >= read.FreshFor {
			continue
		}
		resource := index.zones[read.Instance]
		binding := semreg.NativeBindingID("binding." + string(resource))
		if !qualifySettingBinding(links, pending, operator, binding, resource, qualified) {
			continue
		}
		zone := string(resource)
		capability := p.zoneCapabilities[resource].InstanceID
		// The Session appends route declarations. Reuse an unchanged route and
		// retire its capability when a different limit declaration replaces it.
		if capability == "" || !reflect.DeepEqual(p.zoneExecutors[capability].route.Limits, setting.Limits) {
			capability = semreg.CapabilityInstanceID("capability.temperature." + zone + "." + string(batch.Sequence))
		}
		field := thermalDefinition(zoneSetpointField)
		element := semdriver.Element{
			Subject: semdriver.NodeRef{Bridge: producer.Bridge, ID: resource},
			Key: semreg.FactKey{PackID: field.Pack.ID, PackVersion: field.Pack.Version, FactID: field.ID,
				Dimensions: []semreg.Dimension{{ID: "thermal.dimension.zone", Value: semreg.Value{Kind: semreg.ValueText, Text: &zone}}}},
		}
		settings[read.Instance] = managedSetting{
			executor: setting.Executor,
			route: semdriver.SettingRoute{
				For: element, Owner: semdriver.SourceRef{For: element, Producer: producer, PathKey: "zone.manual_setpoint"},
				Operation: thermalDefinition("thermal.operation.set_temperature"), Limits: setting.Limits,
				Route: operation.Route{BindingID: binding, ServiceInstance: semreg.ServiceInstanceID("service." + zone),
					CapabilityInstance: capability,
					SourceID:           batch.SourceID, SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration},
			},
		}
	}
	return settings
}

func qualifySettingBinding(links, pending []semreg.IdentityLink, operator map[semreg.NativeBindingID]semreg.ResourceID, binding semreg.NativeBindingID, resource semreg.ResourceID, qualified map[semreg.NativeBindingID]semreg.Uint64) bool {
	for _, link := range pending {
		if link.BindingID == binding {
			return link.State == semreg.LinkQualified && linkedResource(link) == resource
		}
	}
	if linked, exists := operator[binding]; exists {
		return linked == resource
	}
	for i := range links {
		link := &links[i]
		if link.BindingID == binding && linkedResource(*link) == resource {
			if link.State != semreg.LinkQualified {
				link.State, link.Revision = semreg.LinkQualified, nextObjectRevision(link.Revision)
				qualified[binding] = link.Revision
			}
			return true
		}
	}
	return false
}

func (p *Publisher) stageZoneCapabilities(batch *semreg.PublicationBatch, settings map[byte]managedSetting) map[semreg.ResourceID]semreg.CapabilityInstance {
	current := make(map[semreg.ResourceID]semreg.CapabilityInstance, len(settings))
	for instance, setting := range settings {
		fact := setting.candidate
		if fact.Value == nil {
			delete(settings, instance)
			continue
		}
		route := setting.route.Route
		resource := setting.route.For.Subject.ID
		stageSettingService(batch, route, resource, "thermal.service.zone")
		capability := stageSettingCapability(batch, setting, "thermal.capability.set_temperature", p.zoneCapabilities[resource])
		current[resource] = capability
	}
	for resource, previous := range p.zoneCapabilities {
		if current[resource].InstanceID != previous.InstanceID {
			batch.CapabilityWithdrawals = append(batch.CapabilityWithdrawals, previous.InstanceID)
		}
	}
	return current
}

func sortSettingChanges(batch *semreg.PublicationBatch) {
	slices.Sort(batch.FactWithdrawals)
	slices.SortFunc(batch.FactUpserts, func(a, b semreg.FactCandidate) int {
		return strings.Compare(string(a.CandidateID), string(b.CandidateID))
	})
	slices.Sort(batch.CapabilityWithdrawals)
	slices.SortFunc(batch.CapabilityUpserts, func(a, b semreg.CapabilityInstance) int {
		return strings.Compare(string(a.InstanceID), string(b.InstanceID))
	})
	slices.SortFunc(batch.ServiceUpserts, func(a, b semreg.ServiceInstance) int {
		return strings.Compare(string(a.InstanceID), string(b.InstanceID))
	})
}

func stageSettingService(batch *semreg.PublicationBatch, route operation.Route, resource semreg.ResourceID, definition semreg.DefinitionID) {
	batch.ServiceUpserts = append(batch.ServiceUpserts, semreg.ServiceInstance{
		InstanceID: route.ServiceInstance, AssetID: batch.AssetID, Definition: thermalDefinition(definition),
		BindingID: route.BindingID, SourceEpochID: route.SourceEpochID, DriverGeneration: route.DriverGeneration,
		Resource: &resource, Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable, Revision: "1",
	})
}

func stageSettingCapability(batch *semreg.PublicationBatch, setting managedSetting, definition semreg.DefinitionID, previous semreg.CapabilityInstance) semreg.CapabilityInstance {
	route := setting.route.Route
	capability := semreg.CapabilityInstance{
		InstanceID: route.CapabilityInstance, AssetID: batch.AssetID, Definition: thermalDefinition(definition),
		ServiceInstance: route.ServiceInstance, BindingID: route.BindingID, SourceEpochID: route.SourceEpochID, DriverGeneration: route.DriverGeneration,
		Qualification: semreg.QualificationQualified, Availability: semreg.AvailabilityAvailable, Revision: "1",
		Constraints: []semreg.TypedField{{ID: setting.route.For.Key.FactID, Value: *setting.candidate.Value}}, ActivationEvidence: setting.route.Limits.Evidence,
	}
	if previous.InstanceID == capability.InstanceID {
		capability.Revision = previous.Revision
		if !reflect.DeepEqual(capability, previous) {
			capability.Revision = nextObjectRevision(previous.Revision)
		}
	}
	batch.CapabilityUpserts = append(batch.CapabilityUpserts, capability)
	return capability
}

func (p *Publisher) declareZoneSettings(session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, settings map[byte]managedSetting) error {
	for _, setting := range settings {
		resource := setting.route.For.Subject.ID
		if err := declareSetting(tx, facts, setting, p.zoneSources[resource], p.zoneCapabilities[resource].InstanceID); err != nil {
			return err
		}
		if err := p.registerZoneExecutor(session, setting); err != nil {
			return err
		}
	}
	return nil
}

func declareSetting(tx semdriver.PublicationTransaction, facts []semreg.FactCandidate, setting managedSetting, sourceKnown bool, previous semreg.CapabilityInstanceID) error {
	route := setting.route
	source := semdriver.Source{For: route.For, Producer: route.Owner.Producer, PathKey: route.Owner.PathKey, Priority: sourceRankPrimary}
	if !sourceKnown {
		if err := tx.DeclareSource(source); err != nil {
			return err
		}
	}
	for _, fact := range facts {
		if fact.CandidateID == setting.candidate.CandidateID {
			if err := tx.StageSample(semdriver.Sample{From: source, Candidate: fact}); err != nil {
				return err
			}
		}
	}
	if previous != route.Route.CapabilityInstance {
		return tx.DeclareSettingRoute(route)
	}
	return nil
}

func (p *Publisher) registerZoneExecutor(session semdriver.Session, setting managedSetting) error {
	id := setting.route.Route.CapabilityInstance
	if registered, ok := p.zoneExecutors[id]; ok {
		if reflect.DeepEqual(registered.route, setting.route) && reflect.DeepEqual(registered.executor, setting.executor) {
			return nil
		}
		registered.unregister()
		delete(p.zoneExecutors, id)
	}
	unregister, err := session.RegisterExecutor(setting.route, setting.executor)
	if err != nil {
		return err
	}
	if p.zoneExecutors == nil {
		p.zoneExecutors = make(map[semreg.CapabilityInstanceID]settingExecutorRegistration)
	}
	p.zoneExecutors[id] = settingExecutorRegistration{route: setting.route, executor: setting.executor, unregister: unregister}
	return nil
}

func (p *Publisher) removeZoneExecutors(settings map[byte]managedSetting) {
	for id, registered := range p.zoneExecutors {
		found := false
		for _, setting := range settings {
			if setting.route.Route.CapabilityInstance == id {
				found = true
				break
			}
		}
		if !found {
			registered.unregister()
			delete(p.zoneExecutors, id)
		}
	}
}
