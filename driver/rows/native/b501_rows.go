package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

func decodeLegacyReply(secondary byte) (json.RawMessage, error) {
	key := catalogvaillant.B501LegacySequenceKey{
		B501LegacySequenceFamily:        "legacy-interface",
		B501LegacySequenceVariant:       "legacy-computer-interface",
		B501LegacySequencePrimary:       0xb5,
		B501LegacySequenceSecondary:     &secondary,
		B501LegacySequenceDirection:     "initiator-to-initiator",
		B501LegacySequenceField:         "status",
		B501LegacySequenceAlternative:   "positive",
		B501LegacySequenceInstanceScope: "none",
	}
	if secondary == 0x02 {
		key.B501LegacySequenceField = "data"
		key.B501LegacySequenceAlternative = "none"
	}
	entry, _, err := catalogvaillant.B501LegacySequenceLookup(key)
	return entry, err
}
