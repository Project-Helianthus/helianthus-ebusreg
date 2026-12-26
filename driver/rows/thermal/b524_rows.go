package thermal

import semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

// B524QuickMode associates a code of the system special-function register,
// controller group 0x00 register 0x0074, with its name and the overrun that
// register feeds.
type B524QuickMode struct {
	Code    byte
	Name    string
	Overrun semreg.DefinitionID
}

// B524QuickModes returns the documented system special-function modes. Party
// has no overrun here: the zone, circuit, hot-water and ventilation registers
// carry it.
func B524QuickModes() []B524QuickMode {
	return []B524QuickMode{
		{0x00, "dormant", ""},
		{0x01, "ventilation", "thermal.overrun.one_time_ventilation"},
		{0x02, "party", ""},
		{0x03, "away", "thermal.overrun.one_day_away"},
		{0x04, "one_day_at_home", "thermal.overrun.one_day_at_home"},
	}
}
