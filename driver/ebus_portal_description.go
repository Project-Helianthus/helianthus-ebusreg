package driver

import (
	"encoding/json"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/packs/thermal"
)

const (
	portalContributionContract = "helianthus.gateway.portal-contribution/v1"
	portalSemanticKernel       = "helianthus.semantic.kernel/v1"
	portalContributionID       = "portal.ebus"
	portalContributionGroup    = "ebus"
	portalGeneratorGroup       = "heat_generator"
	portalHeatingLimit         = "heating_flow_temperature_maximum"
)

// portalContributionMembers is the page: an attribute is a diagnostic of kind field, a method one of kind
// action. A host refuses the whole contribution when one member is missing, so every entry is a member that
// each instance registers on its root node on every host. The progress stream has no diagnostic kind.
var portalContributionMembers = []struct{ member, kind, label string }{
	{"explorer_scan_start", "action", "Start register scan"},
	{"explorer_scan_status", "action", "Register scan status"},
	{"explorer_scan_results", "action", "Register scan results"},
	{"explorer_scan_cancel", "action", "Cancel register scan"},
	{"explorer_read", "action", "Read register"},
	{"explorer_identification", "action", "Read serial number"},
	{"devices_without_profile", "action", "Devices without profile"},
	{"record_device", "action", "Record device for a report"},
	{"standard_services", "action", "Standard services"},
	{"standard_commands", "action", "Standard commands"},
	{"standard_command", "action", "Standard command"},
	{"standard_decode", "action", "Decode standard message"},
	{"standard_responder_capability", "action", "Responder capability"},
	{"query.adapter_hardware_info", "field", "Adapter information"},
}

type portalContribution struct {
	Contract        string             `json:"contract"`
	ManifestID      string             `json:"manifest_id"`
	ManifestVersion string             `json:"manifest_version"`
	Contributor     portalContributor  `json:"contributor"`
	Requires        portalRequirements `json:"requires"`
	Groups          []portalGroup      `json:"groups"`
	Fields          []portalField      `json:"fields"`
	Views           []portalView       `json:"views"`
	Actions         []struct{}         `json:"actions"`
	Diagnostics     []portalDiagnostic `json:"diagnostics"`
}

type portalContributor struct {
	DriverID       string               `json:"driver_id"`
	NativeContract portalNativeContract `json:"native_contract"`
}

type portalNativeContract struct {
	Owner    string `json:"owner"`
	Contract string `json:"contract"`
	Version  string `json:"version"`
}

type portalRequirements struct {
	SemanticKernel string           `json:"semantic_kernel"`
	Packs          []semreg.PackRef `json:"packs"`
}

type portalLabel struct {
	Key     string `json:"key"`
	Default string `json:"default"`
}

type portalGroup struct {
	ID              string      `json:"id"`
	Label           portalLabel `json:"label"`
	ResourceContext string      `json:"resource_context"`
	Order           int32       `json:"order"`
}

type portalField struct {
	ID            string               `json:"id"`
	Group         string               `json:"group"`
	Label         portalLabel          `json:"label"`
	Ref           semreg.DefinitionRef `json:"ref"`
	ServiceRef    semreg.DefinitionRef `json:"service_ref"`
	CapabilityRef semreg.DefinitionRef `json:"capability_ref"`
	UnitRef       semreg.DefinitionRef `json:"unit_ref"`
	Order         int32                `json:"order"`
}
type portalView struct {
	ID            string      `json:"id"`
	Group         string      `json:"group"`
	Label         portalLabel `json:"label"`
	Renderer      string      `json:"renderer"`
	Slot          string      `json:"slot"`
	FieldIDs      []string    `json:"field_ids"`
	DiagnosticIDs []string    `json:"diagnostic_ids"`
	Order         int32       `json:"order"`
}

type portalDiagnostic struct {
	ID       string      `json:"id"`
	Group    string      `json:"group"`
	Label    portalLabel `json:"label"`
	MemberID string      `json:"member_id"`
	Kind     string      `json:"kind"`
	Order    int32       `json:"order"`
}

// PortalContribution returns the Portal description of one instance as JSON. The instance key is the
// contributing driver's identity. The call reads no instance state and sends nothing.
func (f *Factory) PortalContribution(key semdriver.InstanceKey) ([]byte, error) {
	if err := key.Validate(); err != nil {
		return nil, err
	}
	pack := thermal.New().Pack()
	ref := func(id semreg.DefinitionID) semreg.DefinitionRef {
		return semreg.DefinitionRef{Pack: pack, ID: id, Version: pack.Version}
	}
	label := func(key, text string) portalLabel {
		return portalLabel{Key: portalContributionID + "." + key, Default: text}
	}
	description := portalContribution{
		Contract: portalContributionContract, ManifestID: portalContributionID, ManifestVersion: "1.1.0",
		Contributor: portalContributor{
			DriverID:       string(key),
			NativeContract: portalNativeContract{Owner: string(Kind), Contract: "ebusreg.native", Version: "1.0.0"},
		},
		Requires: portalRequirements{
			SemanticKernel: portalSemanticKernel,
			Packs:          []semreg.PackRef{pack},
		},
		Groups: []portalGroup{
			{ID: portalContributionGroup, Label: label("group", "eBUS"), ResourceContext: "instance"},
			{ID: portalGeneratorGroup, Label: label("heat_generator", "Heat generator"), ResourceContext: portalGeneratorGroup, Order: 1},
		},
		Fields: []portalField{{
			ID: portalHeatingLimit, Group: portalGeneratorGroup, Label: label(portalHeatingLimit, "Maximum heating flow temperature"),
			Ref:           ref("thermal.limit.heat_generator_heating_flow_temperature_maximum"),
			ServiceRef:    ref("thermal.service.heat_generator"),
			CapabilityRef: ref("thermal.capability.set_heat_generator_heating_flow_temperature_maximum"),
			UnitRef:       ref("unit.kelvin"),
		}},
		Actions: []struct{}{},
	}
	view := portalView{
		ID: portalContributionID + ".explorer", Group: portalContributionGroup, Label: label("explorer", "eBUS Explorer"),
		Renderer: "evidence_table", Slot: "native_diagnostics", FieldIDs: []string{}, DiagnosticIDs: []string{},
	}
	for order, item := range portalContributionMembers {
		description.Diagnostics = append(description.Diagnostics, portalDiagnostic{
			ID: item.member, Group: portalContributionGroup, Label: label(item.member, item.label),
			MemberID: item.member, Kind: item.kind, Order: int32(order),
		})
		view.DiagnosticIDs = append(view.DiagnosticIDs, item.member)
	}
	description.Views = []portalView{view, {
		ID: portalContributionID + ".heat_generator", Group: portalGeneratorGroup, Label: label("heat_generator", "Heat generator"),
		Renderer: "field_table", Slot: "lens", FieldIDs: []string{portalHeatingLimit}, DiagnosticIDs: []string{}, Order: 1,
	}}
	return json.Marshal(description)
}
