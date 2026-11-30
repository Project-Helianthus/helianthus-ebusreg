package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

func decodeHeatPumpDHW(logical []byte) (json.RawMessage, error) {
	view := catalogvaillant.B512DHWViewInterpret(catalogvaillant.B512DHWViewFamily,
		catalogvaillant.B512DHWViewVariant, "positive", logical)
	return json.Marshal(view)
}
