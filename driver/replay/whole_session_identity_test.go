package replay

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

type sessionIdentityPath struct{ step, field string }

type sessionIdentityWant map[sessionIdentityPath]any

// #787 joins retained provider and cache records to the committed fixture graph.
// The stepped hub observer runs before the hub adds those identities for subscribers.
func expectedSessionIdentities(t *testing.T, name string, old sessionClasses, controllerSerial string) sessionIdentityWant {
	t.Helper()
	graph := loadJSON[expectedSessionGraph](t, "testdata/expected_graph.json")
	controller := "thermal.controller." + graphDigest("controller", "", controllerSerial)
	nodes := make(map[string]string)
	for _, node := range graph.Nodes {
		parent, slot := controller, node.Slot
		switch {
		case node.Name == "controller":
			parent, slot = "", controllerSerial
		case node.Parent != "":
			parent = nodes[node.Parent]
		}
		nodes[node.Name] = "thermal." + node.Role + "." + graphDigest(node.Role, parent, slot)
	}
	want := make(sessionIdentityWant)
	add := func(step, path string, record any, node string) {
		row, ok := record.(map[string]any)
		if !ok {
			return
		}
		if _, exists := row["ResourceID"]; exists {
			t.Fatalf("unexpected identity in earlier record %s %s", step, path)
		}
		key := sessionIdentityPath{step, path + "/ResourceID"}
		if node == "" {
			want[key] = nil
			return
		}
		id := nodes[node]
		if id == "" {
			t.Fatalf("fixture graph has no node %s for %s %s", node, step, path)
		}
		want[key] = id
	}
	addMany := func(step, path string, records any, node func(map[string]any) string) {
		rows, _ := records.([]any)
		for index, row := range rows {
			record := row.(map[string]any)
			add(step, fmt.Sprintf("%s/%d", path, index), record, node(record))
		}
	}
	zoneNode := func(row map[string]any) string {
		switch row["ID"] {
		case "zone-1":
			return "heating-zone-0"
		case "zone-2":
			return "heating-zone-1"
		default:
			t.Fatalf("unknown zone in fixture: %v", row["ID"])
			return ""
		}
	}
	unjoined := func(map[string]any) string { return "" }

	for _, row := range old["public_outputs"] {
		step := row["step"].(string)
		provider := row["provider"].(map[string]any)
		const path = "public_outputs/0/provider/"
		dhw, zone := "hot-water", zoneNode
		if step == "cache_hydrated" {
			dhw, zone = "", unjoined
		}
		add(step, path+"BoilerStatus", provider["BoilerStatus"], "") // The boiler has no serial.
		add(step, path+"DHW", provider["DHW"], dhw)
		add(step, path+"System", provider["System"], "system")
		addMany(step, path+"Zones", provider["Zones"], zone)
		addMany(step, path+"Circuits", provider["Circuits"], func(row map[string]any) string {
			return fmt.Sprintf("circuit-%.0f", row["Index"])
		})
		addMany(step, path+"Cylinders", provider["Cylinders"], func(row map[string]any) string {
			return fmt.Sprintf("store-%.0f", row["Index"])
		})
	}
	for _, row := range old["publications"] {
		step := row["step"].(string)
		hub, _ := row["hub"].(map[string]any)
		for _, kind := range []string{"Boiler", "DHW", "Zones"} {
			addMany(step, "publications/0/hub/"+kind, hub[kind], unjoined)
		}
		saves, _ := row["cache_saves"].([]any)
		for i, value := range saves {
			save := value.(map[string]any)
			path := fmt.Sprintf("publications/0/cache_saves/%d/", i)
			dhw, zone := "hot-water", zoneNode
			if step == "startup_discovery" {
				// Saves precede their graph refresh. The cold start publishes DHW
				// first and zones after the DHW, system and boiler priming saves.
				if i == 0 {
					dhw = ""
				}
				if name == fullSite && i <= 3 {
					zone = unjoined
				}
				// For the seeded start, the first live zone save still
				// precedes the join of the hydrated DHW and zone rows.
				if name == cacheSite && i < 2 {
					dhw, zone = "", unjoined
				}
			}
			add(step, path+"Boiler", save["Boiler"], "")
			add(step, path+"DHW", save["DHW"], dhw)
			addMany(step, path+"Zones", save["Zones"], zone)
		}
	}
	return want
}

func (c sessionComparison) unverifiedIdentities() []sessionIdentityPath {
	var missing []sessionIdentityPath
	for path := range c.identity {
		if !c.identityMatches[path] {
			missing = append(missing, path)
		}
	}
	slices.SortFunc(missing, func(a, b sessionIdentityPath) int {
		if a.step != b.step {
			return strings.Compare(a.step, b.step)
		}
		return strings.Compare(a.field, b.field)
	})
	return missing
}

func TestEbusWholeSessionReplayRejectsResourceIdentityChanges(t *testing.T) {
	const step = "startup_discovery"
	const dhwField = "public_outputs/0/provider/DHW/ResourceID"
	const boilerField = "public_outputs/0/provider/BoilerStatus/ResourceID"
	old := sessionClasses{"public_outputs": {{
		"step":     step,
		"provider": map[string]any{"DHW": map[string]any{}, "BoilerStatus": map[string]any{}},
	}}}
	const serial = "synthetic-controller"
	root := "thermal.controller." + graphDigest("controller", "", serial)
	dhw := "thermal.hot-water." + graphDigest("hot-water", root, "02/01/00")
	want := expectedSessionIdentities(t, fullSite, old, serial)
	for _, test := range []struct {
		name, step, field string
		old, new          any
		accepted          bool
	}{
		{"exact hot water", step, dhwField, "absent", dhw, true},
		{"explicit null boiler", step, boilerField, "absent", nil, true},
		{"wrong identity", step, dhwField, "absent", root, false},
		{"null in place of joined identity", step, dhwField, "absent", nil, false},
		{"missing joined identity", step, dhwField, "absent", "absent", false},
		{"missing null member", step, boilerField, "absent", "absent", false},
		{"extra identity in place of null", step, boilerField, "absent", root, false},
		{"wrong step", "refresh_discovery", dhwField, "absent", dhw, false},
		{"wrong class", step, "publications/0/provider/DHW/ResourceID", "absent", dhw, false},
		{"wrong record", step, "public_outputs/1/provider/DHW/ResourceID", "absent", dhw, false},
		{"extra identity in MCP", step, "public_outputs/0/mcp/DHW/ResourceID", "absent", dhw, false},
		{"wrong record kind", step, boilerField, "absent", dhw, false},
		{"wrong member", step, "public_outputs/0/provider/DHW/OtherID", "absent", dhw, false},
		{"old identity already present", step, dhwField, nil, dhw, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := sessionComparison{identity: want, identityMatches: make(map[sessionIdentityPath]bool)}
			if got := c.acceptValue(test.step, test.field, test.old, test.new); got != test.accepted {
				t.Fatalf("identity accepted = %t, want %t", got, test.accepted)
			}
			if test.accepted && c.acceptValue(test.step, test.field, test.old, test.new) {
				t.Fatal("accepted duplicate identity difference")
			}
			missing := len(want)
			if test.accepted {
				missing--
			}
			if got := len(c.unverifiedIdentities()); got != missing {
				t.Errorf("unverified identities = %d, want %d", got, missing)
			}
		})
	}
}
