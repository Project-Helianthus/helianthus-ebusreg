package owner

import (
	"context"
	"sync"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

const publicationHubBufferSize = 16

type publicationHubSubscriber struct {
	ch chan interface{}
}

// publicationEvents is the neutral sink the publication owner emits its
// published updates to; a consumer connects it to its own broadcast path.
type publicationEvents interface {
	PublishZoneUpdate(zone output.Zone)
	PublishDHWUpdate(status *output.DhwStatus)
	PublishEnergyUpdate(totals *output.EnergyTotals)
	PublishBoilerStatusUpdate(status *output.BoilerStatus)
	PublishRadioDevicesUpdate(devices []output.RadioDevice)
}

// PublicationUpdate is one kind of published update: its name and the feed of
// its payloads. Subscribe opens a feed that ends when ctx ends. A subscriber
// that falls behind misses updates; it never delays the publication.
type PublicationUpdate struct {
	Name      string
	Subscribe func(ctx context.Context) (chan interface{}, error)
}

// PublicationUpdates returns the kinds of update this owner publishes.
func (a *Acquisition) PublicationUpdates() []PublicationUpdate {
	hub := a.publications
	return []PublicationUpdate{
		{"zone_update", hub.SubscribeZones},
		{"dhw_update", hub.SubscribeDHW},
		{"energy_update", hub.SubscribeEnergy},
		{"boiler_status_update", hub.SubscribeBoiler},
		{"radio_devices_update", hub.SubscribeRadioDevices},
	}
}

// publicationHub fans the published updates out to buffered subscribers; a
// subscriber whose buffer is full misses the update.
type publicationHub struct {
	mu      sync.RWMutex
	zones   map[uint64]*publicationHubSubscriber
	dhw     map[uint64]*publicationHubSubscriber
	energy  map[uint64]*publicationHubSubscriber
	boiler  map[uint64]*publicationHubSubscriber
	radio   map[uint64]*publicationHubSubscriber
	nextID  uint64
	observe func(kind string, payload any)
	state   *retainedSemanticState // names the resource of each update for the subscribers
}

func newPublicationHub() *publicationHub {
	return &publicationHub{
		zones:  make(map[uint64]*publicationHubSubscriber),
		dhw:    make(map[uint64]*publicationHubSubscriber),
		energy: make(map[uint64]*publicationHubSubscriber),
		boiler: make(map[uint64]*publicationHubSubscriber),
		radio:  make(map[uint64]*publicationHubSubscriber),
	}
}

func (hub *publicationHub) SubscribeZones(ctx context.Context) (chan interface{}, error) {
	return hub.subscribe(ctx, hub.zones)
}

func (hub *publicationHub) SubscribeDHW(ctx context.Context) (chan interface{}, error) {
	return hub.subscribe(ctx, hub.dhw)
}

func (hub *publicationHub) SubscribeEnergy(ctx context.Context) (chan interface{}, error) {
	return hub.subscribe(ctx, hub.energy)
}

func (hub *publicationHub) SubscribeBoiler(ctx context.Context) (chan interface{}, error) {
	return hub.subscribe(ctx, hub.boiler)
}

func (hub *publicationHub) SubscribeRadioDevices(ctx context.Context) (chan interface{}, error) {
	return hub.subscribe(ctx, hub.radio)
}

func (hub *publicationHub) PublishZoneUpdate(zone output.Zone) {
	hub.observeUpdate("zone", zone)
	if hub.state != nil {
		zone.ResourceID = hub.state.zoneResource(zone.ID)
	}
	hub.publish(hub.zones, zone)
}

func (hub *publicationHub) PublishDHWUpdate(status *output.DhwStatus) {
	hub.observeUpdate("dhw", status)
	if status == nil {
		return
	}
	named := *status
	if hub.state != nil {
		named.ResourceID = hub.state.hotWaterResource()
	}
	hub.publish(hub.dhw, &named)
}

func (hub *publicationHub) PublishEnergyUpdate(totals *output.EnergyTotals) {
	hub.observeUpdate("energy", totals)
	if totals == nil {
		return
	}
	hub.publish(hub.energy, totals)
}

func (hub *publicationHub) PublishBoilerStatusUpdate(status *output.BoilerStatus) {
	hub.observeUpdate("boiler", status)
	if status == nil {
		return
	}
	named := *status
	if hub.state != nil {
		named.ResourceID = hub.state.boilerResource()
	}
	hub.publish(hub.boiler, &named)
}

func (hub *publicationHub) PublishRadioDevicesUpdate(devices []output.RadioDevice) {
	hub.observeUpdate("radio_devices", devices)
	out := make([]output.RadioDevice, len(devices))
	for i, device := range devices {
		out[i] = cloneRadioDevice(device)
	}
	hub.publish(hub.radio, out)
}

// zoneResource, hotWaterResource and boilerResource name the resource that the
// query view gives the same record when the update is published.
func (provider *retainedSemanticState) zoneResource(id string) *string {
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return zoneResourceID(provider.publishedResourcesLocked().Zones, id)
}

func (provider *retainedSemanticState) hotWaterResource() *string {
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return resourceIDPtr(provider.publishedResourcesLocked().HotWater)
}

func (provider *retainedSemanticState) boilerResource() *string {
	provider.mu.RLock()
	defer provider.mu.RUnlock()
	return resourceIDPtr(provider.publishedResourcesLocked().Boiler)
}

func (hub *publicationHub) observeUpdate(kind string, payload any) {
	if hub.observe != nil {
		hub.observe(kind, payload)
	}
}

func (hub *publicationHub) subscribe(ctx context.Context, subscribers map[uint64]*publicationHubSubscriber) (chan interface{}, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sub := &publicationHubSubscriber{ch: make(chan interface{}, publicationHubBufferSize)}
	hub.mu.Lock()
	hub.nextID++
	id := hub.nextID
	subscribers[id] = sub
	hub.mu.Unlock()

	go func() {
		<-ctx.Done()
		hub.mu.Lock()
		defer hub.mu.Unlock()
		delete(subscribers, id)
		close(sub.ch)
	}()
	return sub.ch, nil
}

// publish sends under the lock that a leaving subscriber takes to close its
// channel, so an update never meets a closed channel. The sends do not wait.
func (hub *publicationHub) publish(subscribers map[uint64]*publicationHubSubscriber, payload any) {
	hub.mu.RLock()
	defer hub.mu.RUnlock()
	for _, sub := range subscribers {
		select {
		case sub.ch <- payload:
		default:
		}
	}
}
