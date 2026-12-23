- Add three shared thermal setting operations to the Vaillant driver:
  `thermal.operation.set_dhw_temperature` on the hot-water resource, and
  `thermal.operation.set_zone_mode` and `thermal.operation.set_hold` on a zone.
  A readback of the register confirms each one. The hot-water temperature takes
  the range of its description record. The zone mode offers `off` and `auto` and
  refuses `comfort`, `eco` and `on`; a zone in a mode without a word in the graph
  offers no mode operation. A hold is the quick veto. Its write sequences come
  from published sources and are not confirmed on a bus. The zone facts
  `thermal.hold.state`, `thermal.hold.setpoint` and `thermal.hold.duration` show
  it. The state poll reads the hold state of a zone with a writable quick veto,
  and that reading stays fresh for two state intervals, so the hold stays offered
  between polls. Move `helianthus-semreg` to the version that admits these
  operations.
