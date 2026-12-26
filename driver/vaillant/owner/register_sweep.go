package owner

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sweepSample struct {
	read       native.RegisterRead
	raw        []byte
	at         time.Time
	freshness  engine.WatchFreshnessProfile
	continuity registry.QualifiedIdentityContinuity
}

type sweepKey struct {
	target byte
	native.RegisterSelector
}

type sweepDevice struct {
	target byte
	class  nativepoints.DeviceClass
}

type sweepServiceReads struct {
	target byte
	reads  []native.RegisterRead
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
	return s.snapshotForContinuity(target, nil)
}

func (s *registerSweepState) snapshotForContinuity(target byte, continuity *registry.QualifiedIdentityContinuity) []native.RetainedRegister {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []native.RetainedRegister
	for key, sample := range s.samples {
		if key.target == target && (continuity == nil || *continuity == sample.continuity) {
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
	s := &p.registerSweep
	if s.attempted == nil {
		s.attempted = make(map[sweepKey]bool)
	}
	if p.reg != nil {
		var serviceReads []sweepServiceReads
		p.reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
			target := snapshotTargetAddressForRouting(device)
			if target == 0 {
				return true
			}
			if reads := native.FunctionModuleReads(strings.TrimSpace(device.DeviceID)); len(reads) != 0 {
				serviceReads = append(serviceReads, sweepServiceReads{target, reads})
			}
			// protocols/vaillant/ebus-vaillant-b509-heatpump-register-map.md defines distinct layouts for these identities.
			if class, ok := heatPumpRegisterClass(device.DeviceID); ok {
				devices = append(devices, sweepDevice{target, class})
			}
			return true
		})
		for _, device := range serviceReads {
			if !p.sweepReads(ctx, device.target, device.reads) {
				return
			}
		}
	}
	for _, device := range devices {
		if device.target == 0 {
			continue
		}
		var family string
		var instances map[native.RegisterGroup][]byte
		if device.class == nativepoints.DeviceClassController {
			if p.reg != nil {
				identity, _ := p.reg.LookupEntrySnapshot(device.target)
				family = controllerCodebookFamily(identity)
			}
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
		// The refrigerant task alone reads the refrigerant registers.
		refrigerant := make(map[native.RegisterSelector]bool)
		for _, read := range refrigerantRegisterReads(device.class) {
			refrigerant[read.Selector] = true
		}
		if !p.sweepReads(ctx, device.target, native.RegisterSweep(device.class, family, instances, refrigerant)) {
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
	var canonical string
	if watch != nil {
		canonical = watch.Canonical()
	}
	s := &p.registerSweep
	s.mu.Lock()
	scheduled := watch != nil && key.Opcode != 0x54 && s.scheduled[canonical]
	sample := s.samples[key]
	s.mu.Unlock()
	if scheduled {
		return true
	}

	// The sweep uses the same freshness policy while leaving the foreground
	// watch's cache untouched. The 54 extension has a distinct wire selector.
	freshness, maxAge := p.sweepFreshness(watch, key.Opcode)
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
	var witness registry.QualifiedIdentityWitness
	cacheKey := fmt.Sprintf("sweep/%02x/%02x/%02x/%02x/%02x/%02x/%04x",
		key.target, key.Primary, key.Secondary, key.Opcode, key.Group, key.Instance, key.Register)
	value, err := p.scheduler.Get(ctx, cacheKey, maxAge, func(ctx context.Context) ([]byte, error) {
		request := read.Request(source, key.target)
		request.FrameType = protocol.FrameTypeInitiatorTarget
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		witness = p.nativeDeviceWitness(key.target)
		reply, err := p.sendSemanticFrame(reqCtx, request)
		if err != nil {
			return nil, err
		}
		if reply != nil {
			if payload, ok := sweepPayload(key.RegisterSelector, reply.Data); ok {
				receivedAt = p.now()
				p.observeSweptControllerRead(request, read, witness, reply.Data, receivedAt, maxAge)
				p.retainDHWHeatSource(request, read.Selector, witness, reply.Data, payload, maxAge)
				return payload, nil
			}
		}
		return nil, fmt.Errorf("register sweep: missing matching reply")
	})
	if err == nil && !receivedAt.IsZero() {
		p.retainSweepSample(key, witness, sweepSample{read: read, raw: value, at: receivedAt, freshness: freshness})
	}
	return true
}

func (p *vaillantSemanticPoller) sweepFreshness(watch engine.WatchKey, opcode byte) (engine.WatchFreshnessProfile, time.Duration) {
	if watch == nil {
		return engine.WatchFreshnessProfileConfig, p.configInterval
	}
	descriptor := semanticReadWatchDescriptorDefault(watch)
	if p.watchObserver != nil && opcode != 0x54 {
		if observation := p.watchObserver.Observe(watch); observation.HasDescriptor {
			descriptor = semanticReadWatchDescriptorFromObservation(watch, observation.Descriptor)
		}
	}
	maxAge, err := descriptor.EffectiveFreshnessTTL(EngineCollaborator{})
	if err != nil {
		descriptor = semanticReadWatchDescriptorDefault(watch)
		maxAge, _ = descriptor.EffectiveFreshnessTTL(EngineCollaborator{})
	}
	return descriptor.FreshnessProfile, maxAge
}

// retainSweepSample stores a reply of the device that had this witness when the
// reply was asked for. A reply that the witness no longer covers is kept
// without an identity, so no device serves it.
func (p *vaillantSemanticPoller) retainSweepSample(key sweepKey, witness registry.QualifiedIdentityWitness, sample sweepSample) {
	if !p.storeQualifiedSweepSample(key, witness, sample) {
		p.registerSweep.storeSample(key, sample)
	}
}

// currentSweepSample returns the retained reply of the identity that the
// address has now. A device without a qualified identity has its unbound reply.
func (p *vaillantSemanticPoller) currentSweepSample(key sweepKey) (sweepSample, bool) {
	sample, ok := p.registerSweep.sample(key)
	if !ok {
		return sweepSample{}, false
	}
	var current registry.QualifiedIdentityContinuity
	p.reg.WithCurrentQualifiedIdentityContinuity(key.target, func(_ registry.QualifiedIdentityWitness, continuity registry.QualifiedIdentityContinuity) {
		current = continuity
	})
	if sample.continuity != current {
		return sweepSample{}, false
	}
	return sample, true
}

func (s *registerSweepState) storeSample(key sweepKey, sample sweepSample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samples == nil {
		s.samples = make(map[sweepKey]sweepSample)
	}
	sample.raw = bytes.Clone(sample.raw)
	s.samples[key] = sample
}

func (p *vaillantSemanticPoller) heatPumpServiceTask(key semanticTaskKey, interval time.Duration, read native.RegisterRead) semanticPollTask {
	return semanticPollTask{key: key, interval: interval, priority: semanticTaskPriorityLow, refresh: func(ctx context.Context) {
		const target = 0x08
		if p.reg == nil {
			return
		}
		device, ok := p.reg.LookupEntrySnapshot(target)
		if !ok || snapshotTargetAddressForRouting(device) != target {
			return
		}
		id := normalizeDeviceID(device.DeviceID)
		if !strings.HasPrefix(id, "HMU") && (read.Selector.Secondary == 0x12 || id != "EHP00") {
			return
		}

		p.readMu.Lock()
		defer p.readMu.Unlock()
		p.mu.Lock()
		source, timeout := p.source, p.requestTimeout
		p.mu.Unlock()
		if timeout <= 0 {
			timeout = 2 * time.Second
		}
		request := read.Request(source, target)
		request.FrameType = protocol.FrameTypeInitiatorTarget
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		witness := p.nativeDeviceWitness(target)
		if reply, err := p.sendSemanticFrame(reqCtx, request); err == nil && reply != nil {
			p.retainSweepSample(sweepKey{target, read.Selector}, witness,
				sweepSample{read: read, raw: reply.Data, at: p.now(), freshness: engine.WatchFreshnessProfileStateFast})
		}
	}}
}

// heatPumpRegisterClass is the register class of an identified heat pump or
// heat pump interface unit.
// protocols/vaillant/ebus-vaillant-b509-heatpump-register-map.md defines distinct layouts for these identities.
func heatPumpRegisterClass(deviceID string) (nativepoints.DeviceClass, bool) {
	id := normalizeDeviceID(deviceID)
	switch {
	case id == "EHP00":
		return nativepoints.DeviceClassHeatPump, true
	case strings.HasPrefix(id, "HMU"):
		return nativepoints.DeviceClassHeatPumpInterfaceUnit, true
	default:
		return "", false
	}
}

// refrigerantRegisterReads returns the reads of thermal.RefrigerantReads for the
// class, in their order.
func refrigerantRegisterReads(class nativepoints.DeviceClass) []native.RegisterRead {
	rows := make(map[string]native.RegisterRead)
	for _, read := range native.RegisterSweep(class, "", nil, nil) {
		if read.Selector.Secondary == 0x09 {
			rows[string(read.Request(0, 0).Data)] = read
		}
	}
	var reads []native.RegisterRead
	for _, frame := range thermal.RefrigerantReads(string(class), 0, 0) {
		if read, ok := rows[string(frame.Data)]; ok {
			reads = append(reads, read)
		}
	}
	return reads
}

// refreshDueRefrigerant reads once per refrigerant cycle.
func (p *vaillantSemanticPoller) refreshDueRefrigerant(ctx context.Context) {
	p.mu.Lock()
	polled := p.refrigerantThermal.polled
	p.mu.Unlock()
	if polled.IsZero() || p.now().Sub(polled) >= thermal.RefrigerantCycle {
		p.refreshRefrigerant(ctx)
	}
}

// refrigerantRestart signals that refrigerant reads are being sent. It takes no
// poller lock: every task submission builds the schedule.
func (p *vaillantSemanticPoller) refrigerantRestart() chan struct{} {
	state := &p.refrigerantThermal
	state.restartOnce.Do(func() { state.restart = make(chan struct{}, 1) })
	return state.restart
}

// refreshRefrigerant reads the refrigerant registers of every identified heat
// pump and interface unit, and publishes what they reply.
func (p *vaillantSemanticPoller) refreshRefrigerant(ctx context.Context) {
	if p.reg == nil {
		return
	}
	var devices []sweepDevice
	p.reg.IterateSnapshots(func(device registry.DeviceEntrySnapshot) bool {
		target := snapshotTargetAddressForRouting(device)
		if class, ok := heatPumpRegisterClass(device.DeviceID); ok && target != 0 {
			devices = append(devices, sweepDevice{target, class})
		}
		return true
	})
	slices.SortFunc(devices, func(a, b sweepDevice) int { return int(a.target) - int(b.target) })
	if len(devices) != 0 {
		p.mu.Lock()
		p.refrigerantThermal.polled = p.now()
		p.mu.Unlock()
		select {
		case p.refrigerantRestart() <- struct{}{}:
		default:
		}
	}
	for _, device := range devices {
		for _, read := range refrigerantRegisterReads(device.class) {
			if ctx.Err() != nil {
				return
			}
			p.readRefrigerantRegister(ctx, device, read)
		}
	}
	if len(devices) != 0 {
		p.refreshThermalGraph()
	}
}

func (p *vaillantSemanticPoller) readRefrigerantRegister(ctx context.Context, device sweepDevice, read native.RegisterRead) {
	p.readMu.Lock()
	defer p.readMu.Unlock()
	p.mu.Lock()
	source, timeout := p.source, p.requestTimeout
	p.mu.Unlock()
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	request := read.Request(source, device.target)
	request.FrameType = protocol.FrameTypeInitiatorTarget
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	witness := p.nativeDeviceWitness(device.target)
	reply, err := p.sendSemanticFrame(reqCtx, request)
	var payload []byte
	replied := err == nil && reply != nil
	if replied {
		payload, replied = sweepPayload(read.Selector, reply.Data)
	}
	if !replied {
		p.missRefrigerantReading(device, request.Data)
		return
	}
	at := p.now()
	p.retainSweepSample(sweepKey{device.target, read.Selector}, witness,
		sweepSample{read: read, raw: payload, at: at, freshness: engine.WatchFreshnessProfileStateFast})
	p.retainRefrigerantReading(device, request, witness, reply.Data, at)
	// One of these registers also shows the heat pump as a source of hot water.
	p.retainDHWHeatSource(request, read.Selector, witness, reply.Data, payload, thermal.RefrigerantCycle)
}

func (p *vaillantSemanticPoller) readEnergyStatistics(ctx context.Context, session semdriver.Session,
	acquisition semdriver.CalendarAcquisition, reference semdriver.CalendarReference) []sweepSample {
	p.mu.Lock()
	target, source, timeout := p.controller, p.source, p.requestTimeout
	p.mu.Unlock()
	if target == 0 || p.reg == nil {
		return nil
	}
	device, found := p.reg.LookupEntrySnapshot(target)
	if !found || controllerCodebookFamily(device) != "controller-720" {
		return nil
	}
	var instant time.Time
	energy := p.energyLedger()
	if energyResponseAdmitted(session, acquisition, energy, reference) {
		instant = reference.Instant()
	}
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	const freshness = engine.WatchFreshnessProfileConfig
	var entries []sweepSample
	for _, read := range native.EnergyStatisticsReads(instant) {
		if ctx.Err() != nil {
			break
		}
		dated := read.Selector.Group != 0
		if dated && !energyResponseAdmitted(session, acquisition, energy, reference) {
			break
		}
		request := read.Request(source, target)
		request.FrameType = protocol.FrameTypeInitiatorTarget
		p.readMu.Lock()
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		witness := p.nativeDeviceWitness(target)
		reply, err := p.sendSemanticFrame(reqCtx, request)
		cancel()
		p.readMu.Unlock()
		if dated && !energyResponseAdmitted(session, acquisition, energy, reference) {
			break
		}
		key := sweepKey{target, read.Selector}
		if err == nil && reply != nil {
			p.retainSweepSample(key, witness, sweepSample{read: read, raw: reply.Data, at: p.now(), freshness: freshness})
		}
		sample, ok := p.currentSweepSample(key)
		if ok && bytes.Equal(sample.read.Request(source, target).Data, request.Data) {
			entries = append(entries, sample)
		}
	}
	return entries
}

func sweepWatch(key sweepKey) engine.WatchKey {
	switch key.Secondary {
	case 0x24:
		return engine.NewB524WatchKey(key.target, key.Opcode, key.Group, key.Instance, key.Register)
	case 0x09:
		return engine.NewB509WatchKey(key.target, key.Register)
	default:
		return nil
	}
}

func sweepPayload(key native.RegisterSelector, reply []byte) ([]byte, bool) {
	switch {
	case key.Secondary == 0x24:
		return parseB524ReadPayload(reply, key.Opcode, key.Group, key.Instance, key.Register)
	case key.Secondary == 0x09 && key.Opcode == 0x54:
		if len(reply) < 4 || reply[0] != key.Group || reply[1]&1 == 0 ||
			reply[2] != byte(key.Register>>8) || reply[3] != byte(key.Register) {
			return nil, false
		}
		return reply[4:], true
	case key.Secondary == 0x09:
		return parseB509ReadPayload(reply, key.Register)
	default:
		return reply, true
	}
}
