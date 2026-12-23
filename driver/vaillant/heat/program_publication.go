package heat

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

// Time programs the graph carries, as the values of the time-program qualifier.
const (
	ProgramHeating  = "heating"
	ProgramHotWater = "dhw"
)

// programEntryDayStride separates the period numbers of the weekdays. A period
// number is the weekday (0 is Monday) times the stride plus the slot of that
// day, so it does not move when another day changes.
const programEntryDayStride = 1000

var programWeekdays = [7]string{"monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"}

// Program is the weekly heating program of one zone, or the hot-water program,
// as the controller stated it. A program the controller does not offer has no
// Program.
type Program struct {
	// HotWater selects the hot-water program. Zone is unused then.
	HotWater bool
	Zone     byte
	// MaximumPeriods is the largest number of periods in one day. Zero means
	// the controller stated none.
	MaximumPeriods byte
	// StatedAt is the receipt of MaximumPeriods.
	StatedAt time.Time
	// Days starts on Monday.
	Days        [7]ProgramDay
	EvaluatedAt time.Time
	ClockStart  time.Time
	FreshFor    time.Duration
	RetainFor   time.Duration
}

// ProgramDay is the last complete reading of one weekday. A day without a
// receipt was never read; a day with a receipt and no period has none.
type ProgramDay struct {
	ReceivedAt time.Time
	Periods    []ProgramPeriod
}

// ProgramPeriod is one native period. An end of 24:00 is the end of the day.
type ProgramPeriod struct {
	StartHour, StartMinute, EndHour, EndMinute byte
	// Temperature is in tenths of a degree Celsius, nil when the period
	// carries none.
	Temperature *uint16
}

// admitted reports whether the program can be published as a whole. A program
// with a day that was never read, or is no longer retained, is withheld so that
// the day does not look like a day without a period.
func (program Program) admitted() bool {
	if program.FreshFor <= 0 || program.FreshFor >= program.RetainFor || !program.retained(program.StatedAt) {
		return false
	}
	return !slices.ContainsFunc(program.Days[:], func(day ProgramDay) bool { return !program.retained(day.ReceivedAt) })
}

func (program Program) retained(received time.Time) bool {
	age := program.EvaluatedAt.Sub(received)
	return !received.IsZero() && !received.Before(program.ClockStart) && age >= 0 && age < program.RetainFor
}

func (program Program) name() string {
	if program.HotWater {
		return ProgramHotWater
	}
	return ProgramHeating
}

func (program Program) resource(index graphIndex) semreg.ResourceID {
	if program.HotWater {
		return index.hotWater
	}
	return index.zones[program.Zone]
}

// appendProgramBindings binds the hot-water resource when only its program
// observes it. A zone keeps the binding its own position read established.
func appendProgramBindings(batch *semreg.PublicationBatch, links *[]semreg.IdentityLink, index graphIndex, programs []Program) {
	for _, program := range programs {
		resource := program.resource(index)
		if !program.HotWater || resource == "" || !program.admitted() || programBound(batch, resource) {
			continue
		}
		appendPositionedBinding(batch, links, resource, index.rootEvidence, groupSlot(1, 0))
	}
}

func programBound(batch *semreg.PublicationBatch, resource semreg.ResourceID) bool {
	binding := semreg.NativeBindingID("binding." + string(resource))
	return slices.ContainsFunc(batch.BindingUpserts, func(row semreg.NativeBinding) bool { return row.BindingID == binding })
}

// stageProgramFacts stages the facts of every admitted program and withdraws
// the facts that no program carries any more.
func (p *Publisher) stageProgramFacts(batch *semreg.PublicationBatch, index graphIndex, programs []Program, links []semreg.IdentityLink, committedLinks map[semreg.NativeBindingID]semreg.ResourceID) map[semreg.CandidateID]publishedDHW {
	stage := programStage{publisher: p, batch: batch, current: make(map[semreg.CandidateID]publishedDHW)}
	for _, program := range programs {
		resource := program.resource(index)
		binding := semreg.NativeBindingID("binding." + string(resource))
		if resource == "" || !program.admitted() || !programBound(batch, resource) ||
			effectiveResource(binding, links, committedLinks) != resource {
			continue
		}
		stage.program, stage.resource, stage.binding = program, resource, binding
		stage.promotion = p.promotion(binding, resource, links, committedLinks)
		stage.facts()
	}
	for id := range p.programFacts {
		if _, ok := stage.current[id]; !ok {
			batch.FactWithdrawals = append(batch.FactWithdrawals, id)
		}
	}
	return stage.current
}

type programStage struct {
	publisher *Publisher
	batch     *semreg.PublicationBatch
	current   map[semreg.CandidateID]publishedDHW
	program   Program
	resource  semreg.ResourceID
	binding   semreg.NativeBindingID
	promotion semreg.Promotion
}

func (s *programStage) facts() {
	if maximum := s.program.MaximumPeriods; maximum > 0 {
		s.add("thermal.program.maximum_entries_per_day", "max_entries", nil,
			programQuantity(strconv.Itoa(int(maximum)), 0, "unit.one"), s.program.StatedAt,
			fmt.Sprintf("b555 a3 max_slots=%d", maximum))
	}
	for weekday, day := range s.program.Days {
		for slot, period := range day.Periods {
			s.period(weekday, slot, day.ReceivedAt, period)
		}
	}
}

func (s *programStage) period(weekday, slot int, received time.Time, period ProgramPeriod) {
	entry := weekday*programEntryDayStride + slot
	evidence := fmt.Sprintf("b555 a5 day=%d slot=%d %02d:%02d-%02d:%02d", weekday, slot,
		period.StartHour, period.StartMinute, period.EndHour, period.EndMinute)
	if period.Temperature != nil {
		evidence += fmt.Sprintf(" raw=%d", *period.Temperature)
	}
	add := func(id semreg.DefinitionID, field string, value *semreg.Value) {
		s.add(id, strconv.Itoa(entry)+"."+field, &entry, value, received, evidence)
	}
	add("thermal.program.entry_days", "days", &semreg.Value{Kind: semreg.ValueSymbols, Symbols: []semreg.Symbol{
		{Namespace: "thermal.program.entry_days", Token: programWeekdays[weekday], Known: true},
	}})
	add("thermal.program.entry_start", "start", programTime(period.StartHour, period.StartMinute))
	add("thermal.program.entry_end", "end", programTime(period.EndHour, period.EndMinute))
	// The thermal pack states no hot-water meaning for the heating setpoint of
	// a period, so the hot-water temperature stays in the native reply.
	if s.program.HotWater || period.Temperature == nil {
		return
	}
	if celsius, ok := canonicalDecimal(strconv.Itoa(int(*period.Temperature)), -1); ok {
		if kelvin, unit, ok := convertNative("celsius", celsius); ok {
			add("thermal.program.entry_heating_setpoint", "heating",
				&semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: kelvin, Unit: unit}})
		}
	}
}

func programTime(hour, minute byte) *semreg.Value {
	return programQuantity(strconv.Itoa(int(hour)*3600+int(minute)*60), 0, "unit.second")
}

func programQuantity(coefficient string, exponent int32, unit semreg.DefinitionID) *semreg.Value {
	number, ok := canonicalDecimal(coefficient, exponent)
	if !ok {
		return nil
	}
	return &semreg.Value{Kind: semreg.ValueQuantity, Quantity: &semreg.Quantity{Number: number, Unit: unit}}
}

// add stages one program fact. The timer replies are a hypothesis-level
// reading, so the fact stays a candidate.
func (s *programStage) add(id semreg.DefinitionID, path string, entry *int, value *semreg.Value, received time.Time, evidence string) {
	if value == nil {
		return
	}
	name, resource := s.program.name(), string(s.resource)
	definition := thermalDefinition(id)
	dimensions := []semreg.Dimension{{ID: "thermal.dimension.function", Value: semreg.Value{Kind: semreg.ValueText, Text: &resource}}}
	if entry != nil {
		dimensions = append(dimensions,
			semreg.Dimension{ID: "thermal.dimension.program_entry", Value: *programQuantity(strconv.Itoa(*entry), 0, "unit.one")},
			semreg.Dimension{ID: "thermal.dimension.time_program", Value: semreg.Value{Kind: semreg.ValueText, Text: &name}})
	}
	outcome := Outcome{
		Feed:     Feed{ID: name + "." + path},
		Key:      semreg.FactKey{PackID: definition.Pack.ID, PackVersion: definition.Pack.Version, FactID: id, Dimensions: dimensions},
		Value:    value,
		Grade:    "Hypothesis",
		Evidence: name + " " + evidence,
	}
	reading := DHWReading{
		Reading:    Reading{Instance: s.program.Zone},
		ReceivedAt: received, EvaluatedAt: s.program.EvaluatedAt, ClockStart: s.program.ClockStart,
		FreshFor: s.program.FreshFor, RetainFor: s.program.RetainFor,
	}
	candidate := readCandidate(s.batch, s.binding, outcome, reading, "ebusreg.program.")
	candidate.FreshnessPolicy.PolicyID = "ebusreg.freshness.program"
	candidate.Quality.Promotion = s.promotion
	stamp := publicationStamp(candidate, false)
	s.current[candidate.CandidateID] = stageReading(s.batch, &candidate, stamp, s.publisher.programFacts[candidate.CandidateID])
}
