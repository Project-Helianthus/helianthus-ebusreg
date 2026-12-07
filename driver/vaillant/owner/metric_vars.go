package owner

import "expvar"

func metricMap(name string) *expvar.Map {
	if metric, ok := expvar.Get(name).(*expvar.Map); ok {
		return metric
	}
	return expvar.NewMap(name)
}

func metricInt(name string) *expvar.Int {
	if metric, ok := expvar.Get(name).(*expvar.Int); ok {
		return metric
	}
	return expvar.NewInt(name)
}

func metricString(name string) *expvar.String {
	if metric, ok := expvar.Get(name).(*expvar.String); ok {
		return metric
	}
	return expvar.NewString(name)
}

func metricFloat(name string) *expvar.Float {
	if metric, ok := expvar.Get(name).(*expvar.Float); ok {
		return metric
	}
	return expvar.NewFloat(name)
}
