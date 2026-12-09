package driver_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/ebusstandard"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/standard"
)

var _ interface {
	StandardServicesList() map[string]any
	StandardCommandsList(pb *uint8) (map[string]any, error)
	StandardCommandGet(id string) (map[string]any, error)
	StandardDecode(pb, sb uint8, direction, frameType, payloadHex string) (map[string]any, error)
	StandardErrorKind(err error) string
	StandardResponderCapability(instance semdriver.InstanceKey) ([]byte, bool, error)
} = (*driver.Factory)(nil)

func TestFactoryStandardAnswersMatchEmbeddedCatalog(t *testing.T) {
	factory := driver.NewFactory()
	server := standard.NewServer(ebusstandard.MustEmbeddedCatalog())
	t.Run("without planned instance", func(t *testing.T) {
		assertFactoryStandardAnswers(t, factory, server)
	})
	planStandardTransport(t, factory, "catalog-bus", engine.TransportConfig{Protocol: "enh"})
	t.Run("with planned instance", func(t *testing.T) {
		assertFactoryStandardAnswers(t, factory, server)
	})
}

func assertFactoryStandardAnswers(t *testing.T, factory *driver.Factory, server *standard.Server) {
	t.Helper()
	if got, want := factory.StandardServicesList(), server.ServicesList(); !reflect.DeepEqual(got, want) {
		t.Fatalf("services list = %#v, want %#v", got, want)
	}
	serviceData, burner := uint8(3), uint8(5)
	for _, pb := range []*uint8{nil, &serviceData, &burner} {
		want, err := server.CommandsList(pb)
		if err != nil {
			t.Fatal(err)
		}
		got, err := factory.StandardCommandsList(pb)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("commands list = (%#v, %v), want %#v", got, err, want)
		}
	}
	for _, id := range []string{"ebus_standard.service_data.start_counts", "ebus_standard.burner.op_data_b2c_block1"} {
		want, err := server.CommandGet(id)
		if err != nil {
			t.Fatal(err)
		}
		got, err := factory.StandardCommandGet(id)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("command %q = (%#v, %v), want %#v", id, got, err, want)
		}
	}
	for _, input := range []standard.DecodeInput{
		{PB: 3, SB: 4, Direction: "request", FrameType: "addressed", PayloadHex: "0102"},
		{PB: 5, SB: 3, Direction: "response", FrameType: "addressed", PayloadHex: "0105FF3C"},
		{PB: 5, SB: 3, Direction: "response", FrameType: "addressed", PayloadHex: "0205FF3C"},
	} {
		want, err := server.Decode(input)
		if err != nil {
			t.Fatal(err)
		}
		got, err := factory.StandardDecode(input.PB, input.SB, input.Direction, input.FrameType, input.PayloadHex)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("decode %+v = (%#v, %v), want %#v", input, got, err, want)
		}
	}
}

func TestFactoryStandardErrorKindClassifiesCatalogErrors(t *testing.T) {
	factory := driver.NewFactory()
	got, err := factory.StandardCommandGet("ebus_standard.nope.nope")
	if got != nil || !errors.Is(err, standard.ErrUnknownCommand) || factory.StandardErrorKind(err) != "UNKNOWN_COMMAND" {
		t.Fatalf("unknown command ID = (%#v, %v), kind %q", got, err, factory.StandardErrorKind(err))
	}
	for _, tc := range []struct {
		name                          string
		pb, sb                        uint8
		direction, frameType, payload string
		kind                          string
	}{
		{"different primary byte", 0xAB, 4, "request", "addressed", "0102", "UNKNOWN_COMMAND"},
		{"different secondary byte", 3, 0xCD, "request", "addressed", "0102", "UNKNOWN_COMMAND"},
		{"different direction", 3, 4, "response", "addressed", "0102", "UNKNOWN_COMMAND"},
		{"different frame type", 3, 4, "request", "broadcast", "0102", "UNKNOWN_COMMAND"},
		{"missing direction", 3, 4, "", "addressed", "0102", "INVALID_PAYLOAD"},
		{"missing frame type", 3, 4, "request", "", "0102", "INVALID_PAYLOAD"},
		{"bad payload hex", 3, 4, "request", "addressed", "zz", "INVALID_PAYLOAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer, err := factory.StandardDecode(tc.pb, tc.sb, tc.direction, tc.frameType, tc.payload)
			if kind := factory.StandardErrorKind(err); answer != nil || err == nil || kind != tc.kind {
				t.Fatalf("decode = (%#v, %v), kind %q, want %q", answer, err, kind, tc.kind)
			}
		})
	}
	for _, err := range []error{nil, errors.New(standard.ErrUnknownCommand.Error()), errors.New(standard.ErrInvalidPayload.Error())} {
		if kind := factory.StandardErrorKind(err); kind != "" {
			t.Errorf("StandardErrorKind(%v) = %q, want empty", err, kind)
		}
	}
}

func TestFactoryStandardResponderCapabilityUsesPlannedTransport(t *testing.T) {
	const endpoint = "fixture.invalid:0"
	const serialPath = "/dev/ttyEBusExample"
	cases := []struct {
		key              semdriver.InstanceKey
		protocol         engine.TransportProtocol
		network, address string
		present          bool
	}{
		{"enh-tcp", "enh", "tcp", endpoint, true},
		{"ens-tcp", "ens", "tcp", endpoint, true},
		{"ebusd-tcp", "ebusd-tcp", "tcp", endpoint, true},
		{"ebusd-alias", "ebusd", "tcp", endpoint, true},
		{"enh-adapter-direct", "enh", "tcp", "adapter-direct://" + endpoint, true},
		{"ens-adapter-direct", "ens", "tcp", "adapter-direct-ens://" + endpoint, true},
		{"serial-network-inferred", "enh", "", serialPath, true},
		{"tcp-network-explicit", "enh", "tcp", serialPath, true},
		{"plain-tcp", "tcp-plain", "tcp", endpoint, false},
		{"plain-udp", "udp-plain", "udp", endpoint, false},
		{"adapter-direct", "adapter-direct", "tcp", endpoint, false},
		{"adapter-direct-ens", "adapter-direct-ens", "tcp", endpoint, false},
		{"unset-protocol", "", "tcp", endpoint, false},
	}
	factory := driver.NewFactory()
	for _, tc := range cases {
		planStandardTransport(t, factory, tc.key, engine.TransportConfig{
			Protocol: tc.protocol, Network: tc.network, Address: tc.address,
		})
	}
	for _, tc := range cases {
		t.Run(string(tc.key), func(t *testing.T) {
			capability, present := standard.ResponderCapabilityFor(engine.TransportConfig{
				Protocol: tc.protocol, Network: tc.network, Address: tc.address,
			})
			if present != tc.present {
				t.Fatalf("standard capability present = %t, want %t", present, tc.present)
			}
			var want []byte
			if present {
				var err error
				want, err = json.Marshal(capability)
				if err != nil {
					t.Fatal(err)
				}
			}
			got, ok, err := factory.StandardResponderCapability(tc.key)
			if err != nil || ok != present || !bytes.Equal(got, want) {
				t.Fatalf("responder capability = (%s, %t, %v), want (%s, %t, nil)", got, ok, err, want, present)
			}
		})
	}
	if got, ok, err := factory.StandardResponderCapability("unplanned"); len(got) != 0 || ok || err == nil {
		t.Fatalf("unplanned responder capability = (%s, %t, %v), want empty document and error", got, ok, err)
	}
}

func planStandardTransport(t *testing.T, factory *driver.Factory, key semdriver.InstanceKey, cfg engine.TransportConfig) {
	t.Helper()
	transport, err := json.Marshal(map[string]string{
		"protocol": string(cfg.Protocol), "network": cfg.Network, "address": cfg.Address,
	})
	if err != nil {
		t.Fatal(err)
	}
	plans, err := factory.Plan(semdriver.Config{Instance: string(key), Enabled: true, Transport: transport})
	if err != nil || len(plans) != 1 || plans[0].Instance != key {
		t.Fatalf("plan %q = (%+v, %v), want one matching instance", key, plans, err)
	}
}
