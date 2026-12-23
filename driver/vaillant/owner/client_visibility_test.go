package owner

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func visibilityIdentities() map[byte]registry.DeviceInfo {
	return map[byte]registry.DeviceInfo{
		0x15: {Address: 0x15, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: "synthetic-controller"},
		0x08: {Address: 0x08, Manufacturer: "Vaillant", DeviceID: "HMU00", SerialNumber: "synthetic-heat-pump"},
		0x76: {Address: 0x76, Manufacturer: "Vaillant", DeviceID: "VWZIO", SerialNumber: "synthetic-station"},
	}
}

// visibilityRoutes returns the retained_registers source of each device as it is identified now.
func visibilityRoutes(t *testing.T, p *vaillantSemanticPoller) map[byte]func() ([]native.RetainedRegister, error) {
	t.Helper()
	routes := map[byte]func() ([]native.RetainedRegister, error){}
	for _, target := range []byte{0x15, 0x08, 0x76} {
		witness := p.nativeDeviceWitness(target)
		if !witness.Current {
			t.Fatalf("device 0x%02x has no qualified identity", target)
		}
		routes[target] = p.retainedRegisters(target, witness.IdentityAuthority)
	}
	return routes
}

func retainedSelectors(t *testing.T, route func() ([]native.RetainedRegister, error)) []native.RegisterSelector {
	t.Helper()
	entries, err := route()
	if err != nil {
		return nil
	}
	var selectors []native.RegisterSelector
	for _, entry := range entries {
		selectors = append(selectors, entry.Selector)
	}
	return selectors
}

// A heat-pump service reply, an energy statistics reply and an observed B512
// reply are retained registers of their device, and of that identity only.
func TestVaillantServiceReplyOfEveryWriterIsARetainedRegisterOfItsIdentity(t *testing.T) {
	service := native.HeatPumpLoadRead()
	statistics := native.EnergyStatisticsReads(time.Time{})[0]
	hydraulics := native.RegisterSelector{Primary: 0xb5, Secondary: 0x12, Opcode: 0x0f}
	writers := []struct {
		name     string
		target   byte
		selector native.RegisterSelector
		write    func(p *vaillantSemanticPoller, during func())
	}{
		{"heat-pump service", 0x08, service.Selector, func(p *vaillantSemanticPoller, during func()) {
			p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) {
				during()
				return &protocol.Frame{Data: []byte{0x32, 0x00}}, nil
			}
			p.heatPumpServiceTask("test_heat_pump_load", time.Second, service).refresh(context.Background())
		}},
		{"energy statistics", 0x15, statistics.Selector, func(p *vaillantSemanticPoller, during func()) {
			p.sendFrameFn = func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
				during()
				data := frame.Data
				return &protocol.Frame{Data: []byte{data[1], 0, 0, data[4], data[5], data[6], data[7], 0, 0x50, 0xc3, 0x47, 0xaa}}, nil
			}
			p.readEnergyStatistics(context.Background(), nil, nil, nil)
		}},
		{"observed B512", 0x76, hydraulics, func(p *vaillantSemanticPoller, during func()) {
			during()
			p.retainPassiveVWZHydraulics(engine.AdjudicatedPassiveEvent{
				Disposition: engine.DedupDispositionObservabilityOnly,
				Event: engine.PassiveClassifiedEvent{
					Kind: engine.PassiveClassifiedEventTransaction, FrameType: protocol.FrameTypeInitiatorTarget,
					HasRequest: true, HasResponse: true, ObservedAt: time.Unix(100, 0).UTC(),
					Request:  protocol.Frame{Source: 0x10, Target: 0x76, Primary: 0xb5, Secondary: 0x12, Data: []byte{0x0f, 0, 1}},
					Response: protocol.Frame{Data: []byte{0x00, 0x80, 0x83, 0xf0, 0xff, 0x0e, 0xff}},
				},
			})
		}},
	}
	// Each change alters one field of the identity.
	changes := []struct {
		field  string
		change func(*registry.DeviceInfo)
	}{
		{"manufacturer", func(info *registry.DeviceInfo) { info.Manufacturer = "Synthetic" }},
		{"device ID", func(info *registry.DeviceInfo) { info.DeviceID = "OTHER" }},
		{"serial number", func(info *registry.DeviceInfo) { info.SerialNumber = "synthetic-replacement" }},
	}
	newPoller := func(t *testing.T) *vaillantSemanticPoller {
		t.Helper()
		reg := registry.NewDeviceRegistry(nil)
		for _, address := range []byte{0x15, 0x08, 0x76} {
			reg.Register(visibilityIdentities()[address])
		}
		if err := reg.AliasAddresses(0x15, 0x10); err != nil {
			t.Fatal(err)
		}
		poller, _ := newCataloguePoller(nil)
		poller.reg = reg
		return poller
	}
	for _, writer := range writers {
		for _, change := range changes {
			t.Run(writer.name+"/"+change.field, func(t *testing.T) {
				p := newPoller(t)
				writer.write(p, func() {})
				routes := visibilityRoutes(t, p)
				for target, route := range routes {
					if got := slices.Contains(retainedSelectors(t, route), writer.selector); got != (target == writer.target) {
						t.Fatalf("device 0x%02x retained the reply = %t", target, got)
					}
				}

				changed := visibilityIdentities()[writer.target]
				change.change(&changed)
				p.reg.Register(changed)
				if got := retainedSelectors(t, routes[writer.target]); len(got) != 0 {
					t.Fatalf("the earlier device still returns %v", got)
				}
				if witness := p.nativeDeviceWitness(writer.target); witness.Current {
					if got := retainedSelectors(t, p.retainedRegisters(writer.target, witness.IdentityAuthority)); len(got) != 0 {
						t.Fatalf("the changed device returns %v of the earlier one", got)
					}
				}
			})
		}
	}
	// The identity of a sent request is the one before it was sent.
	for _, writer := range writers[:2] {
		t.Run(writer.name+"/identity changed before the reply", func(t *testing.T) {
			p := newPoller(t)
			replacement := visibilityIdentities()[writer.target]
			replacement.SerialNumber = "synthetic-replacement"
			writer.write(p, func() { p.reg.Register(replacement) })
			witness := p.nativeDeviceWitness(writer.target)
			if got := retainedSelectors(t, p.retainedRegisters(writer.target, witness.IdentityAuthority)); len(got) != 0 {
				t.Fatalf("the replacement returns %v asked from the earlier device", got)
			}
		})
	}
}

// recordedSystem answers every register read of a controller with four bytes.
type recordedSystem struct{ frames []protocol.Frame }

func (s *recordedSystem) send(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
	s.frames = append(s.frames, frame)
	if frame.Primary == 0xb5 && frame.Secondary == 0x24 && len(frame.Data) == 6 {
		group, addr := frame.Data[2], uint16(frame.Data[4])|uint16(frame.Data[5])<<8
		if group == 1 && addr == 0x000d {
			return testB524ResponseForSelectorPayload(frame.Data, 6), nil
		}
		return testB524ResponseForSelectorPayload(frame.Data, 7, 0, 0, 0), nil
	}
	return &protocol.Frame{Data: []byte{0x00}}, nil
}

func newRecordedSystem(family string) (*vaillantSemanticPoller, *retainedSemanticState, *recordedSystem) {
	system := &recordedSystem{}
	poller, provider := newCataloguePoller(system.send)
	poller.reg = newTestRegistry(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: family, SerialNumber: "synthetic-controller"})
	poller.tasks = newSemanticTaskScheduler()
	poller.configInterval = time.Minute
	provider.SetEnergyClock(func() time.Time { return energyTestReference{}.Instant() })
	return poller, provider, system
}

func TestVaillantHotWaterSpecialFunctionRegisterHasItsLabel(t *testing.T) {
	raw, err := catalogvaillant.B524FamilyCodebookEntries()
	if err != nil {
		t.Fatal(err)
	}
	var codebooks []struct {
		Key struct {
			Family   string
			Group    uint8
			Register uint16
		}
		Enumeration map[string]struct{ Label string }
	}
	if err := json.Unmarshal(raw, &codebooks); err != nil {
		t.Fatal(err)
	}
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			label := ""
			for _, codebook := range codebooks {
				if codebook.Key.Family == family && codebook.Key.Group == 1 && codebook.Key.Register == 0x000d {
					label = codebook.Enumeration["6"].Label
				}
			}
			if label == "" {
				t.Fatal("the codebook has no label for code 6")
			}
			p, _, _ := newRecordedSystem(family)
			p.sweepRegisters(context.Background())
			entries, err := p.retainedRegisters(0x15, p.nativeDeviceWitness(0x15).IdentityAuthority)()
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Selector.Opcode != 2 || entry.Selector.Group != 1 || entry.Selector.Register != 0x000d {
					continue
				}
				if !slices.Equal(entry.Raw, []byte{6}) || entry.Native == nil || entry.Native.Native != "6" || entry.Native.Label != label {
					t.Fatalf("register 01/000D = %+v native %+v; want raw 06 with label %q", entry, entry.Native, label)
				}
				return
			}
			t.Fatal("register 01/000D is not retained")
		})
	}
}

func TestVaillantCatalogueRefreshReadsNoRegisterThatTheSweepRead(t *testing.T) {
	for _, family := range []string{"controller-700", "controller-720"} {
		t.Run(family, func(t *testing.T) {
			p, provider, system := newRecordedSystem(family)
			p.boilerAddress = 0x08
			p.sweepRegisters(context.Background())
			if len(system.frames) == 0 {
				t.Fatal("the sweep read nothing")
			}
			system.frames = nil
			session := &energyCatalogueSession{calendar: &energyTestCalendar{day: 15, generation: 1}}
			p.refreshPublishedCatalogues(ContextWithInstallationSession(context.Background(), session))
			if err := p.catalogueFillError(); err != nil {
				t.Fatal(err)
			}
			for _, frame := range system.frames {
				if frame.Primary == 0xb5 && (frame.Secondary == 0x24 || frame.Secondary == 0x09) {
					t.Fatalf("catalogue refresh sent %+v", frame)
				}
			}
			totals := provider.EnergyTotals()
			if totals == nil || len(totals.RegisterDirections) != len(b524EnergyQueries) {
				t.Fatalf("energy view = %+v", totals)
			}
			for _, direction := range totals.RegisterDirections {
				if direction.ValueKWh == nil || *direction.ValueKWh != 7 || direction.ObservedAt == "" || direction.Freshness == "Unknown" {
					t.Fatalf("direction without the swept reply: %+v", direction)
				}
			}
		})
	}
}

// Every catalogued direction is in the query view; one without a reply has
// freshness Unknown and no value.
func TestVaillantEnergyTotalsListEveryDirectionWithoutAReply(t *testing.T) {
	p, provider, _ := newRecordedSystem("controller-720")
	p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) { return nil, context.Canceled }
	totals, err := readEnergyCatalogues(p, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := output.EncodeQueryValue(provider.EnergyTotals())
	if err != nil {
		t.Fatal(err)
	}
	type direction struct {
		Name, Period, Source, Usage, Freshness string
		ValueKWh                               *float64 `json:"value_kwh"`
		ObservedAt                             string   `json:"observed_at"`
		Raw                                    []byte
	}
	var view struct {
		Register  []direction `json:"register_directions"`
		Catalogue []direction `json:"catalogue_directions"`
	}
	if err := json.Unmarshal(encoded, &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Register) != len(totals.RegisterDirections) || len(view.Catalogue) != len(totals.CatalogueDirections) || len(view.Register) != len(b524EnergyQueries) {
		t.Fatalf("view has %d and %d directions, the reader %d and %d", len(view.Register), len(view.Catalogue), len(totals.RegisterDirections), len(totals.CatalogueDirections))
	}
	for _, item := range slices.Concat(view.Register, view.Catalogue) {
		if item.Freshness != "Unknown" || item.ValueKWh != nil || item.ObservedAt != "" || len(item.Raw) != 0 {
			t.Fatalf("direction without a reply = %+v", item)
		}
	}
	listed := map[string]direction{}
	for _, item := range view.Catalogue {
		listed[item.Name] = item
	}
	want := []string{"solar_yield_total", "environmental_yield_total"}
	for _, period := range []string{"all", "day", "month", "year"} {
		for _, source := range []string{"solar", "electricity", "gas"} {
			for _, usage := range []string{"climate", "hot_water"} {
				want = append(want, "statistics_"+period+"_"+source+"_"+usage)
			}
		}
	}
	for _, name := range want {
		if item, ok := listed[name]; !ok || item.Period == "" || item.Source == "" || item.Usage == "" {
			t.Errorf("direction %s = %+v, listed %t", name, item, ok)
		}
	}
}

// The reply of an earlier controller is not the energy value of its replacement.
func TestVaillantEnergyDirectionsDropTheReplyOfAnEarlierIdentity(t *testing.T) {
	p, _, system := newRecordedSystem("controller-720")
	p.sweepRegisters(context.Background())
	p.reg.Register(registry.DeviceInfo{Address: 0x15, Manufacturer: "Vaillant", DeviceID: "controller-720", SerialNumber: "synthetic-replacement"})
	system.frames = nil
	p.sendFrameFn = func(context.Context, protocol.Frame) (*protocol.Frame, error) { return nil, context.Canceled }
	p.scheduler = engine.NewSemanticReadScheduler()
	totals, err := readEnergyCatalogues(p, context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, direction := range slices.Concat(totals.RegisterDirections, totals.CatalogueDirections) {
		if direction.ValueKWh != nil || len(direction.Raw) != 0 {
			t.Fatalf("direction has the earlier reply: %+v", direction)
		}
	}
}
