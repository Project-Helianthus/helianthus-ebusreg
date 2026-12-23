package heat

import (
	"encoding/binary"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

func registerFloat(value float32) []byte {
	return binary.LittleEndian.AppendUint32(nil, math.Float32bits(value))
}

func registerCounter(value uint32) []byte { return binary.LittleEndian.AppendUint32(nil, value) }

// registerReading decodes one local register reply with the row the driver
// uses. A reply without a value gives a reading that is not present.
func registerReading(t *testing.T, group, instance byte, register uint16, value []byte) DHWReading {
	t.Helper()
	selector := input.B524Selector{Opcode: input.OpcodeLocal, Group: group, Instance: instance, Register: register, Operation: input.OperationRead}
	reply := append([]byte{0x01, instance, group, byte(register), byte(register >> 8)}, value...)
	record := input.Record{
		Selector: selector, Request: []byte{byte(input.OpcodeLocal), 0x00, group, instance, byte(register), byte(register >> 8)},
		Reply: reply, Replied: true, Source: 0xf0, Target: 0x15,
	}
	for _, row := range input.ExtendedRows() {
		if !row.Matches(selector) {
			continue
		}
		for _, decode := range row.Decodes {
			if decode.Purpose != input.PurposeValueRead {
				continue
			}
			result := row.Decode(record, decode)
			reading := positionReading(Reading{Family: "controller-700", Group: group, Instance: instance, Register: register})
			if result.Outcome == input.OutcomeValue {
				reading.Present, reading.Text = true, result.Value.Text
			}
			reading.Reply = reply
			return reading
		}
	}
	t.Fatalf("no value row for %02x/%02x/%04x", group, instance, register)
	return DHWReading{}
}

func pumpID(instance byte) semreg.ResourceID {
	parent := string(testID("controller", "", "serial-alpha"))
	circuit := testID("circuit", parent, testSlot(2, instance))
	return testID("pump", string(circuit), testSlot(2, instance)+"/pump")
}

// Fact identity fields, and the production mutation each assertion catches:
//   - pack id and version: a key that names another pack.
//   - fact id: two rows that swap their elements, or a row that keeps its gap.
//   - dimension id: a subject that stays the circuit for the pump, or the system for a circuit value.
//   - dimension text: a value bound to the other circuit, to the circuit instead of its pump, or to the system.
//   - group and register: a row that reads a neighbouring register.
//   - instance: the two circuits carry different numbers; a fixed instance repeats one of them.
//   - unit and number: a missing kelvin offset, percent scale, bar scale or hour factor.
func TestControllerValuesFromRegisterBytes(t *testing.T) {
	parent := string(testID("controller", "", "serial-alpha"))
	system := testID("system", parent, testSlot(0, 0))
	circuit := func(instance byte) semreg.ResourceID { return testID("circuit", parent, testSlot(2, instance)) }
	type vector struct {
		id, name, nativeUnit, native string
		group, instance              byte
		register                     uint16
		reply, empty                 []byte
		element, unit, dimension     string
		subject                      semreg.ResourceID
		number                       semreg.Decimal
	}
	nan := registerFloat(float32(math.NaN()))
	noCount := registerCounter(math.MaxUint32)
	decimal := func(coefficient string, exponent int32) semreg.Decimal {
		return semreg.Decimal{Coefficient: coefficient, Exponent10: exponent}
	}
	vectors := []vector{
		{"system.outdoor_average", "outdoor_temperature_daily_average", "°C", "6.5", 0x00, 0, 0x0095, registerFloat(6.5), nan,
			"thermal.measurement.outdoor_air_temperature_average", "unit.kelvin", "thermal.dimension.system", system, decimal("27965", -2)},
		{"system.pressure", "water_pressure", "bar", "1.625", 0x00, 0, 0x0039, registerFloat(1.625), nan,
			"thermal.measurement.system_water_pressure", "unit.pascal", "thermal.dimension.system", system, decimal("1625", 2)},
		{"circuit.flow_setpoint", "circuit_flow_temperature_setpoint", "°C", "40", 0x02, 0, 0x0007, registerFloat(40), nan,
			"thermal.setpoint.circuit_flow_temperature", "unit.kelvin", "thermal.dimension.circuit", circuit(0), decimal("31315", -2)},
		{"circuit.flow_setpoint", "circuit_flow_temperature_setpoint", "°C", "41", 0x02, 1, 0x0007, registerFloat(41), nan,
			"thermal.setpoint.circuit_flow_temperature", "unit.kelvin", "thermal.dimension.circuit", circuit(1), decimal("31415", -2)},
		{"circuit.humidity", "circuit_room_humidity", "%", "44", 0x02, 0, 0x0022, registerFloat(44), nan,
			"thermal.measurement.circuit_humidity", "unit.ratio", "thermal.dimension.circuit", circuit(0), decimal("44", -2)},
		{"circuit.dew_point", "circuit_dew_point_temperature", "°C", "9.5", 0x02, 1, 0x0023, registerFloat(9.5), nan,
			"thermal.measurement.dew_point", "unit.kelvin", "thermal.dimension.circuit", circuit(1), decimal("28265", -2)},
		{"circuit.pump_hours", "circuit_pump_operating_time_total", "h", "1200", 0x02, 0, 0x0024, registerCounter(1200), noCount,
			"thermal.measurement.pump_running_time", "unit.second", "thermal.dimension.pump", pumpID(0), decimal("432", 4)},
		{"circuit.pump_hours", "circuit_pump_operating_time_total", "h", "1201", 0x02, 1, 0x0024, registerCounter(1201), noCount,
			"thermal.measurement.pump_running_time", "unit.second", "thermal.dimension.pump", pumpID(1), decimal("43236", 2)},
	}
	statement := func(reads ...DHWReading) Statement {
		statement := boundStatement(t)
		statement.ControllerReadings, statement.DHWReadings = reads, nil
		return statement
	}
	for _, v := range vectors {
		t.Run(v.id+"/"+v.native, func(t *testing.T) {
			read := registerReading(t, v.group, v.instance, v.register, v.reply)
			batch := publishStatement(t, statement(read), nil)
			if len(batch.FactUpserts) != 1 {
				t.Fatalf("published %d facts", len(batch.FactUpserts))
			}
			fact := batch.FactUpserts[0]
			if fact.Value.Quantity == nil || fact.Value.Quantity.Number != v.number || string(fact.Value.Quantity.Unit) != v.unit {
				t.Fatalf("value %+v, want %+v %s", fact.Value.Quantity, v.number, v.unit)
			}
			assertKey(t, fact.Key, v.element, v.dimension, string(v.subject))
			link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
			if link.Resource == nil || *link.Resource != v.subject {
				t.Fatalf("fact is bound to %+v", link)
			}
			if err := fact.Validate(); err != nil {
				t.Fatal(err)
			}
			if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
				t.Fatal(err)
			}

			// The native name, value and unit are the ones the gap rows carried.
			feed := mustFeed(t, controllerFeeds, v.id)
			if feed.Gap != "" || feed.NativeName != v.name || feed.NativeUnit != v.nativeUnit || feed.Register != v.register || feed.Group != v.group {
				t.Fatalf("row %+v", feed)
			}
			reading := read.Reading
			reading.Resource = string(v.subject)
			outcome := Apply(feed, reading)
			if outcome.NativeText != v.native {
				t.Fatalf("native value %q", outcome.NativeText)
			}
			requireEvidence(t, outcome, "native="+v.native, "unit="+v.nativeUnit, "name="+v.name)
		})
		for label, reply := range map[string][]byte{"sentinel": v.empty, "short": v.reply[:2], "header only": nil} {
			t.Run(v.id+"/"+v.native+"/"+label, func(t *testing.T) {
				read := registerReading(t, v.group, v.instance, v.register, reply)
				if read.Present {
					t.Fatalf("reply decoded to %q", read.Text)
				}
				if batch := publishStatement(t, statement(read), nil); len(batch.FactUpserts) != 0 {
					t.Fatalf("published %+v", batch.FactUpserts)
				}
				feed := mustFeed(t, controllerFeeds, v.id)
				reading := read.Reading
				reading.Resource = string(v.subject)
				if got := Apply(feed, reading); got.Status != StatusUnknown || got.Value != nil || string(got.Key.FactID) != v.element {
					t.Fatalf("outcome %+v", got)
				}
			})
		}
	}
}

// Pump identity and presence fields, and the production mutation each case catches:
//   - role and kind: a pump published as a terminal unit or another kind.
//   - parent: a pump anchored on the controller, or on the other circuit.
//   - slot: two circuits that share one pump slot.
//   - relation definition, direction and endpoints: a reversed or system-member relation.
//   - group, register: a zone date register or the pump start counter adds a pump.
//   - instance: a reading of one circuit, or of an inactive circuit, adds another circuit's pump.
//   - family, presence, number, retention: a reading that cannot feed the fact adds a pump.
//   - circuit binding: a pump of an unbound circuit publishes a fact.
func TestCircuitPumpFollowsReportedRunningTime(t *testing.T) {
	parent := string(testID("controller", "", "serial-alpha"))
	system := testID("system", parent, testSlot(0, 0))
	pumpRead := func(instance byte) DHWReading {
		return registerReading(t, 0x02, instance, 0x0024, registerCounter(12))
	}
	pumps := func(batch semreg.PublicationBatch) []semreg.Resource {
		var out []semreg.Resource
		for _, resource := range batch.ResourceUpserts {
			if resource.Kind == "resource.pump" {
				out = append(out, resource)
			}
		}
		return out
	}

	for _, instance := range []byte{0, 1} {
		statement := boundStatement(t)
		statement.ControllerReadings, statement.DHWReadings = []DHWReading{pumpRead(instance)}, nil
		batch := publishStatement(t, statement, nil)
		circuit := testID("circuit", parent, testSlot(2, instance))
		got := pumps(batch)
		if len(got) != 1 || got[0].ResourceID != pumpID(instance) || got[0].Anchor.Class != semreg.AnchorComponent ||
			got[0].Anchor.Parent == nil || *got[0].Anchor.Parent != circuit ||
			got[0].Anchor.Slot == nil || *got[0].Anchor.Slot != testSlot(2, instance)+"/pump" {
			t.Fatalf("circuit %d pumps %+v", instance, got)
		}
		members := 0
		for _, relation := range batch.RelationUpserts {
			if relation.To != pumpID(instance) && relation.From != pumpID(instance) {
				continue
			}
			members++
			if err := relation.Validate(); err != nil {
				t.Fatal(err)
			}
			if relation.Definition.ID != "thermal.relation.pump_member" || relation.From != circuit || relation.To != pumpID(instance) || relation.From == system {
				t.Fatalf("pump relation %+v", relation)
			}
		}
		if members != 1 {
			t.Fatalf("pump has %d relations", members)
		}

		statement.CircuitBindings = []byte{1 - instance}
		unbound := publishStatement(t, statement, nil)
		if len(pumps(unbound)) != 1 || len(unbound.FactUpserts) != 0 {
			t.Fatalf("unbound circuit %d published %+v", instance, unbound.FactUpserts)
		}
	}

	both := boundStatement(t)
	both.ControllerReadings = []DHWReading{pumpRead(1), pumpRead(0)}
	if got := pumps(publishStatement(t, both, nil)); len(got) != 2 {
		t.Fatalf("two circuits gave %d pumps", len(got))
	}

	for name, change := range map[string]func(*DHWReading){
		"zone group":       func(read *DHWReading) { read.Group = 0x03 },
		"pump starts":      func(read *DHWReading) { read.Register = 0x0025 },
		"inactive circuit": func(read *DHWReading) { read.Instance = 2 },
		"other family":     func(read *DHWReading) { read.Family = "controller-other" },
		"absent":           func(read *DHWReading) { read.Present = false },
		"not a number":     func(read *DHWReading) { read.Text = "NaN" },
		"not retained":     func(read *DHWReading) { read.EvaluatedAt = read.ReceivedAt.Add(read.RetainFor) },
	} {
		t.Run(name, func(t *testing.T) {
			read := pumpRead(0)
			change(&read)
			statement := boundStatement(t)
			statement.ControllerReadings = []DHWReading{read}
			if got := pumps(publishStatement(t, statement, nil)); len(got) != 0 {
				t.Fatalf("published pumps %+v", got)
			}
		})
	}

	t.Run("deactivated circuit", func(t *testing.T) {
		feed := mustFeed(t, CircuitFeeds(), "circuit.pump_hours")
		reading := textAt(feed, "12", "pump-east", "controller-700", 0)
		reading.Deactivated = true
		got := Apply(feed, reading)
		if got.Status != StatusWithdrawn || got.Value != nil {
			t.Fatalf("outcome %+v", got)
		}
		assertKey(t, got.Key, "thermal.measurement.pump_running_time", "thermal.dimension.pump", "pump-east")
	})
}

// The idle sweep decodes with the register row of its own table and retains the
// native text, so the counter pattern without a value arrives as a number.
func TestSweptPumpCounterWithoutValuePublishesNothing(t *testing.T) {
	reads := native.RegisterSweep(nativepoints.DeviceClassController, "controller-700",
		map[native.RegisterGroup][]byte{{Opcode: 0x02, Group: 0x02}: {0}}, nil)
	at := slices.IndexFunc(reads, func(read native.RegisterRead) bool {
		return read.Selector.Opcode == 0x02 && read.Selector.Group == 0x02 && read.Selector.Register == 0x0024
	})
	if at < 0 {
		t.Fatal("the sweep does not read the pump counter")
	}
	swept := func(count uint32) DHWReading {
		value := reads[at].Retain(registerCounter(count), time.Unix(1, 0))
		if value.Native == nil {
			t.Fatalf("sweep retained no value for %d", count)
		}
		return positionReading(Reading{Present: true, Text: value.Native.Native, Family: "controller-700", Group: 0x02, Register: 0x0024})
	}
	publish := func(read DHWReading) (pumps, facts int) {
		statement := boundStatement(t)
		statement.ControllerReadings, statement.DHWReadings = []DHWReading{read}, nil
		batch := publishStatement(t, statement, nil)
		for _, resource := range batch.ResourceUpserts {
			if resource.Kind == "resource.pump" {
				pumps++
			}
		}
		return pumps, len(batch.FactUpserts)
	}

	if pumps, facts := publish(swept(12)); pumps != 1 || facts != 1 {
		t.Fatalf("swept counter gave %d pumps and %d facts", pumps, facts)
	}
	none := swept(math.MaxUint32)
	if pumps, facts := publish(none); pumps != 0 || facts != 0 {
		t.Fatalf("swept counter without a value gave %d pumps and %d facts", pumps, facts)
	}
	feed := mustFeed(t, CircuitFeeds(), "circuit.pump_hours")
	got := Apply(feed, textAt(feed, none.Text, "pump-east", "controller-700", 0))
	if got.Status == StatusFed || got.Value != nil {
		t.Fatalf("outcome %+v", got)
	}
}
