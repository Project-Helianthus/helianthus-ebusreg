package owner

import (
	"context"
	"errors"
	"log"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
)

// refreshPublishedCatalogues is the recurring acquisition that fills family
// codebook labels, boiler selector evidence and catalogued energy directions
// onto the views the owner already publishes.
func (p *vaillantSemanticPoller) refreshPublishedCatalogues(ctx context.Context) {
	if !p.publishing() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fillFamilyCodebooks(p, ctx, p.codebookFamily())
	p.mu.Lock()
	boiler := p.boilerAddress
	p.mu.Unlock()
	var errs []error
	if boiler != 0 {
		if _, err := fillBoilerDictionary(p, ctx, boiler); err != nil {
			errs = append(errs, err)
		}
	}
	if _, err := refreshEnergyCatalogues(p, ctx, InstallationSessionFromContext(ctx)); err != nil {
		errs = append(errs, err)
	}
	joined := errors.Join(errs...)
	if state := p.catalogueState(); state != nil {
		state.recordFillError(joined)
	}
	if joined != nil {
		log.Printf("semantic catalogue refresh failed key=%s err=%v", semanticTaskRefreshCatalogues, joined)
	}
}

func (p *vaillantSemanticPoller) codebookFamily() string {
	snapshot, _ := p.controllerIdentity()
	return strings.ToLower(strings.TrimSpace(snapshot.DeviceID))
}

func (p *vaillantSemanticPoller) controllerIdentity() (registry.DeviceEntrySnapshot, bool) {
	if p == nil || p.reg == nil {
		return registry.DeviceEntrySnapshot{}, false
	}
	p.mu.Lock()
	controller := p.controller
	p.mu.Unlock()
	if controller == 0 {
		return registry.DeviceEntrySnapshot{}, false
	}
	return p.reg.LookupEntrySnapshot(controller)
}

func controllerCodebookFamily(device registry.DeviceEntrySnapshot) string {
	deviceID := strings.ToUpper(strings.TrimSpace(device.DeviceID))
	// protocols/vaillant/ebus-vaillant-regulators.md and the timer device binding.
	switch deviceID {
	case "70000", "B7S00", "B7V00", "CONTROLLER-700":
		return "controller-700"
	case "72000", "BASV0", "BASV2", "BASV3", "BASS0", "BASS2", "BASS3",
		"CTLV0", "CTLV2", "CTLV3", "CTLS0", "CTLS2", "CTLS3", "EMM00", "CONTROLLER-720":
		return "controller-720"
	case "CTLX0":
		identity := system.DeclareController(registry.DeviceInfo{
			Manufacturer: device.Manufacturer, DeviceID: deviceID,
			SoftwareVersion: device.SoftwareVersion, HardwareVersion: device.HardwareVersion,
		})
		if identity.Declared && identity.ProductNumber == "0194" {
			return "controller-720"
		}
	}
	return strings.ToLower(deviceID)
}

func (p *vaillantSemanticPoller) catalogueState() *instanceCatalogues {
	owner := publicationOwner(p)
	if owner == nil || owner.state == nil {
		return nil
	}
	return owner.state.catalogueState()
}

func (p *vaillantSemanticPoller) releaseCatalogueState() {
	owner := publicationOwner(p)
	if owner == nil || owner.state == nil {
		return
	}
	owner.state.releaseCatalogueState()
}

func (p *vaillantSemanticPoller) catalogueStateReleased() bool {
	owner := publicationOwner(p)
	if owner == nil || owner.state == nil {
		return false
	}
	return owner.state.catalogueStateReleased()
}

func (p *vaillantSemanticPoller) catalogueFillError() error {
	state := p.catalogueState()
	if state == nil {
		return nil
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.fillErr
}

func (p *vaillantSemanticPoller) reapplyFamilyCatalogue() {
	reapplyStoredFamilyCatalogue(p)
}

func (p *vaillantSemanticPoller) reapplyBoilerCatalogue() {
	reapplyStoredBoilerCatalogue(p)
}
