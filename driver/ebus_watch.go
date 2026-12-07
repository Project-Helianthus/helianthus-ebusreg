package driver

import (
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// WatchSummary returns a snapshot of the running instance's shadow cache.
func (f *Factory) WatchSummary(key semdriver.InstanceKey) (engine.WatchSummary, error) {
	acquired, err := f.runningAcquisition(key)
	if err != nil {
		return engine.WatchSummary{}, err
	}
	return acquired.WatchSummary(), nil
}
