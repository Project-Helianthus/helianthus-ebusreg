# Vaillant heat generator fault

The eBUS driver publishes `thermal.status.heat_generator_fault` from the boiler's addressed B503 Currenterror reply during the existing slow current-error refresh. The `thermal.dimension.heat_generator` value is the generator resource ID exposed by `boiler_status.resource_id`. The producer works with a qualified boiler identity on installations with or without a controller and independently of boiler setting limits.

A complete boiler reply with an active slot produces `present`. A complete reply with no active slots produces `clear`. A controller reply contributes to the aggregate current-error state only. Missing or undecodable boiler replies leave the last accepted boiler value at its original receipt time. The value becomes stale after the slow polling interval and is withdrawn when the retention window ends or the binding loses its current identity.

The fact shares the generator's identity binding. A withdrawal or a link to a different resource removes the candidate for the original generator. The replacement needs its own addressed observation. Consumers can continue to use boiler status, native current-error codes, error history and service history alongside the fact.
