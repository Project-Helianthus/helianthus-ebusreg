package driver

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	ebuserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

// A device record is what a report about a device needs: its identification reply, a fixed list of B509 and
// B524 register replies and, on request, the frames of those exchanges. The record is one JSON document; the
// driver stores and uploads nothing. Every exchange is one of the instance's explorer reads, sent once from
// the admitted source.
//
// Without include_pii the record replaces personal values and its manifest names what it replaced: the
// device ID, serial number and MAC address of the registry entry become SHA-256 digests, the device ID bytes
// of the identification reply become zero and so does every run of text in a reply.

const (
	deviceRecordSchemaVersion = 1
	deviceRecordModulePath    = "github.com/Project-Helianthus/helianthus-ebusreg"
	// The record reads registers 0x0000 up to this count of group 0x00, instance 0x00, over B524.
	deviceRecordB524Registers = 8
	deviceRecordEmptyReply    = "empty response"
	deviceRecordUnanswered    = "no register read was answered"
)

// deviceRecordB509Registers are the B509 registers that the record reads.
var deviceRecordB509Registers = []uint16{0x2800, 0x2820, 0x2840, 0x2860, 0x2880, 0x28A0, 0x28C0, 0x28E0}

type deviceRecord struct {
	Manifest       deviceRecordManifest       `json:"manifest"`
	Identification deviceRecordIdentification `json:"identification"`
	B509           deviceRecordRegisters      `json:"b509"`
	B524           deviceRecordRegisters      `json:"b524"`
	Frames         []deviceRecordTraffic      `json:"frames,omitempty"`
}

type deviceRecordManifest struct {
	SchemaVersion int                  `json:"schema_version"`
	CreatedAt     string               `json:"created_at"`
	DriverVersion string               `json:"driver_version"`
	UnknownReason string               `json:"unknown_reason,omitempty"`
	Device        deviceRecordDevice   `json:"device"`
	Privacy       deviceRecordPrivacy  `json:"privacy"`
	Captures      deviceRecordCaptures `json:"captures"`
}

type deviceRecordDevice struct {
	Address         string `json:"address"`
	Manufacturer    string `json:"manufacturer"`
	DeviceID        string `json:"device_id,omitempty"`
	DeviceIDHash    string `json:"device_id_hash,omitempty"`
	SerialNumber    string `json:"serial_number,omitempty"`
	SerialHash      string `json:"serial_number_hash,omitempty"`
	MacAddress      string `json:"mac_address,omitempty"`
	MacHash         string `json:"mac_address_hash,omitempty"`
	SoftwareVersion string `json:"software_version"`
	HardwareVersion string `json:"hardware_version"`
}

type deviceRecordPrivacy struct {
	IncludePII   bool     `json:"include_pii"`
	Redactions   []string `json:"redactions"`
	Minimization string   `json:"minimization"`
	Review       string   `json:"review"`
	Retention    string   `json:"retention"`
	Regulations  []string `json:"regulations"`
	OptInHint    string   `json:"opt_in_hint"`
}

type deviceRecordCaptures struct {
	Identify      bool `json:"identify"`
	B509Reads     int  `json:"b509_reads"`
	B524Reads     int  `json:"b524_reads"`
	TrafficFrames int  `json:"traffic_frames"`
}

type deviceRecordFrame struct {
	Source    byte   `json:"source"`
	Target    byte   `json:"target"`
	Primary   byte   `json:"primary"`
	Secondary byte   `json:"secondary"`
	Data      string `json:"data"`
}

type deviceRecordIdentification struct {
	Request   deviceRecordFrame `json:"request"`
	Response  deviceRecordFrame `json:"response"`
	Parsed    map[string]string `json:"parsed,omitempty"`
	Error     string            `json:"error,omitempty"`
	Redacted  bool              `json:"redacted"`
	Timestamp string            `json:"timestamp"`
}

// deviceRecordRegisters is one group of register reads. Error says that none of them was answered.
type deviceRecordRegisters struct {
	Requests []deviceRecordRead `json:"requests"`
	Error    string             `json:"error,omitempty"`
}

type deviceRecordRead struct {
	Timestamp string            `json:"timestamp"`
	Request   deviceRecordFrame `json:"request"`
	Response  deviceRecordFrame `json:"response"`
	Error     string            `json:"error,omitempty"`
	// TextReplaced marks a reply in which text became zero bytes.
	TextReplaced bool `json:"text_replaced,omitempty"`
}

type deviceRecordTraffic struct {
	Timestamp string            `json:"timestamp"`
	Dir       string            `json:"dir"`
	Frame     deviceRecordFrame `json:"frame"`
	Error     string            `json:"error,omitempty"`
}

// deviceRecorder holds one record_device call.
type deviceRecorder struct {
	scans      *explorerScans
	ctx        context.Context
	source     byte
	target     byte
	includePII bool
	keepFrames bool
	frames     []deviceRecordTraffic
	// What the record replaced.
	deviceIDReplaced bool
	textReplaced     bool
}

// recordDevice reads one device and returns its record. A cancelled call returns the caller's error and
// sends nothing more; a source that is not admitted is refused.
func (s *explorerScans) recordDevice(ctx context.Context, data []byte) ([]byte, error) {
	var args struct {
		Address       *integerArgument `json:"address"`
		IncludePII    bool             `json:"include_pii"`
		IncludeFrames bool             `json:"include_frames"`
	}
	if err := decodeMethodArguments(data, &args, "address"); err != nil {
		return nil, err
	}
	var numbers explorerNumbers
	address := numbers.byteOf("address", args.Address)
	if numbers.err != nil {
		return explorerRefusal(explorerCodeArgument, numbers.err.Error())
	}
	if kind := protocol.FrameTypeForTarget(address); kind == protocol.FrameTypeBroadcast || kind == protocol.FrameTypeUnknown {
		return explorerRefusal(explorerCodeArgument, fmt.Sprintf("0x%02x is not a device address", address))
	}
	source, err := s.admittedSource(ctx, 0)
	if err != nil {
		return explorerFailure(err)
	}
	entry, known := s.deviceEntry(address)
	recorder := &deviceRecorder{
		scans: s, ctx: ctx, source: source, target: address,
		includePII: args.IncludePII, keepFrames: args.IncludeFrames,
	}
	if known {
		// An address that takes requests is read as asked. A source address takes none, so the device is
		// read at an address of its entry that does.
		if protocol.FrameTypeForTarget(address) == protocol.FrameTypeInitiatorInitiator {
			if target, ok := entry.AddressByRole(registry.SlotRoleSlave); ok {
				recorder.target = target
			}
		}
		address = deviceRecordAddress(entry, recorder.target)
	}
	record, err := recorder.record()
	if err != nil {
		return explorerFailure(err)
	}
	record.Manifest = recorder.manifest(address, entry, known, record)
	return json.Marshal(record)
}

// deviceRecordAddress is the address that the manifest names for a read of target: the display address of
// an entry, or target itself when the entry has several addresses that take requests.
func deviceRecordAddress(entry registry.DeviceEntrySnapshot, target byte) byte {
	primary := entry.PrimaryDisplayAddress()
	targets := 0
	for _, address := range inventoryAddresses(primary, entry.Addresses) {
		if protocol.FrameTypeForTarget(byte(address)) != protocol.FrameTypeInitiatorInitiator {
			targets++
		}
	}
	if targets > 1 {
		return target
	}
	return primary
}

func (r *deviceRecorder) record() (deviceRecord, error) {
	var record deviceRecord
	var err error
	if record.Identification, err = r.identification(); err != nil {
		return deviceRecord{}, err
	}
	factory, key := r.scans.factory, r.scans.key
	for _, addr := range deviceRecordB509Registers {
		request := []byte{owner.ExplorerB509OpcodeRead, byte(addr >> 8), byte(addr)}
		read, err := r.register(0x09, request, func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB509Register(key, ctx, r.source, r.target, owner.ExplorerB509OpcodeRead, addr)
		})
		if err != nil {
			return deviceRecord{}, err
		}
		record.B509.Requests = append(record.B509.Requests, read)
	}
	for addr := uint16(0); addr < deviceRecordB524Registers; addr++ {
		request := []byte{owner.ExplorerB524OpcodeLocal, 0x00, 0x00, 0x00, byte(addr), byte(addr >> 8)}
		read, err := r.register(0x24, request, func(ctx context.Context) ([]byte, error) {
			return factory.ExplorerB524Register(key, ctx, r.source, r.target, owner.ExplorerB524OpcodeLocal, 0x00, 0x00, addr)
		})
		if err != nil {
			return deviceRecord{}, err
		}
		record.B524.Requests = append(record.B524.Requests, read)
	}
	record.B509.markUnanswered()
	record.B524.markUnanswered()
	record.Frames = r.frames
	return record, nil
}

func (g *deviceRecordRegisters) markUnanswered() {
	if !slices.ContainsFunc(g.Requests, func(read deviceRecordRead) bool { return read.Error == "" }) {
		g.Error = deviceRecordUnanswered
	}
}

func (r *deviceRecorder) request(primary, secondary byte, data []byte) deviceRecordFrame {
	return deviceRecordFrame{
		Source: r.source, Target: r.target, Primary: primary, Secondary: secondary, Data: hex.EncodeToString(data),
	}
}

func (r *deviceRecorder) frame(stamp, direction string, frame deviceRecordFrame, failure string) {
	if r.keepFrames {
		r.frames = append(r.frames, deviceRecordTraffic{Timestamp: stamp, Dir: direction, Frame: frame, Error: failure})
	}
}

func deviceRecordStamp() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// exchange makes one read and records its frames. replace removes the personal values of an answered reply.
// failure is the error text of a read that the bus or the device failed, which is part of the record; end is
// set when the call has to stop, because the caller is cancelled or the instance has no admitted source.
func (r *deviceRecorder) exchange(stamp string, request deviceRecordFrame, read func(context.Context) ([]byte, error), replace func([]byte) []byte) (response deviceRecordFrame, payload []byte, failure string, end error) {
	r.frame(stamp, "tx", request, "")
	data, err := read(r.ctx)
	if cancelled := r.ctx.Err(); cancelled != nil {
		return deviceRecordFrame{}, nil, "", cancelled
	}
	reply := deviceRecordFrame{
		Source: request.Target, Target: request.Source, Primary: request.Primary, Secondary: request.Secondary,
	}
	switch {
	case ExplorerSourceUnavailable(err):
		return deviceRecordFrame{}, nil, "", err
	case errors.Is(err, ErrExplorerEmptyResponse):
		return deviceRecordFrame{}, nil, deviceRecordEmptyReply, nil
	case err != nil:
		r.frame(deviceRecordStamp(), "rx", reply, err.Error())
		return deviceRecordFrame{}, nil, err.Error(), nil
	}
	recorded := data
	if !r.includePII {
		recorded = replace(data)
	}
	reply.Data = hex.EncodeToString(recorded)
	r.frame(deviceRecordStamp(), "rx", reply, "")
	return reply, data, "", nil
}

func (r *deviceRecorder) register(secondary byte, data []byte, read func(context.Context) ([]byte, error)) (deviceRecordRead, error) {
	result := deviceRecordRead{Timestamp: deviceRecordStamp(), Request: r.request(0xB5, secondary, data)}
	var err error
	result.Response, _, result.Error, err = r.exchange(result.Timestamp, result.Request, read, func(reply []byte) []byte {
		replaced, found := replaceReplyText(reply)
		result.TextReplaced = found
		r.textReplaced = r.textReplaced || found
		return replaced
	})
	return result, err
}

// identification reads the identification reply (07 04) and its fields.
func (r *deviceRecorder) identification() (deviceRecordIdentification, error) {
	result := deviceRecordIdentification{
		Timestamp: deviceRecordStamp(), Request: r.request(0x07, 0x04, nil), Redacted: !r.includePII,
	}
	response, payload, failure, err := r.exchange(result.Timestamp, result.Request, func(ctx context.Context) ([]byte, error) {
		return r.scans.factory.explorerIdentify(r.scans.key, ctx, r.source, r.target)
	}, r.replaceIdentification)
	if err != nil {
		return deviceRecordIdentification{}, err
	}
	result.Response, result.Error = response, failure
	if failure == "" {
		result.Parsed = r.parseIdentification(payload)
	}
	return result, nil
}

// replaceIdentification zeroes the device ID bytes of an identification reply and any text after its
// version bytes. A reply too short to hold the versions is searched for text as a whole.
func (r *deviceRecorder) replaceIdentification(payload []byte) []byte {
	replaced := slices.Clone(payload)
	if len(replaced) >= 6 {
		clear(replaced[1:6])
		r.deviceIDReplaced = true
	}
	start := 0
	if len(replaced) >= 10 {
		start = 10
	}
	tail, found := replaceReplyText(replaced[start:])
	r.textReplaced = r.textReplaced || found
	return append(replaced[:start], tail...)
}

func (r *deviceRecorder) parseIdentification(payload []byte) map[string]string {
	if len(payload) < 10 {
		return map[string]string{"decode_error": fmt.Errorf("identify short payload: %w", ebuserrors.ErrInvalidPayload).Error()}
	}
	manufacturer := fmt.Sprintf("0x%02X", payload[0])
	if payload[0] == 0xB5 {
		manufacturer = "Vaillant"
	}
	deviceID := ""
	if r.includePII {
		deviceID = strings.Trim(string(payload[1:6]), " \x00")
	}
	return map[string]string{
		"manufacturer": manufacturer,
		"device_id":    deviceID,
		"sw_version":   fmt.Sprintf("%02X%02X", payload[6], payload[7]),
		"hw_version":   fmt.Sprintf("%02X%02X", payload[8], payload[9]),
	}
}

// replaceReplyText zeroes each run of text of a reply and reports whether there was one. Text is three or
// more characters in a row, printable ASCII or letters of UTF-8 or Latin-1, among them at least two ASCII
// letters or digits or three letters of more than one byte. Shorter runs stay. A numeric value whose bytes
// meet the rule is replaced as well.
func replaceReplyText(data []byte) ([]byte, bool) {
	replaced, found := slices.Clone(data), false
	for start := 0; start < len(data); {
		end, characters, plain, wide := start, 0, 0, 0
		for end < len(data) {
			character, size := textCharacter(data[end:])
			if size == 0 {
				break
			}
			switch {
			case size > 1:
				wide++
			case character < utf8.RuneSelf && (unicode.IsLetter(character) || unicode.IsDigit(character)):
				plain++
			}
			characters, end = characters+1, end+size
		}
		if characters >= 3 && (plain >= 2 || wide >= 3) {
			clear(replaced[start:end])
			found = true
		}
		start = max(end, start+1)
	}
	return replaced, found
}

// textCharacter returns the text character at the start of data and its length, or zero for another byte.
func textCharacter(data []byte) (rune, int) {
	first := rune(data[0])
	if first >= 0x20 && first <= 0x7E {
		return first, 1
	}
	if character, size := utf8.DecodeRune(data); size > 1 && unicode.IsLetter(character) {
		return character, size
	}
	if first >= 0xC0 && unicode.IsLetter(first) {
		return first, 1
	}
	return 0, 0
}

func (r *deviceRecorder) manifest(address byte, entry registry.DeviceEntrySnapshot, known bool, record deviceRecord) deviceRecordManifest {
	device := deviceRecordDevice{
		Address: fmt.Sprintf("0x%02x", address), Manufacturer: entry.Manufacturer, DeviceID: entry.DeviceID,
		SerialNumber: entry.SerialNumber, MacAddress: entry.MacAddress,
		SoftwareVersion: entry.SoftwareVersion, HardwareVersion: entry.HardwareVersion,
	}
	redactions := []string{}
	if !r.includePII {
		for _, personal := range []struct {
			name          string
			value, digest *string
			inReply       bool
		}{
			{"device_id", &device.DeviceID, &device.DeviceIDHash, r.deviceIDReplaced},
			{"serial_number", &device.SerialNumber, &device.SerialHash, false},
			{"mac_address", &device.MacAddress, &device.MacHash, false},
		} {
			held := *personal.value != ""
			if held {
				digest := sha256.Sum256([]byte(*personal.value))
				*personal.digest, *personal.value = hex.EncodeToString(digest[:]), ""
			}
			if held || personal.inReply {
				redactions = append(redactions, personal.name)
			}
		}
		if r.textReplaced {
			redactions = append(redactions, "reply_text")
		}
	}
	manifest := deviceRecordManifest{
		SchemaVersion: deviceRecordSchemaVersion, CreatedAt: deviceRecordStamp(),
		DriverVersion: deviceRecordDriverVersion(debug.ReadBuildInfo()), Device: device,
		Privacy: deviceRecordPrivacy{
			IncludePII: r.includePII, Redactions: redactions,
			Minimization: "record contains identify response, sampled registers, and optional frames",
			Review:       "review the record before sharing",
			Retention:    "retain for the shortest time needed; recommended <= 7 days",
			Regulations:  []string{"GDPR", "CCPA"},
			OptInHint:    "set include_pii to include identifiers",
		},
		Captures: deviceRecordCaptures{
			Identify:  record.Identification.Error == "",
			B509Reads: len(record.B509.Requests), B524Reads: len(record.B524.Requests),
			TrafficFrames: len(record.Frames),
		},
	}
	if known && len(entry.Planes) == 0 {
		manifest.UnknownReason = "no plane providers matched device info"
	}
	return manifest
}

// deviceRecordDriverVersion is the version of this module in the running program, or "unknown".
func deviceRecordDriverVersion(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return "unknown"
	}
	for _, module := range append([]*debug.Module{&info.Main}, info.Deps...) {
		if module.Path != deviceRecordModulePath {
			continue
		}
		if module.Replace != nil {
			module = module.Replace
		}
		if module.Version != "" {
			return module.Version
		}
	}
	return "unknown"
}

// deviceRegistry is the registry of the instance, nil when it has none.
func (s *explorerScans) deviceRegistry() *registry.DeviceRegistry {
	built := s.factory.instances[semdriver.InstanceKey(s.key)]
	built.mu.Lock()
	defer built.mu.Unlock()
	return built.substrate.Registry
}

// deviceEntry is the registry entry that answers on address.
func (s *explorerScans) deviceEntry(address byte) (registry.DeviceEntrySnapshot, bool) {
	if devices := s.deviceRegistry(); devices != nil {
		return devices.LookupEntrySnapshot(address)
	}
	return registry.DeviceEntrySnapshot{}, false
}

// unprofiledDevice is one device that no profile matched. It carries no serial number and no MAC address.
type unprofiledDevice struct {
	Address         int    `json:"address"`
	Addresses       []int  `json:"addresses"`
	Manufacturer    string `json:"manufacturer"`
	DeviceID        string `json:"device_id"`
	SoftwareVersion string `json:"software_version"`
	HardwareVersion string `json:"hardware_version"`
}

// devicesWithoutProfile lists the devices of the registry that no plane provider matched. It sends nothing.
func (s *explorerScans) devicesWithoutProfile(_ context.Context, data []byte) ([]byte, error) {
	if err := decodeMethodArguments(data, &struct{}{}); err != nil {
		return nil, err
	}
	list := []unprofiledDevice{}
	if devices := s.deviceRegistry(); devices != nil {
		devices.IterateSnapshots(func(entry registry.DeviceEntrySnapshot) bool {
			if len(entry.Planes) == 0 {
				address := entry.PrimaryDisplayAddress()
				list = append(list, unprofiledDevice{
					Address: int(address), Addresses: inventoryAddresses(address, entry.Addresses),
					Manufacturer: entry.Manufacturer, DeviceID: entry.DeviceID,
					SoftwareVersion: entry.SoftwareVersion, HardwareVersion: entry.HardwareVersion,
				})
			}
			return true
		})
	}
	slices.SortFunc(list, func(a, b unprofiledDevice) int { return cmp.Compare(a.Address, b.Address) })
	return json.Marshal(struct {
		Devices []unprofiledDevice `json:"devices"`
	}{list})
}
