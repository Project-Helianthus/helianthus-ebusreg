package owner

import (
	"bytes"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestMeasuredBoilerFlowRequiresAnExactDocumentedReply(t *testing.T) {
	for _, test := range []struct {
		name        string
		reply       []byte
		coefficient string
		exponent    int32
	}{
		{"operation and selector", []byte{0x0d, 0x18, 0, 0x20, 0x03}, "32315", -2},
		{"selector and fractional value", []byte{0x18, 0, 0x21, 0x03}, "3232125", -4},
		{"zero", []byte{0x18, 0, 0, 0}, "27315", -2},
		{"lower bound", []byte{0x18, 0, 0xc0, 0xf9}, "17315", -2},
		{"upper bound", []byte{0x18, 0, 0x80, 0x0c}, "47315", -2},
		{"below bound", []byte{0x18, 0, 0xbf, 0xf9}, "", 0},
		{"above bound", []byte{0x18, 0, 0x81, 0x0c}, "", 0},
		{"replacement", []byte{0x18, 0, 0, 0x80}, "", 0},
		{"absent", nil, "", 0},
		{"bare value", []byte{0x20, 0x03}, "", 0},
		{"wrong operation", []byte{0x0e, 0x18, 0, 0x20, 0x03}, "", 0},
		{"wrong selector high byte", []byte{0x19, 0, 0x20, 0x03}, "", 0},
		{"wrong selector low byte", []byte{0x18, 1, 0x20, 0x03}, "", 0},
		{"short", []byte{0x0d, 0x18, 0, 0x20}, "", 0},
		{"trailing byte", []byte{0x0d, 0x18, 0, 0x20, 0x03, 0}, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, valid := measuredBoilerFlowValue(test.reply)
			if test.coefficient == "" {
				if valid {
					t.Fatalf("invalid reply produced %v", got)
				}
				return
			}
			want := semreg.Quantity{Number: semreg.Decimal{Coefficient: test.coefficient, Exponent10: test.exponent}, Unit: "unit.kelvin"}
			if !valid || got != want {
				t.Fatalf("measurement = %v, %t, want %v", got, valid, want)
			}
		})
	}
}

func TestMeasuredBoilerFlowUsesOnlyTheDeclaredRoutedBoiler(t *testing.T) {
	const target = 0x08
	device := registry.DeviceInfo{Address: target, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-generator"}
	request := protocol.Frame{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: target, Primary: 0xb5, Secondary: 9, Data: []byte{0x0d, 0x18, 0}}
	for _, test := range []struct {
		name   string
		change func(*registry.DeviceInfo, *protocol.Frame, *Acquisition)
	}{
		{"declared boiler", nil},
		{"controller class", func(d *registry.DeviceInfo, _ *protocol.Frame, _ *Acquisition) { d.DeviceID = "72000" }},
		{"heat-pump collision", func(d *registry.DeviceInfo, _ *protocol.Frame, _ *Acquisition) { d.DeviceID = "HMU00" }},
		{"other manufacturer", func(d *registry.DeviceInfo, _ *protocol.Frame, _ *Acquisition) { d.Manufacturer = "0x01" }},
		{"controller route", func(_ *registry.DeviceInfo, _ *protocol.Frame, a *Acquisition) { a.poller.controller = target }},
		{"wrong initiator", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Source = 0x33 }},
		{"wrong target", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Target = 0x15 }},
		{"wrong frame type", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) {
			f.FrameType = protocol.FrameTypeBroadcast
		}},
		{"wrong primary", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Primary++ }},
		{"wrong secondary", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Secondary++ }},
		{"wrong operation", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Data[0]++ }},
		{"wrong selector high byte", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Data[1]++ }},
		{"wrong selector low byte", func(_ *registry.DeviceInfo, f *protocol.Frame, _ *Acquisition) { f.Data[2]++ }},
		{"withdrawn admission", func(_ *registry.DeviceInfo, _ *protocol.Frame, a *Acquisition) { a.Suspend() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			devices := registry.NewDeviceRegistry(nil)
			acquired := NewAcquisition(Config{}, Substrate{Registry: devices})
			p := acquired.poller
			p.installationSession = &observingThermalSession{}
			p.boilerAddress = target
			acquired.Admit(0x31, 0x36)
			d, f := device, request
			f.Data = bytes.Clone(f.Data)
			if test.change != nil {
				test.change(&d, &f, acquired)
			}
			devices.Register(d)
			route, ok := p.boilerFlowRoute(f)
			if ok != (test.change == nil) {
				t.Fatalf("route admitted = %t: %+v", ok, route)
			}
			if !ok {
				return
			}
			if !route.current(p) {
				t.Fatal("declared target did not have current authority")
			}
			p.companion++
			if route.current(p) {
				t.Fatal("accepted the wrong companion")
			}
			p.companion--
			acquired.Admit(0x31, 0x36)
			if route.current(p) {
				t.Fatal("old route survived readmission on the same pair")
			}
			route, ok = p.boilerFlowRoute(f)
			d.SerialNumber = "synthetic-replacement"
			devices.Register(d)
			if !ok || route.current(p) {
				t.Fatal("old authority survived address replacement")
			}
		})
	}
}

func TestBoilerFlowObservationMustMatchEveryQualifiedIdentityField(t *testing.T) {
	publisher, _ := qualifiedBoilerThermalFixture(t)
	if _, ok := boilerThermalValue(publisher.attempt, publisher.binding); !ok {
		t.Fatal("matching observation was withheld")
	}
	for _, field := range []struct {
		name   string
		change func(*boilerThermalIdentity)
	}{
		{"asset", func(id *boilerThermalIdentity) { id.Asset = "asset:other" }},
		{"source", func(id *boilerThermalIdentity) { id.Source = "source:other" }},
		{"epoch", func(id *boilerThermalIdentity) { id.Epoch = "epoch:other" }},
		{"generation", func(id *boilerThermalIdentity) { id.Generation = "2" }},
		{"binding", func(id *boilerThermalIdentity) { id.Binding = "binding:other" }},
		{"service", func(id *boilerThermalIdentity) { id.Service = "service:other" }},
		{"product", func(id *boilerThermalIdentity) { id.Product = "other-synthetic-family" }},
		{"profile", func(id *boilerThermalIdentity) { id.Profile = "boiler.other" }},
		{"revision", func(id *boilerThermalIdentity) { id.Revision = "2" }},
		{"codec", func(id *boilerThermalIdentity) { id.Codec = "DATA2b" }},
		{"reply form", func(id *boilerThermalIdentity) { id.ResponseForm = "payload" }},
		{"initiator", func(id *boilerThermalIdentity) { id.Initiator++ }},
		{"target", func(id *boilerThermalIdentity) { id.Target++ }},
		{"primary", func(id *boilerThermalIdentity) { id.PB++ }},
		{"secondary", func(id *boilerThermalIdentity) { id.SB++ }},
		{"operation", func(id *boilerThermalIdentity) { id.Operation++ }},
		{"selector high", func(id *boilerThermalIdentity) { id.Selector[0]++ }},
		{"selector low", func(id *boilerThermalIdentity) { id.Selector[1]++ }},
	} {
		t.Run(field.name, func(t *testing.T) {
			observation := *publisher.attempt
			field.change(&observation.Identity)
			if _, ok := boilerThermalValue(&observation, publisher.binding); ok {
				t.Fatal("accepted otherwise identical evidence for a different identity")
			}
		})
	}
}

func TestBoilerFlowControlMatchesOnlyItsFencedGeneration(t *testing.T) {
	publisher, _ := qualifiedBoilerThermalFixture(t)
	binding := publisher.binding
	id := binding.Identity
	cursor := semreg.PublicationCursor{SourceID: id.Source, SourceEpochID: id.Epoch, DriverGeneration: id.Generation, Fenced: true}
	if !binding.fencedBy(semreg.Snapshot{AssetID: id.Asset, Cursors: []semreg.PublicationCursor{cursor}}) {
		t.Fatal("ignored a matching fence")
	}
	for _, field := range []struct {
		name   string
		change func(*semreg.Snapshot)
	}{
		{"asset", func(s *semreg.Snapshot) { s.AssetID = "asset:other" }},
		{"source", func(s *semreg.Snapshot) { s.Cursors[0].SourceID = "source:other" }},
		{"epoch", func(s *semreg.Snapshot) { s.Cursors[0].SourceEpochID = "epoch:other" }},
		{"generation", func(s *semreg.Snapshot) { s.Cursors[0].DriverGeneration = "2" }},
		{"unfenced", func(s *semreg.Snapshot) { s.Cursors[0].Fenced = false }},
	} {
		t.Run(field.name, func(t *testing.T) {
			snapshot := semreg.Snapshot{AssetID: id.Asset, Cursors: []semreg.PublicationCursor{cursor}}
			field.change(&snapshot)
			if binding.fencedBy(snapshot) {
				t.Fatal("unrelated control cleared the binding")
			}
		})
	}
}
