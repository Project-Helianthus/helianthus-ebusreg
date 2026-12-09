// Package standard serves data from the eBUS standard catalog.
package standard

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/ebusstandard"
)

// ErrUnknownCommand indicates an unmatched command ID or decode identity.
var ErrUnknownCommand = errors.New("ebus_standard: unknown command")

// ErrInvalidPayload indicates a missing decode selector or malformed payload hex.
var ErrInvalidPayload = errors.New("ebus_standard: invalid payload")

// Server answers read-only queries over an eBUS standard catalog.
type Server struct {
	catalog ebusstandard.Catalog
}

// NewServer binds the server to the supplied catalog.
func NewServer(cat ebusstandard.Catalog) *Server {
	return &Server{catalog: cat}
}

// ServicesList returns services ordered by primary byte and name.
func (s *Server) ServicesList() map[string]any {
	services := make([]map[string]any, 0, len(s.catalog.Services))
	for _, svc := range s.catalog.Services {
		services = append(services, map[string]any{
			"pb":            int(svc.PBValue()),
			"name":          svc.Name,
			"description":   svc.Description,
			"command_count": len(svc.Commands),
		})
	}
	sort.SliceStable(services, func(i, j int) bool {
		if services[i]["pb"].(int) != services[j]["pb"].(int) {
			return services[i]["pb"].(int) < services[j]["pb"].(int)
		}
		return services[i]["name"].(string) < services[j]["name"].(string)
	})
	return map[string]any{
		"namespace":       s.catalog.Namespace,
		"catalog_version": s.catalog.Version,
		"plan_sha256":     s.catalog.PlanSHA256,
		"services":        services,
	}
}

// CommandsList returns commands ordered by primary byte, secondary byte and ID.
// A nil pb selects all services.
func (s *Server) CommandsList(pb *uint8) (map[string]any, error) {
	commands := make([]map[string]any, 0, 32)
	for _, svc := range s.catalog.Services {
		if pb != nil && svc.PBValue() != *pb {
			continue
		}
		for _, cmd := range svc.Commands {
			commands = append(commands, commandSummary(cmd))
		}
	}
	sort.SliceStable(commands, func(i, j int) bool {
		ai := commands[i]
		aj := commands[j]
		if ai["pb"].(int) != aj["pb"].(int) {
			return ai["pb"].(int) < aj["pb"].(int)
		}
		if ai["sb"].(int) != aj["sb"].(int) {
			return ai["sb"].(int) < aj["sb"].(int)
		}
		return ai["id"].(string) < aj["id"].(string)
	})
	return map[string]any{
		"namespace":       s.catalog.Namespace,
		"catalog_version": s.catalog.Version,
		"commands":        commands,
	}, nil
}

// CommandGet returns the named command with its full identity and parameters.
func (s *Server) CommandGet(id string) (map[string]any, error) {
	cmd, ok := s.findCommand(id)
	if !ok {
		return nil, fmt.Errorf("id=%q: %w", id, ErrUnknownCommand)
	}
	return map[string]any{
		"namespace":       s.catalog.Namespace,
		"catalog_version": s.catalog.Version,
		"command":         commandFull(cmd),
	}, nil
}

// DecodeInput contains the identity selectors and payload hex of an observation.
type DecodeInput struct {
	PB         uint8
	SB         uint8
	Direction  string
	FrameType  string
	PayloadHex string
}

// Decode identifies an observed payload and returns its raw bytes and catalog fields.
func (s *Server) Decode(in DecodeInput) (map[string]any, error) {
	if in.Direction == "" {
		return nil, fmt.Errorf("direction: %w: required (empty is not a wildcard)", ErrInvalidPayload)
	}
	if in.FrameType == "" {
		return nil, fmt.Errorf("frame_type: %w: required (empty is not a wildcard)", ErrInvalidPayload)
	}
	payload, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(in.PayloadHex), "0x"))
	if err != nil {
		return nil, fmt.Errorf("payload_hex: %w: %s", ErrInvalidPayload, err)
	}
	cmd, ok := s.findIdentity(in, payload)
	if !ok {
		return nil, fmt.Errorf("pb=0x%02X sb=0x%02X direction=%q frame_type=%q: %w",
			in.PB, in.SB, in.Direction, in.FrameType, ErrUnknownCommand)
	}

	fields := make([]map[string]any, 0, len(cmd.Response)+len(cmd.Request))
	for _, p := range cmd.Request {
		fields = append(fields, map[string]any{
			"name": p.Name, "type": p.Type, "role": "request",
		})
	}
	for _, p := range cmd.Response {
		fields = append(fields, map[string]any{
			"name": p.Name, "type": p.Type, "role": "response",
		})
	}
	return map[string]any{
		"namespace":         s.catalog.Namespace,
		"catalog_version":   s.catalog.Version,
		"command_id":        cmd.ID,
		"raw_bytes":         toIntSlice(payload),
		"fields":            fields,
		"replacement_value": false,
		"validity":          "catalog_identified",
	}, nil
}

func (s *Server) findCommand(id string) (ebusstandard.Command, bool) {
	for _, svc := range s.catalog.Services {
		for _, cmd := range svc.Commands {
			if cmd.ID == id {
				return cmd, true
			}
		}
	}
	return ebusstandard.Command{}, false
}

func (s *Server) findIdentity(in DecodeInput, payload []byte) (ebusstandard.Command, bool) {
	var match ebusstandard.Command
	found := false
	for _, svc := range s.catalog.Services {
		if svc.PBValue() != in.PB {
			continue
		}
		for _, cmd := range svc.Commands {
			id := cmd.Identity
			if id.SBValue() != in.SB || string(id.Direction) != in.Direction ||
				string(id.TelegramClass) != in.FrameType || !matchesObservedSelector(id, payload) {
				continue
			}
			if found {
				return ebusstandard.Command{}, false
			}
			match, found = cmd, true
		}
	}
	return match, found
}

func matchesObservedSelector(id ebusstandard.IdentityKey, payload []byte) bool {
	if id.PBValue() != 0x05 || (id.SBValue() != 0x03 && id.SBValue() != 0x09) ||
		id.Direction != ebusstandard.DirectionResponse || id.SelectorDecoder != "block_number" ||
		id.LengthPrefixMode != ebusstandard.LengthPrefixTypedPayload {
		return true
	}
	// The burner response body starts with the block number.
	return len(payload) > 0 && id.SelectorPath == fmt.Sprintf("block_number=0x%02X", payload[0])
}

func commandSummary(cmd ebusstandard.Command) map[string]any {
	return map[string]any{
		"id":           cmd.ID,
		"name":         cmd.Name,
		"pb":           int(cmd.Identity.PBValue()),
		"sb":           int(cmd.Identity.SBValue()),
		"safety_class": string(cmd.SafetyClass),
	}
}

func commandFull(cmd ebusstandard.Command) map[string]any {
	req := make([]map[string]any, 0, len(cmd.Request))
	for _, p := range cmd.Request {
		req = append(req, map[string]any{"name": p.Name, "type": p.Type, "description": p.Description})
	}
	resp := make([]map[string]any, 0, len(cmd.Response))
	for _, p := range cmd.Response {
		resp = append(resp, map[string]any{"name": p.Name, "type": p.Type, "description": p.Description})
	}
	identity := map[string]any{
		"namespace":                         cmd.Identity.Namespace,
		"pb":                                int(cmd.Identity.PBValue()),
		"sb":                                int(cmd.Identity.SBValue()),
		"selector_path":                     cmd.Identity.SelectorPath,
		"telegram_class":                    string(cmd.Identity.TelegramClass),
		"direction":                         string(cmd.Identity.Direction),
		"request_or_response_role":          string(cmd.Identity.RequestOrResponseRole),
		"broadcast_or_addressed":            string(cmd.Identity.BroadcastOrAddressed),
		"answer_policy":                     string(cmd.Identity.AnswerPolicy),
		"length_prefix_mode":                string(cmd.Identity.LengthPrefixMode),
		"selector_decoder":                  cmd.Identity.SelectorDecoder,
		"service_variant":                   cmd.Identity.ServiceVariant,
		"transport_capability_requirements": append([]string{}, cmd.Identity.TransportCapabilityRequirements...),
		"version":                           cmd.Identity.Version,
	}
	return map[string]any{
		"id":           cmd.ID,
		"name":         cmd.Name,
		"description":  cmd.Description,
		"safety_class": string(cmd.SafetyClass),
		"identity":     identity,
		"request":      req,
		"response":     resp,
	}
}

func toIntSlice(b []byte) []int {
	out := make([]int, len(b))
	for i, v := range b {
		out[i] = int(v)
	}
	return out
}
