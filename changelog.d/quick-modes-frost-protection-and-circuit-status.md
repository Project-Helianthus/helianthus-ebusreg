- Show one-time ventilation, one day away and one day at home when the system
  quick mode of the controller (group `0x00`, register `0x0074`) runs them. A
  dormant code and party state nothing from this register, and an unknown code
  keeps its raw number.
- Set the frost-protection delay (0 to 12 hours) and the frost-protection mode
  (0 or 1) of a heating circuit with the operations
  `ebusreg.operation.frost_protection_delay_time` and
  `ebusreg.operation.circuit_frost_protection_mode`. Each result carries the
  `value` read back. The same settings are accepted by name by
  `set_system_config` and `set_circuit_config`. The mode is refused for a circuit
  that is not an active heating circuit.
- Retain the one-byte circuit status (group `0x02`, register `0x0020`) as a
  native value with the unit `raw`.
- Remove `B524SystemQuickMode`, `B524FrostWrites`, `B524FrostWriteRow` and
  `FrostLimits` of the thermal rows. `B524QuickModes` states the overrun the
  register feeds, so its party entry has none.
