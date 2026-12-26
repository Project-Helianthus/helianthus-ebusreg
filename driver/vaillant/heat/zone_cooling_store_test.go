package heat

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

// sweptReading decodes one reply with the register row of the idle sweep. A
// reply without a value gives a reading that is not present.
func sweptReading(t *testing.T, family string, group, instance byte, register uint16, reply []byte) DHWReading {
	t.Helper()
	reads := native.RegisterSweep(nativepoints.DeviceClassController, family,
		map[native.RegisterGroup][]byte{{Opcode: 0x02, Group: 0x03}: {instance}}, nil)
	at := slices.IndexFunc(reads, func(read native.RegisterRead) bool {
		return read.Selector.Opcode == 0x02 && read.Selector.Group == group && read.Selector.Instance == instance &&
			read.Selector.Register == register
	})
	if at < 0 {
		t.Fatalf("the sweep does not read %02x/%02x/%04x", group, instance, register)
	}
	value := reads[at].Retain(reply, time.Unix(1, 0))
	reading := Reading{Family: family, Group: group, Instance: instance, Register: register}
	if value.Native != nil {
		reading.Present, reading.Text = true, value.Native.Native
		if code, err := strconv.Atoi(reading.Text); err == nil && group == 0x03 {
			reading.Code = &code
		}
	}
	out := positionReading(reading)
	out.Reply = reply
	return out
}

// Fields of the cooling fact, and the production mutation each case catches:
//   - code: 0 and 1 swapped, or day or manual given a token.
//   - family: the second family left without the token of its time program.
//   - element: the row publishing the heating mode, or keeping its gap.
//   - zone instance and resource: a value bound to the other zone.
func TestZoneCoolingModeFollowsTheRegister(t *testing.T) {
	parent := string(testID("controller", "", "serial-alpha"))
	for _, family := range []string{"controller-700", "controller-720"} {
		for _, instance := range []byte{0, 1} {
			for code, token := range []string{"off", "auto", "", ""} {
				t.Run(fmt.Sprintf("%s/zone %d/code %d", family, instance, code), func(t *testing.T) {
					statement := boundStatement(t)
					statement.DHWReadings = nil
					statement.ControllerReadings = []DHWReading{sweptReading(t, family, 0x03, instance, 0x0001, []byte{byte(code), 0})}
					if !ControllerFactRead(statement.ControllerReadings[0].Reading) {
						t.Fatal("the register cannot enter acquisition")
					}
					batch := publishStatement(t, statement, nil)
					if token == "" {
						if len(batch.FactUpserts) != 0 {
							t.Fatalf("published %+v", batch.FactUpserts)
						}
						return
					}
					if len(batch.FactUpserts) != 1 {
						t.Fatalf("published %d facts", len(batch.FactUpserts))
					}
					fact := batch.FactUpserts[0]
					assertKey(t, fact.Key, "thermal.mode.zone_cooling", "thermal.dimension.zone",
						string(testID("zone", parent, testSlot(3, instance))))
					if fact.Value.Symbol == nil || fact.Value.Symbol.Token != token {
						t.Fatalf("value %+v, want %s", fact.Value, token)
					}
					if err := fact.Validate(); err != nil {
						t.Fatal(err)
					}
					if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}

	feed := mustFeed(t, ZoneFeeds(), "zone.cooling_mode")
	for family, labels := range map[string][]string{"controller-700": {"Day"}, "controller-720": {"Manual"}} {
		got := Apply(feed, codeAt(feed, 2, "zone-east", family, 0))
		mustProjection(t, got, labels[0])
	}
}

func storeID(name string) semreg.ResourceID {
	return testID("store", string(testID("controller", "", "serial-alpha")), testSlot(0, 0)+"/"+name)
}

func storeRead(t *testing.T, register uint16, value float32) DHWReading {
	t.Helper()
	return sweptReading(t, "controller-700", 0x00, 0, register, registerFloat(value))
}

func storeStatement(t *testing.T, readings ...DHWReading) Statement {
	t.Helper()
	statement := boundStatement(t)
	statement.Cylinders = []Cylinder{{Instance: 0}, {Instance: 4}}
	statement.ControllerReadings, statement.DHWReadings = readings, nil
	return statement
}

func storeIDs(batch semreg.PublicationBatch) []semreg.ResourceID {
	var ids []semreg.ResourceID
	for _, resource := range batch.ResourceUpserts {
		if resource.Kind == "resource.thermal_store" {
			ids = append(ids, resource.ResourceID)
		}
	}
	slices.Sort(ids)
	return ids
}

type storeVector struct {
	register uint16
	value    float32
	element  string
	store    string
	number   semreg.Decimal
}

func storeVectors() []storeVector {
	return []storeVector{
		{0x009D, 55.5, "thermal.measurement.store_top_temperature", "hot-water-cylinder", semreg.Decimal{Coefficient: "32865", Exponent10: -2}},
		{0x009E, 40.25, "thermal.measurement.store_bottom_temperature", "hot-water-cylinder", semreg.Decimal{Coefficient: "3134", Exponent10: -1}},
		{0x009F, 48, "thermal.measurement.store_top_temperature", "buffer", semreg.Decimal{Coefficient: "32115", Exponent10: -2}},
		{0x00A0, 32.5, "thermal.measurement.store_bottom_temperature", "buffer", semreg.Decimal{Coefficient: "30565", Exponent10: -2}},
	}
}

// Fields of a store fact, and the production mutation each assertion catches:
//   - register: top and bottom exchanged, or a sensor put into the other store.
//   - unit and number: a missing kelvin offset.
//   - fact id and dimension: the single store temperature, or another subject.
//   - dimension text and binding: a value bound to the other store, to a solar cylinder or to the system.
//   - store slot and parent: a slot that meets a solar cylinder, or a store not under the root.
func TestSensorStoresCarryTopAndBottomTemperatures(t *testing.T) {
	parent := string(testID("controller", "", "serial-alpha"))
	system := testID("system", parent, testSlot(0, 0))
	var readings []DHWReading
	for _, v := range storeVectors() {
		readings = append(readings, storeRead(t, v.register, v.value))
		if !ControllerFactRead(readings[len(readings)-1].Reading) {
			t.Fatalf("register %04x cannot enter acquisition", v.register)
		}
	}
	session, publisher := &recordingSession{}, &Publisher{}
	publishTo(t, publisher, session, storeStatement(t, readings...))
	batch := session.staged[0]
	byID := resourcesByID(t, batch)
	for _, name := range []string{"hot-water-cylinder", "buffer"} {
		expectResource(t, byID, storeID(name), "resource.thermal_store", semreg.AnchorEquipment, semreg.AnchorNativeSlot,
			parent, testSlot(0, 0)+"/"+name)
		if !slices.ContainsFunc(batch.RelationUpserts, func(row semreg.RelationInstance) bool {
			return row.Definition.ID == "thermal.relation.system_member" && row.From == system && row.To == storeID(name)
		}) {
			t.Fatalf("%s is no system member", name)
		}
	}
	solar := []semreg.ResourceID{testID("store", parent, testSlot(5, 0)), testID("store", parent, testSlot(5, 4))}
	want := append([]semreg.ResourceID{storeID("hot-water-cylinder"), storeID("buffer")}, solar...)
	slices.Sort(want)
	if got := storeIDs(batch); !slices.Equal(got, want) {
		t.Fatalf("stores %v, want %v", got, want)
	}
	if got := publisher.PublishedResources().Cylinders; len(got) != 2 || got[0] != solar[0] || got[4] != solar[1] {
		t.Fatalf("solar cylinders moved: %v", got)
	}
	if len(batch.FactUpserts) != len(storeVectors()) {
		t.Fatalf("published %d facts", len(batch.FactUpserts))
	}
	for _, v := range storeVectors() {
		at := slices.IndexFunc(batch.FactUpserts, func(fact semreg.FactCandidate) bool {
			return string(fact.Key.FactID) == v.element && *fact.Key.Dimensions[0].Value.Text == string(storeID(v.store))
		})
		if at < 0 {
			t.Fatalf("no %s of %s", v.element, v.store)
		}
		fact := batch.FactUpserts[at]
		assertKey(t, fact.Key, v.element, "thermal.dimension.thermal_store", string(storeID(v.store)))
		if fact.Value.Quantity == nil || fact.Value.Quantity.Number != v.number || fact.Value.Quantity.Unit != "unit.kelvin" {
			t.Fatalf("%04x value %+v", v.register, fact.Value.Quantity)
		}
		link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
		if link.Resource == nil || *link.Resource != storeID(v.store) || link.State != semreg.LinkQualified {
			t.Fatalf("%04x is bound to %+v", v.register, link)
		}
		if err := fact.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
			t.Fatal(err)
		}
	}
	// The sensors are read in group 0 and are no observation of the system.
	if hasBindingLink(batch.IdentityLinkUpserts, semreg.NativeBindingID("binding."+string(system))) {
		t.Fatal("a store sensor bound the system")
	}

	// One sensor is enough for its store, and gives no other store.
	for _, v := range storeVectors() {
		one := publishStatement(t, storeStatement(t, storeRead(t, v.register, v.value)), nil)
		want := append([]semreg.ResourceID{storeID(v.store)}, solar...)
		slices.Sort(want)
		if got := storeIDs(one); !slices.Equal(got, want) || len(one.FactUpserts) != 1 {
			t.Fatalf("%04x alone gave stores %v and %d facts", v.register, got, len(one.FactUpserts))
		}
	}
}

// Fields of a sensor reading, and the production mutation each case catches:
//   - group: the cylinder group taken for the regulator group.
//   - instance: a second instance of a single register.
//   - register: a neighbouring or a differential sensor register taken for a store sensor.
//   - family, presence, text and retention: a reading that cannot feed a fact adds a store.
//   - reply: the not-a-number reply of a sensor that is not connected read as a value.
func TestSensorThatDoesNotReportGivesNoStoreAndNoFact(t *testing.T) {
	stores := func(statement Statement) (int, int) {
		batch := publishStatement(t, statement, nil)
		return len(storeIDs(batch)) - len(statement.Cylinders), len(batch.FactUpserts)
	}
	for _, v := range storeVectors() {
		for name, change := range map[string]func(*DHWReading){
			"cylinder group":        func(read *DHWReading) { read.Group = 0x05 },
			"second instance":       func(read *DHWReading) { read.Instance = 1 },
			"neighbouring register": func(read *DHWReading) { read.Register = 0x009C },
			"following register":    func(read *DHWReading) { read.Register = 0x00A1 },
			"differential sensor":   func(read *DHWReading) { read.Group, read.Register = 0x08, 0x0005 },
			"other family":          func(read *DHWReading) { read.Family = "controller-other" },
			"absent":                func(read *DHWReading) { read.Present = false },
			"not a number":          func(read *DHWReading) { read.Text = "NaN" },
			"not retained":          func(read *DHWReading) { read.EvaluatedAt = read.ReceivedAt.Add(read.RetainFor) },
		} {
			t.Run(fmt.Sprintf("%04x/%s", v.register, name), func(t *testing.T) {
				read := storeRead(t, v.register, v.value)
				change(&read)
				if added, facts := stores(storeStatement(t, read)); added != 0 || facts != 0 {
					t.Fatalf("gave %d stores and %d facts", added, facts)
				}
			})
		}
		t.Run(fmt.Sprintf("%04x/not connected", v.register), func(t *testing.T) {
			read := storeRead(t, v.register, float32(math.NaN()))
			if read.Present {
				t.Fatalf("reply decoded to %q", read.Text)
			}
			if added, facts := stores(storeStatement(t, read)); added != 0 || facts != 0 {
				t.Fatalf("gave %d stores and %d facts", added, facts)
			}
		})
	}
}
