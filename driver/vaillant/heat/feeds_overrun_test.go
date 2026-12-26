package heat

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

// An empty element means that the code feeds none. A none code states that no
// special function runs; any other code without an element stays native.
type overrunCode struct {
	code    int
	element semreg.DefinitionID
	none    bool
}

const (
	overrunParty     semreg.DefinitionID = "thermal.overrun.party"
	overrunAway      semreg.DefinitionID = "thermal.overrun.one_day_away"
	overrunAtHome    semreg.DefinitionID = "thermal.overrun.one_day_at_home"
	overrunAir       semreg.DefinitionID = "thermal.overrun.one_time_ventilation"
	overrunHotWater  semreg.DefinitionID = "thermal.overrun.one_time_dhw"
	overrunSystemOff semreg.DefinitionID = "thermal.overrun.hvac_system_off"
)

var overrunDHWCodes = []overrunCode{
	{code: 0, none: true}, {code: 3, element: overrunParty}, {code: 5, element: overrunAway},
	{code: 6, element: overrunAtHome}, {code: 7}, {code: 8}, {code: 9, element: overrunHotWater},
	{code: 10, element: overrunSystemOff},
}

var overrunRegisters = []struct {
	name         string
	group        byte
	register     uint16
	lastInstance byte
	families     map[string][]overrunCode
}{
	{"circuit_special_function_mode", 0x02, 0x001D, 10, map[string][]overrunCode{
		"controller-700": {
			{code: 0, none: true}, {code: 2, element: overrunParty}, {code: 4, element: overrunAway},
			{code: 5, element: overrunAtHome}, {code: 6, element: overrunHotWater}, {code: 255, none: true},
		},
		"controller-720": {{code: 0, none: true}, {code: 6, element: overrunHotWater}, {code: 255, none: true}},
	}},
	{"zone_special_function_state", 0x03, 0x001B, 10, map[string][]overrunCode{
		"controller-700": {
			{code: 0, none: true}, {code: 1, element: overrunAir}, {code: 3, element: overrunParty}, {code: 4},
			{code: 5, element: overrunAway}, {code: 6, element: overrunAtHome}, {code: 7}, {code: 8},
			{code: 10, element: overrunSystemOff},
		},
		"controller-720": {
			{code: 0, none: true}, {code: 1, element: overrunAir}, {code: 4}, {code: 7},
			{code: 10, element: overrunSystemOff},
		},
	}},
	{"dhw_special_function_state", 0x01, 0x000F, 0, map[string][]overrunCode{
		"controller-700": overrunDHWCodes,
		"controller-720": overrunDHWCodes,
	}},
}

func documentedLabels(t *testing.T, name string, group byte, register uint16, family string) map[int]string {
	t.Helper()
	point, found := nativepoints.Lookup(nativepoints.DeviceClassController, name)
	if !found {
		t.Fatalf("no native point %s", name)
	}
	labels := map[int]string{}
	for _, location := range point.Locations {
		if location.Group != group || location.Register != register || !slices.Contains(location.ControllerFamilies, family) {
			continue
		}
		for _, label := range location.Enumeration {
			labels[int(label.Value)] = label.Label
		}
	}
	return labels
}

// applyOverrun offers one reading to every overrun row and returns the single
// outcome of the row that reads this address.
func applyOverrun(t *testing.T, reading Reading) (Outcome, bool) {
	t.Helper()
	var matched []Outcome
	for _, feed := range OverrunFeeds() {
		if outcome := Apply(feed, reading); outcome.Status != StatusUnmatched {
			matched = append(matched, outcome)
		}
	}
	if len(matched) > 1 {
		t.Fatalf("%d rows read one address", len(matched))
	}
	if len(matched) == 0 {
		return Outcome{}, false
	}
	return matched[0], true
}

func TestThermalOverrunDocumentedCodes(t *testing.T) {
	for _, row := range overrunRegisters {
		for family, codes := range row.families {
			t.Run(row.name+"/"+family, func(t *testing.T) {
				labels := documentedLabels(t, row.name, row.group, row.register, family)
				listed := make([]int, 0, len(codes))
				for _, code := range codes {
					listed = append(listed, code.code)
				}
				documented := make([]int, 0, len(labels))
				for code := range labels {
					documented = append(documented, code)
				}
				slices.Sort(documented)
				if !slices.Equal(documented, listed) {
					t.Fatalf("documented codes %v, table codes %v", documented, listed)
				}
				read := func(code int, instance byte, register uint16) (Outcome, bool) {
					return applyOverrun(t, Reading{Present: true, Family: family, Group: row.group, Register: register,
						Instance: instance, Code: &code, Resource: "system-one"})
				}
				for _, want := range codes {
					for _, instance := range []byte{0, row.lastInstance} {
						got, ok := read(want.code, instance, row.register)
						if !ok {
							t.Fatalf("code %d instance %d has no row", want.code, instance)
						}
						if got.NativeText != labels[want.code] || got.Namespace != NamespaceEbusreg ||
							got.Feed.NativeName != row.name || got.Grade != "Hypothesis" {
							t.Fatalf("code %d native evidence %+v", want.code, got)
						}
						switch {
						case want.element != "":
							mustSymbol(t, got, string(want.element), "active", "thermal.dimension.system", "system-one")
						case want.none:
							if got.Status != StatusNone || got.Value != nil || got.Key.FactID != "" {
								t.Fatalf("code %d is not quiet: %+v", want.code, got)
							}
						default:
							if got.Status != StatusProjection || got.Value != nil || got.Key.FactID != "" {
								t.Fatalf("code %d is not native only: %+v", want.code, got)
							}
						}
					}
					if _, ok := read(want.code, row.lastInstance+1, row.register); ok {
						t.Fatalf("code %d matched past the last instance", want.code)
					}
					if _, ok := read(want.code, 0, row.register+0x0100); ok {
						t.Fatalf("code %d matched another register", want.code)
					}
				}
				for code := 0; code <= 255; code++ {
					if slices.Contains(listed, code) {
						continue
					}
					got, ok := read(code, 0, row.register)
					if !ok || got.Status != StatusProjection || got.Value != nil || got.Key.FactID != "" ||
						got.NativeText != strconv.Itoa(code) {
						t.Fatalf("undocumented code %d: %+v", code, got)
					}
				}
			})
		}
	}
}

func TestThermalOverrunWithdrawal(t *testing.T) {
	at := time.Unix(1, 0)
	read := func(family string, group, instance byte, register uint16, text string, code *int) DHWReading {
		return DHWReading{
			Reading:    Reading{Present: true, Family: family, Group: group, Instance: instance, Register: register, Text: text, Code: code},
			Reply:      []byte{2, group, byte(register), byte(register >> 8), 0},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
		}
	}
	for _, row := range overrunRegisters {
		for family, codes := range row.families {
			t.Run(row.name+"/"+family, func(t *testing.T) {
				statement := Statement{
					ControllerPresent: true, ControllerSerial: t.Name(),
					Zones: []Zone{{Instance: 0}}, Circuits: []Circuit{{Instance: 0}},
					ZoneBindings: []byte{0}, CircuitBindings: []byte{0},
				}
				publisher, session := &Publisher{}, &recordingSession{}
				var published semreg.CandidateID
				publish := func(code int) (upserts []semreg.FactCandidate) {
					t.Helper()
					statement.ControllerReadings = []DHWReading{
						read(family, 0, 0, 0x0073, "7.25", nil),
						read(family, row.group, 0, row.register, strconv.Itoa(code), &code),
					}
					if err := publisher.Publish(context.Background(), session, statement); err != nil {
						t.Fatal(err)
					}
					batch := session.staged[len(session.staged)-1]
					for _, fact := range batch.FactUpserts {
						if strings.HasPrefix(string(fact.Key.FactID), "thermal.overrun.") {
							upserts = append(upserts, fact)
						}
					}
					if len(upserts) == 0 && published != "" && !slices.Contains(batch.FactWithdrawals, published) {
						t.Fatalf("code %d kept the overrun: %v", code, batch.FactWithdrawals)
					}
					return upserts
				}
				// Every code without an element, and one the table does not
				// document, follows each code that runs a special function.
				quiet := []int{0, 255, 200}
				for _, code := range codes {
					if code.element == "" {
						quiet = append(quiet, code.code)
					}
				}
				for _, running := range codes {
					if running.element == "" {
						continue
					}
					for _, stop := range quiet {
						facts := publish(running.code)
						if len(facts) != 1 || facts[0].Key.FactID != running.element {
							t.Fatalf("code %d published %+v", running.code, facts)
						}
						published = facts[0].CandidateID
						if facts := publish(stop); len(facts) != 0 {
							t.Fatalf("code %d published %+v", stop, facts)
						}
						published = ""
					}
				}
			})
		}
	}
}

// Identity fields of the system quick-mode row, and the production mutation each
// assertion catches:
//   - group: a row that ignores the group reads register 0x0074 of a circuit.
//   - register: a row that ignores the register reads the neighbouring values.
//   - instance: a row without the single bound reads a second instance.
//   - family: a row without the family table reads an unidentified controller.
//   - code: a row that moves a code publishes another overrun.
func TestThermalOverrunSystemQuickMode(t *testing.T) {
	states := map[int]struct {
		label   string
		element semreg.DefinitionID
		status  string
	}{
		0: {"dormant", "", StatusNone},
		1: {"ventilation", overrunAir, StatusFed},
		2: {"party", "", StatusProjection},
		3: {"away", overrunAway, StatusFed},
		4: {"one_day_at_home", overrunAtHome, StatusFed},
	}
	for _, family := range []string{"controller-700", "controller-720"} {
		read := func(code int, group, instance byte, register uint16, family string) (Outcome, bool) {
			return applyOverrun(t, Reading{Present: true, Family: family, Group: group, Instance: instance,
				Register: register, Code: &code, Resource: "system-one"})
		}
		for code := 0; code <= 255; code++ {
			got, ok := read(code, 0, 0, 0x0074, family)
			if !ok || got.Feed.ID != "overrun.system" || got.Namespace != NamespaceEbusreg {
				t.Fatalf("%s code %d: %+v, matched %t", family, code, got, ok)
			}
			want, documented := states[code]
			if !documented {
				want.label, want.status = strconv.Itoa(code), StatusProjection
			}
			if got.Status != want.status || got.NativeText != want.label {
				t.Fatalf("%s code %d: status %s, native %q", family, code, got.Status, got.NativeText)
			}
			if want.element == "" {
				if got.Value != nil || got.Key.FactID != "" {
					t.Fatalf("%s code %d activated %+v", family, code, got)
				}
				continue
			}
			mustSymbol(t, got, string(want.element), "active", "thermal.dimension.system", "system-one")
		}
		for name, neighbour := range map[string]struct {
			group, instance byte
			register        uint16
			family          string
		}{
			"group":    {2, 0, 0x0074, family},
			"register": {0, 0, 0x0075, family},
			"instance": {0, 1, 0x0074, family},
			"family":   {0, 0, 0x0074, ""},
		} {
			if got, ok := read(1, neighbour.group, neighbour.instance, neighbour.register, neighbour.family); ok {
				t.Fatalf("%s matched another %s: %+v", family, name, got)
			}
		}
	}
	if !ControllerFactRead(Reading{Register: 0x0074}) {
		t.Fatal("the system quick mode is not retained as a controller fact")
	}
}

// A code without an overrun withdraws the overrun the register published before.
func TestThermalOverrunSystemQuickModeWithdrawal(t *testing.T) {
	at := time.Unix(1, 0)
	statement := Statement{ControllerPresent: true, ControllerSerial: t.Name()}
	read := func(register uint16, text string, code *int) DHWReading {
		return DHWReading{
			Reading:    Reading{Present: true, Family: "controller-720", Register: register, Text: text, Code: code},
			Reply:      []byte{2, 0, byte(register), byte(register >> 8), 0},
			ReceivedAt: at, EvaluatedAt: at, ClockStart: at, FreshFor: time.Minute, RetainFor: 2 * time.Minute,
		}
	}
	publisher, session := &Publisher{}, &recordingSession{}
	publish := func(code int) (upserts []semreg.FactCandidate, withdrawn []semreg.CandidateID) {
		t.Helper()
		statement.ControllerReadings = []DHWReading{read(0x0073, "7.25", nil), read(0x0074, strconv.Itoa(code), &code)}
		if err := publisher.Publish(context.Background(), session, statement); err != nil {
			t.Fatal(err)
		}
		batch := session.staged[len(session.staged)-1]
		for _, fact := range batch.FactUpserts {
			if strings.HasPrefix(string(fact.Key.FactID), "thermal.overrun.") {
				upserts = append(upserts, fact)
			}
		}
		return upserts, batch.FactWithdrawals
	}
	for code, element := range map[int]semreg.DefinitionID{1: overrunAir, 3: overrunAway, 4: overrunAtHome} {
		for _, stop := range []int{0, 2, 255} {
			facts, _ := publish(code)
			if len(facts) != 1 || facts[0].Key.FactID != element {
				t.Fatalf("code %d published %+v", code, facts)
			}
			published := facts[0].CandidateID
			facts, withdrawn := publish(stop)
			if len(facts) != 0 || !slices.Contains(withdrawn, published) {
				t.Fatalf("code %d after %d: published %+v, withdrawn %v", stop, code, facts, withdrawn)
			}
		}
	}
}
