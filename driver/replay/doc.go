// Package replay compares indexed eBUS behavior at the factory boundary.
//
// The whole-session comparison expands provider and MCP views and projects
// publications and views before comparing them. It treats null, empty arrays
// and empty objects as absence for Enumerations, RegisterDirections,
// CatalogueDirections, ResidualFields, CandidateFields, Selectors and
// Operations, and for Catalogue and Ventilation under System. When both sides
// are empty these members produce no lines. A nonempty member stays visible.
// OutdoorTemperatureDailyAverage and OutdoorTemperatureAvg24h compare under
// OutdoorTemperatureAvg24h. FunctionModuleConfigurationCode and
// ModuleConfigurationVR71 compare under ModuleConfigurationVR71. Registry
// leaves are keyed by path and withdrawals are taken from the projected views.
// Result files include these projected members before any differences are
// tolerated. Frames are keyed by their complete compared record and the order
// of shared frame occurrences is recorded separately.
package replay
