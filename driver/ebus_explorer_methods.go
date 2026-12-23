package driver

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// The Explorer methods of the instance root node take the arguments of the Portal Explorer's routes and
// return their documents. A refused operation returns {"error":{"code","message"}} and sends nothing more.
// A read that the bus or the device failed is a result with its error text.

const explorerProgressStream = "explorer_scan_progress"

// The codes of a refused Explorer operation.
const (
	explorerCodeArgument = "INVALID_ARGUMENT"
	explorerCodeSource   = "SOURCE_UNAVAILABLE"
	explorerCodeRunning  = "SCAN_RUNNING"
	explorerCodeProfile  = "READ_PROFILE"
)

// registerInstanceExplorer declares the Explorer methods and, on a host with the streaming port, the scan
// progress stream. The scan store belongs to the instance: its stop waits for a running scan.
func registerInstanceExplorer(runCtx context.Context, registry semdriver.NativeRegistry, built *instance) error {
	scans := &explorerScans{
		factory: &Factory{instances: map[semdriver.InstanceKey]*instance{built.key: built}},
		key:     string(built.key), stopping: built.stopSignal(), run: runCtx,
	}
	built.explorer = scans
	for _, method := range scans.methods() {
		spec := semdriver.MethodSpec{
			Local: method.local, Schema: semdriver.SchemaRef("ebusreg." + string(method.local)), Scope: semdriver.ScopeID(Kind),
		}
		if err := registry.Method(registry.Root(), spec, method.invoke); err != nil {
			return fmt.Errorf("register %s: %w", method.local, err)
		}
	}
	streams, ok := registry.(semdriver.StreamingNativeRegistry)
	if !ok {
		return nil
	}
	spec := semdriver.MethodSpec{
		Local: explorerProgressStream, Schema: "ebusreg." + explorerProgressStream, Scope: semdriver.ScopeID(Kind),
	}
	if err := streams.Stream(streams.Root(), spec, scans.stream); err != nil {
		return fmt.Errorf("register %s: %w", explorerProgressStream, err)
	}
	return nil
}

func (s *explorerScans) methods() []instanceMethod {
	return []instanceMethod{
		{"explorer_scan_start", s.scanStart},
		{"explorer_scan_status", s.scanStatus},
		{"explorer_scan_results", s.scanResults},
		{"explorer_scan_cancel", s.scanCancel},
		{"explorer_read", s.read},
		{"explorer_identification", s.identification},
		{"record_device", s.recordDevice},
		{"devices_without_profile", s.devicesWithoutProfile},
	}
}

// stream emits the retained scan and then each start, step and end of a scan. It stays open for later
// scans. When the instance stops it delivers the end of the running scan and returns.
func (s *explorerScans) stream(ctx context.Context, input []byte, emit func([]byte)) error {
	if err := decodeMethodArguments(input, &struct{}{}); err != nil {
		return err
	}
	watcher := s.watch()
	defer s.unwatch(watcher)
	flush := func() {
		for _, event := range s.take(watcher) {
			emit(event)
		}
	}
	for {
		flush()
		select {
		case <-ctx.Done():
			return nil
		case <-watcher.ready:
			continue
		case <-s.stopping:
		case <-s.run.Done():
		}
		s.wait()
		flush()
		return nil
	}
}

func explorerRefusal(code, message string) ([]byte, error) {
	return json.Marshal(standardFailureReply{standardFailure{code, message}})
}

func explorerFailure(err error) ([]byte, error) {
	switch {
	case ExplorerSourceUnavailable(err):
		return explorerRefusal(explorerCodeSource, err.Error())
	case errors.Is(err, errExplorerScanRunning):
		return explorerRefusal(explorerCodeRunning, err.Error())
	case errors.Is(err, ErrExplorerReadProfile):
		return explorerRefusal(explorerCodeProfile, err.Error())
	}
	return nil, err
}

// explorerNumbers narrows integer arguments to the width of their field. An absent argument is zero.
type explorerNumbers struct{ err error }

func (n *explorerNumbers) narrow(name string, value *integerArgument, limit int) int {
	if value == nil {
		return 0
	}
	if number := int(*value); number >= 0 && number <= limit {
		return number
	}
	if n.err == nil {
		n.err = fmt.Errorf("%s must be 0-%d, got %d", name, limit, int(*value))
	}
	return 0
}

func (n *explorerNumbers) byteOf(name string, value *integerArgument) byte {
	return byte(n.narrow(name, value, math.MaxUint8))
}

func (n *explorerNumbers) wordOf(name string, value *integerArgument) uint16 {
	return uint16(n.narrow(name, value, math.MaxUint16))
}

type explorerScanArguments struct {
	Kind        textArgument     `json:"kind"`
	Target      *integerArgument `json:"target"`
	Source      *integerArgument `json:"source"`
	Opcode      *integerArgument `json:"opcode"`
	GroupMin    *integerArgument `json:"group_min"`
	GroupMax    *integerArgument `json:"group_max"`
	InstanceMax *integerArgument `json:"instance_max"`
	RegisterMax *integerArgument `json:"register_max"`
	B509AddrMin *integerArgument `json:"b509_addr_min"`
	B509AddrMax *integerArgument `json:"b509_addr_max"`
}

type explorerStatusReply struct {
	Status string `json:"status"`
}

func (s *explorerScans) scanStart(ctx context.Context, data []byte) ([]byte, error) {
	var args explorerScanArguments
	if err := decodeMethodArguments(data, &args, "target"); err != nil {
		return nil, err
	}
	var numbers explorerNumbers
	request := explorerScanRequest{
		Kind:   string(args.Kind),
		Target: numbers.byteOf("target", args.Target), Source: numbers.byteOf("source", args.Source),
		Opcode:   numbers.byteOf("opcode", args.Opcode),
		GroupMin: numbers.byteOf("group_min", args.GroupMin), GroupMax: numbers.byteOf("group_max", args.GroupMax),
		InstanceMax: numbers.byteOf("instance_max", args.InstanceMax),
		RegisterMax: numbers.wordOf("register_max", args.RegisterMax),
		B509AddrMin: numbers.wordOf("b509_addr_min", args.B509AddrMin),
		B509AddrMax: numbers.wordOf("b509_addr_max", args.B509AddrMax),
	}
	switch {
	case numbers.err != nil:
		return explorerRefusal(explorerCodeArgument, numbers.err.Error())
	case request.Target == 0:
		return explorerRefusal(explorerCodeArgument, "target address required")
	}
	switch request.Kind {
	case "":
		request.Kind = explorerKindB524
	case explorerKindB524, explorerKindB509:
	default:
		return explorerRefusal(explorerCodeArgument, "unknown scan kind: "+request.Kind)
	}
	if err := s.start(ctx, request); err != nil {
		return explorerFailure(err)
	}
	return json.Marshal(explorerStatusReply{"started"})
}

func (s *explorerScans) scanStatus(_ context.Context, data []byte) ([]byte, error) {
	if err := decodeMethodArguments(data, &struct{}{}); err != nil {
		return nil, err
	}
	return json.Marshal(s.status())
}

func (s *explorerScans) scanCancel(_ context.Context, data []byte) ([]byte, error) {
	if err := decodeMethodArguments(data, &struct{}{}); err != nil {
		return nil, err
	}
	if s.cancelScan() {
		return json.Marshal(explorerStatusReply{"cancelled"})
	}
	return json.Marshal(explorerStatusReply{"no_active_scan"})
}

type explorerResultsReply struct {
	Offset  int                      `json:"offset"`
	Limit   int                      `json:"limit"`
	Count   int                      `json:"count"`
	Results []explorerRegisterResult `json:"results"`
}

func (s *explorerScans) scanResults(_ context.Context, data []byte) ([]byte, error) {
	var args struct {
		Offset integerArgument `json:"offset"`
		Limit  integerArgument `json:"limit"`
	}
	if err := decodeMethodArguments(data, &args); err != nil {
		return nil, err
	}
	offset, limit := int(args.Offset), int(args.Limit)
	if limit <= 0 {
		limit = 100
	}
	results := s.results(offset, limit)
	return json.Marshal(explorerResultsReply{offset, limit, len(results), results})
}

type explorerReadArguments struct {
	Kind     textArgument     `json:"kind"`
	Target   *integerArgument `json:"target"`
	Source   *integerArgument `json:"source"`
	Opcode   *integerArgument `json:"opcode"`
	Group    *integerArgument `json:"group"`
	Instance *integerArgument `json:"instance"`
	Addr     *integerArgument `json:"addr"`
}

// read serves one B524 or B509 register read with the scan's retries.
func (s *explorerScans) read(ctx context.Context, data []byte) ([]byte, error) {
	var args explorerReadArguments
	if err := decodeMethodArguments(data, &args, "target", "addr"); err != nil {
		return nil, err
	}
	kind := string(args.Kind)
	switch kind {
	case "":
		kind = explorerKindB524
	case explorerKindB524, explorerKindB509:
	default:
		return explorerRefusal(explorerCodeArgument, "unknown read kind: "+kind)
	}
	if kind == explorerKindB524 && args.Group == nil {
		return nil, errors.New(`argument "group" is required`)
	}
	var numbers explorerNumbers
	target, requested := numbers.byteOf("target", args.Target), numbers.byteOf("source", args.Source)
	opcode, addr := numbers.byteOf("opcode", args.Opcode), numbers.wordOf("addr", args.Addr)
	group, instance := numbers.byteOf("group", args.Group), numbers.byteOf("instance", args.Instance)
	if numbers.err != nil {
		return explorerRefusal(explorerCodeArgument, numbers.err.Error())
	}
	source, err := s.admittedSource(ctx, requested)
	if err != nil {
		return explorerFailure(err)
	}
	read := func(attempt context.Context) ([]byte, error) {
		return s.factory.ExplorerB524Register(s.key, attempt, source, target, opcode, group, instance, addr)
	}
	if kind == explorerKindB509 {
		if opcode == 0 {
			opcode = owner.ExplorerB509OpcodeRead
		}
		read = func(attempt context.Context) ([]byte, error) {
			return s.factory.ExplorerB509Register(s.key, attempt, source, target, opcode, addr)
		}
	} else if opcode == 0 {
		opcode = owner.ExplorerB524OpcodeLocal
	}
	reply, failed := retryExplorerRead(ctx, read)
	if ExplorerSourceUnavailable(failed) || errors.Is(failed, ErrExplorerReadProfile) {
		return explorerFailure(failed)
	}
	if kind == explorerKindB509 {
		return json.Marshal(explorerB509Result(addr, reply, failed))
	}
	return json.Marshal(explorerB524Result(group, instance, addr, reply, failed))
}

type explorerIdentificationReply struct {
	Target byte     `json:"target"`
	Source byte     `json:"source"`
	Chunks []string `json:"chunks"`
	Serial string   `json:"serial"`
	Error  string   `json:"error,omitempty"`
}

// identification reads the serial number of a device from its four identification chunks.
func (s *explorerScans) identification(ctx context.Context, data []byte) ([]byte, error) {
	var args struct {
		Target *integerArgument `json:"target"`
		Source *integerArgument `json:"source"`
	}
	if err := decodeMethodArguments(data, &args, "target"); err != nil {
		return nil, err
	}
	var numbers explorerNumbers
	target, requested := numbers.byteOf("target", args.Target), numbers.byteOf("source", args.Source)
	if numbers.err != nil {
		return explorerRefusal(explorerCodeArgument, numbers.err.Error())
	}
	source, err := s.admittedSource(ctx, requested)
	if err != nil {
		return explorerFailure(err)
	}
	reply := explorerIdentificationReply{Target: target, Source: source, Chunks: []string{}}
	var chunks [][]byte
	var failures []string
	for chunk := owner.ExplorerIdentificationChunkFirst; chunk <= owner.ExplorerIdentificationChunkLast; chunk++ {
		value, err := retryExplorerRead(ctx, func(attempt context.Context) ([]byte, error) {
			return s.factory.ExplorerIdentificationChunk(s.key, attempt, source, target, chunk)
		})
		if ExplorerSourceUnavailable(err) {
			return explorerFailure(err)
		}
		switch {
		case err != nil:
			failures = append(failures, fmt.Sprintf("chunk 0x%02x: %v", chunk, err))
			value = nil
		case len(value) == 0:
			failures = append(failures, fmt.Sprintf("chunk 0x%02x: empty response", chunk))
			value = nil
		}
		reply.Chunks = append(reply.Chunks, hex.EncodeToString(value))
		chunks = append(chunks, value)
	}
	if serial := explorerStatusSerial(chunks); serial != "" {
		reply.Serial = serial
		return json.Marshal(reply)
	}
	reply.Serial, reply.Error = explorerPlainSerial(chunks), strings.Join(failures, "; ")
	return json.Marshal(reply)
}

// explorerStatusSerial reads chunks of nine bytes that each begin with a zero status byte. It returns ""
// for any other shape.
func explorerStatusSerial(chunks [][]byte) string {
	var serial []byte
	for _, chunk := range chunks {
		if len(chunk) != 9 || chunk[0] != 0x00 {
			return ""
		}
		serial = append(serial, chunk[1:]...)
	}
	return formatExplorerSerial(serial)
}

// explorerPlainSerial reads chunks that hold serial bytes only. A missing chunk counts as nine zero bytes.
func explorerPlainSerial(chunks [][]byte) string {
	var serial []byte
	for _, chunk := range chunks {
		if chunk == nil {
			chunk = make([]byte, 9)
		}
		serial = append(serial, chunk...)
	}
	return formatExplorerSerial(serial)
}

// formatExplorerSerial drops the leading and trailing zero, space and 0xFF bytes and groups a serial that
// begins with 26 digits and has at least 28 characters.
func formatExplorerSerial(data []byte) string {
	padding := func(value byte) bool { return value == 0x00 || value == 0x20 || value == 0xFF }
	for len(data) > 0 && padding(data[0]) {
		data = data[1:]
	}
	for len(data) > 0 && padding(data[len(data)-1]) {
		data = data[:len(data)-1]
	}
	raw := strings.TrimSpace(string(data))
	if len(raw) < 28 || strings.Trim(raw[:26], "0123456789") != "" {
		return raw
	}
	return fmt.Sprintf("%s-%s-%s-%s-%s-%s-%s",
		raw[0:2], raw[2:4], raw[4:6], raw[6:16], raw[16:20], raw[20:26], raw[26:28])
}
