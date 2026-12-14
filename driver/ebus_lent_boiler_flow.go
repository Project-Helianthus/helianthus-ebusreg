package driver

import (
	"fmt"
	"reflect"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AdmitLentBoilerFlow admits a lent instance with the host's boiler-flow publication hub.
func (f *Factory) AdmitLentBoilerFlow(
	key semdriver.InstanceKey, source, companion byte, handle any, qualification string,
	declare func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error,
	begin func(any, semreg.AssetID) (any, error),
	readAdmitted func(semreg.AssetID) bool,
	snapshot func(semreg.AssetID) (semreg.Snapshot, error),
) error {
	built, err := f.admissionInstance(key)
	if err != nil {
		return err
	}
	// The whole admission, validation and hub calls included, runs in the admission serialization of
	// Factory.Admit, Factory.Withdraw, the delayed resolution and Stop's withdrawal (admitMu before mu),
	// so a withdrawal cannot clear a publisher that an overlapping admission just installed. The fence
	// does not take admitMu.
	built.admitMu.Lock()
	defer built.admitMu.Unlock()
	built.mu.Lock()
	defer built.mu.Unlock()
	if err := built.checkAdmission(); err != nil {
		return err
	}
	if !built.substrate.Lent {
		return fmt.Errorf("instance %q has no lent bus", key)
	}
	authority, ok := handle.(owner.BoilerThermalHandle)
	if !ok || nilLentBoilerFlowValue(handle) {
		return fmt.Errorf("invalid lent boiler flow handle of type %T", handle)
	}
	if declare == nil || begin == nil || readAdmitted == nil || snapshot == nil {
		return fmt.Errorf("incomplete lent boiler flow publication hub")
	}
	hub := lentBoilerFlowHub{declare: declare, begin: begin, readAdmitted: readAdmitted, snapshot: snapshot}
	return built.acquired.AdmitBoilerThermal(source, companion, hub, authority, qualification)
}

type lentBoilerFlowHub struct {
	declare      func(semreg.AssetID, semreg.SourceID, []semreg.PackValidator, func(semreg.Snapshot) error) error
	begin        func(any, semreg.AssetID) (any, error)
	readAdmitted func(semreg.AssetID) bool
	snapshot     func(semreg.AssetID) (semreg.Snapshot, error)
}

func (h lentBoilerFlowHub) Declare(spec owner.BoilerThermalAssetSpec) error {
	return h.declare(spec.AssetID, spec.SourceID, spec.Validators, spec.OnFenced)
}

func (h lentBoilerFlowHub) Begin(handle owner.BoilerThermalHandle, asset semreg.AssetID) (owner.BoilerThermalTransaction, error) {
	value, err := h.begin(handle, asset)
	if err != nil {
		return nil, err
	}
	tx, ok := value.(owner.BoilerThermalTransaction)
	if !ok || nilLentBoilerFlowValue(value) {
		return nil, fmt.Errorf("invalid lent boiler flow transaction of type %T", value)
	}
	return tx, nil
}

func (h lentBoilerFlowHub) ReadAdmitted(asset semreg.AssetID) bool {
	return h.readAdmitted(asset)
}

func (h lentBoilerFlowHub) Snapshot(asset semreg.AssetID) (semreg.Snapshot, error) {
	return h.snapshot(asset)
}

func nilLentBoilerFlowValue(value any) bool {
	switch typed := reflect.ValueOf(value); typed.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return typed.IsNil()
	default:
		return false
	}
}
