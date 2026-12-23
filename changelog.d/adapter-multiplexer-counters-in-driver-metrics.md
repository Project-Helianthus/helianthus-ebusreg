- `Factory.BusMetrics` also writes the `ebus_adaptermux_` families of an
  adapter-direct instance, after the engine families: the eleven families a host
  wrote itself from `AdapterDiagnostics`, with the same names, help texts, types
  and labels, and six new ones for session discontinuities, upstream reconnects,
  contended selections, retained bids, START handoffs by initiator and local
  responder events. A planned adapter-direct key that is not running returns the
  adapter families alone, without an error. A host that adds this text to its
  page has to stop writing those families itself, or they appear twice. The SYN
  counters of `CumulativeActiveTxnSnapshot` are now kept while the instance is
  stopped or replaced, like the other totals. Other transports are unchanged.
