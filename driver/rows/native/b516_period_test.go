package native

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestStatisticsReplyDoesNotAliasReservedPeriods(t *testing.T) {
	body := make([]byte, 11)
	binary.LittleEndian.PutUint32(body[7:], math.Float32bits(1000))
	for _, period := range []byte{0, 1, 2, 3, 8, 9, 10, 11} {
		body[0] = period
		got := parseStatisticsReply(body)
		if period > 3 {
			if got.Period != nil || got.Value != nil {
				t.Errorf("reserved period %#02x decoded as %+v", period, got)
			}
			continue
		}
		if got.Period == nil || *got.Period != period || got.Value == nil || *got.Value != 1 {
			t.Errorf("supported period %#02x decoded as %+v", period, got)
		}
	}
}
