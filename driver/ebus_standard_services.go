package driver

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/catalog/ebusstandard"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/standard"
)

var embeddedStandardServer = sync.OnceValue(func() *standard.Server {
	return standard.NewServer(ebusstandard.MustEmbeddedCatalog())
})

// StandardServicesList lists the services in the embedded eBUS catalog.
func (f *Factory) StandardServicesList() map[string]any {
	return embeddedStandardServer().ServicesList()
}

// StandardCommandsList lists the embedded commands, optionally filtered by primary byte.
func (f *Factory) StandardCommandsList(pb *uint8) (map[string]any, error) {
	return embeddedStandardServer().CommandsList(pb)
}

// StandardCommandGet looks up an embedded command by ID.
func (f *Factory) StandardCommandGet(id string) (map[string]any, error) {
	return embeddedStandardServer().CommandGet(id)
}

// StandardDecode identifies observed payload bytes using the embedded catalog.
func (f *Factory) StandardDecode(pb, sb uint8, direction, frameType, payloadHex string) (map[string]any, error) {
	return embeddedStandardServer().Decode(standard.DecodeInput{
		PB: pb, SB: sb, Direction: direction, FrameType: frameType, PayloadHex: payloadHex,
	})
}

// StandardErrorKind classifies errors returned by standard catalog queries.
func (f *Factory) StandardErrorKind(err error) string {
	switch {
	case errors.Is(err, standard.ErrUnknownCommand):
		return "UNKNOWN_COMMAND"
	case errors.Is(err, standard.ErrInvalidPayload):
		return "INVALID_PAYLOAD"
	default:
		return ""
	}
}

// StandardResponderCapability returns the JSON capability of a planned instance's transport.
func (f *Factory) StandardResponderCapability(instance semdriver.InstanceKey) ([]byte, bool, error) {
	if f == nil {
		return nil, false, errors.New("nil factory")
	}
	f.mu.Lock()
	cfg, planned := f.planned[instance]
	f.mu.Unlock()
	if !planned {
		return nil, false, fmt.Errorf("instance %q was not planned by this factory", instance)
	}
	capability, ok := standard.ResponderCapabilityFor(cfg.TransportConfig)
	if !ok {
		return nil, false, nil
	}
	document, err := json.Marshal(capability)
	return document, true, err
}
