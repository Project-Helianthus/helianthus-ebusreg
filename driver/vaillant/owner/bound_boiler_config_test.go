package owner

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestBoundBoilerWritePublishesConfirmedValueLikeBoilerWriter(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reply     []byte
		wantValue float64
	}{
		{"confirmed", []byte{0x0d, 0x0e, 4, 0x71, 0x03}, 55.0625},
		{"mismatch", []byte{0x0e, 4, 0x20, 0x03}, 50},
		{"unavailable", nil, 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			earlier := boilerWriteEffects(t, tc.reply, tc.wantValue, false)
			bound := boilerWriteEffects(t, tc.reply, tc.wantValue, true)
			if !slices.Equal(bound.hub, earlier.hub) || len(bound.cache.saved) != len(earlier.cache.saved) {
				t.Fatalf("bound hub %v and %d saves, earlier hub %v and %d saves", bound.hub, len(bound.cache.saved), earlier.hub, len(earlier.cache.saved))
			}
		})
	}
}

func boilerWriteEffects(t *testing.T, readback []byte, wantValue float64, bound bool) *writeEffects {
	t.Helper()
	const target, field = 0x08, "maximum_heating_flow_temperature_setpoint"
	initial := float64(50)
	wrote := false
	wire := &zoneWire{respond: func(frame []byte) []byte {
		switch {
		case bytes.Equal(frame, []byte{0x31, target, 0xb5, 9, 5, 0x0e, 0x0e, 4, 0x71, 0x03}):
			wrote = true
			return []byte{1}
		case bytes.Equal(frame, []byte{0x31, target, 0xb5, 9, 3, 0x0d, 0x0e, 4}):
			if wrote {
				return readback
			}
			return binary.LittleEndian.AppendUint16(nil, uint16(initial*16))
		default:
			return nil
		}
	}}
	p, ctx := newWriteEffectsPoller(t, wire, target, "BAI")
	p.boilerAddress, p.boiler = target, &vaillantBoilerSnapshot{FlowsetHcMaxC: &initial}
	effects := observeWriteEffects(p)
	p.publishBoilerStatus(semanticSnapshotSourceCache)
	effects.hub = nil
	var success bool
	if bound {
		methods := writeMethodRegistry{methods: make(map[semdriver.MemberID]semdriver.NativeMethod)}
		p.registerNativeDevice = func(device NativeDevice) error {
			node := semdriver.NodeRef{Bridge: "thermal.bridge", ID: device.Resource}
			if err := node.Validate(); err != nil {
				t.Fatal(err)
			}
			return native.DeclareQualifiedBoilerConfigWrites(methods, node, "test-scope", device.BoilerConfig)
		}
		p.registerNativeTarget(target, "synthetic-device", heat.Statement{GeneratorPresent: true, GeneratorSerial: "synthetic-device"}, false)
		method := methods.methods[field]
		if method == nil {
			t.Fatal("boiler node did not register the heating flow ceiling")
		}
		_, err := method(ctx, []byte("55.0625"))
		success = err == nil
	} else {
		success = p.SetBoilerConfig(ctx, field, "55.0625").Success
	}
	view := publishedProvider(p).BoilerStatus()
	if !wrote || success != (wantValue != initial) || *p.boiler.FlowsetHcMaxC != wantValue ||
		view == nil || view.Config.FlowsetHcMaxC == nil || *view.Config.FlowsetHcMaxC != wantValue {
		t.Fatalf("success %t, retained %+v, view %+v, want ceiling %v", success, p.boiler, view, wantValue)
	}
	var wantHub []string
	if success {
		wantHub = []string{"boiler"}
	}
	if !slices.Equal(effects.hub, wantHub) || len(effects.cache.saved) != len(wantHub) {
		t.Fatalf("boiler hub %v and %d saves, want %v and %d saves", effects.hub, len(effects.cache.saved), wantHub, len(wantHub))
	}
	if success && *effects.cache.saved[0].Boiler.Config.FlowsetHcMaxC != wantValue {
		t.Fatalf("saved boiler ceiling = %v, want %v", *effects.cache.saved[0].Boiler.Config.FlowsetHcMaxC, wantValue)
	}
	return effects
}
