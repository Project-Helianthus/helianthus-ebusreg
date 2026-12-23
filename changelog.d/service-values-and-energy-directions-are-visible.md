- Heat-pump service replies, B516 energy statistics replies and observed B512
  replies are kept under the identity of the device that was asked, so
  `retained_registers` of that device returns them. After the identity of the
  device changes, none of them is returned.
- `query.energy_totals` has `register_directions` and `catalogue_directions`:
  every catalogued energy direction with period, source, usage, value, raw bytes,
  time and freshness. A direction without a reply is listed with freshness
  `Unknown` and without a value. The energy record is served before a channel
  total exists.
- The catalogue refresh uses a current retained reply of an energy register and
  sends no read for it.
- Hot-water special function register `01/000D` has the labels `cancel` (0) and
  `start a one-time DHW load` (6) for `controller-700` and `controller-720`.
- Removed: the second readers for controller labels and boiler registers and the
  unused function-module reader. No served view had their results. With them go
  the `enumerations`, `ventilation`, `catalogue`, `selectors` and `operations`
  members of the Go output records, which only those readers filled.
