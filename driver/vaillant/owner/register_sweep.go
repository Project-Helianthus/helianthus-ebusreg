package owner

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

type sweepSample struct {
	read      native.RegisterRead
	raw       []byte
	at        time.Time
	freshness engine.WatchFreshnessProfile
}

type sweepKey struct {
	target byte
	native.RegisterSelector
}

type sweepDevice struct {
	target byte
	class  nativepoints.DeviceClass
}

type registerSweepState struct {
	mu        sync.Mutex
	scheduled map[string]bool
	samples   map[sweepKey]sweepSample
	attempted map[sweepKey]bool // accessed by the task worker only
}

func (s *registerSweepState) markScheduled(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scheduled == nil {
		s.scheduled = make(map[string]bool)
	}
	s.scheduled[key] = true
}

func (s *registerSweepState) snapshot(target byte) []native.RetainedRegister {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []native.RetainedRegister
	for key, sample := range s.samples {
		if key.target == target {
			entries = append(entries, sample.read.Retain(sample.raw, sample.at))
		}
	}
	return native.SelectRetainedRegisters(entries, nil, nil, "")
}

func (s *registerSweepState) sample(key sweepKey) (sweepSample, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sample, ok := s.samples[key]
	return sample, ok
}

// RetainedRegisters returns a detached sweep snapshot for the target address.
func (a *Acquisition) RetainedRegisters(target byte) []native.RetainedRegister {
	if a == nil || a.poller == nil {
		return nil
	}
	return a.poller.registerSweep.snapshot(target)
}

func (p *vaillantSemanticPoller) sweepRegisters(ctx context.Context) {
	if p.scheduler == nil || (p.bus == nil && p.sendFrameFn == nil) {
		return
	}
	p.mu.Lock()
	controller, boiler := p.controller, p.boilerAddress
	p.mu.Unlock()
	devices := []sweepDevice{
		{controller, nativepoints.DeviceClassController},
		{boiler, nativepoints.DeviceClassBoiler},
	}
	if p.reg != nil {
		p.reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
			// protocols/vaillant/ebus-vaillant-b509-heatpump-register-map.md defines distinct layouts for these identities.
			var class nativepoints.DeviceClass
			id := normalizeDeviceID(device.DeviceID)
			switch {
			case id == "EHP00":
				class = nativepoints.DeviceClassHeatPump
			case strings.HasPrefix(id, "HMU"):
				class = nativepoints.DeviceClassHeatPumpInterfaceUnit
			default:
				return true
			}
			devices = append(devices, sweepDevice{snapshotTargetAddressForRouting(device), class})
			return true
		})
	}

	s := &p.registerSweep
	if s.attempted == nil {
		s.attempted = make(map[sweepKey]bool)
	}
	for _, device := range devices {
		if device.target == 0 {
			continue
		}
		var family string
		var instances map[native.RegisterGroup][]byte
		if device.class == nativepoints.DeviceClassController {
			family = p.codebookFamily()
			scheduledGroups := make(map[byte]bool, len(remoteDeviceGroups))
			for _, group := range remoteDeviceGroups {
				scheduledGroups[group.group] = true
			}
			if !p.sweepReads(ctx, device.target, native.RegisterDiscovery(family, scheduledGroups)) {
				return
			}
			instances = p.registerSweepInstances()
			s.mu.Lock()
			for key, sample := range s.samples {
				if key.target != controller || key.Opcode != 6 || key.Register != deviceSlotConnected ||
					scheduledGroups[key.Group] || !bytes.Equal(sample.raw, []byte{1}) {
					continue
				}
				group := native.RegisterGroup{Opcode: 6, Group: key.Group}
				instances[group] = append(instances[group], key.Instance)
				if key.Group == 3 {
					ventilation := native.RegisterGroup{Opcode: 2, Group: 9}
					instances[ventilation] = append(instances[ventilation], key.Instance)
				}
			}
			s.mu.Unlock()
		}
		if !p.sweepReads(ctx, device.target, native.RegisterSweep(device.class, family, instances, nil)) {
			return
		}
	}
	s.attempted = nil
}

func (p *vaillantSemanticPoller) sweepReads(ctx context.Context, target byte, reads []native.RegisterRead) bool {
	for _, read := range reads {
		if !p.tasks.idleAvailable(ctx) {
			return false
		}
		key := sweepKey{target, read.Selector}
		if p.registerSweep.attempted[key] {
			continue
		}
		if !p.sweepRegister(ctx, key, read) {
			return false
		}
		p.registerSweep.attempted[key] = true
	}
	return true
}

func (p *vaillantSemanticPoller) registerSweepInstances() map[native.RegisterGroup][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	instances := make(map[native.RegisterGroup][]byte)
	add := func(opcode, group, instance byte) {
		key := native.RegisterGroup{Opcode: opcode, Group: group}
		instances[key] = append(instances[key], instance)
	}
	for instance, zone := range p.zones {
		if zone != nil && zone.Present {
			add(2, 3, instance)
		}
	}
	for instance, circuit := range p.circuits {
		if circuit != nil && circuit.Active {
			add(2, 2, instance)
		}
	}
	if p.solar != nil {
		add(2, 4, 0)
	}
	for instance := range p.solarCylinders {
		add(2, 5, instance)
	}
	for slot, present := range p.deviceSlotCache {
		if present {
			add(6, slot.Group, slot.Instance)
			if slot.Group == 3 {
				add(2, 9, slot.Instance)
			}
		}
	}
	return instances
}

func (p *vaillantSemanticPoller) sweepRegister(ctx context.Context, key sweepKey, read native.RegisterRead) bool {
	watch := sweepWatch(key)
	canonical := watch.Canonical()
	s := &p.registerSweep
	s.mu.Lock()
	scheduled := key.Opcode != 0x54 && s.scheduled[canonical]
	sample := s.samples[key]
	s.mu.Unlock()
	if scheduled {
		return true
	}

	// The sweep uses the same freshness policy while leaving the foreground
	// watch's cache untouched. The 54 extension has a distinct wire selector.
	descriptor := semanticReadWatchDescriptorDefault(watch)
	if p.watchObserver != nil && key.Opcode != 0x54 {
		if observation := p.watchObserver.Observe(watch); observation.HasDescriptor {
			descriptor = semanticReadWatchDescriptorFromObservation(watch, observation.Descriptor)
		}
	}
	maxAge, err := descriptor.EffectiveFreshnessTTL(EngineCollaborator{})
	if err != nil {
		descriptor = semanticReadWatchDescriptorDefault(watch)
		maxAge, _ = descriptor.EffectiveFreshnessTTL(EngineCollaborator{})
	}
	if !sample.at.IsZero() && p.now().Sub(sample.at) < maxAge {
		return true
	}

	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	if _, suspended := schedule.suspension(); suspended || !p.pollMu.TryLock() {
		return false
	}
	defer p.pollMu.Unlock()
	if _, suspended := schedule.suspension(); suspended || !p.readMu.TryLock() {
		return false
	}
	defer p.readMu.Unlock()
	if !p.tasks.idleAvailable(ctx) {
		return false
	}

	p.mu.Lock()
	source, timeout := p.source, p.requestTimeout
	controller := p.controller
	p.mu.Unlock()
	if key.Secondary == 0x24 && controller != key.target {
		return false
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}

	var receivedAt time.Time
	cacheKey := fmt.Sprintf("sweep/%s/%02x/%02x/%02x", canonical, key.Opcode, key.Group, key.Instance)
	value, err := p.scheduler.Get(ctx, cacheKey, maxAge, func(ctx context.Context) ([]byte, error) {
		request := read.Request(source, key.target)
		request.FrameType = protocol.FrameTypeInitiatorTarget
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		reply, err := p.sendSemanticFrame(reqCtx, request)
		if err != nil {
			return nil, err
		}
		if reply != nil {
			if payload, ok := sweepPayload(key.RegisterSelector, reply.Data); ok {
				receivedAt = p.now()
				return payload, nil
			}
		}
		return nil, fmt.Errorf("register sweep: missing matching reply")
	})
	if err == nil && !receivedAt.IsZero() {
		s.mu.Lock()
		if s.samples == nil {
			s.samples = make(map[sweepKey]sweepSample)
		}
		s.samples[key] = sweepSample{read: read, raw: bytes.Clone(value), at: receivedAt, freshness: descriptor.FreshnessProfile}
		s.mu.Unlock()
	}
	return true
}

func sweepWatch(key sweepKey) engine.WatchKey {
	if key.Secondary == 0x24 {
		return engine.NewB524WatchKey(key.target, key.Opcode, key.Group, key.Instance, key.Register)
	}
	return engine.NewB509WatchKey(key.target, key.Register)
}

func sweepPayload(key native.RegisterSelector, reply []byte) ([]byte, bool) {
	switch {
	case key.Secondary == 0x24:
		return parseB524ReadPayload(reply, key.Opcode, key.Group, key.Instance, key.Register)
	case key.Opcode == 0x54:
		if len(reply) < 4 || reply[0] != key.Group || reply[1]&1 == 0 ||
			reply[2] != byte(key.Register>>8) || reply[3] != byte(key.Register) {
			return nil, false
		}
		return reply[4:], true
	default:
		return parseB509ReadPayload(reply, key.Register)
	}
}
