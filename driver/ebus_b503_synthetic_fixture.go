//go:build monitor_session_fixture && !release

package driver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner/b503session"
	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
	semreg "github.com/Project-Helianthus/helianthus-semreg/semreg/v1"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// NewB503SyntheticFixture starts a fresh, settled instance on a synthetic wire.
// The wire answers B503 monitor actions and the capability probe. The second
// result drains the request records. The test owns the instance's lifetime.
func (*Factory) NewB503SyntheticFixture(t testing.TB, key string) (*Factory, func() []string) {
	t.Helper()
	ctx := context.Background()
	factory := NewFactoryWithTransport(func(context.Context, owner.Config) (owner.Substrate, error) {
		wire := &b503SyntheticWire{}
		bus := protocol.NewBus(wire, protocol.BusConfig{}, 0)
		busCtx, cancel := context.WithCancel(ctx)
		bus.Run(busCtx)
		t.Cleanup(func() {
			cancel()
			<-bus.Done()
		})
		return owner.Substrate{Bus: bus, Transport: wire, Registry: registry.NewDeviceRegistry(nil)}, nil
	})
	plans, err := factory.Plan(semdriver.Config{
		Instance: key, Enabled: true, Transport: []byte(`{"scan_source":49}`),
	})
	if err != nil || len(plans) != 1 {
		t.Fatalf("plan B503 fixture: %v, %v", plans, err)
	}
	constructed, err := factory.Construct(ctx, plans[0])
	if err != nil {
		t.Fatalf("construct B503 fixture: %v", err)
	}
	built := constructed.(*instance)
	built.HoldPolling()
	if err := factory.AwaitAdmission(built.key); err != nil {
		t.Fatalf("prepare B503 fixture admission: %v", err)
	}
	session := newB503SyntheticSession(built.key)
	if err := built.Start(ctx, session); err != nil {
		t.Fatalf("start B503 fixture: %v", err)
	}
	t.Cleanup(func() {
		if report := built.Stop(ctx); !report.Confirmed || report.Err != nil {
			t.Errorf("stop B503 fixture: %+v", report)
		}
	})
	if !session.registered {
		t.Fatal("B503 fixture did not register the instance view")
	}
	b503session.ReleaseRestartFenceForTest(built.acquired.History())
	if err := factory.Admit(built.key, 0x10, 0x19); err != nil {
		t.Fatalf("admit B503 fixture: %v", err)
	}
	return factory, built.substrate.Transport.(*b503SyntheticWire).drain
}

type b503SyntheticSession struct {
	root       semdriver.NodeRef
	instance   semdriver.InstanceKey
	readers    map[semdriver.MemberKey]semdriver.NativeReader
	registered bool
}

func newB503SyntheticSession(key semdriver.InstanceKey) *b503SyntheticSession {
	return &b503SyntheticSession{
		root:     semdriver.NodeRef{Bridge: "test-bridge", ID: semreg.ResourceID("test-root-" + string(key))},
		instance: key,
		readers:  make(map[semdriver.MemberKey]semdriver.NativeReader),
	}
}

func (s *b503SyntheticSession) Native() semdriver.NativeRegistry     { return s }
func (*b503SyntheticSession) SemanticInput() semdriver.SemanticInput { return nil }
func (*b503SyntheticSession) ScopedOperations() semdriver.ScopedOperations {
	return nil
}
func (*b503SyntheticSession) Calendar() semdriver.Calendar   { return nil }
func (*b503SyntheticSession) Publisher() semdriver.Publisher { return nil }
func (*b503SyntheticSession) Prepare(func(*semreg.PublicationBatch)) (semreg.PublicationBatch, error) {
	return semreg.PublicationBatch{}, errors.ErrUnsupported
}
func (*b503SyntheticSession) RegisterExecutor(semdriver.SettingRoute, semdriver.Executor) (func(), error) {
	return nil, errors.ErrUnsupported
}

func (s *b503SyntheticSession) Root() semdriver.NodeRef { return s.root }
func (*b503SyntheticSession) Node(semdriver.NodeSpec) (semdriver.NodeRef, error) {
	return semdriver.NodeRef{}, errors.ErrUnsupported
}
func (*b503SyntheticSession) Method(_ semdriver.NodeRef, spec semdriver.MethodSpec, _ semdriver.NativeMethod) error {
	return spec.Validate()
}

func (s *b503SyntheticSession) ReadMember(node semdriver.NodeRef, spec semdriver.MemberSpec, read semdriver.NativeReader) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	key := semdriver.MemberKey{Namespace: semdriver.NamespaceID(spec.Scope), Instance: s.instance, Node: semdriver.NodeID(node.ID), Local: spec.Local}
	s.readers[key] = read
	return nil
}

func (s *b503SyntheticSession) View(view semdriver.ViewSpec) error {
	for _, record := range view.Records {
		for _, field := range record.Fields {
			if s.readers[field.Member] == nil {
				return fmt.Errorf("unregistered B503 fixture view member %+v", field.Member)
			}
		}
	}
	s.registered = view.Root != "" && len(view.Records) > 0
	return nil
}

type b503SyntheticWire struct {
	pending []byte
	command []byte
	escaped bool
	replied bool
	mu      sync.Mutex
	frames  []string
}

func (w *b503SyntheticWire) StartArbitration(byte) error {
	w.pending, w.command = w.pending[:0], w.command[:0]
	w.escaped, w.replied = false, false
	return nil
}

func (*b503SyntheticWire) ArbitrationSendsSource() bool { return false }
func (*b503SyntheticWire) Close() error                 { return nil }

func (w *b503SyntheticWire) ReadByte() (byte, error) {
	if len(w.pending) == 0 {
		return 0, buserrors.ErrTimeout
	}
	b := w.pending[0]
	w.pending = w.pending[1:]
	return b, nil
}

func (w *b503SyntheticWire) Write(symbols []byte) (int, error) {
	for _, b := range symbols {
		w.pending = append(w.pending, b)
		if w.replied {
			continue
		}
		if w.escaped {
			w.escaped = false
			b += protocol.SymbolEscape
		} else if b == protocol.SymbolEscape {
			w.escaped = true
			continue
		}
		w.command = append(w.command, b)
		if len(w.command) >= 6 && len(w.command) == 6+int(w.command[4]) {
			w.replied = true
			w.respond(w.command)
		}
	}
	return len(symbols), nil
}

func (w *b503SyntheticWire) respond(command []byte) {
	payload := command[5 : len(command)-1]
	w.mu.Lock()
	w.frames = append(w.frames, fmt.Sprintf("%02x>%02x %02x%02x:%x", command[0], command[1], command[2], command[3], payload))
	w.mu.Unlock()
	if command[2] != 0xb5 || command[3] != 0x03 || len(payload) != 2 || payload[0] != 0 {
		w.pending = append(w.pending, protocol.SymbolNack)
		return
	}
	var response []byte
	switch payload[1] {
	case 1:
		response = []byte{10, 0xff, 0xff, 1, 0, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	case 3:
		response = []byte{2, 0xab, 0x01}
	default:
		w.pending = append(w.pending, protocol.SymbolNack)
		return
	}
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, b := range append(response, protocol.CRC(response)) {
		if b == protocol.SymbolEscape || b == protocol.SymbolSyn {
			w.pending = append(w.pending, protocol.SymbolEscape, b-protocol.SymbolEscape)
		} else {
			w.pending = append(w.pending, b)
		}
	}
}

func (w *b503SyntheticWire) drain() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	frames := w.frames
	w.frames = nil
	return frames
}
