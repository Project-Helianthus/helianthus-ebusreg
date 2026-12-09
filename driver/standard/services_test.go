package standard_test

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/ebusstandard"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/standard"
)

func TestCatalogAnswersMatchGoldenData(t *testing.T) {
	server := standard.NewServer(syntheticGoldenCatalog())
	pb := uint8(3)
	cases := []struct {
		name   string
		answer func() (map[string]any, error)
	}{
		{"services_list", func() (map[string]any, error) { return server.ServicesList(), nil }},
		{"commands_list_pb03", func() (map[string]any, error) { return server.CommandsList(&pb) }},
		{"command_get_alpha", func() (map[string]any, error) { return server.CommandGet("ebus_standard.golden.alpha") }},
		{"decode_alpha", func() (map[string]any, error) {
			return server.Decode(standard.DecodeInput{PB: 3, SB: 4, Direction: "request", FrameType: "addressed", PayloadHex: "0102"})
		}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			answer, err := tt.answer()
			if err != nil {
				t.Fatal(err)
			}
			got, err := json.Marshal(answer)
			if err != nil {
				t.Fatal(err)
			}
			fixture, err := os.ReadFile("testdata/" + tt.name + ".golden.json")
			if err != nil {
				t.Fatal(err)
			}
			var data map[string]any
			if err := json.Unmarshal(fixture, &data); err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(data)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("answer = %s\nwant   = %s", got, want)
			}
		})
	}
}

func syntheticGoldenCatalog() ebusstandard.Catalog {
	u := func(v uint8) *uint8 { return &v }
	servicePB := uint8(0x03)
	return ebusstandard.Catalog{
		Namespace:  "ebus_standard",
		Version:    "v1.0-locked",
		PlanSHA256: ebusstandard.CanonicalPlanSHA256,
		Services: []ebusstandard.Service{{
			PB:          &servicePB,
			Name:        "Service Data",
			Description: "golden fixture",
			Commands: []ebusstandard.Command{{
				ID:          "ebus_standard.golden.alpha",
				Name:        "Alpha",
				Description: "alpha command for golden tests",
				SafetyClass: ebusstandard.SafetyReadOnlyBusLoad,
				Identity: ebusstandard.IdentityKey{
					Namespace:                       "ebus_standard",
					PB:                              u(0x03),
					SB:                              u(0x04),
					SelectorPath:                    "",
					TelegramClass:                   ebusstandard.TelegramClassAddressed,
					Direction:                       ebusstandard.DirectionRequest,
					RequestOrResponseRole:           "initiator",
					BroadcastOrAddressed:            ebusstandard.AddressedDirect,
					AnswerPolicy:                    "answer_required",
					LengthPrefixMode:                ebusstandard.LengthPrefixNone,
					SelectorDecoder:                 "none",
					ServiceVariant:                  "start_counts",
					TransportCapabilityRequirements: []string{"master_slave"},
					Version:                         "v1.0-locked",
				},
			}},
		}},
	}
}

func TestCatalogListsUseAllSortKeys(t *testing.T) {
	lowerPB, higherPB := uint8(1), uint8(2)
	lowSB, highSB := uint8(3), uint8(4)
	command := func(id string, pb, sb *uint8) ebusstandard.Command {
		return ebusstandard.Command{ID: id, Identity: ebusstandard.IdentityKey{PB: pb, SB: sb}}
	}
	server := standard.NewServer(ebusstandard.Catalog{
		Services: []ebusstandard.Service{
			{PB: &higherPB, Name: "First", Commands: []ebusstandard.Command{command("a", &higherPB, &lowSB)}},
			{PB: &lowerPB, Name: "Zebra", Commands: []ebusstandard.Command{command("b", &lowerPB, &highSB), command("z", &lowerPB, &lowSB)}},
			{PB: &lowerPB, Name: "Middle", Commands: []ebusstandard.Command{command("y", &lowerPB, &lowSB)}},
		},
	})
	var services []string
	for _, service := range server.ServicesList()["services"].([]map[string]any) {
		services = append(services, service["name"].(string))
	}
	if want := []string{"Middle", "Zebra", "First"}; !reflect.DeepEqual(services, want) {
		t.Errorf("service order = %v, want %v", services, want)
	}
	out, err := server.CommandsList(nil)
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, cmd := range out["commands"].([]map[string]any) {
		commands = append(commands, cmd["id"].(string))
	}
	if want := []string{"y", "z", "b", "a"}; !reflect.DeepEqual(commands, want) {
		t.Errorf("command order = %v, want %v", commands, want)
	}
}

func TestCommandGetProjectsEveryIdentityField(t *testing.T) {
	cat := syntheticGoldenCatalog()
	pb, sb := uint8(11), uint8(12)
	second := ebusstandard.Command{
		ID: "synthetic.beta",
		Identity: ebusstandard.IdentityKey{
			Namespace:                       "synthetic.identity",
			PB:                              &pb,
			SB:                              &sb,
			SelectorPath:                    "synthetic.selector",
			TelegramClass:                   ebusstandard.TelegramClassInitiatorInitiator,
			Direction:                       ebusstandard.DirectionResponse,
			RequestOrResponseRole:           ebusstandard.RoleResponder,
			BroadcastOrAddressed:            ebusstandard.AddressedBroadcast,
			AnswerPolicy:                    ebusstandard.AnswerNone,
			LengthPrefixMode:                ebusstandard.LengthPrefixByte,
			SelectorDecoder:                 "synthetic.decoder",
			ServiceVariant:                  "synthetic.variant",
			TransportCapabilityRequirements: []string{"synthetic.transport", "synthetic.framing"},
			Version:                         "synthetic.version",
		},
		Request:  []ebusstandard.Parameter{{Name: "request_field", Type: "request_type", Description: "request description"}},
		Response: []ebusstandard.Parameter{{Name: "response_field", Type: "response_type", Description: "response description"}},
	}
	cat.Services = append(cat.Services, ebusstandard.Service{PB: &pb, Commands: []ebusstandard.Command{second}})
	server := standard.NewServer(cat)
	out, err := server.CommandGet("synthetic.beta")
	if err != nil {
		t.Fatal(err)
	}
	command := out["command"].(map[string]any)
	want := map[string]any{
		"namespace":                         "synthetic.identity",
		"pb":                                11,
		"sb":                                12,
		"selector_path":                     "synthetic.selector",
		"telegram_class":                    "initiator_initiator",
		"direction":                         "response",
		"request_or_response_role":          "responder",
		"broadcast_or_addressed":            "broadcast",
		"answer_policy":                     "no_answer",
		"length_prefix_mode":                "byte_prefix",
		"selector_decoder":                  "synthetic.decoder",
		"service_variant":                   "synthetic.variant",
		"transport_capability_requirements": []string{"synthetic.transport", "synthetic.framing"},
		"version":                           "synthetic.version",
	}
	if got := command["identity"]; !reflect.DeepEqual(got, want) {
		t.Errorf("identity = %#v, want %#v", got, want)
	}
	for role, want := range map[string][]map[string]any{
		"request":  {{"name": "request_field", "type": "request_type", "description": "request description"}},
		"response": {{"name": "response_field", "type": "response_type", "description": "response description"}},
	} {
		if got := command[role]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, want %#v", role, got, want)
		}
	}
	decoded, err := server.Decode(standard.DecodeInput{
		PB: pb, SB: sb, Direction: "response", FrameType: "initiator_initiator",
	})
	if err != nil {
		t.Fatal(err)
	}
	fields := []map[string]any{
		{"name": "request_field", "type": "request_type", "role": "request"},
		{"name": "response_field", "type": "response_type", "role": "response"},
	}
	if got := decoded["fields"]; !reflect.DeepEqual(got, fields) {
		t.Errorf("fields = %#v, want %#v", got, fields)
	}
}
