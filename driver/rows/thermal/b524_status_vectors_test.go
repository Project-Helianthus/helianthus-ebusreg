package thermal

import (
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func TestB524CircuitRawStatus(t *testing.T) {
	const instance = 3
	selector := input.B524Selector{Opcode: 2, Operation: 0, Group: 2, Instance: instance, Register: 0x20}
	row := B524CircuitRawStatus(instance)
	if row.At != selector || row.ID != "circuit_unknown_10" || row.Unit != "raw" {
		t.Fatalf("raw row %+v", row)
	}
	for _, vector := range []struct {
		name, raw, coefficient string
		sel                    input.B524Selector
	}{
		{"zero", "00", "0", selector},
		{"raw_byte", "ff", "255", selector},
		{"absent", "", "", selector},
		{"wide", "1234", "", selector},
		{"temperature_width", "00002842", "", selector},
		{"opcode", "00", "", input.B524Selector{Opcode: 6, Group: 2, Instance: instance, Register: 0x20}},
		{"operation", "00", "", input.B524Selector{Opcode: 2, Operation: 1, Group: 2, Instance: instance, Register: 0x20}},
		{"group", "00", "", input.B524Selector{Opcode: 2, Group: 3, Instance: instance, Register: 0x20}},
		{"instance", "00", "", input.B524Selector{Opcode: 2, Group: 2, Instance: 4, Register: 0x20}},
		{"register", "00", "", input.B524Selector{Opcode: 2, Group: 2, Instance: instance, Register: 0x08}},
	} {
		t.Run(vector.name, func(t *testing.T) {
			got, err := EvaluateB524CircuitRawStatus(instance, roweval.Acquired[input.B524Selector]{
				Selector: vector.sel, Payload: octets(t, vector.raw),
			})
			if err != nil || got.Candidate != nil {
				t.Fatalf("evaluation %+v, error %v", got, err)
			}
			if vector.coefficient == "" {
				if got.Native != nil {
					t.Fatalf("unexpected native value %+v", got.Native)
				}
				return
			}
			if got.Native == nil || got.Native.Value == nil || got.Native.Value.Quantity == nil {
				t.Fatalf("missing native quantity: %+v", got.Native)
			}
			quantity := got.Native.Value.Quantity
			if quantity.Number.Coefficient != vector.coefficient || quantity.Number.Exponent10 != 0 || quantity.Unit != "raw" {
				t.Fatalf("raw value %+v", quantity)
			}
		})
	}

	for _, legacy := range input.ExtendedRows() {
		if !legacy.Matches(selector) {
			continue
		}
		for _, decode := range legacy.Decodes {
			if decode.Codec != input.CodecNotSent {
				t.Errorf("legacy row %s can read the raw status with %s", legacy.ID, decode.Codec)
			}
		}
	}
}
