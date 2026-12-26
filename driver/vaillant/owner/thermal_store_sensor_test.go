package owner

import (
	"context"
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// The registers reach the committed graph of a real host through state reads
// of 00/009D and 00/009E and idle sweep reads of 03/0001. Each case exercises
// 00/009F and 00/00A0 separately through the idle sweep and live B524 reads.
//
// Fields of a published value, and the production mutation each case catches:
//   - register: a read path without a decoder for one sensor register, or a
//     sensor bound to the other store.
//   - value: a sensor without a reading still creating its store.
//   - cooling code: a code without a token published.
func TestStoreSensorsAndCoolingModeReachTheHost(t *testing.T) {
	missing := math.Float32bits(float32(math.NaN()))
	connected := func(value float32) uint32 { return math.Float32bits(value) }
	for _, tc := range []struct {
		name    string
		sensors map[uint16]uint32
		cooling byte
		facts   map[semreg.DefinitionID][]semreg.Decimal
		stores  int
		mode    string
	}{
		{
			name: "all sensors", cooling: 1, mode: "auto", stores: 2,
			sensors: map[uint16]uint32{0x009D: connected(55.5), 0x009E: connected(40.25), 0x009F: connected(48), 0x00A0: connected(32.5)},
			facts: map[semreg.DefinitionID][]semreg.Decimal{
				"thermal.measurement.store_top_temperature":    {{Coefficient: "32115", Exponent10: -2}, {Coefficient: "32865", Exponent10: -2}},
				"thermal.measurement.store_bottom_temperature": {{Coefficient: "30565", Exponent10: -2}, {Coefficient: "3134", Exponent10: -1}},
			},
		},
		{
			name: "buffer only", cooling: 0, mode: "off", stores: 1,
			sensors: map[uint16]uint32{0x009D: missing, 0x009E: missing, 0x009F: connected(48), 0x00A0: missing},
			facts: map[semreg.DefinitionID][]semreg.Decimal{
				"thermal.measurement.store_top_temperature": {{Coefficient: "32115", Exponent10: -2}},
			},
		},
		{
			name: "no sensor", cooling: 2,
			sensors: map[uint16]uint32{0x009D: missing, 0x009E: missing, 0x009F: missing, 0x00A0: missing},
		},
	} {
		for _, path := range []struct {
			name       string
			liveBuffer bool
		}{{name: "idle sweep"}, {name: "live B524", liveBuffer: true}} {
			t.Run(tc.name+"/"+path.name, func(t *testing.T) {
				ctx := context.Background()
				const controller, source, zone = byte(0x15), byte(0x31), byte(1)
				at := time.Unix(100, 0)
				poller := &vaillantSemanticPoller{
					controller: controller, source: source, scheduler: engine.NewSemanticReadScheduler(),
					tasks:       newSemanticTaskScheduler(),
					dhwStaleTTL: DefaultSemanticDHWStaleTTL, nowFn: func() time.Time { return at },
					pauseFn: func(context.Context, time.Duration) bool { return true },
					zones:   map[byte]*vaillantZoneSnapshot{zone: {Instance: zone, Present: true}},
					reg: newTestRegistry(registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant",
						DeviceID: "controller-720", SerialNumber: "synthetic-controller"}),
					thermalGraph: &diagnosticThermalPublisher{t: t, base: &heat.Publisher{}},
				}
				poller.sendFrameFn = func(_ context.Context, request protocol.Frame) (*protocol.Frame, error) {
					group, instance := request.Data[2], request.Data[3]
					register := binary.LittleEndian.Uint16(request.Data[4:])
					header := []byte{1, group, byte(register), byte(register >> 8)}
					if group == localZones.group && instance == zone && register == zoneTargetTemp {
						return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(header, connected(20))}, nil
					}
					if group == localZones.group && register == 0x0001 {
						return &protocol.Frame{Data: append(header, tc.cooling, 0)}, nil
					}
					return &protocol.Frame{Data: binary.LittleEndian.AppendUint32(header, tc.sensors[register])}, nil
				}
				factory := &zoneTestFactory{poller: poller, started: make(chan semdriver.Session, 1)}
				factory.acquire = func(ctx context.Context) {
					poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, zone, zoneTargetTemp)
					for _, register := range []uint16{0x009D, 0x009E} {
						poller.readB524Float32LE(ctx, localRegulator.opcode, localRegulator.group, regulatorInstance, register)
					}
					rows := native.RegisterSweep("controller", "controller-720", map[native.RegisterGroup][]byte{{Opcode: 2, Group: 3}: {zone}}, nil)
					for _, key := range []struct {
						group    byte
						register uint16
					}{{localRegulator.group, 0x009F}, {localRegulator.group, 0x00A0}, {localZones.group, 0x0001}} {
						if path.liveBuffer && key.group == localRegulator.group {
							poller.readB524ValueLive(ctx, localRegulator.opcode, key.group, regulatorInstance, key.register)
							continue
						}
						index := slices.IndexFunc(rows, func(row native.RegisterRead) bool {
							return row.Selector.Group == key.group && row.Selector.Register == key.register
						})
						if index < 0 {
							t.Errorf("the sweep does not read %02x/%04x", key.group, key.register)
							return
						}
						if !poller.sweepRegister(ctx, sweepKey{target: controller, RegisterSelector: rows[index].Selector}, rows[index]) {
							t.Errorf("the sweep did not run for %02x/%04x", key.group, key.register)
							return
						}
					}
				}
				session, _ := startThermalTestHost(t, ctx, life.Installation{
					Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
					Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
				}, factory)
				snapshot := captureThermalGraph(t, ctx, session)

				stores := 0
				for _, resource := range snapshot.Resources {
					if resource.Kind == "resource.thermal_store" {
						stores++
					}
				}
				if stores != tc.stores {
					t.Fatalf("%d stores, want %d", stores, tc.stores)
				}
				got := map[semreg.DefinitionID][]semreg.Decimal{}
				mode := ""
				for _, envelope := range snapshot.Facts {
					for _, fact := range envelope.Candidates {
						switch fact.Key.FactID {
						case "thermal.mode.zone_cooling":
							mode = string(fact.Value.Symbol.Token)
						case "thermal.measurement.store_top_temperature", "thermal.measurement.store_bottom_temperature":
							got[fact.Key.FactID] = append(got[fact.Key.FactID], fact.Value.Quantity.Number)
						}
					}
				}
				if mode != tc.mode {
					t.Fatalf("cooling mode %q, want %q", mode, tc.mode)
				}
				if len(got) != len(tc.facts) {
					t.Fatalf("store facts %+v, want %+v", got, tc.facts)
				}
				for id, want := range tc.facts {
					slices.SortFunc(got[id], func(a, b semreg.Decimal) int { return strings.Compare(a.Coefficient, b.Coefficient) })
					if !slices.Equal(got[id], want) {
						t.Fatalf("%s = %+v, want %+v", id, got[id], want)
					}
				}
			})
		}
	}
}
