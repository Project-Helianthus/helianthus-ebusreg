package owner

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/heat"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

type refrigerantReadingKey struct {
	target byte
	body   string
}

type refrigerantThermalSample struct {
	witness registry.QualifiedIdentityWitness
	source  byte
	number  semreg.Decimal
	reply   []byte
	at      time.Time
	// missed reports that a later read got no value.
	missed bool
}

type refrigerantThermalState struct {
	// polled is when the last refrigerant reads were sent.
	polled time.Time
	// restart tells the recurring task to start its interval again.
	restartOnce sync.Once
	restart     chan struct{}
	start       time.Time
	samples     map[refrigerantReadingKey]refrigerantThermalSample
}

// retainRefrigerantReading keeps the value of a reply for the thermal graph.
// Only the interface unit has values that a feed publishes. A reply that gives
// no number counts as a missed read.
func (p *vaillantSemanticPoller) retainRefrigerantReading(device sweepDevice, request protocol.Frame, witness registry.QualifiedIdentityWitness, reply []byte, at time.Time) {
	if device.class != nativepoints.DeviceClassHeatPumpInterfaceUnit {
		return
	}
	number, ok := thermal.DecodeB509(thermal.B509Selector{Class: string(device.class), Body: string(request.Data)}, reply)
	if !ok {
		p.missRefrigerantReading(device, request.Data)
		return
	}
	if !witness.Current || witness.IdentityAuthority.Manufacturer != "VAILLANT" || witness != p.nativeDeviceWitness(device.target) {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	state := &p.refrigerantThermal
	if state.samples == nil {
		state.start = at
		state.samples = make(map[refrigerantReadingKey]refrigerantThermalSample)
	}
	state.samples[refrigerantReadingKey{device.target, string(request.Data)}] = refrigerantThermalSample{
		witness: witness, source: request.Source, number: number, reply: bytes.Clone(reply), at: at,
	}
}

func (p *vaillantSemanticPoller) missRefrigerantReading(device sweepDevice, body []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := refrigerantReadingKey{device.target, string(body)}
	if sample, ok := p.refrigerantThermal.samples[key]; ok {
		sample.missed = true
		p.refrigerantThermal.samples[key] = sample
	}
}

// thermalPumpReadings returns the retained readings of the listed heat pumps. A
// reading is fresh for one refrigerant cycle.
func (p *vaillantSemanticPoller) thermalPumpReadings(pumps []heat.Pump) []heat.DHWReading {
	p.mu.Lock()
	source, start := p.source, p.refrigerantThermal.start
	samples := make(map[refrigerantReadingKey]refrigerantThermalSample, len(p.refrigerantThermal.samples))
	for key, sample := range p.refrigerantThermal.samples {
		samples[key] = sample
	}
	p.mu.Unlock()
	if len(samples) == 0 {
		return nil
	}
	now := p.now()
	var readings []heat.DHWReading
	for key, sample := range samples {
		witness := p.nativeDeviceWitness(key.target)
		if !witness.Current || sample.witness != witness || sample.source != source {
			continue
		}
		device, ok := p.reg.LookupEntrySnapshot(key.target)
		if !ok || !slices.ContainsFunc(pumps, func(pump heat.Pump) bool {
			return pump.Serial == device.SerialNumber &&
				strings.ToUpper(strings.TrimSpace(pump.Serial)) == witness.IdentityAuthority.SerialNumber
		}) {
			continue
		}
		readings = append(readings, heat.DHWReading{
			Reading: heat.Reading{Present: true, Stale: sample.missed, Text: plainDecimal(sample.number),
				Selector: fmt.Sprintf("% X", key.body)},
			Reply: sample.reply, ReceivedAt: sample.at, EvaluatedAt: now, ClockStart: start,
			FreshFor: thermal.RefrigerantCycle, RetainFor: max(p.dhwStaleTTL, 2*thermal.RefrigerantCycle),
			PumpSerial: device.SerialNumber,
		})
	}
	slices.SortFunc(readings, func(a, b heat.DHWReading) int {
		return cmp.Or(strings.Compare(a.PumpSerial, b.PumpSerial), strings.Compare(a.Selector, b.Selector))
	})
	return readings
}

// plainDecimal writes a decimal without an exponent.
func plainDecimal(number semreg.Decimal) string {
	digits, negative := strings.CutPrefix(number.Coefficient, "-")
	sign := ""
	if negative {
		sign = "-"
	}
	if number.Exponent10 >= 0 {
		if digits == "0" {
			return "0"
		}
		return sign + digits + strings.Repeat("0", int(number.Exponent10))
	}
	places := int(-number.Exponent10)
	if len(digits) <= places {
		digits = strings.Repeat("0", places-len(digits)+1) + digits
	}
	point := len(digits) - places
	return sign + digits[:point] + "." + digits[point:]
}
