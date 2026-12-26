package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestVaillantEnergyCataloguesFillEveryDirection(t *testing.T) {
	if len(b524EnergyQueries) != 12 {
		t.Fatalf("len(b524EnergyQueries) = %d; want 12", len(b524EnergyQueries))
	}
	receipt := time.Date(2024, time.March, 15, 8, 0, 0, 123456789, time.UTC).UTC().Format(time.RFC3339Nano)
	noon := energyTestReference{}.Instant().UTC().Format(time.RFC3339Nano)

	t.Run("same date", func(t *testing.T) {
		bus := &energyCatalogueBus{}
		poller, provider := prepareEnergyPoller(bus)
		calendar := &energyTestCalendar{day: 15, generation: 1}
		session := &energyCatalogueSession{calendar: calendar}
		view, err := readEnergyCatalogues(poller, context.Background(), session)
		if err != nil {
			t.Fatalf("fill energy catalogues: %v", err)
		}
		assertEnergyReads(t, bus.reads)
		assertAcceptedEnergy(t, view, energyTestReference{}, receipt, noon)
		assertEnergyProjection(t, provider.EnergyTotals())
		assertEnergyProjection(t, &view)
		published := provider.EnergyTotals()
		if published == nil || !reflect.DeepEqual(published.RegisterDirections, view.RegisterDirections) || !reflect.DeepEqual(published.CatalogueDirections, view.CatalogueDirections) || !reflect.DeepEqual(published.ResidualFields, view.ResidualFields) || !reflect.DeepEqual(published.CandidateFields, view.CandidateFields) {
			t.Fatalf("published energy view = %+v; want the fill view's directions, residuals and candidates", published)
		}
		assertEnergyCatalogue(t, view)
		mapped := output.MCPEnergyTotalsFromGraphQL(&view)
		if mapped == nil || len(mapped.RegisterDirections) != len(view.RegisterDirections) || mapped.RegisterDirections[0].ObservedAt != receipt || len(mapped.CatalogueDirections) != len(view.CatalogueDirections) || len(mapped.CandidateFields) != len(view.CandidateFields) || len(mapped.ResidualFields) != len(view.ResidualFields) {
			t.Fatalf("mcp energy = %+v; want the same directions, residuals and candidates", mapped)
		}
		reads := len(bus.reads)
		again, err := readEnergyCatalogues(poller, context.Background(), session)
		if err != nil {
			t.Fatalf("second read: %v", err)
		}
		// This poller has no identity to retain a reply under: the lifetime totals
		// come from the read cache and the eight monthly registers are read again.
		if len(bus.reads)-reads != 8 {
			t.Fatalf("second read sent %d frames, want the 8 monthly registers", len(bus.reads)-reads)
		}
		if again.RegisterDirections[4].ValueKWh == nil || *again.RegisterDirections[4].ValueKWh != 55 {
			t.Fatalf("second monthly = %+v; the value must stay", again.RegisterDirections[4])
		}
	})

	t.Run("civil day", func(t *testing.T) {
		bus := &energyCatalogueBus{}
		poller, provider := prepareEnergyPoller(bus)
		calendar := &energyTestCalendar{day: 15, generation: 1}
		bus.advance = func() { calendar.day++ }
		view, err := readEnergyCatalogues(poller, context.Background(), &energyCatalogueSession{calendar: calendar})
		if err != nil {
			t.Fatalf("fill energy catalogues: %v", err)
		}
		assertEnergyReads(t, bus.reads)
		if calendar.begins != 1 || calendar.day == 15 {
			t.Fatalf("begins=%d day=%d; the guard must see the moved civil day", calendar.begins, calendar.day)
		}
		assertDatedEnergyRejected(t, view, provider, receipt)
	})

	t.Run("generation", func(t *testing.T) {
		bus := &energyCatalogueBus{}
		poller, provider := prepareEnergyPoller(bus)
		calendar := &energyTestCalendar{day: 15, generation: 1}
		bus.advance = func() { calendar.generation++ }
		view, err := readEnergyCatalogues(poller, context.Background(), &energyCatalogueSession{calendar: calendar})
		if err != nil {
			t.Fatalf("fill energy catalogues: %v", err)
		}
		assertEnergyReads(t, bus.reads)
		if calendar.generation == 1 {
			t.Fatalf("generation stayed 1; the guard was not given a new generation")
		}
		assertDatedEnergyRejected(t, view, provider, receipt)
	})

	t.Run("other calendar", func(t *testing.T) {
		bus := &energyCatalogueBus{}
		poller, provider := prepareEnergyPoller(bus)
		first := &energyTestCalendar{day: 15, generation: 1}
		second := &energyTestCalendar{day: 15, generation: 1}
		view, err := readEnergyCatalogues(poller, context.Background(), &energyCatalogueSession{calendar: first, later: second})
		if err != nil {
			t.Fatalf("fill energy catalogues: %v", err)
		}
		assertEnergyReads(t, bus.reads)
		if first.begins != 1 || second.begins != 0 {
			t.Fatalf("begins first=%d second=%d; one acquisition must stay on the first calendar", first.begins, second.begins)
		}
		assertDatedEnergyRejected(t, view, provider, receipt)
	})

	t.Run("no session", func(t *testing.T) {
		bus := &energyCatalogueBus{}
		poller, provider := prepareEnergyPoller(bus)
		view, err := readEnergyCatalogues(poller, context.Background(), nil)
		if err != nil {
			t.Fatalf("fill energy catalogues: %v", err)
		}
		assertEnergyReads(t, bus.reads)
		assertDatedEnergyRejected(t, view, provider, receipt)
	})
}

func TestVaillantEnergyCataloguesScheduledFillUsesInstallationSession(t *testing.T) {
	bus := &energyCatalogueBus{}
	poller, provider := prepareEnergyPoller(bus)
	calendar := &energyTestCalendar{day: 15, generation: 1}
	session := &energyCatalogueSession{calendar: calendar}
	ctx := ContextWithInstallationSession(context.Background(), session)
	stamp := time.Date(2024, time.March, 15, 8, 0, 0, 123456789, time.UTC)
	poller.nowFn = func() time.Time { return stamp }
	fire, stop := startCatalogueSchedule(t, poller, ctx)
	defer stop()

	fire()
	if calendar.begins != 1 {
		t.Fatalf("begins = %d; the scheduled fill must take one calendar acquisition", calendar.begins)
	}
	receipt := stamp.UTC().Format(time.RFC3339Nano)
	view := provider.EnergyTotals()
	monthly := energyDirectionNamed(view, energyRegisterName(energyFuelSumHcThisMonth))
	if monthly.ValueKWh == nil || *monthly.ValueKWh != 55 || monthly.ObservedAt != receipt || monthly.ScopeYear != 2024 || monthly.ScopeMonth != int(time.March) {
		t.Fatalf("scheduled monthly = %+v; want 55 at %s in March 2024", monthly, receipt)
	}
	if countEnergyReads(bus.reads, energyFuelSumHcThisMonth) != 1 {
		t.Fatalf("this-month reads = %d; want one acquisition", countEnergyReads(bus.reads, energyFuelSumHcThisMonth))
	}

	later := stamp.Add(time.Hour)
	poller.nowFn = func() time.Time { return later }
	bus.replace = map[uint16]uint32{energyFuelSumHcThisMonth: 56}
	bus.advance = func() { calendar.day++ }
	bus.advanced = false
	fire()
	if calendar.begins != 2 {
		t.Fatalf("begins = %d; the next scheduled fill must acquire the calendar again", calendar.begins)
	}
	laterReceipt := later.UTC().Format(time.RFC3339Nano)
	fresh := make([]byte, 4)
	binary.LittleEndian.PutUint32(fresh, 56)
	view = provider.EnergyTotals()
	monthly = energyDirectionNamed(view, energyRegisterName(energyFuelSumHcThisMonth))
	if monthly.ValueKWh != nil || monthly.ObservedAt != laterReceipt || !bytes.Equal(monthly.Raw, fresh) {
		t.Fatalf("second monthly = %+v; a moved civil day must reject the new reply %x at %s", monthly, fresh, laterReceipt)
	}
	lifetime := energyDirectionNamed(view, energyRegisterName(energyFuelSumHc))
	if lifetime.ValueKWh == nil || lifetime.ObservedAt != laterReceipt {
		t.Fatalf("second lifetime = %+v; want a new receipt %s", lifetime, laterReceipt)
	}
	if countEnergyReads(bus.reads, energyFuelSumHcThisMonth) != 2 {
		t.Fatalf("this-month reads = %d; the scheduled fill kept the first reply", countEnergyReads(bus.reads, energyFuelSumHcThisMonth))
	}

	begins := calendar.begins
	otherBus := &energyCatalogueBus{}
	other, otherProvider := prepareEnergyPoller(otherBus)
	other.refreshPublishedCatalogues(context.Background())
	if calendar.begins != begins {
		t.Fatalf("begins = %d; another owner used this installation calendar", calendar.begins)
	}
	otherMonthly := energyDirectionNamed(otherProvider.EnergyTotals(), energyRegisterName(energyFuelSumHcThisMonth))
	if otherMonthly.ValueKWh != nil {
		t.Fatalf("other monthly = %+v; a missing session must not accept a dated reply", otherMonthly)
	}
}

func startCatalogueSchedule(t *testing.T, poller *vaillantSemanticPoller, ctx context.Context) (fire func(), stop func()) {
	t.Helper()
	ticks := make(chan time.Time)
	ready := make(chan struct{})
	stopped := make(chan struct{})
	done := make(chan struct{}, 1)
	schedule := &semanticPollSchedule{
		tasks:  newSemanticTaskScheduler(),
		pollMu: &poller.pollMu,
		newTicker: func(time.Duration) *semanticPollTicker {
			close(ready)
			return &semanticPollTicker{C: ticks, stop: func() { close(stopped) }}
		},
		recurring: []semanticPollTask{{
			key:      semanticTaskRefreshCatalogues,
			interval: time.Second,
			refresh: func(ctx context.Context) {
				poller.refreshPublishedCatalogues(ctx)
				done <- struct{}{}
			},
		}},
	}
	runCtx, cancel := context.WithCancel(ctx)
	schedule.Start(runCtx)
	scheduleWait(t, ready)
	return func() {
			t.Helper()
			ticks <- time.Time{}
			scheduleWait(t, done)
		}, func() {
			cancel()
			scheduleWait(t, stopped)
		}
}

func TestVaillantEnergyCataloguesRejectsMutatedIdentityAxis(t *testing.T) {
	statistics, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil || len(statistics) == 0 {
		t.Fatalf("statistics directions: %v", err)
	}
	statisticsKey := statistics[0].B516StatisticsDirectionKey
	for _, entry := range statistics {
		if entry.B516StatisticsDirectionKey.B516StatisticsDirectionSelector != nil {
			statisticsKey = entry.B516StatisticsDirectionKey
			break
		}
	}
	if _, found, err := catalogvaillant.B516StatisticsDirectionLookup(statisticsKey); err != nil || !found {
		t.Fatalf("unmutated statistics lookup found=%v err=%v", found, err)
	}
	statisticsMutations := []struct {
		field  string
		mutate func(*catalogvaillant.B516StatisticsDirectionKey)
	}{
		{"family", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			key.B516StatisticsDirectionFamily = "absent-family"
		}},
		{"variant", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			key.B516StatisticsDirectionVariant = "absent-variant"
		}},
		{"operation", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			value := uint8(255)
			key.B516StatisticsDirectionOperation = &value
		}},
		{"direction", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			key.B516StatisticsDirection = "sideways"
		}},
		{"selector", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			value := uint8(1)
			key.B516StatisticsDirectionSelector = &value
		}},
		{"field", func(key *catalogvaillant.B516StatisticsDirectionKey) {
			key.B516StatisticsDirectionField = "absent-field"
		}},
	}
	for _, mutation := range statisticsMutations {
		key := cloneStatisticsKey(statisticsKey)
		mutation.mutate(&key)
		if _, found, err := catalogvaillant.B516StatisticsDirectionLookup(key); err != nil || found {
			t.Fatalf("%s mutation still matched; dropping %s from equality would keep the original row", mutation.field, mutation.field)
		}
	}

	candidates, err := catalogvaillant.B507EnergyCandidateEntries()
	if err != nil || len(candidates) == 0 {
		t.Fatalf("energy candidates: %v", err)
	}
	candidateKey := candidates[0].B507EnergyCandidateKey
	if _, found, err := catalogvaillant.B507EnergyCandidateLookup(candidateKey); err != nil || !found {
		t.Fatalf("unmutated candidate lookup found=%v err=%v", found, err)
	}
	sideways := "sideways"
	role := "absent-role"
	candidateMutations := []struct {
		field  string
		mutate func(*catalogvaillant.B507EnergyCandidateKey)
	}{
		{"family", func(key *catalogvaillant.B507EnergyCandidateKey) {
			key.B507EnergyCandidateFamily = "absent-family"
		}},
		{"variant", func(key *catalogvaillant.B507EnergyCandidateKey) {
			key.B507EnergyCandidateVariant = "absent-variant"
		}},
		{"primary", func(key *catalogvaillant.B507EnergyCandidateKey) { key.B507EnergyCandidatePrimary = 1 }},
		{"secondary", func(key *catalogvaillant.B507EnergyCandidateKey) {
			value := uint8(255)
			key.B507EnergyCandidateSecondary = &value
		}},
		{"operation", func(key *catalogvaillant.B507EnergyCandidateKey) {
			value := uint8(255)
			key.B507EnergyCandidateOperation = &value
		}},
		{"direction", func(key *catalogvaillant.B507EnergyCandidateKey) {
			key.B507EnergyCandidateDirection = &sideways
		}},
		{"field", func(key *catalogvaillant.B507EnergyCandidateKey) {
			key.B507EnergyCandidateField = "absent-field"
		}},
		{"group", func(key *catalogvaillant.B507EnergyCandidateKey) {
			value := uint8(255)
			key.B507EnergyCandidateGroup = &value
		}},
		{"requested_instance", func(key *catalogvaillant.B507EnergyCandidateKey) {
			value := uint8(255)
			key.B507EnergyCandidateRequestedInstance = &value
		}},
		{"register", func(key *catalogvaillant.B507EnergyCandidateKey) {
			value := uint16(65535)
			key.B507EnergyCandidateRegister = &value
		}},
		{"command_role", func(key *catalogvaillant.B507EnergyCandidateKey) {
			key.B507EnergyCandidateCommandRole = &role
		}},
	}
	for _, mutation := range candidateMutations {
		key := cloneCandidateKey(candidateKey)
		mutation.mutate(&key)
		if _, found, err := catalogvaillant.B507EnergyCandidateLookup(key); err != nil || found {
			t.Fatalf("%s mutation still matched; dropping %s from equality would keep the original row", mutation.field, mutation.field)
		}
	}
}

func prepareEnergyPoller(bus *energyCatalogueBus) (*vaillantSemanticPoller, *retainedSemanticState) {
	poller, provider := newCataloguePoller(bus.send)
	instant := energyTestReference{}.Instant()
	provider.SetEnergyClock(func() time.Time { return instant })
	return poller, provider
}

func assertEnergyReads(t *testing.T, reads []uint16) {
	t.Helper()
	if len(reads) != len(b524EnergyQueries) {
		t.Fatalf("reads = %d; want one read for each catalogued register and no candidate read", len(reads))
	}
	seen := map[uint16]int{}
	for _, addr := range reads {
		if _, ok := energyCatalogueValue(addr); !ok {
			t.Fatalf("read 0x%04x; a candidate or residual must not invent an address", addr)
		}
		seen[addr]++
	}
	for _, query := range b524EnergyQueries {
		if seen[query.addr] != 1 {
			t.Fatalf("register 0x%04x reads = %d; want one", query.addr, seen[query.addr])
		}
	}
}

func assertAcceptedEnergy(t *testing.T, view output.EnergyTotals, ref energyTestReference, receipt, noon string) {
	t.Helper()
	if len(view.RegisterDirections) != len(b524EnergyQueries) {
		t.Fatalf("register directions = %d; want %d", len(view.RegisterDirections), len(b524EnergyQueries))
	}
	for i, query := range b524EnergyQueries {
		item := view.RegisterDirections[i]
		value, _ := energyCatalogueValue(query.addr)
		raw := make([]byte, 4)
		binary.LittleEndian.PutUint32(raw, value)
		wantYear, wantMonth := ref.Year(), 0
		switch query.yearKind {
		case "previous":
			month := ref.PreviousMonth()
			wantYear, wantMonth = month.Year, int(month.Month)
		case "current":
			month := ref.Month()
			wantYear, wantMonth = month.Year, int(month.Month)
		}
		if item.Name != energyRegisterName(query.addr) || item.Period != query.period || item.Source != query.channel || item.Usage != query.usage || item.Level != "Unknown" || item.Freshness == "Unknown" || item.Freshness == "" || item.ScopeYear != wantYear || item.ScopeMonth != wantMonth || item.ValueKWh == nil || *item.ValueKWh != float64(value) || !bytes.Equal(item.Raw, raw) || item.ObservedAt != receipt || item.ObservedAt == noon {
			t.Fatalf("direction %d = %+v; want %s %s %s %g scoped %d-%d at the wire receipt %s", i, item, query.period, query.channel, query.usage, float64(value), wantYear, wantMonth, receipt)
		}
	}
}

func assertEnergyProjection(t *testing.T, totals *output.EnergyTotals) {
	t.Helper()
	if totals == nil {
		t.Fatalf("energy totals are nil")
	}
	checks := []struct {
		name    string
		yearly  []float64
		monthly []float64
		year    float64
		prev    float64
		cur     float64
	}{
		{"gas climate", totals.Gas.Climate.Yearly, totals.Gas.Climate.Monthly, 11, 99, 55},
		{"gas hot water", totals.Gas.DHW.Yearly, totals.Gas.DHW.Monthly, 22, 111, 66},
		{"electricity climate", totals.Electric.Climate.Yearly, totals.Electric.Climate.Monthly, 33, 122, 77},
		{"electricity hot water", totals.Electric.DHW.Yearly, totals.Electric.DHW.Monthly, 44, 133, 88},
	}
	for _, check := range checks {
		if len(check.yearly) != 2 || check.yearly[0] != 0 || check.yearly[1] != check.year || len(check.monthly) != 2 || check.monthly[0] != check.prev || check.monthly[1] != check.cur {
			t.Fatalf("%s yearly %v monthly %v; want lifetime %g in the current year and previous/current %g/%g", check.name, check.yearly, check.monthly, check.year, check.prev, check.cur)
		}
	}
}

func assertEnergyCatalogue(t *testing.T, view output.EnergyTotals) {
	t.Helper()
	statistics, err := catalogvaillant.B516StatisticsDirectionEntries()
	if err != nil {
		t.Fatalf("statistics directions: %v", err)
	}
	rawTypes, err := catalogvaillant.B516DirectionalTypeEntries()
	if err != nil {
		t.Fatalf("directional types: %v", err)
	}
	var types []json.RawMessage
	if err := json.Unmarshal(rawTypes, &types); err != nil {
		t.Fatalf("directional types: %v", err)
	}
	// Two lifetime yields and four periods of three sources in two usages are acquired.
	const acquired = 2 + 4*3*2
	if len(view.CatalogueDirections) != len(statistics)+len(types)+acquired {
		t.Fatalf("catalogue directions = %d; want %d statistics, %d directional types and %d acquired", len(view.CatalogueDirections), len(statistics), len(types), acquired)
	}
	unresolved := 0
	for _, item := range view.CatalogueDirections {
		if item.ValueKWh != nil || len(item.Raw) != 0 {
			t.Fatalf("catalogue direction %s copied a register value %v raw %x", item.Name, item.ValueKWh, item.Raw)
		}
		if item.Label == "unresolved" {
			unresolved++
		} else if item.Label != "" {
			t.Fatalf("catalogue label %q; an unknown enum stays unresolved", item.Label)
		}
	}
	if unresolved != len(types) {
		t.Fatalf("unresolved catalogue labels = %d; want one per directional type", unresolved)
	}
	for _, item := range view.ResidualFields {
		if len(item.Raw) != 0 {
			t.Fatalf("residual %s raw %x; a catalogue entry has no reply", item.Field, item.Raw)
		}
	}
	candidates, err := catalogvaillant.B507EnergyCandidateEntries()
	if err != nil {
		t.Fatalf("energy candidates: %v", err)
	}
	if len(view.CandidateFields) != len(candidates) {
		t.Fatalf("candidates = %d; want %d", len(view.CandidateFields), len(candidates))
	}
	for _, item := range view.CandidateFields {
		if item.Register != nil || item.Note != "register absent" {
			t.Fatalf("candidate %s register %v note %q; dropping the absent register would still publish an address", item.Field, item.Register, item.Note)
		}
	}
}

func assertDatedEnergyRejected(t *testing.T, view output.EnergyTotals, provider *retainedSemanticState, receipt string) {
	t.Helper()
	if len(view.RegisterDirections) != len(b524EnergyQueries) {
		t.Fatalf("directions = %d; want %d", len(view.RegisterDirections), len(b524EnergyQueries))
	}
	for i, query := range b524EnergyQueries {
		item := view.RegisterDirections[i]
		if query.period == "month" {
			if item.ValueKWh != nil || item.ObservedAt != receipt || len(item.Raw) != 4 {
				t.Fatalf("%s = %+v; a rejected dated reply keeps its wire receipt and raw bytes", item.Name, item)
			}
			continue
		}
		value, _ := energyCatalogueValue(query.addr)
		if item.ValueKWh == nil || *item.ValueKWh != float64(value) || item.ObservedAt != receipt {
			t.Fatalf("lifetime %s = %+v; want %d at %s", item.Name, item, value, receipt)
		}
	}
	published := provider.EnergyTotals()
	if published == nil || len(published.Gas.Climate.Yearly) < 2 || published.Gas.Climate.Yearly[1] != 11 {
		t.Fatalf("lifetime projection = %+v; want 11", published)
	}
	if len(published.Gas.Climate.Monthly) >= 2 && (published.Gas.Climate.Monthly[0] != 0 || published.Gas.Climate.Monthly[1] != 0) {
		t.Fatalf("monthly projection = %v; the guard must leave it empty", published.Gas.Climate.Monthly)
	}
}

func energyDirectionNamed(view *output.EnergyTotals, name string) output.EnergyDirection {
	if view == nil {
		return output.EnergyDirection{}
	}
	for _, item := range view.RegisterDirections {
		if item.Name == name {
			return item
		}
	}
	return output.EnergyDirection{}
}

func countEnergyReads(reads []uint16, addr uint16) int {
	count := 0
	for _, item := range reads {
		if item == addr {
			count++
		}
	}
	return count
}

func energyCatalogueValue(addr uint16) (uint32, bool) {
	switch addr {
	case energyFuelSumHc:
		return 11, true
	case energyFuelSumHwc:
		return 22, true
	case energyElectricitySumHc:
		return 33, true
	case energyElectricitySumHwc:
		return 44, true
	case energyFuelSumHcThisMonth:
		return 55, true
	case energyFuelSumHwcThisMonth:
		return 66, true
	case energyElectricitySumHcThisMonth:
		return 77, true
	case energyElectricitySumHwcThisMonth:
		return 88, true
	case energyFuelSumHcLastMonth:
		return 99, true
	case energyFuelSumHwcLastMonth:
		return 111, true
	case energyElectricitySumHcLastMonth:
		return 122, true
	case energyElectricitySumHwcLastMonth:
		return 133, true
	default:
		return 0, false
	}
}

type energyCatalogueBus struct {
	reads    []uint16
	advance  func()
	advanced bool
	replace  map[uint16]uint32
}

func (bus *energyCatalogueBus) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	if len(frame.Data) != 6 {
		return &protocol.Frame{Data: []byte{0x00}}, nil
	}
	addr := uint16(frame.Data[4]) | uint16(frame.Data[5])<<8
	bus.reads = append(bus.reads, addr)
	if addr == energyFuelSumHcThisMonth && bus.advance != nil && !bus.advanced {
		bus.advanced = true
		bus.advance()
	}
	value, ok := energyCatalogueValue(addr)
	if replaced, found := bus.replace[addr]; found {
		value, ok = replaced, true
	}
	if !ok {
		return &protocol.Frame{Data: []byte{0x00}}, nil
	}
	raw := []byte{byte(value), byte(value >> 8), byte(value >> 16), byte(value >> 24)}
	return testB524ResponseForSelectorPayload(frame.Data, raw...), nil
}

func cloneStatisticsKey(key catalogvaillant.B516StatisticsDirectionKey) catalogvaillant.B516StatisticsDirectionKey {
	if key.B516StatisticsDirectionOperation != nil {
		value := *key.B516StatisticsDirectionOperation
		key.B516StatisticsDirectionOperation = &value
	}
	if key.B516StatisticsDirectionSelector != nil {
		value := *key.B516StatisticsDirectionSelector
		key.B516StatisticsDirectionSelector = &value
	}
	return key
}

func cloneCandidateKey(key catalogvaillant.B507EnergyCandidateKey) catalogvaillant.B507EnergyCandidateKey {
	if key.B507EnergyCandidateSecondary != nil {
		value := *key.B507EnergyCandidateSecondary
		key.B507EnergyCandidateSecondary = &value
	}
	if key.B507EnergyCandidateOperation != nil {
		value := *key.B507EnergyCandidateOperation
		key.B507EnergyCandidateOperation = &value
	}
	if key.B507EnergyCandidateDirection != nil {
		value := *key.B507EnergyCandidateDirection
		key.B507EnergyCandidateDirection = &value
	}
	if key.B507EnergyCandidateGroup != nil {
		value := *key.B507EnergyCandidateGroup
		key.B507EnergyCandidateGroup = &value
	}
	if key.B507EnergyCandidateRequestedInstance != nil {
		value := *key.B507EnergyCandidateRequestedInstance
		key.B507EnergyCandidateRequestedInstance = &value
	}
	if key.B507EnergyCandidateRegister != nil {
		value := *key.B507EnergyCandidateRegister
		key.B507EnergyCandidateRegister = &value
	}
	if key.B507EnergyCandidateCommandRole != nil {
		value := *key.B507EnergyCandidateCommandRole
		key.B507EnergyCandidateCommandRole = &value
	}
	return key
}

func TestVaillantEnergyCataloguesConsumeRetainedYield(t *testing.T) {
	bus := &energyCatalogueBus{}
	poller, provider := prepareEnergyPoller(bus)
	poller.reg = registry.NewDeviceRegistry(nil)
	poller.reg.Register(registry.DeviceInfo{Address: poller.controller, Manufacturer: "Vaillant", DeviceID: "controller-700"})
	passive := newVaillantSemanticAcquisition(
		observeFirstStateShadowRuntimeConfig(engine.ObserveFirstExternalWritePolicyRecordOnly), Substrate{}, nil,
	)
	poller.shadow = passive.shadow

	session := &energyCatalogueSession{calendar: &energyTestCalendar{day: 15, generation: 1}}
	baselinePoller, baselineProvider := prepareEnergyPoller(&energyCatalogueBus{})
	baseline, err := readEnergyCatalogues(baselinePoller, context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, reply := range []struct {
		register uint16
		data     []byte
	}{
		{0x003d, []byte{42, 0, 0, 0}},
		{0x003e, []byte{7}},
	} {
		key := engine.NewB524WatchKey(poller.controller, 2, 0, 0, reply.register)
		passive.handleAdjudicatedPassiveEvent(engine.AdjudicatedPassiveEvent{
			Event: engine.PassiveClassifiedEvent{
				HasRequest: true, HasResponse: true,
				Request: protocol.Frame{
					Target: poller.controller, Primary: 0xb5, Secondary: 0x24,
					Data: buildB524ReadSelector(2, 0, 0, reply.register),
				},
				Response: protocol.Frame{
					Data: append([]byte{2, 0, 0, byte(reply.register), 0}, reply.data...),
				},
			},
			Fingerprint: engine.PassiveTransactionFingerprint{
				SharedWatchKey: key, ObservedAt: now, ResponseClass: engine.DedupResponseValueBearing,
				FamilyPolicy: engine.ObserveFirstFamilyPolicy{
					RequestIntent:     engine.ObserveFirstRequestIntentRead,
					ResponseClass:     engine.DedupResponseValueBearing,
					DirectApplyPolicy: engine.ObserveFirstDirectApplyPolicyStateDefault,
				},
			},
			Disposition: engine.DedupDispositionUnmatchedThirdParty,
		})
		if got := poller.shadow.Lookup(key, -1); !got.Eligible || !bytes.Equal(got.Entry.Value, reply.data) {
			t.Fatalf("retained %#04x = %+v", reply.register, got)
		}
	}

	view, err := readEnergyCatalogues(poller, context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	assertEnergyReads(t, bus.reads)
	assertEnergyProjection(t, provider.EnergyTotals())
	for _, pair := range [][2]*output.EnergyTotals{{&view, &baseline}, {provider.EnergyTotals(), baselineProvider.EnergyTotals()}} {
		totals, baseline := pair[0], pair[1]
		if !reflect.DeepEqual(totals.RegisterDirections, baseline.RegisterDirections) ||
			!reflect.DeepEqual(totals.Gas, baseline.Gas) ||
			!reflect.DeepEqual(totals.Electric, baseline.Electric) ||
			!reflect.DeepEqual(totals.Solar, baseline.Solar) {
			t.Fatalf("retained yields changed the existing energy projection: %+v", totals)
		}
		solar := catalogueDirectionNamed(totals.CatalogueDirections, "solar_yield_total")
		if solar.ValueKWh == nil || *solar.ValueKWh != 42 || solar.Period != "all" || solar.Source != "solar" ||
			solar.Usage != "yield" || solar.Freshness == "" || solar.ObservedAt != now.UTC().Format(time.RFC3339Nano) ||
			!bytes.Equal(solar.Raw, []byte{42, 0, 0, 0}) {
			t.Fatalf("retained solar yield = %+v", solar)
		}
		environment := catalogueDirectionNamed(totals.CatalogueDirections, "environmental_yield_total")
		if environment.ValueKWh != nil || !bytes.Equal(environment.Raw, []byte{7}) {
			t.Fatalf("retained environmental yield = %+v", environment)
		}
	}
	poller.reg.Register(registry.DeviceInfo{
		Address: poller.controller, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-replacement",
	})
	assertUnreadYield := func(t *testing.T, totals *output.EnergyTotals) {
		t.Helper()
		for _, name := range []string{"solar_yield_total", "environmental_yield_total"} {
			item := catalogueDirectionNamed(totals.CatalogueDirections, name)
			if item.Freshness != "Unknown" || item.ValueKWh != nil || len(item.Raw) != 0 || item.ObservedAt != "" {
				t.Errorf("replacement's %s = %+v, want the catalogue direction without the earlier reply", name, item)
			}
		}
	}
	t.Run("query before refresh", func(t *testing.T) {
		assertUnreadYield(t, provider.EnergyTotals())
	})
	replacement, err := readEnergyCatalogues(poller, context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	assertUnreadYield(t, &replacement)
}

func catalogueDirectionNamed(directions []output.EnergyDirection, name string) output.EnergyDirection {
	for _, item := range directions {
		if item.Name == name {
			return item
		}
	}
	return output.EnergyDirection{}
}

// QQ06ROW {"id":"b516-op10-matched","signature":{"family":"ebus","inverse":"none","selector_fields":["command","operation","direction","request_usage"]}}
// QQ06ROW {"id":"b516-op10-selector-mismatch","signature":{"family":"ebus","inverse":"none","selector_fields":["command","operation","direction","request_usage"]}}
func TestVaillantEnergyCataloguesReadsB516Directions(t *testing.T) {
	bus := &energyCatalogueBus{}
	p, _ := prepareEnergyPoller(bus)
	p.reg = newTestRegistry(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "BASV2"})
	p.controller, p.source = 0x15, 0x31
	now := time.Date(2024, time.March, 15, 8, 0, 0, 0, time.UTC)
	p.nowFn = func() time.Time { return now }
	b524 := p.sendFrameFn
	exchanges := make(map[[3]byte]energyStatisticsExchange)
	p.sendFrameFn = func(ctx context.Context, frame protocol.Frame) (*protocol.Frame, error) {
		if frame.Secondary == 0x24 {
			return b524(ctx, frame)
		}
		data := frame.Data
		if frame.Primary != 0xb5 || frame.Secondary != 0x16 || frame.Target != 0x15 || frame.Source != 0x31 ||
			len(data) != 8 || data[0] != 0x10 || data[1] > 3 || data[2] != 0xff || data[3] != 0xff ||
			data[4] != 1 && data[4] != 3 && data[4] != 4 || data[5] != 3 && data[5] != 4 {
			t.Fatalf("statistics request = %+v", frame)
		}
		want := [4]uint16{0, 0x306f, 0x3060, 0x3000}
		if date := binary.LittleEndian.Uint16(data[6:]); date != want[data[1]] {
			t.Fatalf("period %d date word = %04x, want %04x", data[1], date, want[data[1]])
		}
		key := [3]byte{data[1], data[4], data[5]}
		if _, exists := exchanges[key]; exists {
			t.Fatalf("duplicate statistics request %x", data)
		}
		reply := []byte{data[1], 0, 0, data[4], data[5], data[6], data[7], 0, 0x50, 0xc3, 0x47, 0xaa}
		if key == [3]byte{2, 4, 4} {
			reply[4] = 3 // The selector belongs to another usage.
		}
		exchanges[key] = energyStatisticsExchange{request: bytes.Clone(data), reply: bytes.Clone(reply)}
		return &protocol.Frame{Data: reply}, nil
	}
	session := &energyCatalogueSession{calendar: &energyTestCalendar{day: 15, generation: 1}}
	totals, err := readEnergyCatalogues(p, context.Background(), session)
	if err != nil || len(exchanges) != 24 {
		t.Fatalf("statistics directions = %d, want 24; error %v", len(exchanges), err)
	}
	var matched, mismatch bool
	for _, entry := range totals.CatalogueDirections {
		if entry.Family != "B516" || entry.Period != "month" || entry.Source != "gas" {
			continue
		}
		switch entry.Usage {
		case "climate":
			matched = entry.ValueKWh != nil && *entry.ValueKWh == 100 && entry.Freshness != "" &&
				entry.ScopeYear == 2024 && entry.ScopeMonth == 3 && entry.ObservedAt == now.Format(time.RFC3339Nano) &&
				len(entry.Raw) == 12 && entry.Raw[11] == 0xaa
		case "hot_water":
			mismatch = entry.ValueKWh == nil && len(entry.Raw) == 12 && entry.Label != ""
		}
	}
	if !matched || !mismatch {
		t.Fatalf("statistics accepted=%t, mismatched selector retained raw=%t", matched, mismatch)
	}
	entries := p.registerSweep.snapshot(0x15)
	if len(entries) != 24 {
		t.Fatalf("retained statistics reads = %d, want 24", len(entries))
	}
	if caseID := os.Getenv("MANIFEST_CASE"); caseID != "" {
		reportB516Direction(t, caseID, now, totals.CatalogueDirections, exchanges)
	}
}

type energyStatisticsExchange struct {
	request, reply []byte
}

func reportB516Direction(t *testing.T, caseID string, clock time.Time, directions []output.EnergyDirection, exchanges map[[3]byte]energyStatisticsExchange) {
	t.Helper()
	var usage byte
	var name string
	switch caseID {
	case "b516-op10-matched":
		usage, name = 3, "statistics_month_gas_climate"
	case "b516-op10-selector-mismatch":
		usage, name = 4, "statistics_month_gas_hot_water"
	default:
		t.Fatalf("unknown statistics case %q", caseID)
	}
	entry := catalogueDirectionNamed(directions, name)
	exchange := exchanges[[3]byte{2, 4, usage}]
	request := exchange.request
	if len(request) != 8 || len(entry.Raw) != 12 {
		t.Fatalf("statistics case %s: request %x, retained reply %x", caseID, request, entry.Raw)
	}
	var pins map[string]string
	if err := json.Unmarshal([]byte(os.Getenv("MANIFEST_PINNED_FIELDS")), &pins); err != nil {
		t.Fatal(err)
	}
	value := "None"
	if entry.ValueKWh != nil {
		value = strconv.FormatFloat(*entry.ValueKWh, 'f', -1, 64)
	}
	raw := hex.EncodeToString(entry.Raw)
	wire := hex.EncodeToString(request)
	fields := map[string]string{
		"request": wire, "date_word": fmt.Sprint(binary.LittleEndian.Uint16(entry.Raw[5:7])),
		"period": entry.Period, "source": entry.Source, "request_usage": fmt.Sprint(request[5]),
		"reply_usage": fmt.Sprint(entry.Raw[4]), "raw_reply": raw, "value_kwh": value,
	}
	t.Logf("MANIFEST_RESULT case=%s row=%s assertion=%s", caseID, os.Getenv("MANIFEST_ROW"), os.Getenv("MANIFEST_ASSERTION"))
	t.Logf("MANIFEST_INPUT raw=%x qualifiers=request=%s clock=%s state=", exchange.reply, wire, clock.UTC().Format(time.RFC3339))
	if len(pins) != len(fields) {
		t.Errorf("case has %d pinned fields, compared %d", len(pins), len(fields))
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, field := range names {
		expected, pinned := pins[field]
		observed := fields[field]
		t.Logf("MANIFEST_FIELD field=%s expected=%s observed=%s", field, expected, observed)
		if !pinned || expected != observed {
			t.Errorf("%s = %q, want pinned %q", field, observed, expected)
		}
	}
}
