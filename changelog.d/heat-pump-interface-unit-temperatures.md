- Decode the temperatures of the Vaillant heat pump interface unit as float32
  little endian in place of a signed 16-bit word divided by 16, and add the air
  inlet temperature (`54 02 00 DE 08`). The payload `EvaluateB509` takes for an
  interface unit selector is the whole reply: `02 01 REG TYPE` and four value
  bytes. The reply `02 08 REG TYPE`, or any other head, gives no number.
- The compressor speed of the interface unit is in revolutions per second and its
  high pressure is a gauge pressure. The thermal feed conversions `per_second`
  (to `unit.reciprocal_second`) and `bar_gauge` (gauge bar to absolute pascal)
  are available to feed rows.
- The electrical input power of the interface unit is read from `54 02 00 5B 0D`
  in place of `54 02 00 5B 09`, which answers without a value. Its name, the
  building pump output level (`%`), the compressor speed (`rev/s`) and the
  operating status code are no longer marked unresolved. In the native point
  table they become final; none of them becomes exportable.
