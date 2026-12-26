package thermal_test

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol/vaillant/b503"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestB524CombinedProducerVectors(t *testing.T) {
	off, auto := 0, 1
	feeds := append(heat.ZoneFeeds(), heat.DhwFeeds()...)
	feeds = append(feeds, heat.SystemFeeds()...)
	feeds = append(feeds, heat.CircuitFeeds()...)
	var outcomes []heat.Outcome
	for _, vector := range []struct {
		group, instance byte
		register        uint16
		text            string
		code            *int
		name, native    string
		fact, symbol    string
		number          semreg.Decimal
	}{
		{group: 3, instance: 1, register: 0x01, code: &off, name: "cooling_zone_operating_mode", fact: "thermal.mode.zone_cooling", symbol: "off"},
		{group: 3, instance: 1, register: 0x06, code: &auto, name: "heating_zone_operating_mode", fact: "thermal.mode.zone", symbol: "auto"},
		{group: 3, instance: 1, register: 0x15, text: "18", name: "cooling_zone_room_effective_temperature_setpoint", native: "18"},
		{group: 3, instance: 1, register: 0x23, text: "21", name: "cooling_zone_room_manual_temperature_setpoint", fact: "thermal.setpoint.occupied_cooling", number: semreg.Decimal{Coefficient: "29415", Exponent10: -2}},
		{group: 1, register: 0x08, text: "48", name: "dhw_flow_temperature_setpoint", native: "48"},
		{group: 0, register: 0x47, text: "1", name: "emergency_operation_active", native: "1"},
		{group: 0, register: 0x9f, text: "46", name: "heating_cylinder_top_temperature", fact: "thermal.measurement.store_top_temperature", number: semreg.Decimal{Coefficient: "31915", Exponent10: -2}},
		{group: 0, register: 0xa0, text: "37", name: "heating_cylinder_bottom_temperature", fact: "thermal.measurement.store_bottom_temperature", number: semreg.Decimal{Coefficient: "31015", Exponent10: -2}},
		{group: 8, register: 5, text: "32", name: "differential_control_sensor_1_temperature", native: "32"},
		{group: 8, register: 6, text: "29", name: "differential_control_sensor_2_temperature", native: "29"},
	} {
		t.Run(vector.name, func(t *testing.T) {
			reading := heat.Reading{Present: true, Resource: "resource", Family: "controller-700",
				Group: vector.group, Instance: vector.instance, Register: vector.register, Text: vector.text, Code: vector.code}
			var matched []heat.Outcome
			for _, feed := range feeds {
				if got := heat.Apply(feed, reading); got.Status != heat.StatusUnmatched {
					matched = append(matched, got)
				}
			}
			if len(matched) != 1 {
				t.Fatalf("expected one feed, got %+v", matched)
			}
			got := matched[0]
			outcomes = append(outcomes, got)
			if got.Feed.NativeName != vector.name || string(got.Key.FactID) != vector.fact {
				t.Fatalf("unexpected producer %+v", got)
			}
			switch {
			case vector.fact == "":
				if got.Status != heat.StatusNamespace || got.NativeText != vector.native || got.Value != nil {
					t.Fatalf("expected native-only outcome, got %+v", got)
				}
			case vector.symbol != "":
				if got.Value == nil || got.Value.Symbol == nil || got.Value.Symbol.Token != vector.symbol {
					t.Fatalf("expected symbol %q, got %+v", vector.symbol, got)
				}
			default:
				if got.Value == nil || got.Value.Quantity == nil || got.Value.Quantity.Number != vector.number || got.Value.Quantity.Unit != "unit.kelvin" {
					t.Fatalf("expected %v K, got %+v", vector.number, got)
				}
			}
		})
	}
	selected := heat.Select(outcomes)
	if len(selected) != 10 {
		t.Fatalf("combined selection retained %d outcomes, want 10", len(selected))
	}
	canonical := 0
	for _, got := range selected {
		if got.Key.FactID != "" {
			canonical++
			if got.Status != heat.StatusFed || got.Value == nil {
				t.Fatalf("combined selection lost the primary reading: %+v", got)
			}
		}
	}
	if canonical != 5 {
		t.Fatalf("combined selection has %d canonical facts, want both modes, the manual cooling setpoint and both buffer temperatures", canonical)
	}
}

func TestB524PriorityCodeIndependentOfCurrentError(t *testing.T) {
	point, found := nativepoints.Lookup(nativepoints.DeviceClassController, "priority_error_code")
	if !found || len(point.Locations) != 1 {
		t.Fatalf("priority-error point %+v", point)
	}
	loc := point.Locations[0]
	if point.Primary != 0xb5 || point.Secondary != 0x24 || loc.Opcode != 2 || loc.Group != 0 ||
		loc.Register != 0x00f0 || loc.InstanceMin != 0 || loc.InstanceMax != 0 {
		t.Fatalf("priority-error locator %+v", loc)
	}
	for _, vector := range []struct{ raw, native string }{{"3412", "4660"}, {"ffff", "65535"}} {
		t.Run(vector.raw, func(t *testing.T) {
			raw := producerBytes(t, vector.raw)
			value, err := nativepoints.DecodeNative(point, raw)
			if err != nil || value.Native != vector.native {
				t.Fatalf("native code %+v, error %v", value, err)
			}
			_, err = nativepoints.Decode(point, raw)
			var refusal *nativepoints.DecodeError
			if !errors.As(err, &refusal) || refusal.Failure != nativepoints.DecodeWithheld {
				t.Fatalf("expected no SI export, got %v", err)
			}
			reading := heat.Reading{Present: true, Resource: "system", Family: "controller-700", Group: 0, Register: 0x00f0, Text: value.Native}
			for _, feed := range append(append(heat.SystemFeeds(), heat.DhwFeeds()...), heat.ZoneFeeds()...) {
				if got := heat.Apply(feed, reading); got.Status != heat.StatusUnmatched {
					t.Fatalf("priority-error code matched a heat feed: %+v", got)
				}
			}
			for _, current := range []struct{ raw, status string }{
				{"ffffffffffffffffffff", "clear"}, {"0100ffffffffffffffff", "present"},
			} {
				slots, err := b503.DecodeCurrentError(producerBytes(t, current.raw))
				if err != nil {
					t.Fatal(err)
				}
				read := heat.CurrentErrorRead{Present: true, Admitted: true, Slots: slots}
				if status, known := heat.FaultFromCurrentError(read, read); !known || status != current.status {
					t.Fatalf("B503 result %q, known=%t, want %q", status, known, current.status)
				}
			}
		})
	}
}

func TestBoilerFlowFreshnessAcrossMissingReplies(t *testing.T) {
	observed := time.Time{}.Add(time.Hour)
	now := observed.Add(17 * time.Second)
	system := 42.5
	for _, raw := range []string{"", "40", "0080"} {
		t.Run(raw, func(t *testing.T) {
			payload := producerBytes(t, raw)
			missing, applied := output.ApplyBoilerOwnFlow(0x1800, output.BoilerFlowReading{}, payload, now)
			if age, known := missing.Age(now); applied || known || age != 0 || output.BoilerFlowWithoutSystem(&system, missing.Celsius) != nil {
				t.Fatalf("missing reading %+v, age %s known=%t, applied=%t", missing, age, known, applied)
			}
			celsius := 36.0
			prior := output.RestoreBoilerFlow(&celsius, observed)
			retained, applied := output.ApplyBoilerOwnFlow(0x1800, prior, payload, now)
			if age, known := retained.Age(now); applied || !known || age != 17*time.Second || !retained.Cached ||
				retained.Celsius == nil || *retained.Celsius != celsius {
				t.Fatalf("retained reading %+v, age %s known=%t, applied=%t", retained, age, known, applied)
			}
		})
	}
}

func producerBytes(t *testing.T, text string) []byte {
	t.Helper()
	result, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return result
}
