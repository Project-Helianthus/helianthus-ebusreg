package owner

import (
	"context"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/types"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/router"
)

func (o *vaillantSemanticPublication) runBroadcasts(ctx context.Context, events <-chan router.BroadcastEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-events:
			if !ok || ctx.Err() != nil {
				return
			}
			if totals, updated := o.state.ApplyBroadcast(event); updated {
				o.events.PublishEnergyUpdate(totals)
			}
		}
	}
}

func (provider *retainedSemanticState) ApplyBroadcast(event router.BroadcastEvent) (*output.EnergyTotals, bool) {
	if provider == nil || provider.energyMerge == nil {
		return nil, false
	}
	observedAt := provider.energyNow()
	provider.mu.Lock()
	if sink := provider.hostSink.active(); sink != nil {
		if timestamped, ok := sink.(interface {
			ApplyBroadcastAt(router.BroadcastEvent, time.Time)
		}); ok {
			timestamped.ApplyBroadcastAt(event, observedAt)
		} else {
			sink.ApplyBroadcast(event)
		}
	}
	accepted := provider.applyEnergy(event.Values, observedAt)
	provider.mu.Unlock()
	if !accepted {
		return nil, false
	}
	provider.retainEnergySnapshot(observedAt)
	return provider.EnergyTotals(), true
}

func (provider *retainedSemanticState) applyEnergy(values map[string]types.Value, now time.Time) bool {
	wh, ok := floatValue(values, "wh")
	if !ok {
		return false
	}
	source, ok := stringValue(values, "source")
	if !ok {
		return false
	}
	usage, ok := stringValue(values, "usage")
	if !ok {
		return false
	}
	period, ok := stringValue(values, "period")
	if !ok {
		return false
	}

	switch source {
	case "gas", "electricity", "solar":
	default:
		return false
	}
	switch usage {
	case "hot_water", "heating", "cooling":
	default:
		return false
	}

	var key energyMergeKey
	switch period {
	case "day":
		if !matchesToday(values, now) {
			return false
		}
		key = energyWindowKey(source, usage, "day", "", now)
	case "year":
		year, ok := uintValue(values, "year")
		if !ok || (int(year) != now.Year() && int(year) != now.Year()-1) {
			return false
		}
		key = energyMergeKey{Channel: source, Usage: usage, Period: "year", Year: int(year)}
	default:
		return false
	}
	return provider.energyMerge.Apply(key, wh/1000, energySourceBroadcast, now)
}

func matchesToday(values map[string]types.Value, now time.Time) bool {
	year, okYear := uintValue(values, "year")
	month, okMonth := uintValue(values, "month")
	day, okDay := uintValue(values, "day")
	return okYear && okMonth && okDay &&
		int(year) == now.Year() && int(month) == int(now.Month()) && int(day) == now.Day()
}

func stringValue(values map[string]types.Value, key string) (string, bool) {
	value := values[key]
	text, ok := value.Value.(string)
	return text, value.Valid && ok
}

func floatValue(values map[string]types.Value, key string) (float64, bool) {
	value := values[key]
	if !value.Valid {
		return 0, false
	}
	switch number := value.Value.(type) {
	case float32:
		return float64(number), true
	case float64:
		return number, true
	case int:
		return float64(number), true
	case int32:
		return float64(number), true
	case int64:
		return float64(number), true
	case uint:
		return float64(number), true
	case uint32:
		return float64(number), true
	case uint64:
		return float64(number), true
	default:
		return 0, false
	}
}

func uintValue(values map[string]types.Value, key string) (uint, bool) {
	value := values[key]
	if !value.Valid {
		return 0, false
	}
	switch number := value.Value.(type) {
	case uint8:
		return uint(number), true
	case uint16:
		return uint(number), true
	case uint32:
		return uint(number), true
	case uint64:
		return uint(number), true
	case uint:
		return number, true
	case int:
		return uint(number), number >= 0
	case int32:
		return uint(number), number >= 0
	case int64:
		return uint(number), number >= 0
	default:
		return 0, false
	}
}
