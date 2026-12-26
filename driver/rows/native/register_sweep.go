package native

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/thermal"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/input"
	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
	"github.com/Project-Helianthus/helianthus-semreg/semreg/v1/roweval"
)

type registerRow struct {
	point            nativepoints.Point
	oneByteCandidate bool
}

var registerTables = [][]registerRow{
	b509BoilerRows, b509HeatPumpRows, b509HeatPumpInterfaceUnitRows,
	b524_02_00Rows, b524_02_01Rows, b524_02_02Rows, b524_02_03Rows, b524_02_04Rows, b524_02_05Rows, b524_02_08Rows, b524_02_09Rows, b524_02_0aRows,
	b524_06_01Rows, b524_06_02Rows, b524_06_03Rows, b524_06_04Rows, b524_06_05Rows, b524_06_06Rows, b524_06_07Rows, b524_06_08Rows,
	b524_06_09Rows, b524_06_0aRows, b524_06_0bRows, b524_06_0cRows, b524_06_0dRows, b524_06_0eRows, b524_06_0fRows,
}

// RegisterSelector identifies a register by command, opcode, group, instance and address.
type RegisterSelector struct {
	Primary, Secondary byte
	Opcode, Group      byte
	Instance           byte
	Register           uint16
}

// RegisterGroup identifies the opcode and group used to look up discovered instances.
type RegisterGroup struct {
	Opcode, Group byte
}

// RegisterRead describes a sweep request and the row used to decode its reply.
type RegisterRead struct {
	Selector RegisterSelector
	Name     string
	Level    string

	point            nativepoints.Point
	oneByteCandidate bool
	serviceData      []byte
	serviceDecode    func([]byte) (json.RawMessage, error)
}

// Request builds the wire frame for this read between the given source and target.
func (read RegisterRead) Request(source, target byte) protocol.Frame {
	key := read.Selector
	frame := protocol.Frame{Source: source, Target: target, Primary: key.Primary, Secondary: key.Secondary}
	if read.serviceData != nil {
		frame.Data = bytes.Clone(read.serviceData)
	} else if key.Secondary == 0x09 && key.Opcode == 0x54 {
		frame.Data = binary.BigEndian.AppendUint16([]byte{key.Opcode, key.Group, key.Instance}, key.Register)
	} else if key.Secondary == 0x09 {
		frame.Data = binary.BigEndian.AppendUint16([]byte{key.Opcode}, key.Register)
	} else {
		frame.Data = binary.LittleEndian.AppendUint16([]byte{key.Opcode, 0, key.Group, key.Instance}, key.Register)
	}
	return frame
}

// RetainedRegister holds the raw reply, receive time and any decoded values or decode error.
type RetainedRegister struct {
	Selector    RegisterSelector
	Name        string
	Level       string
	ReceivedAt  time.Time
	Raw         []byte
	Native      *nativepoints.NativeValue
	SI          *nativepoints.Value
	DecodeError error `json:"-"`
	Candidate   *RegisterWidthCandidate
	Catalogue   json.RawMessage `json:"catalogue,omitempty"`
}

// RegisterWidthCandidate records an alternative reply width and its evidence level.
type RegisterWidthCandidate struct {
	Width int
	Level string
}

// Age returns the elapsed time from receipt to the supplied time.
func (entry RetainedRegister) Age(now time.Time) time.Duration {
	return now.Sub(entry.ReceivedAt)
}

// Retain copies the raw reply and decodes native and SI values when the row defines them.
func (read RegisterRead) Retain(raw []byte, receivedAt time.Time) RetainedRegister {
	return read.retain(raw, receivedAt, nativepoints.DecodeNative)
}

func (read RegisterRead) retain(raw []byte, receivedAt time.Time, decode func(nativepoints.Point, []byte) (nativepoints.NativeValue, error)) RetainedRegister {
	entry := RetainedRegister{
		Selector: read.Selector, Name: read.Name, Level: read.Level,
		Raw: bytes.Clone(raw), ReceivedAt: receivedAt,
	}
	if read.serviceDecode != nil {
		entry.Catalogue, entry.DecodeError = read.serviceDecode(raw)
		return entry
	}
	point := read.point
	if point.Codec == nativepoints.CodecUnknown {
		return entry
	}
	if read.oneByteCandidate {
		entry.Candidate = &RegisterWidthCandidate{Width: 1, Level: "Unknown"}
		if len(raw) == 1 {
			point.Codec = nativepoints.CodecUint8
		}
	}
	if status, ok := circuitRawStatus(read.Selector, raw); ok {
		entry.Native = &status
		return entry
	}
	if isEnergyYield(read.Selector) && bytes.Equal(raw, []byte{0xff, 0xff, 0xff, 0xff}) {
		entry.DecodeError = &nativepoints.DecodeError{
			DeviceClass: point.DeviceClass, Name: point.Name,
			Failure: nativepoints.DecodeSentinel, Length: len(raw), Width: 4,
		}
		return entry
	}
	value, err := decode(point, raw)
	if err != nil {
		entry.DecodeError = err
		return entry
	}
	entry.Native = &value
	if point.Exportable {
		if si, err := nativepoints.Decode(point, raw); err == nil {
			entry.SI = &si
		}
	}
	return entry
}

// circuitRawStatus decodes the one-byte circuit status of the thermal row. The
// byte has no documented meaning, so its unit is raw.
func circuitRawStatus(key RegisterSelector, raw []byte) (nativepoints.NativeValue, bool) {
	at := thermal.B524CircuitRawStatus(key.Instance).At
	if key.Secondary != 0x24 || key.Opcode != at.Opcode || key.Group != at.Group || key.Register != at.Register {
		return nativepoints.NativeValue{}, false
	}
	evaluation, err := thermal.EvaluateB524CircuitRawStatus(key.Instance, roweval.Acquired[input.B524Selector]{Selector: at, Payload: raw})
	if err != nil || evaluation.Native == nil || evaluation.Native.Value == nil || evaluation.Native.Value.Quantity == nil {
		return nativepoints.NativeValue{}, false
	}
	quantity := evaluation.Native.Value.Quantity
	// A byte is a whole number, so the exponent only counts trailing zeros.
	return nativepoints.NativeValue{
		ValueClass: nativepoints.ValueNumeric, NativeUnit: string(quantity.Unit),
		Native: quantity.Number.Coefficient + strings.Repeat("0", int(quantity.Number.Exponent10)),
	}, true
}

// RegisterDiscovery returns the connected predicates for remote groups without an existing discovery schedule.
func RegisterDiscovery(family string, scheduledGroups map[byte]bool) []RegisterRead {
	var tables [][]registerRow
	instances := make(map[RegisterGroup][]byte)
	for _, table := range registerTables {
		for _, row := range table {
			location := row.point.Locations[0]
			if row.point.Secondary != 0x24 || location.Opcode != 6 || location.Register != 1 || scheduledGroups[location.Group] {
				continue
			}
			group := RegisterGroup{Opcode: location.Opcode, Group: location.Group}
			for instance := int(location.InstanceMin); instance <= int(location.InstanceMax); instance++ {
				instances[group] = append(instances[group], byte(instance))
			}
			tables = append(tables, []registerRow{row})
		}
	}
	return registerSweep(tables, nativepoints.DeviceClassController, family, instances, nil)
}

// RegisterSweep returns selector-ordered reads for the device and its discovered instances,
// skipping selectors already scheduled by the caller.
func RegisterSweep(class nativepoints.DeviceClass, family string, instances map[RegisterGroup][]byte, scheduled map[RegisterSelector]bool) []RegisterRead {
	return registerSweep(registerTables, class, family, instances, scheduled)
}

func registerSweep(tables [][]registerRow, class nativepoints.DeviceClass, family string, instances map[RegisterGroup][]byte, scheduled map[RegisterSelector]bool) []RegisterRead {
	var reads []RegisterRead
	knownController := family == "controller-700" || family == "controller-720"
	seen := make(map[RegisterSelector]bool)
	for _, table := range tables {
		for _, row := range table {
			point := row.point
			if point.DeviceClass != class {
				continue
			}
			location := point.Locations[0]
			if knownController && len(location.ControllerFamilies) != 0 && !slices.Contains(location.ControllerFamilies, family) {
				continue
			}
			key := RegisterSelector{Primary: point.Primary, Secondary: point.Secondary, Opcode: location.Opcode, Group: location.Group, Register: location.Register}
			if location.Selector != "" {
				selector, err := hex.DecodeString(strings.ReplaceAll(location.Selector, " ", ""))
				if err != nil {
					continue
				}
				switch {
				case key.Opcode == 0x0d && len(selector) == 2:
					key.Register = binary.BigEndian.Uint16(selector)
				case key.Opcode == 0x54 && len(selector) == 5 && selector[0] == key.Opcode:
					key.Group, key.Instance = selector[1], selector[2]
					key.Register = binary.BigEndian.Uint16(selector[3:])
				default:
					continue
				}
			}
			point, _ = point.ForLocation(0)
			level := "Hypothesis"
			if point.Name == "" || (class == nativepoints.DeviceClassController && !knownController) {
				point.Codec = nativepoints.CodecUnknown
				level = "Unknown"
			}
			for _, instance := range registerInstances(location, family, instances) {
				if key.Opcode != 0x54 {
					key.Instance = instance
				}
				if scheduled[key] || seen[key] {
					continue
				}
				seen[key] = true
				reads = append(reads, RegisterRead{Selector: key, Name: point.Name, Level: level, point: point, oneByteCandidate: row.oneByteCandidate})
			}
		}
	}
	sort.Slice(reads, func(i, j int) bool { return selectorLess(reads[i].Selector, reads[j].Selector) })
	return reads
}

func registerInstances(location nativepoints.Location, family string, instances map[RegisterGroup][]byte) []byte {
	group := RegisterGroup{Opcode: location.Opcode, Group: location.Group}
	if location.Opcode == 0x02 {
		switch location.Group {
		case 0x00:
			if family == "controller-700" {
				switch location.Register {
				case 0x0016, 0x0042, 0x0043, 0x00a4:
					return instances[RegisterGroup{Opcode: 0x02, Group: 0x09}]
				}
			}
			return []byte{0}
		case 0x01:
			return []byte{0}
		case 0x0a:
			// The register map provides a selector interval with unknown physical topology.
			if instances[group] == nil && (family == "controller-700" || family == "controller-720") {
				var configured []byte
				for instance := int(location.InstanceMin); instance <= int(location.InstanceMax); instance++ {
					configured = append(configured, byte(instance))
				}
				return configured
			}
		}
	}
	if location.InstanceRule == nativepoints.InstanceSingle {
		return []byte{0}
	}
	return instances[group]
}

func selectorLess(a, b RegisterSelector) bool {
	left := [...]uint16{uint16(a.Primary), uint16(a.Secondary), uint16(a.Opcode), uint16(a.Group), uint16(a.Instance), a.Register}
	right := [...]uint16{uint16(b.Primary), uint16(b.Secondary), uint16(b.Opcode), uint16(b.Group), uint16(b.Instance), b.Register}
	return slices.Compare(left[:], right[:]) < 0
}

// SelectRetainedRegisters filters by group, instance and name and returns stable selector order.
// Nil group and instance filters and an empty name match any value.
func SelectRetainedRegisters(entries []RetainedRegister, group, instance *byte, name string) []RetainedRegister {
	var selected []RetainedRegister
	for _, entry := range entries {
		if (group == nil || entry.Selector.Group == *group) &&
			(instance == nil || entry.Selector.Instance == *instance) && (name == "" || entry.Name == name) {
			selected = append(selected, entry)
		}
	}
	sort.SliceStable(selected, func(i, j int) bool { return selectorLess(selected[i].Selector, selected[j].Selector) })
	return selected
}
