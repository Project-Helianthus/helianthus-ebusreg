package heat

import "testing"

func TestThermalZoneHoldFeeds(t *testing.T) {
	feeds := ZoneFeeds()
	state := mustFeed(t, feeds, "zone.hold_state")
	duration := mustFeed(t, feeds, "zone.hold_duration")
	setpoint := mustFeed(t, feeds, "zone.hold_setpoint")

	for _, family := range []string{"controller-700", "controller-720"} {
		// The low byte of a one-byte or two-byte reply carries the code.
		for _, tc := range []struct {
			code  int
			token string
		}{{0, "off"}, {4, "on"}, {0x0100, "off"}, {0x0104, "on"}} {
			got := Apply(state, codeAt(state, tc.code, "zone-east", family, 1))
			if got.Status != StatusFed || got.Value == nil || got.Value.Symbol == nil || got.Value.Symbol.Token != tc.token ||
				got.Key.FactID != "thermal.hold.state" {
				t.Fatalf("%s code %#x: %+v", family, tc.code, got)
			}
		}
		// An away or unlisted special function is no hold state.
		for _, code := range []int{1, 3, 7, 0x0407} {
			if got := Apply(state, codeAt(state, code, "zone-east", family, 1)); got.Value != nil {
				t.Fatalf("%s code %#x: %+v", family, code, got)
			}
		}
		got := Apply(setpoint, textAt(setpoint, "21", "zone-east", family, 1))
		mustQuantity(t, got, "thermal.hold.setpoint", "thermal.dimension.zone", "zone-east", "29415", -2, "unit.kelvin")
	}

	for _, tc := range []struct {
		hours, coefficient string
		exponent           int32
	}{{"0.5", "18", 2}, {"1.5", "54", 2}, {"3", "108", 2}, {"10", "36", 3}} {
		got := Apply(duration, textAt(duration, tc.hours, "zone-east", "controller-720", 1))
		mustQuantity(t, got, "thermal.hold.duration", "thermal.dimension.zone", "zone-east", tc.coefficient, tc.exponent, "unit.second")
	}
	// The other family has a quick veto without a duration.
	if got := Apply(duration, textAt(duration, "3", "zone-east", "controller-700", 1)); got.Status != StatusUnmatched {
		t.Fatalf("duration on controller-700: %+v", got)
	}
}
