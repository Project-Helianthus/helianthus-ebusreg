package owner

import (
	"errors"
	"slices"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

var errCatalogueStateReleased = errors.New("catalogue state is released")

type instanceCatalogues struct {
	mu       sync.Mutex
	released bool
	energy   energyCatalogueHold
	fillErr  error
}

func (provider *retainedSemanticState) catalogueState() *instanceCatalogues {
	if provider == nil {
		return nil
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.catalogues != nil && provider.catalogues.released {
		return provider.catalogues
	}
	if provider.catalogues == nil {
		provider.catalogues = &instanceCatalogues{}
	}
	return provider.catalogues
}

func (provider *retainedSemanticState) releaseCatalogueState() {
	if provider == nil {
		return
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.catalogues == nil {
		provider.catalogues = &instanceCatalogues{released: true}
		return
	}
	provider.catalogues.release()
}

func (provider *retainedSemanticState) catalogueStateReleased() bool {
	if provider == nil {
		return false
	}
	provider.mu.RLock()
	state := provider.catalogues
	provider.mu.RUnlock()
	return state.isReleased()
}

func (s *instanceCatalogues) isReleased() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.released
}

func (s *instanceCatalogues) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = true
	s.energy = energyCatalogueHold{}
	s.fillErr = nil
}

func (s *instanceCatalogues) recordFillError(err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.fillErr = err
	s.mu.Unlock()
}

func (s *instanceCatalogues) storeEnergy(totals output.EnergyTotals, current func() bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return false
	}
	s.energy = energyCatalogueHold{totals: totals, current: current}
	return true
}

func (s *instanceCatalogues) overlayEnergy(totals *output.EnergyTotals) bool {
	if s == nil || totals == nil {
		return false
	}
	s.mu.Lock()
	energy := s.energy
	s.mu.Unlock()
	if energy.current == nil {
		return false
	}
	totals.SetRegisterDirections(energy.totals.RegisterDirections)
	totals.SetCatalogueDirections(energy.totals.CatalogueDirections)
	totals.SetResidualFields(energy.totals.ResidualFields)
	totals.SetCandidateFields(energy.totals.CandidateFields)
	if !energy.current() {
		clearEnergyObservations(totals)
	}
	return true
}

// Keep the catalogue definitions visible after controller continuity is lost.
func clearEnergyObservations(totals *output.EnergyTotals) {
	registers := slices.Clone(totals.RegisterDirections)
	for i := range registers {
		direction := &registers[i]
		direction.Raw, direction.ValueKWh, direction.ObservedAt, direction.Freshness = nil, nil, "", "Unknown"
	}
	totals.SetRegisterDirections(registers)
	catalogue := slices.Clone(totals.CatalogueDirections)
	for i := range catalogue {
		direction := &catalogue[i]
		if direction.ObservedAt != "" {
			direction.Raw, direction.ValueKWh, direction.ObservedAt, direction.Freshness = nil, nil, "", "Unknown"
			direction.Label, direction.ScopeYear, direction.ScopeMonth = "", 0, 0
		}
	}
	totals.SetCatalogueDirections(catalogue)
}
