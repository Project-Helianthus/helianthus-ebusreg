package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

func TestVaillantCatalogueStateFollowsItsInstance(t *testing.T) {
	left, leftView := newPublishedCatalogueOwner(0x71, 0x15, 0x08, "controller-700", 0)
	right, rightView := newPublishedCatalogueOwner(0x72, 0x16, 0x09, "controller-720", 1000)
	runCatalogueRefresh(t, left)
	runCatalogueRefresh(t, right)
	assertPublishedEnergyCatalogue(t, leftView)
	assertPublishedEnergyCatalogue(t, rightView)
	survivor := catalogueProjectionJSON(t, rightView)
	if bytes.Equal(survivor, catalogueProjectionJSON(t, leftView)) {
		t.Fatal("instances with different replies published the same energy view")
	}

	left.releaseCatalogueState()
	if !left.catalogueStateReleased() || right.catalogueStateReleased() {
		t.Fatal("release did not stay on the stopped instance")
	}
	if !bytes.Equal(catalogueProjectionJSON(t, rightView), survivor) {
		t.Fatal("stopping one instance changed the other's catalogue view")
	}
	if totals := leftView.EnergyTotals(); totals != nil && (len(totals.RegisterDirections) != 0 || len(totals.CatalogueDirections) != 0) {
		t.Fatal("released instance still overlays its energy catalogue")
	}
	runCatalogueRefresh(t, left)
	if !left.catalogueStateReleased() || !errors.Is(left.catalogueFillError(), errCatalogueStateReleased) {
		t.Fatal("a refresh after release restored catalogue state")
	}
	if totals := leftView.EnergyTotals(); totals != nil && len(totals.CatalogueDirections) != 0 {
		t.Fatal("a refresh after release restored energy directions")
	}
	if !bytes.Equal(catalogueProjectionJSON(t, rightView), survivor) {
		t.Fatal("a refresh of the stopped instance changed the survivor")
	}
}

func TestVaillantCatalogueFillFailureIsReported(t *testing.T) {
	poller, provider := newPublishedCatalogueOwner(0x71, 0x15, 0x08, "controller-700", 0)
	runCatalogueRefresh(t, poller)
	assertPublishedEnergyCatalogue(t, provider)
	before := catalogueProjectionJSON(t, provider)
	if poller.catalogueFillError() != nil {
		t.Fatal("successful catalogue fill recorded an error")
	}
	previous := loadEnergyDirectionCatalogue
	t.Cleanup(func() { loadEnergyDirectionCatalogue = previous })
	loadEnergyDirectionCatalogue = func() ([]output.EnergyDirection, error) {
		return nil, errors.New("energy catalogue unavailable")
	}
	runCatalogueRefresh(t, poller)
	err := poller.catalogueFillError()
	if err == nil || !bytes.Contains([]byte(err.Error()), []byte("energy catalogue unavailable")) {
		t.Fatalf("scheduled catalogue pass recorded %v", err)
	}
	if !bytes.Equal(catalogueProjectionJSON(t, provider), before) {
		t.Fatal("failed catalogue fill changed the published view")
	}
}

func assertPublishedEnergyCatalogue(t *testing.T, provider *retainedSemanticState) {
	t.Helper()
	energy := output.MCPEnergyTotalsFromGraphQL(provider.EnergyTotals())
	if energy == nil || len(energy.RegisterDirections) == 0 || energy.RegisterDirections[0].Name != "fuel_sum_heating" || energy.RegisterDirections[0].ValueKWh == nil || len(energy.CatalogueDirections) == 0 {
		t.Fatalf("MCP energy view = %+v; want the energy directions", energy)
	}
}

func newPublishedCatalogueOwner(source, controller, boiler byte, family string, offset uint32) (*vaillantSemanticPoller, *retainedSemanticState) {
	payloads := map[[2]uint16][]byte{}
	for _, query := range b524EnergyQueries {
		value, _ := energyCatalogueValue(query.addr)
		payloads[[2]uint16{uint16(localRegulator.group), query.addr}] = binary.LittleEndian.AppendUint32(nil, value+offset)
	}
	poller, provider := newCataloguePoller((&catalogueReplyBus{payloads: payloads}).send)
	poller.source = source
	poller.controller = controller
	poller.boilerAddress = boiler
	poller.configInterval = time.Minute
	reg := registry.NewDeviceRegistry(nil)
	reg.Register(registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: family})
	poller.reg = reg
	poller.zones = map[byte]*vaillantZoneSnapshot{0: {}}
	poller.dhw = &vaillantDhwSnapshot{}
	poller.circuits = map[byte]*vaillantCircuitSnapshot{0: {Instance: 1, Active: true}}
	poller.system = &vaillantSystemSnapshot{Controller: controller}
	poller.boiler = &vaillantBoilerSnapshot{}
	republishCatalogueViews(poller)
	return poller, provider
}

func republishCatalogueViews(poller *vaillantSemanticPoller) {
	poller.publishZones(semanticSnapshotSourceLive)
	poller.publishDHW(semanticSnapshotSourceLive)
	poller.publishCircuits(semanticSnapshotSourceLive)
	poller.publishSystem(semanticSnapshotSourceLive)
	poller.publishBoilerStatus(semanticSnapshotSourceLive)
}

func runCatalogueRefresh(t *testing.T, poller *vaillantSemanticPoller) {
	t.Helper()
	for _, item := range poller.pollSchedule().recurring {
		if item.key == semanticTaskRefreshCatalogues {
			item.refresh(context.Background())
			return
		}
	}
	t.Fatal("catalogue refresh task missing")
}

func catalogueProjectionJSON(t *testing.T, provider *retainedSemanticState) []byte {
	t.Helper()
	var directions []any
	if published := provider.EnergyTotals(); published != nil {
		directions = []any{published.RegisterDirections, published.CatalogueDirections, published.ResidualFields, published.CandidateFields}
	}
	raw, err := json.Marshal(directions)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
