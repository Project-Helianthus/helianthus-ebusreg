- The cooling mode of a zone (register 03/0001) is published as
  `thermal.mode.zone_cooling`: code 0 is `off`, code 1 is `auto`. Day and manual
  have no token in the thermal pack and stay native.
- The top and bottom sensors of the hot-water cylinder (registers 00/009D and
  00/009E) and of the buffer (registers 00/009F and 00/00A0) are published in
  kelvin as `thermal.measurement.store_top_temperature` and
  `thermal.measurement.store_bottom_temperature`. Each of the two is a thermal
  store of its own, which exists only while one of its sensors reports a
  temperature. The stores of solar cylinders are unchanged.
