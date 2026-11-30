package thermal

import (
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

// B524CircuitRawStatus defines the native one-byte status row for a circuit instance.
func B524CircuitRawStatus(instance byte) roweval.NativeRow[input.B524Selector] {
	return roweval.NativeRow[input.B524Selector]{
		ID:   "circuit_unknown_10",
		Unit: "raw",
		At:   input.B524Selector{Opcode: input.OpcodeLocal, Operation: input.OperationRead, Group: 0x02, Instance: instance, Register: 0x0020},
		Wire: layout(8, "unsigned"),
	}
}

// EvaluateB524CircuitRawStatus evaluates a circuit status reply with exactly one payload byte.
func EvaluateB524CircuitRawStatus(instance byte, acquired roweval.Acquired[input.B524Selector]) (roweval.Evaluation, error) {
	if len(acquired.Payload) != 1 {
		return roweval.Evaluation{}, nil
	}
	row := B524CircuitRawStatus(instance)
	acquired.Descriptors = descriptors[input.B524Selector]()
	return roweval.Evaluate(roweval.Table[input.B524Selector]{Native: []roweval.NativeRow[input.B524Selector]{row}}, acquired)
}
