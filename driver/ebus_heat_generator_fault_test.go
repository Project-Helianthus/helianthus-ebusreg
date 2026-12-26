package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

func TestFactoryPublishesOnlyTheBoilersCurrentFaultOnItsGenerator(t *testing.T) {
	for _, withController := range []bool{false, true} {
		name := "boiler without controller"
		if withController {
			name = "boiler with controller"
		}
		t.Run(name, func(t *testing.T) { testFactoryHeatGeneratorFault(t, withController) })
	}
}

func testFactoryHeatGeneratorFault(t *testing.T, withController bool) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const boiler, controller = 0x08, 0x15
	clear := bytes.Repeat([]byte{0xff}, 10)
	active := slices.Clone(clear)
	active[8], active[9] = 25, 0
	var response atomic.Pointer[[]byte]
	partial := clear[:8]
	response.Store(&partial)
	wire := &steppedPassWire{requested: make(chan struct{}), answer: func(command []byte) ([]byte, bool) {
		switch command[3] {
		case 0x24:
			return []byte{0}, !withController || command[1] != controller
		case 0x09:
			if command[1] == boiler && bytes.Equal(command[5:len(command)-1], []byte{0x0d, 0x18, 0}) {
				return []byte{0x0d, 0x18, 0, 0x80, 0x02}, true
			}
			return []byte{0}, true
		case 0x03:
			if bytes.Equal(command[5:len(command)-1], []byte{0, 1}) {
				if command[1] == boiler {
					return *response.Load(), true
				}
				if command[1] == controller {
					return active, true
				}
			}
		}
		return nil, false
	}}
	devices := registry.NewDeviceRegistry(nil)
	boilerIdentity := registry.DeviceInfo{Address: boiler, Manufacturer: "Vaillant", DeviceID: "BAI00", SerialNumber: "synthetic-boiler"}
	devices.Register(boilerIdentity)
	if withController {
		devices.Register(registry.DeviceInfo{Address: controller, Manufacturer: "Vaillant", DeviceID: "controller-700", SerialNumber: "synthetic-controller"})
	}
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observe)}, 0)
	bus.Run(ctx)
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		return owner.Substrate{Bus: bus, Transport: wire, Registry: devices}, nil
	})
	plans, err := factory.Plan(semdriver.Config{Instance: "vendor-devices", Enabled: true,
		Transport: json.RawMessage(`{"scan_source":49}`), Options: optionsWithoutStartupScan(t, nil)})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan = %v, %v", plans, err)
	}
	built, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatal(err)
	}
	steps := built.(*instance)
	steps.HoldPolling()
	start := time.Now()
	var elapsed atomic.Int64
	steps.SetPollTiming(func() time.Time { return start.Add(time.Duration(elapsed.Load())) }, func(context.Context, time.Duration) bool { return true })
	kernel := newVendorKernelSession(t)
	native := newIndexedSession(plans[0].Instance).registry.(*indexedRegistry)
	native.methods = make(map[semdriver.MemberKey]semdriver.NativeMethod)
	session := vendorKernelSession{native: native, kernel: kernel}
	if err := built.Start(ctx, session); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { built.Stop(context.Background()) })
	assertSteppedRefresh(t, steps.RunRefreshStep, "discovery")
	assertSteppedRefresh(t, steps.RunRefreshStep, "boiler_fast")
	wire.drainRequests()

	readBoilerID := func() semreg.ResourceID {
		t.Helper()
		row := readBusQuery[struct {
			ResourceID semreg.ResourceID `json:"resource_id"`
		}](t, native, "boiler_status", nil)
		if row.ResourceID == "" {
			t.Fatal("boiler_status has no resource_id")
		}
		return row.ResourceID
	}
	stepFault := func(payload *[]byte) semreg.Snapshot {
		t.Helper()
		response.Store(payload)
		assertSteppedRefresh(t, steps.RunRefreshStep, "current_error")
		want := []string{"b503:0001"}
		if withController {
			want = append(want, "b503:0001")
		}
		if got := wire.drainRequests(); !slices.Equal(got, want) {
			t.Fatalf("current-error requests = %v, want %v", got, want)
		}
		return vendorSnapshot(t, kernel)
	}
	missing := stepFault(&partial)
	assertGeneratorFault(t, missing, "", "", "")
	siblings := len(missing.Resources)
	activeSnapshot := stepFault(&active)
	firstGenerator := readBoilerID()
	fault := assertGeneratorFault(t, activeSnapshot, firstGenerator, "present", semreg.FreshnessFresh)
	if len(activeSnapshot.Capabilities) != 0 || len(activeSnapshot.Resources) != siblings {
		t.Fatalf("fault changed capabilities or sibling resources: %+v", activeSnapshot)
	}
	elapsed.Add(int64(10 * time.Minute))
	stale := assertGeneratorFault(t, stepFault(&partial), firstGenerator, "present", semreg.FreshnessStale)
	if stale.CandidateID != fault.CandidateID || stale.Times.ReceivedAt != fault.Times.ReceivedAt {
		t.Fatalf("partial response changed the retained sample: %+v", stale)
	}
	elapsed.Add(int64(5 * time.Minute))
	assertGeneratorFault(t, stepFault(&partial), "", "", "")
	elapsed.Add(int64(time.Second))
	assertGeneratorFault(t, stepFault(&clear), firstGenerator, "clear", semreg.FreshnessFresh)
	boilerIdentity.SerialNumber = "synthetic-replacement"
	devices.Register(boilerIdentity)
	elapsed.Add(int64(time.Second))
	assertGeneratorFault(t, stepFault(&partial), "", "", "")
	replacement := stepFault(&active)
	newGenerator := readBoilerID()
	if newGenerator == firstGenerator {
		t.Fatal("replacement inherited the original resource ID")
	}
	assertGeneratorFault(t, replacement, newGenerator, "present", semreg.FreshnessFresh)
	t.Log("public generator fault was clear, present, retained stale, expired and withdrawn on replacement; only existing B503 requests were sent")
}

func assertGeneratorFault(t *testing.T, snapshot semreg.Snapshot, generator semreg.ResourceID, token string, freshness semreg.Freshness) semreg.FactCandidate {
	t.Helper()
	const factID = "thermal.status.heat_generator_fault"
	var candidates []semreg.FactCandidate
	for _, fact := range snapshot.Facts {
		if fact.Key.FactID == factID {
			candidates = append(candidates, fact.Candidates...)
		}
	}
	if token == "" && len(candidates) == 0 {
		return semreg.FactCandidate{}
	}
	if len(candidates) != 1 || token == "" {
		t.Fatalf("generator candidates = %+v, want %q", candidates, token)
	}
	fact := candidates[0]
	if fact.Value == nil || fact.Value.Symbol == nil || fact.Value.Symbol.Token != token ||
		fact.Quality.Freshness != freshness || fact.Quality.Promotion != semreg.PromotionPromoted ||
		fact.Quality.Qualification != semreg.QualificationQualified || len(fact.Key.Dimensions) != 1 ||
		fact.Key.Dimensions[0].ID != "thermal.dimension.heat_generator" ||
		fact.Key.Dimensions[0].Value.Text == nil || *fact.Key.Dimensions[0].Value.Text != string(generator) {
		t.Fatalf("fault for %s = %+v, want %q / %s", generator, fact, token, freshness)
	}
	if !slices.ContainsFunc(snapshot.Resources, func(r semreg.Resource) bool {
		return r.ResourceID == generator && r.Kind == "resource.heat_generator"
	}) {
		t.Fatalf("fault subject %s has no generator in the graph", generator)
	}
	return fact
}
