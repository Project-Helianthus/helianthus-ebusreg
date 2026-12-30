package owner

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

// thermalGraphPublisher is the registration point the thermal publisher
// attaches to. A nil publisher publishes nothing.
type thermalGraphPublisher interface {
	Publish(ctx context.Context, session semdriver.Session, statement heat.Statement) error
}

// RegisterThermalPublisher attaches the publisher that runs after each native
// view is published. A nil publisher clears the attachment.
func (p *vaillantSemanticPoller) RegisterThermalPublisher(publisher thermalGraphPublisher) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.thermalGraph = publisher
	p.mu.Unlock()
}

func newThermalGraphPublisher() thermalGraphPublisher {
	return &heat.Publisher{}
}

type thermalDraft struct {
	controller        byte
	controllerMissing bool
	boilerAddress     byte
	boilerPresent     bool
	hotWater          bool
	zones             []heat.Zone
	circuits          []heat.Circuit
	cylinders         []heat.Cylinder
	catalog           productids.Catalog
	catalogErr        error
}

func (p *vaillantSemanticPoller) publishThermalGraph() (bool, error) {
	if p == nil {
		return false, nil
	}
	p.mu.Lock()
	publisher := p.thermalGraph
	session := p.installationSession
	ctx := p.installationCtx
	draft := p.thermalDraftLocked()
	p.mu.Unlock()
	if publisher == nil || session == nil || ctx == nil {
		return false, nil
	}
	statement := p.thermalStatement(draft)
	statement.DHWReadings = p.thermalDHWReadings(draft.controller, statement)
	p.attachDHWModeExecutor(ctx, session, draft.controller, statement.DHWReadings)
	p.attachDHWSetpointExecutor(ctx, session, draft.controller, statement.DHWReadings)
	if draft.controller != 0 {
		statement.ControllerReadings = p.thermalControllerReadings(draft.controller, statement.ControllerSerial)
	}
	statement.PumpReadings = p.thermalPumpReadings(statement.HeatPumps)
	statement.ZoneBindings, statement.CircuitBindings = p.thermalBoundPositions(draft.controller, statement)
	statement.ZoneSetpoints = p.thermalZoneSetpoints(ctx, session, draft.controller, statement)
	statement.ZoneModes, statement.ZoneHolds = p.thermalZoneControls(ctx, session, draft.controller, statement)
	statement.BoilerCeilings = p.thermalBoilerCeilings(session, draft, statement)
	statement.GeneratorFault = p.thermalBoilerFault(draft.boilerAddress, statement.GeneratorSerial)
	statement.Programs = p.thermalProgramStatement(draft.controller, statement)
	statement.DHWBoilerDemands, statement.DHWHeatPumps = p.thermalDHWHeatSources(draft, statement)
	if err := publisher.Publish(ctx, session, statement); err != nil {
		return false, err
	}
	p.joinPublishedResources(ctx, publisher)
	p.registerNativeDevices(draft, statement)
	// A heat pump alone on the bus publishes no record of another plane: its
	// graph is the live data that completes the startup.
	if p.publishing() && heat.PumpRooted(statement) {
		p.publication.publishHeatPumpRoot()
	}
	return true, nil
}

// joinPublishedResources lets the retained records name the resources of the
// publisher's last committed publication. The end of the session's context
// ends the join.
func (p *vaillantSemanticPoller) joinPublishedResources(ctx context.Context, publisher thermalGraphPublisher) {
	source, ok := publisher.(interface {
		PublishedResources() heat.PublishedResources
	})
	owner := publicationOwner(p)
	if !ok || owner == nil {
		return
	}
	owner.state.setPublishedResources(func() heat.PublishedResources {
		if ctx.Err() != nil {
			return heat.PublishedResources{}
		}
		return source.PublishedResources()
	})
}

func (provider *retainedSemanticState) setPublishedResources(published func() heat.PublishedResources) {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	provider.publishedResources = published
	provider.mu.Unlock()
}

func (provider *retainedSemanticState) publishedResourcesLocked() heat.PublishedResources {
	if provider.publishedResources == nil {
		return heat.PublishedResources{}
	}
	return provider.publishedResources()
}

func resourceIDPtr(resource semreg.ResourceID) *string {
	if resource == "" {
		return nil
	}
	id := string(resource)
	return &id
}

func instanceResourceID(resources map[byte]semreg.ResourceID, instance int) *string {
	if instance < 0 || instance > math.MaxUint8 {
		return nil
	}
	return resourceIDPtr(resources[byte(instance)])
}

// zoneResourceID reads the native instance from the one-based zone identifier.
func zoneResourceID(resources map[byte]semreg.ResourceID, id string) *string {
	number, err := strconv.Atoi(strings.TrimPrefix(id, "zone-"))
	if err != nil {
		return nil
	}
	return instanceResourceID(resources, number-1)
}

func (p *vaillantSemanticPoller) thermalDraftLocked() thermalDraft {
	draft := thermalDraft{
		controller:        p.controller,
		controllerMissing: p.controller == 0 && (p.controllerEverDiscovered || p.regulatorCapability == productids.ControllerPresent),
		boilerAddress:     p.boilerAddress,
		boilerPresent:     p.boilerAddress != 0 || (p.controller != 0 && p.boiler != nil),
		hotWater:          p.dhw != nil,
		catalog:           p.catalog,
		catalogErr:        p.catalogErr,
	}
	for _, zone := range p.zones {
		if zone == nil || !zone.Present {
			continue
		}
		draft.zones = append(draft.zones, heat.Zone{
			Instance:      zone.Instance,
			Assignment:    cloneUint16Ptr(zone.ConfigurationAssociatedCircuitRaw),
			ValveReported: zone.StateValveStatusRaw != nil,
		})
	}
	for _, circuit := range p.circuits {
		if circuit == nil || !circuit.Active {
			continue
		}
		draft.circuits = append(draft.circuits, heat.Circuit{Instance: circuit.Instance})
	}
	for _, cylinder := range p.solarCylinders {
		if cylinder == nil {
			continue
		}
		draft.cylinders = append(draft.cylinders, heat.Cylinder{Instance: cylinder.Instance})
	}
	return draft
}

func (p *vaillantSemanticPoller) thermalStatement(draft thermalDraft) heat.Statement {
	statement := heat.Statement{
		ControllerPresent: draft.controller != 0,
		ControllerMissing: draft.controllerMissing,
		GeneratorPresent:  draft.boilerPresent,
		HotWater:          draft.hotWater,
		Zones:             draft.zones,
		Circuits:          draft.circuits,
		Cylinders:         draft.cylinders,
	}
	if p != nil && p.reg != nil && draft.controller != 0 {
		if snap, ok := p.reg.LookupEntrySnapshot(draft.controller); ok {
			statement.ControllerSerial = snap.SerialNumber
		}
	}
	if p != nil && p.reg != nil && draft.boilerAddress != 0 {
		if snap, ok := p.reg.LookupEntrySnapshot(draft.boilerAddress); ok {
			statement.GeneratorSerial = snap.SerialNumber
			statement.GeneratorFlow = p.thermalBoilerFlow(draft.boilerAddress, statement.GeneratorSerial)
		}
	}
	statement.HeatPumps = p.heatPumps(draft.catalog, draft.catalogErr)
	sort.Slice(statement.Zones, func(i, j int) bool { return statement.Zones[i].Instance < statement.Zones[j].Instance })
	sort.Slice(statement.Circuits, func(i, j int) bool { return statement.Circuits[i].Instance < statement.Circuits[j].Instance })
	sort.Slice(statement.Cylinders, func(i, j int) bool { return statement.Cylinders[i].Instance < statement.Cylinders[j].Instance })
	return statement
}

func (p *vaillantSemanticPoller) heatPumps(catalog productids.Catalog, catalogErr error) []heat.Pump {
	if p == nil || p.reg == nil {
		return nil
	}
	var pumps []heat.Pump
	p.reg.IterateSnapshots(func(snap registry.DeviceEntrySnapshot) bool {
		if snap.SerialNumber == "" || !isHeatPumpDeviceSnapshotCandidate(snap, catalog, catalogErr) {
			return true
		}
		pumps = append(pumps, heat.Pump{Serial: snap.SerialNumber})
		return true
	})
	sort.Slice(pumps, func(i, j int) bool { return pumps[i].Serial < pumps[j].Serial })
	return pumps
}
