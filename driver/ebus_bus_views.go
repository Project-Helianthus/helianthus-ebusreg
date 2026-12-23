package driver

import (
	"encoding/json"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// BusSnapshot returns the running instance's bus summary, retained messages and
// periodicity entries as one JSON document taken from a single call to the
// acquisition's BusSnapshot, so the summary counts, the message list and the
// periodicity entries describe the same moment even while observations arrive.
// The document is the JSON encoding of the engine snapshot: an object with the
// fields "summary", "messages" and "periodicity", whose values are encoded as
// BusSummary, BusMessages and BusPeriodicity encode them, except that the
// engine omits "messages" and "periodicity" when they are empty. The bytes are
// owned by the caller and never change after the call returns. The same errors
// as BusSummary are returned for an unknown key or an instance that is not
// running. The call adds no bus traffic or collector. Identification evidence,
// specimens and metrics stay separate.
func (f *Factory) BusSnapshot(key string) ([]byte, error) {
	acquired, err := f.runningBusAcquisition(key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(acquired.BusSnapshot())
}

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

// BusMetrics returns the running instance's engine metrics in Prometheus text format. For an adapter-direct
// instance the adapter multiplexer families follow them. A planned adapter-direct key that is not running
// returns the adapter families alone, without an error.
func (f *Factory) BusMetrics(key string) (string, error) {
	acquired, err := f.runningBusAcquisition(key)
	adapter := f.adapterMetrics(key)
	if err != nil {
		if adapter != "" {
			return adapter, nil
		}
		return "", err
	}
	return acquired.BusMetrics() + adapter, nil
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
	return built.acquired, nil
}
