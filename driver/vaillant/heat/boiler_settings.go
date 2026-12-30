package heat

import (
	"reflect"
	"strconv"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

// BoilerCeiling is a fresh addressed ceiling observation and its write owner.
type BoilerCeiling struct {
	Reading                DHWReading
	Quantity               semreg.Quantity
	MinCelsius, MaxCelsius int64
	Executor               semdriver.Executor
}

func boilerCeilingName(register uint16) string {
	// The native heating hook also probes a fallback. Only the two mapped
	// primary selectors have managed routes.
	switch register {
	case 0x0e04:
		return "heat_generator_heating_flow_temperature_maximum"
	case 0x0f04:
		return "heat_generator_dhw_charging_flow_temperature_maximum"
	default:
		return ""
	}
}

// BoilerCeilingOperation identifies the released operation for a managed B509 selector.
func BoilerCeilingOperation(register uint16) semreg.DefinitionID {
	if name := boilerCeilingName(register); name != "" {
		return semreg.DefinitionID("thermal.operation.set_" + name)
	}
	return ""
}

type boilerSettingState struct {
	facts        map[semreg.CandidateID]publishedDHW
	capabilities map[semreg.CandidateID]semreg.CapabilityInstance
	sources      map[semreg.CandidateID]bool
	executors    map[semreg.CapabilityInstanceID]settingExecutorRegistration
}

type boilerSettingBatch struct {
	settings     map[semreg.CandidateID]managedSetting
	facts        map[semreg.CandidateID]publishedDHW
	capabilities map[semreg.CandidateID]semreg.CapabilityInstance
	registered   map[semreg.CapabilityInstanceID]settingExecutorRegistration
}

func appendGeneratorBinding(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, statement Statement) (semreg.NativeBindingID, semreg.ResourceID) {
	resource, _, resolved := DeviceResource(statement, false)
	if !resolved || len(statement.BoilerCeilings) == 0 && statement.GeneratorFault == nil && statement.GeneratorFlow == nil {
		return "", ""
	}
	return appendPositionedBinding(batch, links, resource, "generator-serial "+statement.GeneratorSerial, "B509 configuration"), resource
}

func (p boilerSettingState) stage(batch *semreg.PublicationBatch, registry semdriver.NativeRegistry, ceilings []BoilerCeiling, resource semreg.ResourceID, binding semreg.NativeBindingID) boilerSettingBatch {
	staged := boilerSettingBatch{settings: make(map[semreg.CandidateID]managedSetting), facts: make(map[semreg.CandidateID]publishedDHW),
		capabilities: make(map[semreg.CandidateID]semreg.CapabilityInstance), registered: make(map[semreg.CapabilityInstanceID]settingExecutorRegistration)}
	rooted, ok := registry.(interface{ Root() semdriver.NodeRef })
	if ok && binding != "" {
		for _, ceiling := range ceilings {
			p.stageCeiling(batch, &staged, rooted.Root(), ceiling, resource, binding)
		}
	}
	for id := range p.facts {
		if _, ok := staged.facts[id]; !ok {
			batch.FactWithdrawals = append(batch.FactWithdrawals, id)
		}
	}
	for id, previous := range p.capabilities {
		if staged.capabilities[id].InstanceID != previous.InstanceID {
			batch.CapabilityWithdrawals = append(batch.CapabilityWithdrawals, previous.InstanceID)
		}
	}
	return staged
}

func (p boilerSettingState) stageCeiling(batch *semreg.PublicationBatch, staged *boilerSettingBatch, producer semdriver.NodeRef, ceiling BoilerCeiling, resource semreg.ResourceID, binding semreg.NativeBindingID) {
	reading := ceiling.Reading
	name := boilerCeilingName(reading.Register)
	age := reading.EvaluatedAt.Sub(reading.ReceivedAt)
	if name == "" || ceiling.Executor == nil || reading.ReceivedAt.Before(reading.ClockStart) ||
		reading.FreshFor >= reading.RetainFor || age < 0 || age >= reading.FreshFor {
		return
	}
	field := thermalDefinition(semreg.DefinitionID("thermal.limit." + name))
	owner := string(resource)
	key := semreg.FactKey{PackID: field.Pack.ID, PackVersion: field.Pack.Version, FactID: field.ID,
		Dimensions: []semreg.Dimension{{ID: "thermal.dimension.heat_generator", Value: semreg.Value{Kind: semreg.ValueText, Text: &owner}}}}
	candidate := readCandidate(batch, binding, Outcome{
		Feed: Feed{ID: name}, Key: key, Grade: "Proven", Evidence: "B509 boiler configuration read",
		Value: &semreg.Value{Kind: semreg.ValueQuantity, Quantity: &ceiling.Quantity},
	}, reading, "ebusreg.boiler.")
	candidate.Quality.Promotion = semreg.PromotionPromoted
	id := candidate.CandidateID
	limits := &semdriver.ValueLimits{Min: ceilingKelvin(ceiling.MinCelsius), Max: ceilingKelvin(ceiling.MaxCelsius),
		Step:     &semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: "625", Exponent10: -4}},
		Origin:   semdriver.LimitSpecification,
		Evidence: []semreg.EvidenceRef{evidenceRef("api/v1/mappings/ebus-boiler-flow-temperature-limits.md " + name)},
	}
	capability := p.capabilities[id].InstanceID
	if capability == "" || !reflect.DeepEqual(p.executors[capability].executor, ceiling.Executor) {
		capability = semreg.CapabilityInstanceID("capability." + name + "." + owner + "." + string(batch.Sequence))
	}
	service := semreg.ServiceInstanceID("service." + owner)
	element := semdriver.Element{Subject: semdriver.NodeRef{Bridge: producer.Bridge, ID: resource}, Key: key}
	setting := managedSetting{executor: ceiling.Executor, candidate: candidate, route: semdriver.SettingRoute{
		For: element, Owner: semdriver.SourceRef{For: element, Producer: producer, PathKey: name},
		Operation: thermalDefinition(BoilerCeilingOperation(reading.Register)), Limits: limits,
		Route: operation.Route{BindingID: binding, ServiceInstance: service, CapabilityInstance: capability,
			SourceID: batch.SourceID, SourceEpochID: batch.SourceEpochID, DriverGeneration: batch.DriverGeneration},
	}}
	stamp := publishedDHW{received: candidate.Times.ReceivedAt, evidence: candidate.Evidence[0].Digest, qualified: true}
	staged.facts[id] = stageReading(batch, &candidate, stamp, p.facts[id])
	if len(staged.settings) == 0 {
		stageSettingService(batch, setting.route.Route, resource, "thermal.service.heat_generator")
	}
	staged.settings[id] = setting
	staged.capabilities[id] = stageSettingCapability(batch, setting, semreg.DefinitionID("thermal.capability.set_"+name), p.capabilities[id])
}

func ceilingKelvin(celsius int64) *semreg.Quantity {
	return &semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: strconv.FormatInt(100*celsius+27315, 10), Exponent10: -2}}
}

func (b boilerSettingBatch) declare(p boilerSettingState, session semdriver.Session, tx semdriver.PublicationTransaction, facts []semreg.FactCandidate) error {
	for id, setting := range b.settings {
		previous := p.capabilities[id].InstanceID
		if err := declareSetting(tx, facts, setting, p.sources[id], previous); err != nil {
			return err
		}
		capability := setting.route.Route.CapabilityInstance
		if capability != previous {
			unregister, err := session.RegisterExecutor(setting.route, setting.executor)
			if err != nil {
				return err
			}
			b.registered[capability] = settingExecutorRegistration{route: setting.route, executor: setting.executor, unregister: unregister}
		}
	}
	return nil
}

func (b boilerSettingBatch) abort() {
	for _, executor := range b.registered {
		executor.unregister()
	}
}

func (b boilerSettingBatch) commit(p *boilerSettingState) {
	if p.sources == nil {
		p.sources = make(map[semreg.CandidateID]bool)
	}
	for id := range b.settings {
		p.sources[id] = true
	}
	for id, previous := range p.capabilities {
		if b.capabilities[id].InstanceID != previous.InstanceID {
			p.executors[previous.InstanceID].unregister()
			delete(p.executors, previous.InstanceID)
		}
	}
	if p.executors == nil {
		p.executors = b.registered
	} else {
		for id, executor := range b.registered {
			p.executors[id] = executor
		}
	}
	p.facts, p.capabilities = b.facts, b.capabilities
}
