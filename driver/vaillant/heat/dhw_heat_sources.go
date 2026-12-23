package heat

import (
	"fmt"
	"slices"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

const (
	dhwHeaterTypesField = "thermal.dhw.heater_types"
	dhwHeatDemandField  = "thermal.dhw.heat_demand"
	dhwHeaterBoiler     = "boiler"
	dhwHeaterHeatPump   = "heat_pump"
)

// DHWBoilerDemand is the hot-water demand one boiler answered. A boiler that
// answers it is a source of hot water.
type DHWBoilerDemand struct {
	DHWReading
	Demand bool
}

// dhwSources are the observations behind the state and heat-source facts of
// the hot-water circuit.
type dhwSources struct {
	// state holds controller readings; only the special-function state of the
	// hot-water circuit feeds a fact.
	state     []DHWReading
	boilers   []DHWBoilerDemand
	heatPumps []DHWReading
}

// statementDHWSources selects the observations of a statement. Without a
// controller and its hot-water circuit there are none.
func statementDHWSources(statement Statement) dhwSources {
	if !statement.ControllerPresent || !statement.HotWater {
		return dhwSources{}
	}
	sources := dhwSources{boilers: statement.DHWBoilerDemands, heatPumps: statement.DHWHeatPumps}
	for _, read := range statement.ControllerReadings {
		if slices.ContainsFunc(dhwStateFeeds(), func(feed Feed) bool { return feed.Matches(read.Reading) }) {
			sources.state = append(sources.state, read)
		}
	}
	return sources
}

func (sources dhwSources) empty() bool {
	return len(sources.state) == 0 && len(sources.boilers) == 0 && len(sources.heatPumps) == 0
}

func dhwStateFeeds() []Feed {
	var feeds []Feed
	for _, feed := range DhwFeeds() {
		if feed.ID == "dhw.boost_state" || feed.ID == "dhw.one_time_overrun" {
			feeds = append(feeds, feed)
		}
	}
	return feeds
}

// stageDHWSources stages the boost, overrun, heater-type and demand facts of
// the hot-water resource into current, so that a fact without an observation
// is withdrawn with the other hot-water facts.
func (p *Publisher) stageDHWSources(batch *semreg.PublicationBatch, current map[semreg.CandidateID]publishedDHW, binding semreg.NativeBindingID, resource semreg.ResourceID, sources dhwSources, promotion semreg.Promotion) {
	if binding == "" {
		return
	}
	stage := func(candidate semreg.FactCandidate) {
		candidate.Quality.Promotion = promotion
		stamp := publicationStamp(candidate, false)
		current[candidate.CandidateID] = stageReading(batch, &candidate, stamp, p.dhw[candidate.CandidateID])
	}
	for _, feed := range dhwStateFeeds() {
		reading, ok := matchDHW(feed, sources.state)
		if !ok {
			continue
		}
		reading.Resource = string(resource)
		outcome := Apply(feed, reading.Reading)
		if outcome.Status != StatusFed || outcome.Value == nil {
			continue
		}
		stage(readCandidate(batch, binding, outcome, reading, "ebusreg.controller."))
	}

	var heaters, demands []heatSource
	for _, boiler := range sources.boilers {
		if !usableSource(boiler.DHWReading) {
			continue
		}
		heaters = append(heaters, heatSource{token: dhwHeaterBoiler, reading: boiler.DHWReading})
		demand := heatSource{reading: boiler.DHWReading}
		if boiler.Demand {
			demand.token = dhwHeaterBoiler
		}
		demands = append(demands, demand)
	}
	for _, pump := range sources.heatPumps {
		if usableSource(pump) {
			heaters = append(heaters, heatSource{token: dhwHeaterHeatPump, reading: pump})
		}
	}
	if candidate, ok := heatSourceCandidate(batch, binding, resource, dhwHeaterTypesField, "dhw.heater_types", heaters); ok {
		stage(candidate)
	}
	// An empty set says that the boiler was read and asks for no heat.
	if candidate, ok := heatSourceCandidate(batch, binding, resource, dhwHeatDemandField, "dhw.heat_demand", demands); ok {
		stage(candidate)
	}
}

// heatSource is one observation behind a set of heat sources. An empty token
// adds no member.
type heatSource struct {
	token   string
	reading DHWReading
}

func usableSource(read DHWReading) bool {
	age := read.EvaluatedAt.Sub(read.ReceivedAt)
	return read.Present && !read.ReceivedAt.Before(read.ClockStart) &&
		read.FreshFor > 0 && read.FreshFor < read.RetainFor && age >= 0 && age < read.RetainFor
}

// heatSourceCandidate builds one set-valued fact. It is as fresh as its oldest
// observation, and its evidence covers every observation and the members.
func heatSourceCandidate(batch *semreg.PublicationBatch, binding semreg.NativeBindingID, resource semreg.ResourceID, field semreg.DefinitionID, id string, sources []heatSource) (semreg.FactCandidate, bool) {
	if len(sources) == 0 {
		return semreg.FactCandidate{}, false
	}
	ordered := slices.Clone(sources)
	slices.SortStableFunc(ordered, func(a, b heatSource) int {
		if order := a.reading.ReceivedAt.Compare(b.reading.ReceivedAt); order != 0 {
			return order
		}
		return strings.Compare(a.token, b.token)
	})
	var tokens, replies []string
	for _, source := range ordered {
		if source.token != "" {
			tokens = append(tokens, source.token)
		}
		replies = append(replies, fmt.Sprintf("%04x %x", source.reading.Register, source.reading.Reply))
	}
	slices.Sort(tokens)
	tokens = slices.Compact(tokens)
	symbols := []semreg.Symbol{}
	for _, token := range tokens {
		symbols = append(symbols, semreg.Symbol{Namespace: field, Token: token, Known: true})
	}
	feed := Feed{ID: id, Subject: "dhw", Element: string(field), Grade: "Hypothesis"}
	value := &semreg.Value{Kind: semreg.ValueSymbols, Symbols: symbols}
	key := factKey(feed, string(resource))
	if thermal.New().ValidateFact(key, value) != nil {
		return semreg.FactCandidate{}, false
	}
	oldest := ordered[0].reading
	for _, source := range ordered[1:] {
		oldest.FreshFor = min(oldest.FreshFor, source.reading.FreshFor)
	}
	outcome := Outcome{Feed: feed, Status: StatusFed, Key: key, Value: value, Grade: feed.Grade,
		Evidence: fmt.Sprintf("%s %v %v", id, tokens, replies)}
	return readCandidate(batch, binding, outcome, oldest, "ebusreg.dhw_source."), true
}
