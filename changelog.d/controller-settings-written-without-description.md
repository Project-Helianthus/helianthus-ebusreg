- A zone temperature and the other controller settings are written when the
  regulator gives no description or its reply lacks attribute bit 1. The
  regulator accepts or refuses the write. A zone whose description question gets
  no reply, an empty reply or no usable range offers
  `thermal.operation.set_temperature` without limits; a described zone keeps its
  limits. A description question without a reply is asked again after the
  configuration interval. A clear attribute bit no longer withdraws the write
  permission or the zone limits. A refused write reports `no_effect` and a
  readback of another value reports `conflict`. Move `helianthus-semreg` to the
  version that admits a zone route without limits.
