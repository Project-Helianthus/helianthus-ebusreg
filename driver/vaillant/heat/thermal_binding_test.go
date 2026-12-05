package heat

import (
	"context"
	"testing"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
)

func TestThermalBindingsUseOnlyPresentObservedSlots(t *testing.T) {
	publisher, session := &Publisher{}, &recordingSession{}
	statement := Statement{
		ControllerPresent: true, ControllerSerial: t.Name(),
		Zones: []Zone{{Instance: 0}, {Instance: 1}}, ZoneBindings: []byte{3, 0, 0},
		Circuits: []Circuit{{Instance: 0}, {Instance: 1}}, CircuitBindings: []byte{0, 0, 3},
	}
	if err := publisher.Publish(context.Background(), session, statement); err != nil {
		t.Fatal(err)
	}
	batch := session.staged[len(session.staged)-1]
	if len(batch.BindingUpserts) != 3 || len(batch.IdentityLinkUpserts) != 3 {
		t.Fatalf("zone binding publication = %+v", batch)
	}
	parent := resourceID("controller", "", statement.ControllerSerial)
	zone := resourceID("zone", string(parent), groupSlot(3, 0))
	link := linkByBinding(t, batch.IdentityLinkUpserts, semreg.NativeBindingID("binding."+string(zone)))
	if link.Resource == nil || *link.Resource != zone || link.State != semreg.LinkCandidate {
		t.Fatalf("zone link = %+v", link)
	}
	circuit := resourceID("circuit", string(parent), groupSlot(2, 0))
	link = linkByBinding(t, batch.IdentityLinkUpserts, semreg.NativeBindingID("binding."+string(circuit)))
	if link.Resource == nil || *link.Resource != circuit || link.State != semreg.LinkCandidate {
		t.Fatalf("circuit link = %+v", link)
	}
}
