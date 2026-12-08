package driver

import (
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// BusSummary returns the running instance's bus summary as JSON.
func (f *Factory) BusSummary(key string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusSnapshot().Summary)
}

// BusMessages returns the running instance's retained bus messages as JSON.
func (f *Factory) BusMessages(key string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusMessages())
}

// BusPeriodicity returns the running instance's periodicity entries as JSON.
func (f *Factory) BusPeriodicity(key string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusPeriodicity())
}

// BusProtocolSpecimens returns the running instance's specimens for a family as JSON.
func (f *Factory) BusProtocolSpecimens(key, family string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusProtocolSpecimens(family))
}

// BusIdentificationEvidence returns the running instance's identification evidence as JSON.
func (f *Factory) BusIdentificationEvidence(key string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusIdentificationEvidence())
}

// BusMetrics returns the running instance's engine metrics in Prometheus text format.
func (f *Factory) BusMetrics(key string) (string, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return "", err
	}
	return acquired.BusMetrics(), nil
}

func (f *Factory) runningBusAcquisition(key string) (*owner.Acquisition, error) {
	built, err := f.admissionInstance(semdriver.InstanceKey(key))
	if err != nil {
		return nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		return nil, fmt.Errorf("instance %q is not running", key)
	}
	if built.substrate.Lent {
		return nil, fmt.Errorf("instance %q uses a lent substrate", key)
	}
	return built.acquired, nil
}
