package standard_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/standard"
)

func TestResponderCapabilityMatchesTransportSettings(t *testing.T) {
	const (
		tcpAddress = "host:9999"
		serialPath = "/dev/ttyEBusExample"
		prefix     = `{"version":"v1","active":`
		surfaces   = `["FF_03","FF_04","FF_05","FF_06"]`

		enhActive     = `{"transport":"ENH","scope":"partial","surfaces":` + surfaces + `}`
		ensActive     = `{"transport":"ENS","scope":"partial","surfaces":` + surfaces + `}`
		muxRefusal    = `,"scope":"none","surfaces":[],"refusal":{"code":"transport_mux_bypass","reason":"runtime transport does not satisfy ResponderTransport (e.g. adapter-direct mux)"}}`
		enhMuxActive  = `{"transport":"ENH"` + muxRefusal
		ensMuxActive  = `{"transport":"ENS"` + muxRefusal
		ebusdActive   = `{"transport":"ebusd-tcp","scope":"none","surfaces":[],"refusal":{"code":"command_bridge_no_companion_listen","reason":"ebusd command bridge does not expose a responder-role emission primitive"}}`
		commandRow    = `{"transport":"ebusd-tcp","state":"blocked","scope":"none","surfaces":[],"reason":"command_bridge_no_companion_listen"}`
		supportedRows = `,"transports":[{"transport":"ENH","state":"supported","scope":"partial","surfaces":` + surfaces + `,"reason":""},` +
			`{"transport":"ENS","state":"supported","scope":"partial","surfaces":` + surfaces + `,"reason":""},` + commandRow + `]}`
		blockedRows = `,"transports":[{"transport":"ENH","state":"blocked","scope":"none","surfaces":[],"reason":"transport_mux_bypass"},` +
			`{"transport":"ENS","state":"blocked","scope":"none","surfaces":[],"reason":"transport_mux_bypass"},` + commandRow + `]}`
	)
	cases := []struct {
		name     string
		protocol engine.TransportProtocol
		network  string
		address  string
		wantJSON string
	}{
		{"ENH TCP", "enh", "tcp", tcpAddress, prefix + enhActive + supportedRows},
		{"ENS TCP", "ens", "tcp", tcpAddress, prefix + ensActive + supportedRows},
		{"ENH adapter-direct address", "enh", "tcp", "adapter-direct://" + tcpAddress, prefix + enhMuxActive + blockedRows},
		{"ENS adapter-direct address", "ens", "tcp", "adapter-direct-ens://" + tcpAddress, prefix + ensMuxActive + blockedRows},
		{"ENH bare serial path", "enh", "", serialPath, prefix + enhMuxActive + blockedRows},
		{"ENH explicit TCP with device-shaped path", "enh", "tcp", serialPath, prefix + enhActive + supportedRows},
		{"ENS TCP URI with configured protocol", "ens", "", "ens://" + tcpAddress, prefix + ensActive + supportedRows},
		{"ENS TCP URI without configured protocol", "", "", "ens://" + tcpAddress, ""},
		{"ebusd with ENH endpoint", "ebusd", "tcp", "enh://" + tcpAddress, prefix + ebusdActive + supportedRows},
		{"ebusd TCP alias", "ebusd", "tcp", tcpAddress, prefix + ebusdActive + blockedRows},
		{"ebusd mixed-case alias", " eBuSd ", "tcp", tcpAddress, prefix + ebusdActive + blockedRows},
		{"ebusd-tcp canonical", "ebusd-tcp", "tcp", tcpAddress, prefix + ebusdActive + blockedRows},
		{"ebusd-tcp mixed case", " EbUsD-TcP ", "tcp", tcpAddress, prefix + ebusdActive + blockedRows},
		{"plain UDP", "udp-plain", "udp", tcpAddress, ""},
		{"plain TCP", "tcp-plain", "tcp", tcpAddress, ""},
		{"adapter-direct protocol", "adapter-direct", "tcp", tcpAddress, ""},
		{"empty protocol", "", "tcp", tcpAddress, ""},
		{"unknown protocol", "unknown", "tcp", tcpAddress, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := engine.TransportConfig{Protocol: tc.protocol, Network: tc.network, Address: tc.address}
			got, ok := standard.ResponderCapabilityFor(cfg)
			if want := tc.wantJSON != ""; ok != want {
				t.Fatalf("capability present = %t, want %t", ok, want)
			}
			if !ok {
				if !reflect.DeepEqual(got, standard.ResponderCapability{}) {
					t.Fatalf("absent capability = %+v, want zero value", got)
				}
				return
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotJSON) != tc.wantJSON {
				t.Fatalf("capability JSON = %s\nwant              %s", gotJSON, tc.wantJSON)
			}
		})
	}
}

func TestResponderCapabilityPreservesLegacyEnvelopeFields(t *testing.T) {
	capability, ok := standard.ResponderCapabilityFor(engine.TransportConfig{
		Protocol: "enh", Network: "tcp", Address: "host:9999",
	})
	if !ok {
		t.Fatal("ENH capability absent")
	}
	typedJSON, err := json.Marshal(capability)
	if err != nil {
		t.Fatal(err)
	}
	var typed struct {
		Active     map[string]any   `json:"active"`
		Transports []map[string]any `json:"transports"`
	}
	if err := json.Unmarshal(typedJSON, &typed); err != nil {
		t.Fatal(err)
	}
	if _, exists := typed.Active["refusal"]; exists {
		t.Fatal("supported active responder must omit refusal in the typed document")
	}
	typed.Active["refusal"] = nil
	for _, row := range typed.Transports {
		if row["state"] == "supported" {
			if row["reason"] != "" {
				t.Fatalf("typed %s reason = %v, want empty string", row["transport"], row["reason"])
			}
			row["reason"] = nil
		}
	}
	legacyJSON, err := json.Marshal(map[string]any{
		"version": capability.Version, "active": typed.Active, "transports": typed.Transports,
	})
	if err != nil {
		t.Fatal(err)
	}
	const surfaces = `["FF_03","FF_04","FF_05","FF_06"]`
	const wantLegacy = `{"active":{"refusal":null,"scope":"partial","surfaces":` + surfaces + `,"transport":"ENH"},` +
		`"transports":[{"reason":null,"scope":"partial","state":"supported","surfaces":` + surfaces + `,"transport":"ENH"},` +
		`{"reason":null,"scope":"partial","state":"supported","surfaces":` + surfaces + `,"transport":"ENS"},` +
		`{"reason":"command_bridge_no_companion_listen","scope":"none","state":"blocked","surfaces":[],"transport":"ebusd-tcp"}],"version":"v1"}`
	if string(legacyJSON) != wantLegacy {
		t.Fatalf("legacy envelope capability = %s\nwant                         %s", legacyJSON, wantLegacy)
	}
}
