package owner

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestVaillantOwnerRetainsPassiveVWZHydraulics(t *testing.T) {
	acquired := NewAcquisition(Config{}, Substrate{Registry: newTestRegistry(
		registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTLV2"},
		registry.DeviceInfo{Address: 0x76, Manufacturer: "Vaillant", DeviceID: "VWZIO"},
		registry.DeviceInfo{Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00"},
	)})
	if err := acquired.substrate.Registry.AliasAddresses(0x15, 0x10); err != nil {
		t.Fatal(err)
	}
	var sends atomic.Int32
	acquired.poller.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
		sends.Add(1)
		return nil, context.Canceled
	}

	dedup, err := engine.NewActivePassiveDeduplicator(engine.Config{Collaborator: EngineCollaborator{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dedup.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := acquired.AttachPassiveShadowProducer(ctx, dedup); err != nil {
		t.Fatal(err)
	}

	at := time.Unix(100, 0).UTC()
	reply := []byte{0x00, 0x80, 0x83, 0xf0, 0xff, 0x0e, 0xff}
	event := engine.PassiveClassifiedEvent{
		Kind: engine.PassiveClassifiedEventTransaction, FrameType: protocol.FrameTypeInitiatorTarget,
		HasRequest: true, HasResponse: true, ObservedAt: at,
		Request:  protocol.Frame{Source: 0x10, Target: 0x76, Primary: 0xb5, Secondary: 0x12, Data: []byte{0x0f, 0, 1}},
		Response: protocol.Frame{Data: reply},
	}
	unrelated := event
	unrelated.Request.Target = 0x08
	dedup.OnPassiveClassifiedEvent(unrelated)
	dedup.OnPassiveClassifiedEvent(event)
	dedup.OnPassiveClassifiedEvent(passiveBroadcastClassifiedEvent(at.Add(dedup.Budgets().PendingGraceTimeout)))

	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var entries []native.RetainedRegister
	for len(entries) == 0 {
		select {
		case <-deadline:
			t.Fatal("passive VWZ hydraulic reply was not retained")
		case <-tick.C:
			entries = acquired.RetainedRegisters(0x76)
		}
	}
	if got := acquired.RetainedRegisters(0x08); len(got) != 0 {
		t.Fatalf("retained unrelated HMU observation: %+v", got)
	}

	// Exercise the owner callback for near matches after the accepted sample.
	for _, tt := range []struct {
		name string
		edit func(*engine.PassiveClassifiedEvent)
	}{
		{"different operands", func(e *engine.PassiveClassifiedEvent) { e.Request.Data = []byte{0x0f, 0, 2} }},
		{"short reply", func(e *engine.PassiveClassifiedEvent) { e.Response.Data = reply[:6] }},
		{"different initiator", func(e *engine.PassiveClassifiedEvent) { e.Request.Source = 0x31 }},
		{"abandoned transaction", func(e *engine.PassiveClassifiedEvent) { e.Kind = engine.PassiveClassifiedEventAbandonedTransaction }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			other := event
			other.ObservedAt = at.Add(time.Second)
			tt.edit(&other)
			acquired.poller.handleAdjudicatedPassiveEvent(engine.AdjudicatedPassiveEvent{
				Event: other, Disposition: engine.DedupDispositionObservabilityOnly,
			})
			got := acquired.RetainedRegisters(0x76)
			if len(got) != 1 || !got[0].ReceivedAt.Equal(at) || !bytes.Equal(got[0].Raw, reply) {
				t.Fatalf("near match changed the retained observation: %+v", got)
			}
		})
	}

	if len(entries) != 1 {
		t.Fatalf("retained %d entries, want one", len(entries))
	}
	got := entries[0]
	wantSelector := native.RegisterSelector{Primary: 0xb5, Secondary: 0x12, Opcode: 0x0f}
	if got.Selector != wantSelector || got.Name != "heat_pump_hydraulics" || got.Level != "Hypothesis" ||
		!got.ReceivedAt.Equal(at) || !bytes.Equal(got.Raw, reply) || got.Native != nil || got.SI != nil || got.DecodeError != nil {
		t.Fatalf("retained hydraulic observation: %+v", got)
	}
	var view struct {
		Request struct {
			Qualified bool
			Fields    map[string]struct {
				State string
				Label string
				Raw   []int
			}
		}
		ReplyCandidates []struct {
			Key struct {
				Field string
			}
			Grade string
			Raw   struct {
				PhysicalReplySelection bool `json:"physical_reply_selection"`
			}
		} `json:"reply_candidates"`
	}
	if err := json.Unmarshal(got.Catalogue, &view); err != nil {
		t.Fatal(err)
	}
	output, valve := view.Request.Fields["output"], view.Request.Fields["valve"]
	if view.Request.Qualified || output.State != "Hypothesis" || len(output.Raw) != 1 || output.Raw[0] != 0 ||
		valve.State != "Hypothesis" || valve.Label != "CH" || len(valve.Raw) != 1 || valve.Raw[0] != 1 {
		t.Fatalf("candidate request: %s", got.Catalogue)
	}
	wantFields := []string{"ab19_temperature_one", "ab19_temperature_two", "ab19_input", "ab19_pressure", "ab19_backup"}
	if len(view.ReplyCandidates) != len(wantFields) {
		t.Fatalf("reply candidates: %s", got.Catalogue)
	}
	for i, field := range view.ReplyCandidates {
		if field.Key.Field != wantFields[i] || field.Grade != "Hypothesis" || field.Raw.PhysicalReplySelection {
			t.Fatalf("reply candidate %d: %+v", i, field)
		}
	}
	got.Raw[0] ^= 0xff
	if !bytes.Equal(acquired.RetainedRegisters(0x76)[0].Raw, reply) {
		t.Fatal("editing a snapshot changed the retained reply")
	}
	if n := sends.Load(); n != 0 {
		t.Fatalf("passive replay triggered %d transport sends", n)
	}
}
