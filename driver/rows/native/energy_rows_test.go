package native

import (
	"bytes"
	"errors"
	"testing"
	"time"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

func TestVaillantEnergyCatalogues(t *testing.T) {
	rows, err := EnergyDirections()
	if err != nil {
		t.Fatal(err)
	}
	statistics, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil || len(statistics) == 0 || len(rows) <= len(statistics) {
		t.Fatalf("missing energy directions: %d rows, %d statistics, %v", len(rows), len(statistics), err)
	}
	for i, entry := range statistics {
		key := entry.B516StatisticsDirectionKey
		row := rows[i]
		if row.Family != key.B516StatisticsDirectionFamily || row.Variant != key.B516StatisticsDirectionVariant ||
			row.Field != key.B516StatisticsDirectionField || row.Direction != key.B516StatisticsDirection ||
			row.Freshness != entry.B516StatisticsDirectionFreshness || row.Level != entry.B516StatisticsDirectionGrade {
			t.Errorf("B516 row %d = %+v", i, row)
		}
	}
	reads := EnergySweepReads("controller-700")
	if len(reads) != 2 {
		t.Fatalf("yield reads = %v", reads)
	}
	now := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	for i, source := range []string{"solar", "environment"} {
		read := reads[i]
		valid := EnergySweepDirection(read.Retain([]byte{42, 0, 0, 0}, now), "test")
		if valid.Period != "all" || valid.Source != source || valid.Usage != "yield" || valid.Freshness != "test" ||
			valid.ValueKWh == nil || *valid.ValueKWh != 42 || valid.ObservedAt != now.Format(time.RFC3339Nano) {
			t.Errorf("yield = %+v", valid)
		}
		raw := []byte{0xff, 0xff, 0xff, 0xff}
		entry := read.Retain(raw, now)
		var detail *nativepoints.DecodeError
		if !errors.As(entry.DecodeError, &detail) || detail.Failure != nativepoints.DecodeSentinel || entry.Native != nil || entry.SI != nil {
			t.Errorf("yield sentinel = %+v", entry)
		}
		direction := EnergySweepDirection(entry, "test")
		if direction.ValueKWh != nil || direction.Label == "" || !bytes.Equal(direction.Raw, raw) {
			t.Errorf("yield sentinel projection = %+v", direction)
		}
	}
}
