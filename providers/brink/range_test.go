package brink

import (
	"testing"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	brinkcat "github.com/Project-Helianthus/helianthus-ebusreg/catalog/brink"
)

func TestBrinkParameterWriteRefusesValuesOutsideTheRange(t *testing.T) {
	ranged := 0
	for id := range 256 {
		parameter, ok := brinkcat.ParameterByID(byte(id))
		if !ok || !parameter.RangeKnown {
			continue
		}
		ranged++
		low, high := int64(parameter.Min*float64(parameter.Divisor)), int64(parameter.Max*float64(parameter.Divisor))
		for value, want := range map[int64]bool{low - 1: false, low: true, high: true, high + 1: false} {
			_, err := buildParameterWrite(map[string]any{"id": byte(id), "value": value})
			if (err == nil) != want {
				t.Errorf("parameter %#02x value %d: error %v", id, value, err)
			}
		}
	}
	// Every parameter but the bus speed has a stated range.
	if ranged != 82 {
		t.Fatalf("ranged parameters = %d", ranged)
	}
	assertNoSend(t, 0x3C, methodParameterWrite,
		map[string]any{"source": byte(0x10), "id": byte(0x01), "value": 49}, ebuserrors.ErrInvalidPayload)
}

func TestBrinkFanModeRefusesValuesOutsideTheTable(t *testing.T) {
	for _, method := range []string{methodFanModeTemporary, methodFanModePersistent} {
		for mode := range 4 {
			invokeOK(t, 0x3C, method, map[string]any{"source": byte(0x10), "mode": mode}, 0x40,
				map[string]byte{methodFanModeTemporary: 0xA1, methodFanModePersistent: 0xCB}[method], nil)
		}
		assertNoSend(t, 0x3C, method, map[string]any{"source": byte(0x10), "mode": 4}, ebuserrors.ErrInvalidPayload)
	}
}
