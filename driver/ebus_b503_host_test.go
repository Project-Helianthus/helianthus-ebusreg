package driver_test

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
)

func TestFactoryB503HostReadsHistorySelectors(t *testing.T) {
	factory, frames := driver.B503HostFactoryForTest(t)
	ctx := context.Background()
	zero, selected := byte(0), byte(255)
	for _, tc := range []struct {
		index *byte
		want  int
	}{
		{index: nil, want: 6}, {index: &zero, want: 0}, {index: &selected, want: 255},
	} {
		record, err := factory.ErrorHistoryAt("host", ctx, 0x15, tc.index)
		if err != nil || record.Index != tc.want || record.FirstActiveError == nil || *record.FirstActiveError != 1 {
			t.Fatalf("error history for index %d = %+v, %v", tc.want, record, err)
		}
		record, err = factory.ServiceHistoryAt("host", ctx, 0x38, tc.index)
		if err != nil || record.Index != tc.want || record.FirstActiveError == nil || *record.FirstActiveError != 2 {
			t.Fatalf("service history for index %d = %+v, %v", tc.want, record, err)
		}
	}
	want := []string{"10>15 b503:0101", "10>38 b503:0102", "10>15 b503:010100",
		"10>38 b503:010200", "10>15 b503:0101ff", "10>38 b503:0102ff"}
	if got := frames(); !slices.Equal(got, want) {
		t.Fatalf("history requests = %v, want %v", got, want)
	}
}

func TestFactoryB503HostLimitsHistoryRequests(t *testing.T) {
	factory, frames := driver.B503HostFactoryForTest(t)
	ctx := context.Background()
	list, err := factory.ErrorsHistoryListWithLimit("host", ctx, 0x15, nil)
	if err != nil || list.Failure != nil || len(list.Records) != 5 {
		t.Fatalf("default history list = %+v, %v", list, err)
	}
	assertB503HostListFrames(t, frames(), 5)
	for limit := 1; limit <= 16; limit++ {
		list, err := factory.ErrorsHistoryListWithLimit("host", ctx, 0x15, &limit)
		if err != nil || list.Failure != nil || len(list.Records) != limit {
			t.Fatalf("history limit %d = %+v, %v", limit, list, err)
		}
		for i, record := range list.Records {
			if record.Index != i {
				t.Fatalf("history limit %d: record %d has index %d", limit, i, record.Index)
			}
		}
		assertB503HostListFrames(t, frames(), limit)
	}
	for _, invalid := range []int{-1, 0, 17} {
		list, err := factory.ErrorsHistoryListWithLimit("host", ctx, 0x15, &invalid)
		if err == nil || err.Code != "INVALID_ARGUMENT" || err.Message != "b503mcp: INVALID_ARGUMENT: limit must be between 1 and 16" ||
			err.Error() != err.Message || list.Records != nil || list.Failure != nil {
			t.Fatalf("invalid history limit %d = %+v, %v", invalid, list, err)
		}
		if got := frames(); len(got) != 0 {
			t.Fatalf("invalid limit %d sent %v", invalid, got)
		}
	}
	limit := 4
	list, err = factory.ErrorsHistoryListWithLimit("host", ctx, 0x38, &limit)
	if err != nil || len(list.Records) != 1 || list.Records[0].Index != 0 ||
		list.Records[0].FirstActiveError == nil || *list.Records[0].FirstActiveError != 1 ||
		list.Failure == nil || list.Failure.Index != 1 || list.Failure.Code != "DECODE_FAILED" ||
		list.Failure.Message != "b503: payload shorter than required for selector: Errorhistory wants 11 bytes, got 1" {
		t.Fatalf("partial history = %+v, %v", list, err)
	}
	if got, want := frames(), []string{"10>38 b503:010100", "10>38 b503:010101"}; !slices.Equal(got, want) {
		t.Fatalf("partial history requests = %v, want %v", got, want)
	}
}

func assertB503HostListFrames(t *testing.T, got []string, count int) {
	t.Helper()
	if len(got) != count {
		t.Fatalf("history requests = %v, want %d requests", got, count)
	}
	for i, frame := range got {
		if want := fmt.Sprintf("10>15 b503:0101%02x", i); frame != want {
			t.Fatalf("history request %d = %s, want %s", i, frame, want)
		}
	}
}

func TestFactoryB503HostReadsCurrentAndSharedMonitor(t *testing.T) {
	factory, frames := driver.B503HostFactoryForTest(t)
	ctx := context.Background()
	current, err := factory.ErrorsGet("host", ctx, 0x15)
	if err != nil || current.FirstActiveError == nil || *current.FirstActiveError != 1 ||
		len(current.Slots) != 5 || current.Slots[0] != nil || current.Slots[2] == nil || *current.Slots[2] != 0 {
		t.Fatalf("current error slots = %+v, %v", current, err)
	}
	current, err = factory.ServiceCurrentGet("host", ctx, 0x38)
	if err != nil || current.FirstActiveError == nil || *current.FirstActiveError != 2 ||
		len(current.Slots) != 5 || current.Slots[4] == nil || *current.Slots[4] != 0x38 {
		t.Fatalf("current service slots = %+v, %v", current, err)
	}
	if got, err := factory.Availability("host", ctx); err != nil || got != "AVAILABLE" {
		t.Fatalf("default availability = %q, %v", got, err)
	}
	enabled, err := factory.LiveMonitor("host", ctx, "enable", "", 0x15)
	if err != nil || enabled.IssuerToken == "" {
		t.Fatalf("enable did not issue a token: %v", err)
	}
	if got, err := factory.LiveMonitorSession("host", 0x38); err != nil || got.State != "Active" || !got.Owned {
		t.Fatalf("shared session = %+v, %v", got, err)
	}
	if got, err := factory.AvailabilityAt("host", ctx, 0x38); err != nil || got != "UNKNOWN" {
		t.Fatalf("availability at the other target during pending cleanup = %q, %v, want UNKNOWN", got, err)
	}
	if _, err := factory.LiveMonitor("host", ctx, "disable", enabled.IssuerToken, 0x38); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("disable at the other target = %v", err)
	}
	if got, err := factory.LiveMonitor("host", ctx, "read", "", 0x15); err != nil || got.RawHex != "ab01" {
		t.Fatalf("monitor read = %q, %v", got.RawHex, err)
	}
	if got, err := factory.LiveMonitor("host", ctx, "disable", enabled.IssuerToken, 0x15); err != nil || !got.Disabled {
		t.Fatalf("monitor disable = %t, %v", got.Disabled, err)
	}
	if got, err := factory.LiveMonitorSession("host", 0x15); err != nil || got.State != "Idle" || got.Owned {
		t.Fatalf("released session = %+v, %v", got, err)
	}
	want := []string{"10>15 b503:0001", "10>38 b503:0002", "10>08 b503:0001",
		"10>15 b503:0003", "10>15 b503:0003", "10>15 b503:0003"}
	if got := frames(); !slices.Equal(got, want) {
		t.Fatalf("current, availability and monitor requests = %v, want %v", got, want)
	}
}
