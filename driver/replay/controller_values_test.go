package replay

import (
	"context"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

var sessionControllerElements = []semreg.DefinitionID{
	"thermal.measurement.outdoor_air_temperature_average",
	"thermal.measurement.system_water_pressure",
	"thermal.setpoint.circuit_flow_temperature",
	"thermal.measurement.circuit_humidity",
	"thermal.measurement.dew_point",
	"thermal.measurement.pump_running_time",
}

// captureSessionControllerValues runs the recorded installation through the
// factory and returns the published facts of the six controller values, each as
// "element subject-slot coefficient exponent unit", and the pump slots.
func captureSessionControllerValues(t *testing.T, site *sessionSite) (values, pumps []string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := newSessionWire(site)
	wire.observer = &sessionObserver{frameCost: 20 * time.Millisecond}
	wire.observer.begin("controller-values")
	dir := t.TempDir()
	host, control, err := openSessionHost(ctx, dir, filepath.Join(dir, "cache.json"), wire, sessionInventory(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := host.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	for _, step := range []string{"startup_discovery", "refresh_state", "refresh_system", "refresh_circuits", "refresh_fm5"} {
		if _, err := executeSessionStep(ctx, host, control, step); err != nil {
			t.Fatal(err)
		}
	}
	cut, err := host.Tree().SemanticInput(semdriver.Filter{}).Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range cut.Snapshots {
		if !strings.HasPrefix(string(snapshot.AssetID), "asset:instance:") {
			continue
		}
		slots := make(map[string]string)
		for _, resource := range snapshot.Resources {
			if resource.Anchor.Slot == nil {
				continue
			}
			slots[string(resource.ResourceID)] = *resource.Anchor.Slot
			if resource.Kind == "resource.pump" {
				pumps = append(pumps, *resource.Anchor.Slot)
			}
		}
		for _, fact := range snapshot.Facts {
			for _, candidate := range fact.Candidates {
				if !slices.Contains(sessionControllerElements, candidate.Key.FactID) {
					continue
				}
				if candidate.Value == nil || candidate.Value.Quantity == nil || len(candidate.Key.Dimensions) != 1 {
					t.Fatalf("fact without a quantity or a subject: %+v", candidate)
				}
				number := candidate.Value.Quantity.Number
				values = append(values, sessionJSON([]any{
					candidate.Key.FactID, slots[*candidate.Key.Dimensions[0].Value.Text],
					number.Coefficient, number.Exponent10, candidate.Value.Quantity.Unit,
				}))
			}
		}
	}
	slices.Sort(values)
	slices.Sort(pumps)
	return values, pumps
}

func TestEbusSessionPublishesControllerValues(t *testing.T) {
	values, pumps := captureSessionControllerValues(t, newSessionSite(time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC)))
	var want []string
	for _, row := range []struct {
		element, slot, coefficient string
		exponent                   int
		unit                       string
	}{
		{"thermal.measurement.outdoor_air_temperature_average", "02/00/00", "27965", -2, "unit.kelvin"}, // 6.5 °C
		{"thermal.measurement.system_water_pressure", "02/00/00", "1625", 2, "unit.pascal"},             // 1.625 bar
		{"thermal.setpoint.circuit_flow_temperature", "02/02/00", "31315", -2, "unit.kelvin"},           // 40 °C
		{"thermal.setpoint.circuit_flow_temperature", "02/02/01", "31415", -2, "unit.kelvin"},           // 41 °C
		{"thermal.measurement.circuit_humidity", "02/02/00", "44", -2, "unit.ratio"},                    // 44 %
		{"thermal.measurement.circuit_humidity", "02/02/01", "44", -2, "unit.ratio"},
		{"thermal.measurement.dew_point", "02/02/00", "28265", -2, "unit.kelvin"}, // 9.5 °C
		{"thermal.measurement.dew_point", "02/02/01", "28265", -2, "unit.kelvin"},
		{"thermal.measurement.pump_running_time", "02/02/00/pump", "432", 4, "unit.second"},   // 1200 h
		{"thermal.measurement.pump_running_time", "02/02/01/pump", "43236", 2, "unit.second"}, // 1201 h
	} {
		want = append(want, sessionJSON([]any{row.element, row.slot, row.coefficient, row.exponent, row.unit}))
	}
	slices.Sort(want)
	if !slices.Equal(values, want) {
		t.Errorf("published\n%s\nwant\n%s", strings.Join(values, "\n"), strings.Join(want, "\n"))
	}
	if !slices.Equal(pumps, []string{"02/02/00/pump", "02/02/01/pump"}) {
		t.Errorf("pumps %v", pumps)
	}
}

// The six registers answer without a value: a float that is not a number and
// the counter's unavailable pattern.
func TestEbusSessionPublishesNoNumberWithoutValue(t *testing.T) {
	site := newSessionSite(time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC))
	missing := sessionFloat(math.NaN())
	site.local(0x00, 0x00, 0x0095, missing)
	site.local(0x00, 0x00, 0x0039, missing)
	for instance := byte(0); instance <= 1; instance++ {
		for _, register := range []uint16{0x0007, 0x0022, 0x0023} {
			site.local(0x02, instance, register, missing)
		}
		site.local(0x02, instance, 0x0024, sessionUint32(math.MaxUint32))
	}
	values, pumps := captureSessionControllerValues(t, site)
	if len(values) != 0 || len(pumps) != 0 {
		t.Fatalf("published %v, pumps %v", values, pumps)
	}
}
