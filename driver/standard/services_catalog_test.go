package standard_test

import (
	"errors"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/ebusstandard"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/standard"
)

const startCountsID = "ebus_standard.service_data.start_counts"

func TestEmbeddedCatalogListsServicesAndFiltersCommands(t *testing.T) {
	catalog := ebusstandard.MustEmbeddedCatalog()
	server := standard.NewServer(catalog)
	out := server.ServicesList()
	if out["namespace"] != "ebus_standard" || out["catalog_version"] != catalog.Version || out["plan_sha256"] != catalog.PlanSHA256 {
		t.Fatalf("unexpected services metadata: %#v", out)
	}
	services := out["services"].([]map[string]any)
	if len(services) == 0 || len(services) != len(catalog.Services) {
		t.Fatalf("listed %d of %d embedded services", len(services), len(catalog.Services))
	}
	for i := 1; i < len(services); i++ {
		prev, next := services[i-1], services[i]
		prevPB, nextPB := prev["pb"].(int), next["pb"].(int)
		if prevPB > nextPB || (prevPB == nextPB && prev["name"].(string) > next["name"].(string)) {
			t.Fatalf("services out of order: %v before %v", prev, next)
		}
	}

	pb := uint8(3)
	filtered, err := server.CommandsList(&pb)
	if err != nil {
		t.Fatal(err)
	}
	commands := filtered["commands"].([]map[string]any)
	wantIDs := []string{
		startCountsID,
		"ebus_standard.service_data.operating_time_l1",
		"ebus_standard.service_data.operating_time_l2",
		"ebus_standard.service_data.operating_time_l3",
		"ebus_standard.service_data.fuel_quantity_counter",
		"ebus_standard.service_data.meter_reading",
	}
	if len(commands) != len(wantIDs) {
		t.Fatalf("filtered commands = %v, want %v", commands, wantIDs)
	}
	for i, command := range commands {
		if command["id"] != wantIDs[i] || command["pb"] != int(pb) || command["safety_class"] != "read_only_bus_load" {
			t.Errorf("command[%d] = %v, want %s on PB %d with read_only_bus_load", i, command, wantIDs[i], pb)
		}
	}
}

func TestEmbeddedCommandGetReturnsFullIdentity(t *testing.T) {
	catalog := ebusstandard.MustEmbeddedCatalog()
	server := standard.NewServer(catalog)
	out, err := server.CommandGet(startCountsID)
	if err != nil {
		t.Fatal(err)
	}
	identity := map[string]any{
		"namespace":                         "ebus_standard",
		"pb":                                3,
		"sb":                                4,
		"selector_path":                     "",
		"telegram_class":                    "addressed",
		"direction":                         "request",
		"request_or_response_role":          "initiator",
		"broadcast_or_addressed":            "addressed",
		"answer_policy":                     "answer_required",
		"length_prefix_mode":                "none",
		"selector_decoder":                  "none",
		"service_variant":                   "start_counts",
		"transport_capability_requirements": []string{"master_slave"},
		"version":                           catalog.Version,
	}
	want := map[string]any{
		"namespace":       "ebus_standard",
		"catalog_version": catalog.Version,
		"command": map[string]any{
			"id":           startCountsID,
			"name":         "Start Counts",
			"description":  "",
			"safety_class": "read_only_bus_load",
			"identity":     identity,
			"request":      []map[string]any{},
			"response":     []map[string]any{},
		},
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("command answer = %#v, want %#v", out, want)
	}
	out, err = server.CommandGet("ebus_standard.nope.nope")
	if out != nil || !errors.Is(err, standard.ErrUnknownCommand) || err.Error() != `id="ebus_standard.nope.nope": ebus_standard: unknown command` {
		t.Fatalf("unknown command = (%v, %v)", out, err)
	}
}

func TestEmbeddedDecodePreservesObservedBytes(t *testing.T) {
	catalog := ebusstandard.MustEmbeddedCatalog()
	server := standard.NewServer(catalog)
	cases := []struct {
		name, hex string
		want      []int
	}{
		{"plain", "0102", []int{1, 2}},
		{"prefixed", "0x0AFF", []int{10, 255}},
		{"uppercase prefix", "0X0102", []int{1, 2}},
		{"empty", "", []int{}},
		{"empty with prefix", "0x", []int{}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := server.Decode(standard.DecodeInput{PB: 3, SB: 4, Direction: "request", FrameType: "addressed", PayloadHex: tt.hex})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]any{
				"namespace":         "ebus_standard",
				"catalog_version":   catalog.Version,
				"command_id":        startCountsID,
				"raw_bytes":         tt.want,
				"fields":            []map[string]any{},
				"replacement_value": false,
				"validity":          "catalog_identified",
			}
			if !reflect.DeepEqual(out, want) {
				t.Fatalf("decode = %#v, want %#v", out, want)
			}
		})
	}
}

func TestEmbeddedDecodeRejectsUnknownIdentityAndInvalidPayload(t *testing.T) {
	server := standard.NewServer(ebusstandard.MustEmbeddedCatalog())
	cases := []struct {
		name     string
		input    standard.DecodeInput
		sentinel error
		message  string
	}{
		{"unknown identity", standard.DecodeInput{PB: 0xAB, SB: 0xCD, Direction: "request", FrameType: "addressed"},
			standard.ErrUnknownCommand, `pb=0xAB sb=0xCD direction="request" frame_type="addressed": ebus_standard: unknown command`},
		{"different primary byte", standard.DecodeInput{PB: 0xAB, SB: 4, Direction: "request", FrameType: "addressed"},
			standard.ErrUnknownCommand, `pb=0xAB sb=0x04 direction="request" frame_type="addressed": ebus_standard: unknown command`},
		{"different secondary byte", standard.DecodeInput{PB: 3, SB: 0xCD, Direction: "request", FrameType: "addressed"},
			standard.ErrUnknownCommand, `pb=0x03 sb=0xCD direction="request" frame_type="addressed": ebus_standard: unknown command`},
		{"different direction", standard.DecodeInput{PB: 3, SB: 4, Direction: "response", FrameType: "addressed"},
			standard.ErrUnknownCommand, `pb=0x03 sb=0x04 direction="response" frame_type="addressed": ebus_standard: unknown command`},
		{"different frame type", standard.DecodeInput{PB: 3, SB: 4, Direction: "request", FrameType: "broadcast"},
			standard.ErrUnknownCommand, `pb=0x03 sb=0x04 direction="request" frame_type="broadcast": ebus_standard: unknown command`},
		{"missing direction", standard.DecodeInput{PB: 3, SB: 4, FrameType: "addressed", PayloadHex: "0102"},
			standard.ErrInvalidPayload, "direction: ebus_standard: invalid payload: required (empty is not a wildcard)"},
		{"missing frame type", standard.DecodeInput{PB: 3, SB: 4, Direction: "request", PayloadHex: "0102"},
			standard.ErrInvalidPayload, "frame_type: ebus_standard: invalid payload: required (empty is not a wildcard)"},
		{"missing both selectors", standard.DecodeInput{PB: 3, SB: 4, PayloadHex: "0102"},
			standard.ErrInvalidPayload, "direction: ebus_standard: invalid payload: required (empty is not a wildcard)"},
		{"bad hex", standard.DecodeInput{PB: 3, SB: 4, Direction: "request", FrameType: "addressed", PayloadHex: "zz"},
			standard.ErrInvalidPayload, "payload_hex: ebus_standard: invalid payload: encoding/hex: invalid byte: U+007A 'z'"},
		{"odd-length hex", standard.DecodeInput{PB: 3, SB: 4, Direction: "request", FrameType: "addressed", PayloadHex: "0"},
			standard.ErrInvalidPayload, "payload_hex: ebus_standard: invalid payload: encoding/hex: odd length hex string"},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := server.Decode(tt.input)
			if out != nil || !errors.Is(err, tt.sentinel) || err.Error() != tt.message {
				t.Fatalf("Decode = (%v, %v), want (nil, %q) wrapping %v", out, err, tt.message, tt.sentinel)
			}
		})
	}
}

func TestEmbeddedDecodeSelectsBurnerResponseBlock(t *testing.T) {
	server := standard.NewServer(ebusstandard.MustEmbeddedCatalog())
	cases := []struct {
		name    string
		sb      byte
		payload string
		variant string
		raw     []int
	}{
		{"operational block one", 0x03, "0105FF3C", "op_data_b2c_block1", []int{1, 5, 255, 60}},
		{"operational block two", 0x03, "0205FF3C", "op_data_b2c_block2", []int{2, 5, 255, 60}},
		{"operational unknown block", 0x03, "0301", "", nil},
		{"operational missing block", 0x03, "", "", nil},
		{"channel B block one", 0x09, "0105FF3C", "op_data_chB_b2c_block1", []int{1, 5, 255, 60}},
		{"channel B block two", 0x09, "0205FF3C", "op_data_chB_b2c_block2", []int{2, 5, 255, 60}},
		{"channel B block three", 0x09, "0305FF3C", "op_data_chB_b2c_block3", []int{3, 5, 255, 60}},
		{"channel B unknown block", 0x09, "040103", "", nil},
		{"channel B missing block", 0x09, "0x", "", nil},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			out, err := server.Decode(standard.DecodeInput{
				PB: 0x05, SB: tt.sb, Direction: "response", FrameType: "addressed", PayloadHex: tt.payload,
			})
			if tt.variant == "" {
				if out != nil || !errors.Is(err, standard.ErrUnknownCommand) {
					t.Fatalf("Decode = (%v, %v), want unknown command", out, err)
				}
				return
			}
			if err != nil || out["command_id"] != "ebus_standard.burner."+tt.variant ||
				!reflect.DeepEqual(out["raw_bytes"], tt.raw) {
				t.Fatalf("Decode = (%v, %v), want %s and raw %v", out, err, tt.variant, tt.raw)
			}
		})
	}
}

func TestDecodeRejectsDuplicateBurnerBlockMatches(t *testing.T) {
	catalog := ebusstandard.MustEmbeddedCatalog()
	for _, service := range catalog.Services {
		if service.PBValue() == 0x05 {
			catalog.Services = append(catalog.Services, service)
			break
		}
	}
	out, err := standard.NewServer(catalog).Decode(standard.DecodeInput{
		PB: 0x05, SB: 0x03, Direction: "response", FrameType: "addressed", PayloadHex: "0105FF3C",
	})
	if out != nil || !errors.Is(err, standard.ErrUnknownCommand) {
		t.Fatalf("Decode = (%v, %v), want unknown command for multiple matching rows", out, err)
	}
}
