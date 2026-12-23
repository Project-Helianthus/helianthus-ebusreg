package driver

import (
	"fmt"
	"maps"
	"sort"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// adapterMetrics returns the adapter multiplexer families of an adapter-direct key, and an empty string for
// a key on another transport or an unplanned key. A running instance is judged by the transport it runs
// with, any other key by its latest plan. The totals are those of AdapterDiagnostics, so they stay while
// the instance is stopped or replaced.
func (f *Factory) adapterMetrics(key string) string {
	diagnostics, err := f.AdapterDiagnostics(key)
	if err != nil || !f.usesAdapterDirect(semdriver.InstanceKey(key)) {
		return ""
	}
	var w adapterMetricsWriter
	totals := diagnostics.CumulativeActiveTxnSnapshot()
	w.writeTransactionFamilies(totals)
	w.writeArbitrationHold(diagnostics.ActiveArbitrationHoldReason() != "")
	w.writeBusAccessFamilies(totals)
	return w.String()
}

func (f *Factory) usesAdapterDirect(key semdriver.InstanceKey) bool {
	f.mu.Lock()
	configured := f.planned[key].TransportConfig
	built := f.instances[key]
	f.mu.Unlock()
	if built != nil {
		built.mu.Lock()
		if built.cancel != nil {
			configured = built.cfg.TransportConfig
		}
		built.mu.Unlock()
	}
	// The same resolution as at open: an endpoint URI or a serial device can select the multiplexer.
	normalized, err := engine.NormalizeTransportConfig(configured)
	if err != nil {
		return false
	}
	switch normalized.Protocol {
	case engine.TransportAdapterDirect, "adapter-direct-ens":
		return true
	}
	return false
}

// adapterMetricsWriter writes families in the Prometheus text format.
type adapterMetricsWriter struct{ strings.Builder }

var adapterMetricsLabelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func (w *adapterMetricsWriter) family(name, metricType, help string) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, metricType)
}

func (w *adapterMetricsWriter) sample(name string, value uint64) {
	_, _ = fmt.Fprintf(w, "%s %d\n", name, value)
}

func (w *adapterMetricsWriter) counter(name, help string, value uint64) {
	w.family(name, "counter", help)
	w.sample(name, value)
}

// labelled writes a counter family with one label, its samples in the order of the label values.
func (w *adapterMetricsWriter) labelled(name, help, label string, values map[string]uint64) {
	w.family(name, "counter", help)
	sorted := make([]string, 0, len(values))
	for value := range values {
		sorted = append(sorted, value)
	}
	sort.Strings(sorted)
	for _, value := range sorted {
		w.sample(name+"{"+label+`="`+adapterMetricsLabelEscaper.Replace(value)+`"}`, values[value])
	}
}

// writeTransactionFamilies writes the counters of the gateway-owned transactions.
func (w *adapterMetricsWriter) writeTransactionFamilies(totals AdapterTxnSnapshot) {
	w.counter("ebus_adaptermux_syn_suppressed_pre_echo_total",
		"Total SYNs the adaptermux P10.2 + pre-first-echo gate has suppressed during gateway-owned active txns. Provided alongside the batch-21 syn_seen_* counters so the operator can compare suppressed vs leaked populations on a single scrape.",
		totals.SynSuppressedPreEcho)
	w.counter("ebus_adaptermux_syn_seen_during_grant_window_total",
		"Diagnostic (batch-21): SYNs observed while gateway owned bus but gatewayTxnActive=false (the brief window between completeArbitrationGrant and the first activeTransport.Write recordSent). preEchoMidFrameSuppress requires gatewayTxnActive=true so any SYN here bypasses the gate. Forensic only — no behavior change. Operator measures rate vs ebus_active_echo_mismatch_subclass_total{subclass=\"pre_echo_syn_raw\"} to confirm Attack 1 (grant-lifecycle) dominance. NOTE (batch-23 round-5, 2026-05-17): the prior `pre_echo_syn` label was retired and split into `pre_echo_syn_raw` (real wire SYN intrusion — the class this counter correlates with) and `pre_echo_syn_escaped_data` (escape-decoded payload 0xAA from a third-party frame); Attack 1 is a raw-wire-SYN-leak hypothesis and does not implicate the escape-decoded subclass.",
		totals.SynSeenDuringGrantWindow)
	w.counter("ebus_adaptermux_syn_seen_while_inter_write_empty_total",
		"Diagnostic (batch-21): SYNs observed during a gateway-owned active txn where the echo queue is empty AND at least one byte has been delivered to active. The peek-based P10.2 gate cannot suppress because there is no expected head to compare against. Forensic only — no behavior change. CAVEAT: this counter cannot be cleanly separated at SYN observation time from a legitimate end-of-transaction terminator SYN — both match the same state. Operator analysis: leak_rate ≈ counter − grantsTotal_in_window (each successful transaction has one legitimate terminator SYN; subtract that baseline to estimate the inter-write leak rate). Compare the residual to ebus_active_echo_mismatch_subclass_total{subclass=\"pre_echo_syn_raw\"} rate to confirm Attack 3 (queue-empty inter-write) dominance. NOTE (batch-23 round-5, 2026-05-17): the prior `pre_echo_syn` label was retired and split into `pre_echo_syn_raw` (real wire SYN intrusion — the class this counter correlates with) and `pre_echo_syn_escaped_data` (escape-decoded payload 0xAA from a third-party frame); Attack 3 is a raw-wire-SYN-leak hypothesis and does not implicate the escape-decoded subclass.",
		totals.SynSeenWhileInterWriteEmpty)
	w.counter("ebus_adaptermux_syn_suppressed_between_writes_total",
		"batch-26 round-7 — Attack 3 closure. Counts wire SYNs the betweenWritesSyn (queueJustDrained) gate suppressed: arrivals during the brief window between matchEcho consuming a non-SYN body-byte echo and the next recordSent arming the queue. Subset of ebus_adaptermux_syn_suppressed_pre_echo_total. Operator analysis: rate should rise after round-7 deploy while ebus_active_echo_mismatch_subclass_total{subclass=\"pre_echo_syn_raw\"} drops; the closure is bounded by recordSent/markRequestStart/flushOnSYN so cross-txn carry-over (the round-6 failure mode) cannot occur.",
		totals.SynSuppressedBetweenWrites)
	w.counter("ebus_adaptermux_syn_seen_after_transport_window_expired_total",
		"Diagnostic (batch-22 round-3): SYNs observed while gateway owned the bus AND the upstream ENH transport's postGrantPreEcho window had already closed via deadline-expiry in the current gateway transaction. The transport's 50ms window normally closes on the first non-SYN echo; closure-by-expiry indicates the gateway has not yet seen a real echo and the transport-layer SYN suppression is no longer active for this txn — any subsequent idle 0xAA on the wire reaches the gateway unsuppressed at the transport layer. Forensic only — no behavior change. Per Attack 2 (batch-22): events here are leak candidates beyond what Attack 1 + Attack 3 instrumentation covers (~54% pre_echo_syn residual unaccounted-for after round-2). Operator analysis: compare rate to ebus_active_echo_mismatch_subclass_total{subclass=\"pre_echo_syn_raw\"} to confirm Attack 2 dominance. NOTE (batch-23 round-5, 2026-05-17): the prior `pre_echo_syn` label was retired and split into `pre_echo_syn_raw` (real wire SYN intrusion — the class this counter correlates with) and `pre_echo_syn_escaped_data` (escape-decoded payload 0xAA from a third-party frame); Attack 2 is a raw-wire-SYN-leak hypothesis and does not implicate the escape-decoded subclass.",
		totals.SynSeenAfterTransportWindowExpired)
	w.labelled("ebus_adaptermux_escape_pair_verify_failures_total",
		"Failed echo verifications of a gateway escape pair (logical 0xA9 or 0xAA written as two wire symbols), by the symbol of the pair that failed: lead or suffix. A failure that ends with a wrong echoed symbol is also counted once in ebus_errors_total{class=\"echo_mismatch\"} with subclass escape_pair_verify; a failure that ends with no echo at all arrives as a timeout and is counted only here, not in the echo_mismatch class.",
		"step", map[string]uint64{
			"lead": totals.EscapePairLeadFailures, "suffix": totals.EscapePairSuffixFailures,
		})
	w.labelled("ebus_adaptermux_transaction_endings_total",
		"Gateway-owned adapter transactions by ending reason (bounded reason set). A rising max_ownership, syn_idle, arbitration_collision, abandoned_on_rebid or active_read_timeout count signals abnormal gateway ownerships.",
		"reason", totals.InactiveReasonCounts)
	w.counter("ebus_adaptermux_stale_active_bytes_discarded_total",
		"Bytes a finished or failed gateway transaction left behind that were discarded instead of being carried into the next grant.",
		totals.StaleActiveBytesDiscarded)
	w.counter("ebus_adaptermux_inter_write_drained_bytes_total",
		"Stale bytes drained between two writes of one gateway transaction.",
		totals.InterWriteDrainTotal)
	w.counter("ebus_adaptermux_foreign_initiator_releases_total",
		"Gateway ownerships released because a foreign initiator byte was observed while the gateway held the bus.",
		totals.ForeignInitiatorReleases)
}

func (w *adapterMetricsWriter) writeArbitrationHold(held bool) {
	const name = "ebus_adaptermux_active_arbitration_held"
	var value uint64
	if held {
		value = 1
	}
	w.family(name, "gauge",
		"1 while the adapter multiplexer holds active arbitration because the adapter answers out of step (no START request is sent; passive reception continues), else 0.")
	w.sample(name, value)
}

// writeBusAccessFamilies writes the counters of the sessions, the START arbitration and the local responder.
func (w *adapterMetricsWriter) writeBusAccessFamilies(totals AdapterTxnSnapshot) {
	// The two fixed sessions have a sample before anything was counted.
	sessions := map[string]uint64{adaptermux.SessionLabelGateway: 0, adaptermux.SessionLabelPassive: 0}
	maps.Copy(sessions, totals.SessionDiscontinuities)
	handoffs := make(map[string]uint64, len(totals.StartHandoffs))
	for initiator, count := range totals.StartHandoffs {
		handoffs[fmt.Sprintf("0x%02x", initiator)] = count
	}
	w.labelled("ebus_adaptermux_session_discontinuities_total",
		"Discontinuity boundaries delivered to each consumer session: gateway, passive and the number of each connected external session.",
		"session", sessions)
	w.counter("ebus_adaptermux_upstream_reconnects_total",
		"Completed reconnects of the adapter connection.",
		totals.UpstreamReconnects)
	w.labelled("ebus_adaptermux_contended_selections_total",
		"SYN selections at which a gateway bid and an external session bid competed, by the side that won.",
		"winner", totals.ContendedSelections)
	w.labelled("ebus_adaptermux_retained_bids_total",
		"Bids kept queued when another bid won a selection, by how they ended.",
		"result", totals.RetainedBids)
	w.labelled("ebus_adaptermux_start_handoffs_total",
		"START requests written to the adapter, by initiator.",
		"initiator", handoffs)
	w.labelled("ebus_adaptermux_responder_events_total",
		"Local responder events, by event.",
		"event", totals.ResponderEvents)
}
