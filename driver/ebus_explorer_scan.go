package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
)

// The register scan of the Portal Explorer: B524 group discovery, instance discovery and register reads,
// or a B509 address range. One instance runs one scan at a time and keeps its state and results until the
// next scan starts. Every exchange is one of the Factory's explorer reads, so the scan has no other access
// to the bus and every read ends with the instance's source admission and running generation.

const (
	explorerScanIdle              = "idle"
	explorerScanGroupDiscovery    = "group_discovery"
	explorerScanInstanceDiscovery = "instance_discovery"
	explorerScanRegisters         = "register_scan"
	explorerScanDone              = "done"
	explorerScanCancelled         = "cancelled"
	explorerScanError             = "error"

	explorerKindB524 = "b524"
	explorerKindB509 = "b509"

	explorerReadTimeout  = 5 * time.Second
	explorerMaxAttempts  = 3
	explorerRetryBackoff = 75 * time.Millisecond
)

// The events of the progress stream.
const (
	explorerEventState = "state" // the retained scan, sent to a subscriber when it joins
	explorerEventStart = "start"
	explorerEventStep  = "step"
	explorerEventEnd   = "end"
)

// errExplorerScanInterrupted ends a scan that was cancelled or whose instance stops.
var errExplorerScanInterrupted = errors.New("scan interrupted")

var errExplorerScanRunning = errors.New("scan already running")

// explorerScanRequest holds the arguments of a new scan. A zero value selects the default.
type explorerScanRequest struct {
	Kind        string
	Target      byte
	Source      byte
	Opcode      byte
	GroupMin    byte
	GroupMax    byte
	InstanceMax byte
	RegisterMax uint16
	B509AddrMin uint16
	B509AddrMax uint16
}

type explorerGroupResult struct {
	Group     byte    `json:"group"`
	GroupHex  string  `json:"group_hex"`
	Exists    bool    `json:"exists"`
	Instanced bool    `json:"instanced"`
	Value     float32 `json:"value"`
}

type explorerRegisterResult struct {
	Group        byte    `json:"group"`
	Instance     byte    `json:"instance"`
	Addr         uint16  `json:"addr"`
	AddrHex      string  `json:"addr_hex"`
	RawHex       string  `json:"raw_hex"`
	RawLen       int     `json:"raw_len"`
	DefaultFloat float64 `json:"default_float"`
	Error        string  `json:"error,omitempty"`
}

type explorerProgress struct {
	CurrentGroup    byte   `json:"current_group"`
	CurrentInstance byte   `json:"current_instance"`
	CurrentAddr     uint16 `json:"current_addr"`
	Percent         int    `json:"percent"`
	Description     string `json:"description"`
}

type explorerScanState struct {
	Phase          string                   `json:"phase"`
	Kind           string                   `json:"kind"`
	Target         byte                     `json:"target"`
	Source         byte                     `json:"source"`
	Opcode         byte                     `json:"opcode"`
	StartedUTC     string                   `json:"started_utc"`
	FinishedUTC    string                   `json:"finished_utc,omitempty"`
	Error          string                   `json:"error,omitempty"`
	Groups         []explorerGroupResult    `json:"groups,omitempty"`
	Results        []explorerRegisterResult `json:"results,omitempty"`
	Progress       explorerProgress         `json:"progress"`
	TotalReads     int                      `json:"total_reads"`
	CompletedReads int                      `json:"completed_reads"`
}

// explorerScanEvent is the scan at one point of its progress. A step carries no lists: it carries the one
// group or register result that the step added, if it added one. Every other event carries the lists.
type explorerScanEvent struct {
	Event string `json:"event"`
	explorerScanState
	Group  *explorerGroupResult    `json:"group_result,omitempty"`
	Result *explorerRegisterResult `json:"register_result,omitempty"`
}

type explorerScan struct {
	state     explorerScanState
	cancel    context.CancelFunc
	cancelled bool // explorer_scan_cancel accepted the cancellation
	done      chan struct{}
}

// explorerWatcher queues the events of one subscriber in their order. The scan never waits for it.
type explorerWatcher struct {
	events [][]byte
	ready  chan struct{}
}

// explorerScans is the scan store of one instance. Its factory holds that instance alone, so a scan never
// reaches a replacement under the same key.
type explorerScans struct {
	factory  *Factory
	key      string
	stopping <-chan struct{} // closes when the instance begins stopping
	run      context.Context // ends with the run of the instance

	mu       sync.Mutex
	current  *explorerScan
	watchers map[*explorerWatcher]struct{}
}

// admittedSource returns the admitted source of the instance. A nonzero requested source must equal it.
func (s *explorerScans) admittedSource(ctx context.Context, requested byte) (byte, error) {
	acquired, _, cancel, err := s.factory.explorerAcquisition(s.key, ctx)
	if err != nil {
		return 0, err
	}
	defer cancel()
	source := acquired.Source()
	if requested != 0 && requested != source {
		return 0, fmt.Errorf("%w: requested source 0x%02X is not admitted", ErrExplorerSourceUnavailable, requested)
	}
	return source, nil
}

func (s *explorerScans) activeLocked() bool {
	if s.current == nil {
		return false
	}
	switch s.current.state.Phase {
	case explorerScanGroupDiscovery, explorerScanInstanceDiscovery, explorerScanRegisters:
		return true
	}
	return false
}

func (s *explorerScans) active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeLocked()
}

// stopped reports whether the scan of ctx has to end without another read.
func (s *explorerScans) stopped(ctx context.Context) bool {
	select {
	case <-s.stopping:
		return true
	default:
		return ctx.Err() != nil
	}
}

// start begins a scan in the background. It refuses a second scan, a source that is not admitted and an
// opcode that is not a read profile; nothing is sent then.
func (s *explorerScans) start(ctx context.Context, request explorerScanRequest) error {
	if s.active() {
		return errExplorerScanRunning
	}
	source, err := s.admittedSource(ctx, request.Source)
	if err != nil {
		return err
	}
	state := explorerScanState{
		Phase: explorerScanGroupDiscovery, Kind: request.Kind, Target: request.Target, Source: source,
		Opcode: request.Opcode,
	}
	run := s.runB524
	if request.Kind == explorerKindB509 {
		if state.Opcode == 0 {
			state.Opcode = owner.ExplorerB509OpcodeRead
		}
		if state.Opcode != owner.ExplorerB509OpcodeRead && state.Opcode != owner.ExplorerB509OpcodePassive {
			return fmt.Errorf("%w: b509 opcode 0x%02X", ErrExplorerReadProfile, state.Opcode)
		}
		state.Phase, run = explorerScanRegisters, s.runB509
		state.TotalReads = explorerDefault(int(request.B509AddrMax), 0xFF) - int(request.B509AddrMin) + 1
	} else {
		if state.Opcode == 0 {
			state.Opcode = owner.ExplorerB524OpcodeLocal
		}
		if state.Opcode != owner.ExplorerB524OpcodeLocal && state.Opcode != owner.ExplorerB524OpcodeRemote {
			return fmt.Errorf("%w: b524 opcode 0x%02X", ErrExplorerReadProfile, state.Opcode)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeLocked() {
		return errExplorerScanRunning
	}
	// Read under the lock: wait, which Stop calls after this signal closed, sees every scan that started.
	if s.stopped(s.run) {
		return fmt.Errorf("%w: instance is stopping", ErrExplorerSourceUnavailable)
	}
	scanCtx, cancel := context.WithCancel(context.Background())
	state.StartedUTC = time.Now().UTC().Format(time.RFC3339)
	scan := &explorerScan{state: state, cancel: cancel, done: make(chan struct{})}
	s.current = scan
	s.publishLocked(explorerEventStart, nil, nil)
	go func() {
		select {
		case <-s.stopping:
		case <-s.run.Done():
		case <-scan.done:
		}
		cancel()
	}()
	go func() { s.finish(scan, run(scanCtx, scan, request)) }()
	return nil
}

func (s *explorerScans) finish(scan *explorerScan, end error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case scan.cancelled || errors.Is(end, errExplorerScanInterrupted):
		scan.state.Phase = explorerScanCancelled
	case end != nil:
		scan.state.Phase, scan.state.Error = explorerScanError, ErrExplorerSourceUnavailable.Error()
	default:
		scan.state.Phase = explorerScanDone
	}
	scan.state.FinishedUTC = time.Now().UTC().Format(time.RFC3339)
	s.publishLocked(explorerEventEnd, nil, nil)
	close(scan.done)
}

// wait returns once the current scan has ended. The instance's stop calls it.
func (s *explorerScans) wait() {
	if s == nil {
		return
	}
	s.mu.Lock()
	scan := s.current
	s.mu.Unlock()
	if scan != nil {
		<-scan.done
	}
}

// cancelScan cancels the running scan. No read begins after it returned.
func (s *explorerScans) cancelScan() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.activeLocked() {
		return false
	}
	s.current.cancelled = true
	s.current.cancel()
	return true
}

func (s *explorerScans) snapshotLocked() explorerScanState {
	if s.current == nil {
		return explorerScanState{Phase: explorerScanIdle}
	}
	state := s.current.state
	state.Groups, state.Results = slices.Clone(state.Groups), slices.Clone(state.Results)
	return state
}

func (s *explorerScans) status() explorerScanState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

// results returns one page of the register results.
func (s *explorerScans) results(offset, limit int) []explorerRegisterResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return nil
	}
	results := s.current.state.Results
	offset = max(offset, 0)
	if offset >= len(results) {
		return nil
	}
	length := len(results) - offset
	if limit > 0 && limit < length {
		length = limit
	}
	return slices.Clone(results[offset : offset+length])
}

func (s *explorerScans) encodeLocked(kind string, group *explorerGroupResult, result *explorerRegisterResult) []byte {
	event := explorerScanEvent{Event: kind, explorerScanState: explorerScanState{Phase: explorerScanIdle}, Group: group, Result: result}
	if s.current != nil {
		event.explorerScanState = s.current.state
	}
	if kind == explorerEventStep {
		event.Groups, event.Results = nil, nil
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		log.Printf("ebus explorer scan: encode %s event: %v", kind, err)
		return nil
	}
	return encoded
}

func (s *explorerScans) publishLocked(kind string, group *explorerGroupResult, result *explorerRegisterResult) {
	if len(s.watchers) == 0 {
		return
	}
	encoded := s.encodeLocked(kind, group, result)
	for watcher := range s.watchers {
		watcher.queue(encoded)
	}
}

func (w *explorerWatcher) queue(event []byte) {
	if event == nil {
		return
	}
	w.events = append(w.events, event)
	select {
	case w.ready <- struct{}{}:
	default:
	}
}

// watch subscribes to the progress. Its first event is the retained scan; no later step is missed.
func (s *explorerScans) watch() *explorerWatcher {
	s.mu.Lock()
	defer s.mu.Unlock()
	watcher := &explorerWatcher{ready: make(chan struct{}, 1)}
	watcher.queue(s.encodeLocked(explorerEventState, nil, nil))
	if s.watchers == nil {
		s.watchers = make(map[*explorerWatcher]struct{})
	}
	s.watchers[watcher] = struct{}{}
	return watcher
}

func (s *explorerScans) unwatch(watcher *explorerWatcher) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watchers, watcher)
}

func (s *explorerScans) take(watcher *explorerWatcher) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	events := watcher.events
	watcher.events = nil
	return events
}

// step changes the running scan and reports the change.
func (s *explorerScans) step(scan *explorerScan, change func(*explorerScanState)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&scan.state)
	s.publishLocked(explorerEventStep, nil, nil)
}

func (s *explorerScans) addGroup(scan *explorerScan, group explorerGroupResult, progress explorerProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scan.state.Groups = append(scan.state.Groups, group)
	scan.state.Progress = progress
	s.publishLocked(explorerEventStep, &group, nil)
}

// addResult counts one register read and keeps its result.
func (s *explorerScans) addResult(scan *explorerScan, result explorerRegisterResult, total int, progress explorerProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scan.state.Results = append(scan.state.Results, result)
	scan.state.CompletedReads++
	progress.Percent = (scan.state.CompletedReads * 100) / max(total, 1)
	scan.state.Progress = progress
	s.publishLocked(explorerEventStep, nil, &result)
}
