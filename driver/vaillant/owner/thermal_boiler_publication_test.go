package owner

import (
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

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
