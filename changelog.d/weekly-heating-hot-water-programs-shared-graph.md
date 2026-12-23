- Publish the weekly heating program of each zone and the hot-water program as
  `thermal.program.*` facts: the weekday, start and end of each period, the
  temperature of a heating period, and the largest number of periods in one day
  as the controller states it. Times are seconds from midnight and temperatures
  are kelvin. A period keeps its number after a restart and after a change of
  another day. A program is published again after it was read or written. A
  program is withheld until all seven days were read, a failed read keeps the
  last facts, which turn stale, and a program the controller does not offer has
  no fact. The hot-water temperature of a period, the cooling program and the
  circulation program stay in the native schedule reply only. A host needs a
  retained-observation reservation that holds the added facts.
