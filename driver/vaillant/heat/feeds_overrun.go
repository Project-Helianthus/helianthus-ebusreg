package heat

import thermalrows "github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"

// OverrunFeeds are the special-function rows. A documented code feeds an
// overrun only when its label states that overrun. A quick veto, a holiday or
// bank holiday without the one-day qualifier and the codes of the ventilation
// rows other than party and system off keep their native value. The system
// quick mode feeds one-time ventilation, one day away and one day at home.
func OverrunFeeds() []Feed {
	families := families700720()
	zoneMin, zoneMax := indexedInstance()
	singleMin, singleMax := singleInstance()
	quickModes := systemQuickModeCodes()
	return []Feed{
		{
			ID: "overrun.system", Subject: "system", Group: 0x00, Register: 0x0074,
			InstanceMin: singleMin, InstanceMax: singleMax, NativeName: "special_function_mode",
			Conversion: "symbol", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-700": quickModes,
				"controller-720": quickModes,
			},
		},
		{
			ID: "overrun.zone", Subject: "system", Group: 0x03, Register: 0x001B,
			InstanceMin: zoneMin, InstanceMax: zoneMax, NativeName: "zone_special_function_state",
			Conversion: "symbol", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-700": zoneOverrun700(),
				"controller-720": zoneOverrun720(),
			},
		},
		{
			ID: "overrun.circuit", Subject: "system", Group: 0x02, Register: 0x001D,
			InstanceMin: zoneMin, InstanceMax: zoneMax, NativeName: "circuit_special_function_mode",
			Conversion: "symbol", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-700": {
					{Value: 0, Label: "no quick mode", None: true},
					{Value: 2, Label: "party", Token: "active", Element: "thermal.overrun.party"},
					{Value: 4, Label: "one-day holiday", Token: "active", Element: "thermal.overrun.one_day_away"},
					{Value: 5, Label: "one-day bank holiday", Token: "active", Element: "thermal.overrun.one_day_at_home"},
					{Value: 6, Label: "cylinder boost", Token: "active", Element: "thermal.overrun.one_time_dhw"},
					{Value: 255, Label: "no action needed", None: true},
				},
				"controller-720": {
					{Value: 0, Label: "no quick mode", None: true},
					{Value: 6, Label: "one-time cylinder loading", Token: "active", Element: "thermal.overrun.one_time_dhw"},
					{Value: 255, Label: "no action needed", None: true},
				},
			},
		},
		{
			ID: "overrun.dhw", Subject: "system", Group: 0x01, Register: 0x000F,
			InstanceMin: singleMin, InstanceMax: singleMax, NativeName: "dhw_special_function_state",
			Conversion: "symbol", Grade: "Hypothesis", Families: families, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-700": dhwOverrunCodes(),
				"controller-720": dhwOverrunCodes(),
			},
		},
		{
			ID: "overrun.ventilation_other", Subject: "system", Group: 0x09, Register: 0x0004,
			InstanceMin: zoneMin, InstanceMax: zoneMax, NativeName: "ventilation_special_function_state",
			Conversion: "symbol", Grade: "Unknown", Families: []string{"controller-720"}, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-720": {
					{Value: 0, Label: "NoSpecialFunctionActive", None: true},
					{Value: 1, Label: "VentilationBoost"},
					{Value: 7, Label: "Holiday"},
					{Value: 10, Label: "SystemOff", Token: "active", Element: "thermal.overrun.hvac_system_off"},
				},
			},
		},
		{
			ID: "overrun.ventilation", Subject: "system", Group: 0x00, Register: 0x00A4,
			InstanceMin: singleMin, InstanceMax: singleMax, NativeName: "ventilation_special_function_state",
			Conversion: "symbol", Grade: "Unknown", Families: []string{"controller-700"}, SourceRank: sourceRankPrimary, KeepNative: true,
			Codes: map[string][]FeedCode{
				"controller-700": {
					{Value: 0, Label: "No special function active", None: true},
					{Value: 1, Label: "Ventilation boost"},
					{Value: 3, Label: "Party", Token: "active", Element: "thermal.overrun.party"},
					{Value: 5, Label: "One day holiday"},
					{Value: 6, Label: "One day bank holiday"},
					{Value: 7, Label: "Holiday"},
					{Value: 8, Label: "BankHoliday"},
					{Value: 10, Label: "SystemOff", Token: "active", Element: "thermal.overrun.hvac_system_off"},
				},
			},
		},
	}
}

func systemQuickModeCodes() []FeedCode {
	var codes []FeedCode
	for _, mode := range thermalrows.B524QuickModes() {
		code := FeedCode{Value: int(mode.Code), Label: mode.Name, None: mode.Code == 0}
		if mode.Overrun != "" {
			code.Token, code.Element = "active", string(mode.Overrun)
		}
		codes = append(codes, code)
	}
	return codes
}

func zoneOverrun700() []FeedCode {
	return []FeedCode{
		{Value: 0, Label: "NoQuickMode", None: true},
		{Value: 1, Label: "VentilationBoost", Token: "active", Element: "thermal.overrun.one_time_ventilation"},
		{Value: 3, Label: "Party", Token: "active", Element: "thermal.overrun.party"},
		{Value: 4, Label: "QuickVeto"},
		{Value: 5, Label: "OneDayHoliday", Token: "active", Element: "thermal.overrun.one_day_away"},
		{Value: 6, Label: "OneDayBankHoliday", Token: "active", Element: "thermal.overrun.one_day_at_home"},
		{Value: 7, Label: "Holiday"},
		{Value: 8, Label: "BankHoliday"},
		{Value: 10, Label: "SystemOff", Token: "active", Element: "thermal.overrun.hvac_system_off"},
	}
}

func zoneOverrun720() []FeedCode {
	return []FeedCode{
		{Value: 0, Label: "NoSpecialFunctionActive", None: true},
		{Value: 1, Label: "VentilationBoost", Token: "active", Element: "thermal.overrun.one_time_ventilation"},
		{Value: 4, Label: "QuickVeto"},
		{Value: 7, Label: "Holiday"},
		{Value: 10, Label: "SystemOff", Token: "active", Element: "thermal.overrun.hvac_system_off"},
	}
}

func dhwOverrunCodes() []FeedCode {
	return []FeedCode{
		{Value: 0, Label: "NoSpecialFunctionActive", None: true},
		{Value: 3, Label: "Party", Token: "active", Element: "thermal.overrun.party"},
		{Value: 5, Label: "One day holiday", Token: "active", Element: "thermal.overrun.one_day_away"},
		{Value: 6, Label: "One day bank holiday", Token: "active", Element: "thermal.overrun.one_day_at_home"},
		{Value: 7, Label: "Holiday"},
		{Value: 8, Label: "BankHoliday"},
		{Value: 9, Label: "OneTimeTankloading", Token: "active", Element: "thermal.overrun.one_time_dhw"},
		{Value: 10, Label: "SystemOff", Token: "active", Element: "thermal.overrun.hvac_system_off"},
	}
}
