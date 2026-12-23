package driver

import (
	"context"
	"io"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/adaptermux"
	"github.com/Project-Helianthus/helianthus-ebusgo/transport"
)

// Every field and key has its own value, so a total that the view drops or swaps shows.
func TestAdapterDiagnosticsReportEachBusTotal(t *testing.T) {
	factory := NewFactory()
	planInstance(t, factory, "primary", 0x31, time.Hour)
	views := requireAdapterDiagnostics(t, factory, "primary")
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), busTotals(0))
	assertBusTotals(t, AdapterDiagnostics{}.CumulativeActiveTxnSnapshot(), busTotals(0))

	factory.adapterCarries["primary"].Retire(retiredBusTotals(1, "1"))
	first := views.CumulativeActiveTxnSnapshot()
	assertBusTotals(t, first, busTotals(1))

	// The maps belong to the caller.
	first.SessionDiscontinuities["gateway"] = 1000
	first.ContendedSelections["gateway"] = 1000
	first.RetainedBids["granted"] = 1000
	first.StartHandoffs[0x10] = 1000
	first.ResponderEvents["late"] = 1000
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), busTotals(1))

	factory.adapterCarries["primary"].Retire(retiredBusTotals(2, "2"))
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), busTotals(3))

	// A replacement that counted nothing lowers nothing.
	factory.adapterCarries["primary"].Retire(newAdapterRetirement(adaptermux.ActiveTxnSnapshot{}))
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), busTotals(3))
}

func TestAdapterDiagnosticsBusTotalsSurviveAReplacedGeneration(t *testing.T) {
	factory := NewFactory()
	first, peer := constructAdapterViewFixture(t, factory, "primary", false)
	views := requireAdapterDiagnostics(t, factory, "primary")
	// Earlier generations counted every total, so that none of them is zero below.
	factory.adapterCarries["primary"].Retire(retiredBusTotals(1, "earlier"))
	startSteppedPassFixtureWithoutCleanup(t, first, newIndexedSession(first.key))
	t.Cleanup(func() { first.Stop(context.Background()) })

	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })
	if first.adapterMux.AddSession(server) == 0 {
		t.Fatal("external session was refused")
	}
	go func() { _, _ = io.Copy(io.Discard, client) }()
	for _, command := range []byte{0x07, 0x06, 0x06} { // one STAGE and two BEGIN without a slot
		frame := transport.EncodeENH(transport.ENHCommand(command), 0x01)
		if _, err := client.Write(frame[:]); err != nil {
			t.Fatal(err)
		}
	}
	// One hand-off and one adapter reset. This instance has no passive consumer, so it counts no passive boundary.
	endAdapterViewTransaction(t, first, peer(), 0x31, 0x08)

	// A reset counts the boundary of the external session after the one of "gateway", so wait for both.
	before := awaitBusTotals(t, views, "live totals", func(totals AdapterTxnSnapshot) bool {
		return totals.ResponderEvents["stale"] == 15 &&
			totals.SessionDiscontinuities["gateway"] == 2 && totals.SessionDiscontinuities["1"] == 1
	})
	want := busTotals(1)
	want.SessionDiscontinuities = map[string]uint64{"gateway": 2, "passive": 2, "1": 1}
	want.StartHandoffs[0x31]++
	want.ResponderEvents["stage_discard"]++
	want.ResponderEvents["stale"] += 2
	assertBusTotals(t, before, want)

	if err := peer().Close(); err != nil {
		t.Fatal(err)
	}
	lost := awaitBusTotals(t, views, "boundaries of the lost connection", func(totals AdapterTxnSnapshot) bool {
		return totals.SessionDiscontinuities["gateway"] == 3 && totals.SessionDiscontinuities["1"] == 2
	})
	assertNoBusTotalDown(t, before, lost)
	if report := first.Stop(context.Background()); !report.Confirmed {
		t.Fatalf("stop: %+v", report)
	}

	// Without a running adapter the last totals are returned; the external session ended with its generation.
	want.SessionDiscontinuities = map[string]uint64{"gateway": 3, "passive": 2}
	stopped := views.CumulativeActiveTxnSnapshot()
	assertNoBusTotalDown(t, lost, stopped)
	assertBusTotals(t, stopped, want)

	next, nextPeer := constructAdapterViewFixture(t, factory, "primary", false)
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), want)
	startSteppedPassFixture(t, next, newIndexedSession(next.key))
	nextPeer()
	want.UpstreamReconnects++
	replaced := views.CumulativeActiveTxnSnapshot()
	assertNoBusTotalDown(t, stopped, replaced)
	assertBusTotals(t, replaced, want)

	assertSubstrateStop(t, next)
	assertBusTotals(t, views.CumulativeActiveTxnSnapshot(), want)
}

// adapterRetirement is a generation that ends with the given snapshot. The multiplexer it embeds never started.
type adapterRetirement struct {
	*adaptermux.Mux
	snapshot adaptermux.ActiveTxnSnapshot
}

func (r adapterRetirement) ActiveTxnSnapshot() adaptermux.ActiveTxnSnapshot { return r.snapshot }

func newAdapterRetirement(snapshot adaptermux.ActiveTxnSnapshot) adapterRetirement {
	return adapterRetirement{Mux: adaptermux.New(adaptermux.Config{}), snapshot: snapshot}
}

// retiredBusTotals is the final snapshot of a generation with one external session.
func retiredBusTotals(scale uint64, session string) adapterRetirement {
	return newAdapterRetirement(adaptermux.ActiveTxnSnapshot{
		SessionDiscontinuities:         map[string]uint64{"gateway": 1 * scale, "passive": 2 * scale, session: 3 * scale},
		UpstreamReconnects:             4 * scale,
		ContendedSelectionsGatewayWon:  5 * scale,
		ContendedSelectionsExternalWon: 6 * scale,
		RetainedBidsGranted:            7 * scale,
		RetainedBidsNotGranted:         8 * scale,
		StartHandoffs:                  map[byte]uint64{0x10: 9 * scale, 0x31: 10 * scale},
		Responder: adaptermux.ResponderDiag{
			Late: 11 * scale, StageDiscard: 12 * scale, Stale: 13 * scale, WindowSend: 14 * scale,
			Nack: 15 * scale, Retransmit: 16 * scale, Competing: 17 * scale,
		},
	})
}

// busTotals holds the bus totals after retirements whose scales add up to scale. Scale zero is a factory that
// counted nothing: the labelled totals are present and the session and initiator maps are empty.
func busTotals(scale uint64) AdapterTxnSnapshot {
	totals := AdapterTxnSnapshot{
		SessionDiscontinuities: map[string]uint64{},
		UpstreamReconnects:     4 * scale,
		ContendedSelections:    map[string]uint64{"gateway": 5 * scale, "external": 6 * scale},
		RetainedBids:           map[string]uint64{"granted": 7 * scale, "not_granted": 8 * scale},
		StartHandoffs:          map[byte]uint64{},
		ResponderEvents: map[string]uint64{
			"late": 11 * scale, "stage_discard": 12 * scale, "stale": 13 * scale, "window_send": 14 * scale,
			"nack": 15 * scale, "retransmit": 16 * scale, "competing": 17 * scale,
		},
	}
	if scale > 0 {
		totals.SessionDiscontinuities = map[string]uint64{"gateway": 1 * scale, "passive": 2 * scale}
		totals.StartHandoffs = map[byte]uint64{0x10: 9 * scale, 0x31: 10 * scale}
	}
	return totals
}

// busTotalsOf keeps the bus totals of a snapshot and drops its other fields.
func busTotalsOf(snapshot AdapterTxnSnapshot) AdapterTxnSnapshot {
	return AdapterTxnSnapshot{
		SessionDiscontinuities: snapshot.SessionDiscontinuities,
		UpstreamReconnects:     snapshot.UpstreamReconnects,
		ContendedSelections:    snapshot.ContendedSelections,
		RetainedBids:           snapshot.RetainedBids,
		StartHandoffs:          snapshot.StartHandoffs,
		ResponderEvents:        snapshot.ResponderEvents,
	}
}

func assertBusTotals(t *testing.T, got, want AdapterTxnSnapshot) {
	t.Helper()
	if !reflect.DeepEqual(busTotalsOf(got), want) {
		t.Fatalf("bus totals = %+v\nwant %+v", busTotalsOf(got), want)
	}
}

// assertNoBusTotalDown compares every total. The entry of an external session is not a lifetime total: it ends
// with its session, so only the entries of "gateway" and "passive" are compared for the sessions.
func assertNoBusTotalDown(t *testing.T, before, after AdapterTxnSnapshot) {
	t.Helper()
	down := after.UpstreamReconnects < before.UpstreamReconnects
	for _, session := range []string{"gateway", "passive"} {
		down = down || after.SessionDiscontinuities[session] < before.SessionDiscontinuities[session]
	}
	for winner, count := range before.ContendedSelections {
		down = down || after.ContendedSelections[winner] < count
	}
	for result, count := range before.RetainedBids {
		down = down || after.RetainedBids[result] < count
	}
	for initiator, count := range before.StartHandoffs {
		down = down || after.StartHandoffs[initiator] < count
	}
	for event, count := range before.ResponderEvents {
		down = down || after.ResponderEvents[event] < count
	}
	if down {
		t.Fatalf("a total went down: before %+v\nafter %+v", busTotalsOf(before), busTotalsOf(after))
	}
}

func awaitBusTotals(t *testing.T, views AdapterDiagnostics, what string, done func(AdapterTxnSnapshot) bool) AdapterTxnSnapshot {
	t.Helper()
	var totals AdapterTxnSnapshot
	waitSubstrate(t, what, func() bool {
		totals = views.CumulativeActiveTxnSnapshot()
		return done(totals)
	})
	return totals
}
