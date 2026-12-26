package heat

// DhwFeeds are the hot-water table rows. The differential sensors name no
// store, so they stay native.
func DhwFeeds() []Feed {
	min, max := singleInstance()
	families := families700720()
	return []Feed{
		{
			ID: "dhw.temperature", Subject: "dhw", Group: 0x01, Register: 0x0005,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_temperature", NativeUnit: "°C",
			Element: "thermal.measurement.dhw_temperature", Conversion: "celsius", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "dhw.setpoint", Subject: "dhw", Group: 0x01, Register: 0x0004,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_temperature_setpoint", NativeUnit: "°C",
			Element: "thermal.setpoint.dhw_temperature_setpoint", Conversion: "celsius", Grade: "Proven",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "dhw.pump_active", Subject: "dhw", Group: 0x01, Register: 0x0006,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_pump_active",
			Conversion: "namespace", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary,
			Gap: "hot-water pump active stays native",
		},
		{
			ID: "dhw.flow_setpoint", Subject: "dhw", Group: 0x01, Register: 0x0008,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_flow_temperature_setpoint", NativeUnit: "°C",
			Conversion: "namespace", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary,
			Gap: "hot-water flow setpoint has no pack element on the hot-water subject",
		},
		{
			ID: "dhw.special_function", Subject: "dhw", Group: 0x01, Register: 0x000F,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_special_function_state",
			Conversion: "namespace", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary,
			Gap: "hot-water special function state stays native",
		},
		// The same register as dhw.special_function: that row keeps the native
		// value, these two say what the state means for the hot-water circuit.
		{
			ID: "dhw.boost_state", Subject: "dhw", Group: 0x01, Register: 0x000F,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_special_function_state",
			Element: "thermal.dhw.boost_state", Conversion: "symbol", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: dhwStateCodes("active"),
		},
		{
			ID: "dhw.one_time_overrun", Subject: "dhw", Group: 0x01, Register: 0x000F,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_special_function_state",
			Element: "thermal.dhw.one_time_overrun", Conversion: "symbol", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: dhwStateCodes("running"),
		},
		{
			ID: "dhw.mode", Subject: "dhw", Group: 0x01, Register: 0x0003,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_operating_mode",
			Element: "thermal.mode.dhw", Conversion: "symbol", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
			Codes: map[string][]FeedCode{
				"controller-700": {
					{Value: 0, Label: "Off", Token: "off"},
					{Value: 1, Label: "Auto", Token: "auto"},
					{Value: 2, Label: "Day", Token: "manual"},
				},
				"controller-720": {
					{Value: 0, Label: "Off", Token: "off"},
					{Value: 1, Label: "TimeControlled", Token: "auto"},
					{Value: 2, Label: "Manual", Token: "manual"},
				},
			},
		},
		{
			ID: "store.hot_water_top", Subject: "store", Group: 0x00, Register: 0x009D,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_cylinder_top_temperature", NativeUnit: "°C",
			Element: "thermal.measurement.store_top_temperature", Conversion: "celsius", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "store.hot_water_bottom", Subject: "store", Group: 0x00, Register: 0x009E,
			InstanceMin: min, InstanceMax: max, NativeName: "dhw_cylinder_bottom_temperature", NativeUnit: "°C",
			Element: "thermal.measurement.store_bottom_temperature", Conversion: "celsius", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "store.buffer_top", Subject: "store", Group: 0x00, Register: 0x009F,
			InstanceMin: min, InstanceMax: max, NativeName: "heating_cylinder_top_temperature", NativeUnit: "°C",
			Element: "thermal.measurement.store_top_temperature", Conversion: "celsius", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "store.buffer_bottom", Subject: "store", Group: 0x00, Register: 0x00A0,
			InstanceMin: min, InstanceMax: max, NativeName: "heating_cylinder_bottom_temperature", NativeUnit: "°C",
			Element: "thermal.measurement.store_bottom_temperature", Conversion: "celsius", Grade: "Hypothesis",
			Families: families, SourceRank: sourceRankPrimary,
		},
		{
			ID: "store.differential_1", Subject: "store", Group: 0x08, Register: 0x0005,
			InstanceMin: min, InstanceMax: max, NativeName: "differential_control_sensor_1_temperature", NativeUnit: "°C",
			Conversion: "namespace", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary,
			Gap: "differential sensor has no cylinder identity",
		},
		{
			ID: "store.differential_2", Subject: "store", Group: 0x08, Register: 0x0006,
			InstanceMin: min, InstanceMax: max, NativeName: "differential_control_sensor_2_temperature", NativeUnit: "°C",
			Conversion: "namespace", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary,
			Gap: "differential sensor has no cylinder identity",
		},
	}
}

// dhwStateCodes gives each documented special-function code its state. Only
// the one-time tank loading, code 9, has the loading token.
func dhwStateCodes(loading string) map[string][]FeedCode {
	var codes []FeedCode
	for _, code := range dhwOverrunCodes() {
		token := "inactive"
		if code.Value == 9 {
			token = loading
		}
		codes = append(codes, FeedCode{Value: code.Value, Label: code.Label, Token: token})
	}
	return map[string][]FeedCode{"controller-700": codes, "controller-720": codes}
}

// sensorStoreFeeds are the rows of the sensors in the hot-water cylinder and
// in the buffer.
func sensorStoreFeeds() []Feed {
	var feeds []Feed
	for _, feed := range DhwFeeds() {
		if sensorStoreName(feed.Group, feed.Register) != "" {
			feeds = append(feeds, feed)
		}
	}
	return feeds
}

// sensorStoreName names the store that holds a sensor register.
func sensorStoreName(group byte, register uint16) string {
	switch {
	case group != 0x00:
		return ""
	case register == 0x009D || register == 0x009E:
		return "hot-water-cylinder"
	case register == 0x009F || register == 0x00A0:
		return "buffer"
	default:
		return ""
	}
}
