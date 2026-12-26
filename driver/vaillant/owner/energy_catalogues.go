package owner

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type energyCatalogueHold struct {
	totals  output.EnergyTotals
	current func() bool
}

var (
	loadEnergyDirectionCatalogue = native.EnergyDirections
	loadEnergyResidualCatalogue  = catalogueEnergyResiduals
	loadEnergyCandidateCatalogue = native.EnergyCandidates
)

type energyInstallationSessionKey struct{}

// ContextWithInstallationSession returns a context carrying the installation
// session whose calendar a dated energy acquisition uses.
func ContextWithInstallationSession(ctx context.Context, session semdriver.Session) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, energyInstallationSessionKey{}, session)
}

// InstallationSessionFromContext returns the installation session stored for
// a dated energy acquisition, or nil when the context has none.
func InstallationSessionFromContext(ctx context.Context) semdriver.Session {
	if ctx == nil {
		return nil
	}
	session, _ := ctx.Value(energyInstallationSessionKey{}).(semdriver.Session)
	return session
}

// readEnergyCatalogues lists every catalogued energy direction. A register that
// already has a current reply is not read again.
func readEnergyCatalogues(p *vaillantSemanticPoller, ctx context.Context, session semdriver.Session) (output.EnergyTotals, error) {
	if p.catalogueStateReleased() {
		return output.EnergyTotals{}, errCatalogueStateReleased
	}
	if ctx == nil {
		ctx = context.Background()
	}
	catalogue, residuals, candidates, err := loadEnergyCatalogueRows()
	if err != nil {
		return output.EnergyTotals{}, err
	}
	var acquisition semdriver.CalendarAcquisition
	var reference semdriver.CalendarReference
	if session != nil && session.Calendar() != nil {
		acquisition = session.Calendar().BeginAcquisition()
		if acquisition != nil {
			reference = acquisition.Reference()
		}
	}
	controller := p.energyController()
	current := func() bool { return p.energyController() == controller }
	ref := p.now()
	if reference != nil {
		ref = reference.Instant()
	}
	ledger := p.energyLedger()
	directions := make([]output.EnergyDirection, 0, len(b524EnergyQueries))
	windowCrossed := false
	for _, query := range b524EnergyQueries {
		direction := output.EnergyDirection{
			Name:      energyRegisterName(query.addr),
			Period:    query.period,
			Source:    query.channel,
			Usage:     query.usage,
			Freshness: "Unknown",
			Level:     "Unknown",
		}
		if reference != nil {
			direction.ScopeYear, direction.ScopeMonth = energyScope(reference, query.yearKind)
		}
		// After the ledger left the reference month, a reply would carry the
		// wrong window: the remaining directions are listed without one.
		if windowCrossed {
			directions = append(directions, direction)
			continue
		}
		reply, ok := p.energyRegisterReply(ctx, controller, query, ref)
		if !ok {
			directions = append(directions, direction)
			continue
		}
		direction.Raw = reply.raw
		direction.ObservedAt = reply.at.UTC().Format(time.RFC3339Nano)
		direction.Freshness = string(reply.freshness)
		value, valued := energyRegisterValue(reply.raw)
		if !valued {
			directions = append(directions, direction)
			continue
		}
		if query.period == "month" {
			if !energyResponseAdmitted(session, acquisition, ledger, reference) {
				directions = append(directions, direction)
				if ledger != nil && reference != nil {
					now := ledger.energyReferenceTime()
					windowCrossed = now.Year() != reference.Instant().Year() || now.Month() != reference.Instant().Month()
				}
				continue
			}
		}
		kwh := float64(value)
		direction.ValueKWh = &kwh
		if ledger != nil {
			applyEnergyReply(ledger, query, ref, kwh, reply.retainedAt())
		}
		directions = append(directions, direction)
	}
	totals := output.EnergyTotals{}
	if publication := publicationOwner(p); publication != nil && publication.state != nil {
		if published := publication.state.EnergyTotals(); published != nil {
			totals.Gas = published.Gas
			totals.Electric = published.Electric
			totals.Solar = published.Solar
		}
	}
	totals.SetRegisterDirections(directions)
	var statistics []output.EnergyDirection
	for _, sample := range p.readEnergyStatistics(ctx, session, acquisition, reference) {
		entry := sample.read.Retain(sample.raw, sample.at)
		statistics = append(statistics, native.EnergyStatisticsDirection(entry, string(sample.freshness)))
	}
	// A catalogue entry names a field and has no reply of its own.
	for i := range catalogue {
		catalogue[i].Freshness = "Unknown"
	}
	var observed []output.EnergyDirection
	if current() {
		observed = slices.Concat(retainedEnergyDirections(p), statistics)
	}
	totals.SetCatalogueDirections(slices.Concat(catalogue, native.AcquiredEnergyDirections(observed)))
	totals.SetResidualFields(residuals)
	totals.SetCandidateFields(candidates)
	if !p.catalogueState().storeEnergy(totals, current) {
		return output.EnergyTotals{}, errCatalogueStateReleased
	}
	if ledger != nil {
		ledger.publishEnergyTotals()
	}
	if !current() {
		clearEnergyObservations(&totals)
	}
	return totals, nil
}

func retainedEnergyDirections(p *vaillantSemanticPoller) []output.EnergyDirection {
	p.mu.Lock()
	target := p.controller
	p.mu.Unlock()
	if target == 0 || p.reg == nil {
		return nil
	}
	var directions []output.EnergyDirection
	device, ok := p.reg.LookupEntrySnapshot(target)
	if !ok {
		return nil
	}
	family := controllerCodebookFamily(device)
	slot, slotFound := p.reg.LookupSlotSnapshot(target)
	for _, read := range native.EnergySweepReads(family) {
		key := read.Selector
		sample, ok := p.currentSweepSample(sweepKey{target, key})
		// Shadow entries are keyed by address. Only project a reply observed
		// after the slot's latest identification.
		if p.shadow != nil && slotFound && !slot.LastObservedAt.IsZero() {
			retained := p.shadow.Lookup(sweepWatch(sweepKey{target, key}), -1)
			if retained.Eligible && retained.Entry.ObservedAt.After(slot.LastObservedAt) &&
				(!ok || !retained.Entry.ObservedAt.Before(sample.at)) {
				entry := read.Retain(retained.Entry.Value, retained.Entry.ObservedAt)
				directions = append(directions, native.EnergySweepDirection(entry, string(retained.Descriptor.FreshnessProfile)))
				continue
			}
		}
		if ok {
			entry := read.Retain(sample.raw, sample.at)
			directions = append(directions, native.EnergySweepDirection(entry, string(sample.freshness)))
		}
	}
	return directions
}

func loadEnergyCatalogueRows() ([]output.EnergyDirection, []output.EnergyResidual, []output.EnergyResidual, error) {
	catalogue, err := loadEnergyDirectionCatalogue()
	if err != nil {
		return nil, nil, nil, err
	}
	residuals, err := loadEnergyResidualCatalogue()
	if err != nil {
		return nil, nil, nil, err
	}
	candidates, err := loadEnergyCandidateCatalogue()
	if err != nil {
		return nil, nil, nil, err
	}
	return catalogue, residuals, candidates, nil
}

// overlayEnergyCatalogue copies the stored catalogue rows onto a rebuilt
// energy view. Channel totals stay the values the merge store just projected.
// It reports false when no catalogue rows are stored.
func overlayEnergyCatalogue(provider *retainedSemanticState, totals *output.EnergyTotals) bool {
	if provider == nil || totals == nil {
		return false
	}
	return provider.catalogueState().overlayEnergy(totals)
}

func energyResponseAdmitted(session semdriver.Session, acquisition semdriver.CalendarAcquisition, ledger vaillantEnergyLedger, reference semdriver.CalendarReference) bool {
	if session == nil || session.Calendar() == nil || acquisition == nil || reference == nil {
		return false
	}
	if acquisition.Check(session.Calendar()) != nil {
		return false
	}
	if ledger != nil {
		now := ledger.energyReferenceTime()
		if now.Year() != reference.Instant().Year() || now.Month() != reference.Instant().Month() {
			return false
		}
	}
	return true
}

func energyScope(reference semdriver.CalendarReference, label string) (int, int) {
	if label == "previous" {
		month := reference.PreviousMonth()
		return month.Year, int(month.Month)
	}
	if label == "current" {
		month := reference.Month()
		return month.Year, int(month.Month)
	}
	return reference.Year(), 0
}

func energyRegisterName(addr uint16) string {
	switch addr {
	case energyFuelSumHc:
		return "fuel_sum_heating"
	case energyFuelSumHwc:
		return "fuel_sum_hot_water"
	case energyElectricitySumHc:
		return "electricity_sum_heating"
	case energyElectricitySumHwc:
		return "electricity_sum_hot_water"
	case energyFuelSumHcThisMonth:
		return "fuel_sum_heating_this_month"
	case energyFuelSumHwcThisMonth:
		return "fuel_sum_hot_water_this_month"
	case energyElectricitySumHcThisMonth:
		return "electricity_sum_heating_this_month"
	case energyElectricitySumHwcThisMonth:
		return "electricity_sum_hot_water_this_month"
	case energyFuelSumHcLastMonth:
		return "fuel_sum_heating_last_month"
	case energyFuelSumHwcLastMonth:
		return "fuel_sum_hot_water_last_month"
	case energyElectricitySumHcLastMonth:
		return "electricity_sum_heating_last_month"
	case energyElectricitySumHwcLastMonth:
		return "electricity_sum_hot_water_last_month"
	default:
		return ""
	}
}

func catalogueEnergyResiduals() ([]output.EnergyResidual, error) {
	raw, err := catalogvaillant.B516ResidualFieldEntries()
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Key struct {
			Family  string `json:"family"`
			Variant string `json:"variant"`
			Field   string `json:"field"`
		} `json:"key"`
		Grade string `json:"grade"`
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	residuals := make([]output.EnergyResidual, 0, len(rows))
	for _, row := range rows {
		residuals = append(residuals, output.EnergyResidual{
			Name:    row.Key.Field,
			Family:  row.Key.Family,
			Variant: row.Key.Variant,
			Field:   row.Key.Field,
			Level:   row.Grade,
		})
	}
	return residuals, nil
}
