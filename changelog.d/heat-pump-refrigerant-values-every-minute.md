- The refrigerant and compressor registers of an identified heat pump or heat
  pump interface unit are read every 60 seconds. The register sweep no longer
  reads them, and other devices get none of these requests.
- A heat pump with a serial number now publishes, from its interface unit,
  `thermal.measurement.refrigerant_evaporating_temperature` (kelvin) and
  `thermal.measurement.refrigerant_high_side_pressure` (pascal, absolute) on its
  refrigerant circuit, and `thermal.measurement.compressor_speed` (per second)
  on its compressor. A value whose next read gets no reply is published as
  stale. The other refrigerant values stay native.
