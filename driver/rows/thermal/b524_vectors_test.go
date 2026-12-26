package thermal

import (
	"slices"
	"testing"
)

func TestB524SystemQuickModeVectors(t *testing.T) {
	want := []B524QuickMode{
		{0, "dormant", ""},
		{1, "ventilation", "thermal.overrun.one_time_ventilation"},
		{2, "party", ""},
		{3, "away", "thermal.overrun.one_day_away"},
		{4, "one_day_at_home", "thermal.overrun.one_day_at_home"},
	}
	if got := B524QuickModes(); !slices.Equal(got, want) {
		t.Fatalf("quick modes %+v", got)
	}
}
