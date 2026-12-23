package driver

import (
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// AdapterDiagnostics reads live diagnostics and retained totals for a planned instance key,
// including rollout counters on owned buses and adapter-specific diagnostics on adapter-direct.
type AdapterDiagnostics struct {
	factory *Factory
	key     semdriver.InstanceKey
	carry   *adaptermux.Carry
	syn     *adapterSynCarry
}

// adapterSynCounts holds the SYN counters of a multiplexer, which the transport library's carry does not keep.
type adapterSynCounts [5]uint64

func adapterSynCountsOf(snapshot adaptermux.ActiveTxnSnapshot) adapterSynCounts {
	return adapterSynCounts{
		snapshot.SynSuppressedPreEcho,
		snapshot.SynSeenDuringGrantWindow,
		snapshot.SynSeenWhileInterWriteEmpty,
		snapshot.SynSeenAfterTransportWindowExpired,
		snapshot.SynSuppressedBetweenWrites,
	}
}

func (counts adapterSynCounts) plus(other adapterSynCounts) adapterSynCounts {
	for index := range counts {
		counts[index] += other[index]
	}
	return counts
}

// adapterSynCarry keeps the SYN counters of one instance key across multiplexer generations.
type adapterSynCarry struct {
	mu          sync.Mutex
	retired     adapterSynCounts
	floor       adapterSynCounts
	lastRetired *adaptermux.Mux
}

// retire adds the final counts of a closed generation, once.
func (c *adapterSynCarry) retire(mux *adaptermux.Mux, final adaptermux.ActiveTxnSnapshot) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastRetired == mux {
		return
	}
	c.retired, c.lastRetired = c.retired.plus(adapterSynCountsOf(final)), mux
}

// total adds the counts of the admitted generation, if there is one, to the retired ones. A total that was
// returned is never lowered: a generation stops being admitted before it is retired.
func (c *adapterSynCarry) total(mux *adaptermux.Mux, live adaptermux.ActiveTxnSnapshot) adapterSynCounts {
	if c == nil {
		return adapterSynCountsOf(live)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	total := c.retired
	if mux != c.lastRetired {
		total = total.plus(adapterSynCountsOf(live))
	}
	for index := range total {
		c.floor[index] = max(c.floor[index], total[index])
	}
	return c.floor
}

// AdapterTxnSnapshot holds transaction counters, inactive reason counts and bus access totals.
// Its maps are copies that the caller owns.
type AdapterTxnSnapshot struct {
	SynSuppressedPreEcho               uint64
	SynSeenDuringGrantWindow           uint64
	SynSeenWhileInterWriteEmpty        uint64
	SynSeenAfterTransportWindowExpired uint64
	SynSuppressedBetweenWrites         uint64
	InactiveReasonCounts               map[string]uint64
	StaleActiveBytesDiscarded          uint64
	InterWriteDrainTotal               uint64
	ForeignInitiatorReleases           uint64
	EscapePairLeadFailures             uint64
	EscapePairSuffixFailures           uint64
	// SessionDiscontinuities is keyed by consumer session: "gateway", "passive" and the number of each
	// connected external session. The entry of an external session ends with its session.
	SessionDiscontinuities map[string]uint64
	UpstreamReconnects     uint64
	// ContendedSelections is keyed by the winning side: "gateway" or "external".
	ContendedSelections map[string]uint64
	// RetainedBids is keyed by how a kept bid ended: "granted" or "not_granted".
	RetainedBids map[string]uint64
	// StartHandoffs is keyed by initiator.
	StartHandoffs map[byte]uint64
	// ResponderEvents is keyed by local responder event: "late", "stage_discard", "stale", "window_send",
	// "nack", "retransmit" or "competing".
	ResponderEvents map[string]uint64
}

// V8AdminEvent describes a classifier event using string labels for its kind and FSM state.
type V8AdminEvent struct {
	At         time.Time
	Kind       string
	FSMState   string
	Byte       byte
	WasEscaped bool
}

// ProxyReady reports whether the running instance's proxy listener is ready.
func (f *Factory) ProxyReady(key string) (bool, error) {
	diagnostics, err := f.AdapterDiagnostics(key)
	if err != nil {
		return false, err
	}
	var ready bool
	diagnostics.withMux(func(mux *adaptermux.Mux) { ready = mux.ProxyReady() })
	return ready, nil
}

// AdapterDiagnostics returns a view that follows the current generation of a planned key.
func (f *Factory) AdapterDiagnostics(key string) (AdapterDiagnostics, error) {
	if f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		instanceKey := semdriver.InstanceKey(key)
		if carry := f.adapterCarries[instanceKey]; carry != nil {
			return AdapterDiagnostics{factory: f, key: instanceKey, carry: carry, syn: f.adapterSyn[instanceKey]}, nil
		}
	}
	return AdapterDiagnostics{}, fmt.Errorf("instance %q was not planned by this factory", key)
}

func (f *Factory) runningAdapterViewInstance(key semdriver.InstanceKey) *instance {
	built := f.instances[key]
	if built == nil || built.run == nil {
		return nil
	}
	select {
	case <-built.run.stopping:
		return nil
	default:
	}
	select {
	case <-built.run.ready:
		return built
	default:
		return nil
	}
}

func (d AdapterDiagnostics) withMux(read func(*adaptermux.Mux)) {
	if d.factory == nil {
		read(nil)
		return
	}
	d.factory.mu.Lock()
	defer d.factory.mu.Unlock()
	var mux *adaptermux.Mux
	if built := d.factory.runningAdapterViewInstance(d.key); built != nil {
		mux = built.adapterMux
	}
	read(mux)
}

// ActiveArbitrationHoldReason returns the hold reason from the retained step memory.
func (d AdapterDiagnostics) ActiveArbitrationHoldReason() string {
	return d.carry.StepMemory().ActiveArbitrationHoldReason()
}

// LastTxnClass returns the running adapter's last transaction class, or an empty string without a running adapter.
func (d AdapterDiagnostics) LastTxnClass() (class string) {
	d.withMux(func(mux *adaptermux.Mux) {
		if mux != nil {
			class = mux.LastTxnClass()
		}
	})
	return class
}

// ActiveTxnSnapshotForScan returns the running adapter's transaction ID, write and read prefixes, and class.
func (d AdapterDiagnostics) ActiveTxnSnapshotForScan() (id uint64, writePrefix, readPrefix []byte, class string) {
	d.withMux(func(mux *adaptermux.Mux) {
		if mux != nil {
			id, writePrefix, readPrefix, class = mux.ActiveTxnSnapshotForScan()
		}
	})
	return id, writePrefix, readPrefix, class
}

func adapterTxnSnapshot(mux *adaptermux.Mux) adaptermux.ActiveTxnSnapshot {
	if mux == nil {
		return adaptermux.ActiveTxnSnapshot{}
	}
	return mux.ActiveTxnSnapshot()
}

// CumulativeActiveTxnSnapshot returns live transaction diagnostics with retained totals for cumulative counters.
func (d AdapterDiagnostics) CumulativeActiveTxnSnapshot() AdapterTxnSnapshot {
	var snapshot adaptermux.ActiveTxnSnapshot
	var syn adapterSynCounts
	d.withMux(func(mux *adaptermux.Mux) {
		live := adapterTxnSnapshot(mux)
		syn = d.syn.total(mux, live)
		snapshot, _ = d.carry.DiagSnapshot(live)
	})
	reasons := make(map[string]uint64, len(snapshot.InactiveReasonCounts))
	for reason, count := range snapshot.InactiveReasonCounts {
		reasons[string(reason)] = count
	}
	return AdapterTxnSnapshot{
		SynSuppressedPreEcho:               syn[0],
		SynSeenDuringGrantWindow:           syn[1],
		SynSeenWhileInterWriteEmpty:        syn[2],
		SynSeenAfterTransportWindowExpired: syn[3],
		SynSuppressedBetweenWrites:         syn[4],
		InactiveReasonCounts:               reasons,
		StaleActiveBytesDiscarded:          snapshot.StaleActiveBytesDiscarded,
		InterWriteDrainTotal:               snapshot.InterWriteDrainTotal,
		ForeignInitiatorReleases:           snapshot.ForeignInitiatorReleases,
		EscapePairLeadFailures:             snapshot.EscapePairLeadFailures,
		EscapePairSuffixFailures:           snapshot.EscapePairSuffixFailures,
		SessionDiscontinuities:             copyAdapterCounts(snapshot.SessionDiscontinuities),
		UpstreamReconnects:                 snapshot.UpstreamReconnects,
		ContendedSelections: map[string]uint64{
			"gateway":  snapshot.ContendedSelectionsGatewayWon,
			"external": snapshot.ContendedSelectionsExternalWon,
		},
		RetainedBids: map[string]uint64{
			"granted":     snapshot.RetainedBidsGranted,
			"not_granted": snapshot.RetainedBidsNotGranted,
		},
		StartHandoffs: copyAdapterCounts(snapshot.StartHandoffs),
		ResponderEvents: map[string]uint64{
			"late":          snapshot.Responder.Late,
			"stage_discard": snapshot.Responder.StageDiscard,
			"stale":         snapshot.Responder.Stale,
			"window_send":   snapshot.Responder.WindowSend,
			"nack":          snapshot.Responder.Nack,
			"retransmit":    snapshot.Responder.Retransmit,
			"competing":     snapshot.Responder.Competing,
		},
	}
}

// copyAdapterCounts returns a copy that is never nil.
func copyAdapterCounts[K comparable](counts map[K]uint64) map[K]uint64 {
	out := make(map[K]uint64, len(counts))
	maps.Copy(out, counts)
	return out
}

// LiveEscapePairFailures returns the current lead and suffix failure counts and the carry's generation number.
func (d AdapterDiagnostics) LiveEscapePairFailures() (lead, suffix, generation uint64) {
	d.withMux(func(mux *adaptermux.Mux) {
		snapshot := adapterTxnSnapshot(mux)
		lead, suffix, generation = snapshot.EscapePairLeadFailures, snapshot.EscapePairSuffixFailures, d.carry.Generation()
	})
	return lead, suffix, generation
}

// V8AdminEvents returns events and their dropped count together, peeking when peek is true and draining otherwise.
func (d AdapterDiagnostics) V8AdminEvents(peek bool) ([]V8AdminEvent, uint64) {
	var events []v8classifier.ClassifierAdminEvent
	var dropped uint64
	d.withMux(func(mux *adaptermux.Mux) {
		if mux != nil {
			classifier := mux.V8Classifier()
			if peek {
				events, dropped = classifier.PeekAdminEvents()
			} else {
				events, dropped = classifier.DrainAdminEvents()
			}
		}
	})
	if len(events) == 0 {
		return nil, dropped
	}
	result := make([]V8AdminEvent, len(events))
	for index, event := range events {
		result[index] = V8AdminEvent{
			At:         event.At,
			Kind:       event.Kind.String(),
			FSMState:   event.FSMState.String(),
			Byte:       event.Byte,
			WasEscaped: event.WasEscaped,
		}
	}
	return result, dropped
}

// V8ShadowWouldHaveDroppedTotal returns the cumulative shadow drop total across generations.
func (d AdapterDiagnostics) V8ShadowWouldHaveDroppedTotal() (total uint64) {
	d.withMux(func(mux *adaptermux.Mux) {
		var classifier *v8classifier.Classifier
		if mux != nil {
			classifier = mux.V8Classifier()
		}
		total = d.carry.V8ShadowTotal(classifier)
	})
	return total
}
