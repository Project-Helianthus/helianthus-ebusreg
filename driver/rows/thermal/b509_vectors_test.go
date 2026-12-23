package thermal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func octets(t *testing.T, text string) []byte {
	t.Helper()
	result, err := hex.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestB509NativeVectors(t *testing.T) {
	vectors := []struct {
		class, body, name, unit, raw string
		number                       semreg.Decimal
		unresolved                   bool
	}{
		{"heat_pump", "0d8d00", "refrigerant_superheat", "K", "d8ff", semreg.Decimal{Coefficient: "-25", Exponent10: -1}, false},
		{"heat_pump", "0d8e00", "refrigerant_subcooling", "K", "2400", semreg.Decimal{Coefficient: "225", Exponent10: -2}, false},
		{"heat_pump", "0d1400", "refrigerant_high_pressure", "bar", "0000484100", semreg.Decimal{Coefficient: "125", Exponent10: -1}, true},
		{"heat_pump", "0d1500", "refrigerant_low_pressure", "bar", "0000644000", semreg.Decimal{Coefficient: "35625", Exponent10: -4}, true},
		{"heat_pump", "0da800", "compressor_dhw_start_count", "count", "23010100", semreg.Decimal{Coefficient: "65827"}, false},
		{"heat_pump", "0db400", "compressor_high_pressure_cutout_count", "count", "60000100", semreg.Decimal{Coefficient: "65632"}, false},
		{"heat_pump", "0de400", "compressor_state", "", "02", semreg.Decimal{Coefficient: "2"}, true},
		{"heat_pump", "0de900", "compressor_control_state", "", "03", semreg.Decimal{Coefficient: "3"}, true},
		{"heat_pump", "0de600", "compressor_minimum_on_duration", "s", "01000000", semreg.Decimal{Coefficient: "5", Exponent10: -1}, false},
		{"heat_pump", "0de700", "compressor_minimum_off_duration", "s", "02000000", semreg.Decimal{Coefficient: "1"}, false},
		{"heat_pump", "0de800", "compressor_minimum_start_interval", "s", "03000000", semreg.Decimal{Coefficient: "15", Exponent10: -1}, false},
		{"heat_pump", "0de901", "refrigerant_low_pressure_maximum", "", "01020000", semreg.Decimal{Coefficient: "513"}, true},
		{"heat_pump", "0d8000", "compressor_energy_integral", "", "aa55", semreg.Decimal{}, true},
		// An interface unit payload is the whole reply: 02 01 REG TYPE and four value bytes.
		// The air inlet reply is contributed; the other temperature values are constructed.
		{"heat_pump_interface_unit", "5402000d0a", "compressor_speed", "rev/s", "02010d0ae1fa6a42", semreg.Decimal{Coefficient: "58745", Exponent10: -3}, false},
		{"heat_pump_interface_unit", "5402006a09", "refrigerant_high_pressure", "bar", "02016a0900004841", semreg.Decimal{Coefficient: "125", Exponent10: -1}, false},
		{"heat_pump_interface_unit", "5402009808", "compressor_inlet_temperature", "°C", "02019808000020c0", semreg.Decimal{Coefficient: "-25", Exponent10: -1}, false},
		{"heat_pump_interface_unit", "540200a208", "compressor_outlet_temperature", "°C", "0201a2080000b441", semreg.Decimal{Coefficient: "225", Exponent10: -1}, false},
		{"heat_pump_interface_unit", "540200a70e", "refrigerant_evaporation_temperature", "°C", "0201a70e000080c0", semreg.Decimal{Coefficient: "-4"}, false},
		{"heat_pump_interface_unit", "540200c20b", "compressor_operating_time", "h", "0201c20b23010000", semreg.Decimal{Coefficient: "291"}, false},
		{"heat_pump_interface_unit", "540200c30b", "compressor_start_count", "count", "0201c30b08010000", semreg.Decimal{Coefficient: "264"}, false},
		{"heat_pump_interface_unit", "540200a60e", "refrigerant_condensation_temperature", "°C", "0201a60e00001642", semreg.Decimal{Coefficient: "375", Exponent10: -1}, true},
		{"heat_pump_interface_unit", "540200ac08", "electronic_expansion_valve_outlet_temperature", "°C", "0201ac0800002040", semreg.Decimal{Coefficient: "25", Exponent10: -1}, true},
		{"heat_pump_interface_unit", "540200a90e", "refrigerant_superheat", "K", "0201a90e0000c0bf", semreg.Decimal{Coefficient: "-15", Exponent10: -1}, true},
		{"heat_pump_interface_unit", "540200de08", "air_inlet_temperature", "°C", "0201de0876238040", semreg.Decimal{Coefficient: "40043287", Exponent10: -7}, false},
	}
	if got := len(B509Rows()); got != len(vectors) {
		t.Fatalf("%d rows, want %d", got, len(vectors))
	}
	for _, v := range vectors {
		t.Run(v.body, func(t *testing.T) {
			a := roweval.Acquired[B509Selector]{Selector: B509Selector{Class: v.class, Body: string(octets(t, v.body))}, Payload: octets(t, v.raw)}
			if v.body == "540200a70e" {
				a = evaporationInput(t, a.Payload)
			}
			got, err := EvaluateB509(a.Template.FreshnessPolicy.PolicyID, a)
			if err != nil || got.Row.Name != v.name || got.Row.Unit != v.unit || !reflect.DeepEqual(got.Raw, a.Payload) ||
				(got.Row.Unresolved != "") != v.unresolved || got.Row.Level != "Hypothesis" {
				t.Fatalf("observation %+v, error %v", got, err)
			}
			if v.number != (semreg.Decimal{}) {
				native := got.Evaluation.Native
				if native == nil || native.Value == nil || native.Value.Quantity == nil || native.Value.Quantity.Number != v.number {
					t.Fatalf("native %+v, want %+v", native, v.number)
				}
			}
			if v.number == (semreg.Decimal{}) && got.Evaluation.Native != nil {
				t.Fatal("unresolved layout yielded a number")
			}
			if v.body != "540200a70e" && got.Evaluation.Candidate != nil {
				t.Fatal("unexpected SemReg candidate")
			}
		})
	}
}

func TestB509DurationNativeOnly(t *testing.T) {
	const body = "0de600"
	selector := B509Selector{Class: "heat_pump", Body: string(octets(t, body))}
	a := evaporationInput(t, octets(t, "23010100"))
	a.Selector = selector
	policy := a.Template.FreshnessPolicy.PolicyID
	got, err := EvaluateB509(policy, a)
	native := got.Evaluation.Native
	if err != nil || native == nil || native.Value == nil || native.Value.Quantity == nil ||
		native.Value.Quantity.Number != (semreg.Decimal{Coefficient: "329135", Exponent10: -1}) || native.Value.Quantity.Unit != "s" ||
		!reflect.DeepEqual(native.Evidence, a.Template.Evidence) || got.Evaluation.Candidate != nil {
		t.Fatalf("duration %+v, native %+v, error %v", got, native, err)
	}
	for _, binding := range B509Table(policy).Bindings {
		if binding.NativeID == got.Row.Name {
			t.Fatalf("duration has a binding: %+v", binding)
		}
	}
}

func TestB509NumericUnavailableVectors(t *testing.T) {
	vectors := []struct{ body, raw string }{
		{"0d8d00", "0080"},
		{"0d1400", "3000"},
		{"0d1500", "4000"},
		{"0da800", "5000"},
		{"0db400", "6000"},
		{"0de600", "0100"},
		{"0de700", "0200"},
		{"0de800", "0300"},
		{"0de600", "ffffffff"},
		{"0da800", "ffffffff"},
	}
	for _, v := range vectors {
		t.Run(v.body, func(t *testing.T) {
			a := roweval.Acquired[B509Selector]{
				Selector: B509Selector{Class: "heat_pump", Body: string(octets(t, v.body))},
				Payload:  octets(t, v.raw),
			}
			got, err := EvaluateB509("", a)
			if err != nil || !reflect.DeepEqual(got.Raw, a.Payload) || got.Evaluation.Candidate != nil ||
				got.Evaluation.Native == nil || got.Evaluation.Native.Value != nil {
				t.Fatalf("unavailable reading %+v, error %v", got, err)
			}
		})
	}
}

func evaporationInput(t *testing.T, payload []byte) roweval.Acquired[B509Selector] {
	t.Helper()
	data, err := os.ReadFile("../../examples/ebus/testdata/dhw_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Callers map[string]struct{ Template semreg.FactCandidate }
	}
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	template := fixture.Callers["synthetic"].Template
	digest := semreg.Digest(fmt.Sprintf("sha256:%x", sha256.Sum256(payload)))
	template.Evidence[0].Digest = digest
	template.Origin.Evidence[0].Digest = digest
	return roweval.Acquired[B509Selector]{
		Selector: B509Selector{Class: "heat_pump_interface_unit", Body: string(octets(t, "540200a70e"))},
		Payload:  payload, Template: template,
		Coordinates: map[string]string{"refrigerant_circuit": "circuit:synthetic"},
		Roles: roweval.Roles{
			Subjects: map[string]roweval.RoleBinding{"refrigerant": {ServiceInstance: "refrigerant:synthetic"}},
			Catalog:  []semreg.DefinitionIndex{thermal.New().Definitions()},
		},
	}
}

func TestEvaporationBinding(t *testing.T) {
	a := evaporationInput(t, octets(t, "0201a70e000080c0"))
	policy := a.Template.FreshnessPolicy.PolicyID
	got, err := EvaluateB509(policy, a)
	candidate := got.Evaluation.Candidate
	if err != nil || candidate == nil || candidate.Value.Quantity == nil ||
		candidate.Value.Quantity.Number != (semreg.Decimal{Coefficient: "26915", Exponent10: -2}) ||
		candidate.Value.Quantity.Unit != "unit.kelvin" || candidate.Key.FactID != "thermal.measurement.refrigerant_evaporating_temperature" ||
		len(candidate.Key.Dimensions) != 1 || candidate.Key.Dimensions[0].ID != "thermal.dimension.refrigerant_circuit" ||
		candidate.Key.Dimensions[0].Value.Text == nil || *candidate.Key.Dimensions[0].Value.Text != "circuit:synthetic" ||
		!reflect.DeepEqual(candidate.Evidence, a.Template.Evidence) || !reflect.DeepEqual(got.Evaluation.Native.Evidence, a.Template.Evidence) {
		t.Fatalf("evaluation %+v, candidate %+v, error %v", got, candidate, err)
	}
	for _, raw := range []string{"", "ff", "000080c0", "0208a70e", "0201a70e0000c07f", "0201a70e0000807f"} {
		a.Payload = octets(t, raw)
		got, err := EvaluateB509(policy, a)
		if err != nil || got.Evaluation.Candidate != nil {
			t.Fatalf("payload %q published %+v, error %v", raw, got, err)
		}
	}
	a.Payload = octets(t, "0201a70e000080c0")
	a.Roles.Subjects = nil
	got, err = EvaluateB509(policy, a)
	if err == nil || got.Evaluation.Candidate != nil || got.Evaluation.Native == nil {
		t.Fatalf("missing resource yielded %+v, error %v", got, err)
	}
}

func interfaceReading(t *testing.T, body, reply string) B509Observation {
	t.Helper()
	got, err := EvaluateB509("", roweval.Acquired[B509Selector]{
		Selector: B509Selector{Class: "heat_pump_interface_unit", Body: string(octets(t, body))},
		Payload:  octets(t, reply),
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestB509AirInletTemperatureReply(t *testing.T) {
	got := interfaceReading(t, "540200de08", "0201de0876238040")
	native := got.Evaluation.Native
	if got.Row.Unit != "°C" || native == nil || native.Value == nil || native.Value.Quantity == nil {
		t.Fatalf("reading %+v", got)
	}
	number := native.Value.Quantity.Number
	value, ok := new(big.Rat).SetString(fmt.Sprintf("%se%d", number.Coefficient, number.Exponent10))
	if !ok || value.FloatString(3) != "4.004" {
		t.Fatalf("air inlet %+v, want 4.004", number)
	}
}

func TestB509InterfaceReplyWithoutValue(t *testing.T) {
	rows := 0
	for _, row := range B509Rows() {
		if row.Selector.Class != "heat_pump_interface_unit" {
			continue
		}
		rows++
		body := hex.EncodeToString([]byte(row.Selector.Body))
		register, kind := body[6:8], body[8:]
		head := "0201" + register + kind
		for name, reply := range map[string]string{
			"without value":            "0208" + register + kind,
			"without value, long":      "0208" + register + kind + "00004841",
			"other address byte":       "0301" + register + kind + "00004841",
			"other feedback byte":      "0200" + register + kind + "00004841",
			"other register":           "0201" + "00" + kind + "00004841",
			"other type":               "0201" + register + "00" + "00004841",
			"head alone":               head,
			"short value":              head + "000048",
			"long value":               head + "0000484100",
			"value without reply head": "00004841",
		} {
			got := interfaceReading(t, body, reply)
			if got.Row.Name != row.Name || !reflect.DeepEqual(got.Raw, octets(t, reply)) ||
				got.Evaluation.Native != nil || got.Evaluation.Candidate != nil {
				t.Errorf("%s %s: %s yielded %+v", body, row.Name, name, got)
			}
		}
	}
	if rows != 11 {
		t.Fatalf("%d interface unit rows, want 11", rows)
	}
}

func TestB509SelectorCoordinates(t *testing.T) {
	for _, selector := range []B509Selector{
		{Class: "heat_pump", Body: string(octets(t, "0de901"))},
		{Class: "heat_pump_interface_unit", Body: string(octets(t, "540200ac08"))},
	} {
		neighbours := []B509Selector{{Class: "boiler", Body: selector.Body}}
		for index := range selector.Body {
			changed := []byte(selector.Body)
			changed[index] ^= 0x80
			neighbours = append(neighbours, B509Selector{Class: selector.Class, Body: string(changed)})
		}
		for _, neighbour := range neighbours {
			got, err := EvaluateB509("", roweval.Acquired[B509Selector]{Selector: neighbour, Payload: []byte{1, 2, 3, 4}})
			if err != nil || got.Row.Name != "" {
				t.Errorf("neighbour %s %x matched %+v, error %v", neighbour.Class, neighbour.Body, got, err)
			}
		}
	}
}

func TestRefrigerantScheduleRows(t *testing.T) {
	cases := []struct {
		class  string
		bodies []string
	}{
		{"heat_pump", []string{"0d8d00", "0d8e00", "0d1400", "0d1500", "0da800", "0db400"}},
		{"heat_pump_interface_unit", []string{"5402000d0a", "5402006a09", "5402009808", "540200a208", "540200a70e", "540200c20b", "540200c30b"}},
		{"boiler", nil}, {"", nil},
	}
	if RefrigerantCycle != time.Minute {
		t.Fatalf("cycle %s, want 60 seconds", RefrigerantCycle)
	}
	for _, c := range cases {
		got := RefrigerantReads(c.class, 0x31, 0x48)
		if len(got) != len(c.bodies) {
			t.Fatalf("%q got %d reads, want %d", c.class, len(got), len(c.bodies))
		}
		for i, body := range c.bodies {
			want := protocol.Frame{Source: 0x31, Target: 0x48, Primary: 0xb5, Secondary: 0x09, Data: octets(t, body), FrameType: protocol.FrameTypeInitiatorTarget}
			if !reflect.DeepEqual(got[i], want) {
				t.Errorf("%q read %d: %+v, want %+v", c.class, i, got[i], want)
			}
		}
	}
}
