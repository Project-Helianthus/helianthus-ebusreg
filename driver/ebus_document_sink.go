package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

// DocumentSink receives synchronous callbacks on the driver's calling goroutine.
// Callbacks may overlap across goroutines. The sink must neither block nor call
// the factory or instance. Treat decoded broadcast values as read-only.
type DocumentSink interface {
	Retained(plane string, fromCache bool, doc []byte)
	Published(plane string, doc []byte)
	NoSupportedHeatSourcePath(active bool)
	EnergyClock(clock func() time.Time)
	LifetimeEnergy(channel, usage string, kwh float64)
	WindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64)
	Broadcast(plane string, values map[string]any)
	Undeliverable(plane string, err error)
}

// TimestampedDocumentSink receives BroadcastAt in place of Broadcast for
// broadcasts forwarded by the retained energy owner.
type TimestampedDocumentSink interface {
	DocumentSink
	BroadcastAt(plane string, values map[string]any, observedAt time.Time)
}

// EnergyReadReferenceDocumentSink can return a reference instant for a native energy read.
// Return the zero time to use the driver's clock.
type EnergyReadReferenceDocumentSink interface {
	DocumentSink
	EnergyReadReference(context.Context) time.Time
}

// TimestampedRegisterDocumentSink receives register callbacks with the retained
// owner's ingestion time. The window reference dates the register key.
type TimestampedRegisterDocumentSink interface {
	DocumentSink
	LifetimeEnergyAt(channel, usage string, kwh float64, observedAt time.Time)
	WindowEnergyAt(channel, usage, period, label string, ref time.Time, kwh float64, observedAt time.Time)
}

// AttachDocumentSink registers a document sink for the instance before Start.
func (f *Factory) AttachDocumentSink(key semdriver.InstanceKey, sink DocumentSink) error {
	switch value := reflect.ValueOf(sink); value.Kind() {
	case reflect.Invalid:
		return fmt.Errorf("nil host sink for instance %q", key)
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		if value.IsNil() {
			return fmt.Errorf("nil host sink for instance %q", key)
		}
	}
	return f.AttachHostSink(key, documentHostSink{sink: sink})
}

type documentHostSink struct {
	sink DocumentSink
}

var _ owner.HostSink = documentHostSink{}

func (s documentHostSink) retained(plane string, fromCache bool, value any) {
	doc, err := json.Marshal(value)
	if err != nil {
		s.sink.Undeliverable(plane, err)
		return
	}
	s.sink.Retained(plane, fromCache, doc)
}

func (s documentHostSink) published(plane string, value any) {
	doc, err := json.Marshal(value)
	if err != nil {
		s.sink.Undeliverable(plane, err)
		return
	}
	s.sink.Published(plane, doc)
}

func (s documentHostSink) SetZones(value []output.Zone) {
	s.retained("zones", false, value)
}

func (s documentHostSink) SetZonesFromCache(value []output.Zone) {
	s.retained("zones", true, value)
}

func (s documentHostSink) SetDHW(value *output.DhwStatus) {
	s.retained("dhw", false, value)
}

func (s documentHostSink) SetDHWFromCache(value *output.DhwStatus) {
	s.retained("dhw", true, value)
}

func (s documentHostSink) SetCircuits(value []output.CircuitStatus) {
	s.retained("circuits", false, value)
}

func (s documentHostSink) SetCircuitsFromCache(value []output.CircuitStatus) {
	s.retained("circuits", true, value)
}

func (s documentHostSink) SetRadioDevices(value []output.RadioDevice) {
	s.retained("radio_devices", false, value)
}

func (s documentHostSink) SetRadioDevicesFromCache(value []output.RadioDevice) {
	s.retained("radio_devices", true, value)
}

func (s documentHostSink) SetBoilerStatus(value *output.BoilerStatus) {
	s.retained("boiler_status", false, value)
}

func (s documentHostSink) SetBoilerStatusFromCache(value *output.BoilerStatus) {
	s.retained("boiler_status", true, value)
}

type systemDocument struct {
	*output.SystemStatus
	Config systemConfigDocument
}

type systemConfigDocument struct {
	output.SystemConfig
	DhwBivalenceBound configBoundDocument
}

type configBoundDocument struct {
	*output.ConfigBound
	ControllerAddress          byte
	ControllerRegistryIdentity output.ControllerRegistryIdentity
}

func (s documentHostSink) retainSystem(value *output.SystemStatus, fromCache bool) {
	if value == nil || value.Config.DhwBivalenceBound == nil {
		s.retained("system", fromCache, value)
		return
	}
	bound := value.Config.DhwBivalenceBound
	s.retained("system", fromCache, systemDocument{
		SystemStatus: value,
		Config: systemConfigDocument{
			SystemConfig: value.Config,
			DhwBivalenceBound: configBoundDocument{
				ConfigBound:                bound,
				ControllerAddress:          bound.ControllerAddress,
				ControllerRegistryIdentity: bound.ControllerRegistryIdentity,
			},
		},
	})
}

func (s documentHostSink) SetSystem(value *output.SystemStatus) {
	s.retainSystem(value, false)
}

func (s documentHostSink) SetSystemFromCache(value *output.SystemStatus) {
	s.retainSystem(value, true)
}

func (s documentHostSink) SetSolar(value *output.SolarStatus) {
	s.retained("solar", false, value)
}

func (s documentHostSink) SetSolarFromCache(value *output.SolarStatus) {
	s.retained("solar", true, value)
}

func (s documentHostSink) SetCylinders(value []output.CylinderStatus) {
	s.retained("cylinders", false, value)
}

func (s documentHostSink) SetCylindersFromCache(value []output.CylinderStatus) {
	s.retained("cylinders", true, value)
}

func (s documentHostSink) SetFunctionModuleInterpretation(value output.FunctionModuleInterpretation) {
	s.retained("function_module", false, value)
}

func (s documentHostSink) SetFunctionModuleInterpretationFromCache(value output.FunctionModuleInterpretation) {
	s.retained("function_module", true, value)
}

func (s documentHostSink) SetSchedules(value *output.ScheduleStatus) {
	s.retained("schedules", false, value)
}

func (s documentHostSink) SetAdapterHardwareInfo(value *output.AdapterHardwareInfo) {
	s.retained("adapter_hardware_info", false, value)
}

func (s documentHostSink) SetVaillantRegulatorCapability(value output.VaillantRegulatorCapability) {
	s.retained("regulator_capability", false, value)
}

func (s documentHostSink) SetNoSupportedHeatSourcePath(active bool) {
	s.sink.NoSupportedHeatSourcePath(active)
}

func (s documentHostSink) SetEnergyClock(clock func() time.Time) {
	s.sink.EnergyClock(clock)
}

// EnergyReadReference forwards the native reader context to the optional document sink capability.
func (s documentHostSink) EnergyReadReference(ctx context.Context) time.Time {
	if sink, ok := s.sink.(EnergyReadReferenceDocumentSink); ok {
		return sink.EnergyReadReference(ctx)
	}
	return time.Time{}
}

func (s documentHostSink) ApplyLifetimeEnergy(channel, usage string, kwh float64) {
	s.sink.LifetimeEnergy(channel, usage, kwh)
}

func (s documentHostSink) ApplyWindowEnergy(channel, usage, period, label string, ref time.Time, kwh float64) {
	s.sink.WindowEnergy(channel, usage, period, label, ref, kwh)
}

func (s documentHostSink) ApplyLifetimeEnergyAt(channel, usage string, kwh float64, observedAt time.Time) {
	if sink, ok := s.sink.(TimestampedRegisterDocumentSink); ok {
		sink.LifetimeEnergyAt(channel, usage, kwh, observedAt)
		return
	}
	s.ApplyLifetimeEnergy(channel, usage, kwh)
}

func (s documentHostSink) ApplyWindowEnergyAt(channel, usage, period, label string, ref time.Time, kwh float64, observedAt time.Time) {
	if sink, ok := s.sink.(TimestampedRegisterDocumentSink); ok {
		sink.WindowEnergyAt(channel, usage, period, label, ref, kwh, observedAt)
		return
	}
	s.ApplyWindowEnergy(channel, usage, period, label, ref, kwh)
}

func (s documentHostSink) ApplyBroadcast(event router.BroadcastEvent) {
	s.sink.Broadcast(event.Plane, broadcastDocumentValues(event))
}

func (s documentHostSink) ApplyBroadcastAt(event router.BroadcastEvent, observedAt time.Time) {
	if sink, ok := s.sink.(TimestampedDocumentSink); ok {
		sink.BroadcastAt(event.Plane, broadcastDocumentValues(event), observedAt)
		return
	}
	s.ApplyBroadcast(event)
}

func broadcastDocumentValues(event router.BroadcastEvent) map[string]any {
	values := make(map[string]any)
	for name, value := range event.Values {
		if value.Valid {
			values[name] = value.Value
		}
	}
	return values
}

func (s documentHostSink) PublishZoneUpdate(value output.Zone) {
	s.published("zone", value)
}

func (s documentHostSink) PublishDHWUpdate(value *output.DhwStatus) {
	s.published("dhw", value)
}

func (s documentHostSink) PublishEnergyUpdate(value *output.EnergyTotals) {
	s.published("energy", value)
}

func (s documentHostSink) PublishBoilerStatusUpdate(value *output.BoilerStatus) {
	s.published("boiler_status", value)
}

func (s documentHostSink) PublishRadioDevicesUpdate(value []output.RadioDevice) {
	s.published("radio_devices", value)
}
