Hot water of a Vaillant system now says whether a one-time load is running
(`thermal.dhw.boost_state`, `thermal.dhw.one_time_overrun`), which heat source
can heat it (`thermal.dhw.heater_types`) and whether the boiler's hot-water
demand asks it for heat (`thermal.dhw.heat_demand`, an empty set when it does
not). A boiler that answers the demand register is listed as `boiler`; a heat
pump that answers its hot-water counter or operating time is listed as
`heat_pump`. SemReg is updated to the revision that accepts an empty set.
