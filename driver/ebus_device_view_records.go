package driver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusgo/types"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/schema"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type inventoryDevice struct {
	Address           int                   `json:"address"`
	Addresses         []int                 `json:"addresses"`
	DeviceID          string                `json:"device_id"`
	DiscoverySource   *string               `json:"discovery_source"`
	DisplayName       *string               `json:"display_name"`
	EnergyTotals      *output.EnergyTotals  `json:"energy_totals"`
	HardwareVersion   string                `json:"hardware_version"`
	MacAddress        *string               `json:"mac_address"`
	Manufacturer      string                `json:"manufacturer"`
	PartNumber        *string               `json:"part_number"`
	Planes            []inventoryPlane      `json:"planes"`
	ProductFamily     *string               `json:"product_family"`
	ProductModel      *string               `json:"product_model"`
	Projections       []inventoryProjection `json:"projections"`
	Role              *string               `json:"role"`
	SerialNumber      *string               `json:"serial_number"`
	SoftwareVersion   string                `json:"software_version"`
	VerificationState *string               `json:"verification_state"`
}

type inventoryPlane struct {
	Methods []inventoryMethod `json:"methods"`
	Name    string            `json:"name"`
}

type inventoryMethod struct {
	Name      string                  `json:"name"`
	Primary   int                     `json:"primary"`
	ReadOnly  bool                    `json:"read_only"`
	Response  inventoryResponseSchema `json:"response"`
	Secondary int                     `json:"secondary"`
}

type inventoryResponseSchema struct {
	Fields []inventoryField `json:"fields"`
}

type inventoryField struct {
	Name string `json:"name"`
	Size int    `json:"size"`
	Type string `json:"type"`
}

type inventoryProjection struct {
	Edges []inventoryProjectionEdge `json:"edges"`
	Nodes []inventoryProjectionNode `json:"nodes"`
	Plane string                    `json:"plane"`
}

type inventoryProjectionEdge struct {
	From string `json:"from"`
	ID   string `json:"id"`
	To   string `json:"to"`
}

type inventoryProjectionNode struct {
	CanonicalPath string `json:"canonical_path"`
	ID            string `json:"id"`
	Path          string `json:"path"`
}

type deviceViewSource struct {
	registry *registry.DeviceRegistry
	products map[string]productids.Record
	energy   func(context.Context) (*output.EnergyTotals, error)
}

// deviceViewRoots serves the retained registry entries. Each capture reads the registry again,
// so a device found after start is part of the next read. The energy root is bound again to the
// source the regulators use, so one capture holds the same totals in the root and in every regulator.
func deviceViewRoots(run context.Context, devices *registry.DeviceRegistry, retained output.ViewSource) []output.QueryViewRoot {
	readEnergy := func(context.Context) *output.EnergyTotals { return retained.EnergyTotals() }
	if timed, ok := retained.(interface {
		EnergyTotalsForRead(context.Context) *output.EnergyTotals
	}); ok {
		readEnergy = timed.EnergyTotalsForRead
	}
	energy := semdriver.OncePerCapture(func(ctx context.Context) (*output.EnergyTotals, error) { return readEnergy(ctx), nil })
	source := deviceViewSource{registry: devices, energy: energy}
	// Without a catalog the products stay unresolved and the registry identity is still served.
	if catalog, err := productids.LoadCatalog(); err == nil {
		source.products = catalog.ByPartNumber
	}
	capture := semdriver.OncePerCapture(source.read)
	return []output.QueryViewRoot{
		// The record is the nullable pointer itself, so absent totals stay a null value.
		output.ContextualBusQueryRoot("energy_totals", func(ctx context.Context) (**output.EnergyTotals, error) {
			totals, err := energy(ctx)
			return &totals, err
		}, nil, false),
		output.ContextualBusQueryRoot("devices", func(ctx context.Context) (*[]inventoryDevice, error) {
			if devices == nil || run.Err() != nil {
				return nil, nil
			}
			return capture(ctx)
		}, nil, false),
	}
}

func (s deviceViewSource) read(ctx context.Context) (*[]inventoryDevice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A read outside a capture evaluates the energy source on each call, so its regulators share one.
	energy := sync.OnceValues(func() (*output.EnergyTotals, error) { return s.energy(ctx) })
	devices := []inventoryDevice{}
	var failure error
	s.registry.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
		var device inventoryDevice
		device, failure = s.device(entry, energy)
		devices = append(devices, device)
		return failure == nil
	})
	if failure != nil {
		return nil, failure
	}
	return &devices, nil
}

func (s deviceViewSource) device(entry registry.DeviceEntrySnapshot, energy func() (*output.EnergyTotals, error)) (inventoryDevice, error) {
	address := entry.PrimaryDisplayAddress()
	device := inventoryDevice{
		Address: int(address), Addresses: inventoryAddresses(address, entry.Addresses),
		Manufacturer: entry.Manufacturer, DeviceID: entry.DeviceID,
		SerialNumber: &entry.SerialNumber, MacAddress: &entry.MacAddress,
		SoftwareVersion: entry.SoftwareVersion, HardwareVersion: entry.HardwareVersion,
	}
	for _, face := range entry.Faces {
		if face.Addr == address {
			device.DiscoverySource = busViewOptional(projectDiscoverySourceLabel(face.DiscoverySource))
			device.VerificationState = busViewOptional(projectVerificationStateLabel(face.VerificationState))
			break
		}
	}
	var err error
	if strings.EqualFold(entry.Manufacturer, "Vaillant") {
		partNumber := extractPartNumberFromSerial(entry.SerialNumber)
		product := s.product(partNumber, entry.DeviceID)
		device.PartNumber = busViewOptional(partNumber)
		device.DisplayName = busViewOptional(product.displayName)
		device.ProductFamily = busViewOptional(product.family)
		device.ProductModel = busViewOptional(product.model)
		device.Role = busViewOptional(product.role)
		if product.role == "Regulator" {
			if device.EnergyTotals, err = energy(); err != nil {
				return inventoryDevice{}, err
			}
		}
	}
	if device.Planes, err = inventoryPlanes(entry); err != nil {
		return inventoryDevice{}, err
	}
	device.Projections, err = inventoryProjections(entry.Projections)
	return device, err
}

func inventoryAddresses(primary byte, aliases []byte) []int {
	addresses := []int{int(primary)}
	for _, alias := range aliases {
		if !slices.Contains(addresses, int(alias)) {
			addresses = append(addresses, int(alias))
		}
	}
	return addresses
}

func inventoryPlanes(entry registry.DeviceEntrySnapshot) ([]inventoryPlane, error) {
	planes := make([]inventoryPlane, len(entry.Planes))
	for i, plane := range entry.Planes {
		native := plane.Methods()
		methods := make([]inventoryMethod, len(native))
		for j, method := range native {
			template := method.Template()
			if template == nil {
				return nil, fmt.Errorf("device view method %s has no template", method.Name())
			}
			response, err := inventoryResponse(method.ResponseSchema().Select(entry.PrimaryDisplayAddress(), entry.HardwareVersion))
			if err != nil {
				return nil, fmt.Errorf("device view method %s: %w", method.Name(), err)
			}
			methods[j] = inventoryMethod{
				Name: method.Name(), ReadOnly: method.ReadOnly(), Response: response,
				Primary: int(template.Primary()), Secondary: int(template.Secondary()),
			}
		}
		planes[i] = inventoryPlane{Name: plane.Name(), Methods: methods}
	}
	return planes, nil
}

func inventoryResponse(selected schema.Schema) (inventoryResponseSchema, error) {
	fields := make([]inventoryField, len(selected.Fields))
	for i, field := range selected.Fields {
		if field.Type == nil {
			return inventoryResponseSchema{}, fmt.Errorf("response field %q has no type", field.Name)
		}
		fields[i] = inventoryField{Name: field.Name, Type: inventoryTypeName(field.Type), Size: field.Type.Size()}
	}
	return inventoryResponseSchema{Fields: fields}, nil
}

func inventoryTypeName(dataType types.DataType) string {
	switch dataType.(type) {
	case types.DATA1b:
		return "DATA1b"
	case types.DATA2b:
		return "DATA2b"
	case types.DATA2c:
		return "DATA2c"
	case types.EXP:
		return "EXP"
	case types.WORD:
		return "WORD"
	case types.BCD:
		return "BCD"
	case types.BITFIELD:
		return "BITFIELD"
	default:
		return fmt.Sprintf("%T", dataType)
	}
}

// inventoryProjections copies the projections in registry order. The registry keeps only nodes identified
// by their canonical path; an edge is named by its plane and the two nodes it connects.
func inventoryProjections(native []registry.Projection) ([]inventoryProjection, error) {
	projections := make([]inventoryProjection, len(native))
	for i, projection := range native {
		nodes := make([]inventoryProjectionNode, len(projection.Nodes))
		for j, node := range projection.Nodes {
			nodes[j] = inventoryProjectionNode{ID: string(node.ID), Path: node.Path.String(), CanonicalPath: node.CanonicalPath.String()}
		}
		edges := make([]inventoryProjectionEdge, len(projection.Edges))
		for j, edge := range projection.Edges {
			id, err := registry.StableEdgeID(projection.Plane, edge.From, edge.To)
			if err != nil {
				return nil, fmt.Errorf("device view projection %s: %w", projection.Plane, err)
			}
			edges[j] = inventoryProjectionEdge{ID: string(id), From: string(edge.From), To: string(edge.To)}
		}
		projections[i] = inventoryProjection{Plane: projection.Plane, Nodes: nodes, Edges: edges}
	}
	return projections, nil
}

type inventoryProduct struct {
	displayName, family, model, role string
}

func (s deviceViewSource) product(partNumber, deviceID string) inventoryProduct {
	if record, ok := s.products[partNumber]; ok {
		product := inventoryProduct{
			family: strings.TrimSpace(record.Family), model: strings.TrimSpace(record.ProductModel), role: strings.TrimSpace(record.Role),
		}
		product.displayName = product.display()
		return product
	}
	id := strings.ToUpper(strings.TrimSpace(deviceID))
	switch {
	case strings.HasPrefix(id, "BASV"):
		return inventoryProduct{displayName: "sensoCOMFORT RF", family: "sensoCOMFORT RF", model: "VRC 720f/2"}
	case strings.HasPrefix(id, "VR_71"), strings.HasPrefix(id, "VR71"):
		return inventoryProduct{displayName: "FM5 Control Centre", family: "FM5 Control Centre", model: "VR 71"}
	case strings.HasPrefix(id, "BAI"):
		return inventoryProduct{displayName: "ecoTEC plus", family: "ecoTEC plus", model: "VUW"}
	case strings.HasPrefix(id, "NETX3"):
		return inventoryProduct{displayName: "myVaillant Connect", family: "myVaillant Connect", model: "VR940f"}
	default:
		return inventoryProduct{}
	}
}

// display names a catalogued product; every indexed record has a family, model and role.
func (p inventoryProduct) display() string {
	prefix, _, _ := strings.Cut(p.family, " ")
	if number, module := strings.CutPrefix(prefix, "FM"); module && number != "" && isAllDigits(number) {
		return prefix + " " + p.role
	}
	if !strings.EqualFold(p.role, "Boiler") && !strings.EqualFold(p.role, "Heat Pump") {
		return p.family
	}
	family, model := strings.ToLower(p.family), strings.ToLower(p.model)
	if model == family || strings.HasPrefix(model, family+" ") {
		return p.model
	}
	return p.family + " " + p.model
}
