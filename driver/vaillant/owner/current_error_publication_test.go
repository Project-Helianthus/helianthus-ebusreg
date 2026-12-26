package owner

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestCurrentErrorRetainsOnlyTheAddressedBoilerReply(t *testing.T) {
	const controller, boiler = 0x15, 0x08
	ctx := context.Background()
	start := time.Unix(1000, 0)
	now := start
	controllerReply, boilerReply := currentErrorPayload(0, 12), currentErrorPayload(4, 25)
	var requests []protocol.Frame
	p := &vaillantSemanticPoller{
		reg:    newTestRegistry(registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"}),
		source: 0x31, controller: controller, boilerAddress: boiler,
		installationSession: &energyCatalogueSession{},
		nowFn:               func() time.Time { return now },
		sendFrameFn: func(_ context.Context, frame protocol.Frame) (*protocol.Frame, error) {
			requests = append(requests, frame)
			if frame.Target == boiler {
				if boilerReply == nil {
					return nil, nil
				}
				return &protocol.Frame{Data: boilerReply}, nil
			}
			return &protocol.Frame{Data: controllerReply}, nil
		},
	}
	wantRequests := []protocol.Frame{
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: controller, Primary: 0xb5, Secondary: 0x03, Data: []byte{0, 1}},
		{FrameType: protocol.FrameTypeInitiatorTarget, Source: 0x31, Target: boiler, Primary: 0xb5, Secondary: 0x03, Data: []byte{0, 1}},
	}
	for _, step := range []struct {
		name        string
		reply       []byte
		wantBoiler  string
		wantReceipt time.Time
	}{
		{"active", boilerReply, "present", start},
		{"missing", nil, "present", start},
		{"partial", currentErrorPayload(-1, 0)[:8], "present", start},
		{"invalid width", append(currentErrorPayload(-1, 0), 0xff), "present", start},
		{"boiler clear with controller active", currentErrorPayload(-1, 0), "clear", start.Add(4 * time.Second)},
	} {
		t.Run(step.name, func(t *testing.T) {
			requests, boilerReply = nil, step.reply
			p.refreshCurrentError(ctx)
			fault := p.thermalBoilerFault(boiler, "SYNTHETIC-BOILER")
			if fault == nil || fault.Symbol != step.wantBoiler || !fault.ReceivedAt.Equal(step.wantReceipt) || p.currentErrorFault != "present" {
				t.Fatalf("generator fault = %+v, aggregate = %q", fault, p.currentErrorFault)
			}
			if !reflect.DeepEqual(requests, wantRequests) {
				t.Fatalf("requests = %+v, want %+v", requests, wantRequests)
			}
			now = now.Add(time.Second)
		})
	}
	boilerReply[0] = 4
	if fault := p.thermalBoilerFault(boiler, "SYNTHETIC-BOILER"); fault == nil || fault.Reply[0] != 0xff {
		t.Fatalf("native evidence was overwritten: %+v", fault)
	}
}

func TestCurrentErrorDropsEvidenceAfterTheBoilerBindingEnds(t *testing.T) {
	const boiler = 0x08
	original := registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"}
	ctx := context.Background()
	for _, change := range []struct {
		name   string
		target byte
		serial string
		mutate func(*vaillantSemanticPoller)
	}{
		{"requested target", 0x09, original.SerialNumber, func(*vaillantSemanticPoller) {}},
		{"selected target", boiler, original.SerialNumber, func(p *vaillantSemanticPoller) { p.boilerAddress = 0 }},
		{"statement serial", boiler, "synthetic-other", func(*vaillantSemanticPoller) {}},
		{"registry serial", boiler, original.SerialNumber, func(p *vaillantSemanticPoller) {
			replacement := original
			replacement.SerialNumber = "synthetic-other"
			p.reg.Register(replacement)
		}},
		{"registry model identity", boiler, original.SerialNumber, func(p *vaillantSemanticPoller) {
			replacement := original
			replacement.DeviceID = "BMU00"
			p.reg.Register(replacement)
		}},
		{"registry manufacturer", boiler, original.SerialNumber, func(p *vaillantSemanticPoller) {
			replacement := original
			replacement.Manufacturer = "synthetic-other"
			p.reg.Register(replacement)
		}},
		{"same initiator readmitted", boiler, original.SerialNumber, func(p *vaillantSemanticPoller) {
			p.SetSourceAndCompanion(0x31, 0x36)
		}},
	} {
		t.Run(change.name, func(t *testing.T) {
			p := &vaillantSemanticPoller{
				reg: newTestRegistry(original), source: 0x31, companion: 0x36, boilerAddress: boiler,
				installationSession: &energyCatalogueSession{},
				sendFrameFn: func(context.Context, protocol.Frame) (*protocol.Frame, error) {
					return &protocol.Frame{Data: currentErrorPayload(1, 25)}, nil
				},
			}
			p.refreshCurrentError(ctx)
			p.reg.Register(original)
			if fact := p.thermalBoilerFault(boiler, original.SerialNumber); fact == nil {
				t.Fatal("direct reconfirmation dropped the observation")
			}
			change.mutate(p)
			if fact := p.thermalBoilerFault(change.target, change.serial); fact != nil {
				t.Fatalf("old observation crossed the binding: %+v", fact)
			}
			p.boilerAddress = boiler
			p.reg.Register(original)
			if fact := p.thermalBoilerFault(boiler, original.SerialNumber); fact != nil {
				t.Fatalf("old observation revived after restoration: %+v", fact)
			}
		})
	}
}

func TestCurrentErrorRefusesAControllerAtThePreviousBoilerAddress(t *testing.T) {
	const target = 0x08
	p := &vaillantSemanticPoller{
		reg: newTestRegistry(registry.DeviceInfo{
			Address: target, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller",
		}),
		boilerAddress: target, installationSession: &energyCatalogueSession{},
		sendFrameFn: func(context.Context, protocol.Frame) (*protocol.Frame, error) {
			return &protocol.Frame{Data: currentErrorPayload(1, 25)}, nil
		},
	}
	p.refreshCurrentError(context.Background())
	if p.currentErrorFault != "present" || p.thermalBoilerFault(target, "synthetic-controller") != nil {
		t.Fatal("the current responder was attributed to the boiler before rediscovery")
	}
}
