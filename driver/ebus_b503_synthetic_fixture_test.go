//go:build monitor_session_fixture && !release

package driver_test

import (
	"context"
	"slices"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
)

func newB503SyntheticConsumerFactory() *driver.Factory {
	return driver.NewFactory()
}

func TestB503SyntheticFixtureIsolatesRunningFactory(t *testing.T) {
	const key, target = "host", 0x15
	ctx := context.Background()
	receiver, receiverFrames := driver.B503HostFactoryForTest(t)
	owner, err := receiver.LiveMonitor(key, ctx, "enable", "", target)
	if err != nil || owner.IssuerToken == "" {
		t.Fatalf("receiver enable did not issue an ownership token: %v", err)
	}

	first, firstFrames := receiver.NewB503SyntheticFixture(t, key)
	second, secondFrames := receiver.NewB503SyntheticFixture(t, key)
	if first == receiver || second == receiver || first == second {
		t.Fatal("fixture construction reused a factory")
	}
	active, err := first.LiveMonitor(key, ctx, "enable", "", target)
	if err != nil || active.IssuerToken == "" {
		t.Fatalf("first fixture enable did not issue an ownership token: %v", err)
	}
	if got, err := second.LiveMonitorSession(key, target); err != nil || got.State != "Idle" || got.Owned {
		t.Fatalf("second fixture session = %+v, %v, want Idle and unowned", got, err)
	}
	if got, err := second.AvailabilityAt(key, ctx, target); err != nil || got != "AVAILABLE" {
		t.Fatalf("second fixture availability = %q, %v, want AVAILABLE", got, err)
	}
	if got, err := receiver.LiveMonitor(key, ctx, "disable", owner.IssuerToken, target); err != nil || !got.Disabled {
		t.Fatalf("receiver disable = %t, %v", got.Disabled, err)
	}
	if got, err := first.LiveMonitor(key, ctx, "disable", active.IssuerToken, target); err != nil || !got.Disabled {
		t.Fatalf("first fixture disable = %t, %v", got.Disabled, err)
	}

	monitorFrames := []string{"10>15 b503:0003", "10>15 b503:0003"}
	for _, wire := range []struct {
		name   string
		frames func() []string
		want   []string
	}{
		{"receiver", receiverFrames, monitorFrames},
		{"first fixture", firstFrames, monitorFrames},
		{"second fixture", secondFrames, []string{"10>15 b503:0001"}},
	} {
		if got := wire.frames(); !slices.Equal(got, wire.want) {
			t.Errorf("%s requests = %v, want %v", wire.name, got, wire.want)
		}
	}
}
