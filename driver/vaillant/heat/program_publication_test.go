package heat

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

var programRead = time.Unix(1000, 0)

// programOf is a complete program: the named weekdays hold the periods and
// every other day has none.
func programOf(hotWater bool, zone byte, days map[int][]ProgramPeriod) Program {
	program := Program{
		HotWater: hotWater, Zone: zone, MaximumPeriods: 12, StatedAt: programRead,
		EvaluatedAt: programRead, ClockStart: programRead, FreshFor: 10 * time.Minute, RetainFor: 25 * time.Minute,
	}
	for weekday := range program.Days {
		program.Days[weekday] = ProgramDay{ReceivedAt: programRead, Periods: days[weekday]}
	}
	return program
}

func programPeriod(startHour, endHour byte, temperature uint16) ProgramPeriod {
	return ProgramPeriod{StartHour: startHour, EndHour: endHour, Temperature: &temperature}
}

func programStatement(serial string, programs ...Program) Statement {
	return Statement{
		ControllerPresent: true, ControllerSerial: serial, HotWater: true,
		Zones: []Zone{{Instance: 0}, {Instance: 1}}, ZoneBindings: []byte{0, 1}, Programs: programs,
	}
}

func publishProgram(t *testing.T, publisher *Publisher, session *recordingSession, statement Statement) semreg.PublicationBatch {
	t.Helper()
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	return session.staged[len(session.staged)-1]
}

// programValues is keyed by resource, program, period number and fact.
func programValues(t *testing.T, facts []semreg.FactCandidate) map[string]string {
	t.Helper()
	values := map[string]string{}
	for _, fact := range facts {
		if err := fact.Validate(); err != nil {
			t.Fatal(err)
		}
		if err := thermal.New().ValidateFact(fact.Key, fact.Value); err != nil {
			t.Fatalf("%s: %v", fact.Key.FactID, err)
		}
		key := string(fact.Key.FactID)
		for _, dimension := range fact.Key.Dimensions {
			key += " " + programValueString(dimension.Value)
		}
		values[key] = programValueString(*fact.Value)
	}
	if len(values) != len(facts) {
		t.Fatalf("facts share a key: %d keys, %d facts", len(values), len(facts))
	}
	return values
}

func programValueString(value semreg.Value) string {
	switch {
	case value.Text != nil:
		return *value.Text
	case len(value.Symbols) == 1:
		return value.Symbols[0].Token
	default:
		return fmt.Sprintf("%se%d %s", value.Quantity.Number.Coefficient, value.Quantity.Number.Exponent10, value.Quantity.Unit)
	}
}

func TestProgramPublicationValuesAndResults(t *testing.T) {
	statement := programStatement("program-controller",
		programOf(false, 0, map[int][]ProgramPeriod{
			0: {{StartHour: 6, StartMinute: 30, EndHour: 8, EndMinute: 10}},
			2: {programPeriod(0, 24, 215)},
		}),
		programOf(true, 0, map[int][]ProgramPeriod{6: {programPeriod(5, 22, 550)}}),
		// A zone the graph does not hold has no subject for its program.
		programOf(false, 7, map[int][]ProgramPeriod{0: {programPeriod(1, 2, 200)}}),
	)
	_, index, _ := buildResources(statement, originStamp{})
	batch := publishProgram(t, &Publisher{}, &recordingSession{}, statement)
	zone, hotWater := string(index.zones[0]), string(index.hotWater)
	period := func(resource, program, entry, id string) string {
		return "thermal.program." + id + " " + resource + " " + entry + " " + program
	}
	monday, wednesday := "0e0 unit.one", "2e3 unit.one"
	sunday := "6e3 unit.one"
	want := map[string]string{
		"thermal.program.maximum_entries_per_day " + zone:            "12e0 unit.one",
		"thermal.program.maximum_entries_per_day " + hotWater:        "12e0 unit.one",
		period(zone, "heating", monday, "entry_days"):                "monday",
		period(zone, "heating", monday, "entry_start"):               "234e2 unit.second",
		period(zone, "heating", monday, "entry_end"):                 "294e2 unit.second",
		period(zone, "heating", wednesday, "entry_days"):             "wednesday",
		period(zone, "heating", wednesday, "entry_start"):            "0e0 unit.second",
		period(zone, "heating", wednesday, "entry_end"):              "864e2 unit.second",
		period(zone, "heating", wednesday, "entry_heating_setpoint"): "29465e-2 unit.kelvin",
		period(hotWater, "dhw", sunday, "entry_days"):                "sunday",
		period(hotWater, "dhw", sunday, "entry_start"):               "18e3 unit.second",
		period(hotWater, "dhw", sunday, "entry_end"):                 "792e2 unit.second",
	}
	// The hot-water temperature has no entry: it stays native.
	if got := programValues(t, batch.FactUpserts); !maps.Equal(got, want) {
		t.Fatalf("facts %v\nwant %v", got, want)
	}
	for _, fact := range batch.FactUpserts {
		link := linkByBinding(t, batch.IdentityLinkUpserts, *fact.BindingID)
		if link.Resource == nil || string(*link.Resource) != *fact.Key.Dimensions[0].Value.Text ||
			fact.Quality.Promotion != semreg.PromotionPromoted || fact.Quality.Qualification != semreg.QualificationCandidate {
			t.Fatalf("binding or quality of %+v", fact)
		}
	}

	// A program the controller does not offer is absent from the statement, and
	// an offered program without any period still states its maximum.
	empty := publishProgram(t, &Publisher{}, &recordingSession{}, programStatement("program-controller", programOf(false, 1, nil)))
	got := programValues(t, empty.FactUpserts)
	if !maps.Equal(got, map[string]string{"thermal.program.maximum_entries_per_day " + string(index.zones[1]): "12e0 unit.one"}) {
		t.Fatalf("program without a period: %v", got)
	}
	if none := publishProgram(t, &Publisher{}, &recordingSession{}, programStatement("program-controller")); len(none.FactUpserts) != 0 {
		t.Fatalf("no offered program: %+v", none.FactUpserts)
	}
	unbound := programStatement("program-controller", programOf(false, 0, nil))
	unbound.ZoneBindings = nil
	if batch := publishProgram(t, &Publisher{}, &recordingSession{}, unbound); len(batch.FactUpserts) != 0 {
		t.Fatalf("zone without its binding: %+v", batch.FactUpserts)
	}
}

// Identity fields of a program fact, and the production mutation each case
// catches:
//   - controller serial: the resource. An identifier without it keeps the candidate after a change of controller.
//   - zone instance: the resource of a heating program. A fixed zone resource collapses both zones.
//   - hot-water flag: the resource and the time program. Naming every program "heating" loses it.
//   - weekday: the period number. Numbering by slot alone collides Monday with Tuesday.
//   - slot: the period number. Numbering by weekday alone collides both periods of a day.
//   - fact: entry_start and entry_end of one period. A candidate identifier without the fact collides them.
//   - another day: a running count over the week moves the numbers of later days.
//   - restart: a publisher sequence or a receipt time in an identifier changes it.
func TestProgramPublicationIdentity(t *testing.T) {
	base := map[int][]ProgramPeriod{0: {programPeriod(1, 2, 200)}, 4: {programPeriod(3, 4, 210)}}
	identities := func(serial string, programs ...Program) map[semreg.CandidateID]string {
		t.Helper()
		batch := publishProgram(t, &Publisher{}, &recordingSession{}, programStatement(serial, programs...))
		out := map[semreg.CandidateID]string{}
		for _, fact := range batch.FactUpserts {
			key := string(fact.Key.FactID)
			for _, dimension := range fact.Key.Dimensions {
				key += " " + programValueString(dimension.Value)
			}
			out[fact.CandidateID] = key
		}
		if len(out) != len(batch.FactUpserts) {
			t.Fatalf("candidates share an identifier: %+v", batch.FactUpserts)
		}
		return out
	}
	disjoint := func(name string, a, b map[semreg.CandidateID]string) {
		t.Helper()
		keys := map[string]bool{}
		for _, key := range b {
			keys[key] = true
		}
		for id, key := range a {
			if _, ok := b[id]; ok || keys[key] {
				t.Fatalf("%s: %s kept %s", name, id, key)
			}
		}
	}
	zone := identities("serial-one", programOf(false, 0, base))
	if len(zone) != 9 {
		t.Fatalf("facts = %d", len(zone))
	}
	if again := identities("serial-one", programOf(false, 0, base)); !maps.Equal(zone, again) {
		t.Fatalf("restart changed identifiers: %v, %v", zone, again)
	}
	disjoint("controller serial", zone, identities("serial-two", programOf(false, 0, base)))
	disjoint("zone instance", zone, identities("serial-one", programOf(false, 1, base)))
	disjoint("hot water", zone, identities("serial-one", programOf(true, 0, base)))

	one := []ProgramPeriod{programPeriod(1, 2, 200)}
	for name, days := range map[string]map[int][]ProgramPeriod{
		"weekday": {0: one, 1: one},
		"slot":    {0: {one[0], one[0]}},
	} {
		// Two equal periods stay two sets of facts beside the one maximum.
		if got := identities("serial-one", programOf(false, 0, days)); len(got) != 9 {
			t.Fatalf("%s: %v", name, got)
		}
	}

	changed := maps.Clone(base)
	changed[0] = []ProgramPeriod{programPeriod(1, 2, 200), programPeriod(5, 6, 220), programPeriod(7, 8, 230)}
	after := identities("serial-one", programOf(false, 0, changed))
	for id, key := range zone {
		if after[id] != key {
			t.Fatalf("a change of Monday moved %s from %s to %q", id, key, after[id])
		}
	}
}

func TestProgramPublicationRetainsAndWithdraws(t *testing.T) {
	publisher, session := &Publisher{}, &recordingSession{}
	days := map[int][]ProgramPeriod{0: {programPeriod(1, 2, 200), programPeriod(3, 4, 210)}, 1: {programPeriod(5, 6, 220)}}
	statement := programStatement("retention-controller", programOf(false, 0, days))
	publish := func(change func(*Program)) semreg.PublicationBatch {
		t.Helper()
		if change != nil {
			change(&statement.Programs[0])
		}
		return publishProgram(t, publisher, session, statement)
	}

	// A weekday that was never read withholds the program as a whole.
	unread := publish(func(program *Program) { program.Days[6].ReceivedAt = time.Time{} })
	if len(unread.FactUpserts) != 0 || len(unread.FactWithdrawals) != 0 {
		t.Fatalf("incomplete program: %+v", unread.FactUpserts)
	}
	first := publish(func(program *Program) { program.Days[6].ReceivedAt = programRead })
	if len(first.FactUpserts) != 1+3*4 {
		t.Fatalf("first publication = %d facts", len(first.FactUpserts))
	}

	// A failed read leaves the receipts, so later publications keep the facts.
	stale := publish(func(program *Program) { program.EvaluatedAt = programRead.Add(11 * time.Minute) })
	if len(stale.FactUpserts) != 0 || len(stale.FactWithdrawals) != 0 {
		t.Fatalf("failed read: %+v, %v", stale.FactUpserts, stale.FactWithdrawals)
	}
	restarted := publishProgram(t, &Publisher{}, &recordingSession{}, statement)
	for _, fact := range restarted.FactUpserts {
		if fact.Quality.Freshness != semreg.FreshnessStale {
			t.Fatalf("aged program is %s", fact.Quality.Freshness)
		}
	}
	if len(restarted.FactUpserts) != len(first.FactUpserts) {
		t.Fatalf("aged program = %d facts", len(restarted.FactUpserts))
	}

	// A new reading of one day publishes that day alone.
	reread := publish(func(program *Program) {
		program.Days[0] = ProgramDay{ReceivedAt: program.EvaluatedAt, Periods: days[0][:1]}
	})
	if len(reread.FactUpserts) != 4 || len(reread.FactWithdrawals) != 4 {
		t.Fatalf("read-back of one day: %d upserts, %d withdrawals", len(reread.FactUpserts), len(reread.FactWithdrawals))
	}
	for _, fact := range reread.FactUpserts {
		if fact.Quality.Freshness != semreg.FreshnessFresh || fact.Revision == "1" {
			t.Fatalf("reread fact %+v", fact)
		}
	}

	// A day past its retention takes the whole program with it: the remaining
	// days must not make it look like a day without a period.
	expired := publish(func(program *Program) { program.EvaluatedAt = programRead.Add(25 * time.Minute) })
	if len(expired.FactUpserts) != 0 || len(expired.FactWithdrawals) != 1+2*4 {
		t.Fatalf("expired day: %d upserts, %d withdrawals", len(expired.FactUpserts), len(expired.FactWithdrawals))
	}

	publish(func(program *Program) { program.EvaluatedAt = programRead.Add(11 * time.Minute) })
	statement.Programs = nil
	if gone := publish(nil); len(gone.FactWithdrawals) != 1+2*4 {
		t.Fatalf("program no longer offered: %v", gone.FactWithdrawals)
	}
	statement = programStatement("retention-controller", programOf(false, 0, days))
	publish(nil)
	statement = Statement{}
	if lost := publish(nil); len(lost.FactWithdrawals) != len(first.FactUpserts) {
		t.Fatalf("lost root: %v", lost.FactWithdrawals)
	}
}
