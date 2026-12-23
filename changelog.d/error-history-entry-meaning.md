- Say what each error or service entry holds in the replies of
  `vaillant_errors`, `vaillant_error_history`, `vaillant_errors_history` and
  `vaillant_service_history`. Each entry has `category` with the raw request
  category, its grade and, where the catalogue names it, its label, and `state`:
  `no_item` or `code_only` for a five-slot entry, which carries no date. `index`,
  `first_active_error` and `slots` are unchanged.
- Read the eight-byte history record of the category form from an indexed
  history request. It was refused as `DECODE_FAILED`. The entry has the requested
  `index`, null `first_active_error` and `slots`, `marker`, `grade`, `raw_hex`
  and, as the record contains them, `state` (`no_item`, `code_only` or
  `calendar_components`), `code` and `date`. A marker or a record that selects no
  state has no `state`.
- No history or error reply carries the history flag bits, so no entry has flags.
- Remove the history qualification that no method served: `HistoryOwnerRecord`,
  its flag, category and branch readings, `SetHistory` and `History` of the
  system records, and `FlagsKnown`, `CategoryKnown` and `Ambiguity` of
  `HistoryRead`.
