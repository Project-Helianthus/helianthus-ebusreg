//go:build ebus_b503_fixture && !release

package driver_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
)

func TestB503SyntheticFixtureRunsRegisteredMonitor(t *testing.T) {
	const key, target = "b503-test", 0x15
	ctx := context.Background()
	factory, frames := driver.NewB503SyntheticFixture(t, key)
	assertSession := func(state string, owned bool) {
		t.Helper()
		got, err := factory.LiveMonitorSession(key, target)
		if err != nil || got.State != state || got.Owned != owned {
			t.Fatalf("session = %+v, %v, want %s owned=%t", got, err, state, owned)
		}
	}
	assertFrames := func(want ...string) {
		t.Helper()
		if got := frames(); !slices.Equal(got, want) {
			t.Fatalf("requests = %v, want %v", got, want)
		}
	}
	assertSession("Idle", false)
	assertFrames()
	if got, err := factory.AvailabilityAt(key, ctx, target); err != nil || got != "AVAILABLE" {
		t.Fatalf("initial availability = %q, %v", got, err)
	}
	assertFrames("10>15 b503:0001")

	enabled, err := factory.LiveMonitor(key, ctx, "enable", "", target)
	if err != nil || enabled.IssuerToken == "" {
		t.Fatalf("enable did not issue an ownership token: %v", err)
	}
	assertSession("Active", true)
	assertFrames("10>15 b503:0003")
	if _, err := factory.LiveMonitor(key, ctx, "disable", enabled.IssuerToken+"-other", target); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("disable with wrong token = %v, want SESSION_BUSY", err)
	}
	if _, err := factory.LiveMonitor(key, ctx, "disable", enabled.IssuerToken, 0x08); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("disable at wrong target = %v, want SESSION_BUSY", err)
	}
	if _, err := factory.LiveMonitor("other", ctx, "disable", enabled.IssuerToken, target); err == nil || err.Message != `instance "other" was not constructed by this factory` {
		t.Fatalf("disable on wrong instance = %v, want unknown instance", err)
	}
	assertSession("Active", true)
	assertFrames()

	if read, err := factory.LiveMonitor(key, ctx, "read", "", target); err != nil || read.RawHex != "ab01" {
		t.Fatalf("monitor read = %q, %v", read.RawHex, err)
	}
	assertFrames("10>15 b503:0003")
	if disabled, err := factory.LiveMonitor(key, ctx, "disable", enabled.IssuerToken, target); err != nil || !disabled.Disabled {
		t.Fatalf("monitor disable = %t, %v", disabled.Disabled, err)
	}
	assertSession("Idle", false)
	assertFrames("10>15 b503:0003")
	if _, err := factory.LiveMonitor(key, ctx, "read", "", target); err == nil || err.Code != "SESSION_BUSY" {
		t.Fatalf("read after release = %v, want SESSION_BUSY", err)
	}
	assertFrames()
}
