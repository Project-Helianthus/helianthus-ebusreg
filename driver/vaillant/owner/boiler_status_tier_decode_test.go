package owner

import (
	"context"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
)

func TestVaillantBoilerStatusTiersDecodeTheirRegisters(t *testing.T) {
	bus := &boilerReplyBus{values: map[uint16][]byte{
		boilerB509FlameActive:    {0x00},
		boilerB509GasValveActive: {0x00},
		boilerB509StateNumber:    {0x07},
		boilerB509PumpHours:      {0x05, 0x00},
		boilerB509FanHours:       {0x03, 0x00},
	}}
	poller, provider := newCataloguePoller(bus.send)
	poller.boilerAddress = 0x08
	poller.boilerFastInterval = 30 * time.Second
	poller.boilerMediumInterval = 5 * time.Minute
	poller.boilerSlowInterval = 10 * time.Minute
	schedules := poller.boilerStatusTierSchedules()
	if len(schedules) != 3 || schedules[0].interval != 30*time.Second || schedules[1].interval != 5*time.Minute || schedules[2].interval != 10*time.Minute {
		t.Fatalf("boiler schedules = %+v; want the existing fast, medium and slow intervals", schedules)
	}

	bus.reads = nil
	poller.refreshBoilerStatusTier(context.Background(), boilerStatusTierFast)
	if containsAddress(bus.reads, boilerB509PumpHours) {
		t.Fatalf("fast tier read pump hours %x; the slow tier owns that register", bus.reads)
	}
	if !containsAddress(bus.reads, boilerB509FlameActive) {
		t.Fatalf("fast tier reads = %x; want flame", bus.reads)
	}
	status := provider.BoilerStatus()
	if status == nil || status.State.FlameActive == nil || !*status.State.FlameActive {
		t.Fatalf("flame after 0x00 = %+v; want true", status)
	}
	if status.Diagnostics.PumpHours != nil {
		t.Fatalf("pump hours after fast tier = %v; want unset", *status.Diagnostics.PumpHours)
	}

	bus.reads = nil
	poller.refreshBoilerStatusTier(context.Background(), boilerStatusTierSlow)
	if !containsAddress(bus.reads, boilerB509PumpHours) || !containsAddress(bus.reads, boilerB509FanHours) {
		t.Fatalf("slow tier reads = %x; want pump hours and fan hours", bus.reads)
	}
	status = provider.BoilerStatus()
	if status == nil || status.Diagnostics.PumpHours == nil || *status.Diagnostics.PumpHours != 10 {
		t.Fatalf("PumpHours = %+v; want 10 from bytes 05 00", status.Diagnostics)
	}
	if status.Diagnostics.FanHours == nil || *status.Diagnostics.FanHours != 6 {
		t.Fatalf("FanHours = %+v; want 6 from the existing hoursum decode", status.Diagnostics)
	}
	if status.State.StateNumber == nil || *status.State.StateNumber != 7 {
		t.Fatalf("StateNumber = %+v; want 7", status.State.StateNumber)
	}

	bus.values[boilerB509FlameActive] = []byte{0xF0}
	poller.scheduler = engine.NewSemanticReadScheduler()
	poller.refreshBoilerStatusTier(context.Background(), boilerStatusTierFast)
	status = provider.BoilerStatus()
	if status.State.FlameActive == nil || *status.State.FlameActive {
		t.Fatalf("flame after F0 = %+v; want false", status.State.FlameActive)
	}
	if status.Diagnostics.PumpHours == nil || *status.Diagnostics.PumpHours != 10 {
		t.Fatalf("PumpHours after flame flip = %+v; want 10", status.Diagnostics.PumpHours)
	}
}
