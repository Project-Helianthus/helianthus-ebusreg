package replay

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/productids"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/host"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

type sessionControls interface {
	HoldPolling()
	SetPollTiming(func() time.Time, func(context.Context, time.Duration) bool)
	SetSteppedPassObserver(interface {
		ObservePublication(string, any)
		output.SemanticCachePersister
	})
	RunRefreshStep(context.Context, string) error
	DrainSteppedTasks(context.Context) error
	SteppedPublicViews() (map[string]any, map[string]any, error)
}

type steppedFactory struct {
	*driver.Factory
	configure func(sessionControls)
}

func (f steppedFactory) Construct(ctx context.Context, plan semdriver.InstancePlan) (semdriver.Instance, error) {
	instance, err := f.Factory.Construct(ctx, plan)
	if err == nil {
		f.configure(instance.(sessionControls))
	}
	return instance, err
}

func sessionInventory(t *testing.T) []registry.DeviceInfo {
	t.Helper()
	catalog, err := productids.LoadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range catalog.All {
		part := strings.TrimSpace(record.PartNumber)
		if strings.EqualFold(strings.TrimSpace(record.Role), "Regulator") && len(part) == 10 &&
			strings.Trim(part, "0123456789") == "" && catalog.ControllerCapability(part) == productids.ControllerPresent {
			return []registry.DeviceInfo{
				{Address: sessionController, Manufacturer: "Vaillant", DeviceID: "CTLV2", SerialNumber: "00-00-00-" + part + "-0000-000000-N0"},
				{Address: sessionBoiler, Manufacturer: "Vaillant", DeviceID: "BAI00"},
				{Address: 0x26, Manufacturer: "Vaillant", DeviceID: "FM500"},
			}
		}
	}
	t.Fatal("synthetic regulator inventory cannot be constructed")
	return nil
}

func openSessionHost(ctx context.Context, dir, cache string, wire *sessionWire, inventory []registry.DeviceInfo) (*host.Site, sessionControls, error) {
	bus := protocol.NewBus(wire, protocol.BusConfig{Observer: protocol.BusObserverFunc(wire.observer.observeExchange)}, 0)
	bus.Run(ctx)
	devices := registry.NewDeviceRegistry(nil)
	for _, device := range inventory {
		devices.Register(device)
	}
	controls := make(chan sessionControls, 1)
	factory := steppedFactory{
		Factory: driver.NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
			return owner.Substrate{Registry: devices, Bus: bus, Transport: wire}, nil
		}),
		configure: func(c sessionControls) {
			c.HoldPolling()
			c.SetPollTiming(wire.site.clock.Now, wire.site.clock.pause)
			c.SetSteppedPassObserver(wire.observer)
			controls <- c
		},
	}
	options, err := json.Marshal(map[string]any{
		"semantic_cache_path": cache,
		"state_interval":      "1m", "discovery_interval": "10m", "config_interval": "5m", "energy_interval": "5m",
		"request_timeout": "2s", "dhw_stale_ttl": "15m", "zone_presence_miss_threshold": 3, "zone_presence_hit_threshold": 2,
		"regulator_recheck_interval": "60s", "regulator_absence_grace": "5m",
		"read_breaker_failure_budget": 2, "read_breaker_open_cooldown": "15s", "read_breaker_half_open_probe_limit": 1,
		"passive_state_direct_apply": true,
	})
	if err != nil {
		return nil, nil, err
	}
	transport, err := json.Marshal(map[string]any{"scan_source": sessionSource, "protocol": "adapter-direct"})
	if err != nil {
		return nil, nil, err
	}
	site, err := host.Open(ctx, host.Config{StateDir: dir, Instances: []host.InstanceConfig{
		{Kind: driver.Kind, Instance: "replay", Enabled: true, Transport: transport, Options: options},
	}}, factory)
	if err != nil {
		return nil, nil, err
	}
	if err := site.Start(ctx); err != nil {
		return nil, nil, errors.Join(err, site.Close(ctx))
	}
	if err := site.WaitInitial(ctx); err != nil {
		return nil, nil, errors.Join(err, site.Close(ctx))
	}
	select {
	case control := <-controls:
		return site, control, nil
	case <-ctx.Done():
		return nil, nil, errors.Join(ctx.Err(), site.Close(ctx))
	}
}

type sessionClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *sessionClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *sessionClock) Advance(d time.Duration) {
	if d <= 0 {
		return
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// pause keeps the poller's read pauses on the simulated clock.
func (c *sessionClock) pause(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	c.Advance(d)
	return true
}

type sessionSelector struct {
	opcode   byte
	group    byte
	instance byte
	addr     uint16
}

type sessionProgram struct {
	zone byte
	hc   byte
}

type sessionTimer struct {
	program sessionProgram
	weekday byte
	slot    byte
}

// sessionSite is the synthetic installation. Writes change the
// stored registers and timers, so read-backs and later reads see them.
type sessionSite struct {
	clock *sessionClock

	mu       sync.Mutex
	b524     map[sessionSelector][]byte
	b509     map[uint16][]byte
	configs  map[sessionProgram][]byte
	slots    map[sessionProgram][]byte
	timers   map[sessionTimer][]byte
	failB524 map[sessionSelector]bool
	failB509 map[uint16]bool
}

func sessionFloat(v float64) []byte {
	out := make([]byte, 4)
	binary.LittleEndian.PutUint32(out, math.Float32bits(float32(v)))
	return out
}

func sessionUint16(v uint16) []byte { return []byte{byte(v), byte(v >> 8)} }

func sessionUint32(v uint32) []byte {
	out := make([]byte, 4)
	binary.LittleEndian.PutUint32(out, v)
	return out
}

func sessionString(s string) []byte { return append([]byte(s), 0x00) }

func newSessionSite(start time.Time) *sessionSite {
	site := &sessionSite{
		clock:    &sessionClock{now: start},
		b524:     make(map[sessionSelector][]byte),
		b509:     make(map[uint16][]byte),
		configs:  make(map[sessionProgram][]byte),
		slots:    make(map[sessionProgram][]byte),
		timers:   make(map[sessionTimer][]byte),
		failB524: make(map[sessionSelector]bool),
		failB509: make(map[uint16]bool),
	}
	site.addRegulatorRegisters()
	site.addZoneRegisters()
	site.addCircuitRegisters()
	site.addFunctionModuleRegisters()
	site.addRemoteRegisters()
	site.addBoilerRegisters()
	site.addTimerPrograms()
	return site
}

func (s *sessionSite) local(group, instance byte, addr uint16, value []byte) {
	s.b524[sessionSelector{opcode: 0x02, group: group, instance: instance, addr: addr}] = value
}

func (s *sessionSite) remote(group, instance byte, addr uint16, value []byte) {
	s.b524[sessionSelector{opcode: 0x06, group: group, instance: instance, addr: addr}] = value
}

func (s *sessionSite) addRegulatorRegisters() {
	const g, i = 0x00, 0x00
	for addr, value := range map[uint16][]byte{
		0x0007: {0x00},
		0x0039: sessionFloat(1.625),
		0x004B: sessionFloat(42.5),
		0x0073: sessionFloat(7.25),
		0x0095: sessionFloat(6.5),
		0x0096: {0x00},
		0x009D: sessionFloat(55.5),
		0x009E: sessionFloat(35.25),
		0x0014: {0x01},
		0x0022: sessionFloat(-5),
		0x0023: sessionFloat(-3),
		0x0001: sessionFloat(-2),
		0x0026: sessionFloat(45),
		0x0046: sessionFloat(70),
		0x000E: sessionUint16(60),
		0x002C: {1, 6, 27},
		0x006C: sessionString("Synthe"),
		0x006D: sessionString("tic"),
		0x006F: sessionString("000000"),
		0x0070: sessionString("00"),
		0x0076: sessionUint16(17),
		0x0036: sessionUint16(1),
		0x002F: sessionUint16(1),
	} {
		s.local(g, i, addr, value)
	}
	energy := []uint16{
		0x004E, 0x004F,
		0x0050, 0x0051,
		0x0052, 0x0053,
		0x0054, 0x0055,
		0x0056, 0x0057, 0x0058, 0x0059,
	}
	for idx, addr := range energy {
		s.local(g, i, addr, sessionUint32(uint32(100*(idx+1)+idx)))
	}

	const d = 0x01
	s.local(d, 0x00, 0x0005, sessionFloat(48.5))
	s.local(d, 0x00, 0x0004, sessionFloat(50))
	s.local(d, 0x00, 0x0003, sessionUint16(1))
	s.local(d, 0x00, 0x000D, sessionUint16(0))
	s.local(d, 0x00, 0x0009, []byte{10, 2, 26})
	s.local(d, 0x00, 0x000A, []byte{17, 2, 26})
}

func (s *sessionSite) addZoneRegisters() {
	const g = 0x03
	for instance := byte(0x00); instance <= 0x08; instance++ {
		if instance > 0x01 {
			s.local(g, instance, 0x001C, []byte{0xFF})
			continue
		}
		f := float64(instance)
		s.local(g, instance, 0x001C, []byte{instance})
		s.local(g, instance, 0x000F, sessionFloat(20.5+f))
		s.local(g, instance, 0x0022, sessionFloat(21+f))
		s.local(g, instance, 0x0014, sessionFloat(19.5))
		s.local(g, instance, 0x0028, sessionFloat(45+f))
		s.local(g, instance, 0x0008, sessionFloat(22))
		s.local(g, instance, 0x0026, sessionFloat(3))
		s.local(g, instance, 0x0005, sessionFloat(12))
		s.local(g, instance, 0x000E, sessionUint16(0))
		s.local(g, instance, 0x0012, sessionUint16(uint16(instance)+1))
		s.local(g, instance, 0x0006, sessionUint16(1))
		s.local(g, instance, 0x0013, sessionUint16(uint16(1-instance)))
		s.local(g, instance, 0x001E, []byte{6, 30})
		s.local(g, instance, 0x0024, []byte{6, 1, 26})
		s.local(g, instance, 0x0003, []byte{10, 2, 26})
		s.local(g, instance, 0x0004, []byte{17, 2, 26})
		s.local(g, instance, 0x0021, []byte{8, 0})
		s.local(g, instance, 0x0020, []byte{18, 0})
		s.local(g, instance, 0x0016, sessionString(fmt.Sprintf("Zone %d", instance+1)))
		s.local(g, instance, 0x0017, sessionString(""))
		s.local(g, instance, 0x0018, sessionString(""))
	}
}

func (s *sessionSite) addCircuitRegisters() {
	const g = 0x02
	for instance := byte(0x00); instance <= 0x01; instance++ {
		f := float64(instance)
		s.local(g, instance, 0x0002, sessionUint16(uint16(instance)+1))
		s.local(g, instance, 0x0006, []byte{0x00})
		s.local(g, instance, 0x000F, sessionFloat(1.2+f/10))
		s.local(g, instance, 0x0010, sessionFloat(75))
		s.local(g, instance, 0x0012, sessionFloat(25))
		s.local(g, instance, 0x0014, sessionFloat(21))
		s.local(g, instance, 0x0015, sessionUint16(1))
		s.local(g, instance, 0x001D, []byte{0x00})
		s.local(g, instance, 0x0007, sessionFloat(40+f))
		s.local(g, instance, 0x0008, sessionFloat(38.5+f))
		s.local(g, instance, 0x001B, sessionUint16(1))
		s.local(g, instance, 0x001E, sessionUint16(1))
		s.local(g, instance, 0x0020, sessionFloat(39))
		s.local(g, instance, 0x0021, sessionFloat(50))
		s.local(g, instance, 0x0022, sessionFloat(44))
		s.local(g, instance, 0x0023, sessionFloat(9.5))
		s.local(g, instance, 0x0024, sessionUint32(1200+uint32(instance)))
		s.local(g, instance, 0x0025, sessionUint32(340+uint32(instance)))
	}
}

func (s *sessionSite) addFunctionModuleRegisters() {
	const sg = 0x04
	s.local(sg, 0x00, 0x0001, []byte{0x01})
	s.local(sg, 0x00, 0x0002, []byte{0x01})
	s.local(sg, 0x00, 0x0003, sessionFloat(55.5))
	s.local(sg, 0x00, 0x0007, sessionFloat(30.25))
	s.local(sg, 0x00, 0x0008, []byte{0x01})
	s.local(sg, 0x00, 0x0009, sessionFloat(1.5))
	s.local(sg, 0x00, 0x000B, sessionUint32(1234))
	const cg = 0x05
	for instance := byte(0x00); instance <= 0x01; instance++ {
		f := float64(instance)
		s.local(cg, instance, 0x0001, sessionFloat(60-5*f))
		s.local(cg, instance, 0x0002, sessionFloat(5))
		s.local(cg, instance, 0x0003, sessionFloat(2))
		s.local(cg, instance, 0x0004, sessionFloat(52.5-12*f))
	}
}

// addRemoteRegisters answers the OP=0x06 slot namespace: one connected
// thermostat, one connected functional module, every other slot answering as
// not connected.
func (s *sessionSite) addRemoteRegisters() {
	for _, group := range []byte{0x09, 0x0a, 0x0c} {
		for instance := byte(0x00); instance <= 0x0A; instance++ {
			s.remote(group, instance, 0x0001, []byte{0x00})
			s.remote(group, instance, 0x0002, []byte{0xFF})
			s.remote(group, instance, 0x0004, []byte{0xFF, 0xFF, 0xFF})
			s.remote(group, instance, 0x0023, []byte{0xFF, 0xFF})
		}
	}
	const fm = 0x0C
	s.remote(fm, 0x00, 0x0001, []byte{0x01})
	s.remote(fm, 0x00, 0x0002, []byte{0x26})
	s.remote(fm, 0x00, 0x0004, []byte{2, 1, 0})
	s.remote(fm, 0x00, 0x0023, sessionUint16(0x0201))

	const th = 0x0A
	s.remote(th, 0x01, 0x0001, []byte{0x01})
	s.remote(th, 0x01, 0x0002, []byte{sessionThermostatClass})
	s.remote(th, 0x01, 0x0004, []byte{1, 2, 3})
	s.remote(th, 0x01, 0x0023, sessionUint16(0x0102))
	s.remote(th, 0x01, 0x000F, sessionFloat(20.75))
	s.remote(th, 0x01, 0x0007, sessionFloat(48))
	s.remote(th, 0x01, 0x001E, []byte{0x01})
	s.remote(th, 0x01, 0x001F, []byte{0x07})
	s.remote(th, 0x01, 0x0019, []byte{0x01})
	s.remote(th, 0x01, 0x0025, []byte{0x00})
}

func (s *sessionSite) addBoilerRegisters() {
	s.b509[0x0200] = []byte{0x80, 0x01} // DATA2b 1.5 bar
	s.b509[0x0500] = []byte{0x0F}       // on
	s.b509[0x0E04] = []byte{0xB0, 0x04} // DATA2c 75 °C
	s.b509[0x0F04] = []byte{0x80, 0x03} // DATA2c 56 °C
	s.b509[0xEA03] = []byte{0x20, 0x03} // DATA2c 50 °C
	s.b509[0x1800] = []byte{0x80, 0x02} // DATA2c 40 °C
	s.b509[0x8104] = []byte{0xFF}       // no BCD digit
}

// addTimerPrograms answers the zone 0 and zone 1 heating programs and the
// hot-water program; every other program reports the timer unavailable.
func (s *sessionSite) addTimerPrograms() {
	programs := []sessionProgram{
		{zone: 0x00, hc: 0x00},
		{zone: 0x01, hc: 0x00},
		{zone: 0xFF, hc: 0x02},
	}
	for idx, program := range programs {
		hasTemp := byte(1)
		if program.hc == 0x02 {
			hasTemp = 0
		}
		// max_slots time_res min_dur has_temp temp_slots min_temp max_temp pad
		s.configs[program] = []byte{3, 10, 10, hasTemp, hasTemp, 5, 30, 0}
		s.slots[program] = []byte{1, 1, 1, 1, 1, 2, 2, 0}
		for weekday := byte(0); weekday < 7; weekday++ {
			temp := sessionUint16(uint16(200 + 5*idx))
			if hasTemp == 0 {
				temp = []byte{0xFF, 0xFF}
			}
			first := append([]byte{6, 0, 22, 0}, temp...)
			s.timers[sessionTimer{program: program, weekday: weekday, slot: 0}] = first
			if weekday >= 5 {
				second := append([]byte{8, 30, 23, 0}, temp...)
				s.timers[sessionTimer{program: program, weekday: weekday, slot: 1}] = second
			}
		}
	}
}

// failReads marks the selectors the site stops answering.
func (s *sessionSite) failReads(b524 []sessionSelector, b509 []uint16) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, selector := range b524 {
		s.failB524[selector] = true
	}
	for _, addr := range b509 {
		s.failB509[addr] = true
	}
}

func (s *sessionSite) respond(frame protocol.Frame) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case frame.Primary == 0xB5 && frame.Secondary == 0x24:
		if frame.Target != sessionController {
			return nil, false
		}
		return s.respondB524(frame.Data)
	case frame.Primary == 0xB5 && frame.Secondary == 0x09:
		if frame.Target != sessionBoiler {
			return nil, false
		}
		return s.respondB509(frame.Data)
	case frame.Primary == 0xB5 && frame.Secondary == 0x55:
		if frame.Target != sessionController {
			return nil, false
		}
		return s.respondB555(frame.Data), true
	}
	return nil, false
}

// respondB524 answers a read with the stored value, or with the single 0x00
// byte of an unknown 0x1c, and stores the value of a write.
func (s *sessionSite) respondB524(data []byte) ([]byte, bool) {
	if len(data) == 5 && data[0] == 0x01 && data[1] == 0x03 && data[2] <= 1 && data[3] == 0x22 && data[4] == 0x00 {
		// Encode the zone span used by writes/limits_test.go.
		return []byte{0x03, 0x22, 0x00, 0x00, 0x00, 0x20, 0x41, 0x00, 0x00, 0xc8, 0x41, 0x00, 0x00, 0x00, 0x3f}, true
	}
	if len(data) < 6 {
		return []byte{0x00}, true
	}
	selector := sessionSelector{opcode: data[0], group: data[2], instance: data[3], addr: uint16(data[4]) | uint16(data[5])<<8}
	if data[1] == 0x01 {
		s.b524[selector] = slices.Clone(data[6:])
		return []byte{0x01}, true
	}
	if s.failB524[selector] {
		return nil, false
	}
	value, ok := s.b524[selector]
	if !ok {
		return []byte{0x00}, true
	}
	reply := []byte{0x01, selector.instance, selector.group, data[4], data[5]}
	return append(reply, value...), true
}

// respondB509 answers a read with the stored value or two zero bytes, and
// stores the value of a write.
func (s *sessionSite) respondB509(data []byte) ([]byte, bool) {
	if len(data) < 3 {
		return nil, false
	}
	addr := uint16(data[1])<<8 | uint16(data[2])
	switch data[0] {
	case 0x0E:
		s.b509[addr] = slices.Clone(data[3:])
		return []byte{0x01}, true
	case 0x0D:
		if s.failB509[addr] {
			return nil, false
		}
		value, ok := s.b509[addr]
		if !ok {
			value = []byte{0x00, 0x00}
		}
		return append([]byte{0x0D, data[1], data[2]}, value...), true
	}
	return nil, false
}

// respondB555 answers the timer protocol. Status 0x03 reports a timer the
// site does not have.
func (s *sessionSite) respondB555(data []byte) []byte {
	unavailable := []byte{0x03, 0, 0, 0, 0, 0, 0, 0, 0}
	if len(data) < 3 {
		return unavailable
	}
	program := sessionProgram{zone: data[1], hc: data[2]}
	switch data[0] {
	case 0xA3:
		if config, ok := s.configs[program]; ok {
			return append([]byte{0x00}, config...)
		}
	case 0xA4:
		if slotsPerDay, ok := s.slots[program]; ok {
			return append([]byte{0x00}, slotsPerDay...)
		}
	case 0xA5:
		if len(data) >= 5 {
			if timer, ok := s.timers[sessionTimer{program: program, weekday: data[3], slot: data[4]}]; ok {
				return append([]byte{0x00}, timer...)
			}
		}
	case 0xA6:
		if _, ok := s.configs[program]; ok && len(data) >= 12 {
			key := sessionTimer{program: program, weekday: data[3], slot: data[4]}
			s.timers[key] = slices.Clone(data[6:12])
			if slotsPerDay := s.slots[program]; int(data[3]) < len(slotsPerDay) {
				slotsPerDay[data[3]] = data[5]
			}
			return []byte{0x00}
		}
	}
	return unavailable
}

var sessionFailingB524 = []sessionSelector{
	{opcode: 0x02, group: 0x03, instance: 0x01, addr: 0x000F},
	{opcode: 0x02, group: 0x03, instance: 0x01, addr: 0x0028},
	{opcode: 0x02, group: 0x01, instance: 0x00, addr: 0x0005},
	{opcode: 0x02, group: 0x00, instance: 0x00, addr: 0x0073},
	{opcode: 0x02, group: 0x00, instance: 0x00, addr: 0x004E},
	{opcode: 0x02, group: 0x02, instance: 0x01, addr: 0x0008},
	{opcode: 0x02, group: 0x04, instance: 0x00, addr: 0x0003},
	{opcode: 0x02, group: 0x05, instance: 0x01, addr: 0x0004},
	{opcode: 0x06, group: 0x0A, instance: 0x01, addr: 0x000F},
}
var sessionFailingB509 = []uint16{0x1800, 0x0200}

type sessionWire struct {
	site     *sessionSite
	notify   chan struct{}
	observer *sessionObserver

	mu       sync.Mutex
	pending  []byte
	telegram []byte
	raw      []byte
	escaped  bool
	answered bool
}

func newSessionWire(site *sessionSite) *sessionWire {
	return &sessionWire{site: site, notify: make(chan struct{}, 1)}
}

func (w *sessionWire) take() (byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		return 0, false
	}
	b := w.pending[0]
	w.pending = w.pending[1:]
	return b, true
}

// ReadByte returns the next echoed or answered symbol. An idle wire reports
// a 2 after a short wait so the bus loop does not spin.
func (w *sessionWire) ReadByte() (byte, error) {
	if b, ok := w.take(); ok {
		return b, nil
	}
	select {
	case <-w.notify:
	case <-time.After(5 * time.Millisecond):
	}
	if b, ok := w.take(); ok {
		return b, nil
	}
	return 0, ebuserrors.ErrTimeout
}

func (w *sessionWire) Write(payload []byte) (int, error) {
	w.mu.Lock()
	for _, b := range payload {
		w.pending = append(w.pending, b)
		w.feed(b)
	}
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
	return len(payload), nil
}

func (w *sessionWire) Close() error { return nil }

// feed parses the initiator telegram QQ ZZ PB SB NN DATA CRC; a SYN ends the
// exchange. Callers hold w.mu.
func (w *sessionWire) feed(b byte) {
	if b == protocol.SymbolSyn {
		w.telegram, w.raw, w.escaped, w.answered = w.telegram[:0], w.raw[:0], false, false
		return
	}
	if w.answered {
		return
	}
	w.raw = append(w.raw, b)
	if w.escaped {
		w.escaped = false
		b = map[bool]byte{true: protocol.SymbolEscape, false: protocol.SymbolSyn}[b == 0x00]
	} else if b == protocol.SymbolEscape {
		w.escaped = true
		return
	}
	w.telegram = append(w.telegram, b)
	if len(w.telegram) < 5 || len(w.telegram) != 5+int(w.telegram[4])+1 {
		return
	}
	w.answered = true
	t := w.telegram
	frame := protocol.Frame{Source: t[0], Target: t[1], Primary: t[2], Secondary: t[3], Data: slices.Clone(t[5 : len(t)-1])}
	reply, ok := w.site.respond(frame)
	w.site.clock.Advance(w.observer.wireFrameCost(frame, reply, ok))
	if frame.Secondary == 0x55 {
		w.observer.observeWire(frame, w.raw)
	}
	if !ok {
		w.pending = append(w.pending, protocol.SymbolSyn)
		w.telegram, w.raw, w.escaped, w.answered = w.telegram[:0], w.raw[:0], false, false
		return
	}
	segment := append([]byte{byte(len(reply))}, reply...)
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, symbol := range append(segment, protocol.CRC(segment)) {
		switch symbol {
		case protocol.SymbolEscape:
			w.pending = append(w.pending, protocol.SymbolEscape, 0x00)
		case protocol.SymbolSyn:
			w.pending = append(w.pending, protocol.SymbolEscape, 0x01)
		default:
			w.pending = append(w.pending, symbol)
		}
	}
}

type expectedSessionGraph struct {
	// Parent names the node that contains this one. An empty parent is the root.
	Nodes                []struct{ Name, Role, Kind, Slot, Parent string }
	FluidSupply          [][2]string `json:"fluid_supply"`
	PumpMember           [][2]string `json:"pump_member"`
	SystemMembers        []string    `json:"system_members"`
	CandidateSourceLinks []string    `json:"candidate_source_links"`
	QualifiedSourceLinks []string    `json:"qualified_source_links"`
}

type lifecycleGraph struct {
	Nodes       []lifecycleNode
	Relations   []lifecycleRelation
	SourceLinks []lifecycleSourceLink
}

type lifecycleNode struct {
	ID, Kind, Parent, Slot string
}

type lifecycleRelation struct {
	Definition, Pack, Version, From, To, State string
}

type lifecycleSourceLink struct {
	Asset, Source, Binding, Resource, State string
}

func TestEbusFactoryReplayGraphAcrossLifecycles(t *testing.T) {
	state := t.TempDir()
	inventory := sessionInventory(t)
	serial := inventory[0].SerialNumber
	spec := loadJSON[expectedSessionGraph](t, "testdata/expected_graph.json")
	want := constructExpectedSessionGraph(spec, serial)
	fresh := captureSessionGraph(t, state, inventory, time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC), false)
	reversed := slices.Clone(inventory)
	slices.Reverse(reversed)
	reopened := captureSessionGraph(t, state, reversed, time.Date(2025, 7, 2, 0, 0, 0, 0, time.UTC), false)
	assertSessionGraph(t, "fresh", fresh, want)
	assertSessionGraph(t, "reopened, reversed discovery", reopened, want)
	assertSessionGraph(t, "fresh to reopened", reopened, fresh)

	changed := slices.Clone(reversed)
	for i := range changed {
		if changed[i].Address == sessionController {
			changed[i].SerialNumber = strings.Replace(serial, "-0000-000000-", "-0000-000001-", 1)
			if changed[i].SerialNumber == serial {
				t.Fatal("synthetic identifier did not change")
			}
			serial = changed[i].SerialNumber
		}
	}
	third := captureSessionGraph(t, state, changed, time.Date(2026, 8, 3, 0, 0, 0, 0, time.UTC), true)
	root := "thermal.controller." + graphDigest("controller", "", serial)
	wantChanged := constructExpectedSessionGraph(spec, serial)
	wantClaim := controllerClaim(wantChanged, root)
	// Discovery reads the system water pressure, so it also binds the system
	// position of the new controller.
	wantClaim.SourceLinks = append(wantClaim.SourceLinks, controllerClaim(wantChanged, "thermal.system."+graphDigest("system", root, "02/00/00")).SourceLinks...)
	sortSessionGraph(&wantClaim)
	assertSessionGraph(t, "changed identifier claim", newControllerClaims(third, reopened), wantClaim)
	oldRoot := "thermal.controller." + graphDigest("controller", "", inventory[0].SerialNumber)
	if !slices.Equal(controllerClaim(third, oldRoot).Nodes, controllerClaim(reopened, oldRoot).Nodes) {
		t.Error("changed identifier replaced the original controller")
	}
}

func assertEarlierThermalGraph(t *testing.T, root string, index []indexedSessionVector) {
	t.Helper()
	const path = "current/graph/thermal.json"
	data := readFile(t, filepath.Join(root, vectorPrefix, path))
	verifySessionDigest(t, index, "expected-output", path, data)
	earlier := decodeJSON[struct {
		Name, Publication    string
		Resources, Relations []json.RawMessage
	}](t, data)
	if earlier.Name != "thermal" || earlier.Publication != "ungraphed" || earlier.Resources == nil || len(earlier.Resources) != 0 ||
		earlier.Relations == nil || len(earlier.Relations) != 0 {
		t.Fatalf("earlier thermal graph differs from its ungraphed baseline: %+v", earlier)
	}
}

func graphDigest(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

func constructExpectedSessionGraph(spec expectedSessionGraph, serial string) lifecycleGraph {
	result := lifecycleGraph{}
	root := "thermal.controller." + graphDigest("controller", "", serial)
	ids := make(map[string]string)
	for _, node := range spec.Nodes {
		parent, slot := root, node.Slot
		if node.Name == "controller" {
			parent, slot = "", serial
		}
		if node.Parent != "" {
			// A contained node follows the node that contains it in the list.
			parent = ids[node.Parent]
		}
		id := "thermal." + node.Role + "." + graphDigest(node.Role, parent, slot)
		ids[node.Name] = id
		result.Nodes = append(result.Nodes, lifecycleNode{id, node.Kind, parent, slot})
	}
	for _, member := range spec.SystemMembers {
		result.Relations = append(result.Relations, lifecycleRelation{
			"thermal.relation.system_member", "helianthus.pack.thermal", "1.0.0", ids["system"], ids[member], "qualified",
		})
	}
	for _, edge := range spec.FluidSupply {
		result.Relations = append(result.Relations, lifecycleRelation{
			"thermal.relation.fluid_supply", "helianthus.pack.thermal", "1.0.0", ids[edge[0]], ids[edge[1]], "qualified",
		})
	}
	for _, edge := range spec.PumpMember {
		result.Relations = append(result.Relations, lifecycleRelation{
			"thermal.relation.pump_member", "helianthus.pack.thermal", "1.0.0", ids[edge[0]], ids[edge[1]], "qualified",
		})
	}
	instanceDigest := graphDigest(`["ebusreg","replay"]`)[:16]
	for _, tier := range []struct {
		state   string
		targets []string
	}{
		{"candidate", spec.CandidateSourceLinks}, {"qualified", spec.QualifiedSourceLinks},
	} {
		for _, target := range tier.targets {
			id := ids[target]
			// A position binding requires the controller serial, so its link is
			// qualified. The controller's own link stays a candidate.
			binding, state := "binding."+id, "qualified"
			if target == "controller" {
				state = tier.state
				binding = "binding.thermal." + graphDigest("binding", id)
			}
			result.SourceLinks = append(result.SourceLinks, lifecycleSourceLink{
				"asset:instance:" + instanceDigest, "source:instance:" + instanceDigest, binding, id, state,
			})
		}
	}
	sortSessionGraph(&result)
	return result
}

func captureSessionGraph(t *testing.T, dir string, inventory []registry.DeviceInfo, clock time.Time, claimOnly bool) lifecycleGraph {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wire := newSessionWire(newSessionSite(clock))
	wire.observer = &sessionObserver{frameCost: 20 * time.Millisecond}
	wire.observer.begin("lifecycle")
	site, control, err := openSessionHost(ctx, dir, filepath.Join(dir, "cache.json"), wire, inventory)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := site.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	if claimOnly {
		if err := control.RunRefreshStep(ctx, "discovery"); err != nil {
			t.Fatal(err)
		}
	} else {
		// Discovery queues the configuration and circuit refreshes, and
		// executeSessionStep drains them before the next step.
		for _, step := range []string{"startup_discovery", "refresh_state", "refresh_fm5"} {
			if _, err := executeSessionStep(ctx, site, control, step); err != nil {
				t.Fatal(err)
			}
		}
	}
	cut, err := site.Tree().SemanticInput(semdriver.Filter{}).Capture(ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range cut.Snapshots {
		if strings.HasPrefix(string(snapshot.AssetID), "asset:instance:") {
			return lifecycleSnapshot(t, snapshot)
		}
	}
	t.Fatal("factory instance is absent from the host graph")
	return lifecycleGraph{}
}

func lifecycleSnapshot(t *testing.T, snapshot semreg.Snapshot) lifecycleGraph {
	t.Helper()
	result := lifecycleGraph{}
	for _, node := range snapshot.Resources {
		if node.State != semreg.ResourceCurrent {
			continue
		}
		if node.Supersedes != nil || node.Anchor.Slot == nil {
			t.Errorf("current node has a replacement or no slot: %s", node.ResourceID)
			continue
		}
		parent := ""
		if node.Anchor.Parent != nil {
			parent = string(*node.Anchor.Parent)
		}
		result.Nodes = append(result.Nodes, lifecycleNode{string(node.ResourceID), string(node.Kind), parent, *node.Anchor.Slot})
	}
	for _, edge := range snapshot.Relations {
		if edge.State == semreg.LinkWithdrawn {
			continue
		}
		result.Relations = append(result.Relations, lifecycleRelation{
			string(edge.Definition.ID), string(edge.Definition.Owner.Pack.ID), string(edge.Definition.Version),
			string(edge.From), string(edge.To), string(edge.State),
		})
	}
	bindings := make(map[semreg.NativeBindingID]semreg.NativeBinding)
	for _, binding := range snapshot.Bindings {
		if binding.State == semreg.BindingCurrent {
			bindings[binding.BindingID] = binding
		}
	}
	for _, link := range snapshot.IdentityLinks {
		if link.State == semreg.LinkWithdrawn {
			continue
		}
		binding, exists := bindings[link.BindingID]
		if !exists || link.Resource == nil {
			t.Errorf("source link has no current binding or endpoint: %+v", link)
			continue
		}
		scope := "@" + graphDigest(string(binding.SourceEpochID))[:8]
		if !strings.HasSuffix(string(link.BindingID), scope) {
			t.Errorf("source link %s has the wrong epoch suffix", link.BindingID)
		}
		result.SourceLinks = append(result.SourceLinks, lifecycleSourceLink{
			string(link.AssetID), string(binding.SourceID), strings.TrimSuffix(string(link.BindingID), scope), string(*link.Resource), string(link.State),
		})
	}
	sortSessionGraph(&result)
	return result
}

func sortSessionGraph(graph *lifecycleGraph) {
	slices.SortFunc(graph.Nodes, func(a, b lifecycleNode) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(graph.Relations, func(a, b lifecycleRelation) int { return strings.Compare(sessionJSON(a), sessionJSON(b)) })
	slices.SortFunc(graph.SourceLinks, func(a, b lifecycleSourceLink) int { return strings.Compare(sessionJSON(a), sessionJSON(b)) })
}

func assertSessionGraph(t *testing.T, label string, got, want lifecycleGraph) {
	t.Helper()
	for _, group := range []struct {
		kind      string
		got, want any
	}{
		{"nodes", got.Nodes, want.Nodes}, {"relations", got.Relations, want.Relations}, {"source links", got.SourceLinks, want.SourceLinks},
	} {
		if !reflect.DeepEqual(group.got, group.want) {
			t.Errorf("%s %s\nexpected %s\nactual   %s", label, group.kind, sessionJSON(group.want), sessionJSON(group.got))
		}
	}
	t.Logf("%s: %d nodes, %d relations, %d source links", label, len(got.Nodes), len(got.Relations), len(got.SourceLinks))
}

func controllerClaim(graph lifecycleGraph, root string) lifecycleGraph {
	result := lifecycleGraph{}
	for _, node := range graph.Nodes {
		if node.ID == root {
			result.Nodes = append(result.Nodes, node)
		}
	}
	for _, link := range graph.SourceLinks {
		if link.Resource == root {
			result.SourceLinks = append(result.SourceLinks, link)
		}
	}
	return result
}

func newControllerClaims(current, previous lifecycleGraph) lifecycleGraph {
	result := lifecycleGraph{}
	newResources := make(map[string]bool)
	for _, node := range current.Nodes {
		if slices.ContainsFunc(previous.Nodes, func(prior lifecycleNode) bool { return prior.ID == node.ID }) {
			continue
		}
		newResources[node.ID] = true
		if node.Parent == "" {
			result.Nodes = append(result.Nodes, node)
		}
	}
	for _, link := range current.SourceLinks {
		if newResources[link.Resource] {
			result.SourceLinks = append(result.SourceLinks, link)
		}
	}
	return result
}
