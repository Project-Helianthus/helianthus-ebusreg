package standard

import "github.com/Project-Helianthus/helianthus-ebusgo/engine"

// ResponderCapability describes the configured transport and the responder transport rows.
type ResponderCapability struct {
	Version    string          `json:"version"`
	Active     ActiveResponder `json:"active"`
	Transports []TransportRow  `json:"transports"`
}

// ActiveResponder describes the responder scope of the configured transport.
type ActiveResponder struct {
	Transport string         `json:"transport"`
	Scope     string         `json:"scope"`
	Surfaces  []string       `json:"surfaces"`
	Refusal   *ActiveRefusal `json:"refusal,omitempty"`
}

// ActiveRefusal gives the code and explanation for a blocked active responder.
type ActiveRefusal struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// TransportRow describes the responder state and scope of one transport.
type TransportRow struct {
	Transport string   `json:"transport"`
	State     string   `json:"state"`
	Scope     string   `json:"scope"`
	Surfaces  []string `json:"surfaces"`
	Reason    string   `json:"reason"`
}

// ResponderCapabilityFor computes responder metadata from an instance's transport settings.
// The boolean reports whether the configured protocol has a capability row.
func ResponderCapabilityFor(cfg engine.TransportConfig) (ResponderCapability, bool) {
	const (
		enh = iota
		ens
		ebusdTCP
	)
	protocol, emits := engine.ResponderEmission(cfg)
	var activeIndex int
	switch protocol {
	case engine.TransportENH:
		activeIndex = enh
	case engine.TransportENS:
		activeIndex = ens
	case engine.TransportEbusdTCP:
		activeIndex = ebusdTCP
	default:
		return ResponderCapability{}, false
	}

	const muxBypass = "transport_mux_bypass"
	const commandBridge = "command_bridge_no_companion_listen"
	surfaces := []string{"FF_03", "FF_04", "FF_05", "FF_06"}
	rows := []TransportRow{
		enh:      {Transport: "ENH", State: "supported", Scope: "partial", Surfaces: surfaces},
		ens:      {Transport: "ENS", State: "supported", Scope: "partial", Surfaces: surfaces},
		ebusdTCP: {Transport: "ebusd-tcp", State: "blocked", Scope: "none", Surfaces: []string{}, Reason: commandBridge},
	}
	if !emits {
		for i := range rows[:ebusdTCP] {
			rows[i] = TransportRow{
				Transport: rows[i].Transport,
				State:     "blocked",
				Scope:     "none",
				Surfaces:  []string{},
				Reason:    muxBypass,
			}
		}
	}

	row := rows[activeIndex]
	active := ActiveResponder{Transport: row.Transport, Scope: row.Scope, Surfaces: row.Surfaces}
	switch row.Reason {
	case muxBypass:
		active.Refusal = &ActiveRefusal{
			Code:   muxBypass,
			Reason: "runtime transport does not satisfy ResponderTransport (e.g. adapter-direct mux)",
		}
	case commandBridge:
		active.Refusal = &ActiveRefusal{
			Code:   commandBridge,
			Reason: "ebusd command bridge does not expose a responder-role emission primitive",
		}
	}
	return ResponderCapability{Version: "v1", Active: active, Transports: rows}, true
}
