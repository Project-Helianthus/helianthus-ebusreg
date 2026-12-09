package driver

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

const (
	lateDevicePollInterval         = 30 * time.Second
	perCandidateConfirmationBudget = 45 * time.Second
	maxConfirmationAttempts        = 5
)

type lateDevicePromoter struct {
	registry  *registry.DeviceRegistry
	evidence  *engine.EvidenceBuffer
	admission func(context.Context) (context.Context, byte)
	confirm   func(context.Context, byte) bool
	router    func() int
	refresh   func(context.Context)
	done      chan struct{}

	mu             sync.Mutex
	attempts       map[byte]lateDeviceAttempt
	confirmedTotal uint64
	rejectedTotal  uint64
	skippedTotal   uint64
}

type lateDeviceAttempt struct {
	count int
	next  time.Time
}

func (i *instance) startLateDevices() {
	substrate := i.substrate
	if substrate.Lent || substrate.Registry == nil {
		return
	}
	evidence := substrate.Observability.EvidenceBuffer()
	if evidence == nil {
		return
	}
	acquired := i.acquired
	var noCaller context.Context
	admission := func(context.Context) (context.Context, byte) {
		generation, _ := acquired.AdmissionContext(noCaller)
		if generation == nil || generation.Err() != nil {
			return nil, 0
		}
		source := acquired.Source()
		if generation.Err() != nil {
			return nil, 0
		}
		return generation, source
	}
	substrate.Observability.SetAdmittedSourceProvider(func() byte {
		_, source := admission(noCaller)
		return source
	})
	promoter := &lateDevicePromoter{
		registry:  substrate.Registry,
		evidence:  evidence,
		admission: admission,
		confirm:   acquired.ConfirmB524Coherent,
		router:    substrate.RefreshRouterPlanes,
		refresh:   acquired.EnqueueAdmittedDiscoveryRefresh,
		done:      make(chan struct{}),
		attempts:  make(map[byte]lateDeviceAttempt),
	}
	i.lateDevices = promoter
	go promoter.run(i.runCtx)
}

func (p *lateDevicePromoter) run(ctx context.Context) {
	defer close(p.done)
	ticker := time.NewTicker(lateDevicePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.processOnce(ctx, time.Now())
		}
	}
}

func (p *lateDevicePromoter) processOnce(ctx context.Context, now time.Time) {
	admission, source := p.admission(ctx)
	if admission == nil || ctx.Err() != nil || admission.Err() != nil {
		return
	}
	registered := false
	for _, address := range p.evidence.PromotedAddresses() {
		if ctx.Err() != nil || admission.Err() != nil {
			break
		}
		if !p.startAttempt(address, source, now) {
			continue
		}
		probe, cancel := context.WithTimeout(admission, perCandidateConfirmationBudget)
		confirmed := p.confirm(probe, address)
		cancel()
		if ctx.Err() != nil || admission.Err() != nil {
			break
		}
		if !confirmed {
			p.recordFailure(address, now)
			continue
		}
		p.recordSuccess(address)
		if p.registerConfirmed(address) {
			registered = true
		}
	}
	if registered && p.refresh != nil && ctx.Err() == nil && admission.Err() == nil {
		p.refresh(admission)
	}
}

func (p *lateDevicePromoter) startAttempt(address, source byte, now time.Time) bool {
	eligible := address >= 0x03 && address != protocol.SymbolSyn && address != 0xFE &&
		address != protocol.AddressBroadcast && address != source && !protocol.IsInitiatorCapableAddress(address) &&
		p.needsConfirmation(address)
	p.mu.Lock()
	defer p.mu.Unlock()
	attempt := p.attempts[address]
	if !eligible || now.Before(attempt.next) {
		p.skippedTotal++
		return false
	}
	attempt.count++
	p.attempts[address] = attempt
	return true
}

func (p *lateDevicePromoter) needsConfirmation(address byte) bool {
	entry, known := p.registry.LookupEntrySnapshot(address)
	if !known {
		return true
	}
	if entry.Manufacturer != "" || entry.DeviceID != "" || entry.SerialNumber != "" ||
		entry.MacAddress != "" || entry.SoftwareVersion != "" || entry.HardwareVersion != "" {
		return false
	}
	for _, face := range entry.Faces {
		if face.Addr == address {
			return face.DiscoverySource == registry.DiscoverySourcePassiveObserved &&
				face.VerificationState < registry.VerificationStateIdentityConfirmed
		}
	}
	return false
}

func (p *lateDevicePromoter) recordFailure(address byte, now time.Time) {
	p.mu.Lock()
	attempt := p.attempts[address]
	backoff := min(5*time.Second<<(min(attempt.count, maxConfirmationAttempts)-1), 60*time.Second)
	attempt.next = now.Add(backoff)
	p.attempts[address] = attempt
	p.rejectedTotal++
	demote := attempt.count >= maxConfirmationAttempts
	if demote {
		delete(p.attempts, address)
	}
	p.mu.Unlock()

	log.Printf("passive_discovery_promoter_confirm_failed address=0x%02x attempt=%d next_attempt_in=%s", address, attempt.count, backoff)
	if demote {
		p.evidence.Demote(address)
		log.Printf("passive_discovery_promoter_demoted address=0x%02x reason=max_confirmation_attempts", address)
	}
}

func (p *lateDevicePromoter) recordSuccess(address byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.attempts, address)
	p.confirmedTotal++
}

func (p *lateDevicePromoter) registerConfirmed(address byte) bool {
	if !p.needsConfirmation(address) {
		return false
	}
	p.registry.Register(registry.DeviceInfo{Address: address, Manufacturer: "Vaillant"})
	log.Printf("passive_discovery_promoter_registered address=0x%02x source=passive_promotion", address)
	if p.router != nil {
		p.router()
	}
	return true
}

type lateDevicePromoterSnapshot struct {
	ConfirmedTotal uint64
	RejectedTotal  uint64
	SkippedTotal   uint64
	PendingByAddr  map[byte]int
}

func (p *lateDevicePromoter) snapshot() lateDevicePromoterSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := make(map[byte]int, len(p.attempts))
	for address, attempt := range p.attempts {
		pending[address] = attempt.count
	}
	return lateDevicePromoterSnapshot{
		ConfirmedTotal: p.confirmedTotal,
		RejectedTotal:  p.rejectedTotal,
		SkippedTotal:   p.skippedTotal,
		PendingByAddr:  pending,
	}
}

func (s lateDevicePromoterSnapshot) String() string {
	return fmt.Sprintf("passive_discovery_promoter confirmed=%d rejected=%d skipped=%d pending=%d", s.ConfirmedTotal, s.RejectedTotal, s.SkippedTotal, len(s.PendingByAddr))
}
