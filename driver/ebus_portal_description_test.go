package driver

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/tree"
)

func portalObject(t *testing.T, value any, members ...string) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%v is not an object", value)
	}
	var got []string
	for name := range object {
		got = append(got, name)
	}
	slices.Sort(got)
	slices.Sort(members)
	if !slices.Equal(got, members) {
		t.Fatalf("object members = %v, want %v", got, members)
	}
	return object
}

// The format is closed: a host refuses a missing or an unknown member.
func TestPortalContributionIsTheClosedDocument(t *testing.T) {
	data, err := NewFactory().PortalContribution("first")
	if err != nil || !json.Valid(data) {
		t.Fatalf("PortalContribution = %s, %v", data, err)
	}
	document := portalObject(t, decodeMethodJSON(t, string(data)), "contract", "manifest_id", "manifest_version",
		"contributor", "requires", "groups", "fields", "views", "actions", "diagnostics")
	if document["contract"] != "helianthus.gateway.portal-contribution/v1" || document["manifest_id"] != "portal.ebus" ||
		document["manifest_version"] != "1.1.0" {
		t.Errorf("identity = %v %v %v", document["contract"], document["manifest_id"], document["manifest_version"])
	}
	contributor := portalObject(t, document["contributor"], "driver_id", "native_contract")
	contract := portalObject(t, contributor["native_contract"], "owner", "contract", "version")
	if contributor["driver_id"] != "first" || contract["owner"] != string(Kind) || contract["contract"] != "ebusreg.native" ||
		contract["version"] != "1.0.0" {
		t.Errorf("contributor = %v", contributor)
	}
	requires := portalObject(t, document["requires"], "semantic_kernel", "packs")
	packs := requires["packs"].([]any)
	if requires["semantic_kernel"] != "helianthus.semantic.kernel/v1" || len(packs) != 1 {
		t.Fatalf("requires = %v", requires)
	}
	if pack := portalObject(t, packs[0], "id", "version"); pack["id"] != "helianthus.pack.thermal" || pack["version"] != "1.0.0" {
		t.Errorf("pack = %v", pack)
	}
	if actions, ok := document["actions"].([]any); !ok || len(actions) != 0 {
		t.Errorf("actions = %v, want an empty array", document["actions"])
	}
	groups := document["groups"].([]any)
	if len(groups) != 2 {
		t.Fatalf("groups = %v", groups)
	}
	group := portalObject(t, groups[0], "id", "label", "resource_context", "order")
	portalObject(t, group["label"], "key", "default")
	if group["id"] != "ebus" || group["resource_context"] != "instance" {
		t.Errorf("Explorer group = %v", group)
	}
	views := document["views"].([]any)
	if len(views) != 2 {
		t.Fatalf("views = %v", views)
	}
	view := portalObject(t, views[0], "id", "group", "label", "renderer", "slot", "field_ids", "diagnostic_ids", "order")
	portalObject(t, view["label"], "key", "default")
	if view["id"] != "portal.ebus.explorer" || view["slot"] != "native_diagnostics" || view["group"] != group["id"] ||
		view["renderer"] != "evidence_table" || view["order"] != float64(0) {
		t.Errorf("view = %v", view)
	}
	var ids []any
	orders := map[any]bool{}
	for _, entry := range document["diagnostics"].([]any) {
		diagnostic := portalObject(t, entry, "id", "group", "label", "member_id", "kind", "order")
		label := portalObject(t, diagnostic["label"], "key", "default")
		if diagnostic["group"] != group["id"] || label["key"] == "" || label["default"] == "" || orders[diagnostic["order"]] ||
			slices.Contains(ids, diagnostic["id"]) {
			t.Errorf("diagnostic = %v", diagnostic)
		}
		ids, orders[diagnostic["order"]] = append(ids, diagnostic["id"]), true
	}
	if !slices.Equal(view["diagnostic_ids"].([]any), ids) || len(view["field_ids"].([]any)) != 0 {
		t.Errorf("the view shows %v of %v", view["diagnostic_ids"], ids)
	}
	assertPortalGeneratorView(t, document, groups[1], views[1])
}

func assertPortalGeneratorView(t *testing.T, document map[string]any, groupEntry, viewEntry any) {
	t.Helper()
	group := portalObject(t, groupEntry, "id", "label", "resource_context", "order")
	portalObject(t, group["label"], "key", "default")
	if group["id"] != "heat_generator" || group["resource_context"] != "heat_generator" || group["order"] != float64(1) {
		t.Errorf("generator group = %v", group)
	}
	fields := document["fields"].([]any)
	if len(fields) != 1 {
		t.Fatalf("fields = %v", fields)
	}
	field := portalObject(t, fields[0], "id", "group", "label", "ref", "unit_ref", "service_ref", "capability_ref", "order")
	label := portalObject(t, field["label"], "key", "default")
	if field["id"] != "heating_flow_temperature_maximum" || field["group"] != group["id"] || label["default"] != "Maximum heating flow temperature" {
		t.Errorf("generator field = %v", field)
	}
	for member, id := range map[string]string{
		"ref":            "thermal.limit.heat_generator_heating_flow_temperature_maximum",
		"unit_ref":       "unit.kelvin",
		"service_ref":    "thermal.service.heat_generator",
		"capability_ref": "thermal.capability.set_heat_generator_heating_flow_temperature_maximum",
	} {
		ref := portalObject(t, field[member], "id", "pack", "version")
		pack := portalObject(t, ref["pack"], "id", "version")
		if ref["id"] != id || ref["version"] != "1.0.0" || pack["id"] != "helianthus.pack.thermal" || pack["version"] != "1.0.0" {
			t.Errorf("%s = %v, want %s from the thermal pack", member, ref, id)
		}
	}
	view := portalObject(t, viewEntry, "id", "group", "label", "renderer", "slot", "field_ids", "diagnostic_ids", "order")
	portalObject(t, view["label"], "key", "default")
	if view["id"] != "portal.ebus.heat_generator" || view["group"] != group["id"] || view["renderer"] != "field_table" ||
		view["slot"] != "lens" || view["order"] != float64(1) || !slices.Equal(view["field_ids"].([]any), []any{field["id"]}) ||
		len(view["diagnostic_ids"].([]any)) != 0 {
		t.Errorf("generator view = %v", view)
	}
}

func TestPortalContributionNamesMembersOfTheNamespace(t *testing.T) {
	f := newAdmittedExplorerFixture(t, nil)
	data, err := f.factory.PortalContribution(f.built.key)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Diagnostics []struct {
			Member string `json:"member_id"`
			Kind   string `json:"kind"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	cut, err := f.tree.Capture(context.Background(), tree.CutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeMethodCut(t, cut)
	named := map[string]bool{}
	for _, diagnostic := range document.Diagnostics {
		facet, kind := tree.KeywordMethods, tree.EntryMethod
		if diagnostic.Kind == "field" {
			facet, kind = tree.KeywordAttributes, tree.EntryAttribute
		} else if diagnostic.Kind != "action" {
			t.Fatalf("%s has the kind %q", diagnostic.Member, diagnostic.Kind)
		}
		ref := tree.Ref(rootMemberRef(t, f.registry.Root(), facet, diagnostic.Member))
		described, err := cut.Describe(context.Background(), ref)
		if err != nil || described.Local != diagnostic.Member || described.Kind != kind || described.Withdrawn ||
			described.Namespace != "ebusreg" {
			t.Errorf("member %s of kind %s: %+v, %v", diagnostic.Member, diagnostic.Kind, described, err)
		}
		named[diagnostic.Member] = true
	}
	for _, method := range slices.Concat(explorerMethodNames, standardMethodNames) {
		if !named[method] {
			t.Errorf("the description does not name %s", method)
		}
	}
	if !named["query.adapter_hardware_info"] {
		t.Error("the description does not name the adapter information")
	}
	progress := tree.Ref(rootMemberRef(t, f.registry.Root(), tree.KeywordStreams, "explorer_scan_progress"))
	stream, err := cut.Describe(context.Background(), progress)
	if err != nil || stream.Local != "explorer_scan_progress" || stream.Kind != tree.EntryStream || stream.Withdrawn {
		t.Errorf("Explorer progress stream: %+v, %v", stream, err)
	}
}

func TestPortalContributionCarriesItsInstance(t *testing.T) {
	factory := NewFactory()
	first, err := factory.PortalContribution("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := factory.PortalContribution("second")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Replace(string(first), `"driver_id":"first"`, `"driver_id":"second"`, 1) != string(second) {
		t.Error("two instances differ in more than their driver id")
	}
	if got, err := factory.PortalContribution(""); err == nil {
		t.Errorf("an empty instance key gave %s", got)
	}
}
