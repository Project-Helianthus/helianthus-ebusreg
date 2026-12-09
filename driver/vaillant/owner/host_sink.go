package owner

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

// HostSink receives retained-state and publication-hub calls synchronously on
// the driver's calling goroutine, starting with cache preload inside Start.
// Retained calls follow the state lock's mutation order. Each hub callback
// follows its publication. The two groups may overlap on different goroutines,
// so the sink must accept concurrent calls. Treat arguments as read-only.
// The sink must neither block nor call the factory or instance. Start preloads
// the cache under the instance lock. No new call is admitted once Stop begins.
// The host owns its state from that point.
type HostSink interface {
	SetZones([]output.Zone)
	SetZonesFromCache([]output.Zone)
	SetDHW(*output.DhwStatus)
	SetDHWFromCache(*output.DhwStatus)
	SetCircuits([]output.CircuitStatus)
	SetCircuitsFromCache([]output.CircuitStatus)
	SetRadioDevices([]output.RadioDevice)
	SetRadioDevicesFromCache([]output.RadioDevice)
	SetBoilerStatus(*output.BoilerStatus)
	SetBoilerStatusFromCache(*output.BoilerStatus)
	SetSystem(*output.SystemStatus)
	SetSystemFromCache(*output.SystemStatus)
	SetSolar(*output.SolarStatus)
	SetSolarFromCache(*output.SolarStatus)
	SetCylinders([]output.CylinderStatus)
	SetCylindersFromCache([]output.CylinderStatus)
	SetFunctionModuleInterpretation(output.FunctionModuleInterpretation)
	SetFunctionModuleInterpretationFromCache(output.FunctionModuleInterpretation)
	SetSchedules(*output.ScheduleStatus)
	SetAdapterHardwareInfo(*output.AdapterHardwareInfo)
	SetVaillantRegulatorCapability(output.VaillantRegulatorCapability)
	SetNoSupportedHeatSourcePath(active bool)
	SetEnergyClock(clock func() time.Time)

	ApplyBroadcast(router.BroadcastEvent)
	ApplyLifetimeEnergy(channel, usage string, kwh float64)
	ApplyWindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64)

	PublishZoneUpdate(output.Zone)
	PublishDHWUpdate(*output.DhwStatus)
	PublishEnergyUpdate(*output.EnergyTotals)
	PublishBoilerStatusUpdate(*output.BoilerStatus)
	PublishRadioDevicesUpdate([]output.RadioDevice)
}

type timestampedRegisterHostSink interface {
	ApplyLifetimeEnergyAt(channel, usage string, kwh float64, observedAt time.Time)
	ApplyWindowEnergyAt(channel, usage, period, label string, ref time.Time, kwh float64, observedAt time.Time)
}

type hostSinkDelivery struct {
	sink    HostSink
	stopped atomic.Bool
}

func (d *hostSinkDelivery) active() HostSink {
	if d == nil || d.stopped.Load() {
		return nil
	}
	return d.sink
}

func (d *hostSinkDelivery) energyReadReference(ctx context.Context) time.Time {
	if sink, ok := d.active().(interface {
		EnergyReadReference(context.Context) time.Time
	}); ok {
		return sink.EnergyReadReference(ctx)
	}
	return time.Time{}
}

// StopHostSink ends delivery to the host before the instance cancels polling.
func (a *Acquisition) StopHostSink() {
	if a == nil {
		return
	}
	if publication := publicationOwner(a.poller); publication != nil && publication.state.hostSink != nil {
		publication.state.hostSink.stopped.Store(true)
	}
}

type hostPublicationEvents struct {
	hub      publicationEvents
	delivery *hostSinkDelivery
}

func (e hostPublicationEvents) PublishZoneUpdate(zone output.Zone) {
	e.hub.PublishZoneUpdate(zone)
	if sink := e.delivery.active(); sink != nil {
		sink.PublishZoneUpdate(zone)
	}
}

func (e hostPublicationEvents) PublishDHWUpdate(status *output.DhwStatus) {
	e.hub.PublishDHWUpdate(status)
	if sink := e.delivery.active(); sink != nil {
		sink.PublishDHWUpdate(status)
	}
}

func (e hostPublicationEvents) PublishEnergyUpdate(totals *output.EnergyTotals) {
	e.hub.PublishEnergyUpdate(totals)
	if sink := e.delivery.active(); sink != nil {
		sink.PublishEnergyUpdate(totals)
	}
}

func (e hostPublicationEvents) PublishBoilerStatusUpdate(status *output.BoilerStatus) {
	e.hub.PublishBoilerStatusUpdate(status)
	if sink := e.delivery.active(); sink != nil {
		sink.PublishBoilerStatusUpdate(status)
	}
}

func (e hostPublicationEvents) PublishRadioDevicesUpdate(devices []output.RadioDevice) {
	e.hub.PublishRadioDevicesUpdate(devices)
	if sink := e.delivery.active(); sink != nil {
		sink.PublishRadioDevicesUpdate(devices)
	}
}
