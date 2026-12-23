package owner

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
)

const semanticTaskRefreshLegacyController semanticTaskKey = "refresh_legacy_controller"

// legacyControllerAddress is the target address of a system controller.
const legacyControllerAddress = byte(0x15)

// refreshLegacyController reads the status and the parameters of the controller
// when no extended register root was found. A controller with extended
// registers is never sent these reads.
func (p *vaillantSemanticPoller) refreshLegacyController(ctx context.Context) {
	if !p.publishing() {
		return
	}
	published := publicationOwner(p)
	if published == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	extendedRegisters := p.controller != 0 || p.controllerEverDiscovered
	p.mu.Unlock()
	identity, found := p.legacyControllerDevice()
	if extendedRegisters || !found {
		published.state.dropLegacyController()
		return
	}
	record, err := fillLegacyPlanes(ctx, p, identity.target, nil)
	if err != nil {
		log.Printf("semantic legacy controller read failed address=0x%02x: %v", identity.target, err)
	}
	published.state.retainLegacyController(identity, record)
}

// legacyControllerDevice returns the identified device in the controller role: a
// device the product catalogue classifies as a controller, else the device at
// the controller address that the catalogue does not classify otherwise.
func (p *vaillantSemanticPoller) legacyControllerDevice() (legacyIdentity, bool) {
	if p == nil || p.reg == nil {
		return legacyIdentity{}, false
	}
	source, companion := p.sourceAndCompanion()
	var chosen legacyIdentity
	best := 0
	p.reg.IterateSnapshots(func(snap registry.DeviceEntrySnapshot) bool {
		target := snapshotTargetAddressForRouting(snap)
		if !strings.EqualFold(snap.Manufacturer, "Vaillant") || snap.DeviceID == "" ||
			target == source || (companion != 0 && target == companion) ||
			protocol.AddressClassOf(target) != protocol.AddressClassSlave {
			return true
		}
		rank := 0
		switch p.catalog.ControllerCapability(extractPartNumberFromSerial(snap.SerialNumber)) {
		case productids.ControllerPresent:
			rank = 2
		case productids.ControllerUnknown:
			if target == legacyControllerAddress {
				rank = 1
			}
		}
		if rank > best || (rank != 0 && rank == best && target < chosen.target) {
			best, chosen = rank, legacyIdentity{target: target, busIdentity: snapshotBusIdentity(snap)}
		}
		return true
	})
	return chosen, best != 0
}

func (p *vaillantSemanticPoller) sendLegacyRead(ctx context.Context, target byte, template registry.FrameTemplate, payload []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	timeout := p.requestTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	source, _ := p.sourceAndCompanion()
	p.readMu.Lock()
	defer p.readMu.Unlock()
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := p.sendSemanticFrame(reqCtx, protocol.Frame{
		FrameType: protocol.FrameTypeInitiatorTarget,
		Source:    source,
		Target:    target,
		Primary:   template.Primary(),
		Secondary: template.Secondary(),
		Data:      payload,
	})
	if err != nil || response == nil {
		return nil, err
	}
	return response.Data, nil
}
