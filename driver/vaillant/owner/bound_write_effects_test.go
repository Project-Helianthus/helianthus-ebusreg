package owner

import (
	"bytes"
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type writeEffects struct {
	hub   []string
	cache semanticCachePersisterSpy
}

func observeWriteEffects(p *vaillantSemanticPoller) *writeEffects {
	effects := &writeEffects{}
	hub := newPublicationHub()
	hub.observe = func(kind string, _ any) { effects.hub = append(effects.hub, kind) }
	p.publication = newVaillantSemanticPublication(newRetainedSemanticState(), hub, &effects.cache)
	return effects
}

func newWriteEffectsPoller(t *testing.T, wire *zoneWire, target byte, family string) (*vaillantSemanticPoller, context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	bus := protocol.NewBus(wire, protocol.BusConfig{}, 1)
	bus.Run(ctx)
	return &vaillantSemanticPoller{
		reg:    newTestRegistry(registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-device"}),
		source: 0x31, bus: bus, scheduler: engine.NewSemanticReadScheduler(), requestTimeout: time.Second,
		installationCtx: ctx, installationSession: &energyCatalogueSession{},
		nowFn: func() time.Time { return time.Unix(1, 0) },
	}, ctx
}

func TestBoundSystemWritePublishesConfirmedValueLikeSystemWriter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     []byte
		wantValue int
	}{
		{"confirmed", []byte{2, 0, 0x76, 0, 55, 0}, 55},
		{"mismatch", []byte{2, 0, 0x76, 0, 60, 0}, 60},
		{"unavailable", nil, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			earlier := systemWriteEffects(t, tc.reply, tc.wantValue, false)
			bound := systemWriteEffects(t, tc.reply, tc.wantValue, true)
			if !reflect.DeepEqual(bound.hub, earlier.hub) || len(bound.cache.saved) != len(earlier.cache.saved) {
				t.Fatalf("bound hub %v and %d saves, earlier hub %v and %d saves", bound.hub, len(bound.cache.saved), earlier.hub, len(earlier.cache.saved))
			}
		})
	}
}

func systemWriteEffects(t *testing.T, readback []byte, wantValue int, bound bool) *writeEffects {
	t.Helper()
	const target, field = 0x15, "installer_access_code"
	wire := &zoneWire{respond: func(frame []byte) []byte {
		switch {
		case bytes.Equal(frame, []byte{0x31, target, 0xb5, 0x24, 8, 2, 1, 0, 0, 0x76, 0, 55, 0}):
			return []byte{0}
		case bytes.Equal(frame, []byte{0x31, target, 0xb5, 0x24, 6, 2, 0, 0, 0, 0x76, 0}):
			return readback
		default:
			return nil
		}
	}}
	p, ctx := newWriteEffectsPoller(t, wire, target, "controller-720")
	initial := uint16(60)
	p.controller, p.system = target, &vaillantSystemSnapshot{Controller: target, InstallerMenuCode: &initial}
	effects := observeWriteEffects(p)
	p.publishSystem(semanticSnapshotSourceCache)
	var result vaillantConfigWriteResult
	if bound {
		witness := p.nativeDeviceWitness(target)
		selector := input.B524Selector{Opcode: 2, Register: 0x76, Operation: input.OperationRead}
		p.observeControllerWriteAccess(protocol.Frame{Source: p.source, Target: target}, selector, witness, []byte{2, 0, 0x76, 0, 60, 0})
		writer := boundControllerConfig{poller: p, target: target, authority: witness.IdentityAuthority}
		_, err := writer.SetControllerConfig(ctx, "set_system_config", nil, field, "55")
		result.Success = err == nil
		if err != nil {
			result.Error = err.Error()
		}
	} else {
		result = p.SetSystemConfig(ctx, field, "55")
	}
	view := publishedProvider(p).System()
	if result.Success != (wantValue == 55) || *p.system.InstallerMenuCode != uint16(wantValue) ||
		view == nil || view.Config.InstallerMenuCode == nil || *view.Config.InstallerMenuCode != wantValue {
		t.Fatalf("result %+v, frames %x, retained %+v, view %+v, want access code %d", result, wire.sentFrames(), p.system.InstallerMenuCode, view, wantValue)
	}
	wantSaves := 0
	if result.Success {
		wantSaves = 1
	}
	if len(effects.hub) != 0 || len(effects.cache.saved) != wantSaves {
		t.Fatalf("system hub %v and %d saves, want no hub events and %d saves", effects.hub, len(effects.cache.saved), wantSaves)
	}
	return effects
}
