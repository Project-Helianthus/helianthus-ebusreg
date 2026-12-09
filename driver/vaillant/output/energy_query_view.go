package output

import "reflect"

func isEnergyQueryObservationField(attr viewField) bool {
	switch attr.Key.Local {
	case "energy_point_meta.age_seconds", "energy_point_meta.last_observed_utc":
		return true
	default:
		return false
	}
}

func energyQueryFieldValue(attr viewField, record, value reflect.Value) reflect.Value {
	if isEnergyQueryObservationField(attr) && record.FieldByName("LastObservedUTC").String() == "" {
		return reflect.Value{}
	}
	switch attr.Key.Local {
	case "energy_series.monthly", "energy_series.yearly":
		if value.IsNil() {
			return reflect.MakeSlice(value.Type(), 0, 0)
		}
	}
	return value
}
