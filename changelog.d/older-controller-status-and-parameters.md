- Show the status and the parameters of a Vaillant controller that has no B524
  registers as the member `query.legacy_controller`. The driver reads B504
  operations 0x0D and 0x09 from it at the configuration interval. Each value has
  its raw bytes, its grade and, where the documentation names one, its circuit
  role. A controller with B524 registers is not sent these reads. The member is
  null when there is no such controller or it has not answered.
- Remove the unserved `SetLegacyPlanes` and `LegacyPlanes` of the system records,
  the `ExtendedRegister` field of `LegacyPlaneRecord` and the standalone solar
  station read, which had no documented operand. `LegacyField.Level` is now
  `LegacyField.Grade`.
