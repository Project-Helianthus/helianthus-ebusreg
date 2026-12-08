package owner

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

func TestAcquisitionBusViewsReadTheSubstrateStores(t *testing.T) {
	cfg := engine.DefaultConfig()
	cfg.TransportConfig.Protocol = engine.TransportENS
	cfg.BroadcastListen = true
	store := engine.NewBusObservabilityStore(cfg)
	t.Cleanup(func() { _ = store.Close() })
	evidence := engine.NewIdentificationEvidenceStore(func() time.Time { return time.Unix(1, 0) })
	acquired := NewAcquisition(Config{}, Substrate{Observability: store, IdentificationEvidence: evidence})

	observer := engine.ChainBusObservers(store, evidence)
	if err := observer.OnBusEvent(protocol.BusEvent{
		Kind: protocol.BusEventAttemptComplete, Outcome: protocol.BusOutcomeSuccess,
		HasRequest: true, Request: protocol.Frame{Source: 0x71, Target: 0x15, Primary: 7, Secondary: 4},
		HasResponse: true, Response: protocol.Frame{Data: []byte{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}

	store.OnPassiveClassifiedEvent(engine.PassiveClassifiedEvent{
		Kind: engine.PassiveClassifiedEventTransaction, ObservedAt: time.Now().UTC(),
		HasRequest:  true,
		Request:     protocol.Frame{Source: 0x10, Target: 0x08, Primary: 7, Secondary: 4},
		HasResponse: true, Response: protocol.Frame{Data: []byte{1, 0}},
	})
	snapshot := store.Snapshot()
	if len(snapshot.Messages) != 2 || len(snapshot.Periodicity) != 1 {
		t.Fatal("synthetic messages and periodicity were not retained")
	}
	if got := acquired.BusSnapshot(); !reflect.DeepEqual(got, snapshot) {
		t.Fatal("bus snapshot differs from the engine store")
	}
	if got := acquired.BusMessages(); !reflect.DeepEqual(got, snapshot.Messages) {
		t.Fatal("bus messages differ from the engine store")
	}
	if got := acquired.BusPeriodicity(); !reflect.DeepEqual(got, snapshot.Periodicity) {
		t.Fatal("bus periodicity differs from the engine store")
	}
	if got := acquired.BusProtocolSpecimens("0704"); len(got) != 1 || !reflect.DeepEqual(got, store.ProtocolSpecimens("0704")) {
		t.Fatal("bus specimens differ from the engine store")
	}
	if got := acquired.BusMetrics(); got != store.RenderPrometheus() {
		t.Fatal("bus metrics differ from the engine store")
	}
	saved := acquired.BusIdentificationEvidence()
	if len(saved.Exchanges) != 1 || !reflect.DeepEqual(saved, evidence.Snapshot()) {
		t.Fatal("identification snapshot differs from the engine store")
	}
	saved.Exchanges[0].Request[0] = 0
	if got := acquired.BusIdentificationEvidence().Exchanges[0]; !bytes.Equal(got.Request, []byte{0x71, 0x15, 7, 4, 0}) {
		t.Fatal("changing the returned request changed retained evidence")
	}
}
