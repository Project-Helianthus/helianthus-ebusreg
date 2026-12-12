package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// RetainedPointMember pairs a register read with its native member specification.
type RetainedPointMember struct {
	Read RegisterRead
	Spec semdriver.MemberSpec
}

// RetainedPointMembers lists eligible numeric register points with known units for the device class and family.
func RetainedPointMembers(class nativepoints.DeviceClass, family string, scope semdriver.ScopeID) []RetainedPointMember {
	instances := make(map[RegisterGroup][]byte)
	for _, table := range registerTables {
		for _, row := range table {
			if row.point.DeviceClass != class {
				continue
			}
			location := row.point.Locations[0]
			group := RegisterGroup{Opcode: location.Opcode, Group: location.Group}
			for index := int(location.InstanceMin); index <= int(location.InstanceMax); index++ {
				instances[group] = append(instances[group], byte(index))
			}
		}
	}

	var members []RetainedPointMember
	for _, read := range RegisterSweep(class, family, instances, nil) {
		point := read.point
		if !point.Exportable || point.Codec == nativepoints.CodecUnknown || point.ValueClass != nativepoints.ValueNumeric {
			continue
		}
		unit := retainedPointUnits[point.NativeUnit]
		if unit == "" {
			continue
		}
		quantity := point.Quantity()
		schema := retainedPointNumberSchema
		if quantity == nativepoints.QuantityTemperatureDifference {
			schema = retainedPointTemperatureDifferenceSchema
		} else if unit == "unit.kelvin" {
			continue
		}
		spec := semdriver.MemberSpec{
			Local: semdriver.MemberID(point.Name), Schema: schema,
			Units: unit, Mode: "retained", Scope: scope,
		}
		location := point.Locations[0]
		if location.InstanceRule == nativepoints.InstanceIndexed {
			if read.Selector.Instance < location.InstanceMin || read.Selector.Instance > location.InstanceMax {
				continue
			}
			spec.Channel = strconv.Itoa(int(read.Selector.Instance))
		} else if read.Selector.Instance != 0 {
			continue
		}
		members = append(members, RetainedPointMember{Read: read, Spec: spec})
	}
	return members
}

const (
	retainedPointNumberSchema                semdriver.SchemaRef = "ebusreg.retained_point.number"
	retainedPointTemperatureDifferenceSchema semdriver.SchemaRef = "ebusreg.retained_point.temperature_difference"
)

var retainedPointUnits = map[string]semreg.DefinitionID{
	"°C": "unit.celsius", "K": "unit.kelvin", "bar": "unit.bar", "L/min": "unit.litre_per_minute",
	"L/h": "unit.cubic_metre_per_second", "kWh": "unit.kilowatt_hour",
	"W": "unit.watt", "kW": "unit.watt", "h": "unit.second", "min": "unit.second",
	"s": "unit.second", "%": "unit.percent", "count": "unit.count", "steps": "unit.count",
	"rpm": "unit.revolution_per_minute",
}

// RetainedPointSource scopes retained points to a device resource, physical authority, class, and family.
type RetainedPointSource struct {
	Resource  semreg.ResourceID
	Authority string
	Class     nativepoints.DeviceClass
	Family    string
}

// NodeID returns a stable, opaque point ID derived from the source and full register selector.
func (member RetainedPointMember) NodeID(source RetainedPointSource) semdriver.NodeID {
	key := member.Read.Selector
	canonical := fmt.Sprintf("%q/%q/%q/%q/%02x%02x%02x%02x%02x%04x",
		source.Resource, source.Authority, source.Class, source.Family,
		key.Primary, key.Secondary, key.Opcode, key.Group, key.Instance, key.Register)
	return semdriver.NodeID(fmt.Sprintf("point.%x", sha256.Sum256([]byte(canonical))))
}

// Reader builds a native observation from the supplied retained sample and its freshness window.
func (member RetainedPointMember) Reader(sample func(RegisterSelector) (RetainedRegister, time.Duration), now func() time.Time) semdriver.ObservedReader {
	return func(context.Context) (semdriver.NativeObservation, error) {
		entry, ttl := sample(member.Read.Selector)
		if entry.Selector != member.Read.Selector || entry.Name != member.Read.Name || entry.ReceivedAt.IsZero() {
			return semdriver.NativeObservation{Absent: true}, nil
		}
		age := max(now().Sub(entry.ReceivedAt), 0)
		ageNS := semreg.Uint64(strconv.FormatInt(int64(age), 10))
		observation := semdriver.NativeObservation{
			Raw: bytes.Clone(entry.Raw), Age: &ageNS, Freshness: semreg.FreshnessStale,
			ReceivedAt: &semreg.TimePoint{ClockID: "clock.utc", UncertaintyNS: "0",
				UnixNanoseconds: semreg.Int64(strconv.FormatInt(entry.ReceivedAt.UnixNano(), 10))},
		}
		if age >= ttl || entry.SI == nil || entry.DecodeError != nil || entry.Candidate != nil {
			return observation, nil
		}
		value := entry.SI.Native
		switch member.Read.point.NativeUnit {
		case "L/h", "kW", "h", "min":
			value = entry.SI.SI
		}
		number, ok := new(big.Rat).SetString(value)
		if ok {
			encoded, _ := number.Float64()
			observation.Encoded = strconv.AppendFloat(nil, encoded, 'g', -1, 64)
			observation.Freshness = semreg.FreshnessFresh
		}
		return observation, nil
	}
}
