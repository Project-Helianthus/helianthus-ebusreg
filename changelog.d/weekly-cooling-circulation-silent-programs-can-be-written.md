- The weekly programs for zone cooling, the circulation pump and silent mode can
  now be written, like heating and hot water. `set_zone_time_program` requires a
  new `kind` argument, `heating` or `cooling`; `set_circulation_time_program` and
  `set_silent_time_program` are new and take `weekday` and `slots` without a
  temperature. The controller node has the matching
  `ebus_v1_semantic_schedules_set_circulation_time_program` and
  `ebus_v1_semantic_schedules_set_silent_time_program` methods. A cooling temperature is written in
  tenths of a degree Celsius, the scale the driver reads with; that scale is
  confirmed for heating and hot water only. Cooling setpoints are checked
  against each temperature bound the controller reports. A temperature that the
  two-byte field cannot carry as a setpoint (below 0 or above 6553.4 °C) is
  refused before a write frame.
- Every time-program write now reads the day back before it returns. It
  succeeds only when each slot was accepted and the day equals the request;
  otherwise `error` says that the day differs or that it could not be read.
  A temperature is compared where the request states one. An incomplete
  readback leaves the last complete weekday in the retained schedule.
- A time-program write is refused before a write frame when it has more slots
  than the controller reports for that program, including when the controller
  reports none. A program the controller answers with status `03` is reported as
  not available, including during readback.
