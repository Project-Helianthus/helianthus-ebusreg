- `decode_vaillant_catalogue` decodes retained replies of B504, B505, B506,
  B50E, B50F, B510, B511, B513, B514, B515, B51A, B51C, B51D, B520, B521, B522,
  B525 and B531, the documented replies of B507, B508, B509, B512, B516, B51B,
  B524 and B555, and answers the B50A and B50C replies with a reason. A decode
  holds documented fields, catalogue views and candidate rows, each with its
  grade, beside the raw bytes; no request is sent. Competing readings of one
  reply are each returned and none is selected, and `variant` may name one of
  them. A signed or scaled field states `value` and `unit`. In B511 operation 01
  an outdoor temperature of raw `8000` and a return, DHW or tank byte of `FF`
  keep their raw bytes and give no temperature. A B504 8-byte date and time
  reply is read with its own layout, and a shorter operation 09 or 0D reply
  gives no field. B515 timer fields are read only from the 11-byte reply that
  echoes day and channel. The B513 operation 04 reply narrows the dictionary to
  the address it starts with. The B514 operation 05 value is scaled by 10 only
  for registers whose divisor is established, and `22 FC` gives no value. A B503
  current-code reply also states the repeated-list and live-monitor readings
  (`list_codes`, `live_monitor`). The older overview readings of the B509
  serial windows 25 to 27 (`status-window`), of the B525 header
  (`overview-status`) and of the B519 CRC byte (`overview_crc`) are returned
  beside the service-page reading. The optional `family`, `variant`, `direction`
  and `register` members narrow the candidates. A new `reason` member says why a
  reply gave no value (`reply_too_short`, `reply_prefix_mismatch`,
  `reply_extent_unexpected`, `field_position_unknown` or
  `local_catalogue_only`). The `local` input also names the catalogues
  `appliance_information`, `outdoor_module`, `fan_demand`, `pump_roles`,
  `room_actions`, `holiday`, `legacy_timer` and `tunnel`. A reply that
  ends inside a value of documented width answers `reply_too_short`, keeps the
  bytes and gives no number, scaled value or name for that value, in every
  service; a 9-byte B504 date and time reply is such a reply. A B51A register is
  read with the width, sign and divisor of its class; a class with no documented reading
  keeps its bytes only. A B50E buffer reply with more data than its stated
  length answers `reply_extent_unexpected`, and one with less answers
  `reply_too_short`.
