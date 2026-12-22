package owner

import (
	"context"
	"encoding/json"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// updateKinds maps the name of each update to the host sink call of the same publication.
var updateKinds = []struct{ update, sinkCall string }{
	{"zone_update", "zone"},
	{"dhw_update", "dhw"},
	{"energy_update", "energy"},
	{"boiler_status_update", "boiler"},
	{"radio_devices_update", "radio_devices"},
}

func subscribeUpdate(t *testing.T, ctx context.Context, update PublicationUpdate) <-chan any {
	t.Helper()
	payloads, err := update.Subscribe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return payloads
}

func TestPublicationUpdatesReachEverySubscriberAndTheHostSink(t *testing.T) {
	sink := &recordingHostSink{}
	acquired, site := newHostSinkAcquisitionFixture(t, sink)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	updates := acquired.PublicationUpdates()
	if len(updates) != len(updateKinds) {
		t.Fatalf("the owner publishes %d kinds of update, want %d", len(updates), len(updateKinds))
	}
	feeds := map[string][2]<-chan any{}
	for i, kind := range updateKinds {
		if updates[i].Name != kind.update {
			t.Fatalf("update %d is %s, want %s", i, updates[i].Name, kind.update)
		}
		feeds[kind.sinkCall] = [2]<-chan any{subscribeUpdate(t, ctx, updates[i]), subscribeUpdate(t, ctx, updates[i])}
	}
	acquired.PrepareSteppedPass(ctx, site.clock.Now, site.clock.pause)
	published, seen := map[string]int{}, 0
	for _, step := range []string{
		"discovery", "state", "config", "circuits", "system", "energy", "schedules",
		"boiler_fast", "boiler_medium", "boiler_slow", "radio_devices", "function_module",
	} {
		if err := acquired.RunRefreshStep(ctx, step); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		// The feeds are drained after each step, before their buffers can fill.
		calls, _ := sink.snapshot()
		for _, call := range calls[seen:] {
			if call.replay != nil {
				continue // a retained view, not an update
			}
			published[call.name]++
			for number, feed := range feeds[call.name] {
				select {
				case payload := <-feed:
					if !reflect.DeepEqual(payload, call.value) {
						t.Errorf("%s: %s subscriber %d received %+v, the host sink %+v", step, call.name, number, payload, call.value)
					}
				default:
					t.Errorf("%s: %s subscriber %d missed an update of the host sink", step, call.name, number)
				}
			}
		}
		seen = len(calls)
	}
	for _, kind := range updateKinds {
		if published[kind.sinkCall] == 0 {
			t.Errorf("the pass published no %s", kind.update)
		}
		for number, feed := range feeds[kind.sinkCall] {
			if len(feed) != 0 {
				t.Errorf("%s subscriber %d received %d updates that the host sink did not", kind.update, number, len(feed))
			}
		}
	}
}

// TestPublicationUpdatesNameTheResourceOfTheQueryView publishes through an
// acquisition whose thermal graph has a committed publication, so the query view
// names a resource for each row. The host sink keeps receiving the plain record.
func TestPublicationUpdatesNameTheResourceOfTheQueryView(t *testing.T) {
	sink := &recordingHostSink{}
	acquired := NewAcquisition(Config{HostSink: sink}, Substrate{})
	publication := publicationOwner(acquired.poller)
	f := newJoinFixture(t, "synthetic-controller", "synthetic-generator")
	f.poller.publication = publication
	if err := output.RegisterQueryView(f.view, "synthetic", publication.state); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates := acquired.PublicationUpdates()
	zones, water, boiler := subscribeUpdate(t, ctx, updates[0]), subscribeUpdate(t, ctx, updates[1]), subscribeUpdate(t, ctx, updates[3])

	// expect compares the next event with the query view row at the given position.
	expect := func(label string, feed <-chan any, root, row string, position int, resource any) {
		t.Helper()
		var payload any
		select {
		case payload = <-feed:
		default:
			t.Fatalf("%s: no %s update", label, root)
		}
		encoded, err := output.EncodeQueryValue(payload)
		if err != nil {
			t.Fatal(err)
		}
		var event map[string]any
		if err := json.Unmarshal(encoded, &event); err != nil {
			t.Fatal(err)
		}
		raw, err := f.view.readers["query."+semdriver.MemberID(root)](ctx)
		if err != nil {
			t.Fatal(err)
		}
		var view any
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatal(err)
		}
		if rows, ok := view.([]any); ok {
			view = rows[position]
		}
		if !reflect.DeepEqual(any(event), view) {
			t.Errorf("%s: %s event\n%v, the query view has\n%v", label, row, event, view)
		}
		if event["resource_id"] != resource {
			t.Errorf("%s: %s event names resource %v, want %v", label, row, event["resource_id"], resource)
		}
	}
	publish := func(label string, temperature float64, resources map[string]string) {
		t.Helper()
		want := func(row string) any {
			if id, ok := resources[row]; ok {
				return id
			}
			return nil
		}
		publication.publishZoneViews([]vaillantZoneView{
			{instance: 0, snapshot: &vaillantZoneSnapshot{Instance: 0, Present: true, Name: "First"}},
			{instance: 2, snapshot: &vaillantZoneSnapshot{Instance: 2, Present: true, Name: label}},
		}, semanticSnapshotSourceLive)
		if len(zones) == 2 {
			expect(label, zones, "zones", "zones/0", 0, want("zones/0"))
		}
		expect(label, zones, "zones", "zones/1", 1, want("zones/1"))
		publication.publishDhwView(vaillantDhwView{snapshot: &vaillantDhwSnapshot{CurrentTempC: &temperature}}, semanticSnapshotSourceLive)
		expect(label, water, "dhw", "dhw/0", 0, want("dhw/0"))
		publication.publishBoilerStatusView(&vaillantBoilerSnapshot{FlowTemperatureC: &temperature}, semanticSnapshotSourceLive, nil)
		expect(label, boiler, "boiler_status", "boiler_status/0", 0, want("boiler_status/0"))
		publication.withdrawBoilerFlowTemperature()
		expect(label+", flow withdrawn", boiler, "boiler_status", "boiler_status/0", 0, want("boiler_status/0"))
	}
	publish("before the first commit", 40, nil)
	f.start(t)
	resources := f.graph(t)
	for _, row := range []string{"zones/1", "dhw/0", "boiler_status/0"} {
		if resources[row] == "" {
			t.Fatalf("the committed graph has no resource for %s", row)
		}
	}
	publish("after a commit", 41, resources)
	f.closeSession()
	publish("after the session", 42, nil)

	calls, _ := sink.snapshot()
	delivered := 0
	for _, call := range calls {
		if call.replay != nil {
			continue
		}
		delivered++
		var resource *string
		switch value := call.value.(type) {
		case output.Zone:
			resource = value.ResourceID
		case *output.DhwStatus:
			resource = value.ResourceID
		case *output.BoilerStatus:
			resource = value.ResourceID
		}
		if resource != nil {
			t.Errorf("the host sink received %s with resource %s", call.name, *resource)
		}
	}
	if delivered == 0 {
		t.Fatal("the host sink received no update")
	}
}

func TestPublicationHubNeverWaitsForASubscriber(t *testing.T) {
	hub := newPublicationHub()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stuck, err := hub.SubscribeZones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reading, err := hub.SubscribeZones(ctx)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 4 * publicationHubBufferSize {
			hub.PublishZoneUpdate(output.Zone{ID: "zone-1", Name: string(rune('a' + i))})
			if zone := (<-reading).(output.Zone); zone.Name != string(rune('a'+i)) {
				t.Errorf("update %d carried %q", i, zone.Name)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a subscriber that does not read delayed the publication")
	}
	if len(stuck) != publicationHubBufferSize {
		t.Fatalf("the subscriber that does not read holds %d updates, want its buffer of %d", len(stuck), publicationHubBufferSize)
	}
}

func TestPublicationHubSubscribersLeaveDuringPublication(t *testing.T) {
	hub := newPublicationHub()
	stop := make(chan struct{})
	var publishers sync.WaitGroup
	for range 2 {
		publishers.Add(1)
		go func() {
			defer publishers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					hub.PublishZoneUpdate(output.Zone{ID: "zone-1"})
					runtime.Gosched()
				}
			}
		}()
	}
	for range 500 {
		ctx, cancel := context.WithCancel(context.Background())
		zones, err := hub.SubscribeZones(ctx)
		if err != nil {
			t.Fatal(err)
		}
		<-zones
		cancel()
		for range zones { // ends when the hub closes the feed
		}
	}
	close(stop)
	publishers.Wait()
	if len(hub.zones) != 0 {
		t.Fatalf("%d subscribers remained", len(hub.zones))
	}
}
