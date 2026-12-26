package owner

import (
	"context"
	"log"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/system"
)

const semanticTaskRefreshCatalogues semanticTaskKey = "refresh_catalogues"

// refreshPublishedCatalogues is the recurring acquisition that fills the
// catalogued energy directions onto the view the owner already publishes.
func (p *vaillantSemanticPoller) refreshPublishedCatalogues(ctx context.Context) {
	if !p.publishing() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	_, err := readEnergyCatalogues(p, ctx, InstallationSessionFromContext(ctx))
	if state := p.catalogueState(); state != nil {
		state.recordFillError(err)
	}
	if err != nil {
		log.Printf("semantic catalogue refresh failed key=%s err=%v", semanticTaskRefreshCatalogues, err)
	}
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
