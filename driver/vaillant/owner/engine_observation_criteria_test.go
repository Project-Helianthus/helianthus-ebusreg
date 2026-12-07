package owner

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

func TestStrongDiscoveryEvidenceForRegisterReply(t *testing.T) {
	request := []byte{0x06, 0x00, 0x03, 0x01, 0x22, 0x00}
	reply := []byte{0x00, 0x03, 0x22, 0x00, 0x12, 0x34}
	shiftedRequest := []byte{0x02, 0x01, 0x04, 0x02, 0x33, 0x11}
	shiftedReply := []byte{0x99, 0x88, 0x04, 0x33, 0x11}
	tests := []struct {
		name        string
		primary     byte
		secondary   byte
		requestData []byte
		replyData   []byte
		want        bool
	}{
		{"coherent echo", 0xB5, 0x24, request, reply, true},
		{"shifted echo", 0xB5, 0x24, shiftedRequest, shiftedReply, true},
		{"header only", 0xB5, 0x24, request, reply[:4], true},
		{"long request", 0xB5, 0x24, append(request, 0x99), reply, true},
		{"incoherent echo", 0xB5, 0x24, request, []byte{0x99, 0x99, 0x99, 0x99}, false},
		{"short reply", 0xB5, 0x24, request, reply[:3], false},
		{"short shifted echo", 0xB5, 0x24, shiftedRequest, shiftedReply[:4], false},
		{"short request", 0xB5, 0x24, request[:5], reply, false},
		{"wrong group", 0xB5, 0x24, request, []byte{0x00, 0x04, 0x22, 0x00}, false},
		{"wrong low address byte", 0xB5, 0x24, request, []byte{0x00, 0x03, 0x23, 0x00}, false},
		{"wrong high address byte", 0xB5, 0x24, request, []byte{0x00, 0x03, 0x22, 0x01}, false},
		{"wrong shifted group", 0xB5, 0x24, shiftedRequest, []byte{0x99, 0x88, 0x05, 0x33, 0x11}, false},
		{"wrong shifted low address byte", 0xB5, 0x24, shiftedRequest, []byte{0x99, 0x88, 0x04, 0x34, 0x11}, false},
		{"wrong shifted high address byte", 0xB5, 0x24, shiftedRequest, []byte{0x99, 0x88, 0x04, 0x33, 0x12}, false},
		{"wrong primary", 0xB4, 0x24, request, reply, false},
		{"wrong secondary", 0xB5, 0x25, request, reply, false},
	}

	collaborator := EngineCollaborator{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := protocol.Frame{Primary: tt.primary, Secondary: tt.secondary, Data: tt.requestData}
			reply := protocol.Frame{Data: tt.replyData}
			if got := collaborator.IsStrongDiscoveryEvidence(request, reply); got != tt.want {
				t.Fatalf("IsStrongDiscoveryEvidence() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStrongDiscoveryEvidenceForIdentityReply(t *testing.T) {
	reply := []byte{0x99, 0x99, 0x99, 0x99, 0x99}
	tests := []struct {
		name        string
		primary     byte
		secondary   byte
		requestData []byte
		replyData   []byte
		want        bool
	}{
		{"four byte reply", 0xB5, 0x09, []byte{0x29}, reply[:4], true},
		{"long exchange", 0xB5, 0x09, []byte{0x29, 0x00}, reply, true},
		{"short reply", 0xB5, 0x09, []byte{0x29}, reply[:3], false},
		{"wrong command", 0xB5, 0x09, []byte{0x28, 0x29}, reply[:4], false},
		{"empty request", 0xB5, 0x09, nil, reply[:4], false},
		{"wrong primary", 0xB4, 0x09, []byte{0x29}, reply[:4], false},
		{"wrong secondary", 0xB5, 0x16, []byte{0x29}, reply[:4], false},
		{"unrelated pair", 0x07, 0x04, []byte{0x29}, reply[:4], false},
	}

	collaborator := EngineCollaborator{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := protocol.Frame{Primary: tt.primary, Secondary: tt.secondary, Data: tt.requestData}
			reply := protocol.Frame{Data: tt.replyData}
			if got := collaborator.IsStrongDiscoveryEvidence(request, reply); got != tt.want {
				t.Fatalf("IsStrongDiscoveryEvidence() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestImplementedFamilyUsesExactLabels(t *testing.T) {
	tests := []struct {
		family string
		want   bool
	}{
		{"B509", true},
		{"B516", true},
		{"B524", true},
		{"B555", true},
		{"0704", false},
		{"b509", false},
		{"B510", false},
		{"", false},
	}
	collaborator := EngineCollaborator{}
	for _, tt := range tests {
		if got := collaborator.IsImplementedFamily(tt.family); got != tt.want {
			t.Errorf("IsImplementedFamily(%q) = %v, want %v", tt.family, got, tt.want)
		}
	}
}
