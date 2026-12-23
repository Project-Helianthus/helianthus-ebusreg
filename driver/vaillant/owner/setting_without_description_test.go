package owner

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"
	"time"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/runtime/life"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/operation"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
)

const (
	writeApplied = iota
	writeRefused
	writeIgnored
)

// settingRegulator answers for the manual temperature of one zone. A nil
// description is no reply at all.
type settingRegulator struct {
	wire        *zoneWire
	description []byte
	attribute   byte
	write       int
	value       float32
}

func newSettingRegulator(description []byte, attribute byte, write int) *settingRegulator {
	r := &settingRegulator{description: description, attribute: attribute, write: write, value: 20}
	r.wire = &zoneWire{respond: func(frame []byte) []byte {
		switch {
		case bytes.Equal(frame, zoneDescriptionRequest(selectedZone)):
			return r.description
		case bytes.Equal(frame, settingRead()):
			return binary.LittleEndian.AppendUint32([]byte{r.attribute, 3, 0x22, 0}, math.Float32bits(r.value))
		case len(frame) == 15 && bytes.HasPrefix(frame, settingWrite(0)[:11]):
			switch r.write {
			case writeRefused:
				return nil
			case writeApplied:
				r.value = math.Float32frombits(binary.LittleEndian.Uint32(frame[11:]))
			}
			return []byte{0}
		default:
			return nil
		}
	}}
	return r
}

func (r *settingRegulator) describe(description []byte) {
	r.wire.mu.Lock()
	defer r.wire.mu.Unlock()
	r.description = description
}

func (r *settingRegulator) writes() [][]byte {
	var writes [][]byte
	for _, frame := range r.wire.sentFrames() {
		if len(frame) == 15 && bytes.HasPrefix(frame, settingWrite(0)[:11]) {
			writes = append(writes, frame)
		}
	}
	return writes
}

func (r *settingRegulator) questions() int {
	count := 0
	for _, frame := range r.wire.sentFrames() {
		if bytes.Equal(frame, zoneDescriptionRequest(selectedZone)) {
			count++
		}
	}
	return count
}

func settingRead() []byte {
	return []byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 6, 2, 0, 3, selectedZone, 0x22, 0}
}

func settingWrite(celsius float32) []byte {
	return binary.LittleEndian.AppendUint32(
		[]byte{zoneTestSource, zoneTestTarget, 0xb5, 0x24, 10, 2, 1, 3, selectedZone, 0x22, 0}, math.Float32bits(celsius))
}

func describedRange(minimum, maximum, step float32) []byte {
	reply := []byte{3, 0x22, 0}
	for _, span := range []float32{minimum, maximum, step} {
		reply = binary.LittleEndian.AppendUint32(reply, math.Float32bits(span))
	}
	return reply
}

type settingHost struct {
	ctx       context.Context
	regulator *settingRegulator
	factory   *zoneTestFactory
	session   semdriver.Session
	stop      func() error
	restart   func()
}

func startSettingHost(t *testing.T, regulator *settingRegulator, configInterval time.Duration) *settingHost {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	factory := newZoneLimitsTestFactory(ctx, regulator.wire)
	factory.acquire = func(ctx context.Context) {
		factory.poller.readB524ValueLive(ctx, localZones.opcode, localZones.group, selectedZone, zoneTargetTemp)
	}
	factory.poller.configInterval = configInterval
	installation := life.Installation{
		Key: "thermal.synthetic", Bridge: "thermal.bridge", StateDir: t.TempDir(),
		Instances: []life.InstanceConfig{{Driver: "ebusreg", Instance: "synthetic", Enabled: true}},
	}
	h := &settingHost{ctx: ctx, regulator: regulator, factory: factory}
	h.restart = func() {
		session, host := startThermalTestHost(t, ctx, installation, factory)
		h.session, h.stop = session, func() error { return host.Close(ctx) }
	}
	h.restart()
	return h
}

// setting returns the one available temperature setting and a request for it.
func (h *settingHost) setting(t *testing.T, centiKelvin int) (semdriver.SettingRoute, semdriver.OperationRequest) {
	t.Helper()
	cut, err := h.session.SemanticInput().Capture(h.ctx, semdriver.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	routes := availableSettingRoutes(cut)
	if len(routes) != 1 || routes[0].Operation.ID != "thermal.operation.set_temperature" {
		t.Fatalf("temperature settings = %+v", routes)
	}
	route := routes[0]
	quantity := semreg.Quantity{Unit: "unit.kelvin", Number: semreg.Decimal{Coefficient: strconv.Itoa(centiKelvin), Exponent10: -2}}
	for _, snap := range cut.Snapshots {
		for _, capability := range snap.Capabilities {
			if capability.InstanceID != route.Route.CapabilityInstance {
				continue
			}
			return route, semdriver.OperationRequest{
				AssetID: snap.AssetID, BindingID: route.Route.BindingID, CapabilityInstanceID: capability.InstanceID,
				Operation: route.Operation, Timeout: 5 * time.Second, ExpectedSemanticRevision: snap.Revisions.Semantic,
				ExpectedCapabilityRevision: snap.Revisions.Capabilities, ExpectedCapabilityInstanceRevision: capability.Revision,
				ExpectedDriverGeneration: route.Route.DriverGeneration, ExpectedSourceEpochID: route.Route.SourceEpochID,
				Preconditions: []operation.Precondition{},
				Arguments:     []semreg.TypedField{{ID: route.For.Key.FactID, Value: semreg.Value{Kind: semreg.ValueQuantity, Quantity: &quantity}}},
			}
		}
	}
	t.Fatal("temperature capability was absent")
	return route, semdriver.OperationRequest{}
}

func TestZoneTemperatureWithoutDescriptionIsWrittenAndConfirmed(t *testing.T) {
	twoByteSpans := []byte{3, 0x22, 0, 15, 0, 25, 0, 1, 0}
	otherRegister := describedRange(15, 25, 0.5)
	otherRegister[1] = 0x23
	otherGroup := describedRange(15, 25, 0.5)
	otherGroup[0] = 2
	for _, tc := range []struct {
		name        string
		description []byte
	}{
		{name: "no reply"},
		{name: "empty reply", description: []byte{}},
		{name: "status byte only", description: []byte{0}},
		{name: "other register", description: otherRegister},
		{name: "other group", description: otherGroup},
		{name: "spans of another width", description: twoByteSpans},
		{name: "minimum above maximum", description: describedRange(25, 15, 0.5)},
		{name: "minimum not a number", description: describedRange(float32(math.NaN()), 25, 0.5)},
	} {
		for _, attribute := range []byte{2, 0} {
			t.Run(tc.name+"/attribute "+strconv.Itoa(int(attribute)), func(t *testing.T) {
				h := startSettingHost(t, newSettingRegulator(tc.description, attribute, writeApplied), 0)
				// 35 degrees is outside the range the register page documents.
				route, request := h.setting(t, 30815)
				if route.Limits != nil {
					t.Fatalf("limits without a description = %+v", route.Limits)
				}
				result, err := h.session.ScopedOperations().Invoke(h.ctx, request)
				if err != nil || result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
					t.Fatalf("set = %+v, %v; frames %x", result, err, h.regulator.wire.sentFrames())
				}
				frames := h.regulator.wire.sentFrames()
				want := [][]byte{settingWrite(35), settingRead()}
				if !slices.EqualFunc(frames[len(frames)-2:], want, bytes.Equal) || len(h.regulator.writes()) != 1 {
					t.Fatalf("frames %x, want one write and its readback %x", frames, want)
				}
			})
		}
	}
}

func TestZoneTemperatureKeepsDescribedLimitsForEitherAttribute(t *testing.T) {
	for _, attribute := range []byte{2, 0} {
		t.Run("attribute "+strconv.Itoa(int(attribute)), func(t *testing.T) {
			h := startSettingHost(t, newSettingRegulator(describedRange(15, 25, 0.5), attribute, writeApplied), 0)
			for _, outside := range []int{28765, 29865} {
				route, request := h.setting(t, outside)
				if route.Limits == nil || route.Limits.Min == nil || route.Limits.Max == nil ||
					route.Limits.Min.Number.Coefficient != "28815" || route.Limits.Max.Number.Coefficient != "29815" {
					t.Fatalf("limits = %+v", route.Limits)
				}
				result, err := h.session.ScopedOperations().Invoke(h.ctx, request)
				if result.Delivery != operation.DeliveryNotSent || result.KernelOutcome == operation.OutcomeApplied || len(h.regulator.writes()) != 0 {
					t.Fatalf("value %d outside the limits = %+v, %v; writes %x", outside, result, err, h.regulator.writes())
				}
			}
			_, request := h.setting(t, 29465)
			result, err := h.session.ScopedOperations().Invoke(h.ctx, request)
			if err != nil || result.KernelOutcome != operation.OutcomeApplied || result.ReadbackRelation != operation.ReadbackConfirms {
				t.Fatalf("set = %+v, %v", result, err)
			}
			if writes := h.regulator.writes(); !slices.EqualFunc(writes, [][]byte{settingWrite(21.5)}, bytes.Equal) {
				t.Fatalf("writes = %x", writes)
			}
		})
	}
}

func TestZoneTemperatureReportsRefusalAndUnchangedReadback(t *testing.T) {
	for _, description := range []struct {
		name  string
		reply []byte
	}{{name: "undescribed"}, {name: "described", reply: describedRange(15, 25, 0.5)}} {
		for _, attribute := range []byte{2, 0} {
			for _, tc := range []struct {
				name     string
				write    int
				outcome  operation.Outcome
				ack      operation.AckState
				readback operation.ReadbackRelation
			}{
				{name: "refused", write: writeRefused, outcome: operation.OutcomeNoEffect, ack: operation.AckRejected},
				{name: "old value", write: writeIgnored, outcome: operation.OutcomeConflict, readback: operation.ReadbackContradicts},
			} {
				t.Run(description.name+"/attribute "+strconv.Itoa(int(attribute))+"/"+tc.name, func(t *testing.T) {
					h := startSettingHost(t, newSettingRegulator(description.reply, attribute, tc.write), 0)
					_, request := h.setting(t, 29465)
					result, err := h.session.ScopedOperations().Invoke(h.ctx, request)
					if err != nil || result.KernelOutcome != tc.outcome || result.Delivery != operation.DeliverySent ||
						result.Acknowledgement != tc.ack || result.ReadbackRelation != tc.readback {
						t.Fatalf("set = %+v, %v", result, err)
					}
					if len(h.regulator.writes()) != 1 {
						t.Fatalf("writes = %x, want one", h.regulator.writes())
					}
				})
			}
		}
	}
}

func TestZoneTemperatureMethodReportsRefusalAndUnchangedReadback(t *testing.T) {
	zone := byte(selectedZone)
	for _, tc := range []struct {
		name  string
		write int
		check func(error) bool
	}{
		{name: "applied", write: writeApplied, check: func(err error) bool { return err == nil }},
		{name: "refused", write: writeRefused, check: func(err error) bool { return errors.Is(err, ebuserrors.ErrNACK) }},
		{name: "old value", write: writeIgnored, check: func(err error) bool {
			return err != nil && err.Error() == "B524 configuration readback mismatch"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startSettingHost(t, newSettingRegulator(nil, 0, tc.write), 0)
			poller := h.factory.poller
			witness := poller.nativeDeviceWitness(zoneTestTarget)
			writer := boundControllerConfig{poller: poller, target: zoneTestTarget, authority: witness.IdentityAuthority}
			_, err := writer.SetControllerConfig(h.ctx, "set_zone_config", &zone, "heating_zone_room_manual_temperature_setpoint", "21.5")
			if !tc.check(err) {
				t.Fatalf("method = %v; frames %x", err, h.regulator.wire.sentFrames())
			}
			if writes := h.regulator.writes(); !slices.EqualFunc(writes, [][]byte{settingWrite(21.5)}, bytes.Equal) {
				t.Fatalf("writes = %x", writes)
			}
		})
	}
}

func TestZoneDescriptionWithoutReplyIsAskedAtTheConfigurationInterval(t *testing.T) {
	regulator := newSettingRegulator(nil, 2, writeApplied)
	h := startSettingHost(t, regulator, time.Minute)
	publish := func(wantQuestions int) {
		t.Helper()
		publishZoneLimitsGraph(t, h.factory.poller)
		if got := regulator.questions(); got != wantQuestions {
			t.Fatalf("description questions = %d, want %d", got, wantQuestions)
		}
	}
	publish(1)
	publish(1)
	ageZoneDescriptionQuestions(h.factory.poller, time.Minute)
	publish(2)
	publish(2)

	// A new session asks before the interval has passed.
	if err := h.stop(); err != nil {
		t.Fatal(err)
	}
	h.factory.poller.RegisterThermalPublisher(&heat.Publisher{})
	h.restart()
	publish(3)

	regulator.describe(describedRange(15, 25, 0.5))
	publish(3)
	if route, _ := h.setting(t, 29465); route.Limits != nil {
		t.Fatalf("limits before the question was repeated = %+v", route.Limits)
	}
	ageZoneDescriptionQuestions(h.factory.poller, time.Minute)
	publish(4)
	route, request := h.setting(t, 29865)
	if route.Limits == nil || route.Limits.Max == nil || route.Limits.Max.Number.Coefficient != "29815" {
		t.Fatalf("limits of the answered question = %+v", route.Limits)
	}
	result, err := h.session.ScopedOperations().Invoke(h.ctx, request)
	if result.Delivery != operation.DeliveryNotSent || len(regulator.writes()) != 0 {
		t.Fatalf("value above the answered limit = %+v, %v; writes %x", result, err, regulator.writes())
	}
	ageZoneDescriptionQuestions(h.factory.poller, time.Minute)
	publish(4)
}

// An unset interval is the default one, not a question at every publication.
func TestZoneDescriptionWithoutReplyUsesTheDefaultInterval(t *testing.T) {
	regulator := newSettingRegulator(nil, 2, writeApplied)
	h := startSettingHost(t, regulator, 0)
	ageZoneDescriptionQuestions(h.factory.poller, time.Minute)
	publishZoneLimitsGraph(t, h.factory.poller)
	if got := regulator.questions(); got != 1 {
		t.Fatalf("description questions = %d, want 1", got)
	}
}
