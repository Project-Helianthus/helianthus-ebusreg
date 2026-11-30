package thermal

import (
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"
)

func TestB524SystemQuickModeVectors(t *testing.T) {
	want := []B524QuickMode{
		{0, "dormant", ""},
		{1, "ventilation", "thermal.overrun.one_time_ventilation"},
		{2, "party", "thermal.overrun.party"},
		{3, "away", "thermal.overrun.one_day_away"},
		{4, "one_day_at_home", "thermal.overrun.one_day_at_home"},
	}
	for _, m := range want {
		if got, ok := B524SystemQuickMode(2, 0, 0, 0x74, m.Code); !ok || got != m {
			t.Errorf("code %d: %+v, matched %t", m.Code, got, ok)
		}
	}
	for _, v := range []struct {
		op, group, instance byte
		register            uint16
		code                byte
	}{
		{1, 0, 0, 0x74, 2}, {2, 1, 0, 0x74, 2}, {2, 0, 1, 0x74, 2},
		{2, 0, 0, 0x16, 2}, {2, 0, 0, 0x74, 0xff},
	} {
		if got, ok := B524SystemQuickMode(v.op, v.group, v.instance, v.register, v.code); ok {
			t.Errorf("unexpected quick-mode match %+v for %+v", got, v)
		}
	}
}

func TestB524FrostWriteVectors(t *testing.T) {
	rows := B524FrostWrites()
	if len(rows) != 2 || rows[0].Name != "frost_protection_delay_time" || rows[1].Name != "circuit_frost_protection_mode" {
		t.Fatalf("frost rows %+v", rows)
	}
	for _, v := range []struct {
		row            int
		instance       byte
		circuit, value uint16
		declared       bool
		limits         *FrostLimits
		body           string
	}{
		{0, 0, 0, 12, true, nil, "0201000003000c00"},
		{1, 2, 1, 1, true, nil, "020102020e000100"},
		{0, 0, 0, 13, true, nil, ""},
		{0, 1, 0, 12, true, nil, ""},
		{1, 2, 1, 2, true, nil, ""},
		{1, 2, 0, 1, true, nil, ""},
		{1, 2, 1, 1, false, nil, ""},
		{0, 0, 0, 4, true, &FrostLimits{2, 8, 2}, "0201000003000400"},
		{0, 0, 0, 3, true, &FrostLimits{2, 8, 2}, ""},
		{0, 0, 0, 1, true, &FrostLimits{2, 8, 2}, ""},
		{0, 0, 0, 10, true, &FrostLimits{2, 8, 2}, ""},
	} {
		got, ok := rows[v.row].Request(v.instance, v.circuit, v.declared, v.value, v.limits)
		if ok != (v.body != "") || !reflect.DeepEqual(got, expectedPayload(t, v.body)) {
			t.Errorf("%+v: request %x, admitted %t", v, got, ok)
		}
	}
	for _, r := range rows {
		if r.Readback(1, octets(t, "0100")) != operation.ReadbackConfirms ||
			r.Readback(1, octets(t, "0001")) != operation.ReadbackContradicts ||
			r.Readback(1, octets(t, "01")) != operation.ReadbackInconclusive {
			t.Errorf("%s readback", r.Name)
		}
	}
}

func expectedPayload(t *testing.T, body string) []byte {
	t.Helper()
	if body == "" {
		return nil
	}
	return octets(t, body)
}
