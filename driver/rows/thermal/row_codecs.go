package thermal

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"strings"

	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

func layout(width uint16, codec string) roweval.Layout {
	return roweval.Layout{Width: width, Codec: codec, BitOrder: "lsb0", ByteOrder: "little_endian", WordOrder: "native"}
}

func descriptors[S any]() roweval.Descriptors[S] {
	identity := func(raw uint64, _ uint16) (uint64, error) { return raw, nil }
	order := roweval.Order{Decode: identity, Encode: identity}
	return roweval.Descriptors[S]{
		BitOrders:  map[string]roweval.Order{"lsb0": order},
		ByteOrders: map[string]roweval.Order{"little_endian": order},
		WordOrders: map[string]roweval.Order{"native": order},
		Codecs: map[string]roweval.Codec{
			"unsigned": readCodec(func(raw uint64, _ uint16) string { return strconv.FormatUint(raw, 10) }),
			"signed":   readCodec(func(raw uint64, _ uint16) string { return strconv.FormatInt(int64(int16(raw)), 10) }),
			"float32": readCodec(func(raw uint64, _ uint16) string {
				return strconv.FormatFloat(float64(math.Float32frombits(uint32(raw))), 'f', -1, 32)
			}),
		},
	}
}

func readCodec(format func(uint64, uint16) string) roweval.Codec {
	return roweval.Codec{
		Decode: func(raw uint64, width uint16) (semreg.Decimal, error) { return decimal(format(raw, width)) },
		Encode: func(semreg.Decimal, uint16) (uint64, error) { return 0, errors.New("read-only codec") },
	}
}

func decimal(text string) (semreg.Decimal, error) {
	whole, fraction, _ := strings.Cut(text, ".")
	digits := whole + fraction
	exponent := -int32(len(fraction))
	canonical := strings.TrimLeft(strings.TrimPrefix(digits, "-"), "0")
	if canonical == "" {
		return semreg.Decimal{Coefficient: "0"}, nil
	}
	short := strings.TrimRight(canonical, "0")
	exponent += int32(len(canonical) - len(short))
	if strings.HasPrefix(digits, "-") {
		short = "-" + short
	}
	out := semreg.Decimal{Coefficient: short, Exponent10: exponent}
	return out, out.Validate()
}

// B509Observation holds the matched native row, raw payload and any decoded result.
type B509Observation struct {
	Row        B509Row
	Raw        []byte
	Evaluation roweval.Evaluation
}

// interfaceReplyHasValue reports whether reply is the reply with a value to the
// data-point read body 54 02 00 REG TYPE: 02 01 REG TYPE and four value bytes.
// The reply 02 08 REG TYPE carries no value.
func interfaceReplyHasValue(body string, reply []byte) bool {
	return len(reply) == 8 && bytes.HasPrefix(reply, []byte{body[1], 0x01, body[3], body[4]})
}

// EvaluateB509 matches a reading, preserves its raw payload and evaluates it when
// a layout is available. The payload of a heat pump interface unit reading is the
// whole reply; only the reply with a value for the selector is evaluated.
func EvaluateB509(policy semreg.PolicyID, acquired roweval.Acquired[B509Selector]) (B509Observation, error) {
	for _, row := range B509Rows() {
		if row.Selector != acquired.Selector {
			continue
		}
		out := B509Observation{Row: row, Raw: append([]byte(nil), acquired.Payload...)}
		if row.Layout.Width == 0 || len(out.Raw) == 0 {
			return out, nil
		}
		if row.Selector.Class == heatPumpInterface && !interfaceReplyHasValue(row.Selector.Body, out.Raw) {
			return out, nil
		}
		acquired.Descriptors = descriptors[B509Selector]()
		var err error
		out.Evaluation, err = roweval.Evaluate(B509Table(policy), acquired)
		return out, err
	}
	return B509Observation{}, nil
}
