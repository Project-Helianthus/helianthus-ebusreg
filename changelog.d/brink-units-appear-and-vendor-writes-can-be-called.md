- A Brink ventilation unit gets a device node, `native.brink.address_XX`, when it
  answers a documented 40xx read in the documented layout, seen on the bus or as
  the answer to the one recognition read (`40 22`, model name). That read goes
  once to each device on the bus whose identification names no maker the driver
  knows. The node holds the registers, parameters and error history of the unit
  as observations.
- The documented write messages of Wolf (the three solar messages included),
  Weishaupt, Kromschroeder and Brink are methods on the device node. Each call
  sends from the source address that is admitted at that time and returns the
  reply. A value outside a documented range is refused and nothing is sent.
  `DeclareVendorWrites` now takes a send function instead of a source address
  and a sender.
- The Brink provider refuses a parameter value outside its documented range and
  a fan mode above 3.
