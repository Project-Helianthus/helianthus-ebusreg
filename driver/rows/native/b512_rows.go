package native

import (
	"encoding/json"

	catalogvaillant "github.com/Project-Helianthus/helianthus-ebusreg/catalog/vaillant"
)

// HeatPumpHydraulicsRead requests the HMU B512 shape whose reply offsets are unresolved.
func HeatPumpHydraulicsRead() RegisterRead {
	return RegisterRead{
		Selector: RegisterSelector{Primary: 0xb5, Secondary: 0x12, Opcode: 0x13},
		Name:     "heat_pump_hydraulics", Level: "Hypothesis", serviceData: []byte{0x13, 0},
	}
}

func decodeHeatPumpDHW(logical []byte) (json.RawMessage, error) {
	view := catalogvaillant.B512DHWViewInterpret(catalogvaillant.B512DHWViewFamily,
		catalogvaillant.B512DHWViewVariant, "positive", logical)
	return json.Marshal(view)
}
