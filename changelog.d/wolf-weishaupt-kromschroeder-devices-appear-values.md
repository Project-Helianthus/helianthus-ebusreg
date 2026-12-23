- Register a device node for each identified Wolf, Weishaupt and Kromschroeder
  device, named by its bus position, with the method `vendor_observations`: the
  latest of each documented passive message and reply, with raw bytes, decoded
  value and time. The driver sends the documented reads of the identified maker
  in the idle time of the scheduler, each again after the configuration refresh
  interval. A maker byte 0xC5 has the burner memory messages, not the solar
  controller ones. The flow temperature of a Wolf burner at address 0x08 is
  published as `thermal.measurement.heat_generator_flow_temperature` when an
  operator links its binding to a heat generator resource. The stepped refresh
  step `idle` runs the idle pass.
