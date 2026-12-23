package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux/v8classifier"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

const adapterDirectDocument = `{"protocol":"adapter-direct","address":"127.0.0.1:1","scan_source":49}`

// The families of an adapter-direct key that counted nothing: HELP and TYPE of each, and a zero for each
// fixed label value. Endings by reason and hand-offs by initiator have no sample yet.
var uncountedAdapterSamples = []string{
	`ebus_adaptermux_syn_suppressed_pre_echo_total 0`,
	`ebus_adaptermux_syn_seen_during_grant_window_total 0`,
	`ebus_adaptermux_syn_seen_while_inter_write_empty_total 0`,
	`ebus_adaptermux_syn_suppressed_between_writes_total 0`,
	`ebus_adaptermux_syn_seen_after_transport_window_expired_total 0`,
	`ebus_adaptermux_escape_pair_verify_failures_total{step="lead"} 0`,
	`ebus_adaptermux_escape_pair_verify_failures_total{step="suffix"} 0`,
	`ebus_adaptermux_stale_active_bytes_discarded_total 0`,
	`ebus_adaptermux_inter_write_drained_bytes_total 0`,
	`ebus_adaptermux_foreign_initiator_releases_total 0`,
	`ebus_adaptermux_active_arbitration_held 0`,
	`ebus_adaptermux_session_discontinuities_total{session="gateway"} 0`,
	`ebus_adaptermux_session_discontinuities_total{session="passive"} 0`,
	`ebus_adaptermux_upstream_reconnects_total 0`,
	`ebus_adaptermux_contended_selections_total{winner="external"} 0`,
	`ebus_adaptermux_contended_selections_total{winner="gateway"} 0`,
	`ebus_adaptermux_retained_bids_total{result="granted"} 0`,
	`ebus_adaptermux_retained_bids_total{result="not_granted"} 0`,
	`ebus_adaptermux_responder_events_total{event="competing"} 0`,
	`ebus_adaptermux_responder_events_total{event="late"} 0`,
	`ebus_adaptermux_responder_events_total{event="nack"} 0`,
	`ebus_adaptermux_responder_events_total{event="retransmit"} 0`,
	`ebus_adaptermux_responder_events_total{event="stage_discard"} 0`,
	`ebus_adaptermux_responder_events_total{event="stale"} 0`,
	`ebus_adaptermux_responder_events_total{event="window_send"} 0`,
}

// knownAdapterTotals gives every written total its own value. The entry of external session 7 ends with
// its generation.
func knownAdapterTotals() adapterRetirement {
	return newAdapterRetirement(adaptermux.ActiveTxnSnapshot{
		SynSuppressedPreEcho: 101, SynSeenDuringGrantWindow: 102, SynSeenWhileInterWriteEmpty: 103,
		SynSuppressedBetweenWrites: 104, SynSeenAfterTransportWindowExpired: 105,
		EscapePairLeadFailures: 106, EscapePairSuffixFailures: 107,
		InactiveReasonCounts: map[adaptermux.ActiveTxnInactiveReason]uint64{
			adaptermux.ReasonTransactionDone: 108, adaptermux.ReasonReset: 109, adaptermux.ReasonMaxOwnership: 110,
		},
		StaleActiveBytesDiscarded: 111, InterWriteDrainTotal: 112, ForeignInitiatorReleases: 113,
		SessionDiscontinuities:        map[string]uint64{"gateway": 201, "passive": 202, "7": 203},
		UpstreamReconnects:            204,
		ContendedSelectionsGatewayWon: 205, ContendedSelectionsExternalWon: 206,
		RetainedBidsGranted: 207, RetainedBidsNotGranted: 208,
		StartHandoffs: map[byte]uint64{0x71: 209, 0x03: 210, 0x1f: 211},
		Responder: adaptermux.ResponderDiag{
			Late: 212, StageDiscard: 213, Stale: 214, WindowSend: 215, Nack: 216, Retransmit: 217, Competing: 218,
		},
	})
}

// The existing families of the expected text were written by the writer of the host that produced them
// before the driver did, from the same totals.
func expectedAdapterText(t *testing.T) string {
	t.Helper()
	want, err := os.ReadFile("testdata/adapter_metrics.prom")
	if err != nil {
		t.Fatal(err)
	}
	return string(want)
}

// retireKnownAdapterTotals ends a generation with the known totals, as the transport closer does.
func retireKnownAdapterTotals(factory *Factory, key semdriver.InstanceKey) {
	generation := knownAdapterTotals()
	factory.adapterCarries[key].Retire(generation)
	factory.adapterSyn[key].retire(generation.Mux, generation.snapshot)
	factory.adapterSyn[key].retire(generation.Mux, generation.snapshot) // A generation counts once.
}

func planAdapterMetricsKey(t *testing.T, factory *Factory, key, transportDocument string) []semdriver.InstancePlan {
	t.Helper()
	plans, err := factory.Plan(semdriver.Config{
		Instance: key, Enabled: true, Options: json.RawMessage(`{"scan":false}`),
		Transport: json.RawMessage(transportDocument),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("Plan(%s) = %v, %v", transportDocument, plans, err)
	}
	return plans
}

func requireBusMetrics(t *testing.T, factory *Factory, key string) string {
	t.Helper()
	got, err := factory.BusMetrics(key)
	if err != nil {
		t.Fatalf("BusMetrics(%q): %v", key, err)
	}
	return got
}

func assertMetricsText(t *testing.T, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	gotLines, wantLines := strings.Split(got, "\n"), strings.Split(want, "\n")
	for index := range min(len(gotLines), len(wantLines)) {
		if gotLines[index] != wantLines[index] {
			t.Fatalf("metrics line %d = %q\nwant %q", index+1, gotLines[index], wantLines[index])
		}
	}
	t.Fatalf("metrics have %d lines, want %d", len(gotLines), len(wantLines))
}

func assertUncountedAdapterText(t *testing.T, got string) {
	t.Helper()
	var samples, help, types []string
	for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "# HELP "):
			help = append(help, strings.Fields(line)[2])
		case strings.HasPrefix(line, "# TYPE "):
			types = append(types, strings.Fields(line)[2])
		default:
			samples = append(samples, line)
		}
	}
	assertMetricsText(t, strings.Join(samples, "\n"), strings.Join(uncountedAdapterSamples, "\n"))
	var families []string
	for _, line := range strings.Split(expectedAdapterText(t), "\n") {
		if name, ok := strings.CutPrefix(line, "# TYPE "); ok {
			families = append(families, strings.Fields(name)[0])
		}
	}
	assertMetricsText(t, strings.Join(help, "\n"), strings.Join(families, "\n"))
	assertMetricsText(t, strings.Join(types, "\n"), strings.Join(families, "\n"))
}

func TestFactoryBusMetricsWritesTheAdapterFamiliesOfAPlannedKey(t *testing.T) {
	factory := NewFactory()
	planAdapterMetricsKey(t, factory, "primary", adapterDirectDocument)
	planAdapterMetricsKey(t, factory, "secondary", adapterDirectDocument)
	assertUncountedAdapterText(t, requireBusMetrics(t, factory, "primary"))

	retireKnownAdapterTotals(factory, "primary")
	assertMetricsText(t, requireBusMetrics(t, factory, "primary"), expectedAdapterText(t))
	// Each key has its own totals.
	assertUncountedAdapterText(t, requireBusMetrics(t, factory, "secondary"))
}

func TestAdapterMetricsWriterOrdersAndEscapesLabelValues(t *testing.T) {
	var w adapterMetricsWriter
	w.writeBusAccessFamilies(AdapterTxnSnapshot{
		SessionDiscontinuities: map[string]uint64{"passive": 1, "2": 2, "gateway": 3, "10": 4},
		StartHandoffs:          map[byte]uint64{0xf1: 5, 0x00: 6, 0x10: 7},
		ResponderEvents:        map[string]uint64{"a\\b\"c\nd": 8},
	})
	var got []string
	for _, line := range strings.Split(w.String(), "\n") {
		if strings.Contains(line, "{") && !strings.HasPrefix(line, "#") {
			got = append(got, line)
		}
	}
	assertMetricsText(t, strings.Join(got, "\n"), strings.Join([]string{
		`ebus_adaptermux_session_discontinuities_total{session="10"} 4`,
		`ebus_adaptermux_session_discontinuities_total{session="2"} 2`,
		`ebus_adaptermux_session_discontinuities_total{session="gateway"} 3`,
		`ebus_adaptermux_session_discontinuities_total{session="passive"} 1`,
		`ebus_adaptermux_start_handoffs_total{initiator="0x00"} 6`,
		`ebus_adaptermux_start_handoffs_total{initiator="0x10"} 7`,
		`ebus_adaptermux_start_handoffs_total{initiator="0xf1"} 5`,
		`ebus_adaptermux_responder_events_total{event="a\\b\"c\nd"} 8`,
	}, "\n"))
}

// The multiplexer is selected by the resolved endpoint, as at open: not by the protocol name alone.
func TestFactoryBusMetricsSelectsTheAdapterFamiliesByTransport(t *testing.T) {
	for _, tc := range []struct {
		name, transport string
		adapter         bool
	}{
		{"adapter-direct", adapterDirectDocument, true},
		{"adapter-direct-ens", `{"protocol":"adapter-direct-ens","address":"127.0.0.1:1"}`, true},
		{"adapter-direct endpoint", `{"protocol":"enh","address":"adapter-direct://127.0.0.1:1"}`, true},
		{"serial device", `{"protocol":"enh","address":"/dev/synthetic-adapter"}`, true},
		{"enh", `{"protocol":"enh","address":"127.0.0.1:1"}`, false},
		{"ens", `{"protocol":"ens","address":"127.0.0.1:1"}`, false},
		{"udp-plain", `{"protocol":"udp-plain","address":"127.0.0.1:1"}`, false},
		{"tcp-plain", `{"protocol":"tcp-plain","address":"127.0.0.1:1"}`, false},
		{"ebusd-tcp", `{"protocol":"ebusd-tcp","address":"127.0.0.1:1"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := NewFactory()
			planAdapterMetricsKey(t, factory, "planned", tc.transport)
			got, err := factory.BusMetrics("planned")
			if tc.adapter {
				if err != nil {
					t.Fatal(err)
				}
				assertUncountedAdapterText(t, got)
				return
			}
			if got != "" || err == nil || !strings.Contains(err.Error(), "was not constructed") {
				t.Fatalf("BusMetrics = %q, %v, want the error of a key without an instance", got, err)
			}
		})
	}
	var none *Factory
	for _, factory := range []*Factory{none, NewFactory()} {
		if got, err := factory.BusMetrics("unknown"); got != "" || err == nil || !strings.Contains(err.Error(), "was not constructed") {
			t.Fatalf("unknown key = %q, %v", got, err)
		}
	}
}

func assertRunningAdapterText(t *testing.T, built *instance) string {
	t.Helper()
	factory, key := built.factory, string(built.key)
	engineText := built.substrate.Observability.RenderPrometheus()
	got := requireBusMetrics(t, factory, key)
	adapterText, ok := strings.CutPrefix(got, engineText)
	if engineText == "" || !ok || !strings.HasPrefix(adapterText, "# HELP ebus_adaptermux_") {
		t.Fatalf("metrics of the running instance are not the engine text followed by the adapter families:\n%s", got)
	}
	if strings.Contains(engineText, "ebus_adaptermux_") {
		t.Fatal("the engine text writes an adapter family itself")
	}
	return adapterText
}

func TestFactoryBusMetricsKeepAdapterTotalsAcrossStopAndReplacement(t *testing.T) {
	t.Setenv(v8classifier.EnvVarName, "off")
	factory := NewFactory()
	first, peer := constructAdapterViewFixture(t, factory, "primary", false)
	retireKnownAdapterTotals(factory, "primary")
	// Constructed and not yet started: the adapter families alone.
	assertMetricsText(t, requireBusMetrics(t, factory, "primary"), expectedAdapterText(t))
	startSteppedPassFixtureWithoutCleanup(t, first, newIndexedSession(first.key))
	t.Cleanup(func() { first.Stop(context.Background()) })
	endAdapterViewTransaction(t, first, peer(), 0x31, 0x08)
	running := assertRunningAdapterText(t, first)
	for _, line := range []string{
		`ebus_adaptermux_transaction_endings_total{reason="reset"} 110`,
		`ebus_adaptermux_start_handoffs_total{initiator="0x31"} 1`,
		`ebus_adaptermux_start_handoffs_total{initiator="0x71"} 209`,
	} {
		if !strings.Contains(running, line+"\n") {
			t.Fatalf("running totals lack %q:\n%s", line, running)
		}
	}
	if report := first.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}
	stopped := requireBusMetrics(t, factory, "primary")
	if !strings.HasPrefix(stopped, "# HELP ebus_adaptermux_") || !strings.Contains(stopped, `{initiator="0x31"} 1`+"\n") {
		t.Fatalf("stopped instance did not write its adapter families alone:\n%s", stopped)
	}

	next, _ := constructAdapterViewFixture(t, factory, "primary", false)
	assertMetricsText(t, requireBusMetrics(t, factory, "primary"), stopped)
	startSteppedPassFixture(t, next, newIndexedSession(next.key))
	replaced := assertRunningAdapterText(t, next)
	if !strings.Contains(replaced, `{initiator="0x31"} 1`+"\n") || !strings.Contains(replaced, `{reason="reset"} 110`+"\n") {
		t.Fatalf("replacement lost the totals:\n%s", replaced)
	}
}

// A running instance is judged by the transport it runs with; a key that is not running by its latest plan.
func TestFactoryBusMetricsFollowTheRunningTransport(t *testing.T) {
	const owned = `{"protocol":"enh","address":"127.0.0.1:1","scan_source":49}`
	factory := NewFactory()
	built, _ := constructAdapterViewFixture(t, factory, "primary", false)
	startSteppedPassFixtureWithoutCleanup(t, built, newIndexedSession(built.key))
	t.Cleanup(func() { built.Stop(context.Background()) })
	planAdapterMetricsKey(t, factory, "primary", owned)
	assertRunningAdapterText(t, built)
	if report := built.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}
	if got, err := factory.BusMetrics("primary"); got != "" || err == nil || !strings.Contains(err.Error(), "is not running") {
		t.Fatalf("stopped key planned on another transport = %q, %v", got, err)
	}

	other := startOwnedSubstrateFixture(t, factory, "other", ownedSubstrateDocument, "")
	planAdapterMetricsKey(t, factory, "other", adapterDirectDocument)
	assertMetricsText(t, requireBusMetrics(t, factory, "other"), other.substrate.Observability.RenderPrometheus())
}

// The SYN counters are not in the transport library's carry. Nothing reads the totals between the count and
// the stop, so only the closed generation can provide it.
func TestFactoryBusMetricsKeepTheSynCountersOfAClosedGeneration(t *testing.T) {
	factory := NewFactory()
	first, peer := constructAdapterViewFixture(t, factory, "primary", false)
	startSteppedPassFixtureWithoutCleanup(t, first, newIndexedSession(first.key))
	t.Cleanup(func() { first.Stop(context.Background()) })
	conn := peer()
	grantAdapterViewArbitration(t, first, conn, 0x31)
	// One byte is written and echoed, a second one is written; the SYN arrives before its echo.
	var request [2]byte
	for index, symbol := range []byte{0x08, 0xB5} {
		if n, err := first.substrate.Transport.Write([]byte{symbol}); err != nil || n != 1 {
			t.Fatalf("adapter write = %d, %v", n, err)
		}
		if _, err := io.ReadFull(conn, request[:]); err != nil {
			t.Fatal(err)
		}
		if index > 0 {
			break
		}
		writeAdapterViewEvent(t, conn, transport.EncodeENH(transport.ENHResReceived, symbol))
		if got, err := first.substrate.Transport.ReadByte(); err != nil || got != symbol {
			t.Fatalf("adapter echo = %02x, %v, want %02x", got, err, symbol)
		}
	}
	writeAdapterViewEvent(t, conn, transport.EncodeENH(transport.ENHResReceived, 0xAA))
	var counted adaptermux.ActiveTxnSnapshot
	waitSubstrate(t, "SYN between two written bytes", func() bool {
		counted = first.adapterMux.ActiveTxnSnapshot()
		return counted.SynSuppressedPreEcho > 0
	})
	if report := first.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}
	line := fmt.Sprintf("\nebus_adaptermux_syn_suppressed_pre_echo_total %d\n", counted.SynSuppressedPreEcho)
	if got := requireBusMetrics(t, factory, "primary"); !strings.Contains(got, line) {
		t.Fatalf("stopped instance lacks %q:\n%s", line, got)
	}
}

// Every SYN counter adds up over generations and is never lowered.
func TestAdapterSynCountersAddUpAcrossGenerations(t *testing.T) {
	var carry adapterSynCarry
	first, second := adaptermux.New(adaptermux.Config{}), adaptermux.New(adaptermux.Config{})
	carry.retire(first, knownAdapterTotals().snapshot)
	carry.retire(second, knownAdapterTotals().snapshot)
	want := adapterSynCounts{202, 204, 206, 210, 208}
	for _, mux := range []*adaptermux.Mux{nil, second, adaptermux.New(adaptermux.Config{})} {
		// The live snapshot of the retired generation does not count again.
		live := adaptermux.ActiveTxnSnapshot{}
		if mux == second {
			live = knownAdapterTotals().snapshot
		}
		if got := carry.total(mux, live); got != want {
			t.Fatalf("totals = %v, want %v", got, want)
		}
	}
}

// The adapter answers every START with its grant and then a second grant that nothing asked for. The
// multiplexer resets the link of the first generation once and then holds active arbitration on the next one.
func TestFactoryBusMetricsReportAnArbitrationHold(t *testing.T) {
	factory := NewFactory()
	held := func() bool {
		return strings.Contains(requireBusMetrics(t, factory, "primary"), "\nebus_adaptermux_active_arbitration_held 1\n")
	}
	first, firstPeer := constructAdapterViewFixture(t, factory, "primary", false)
	startSteppedPassFixtureWithoutCleanup(t, first, newIndexedSession(first.key))
	t.Cleanup(func() { first.Stop(context.Background()) })
	linkLost := answerWithForeignGrants(t, first, firstPeer())
	waitStartupSignal(t, linkLost, "link reset of the synthetic adapter")
	if held() {
		t.Fatal("the link reset already reported a hold")
	}
	first.Stop(context.Background())

	next, nextPeer := constructAdapterViewFixture(t, factory, "primary", false)
	startSteppedPassFixture(t, next, newIndexedSession(next.key))
	answerWithForeignGrants(t, next, nextPeer())
	waitSubstrate(t, "arbitration hold", held)
}

// answerWithForeignGrants asks for arbitration again and again and answers as described above. The
// returned channel is closed when the multiplexer closes the connection.
func answerWithForeignGrants(t *testing.T, built *instance, conn net.Conn) <-chan struct{} {
	t.Helper()
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	stop, lost, asked, ticked := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	replies := make(chan [2]byte, 16)
	go func() {
		defer close(lost)
		var request [2]byte
		for {
			if _, err := io.ReadFull(conn, request[:]); err != nil {
				return
			}
			if request != transport.EncodeENH(transport.ENHReqStart, 0x31) {
				continue
			}
			for _, reply := range [][2]byte{
				transport.EncodeENH(transport.ENHResStarted, 0x31),
				transport.EncodeENH(transport.ENHResStarted, 0x10),
			} {
				select {
				case replies <- reply:
				case <-stop:
					return
				}
			}
		}
	}()
	go func() {
		defer close(ticked)
		writeAdapterReplies(conn, replies, stop)
	}()
	starter := built.substrate.Transport.(interface{ StartArbitration(byte) error })
	go func() {
		defer close(asked)
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				_ = starter.StartArbitration(0x31)
			}
		}
	}()
	t.Cleanup(func() {
		close(stop)
		_ = conn.Close()
		for _, done := range []<-chan struct{}{lost, asked, ticked} {
			waitStartupSignal(t, done, "synthetic adapter")
		}
	})
	return lost
}

// writeAdapterReplies is the only writer of the connection: replies, and the SYNs that open each selection.
func writeAdapterReplies(conn net.Conn, replies <-chan [2]byte, stop <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var frame [2]byte
		select {
		case <-stop:
			return
		case frame = <-replies:
		case <-ticker.C:
			frame = transport.EncodeENH(transport.ENHResReceived, 0xAA)
		}
		if _, err := conn.Write(frame[:]); err != nil {
			return
		}
	}
}
