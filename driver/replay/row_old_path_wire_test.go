package replay

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	buserrors "github.com/Project-Helianthus/helianthus-ebusgo/errors"
	"github.com/Project-Helianthus/helianthus-ebusgo/protocol"
)

type rowExchange struct {
	Source, Target, Primary, Secondary byte
	Request                            string  `json:"request_hex"`
	Reply                              *string `json:"reply_hex"`
	SendError                          string  `json:"send_error"`
}

type requestKey struct {
	source, target, primary, secondary byte
	data                               string
}

func (e rowExchange) key() requestKey {
	return requestKey{e.Source, e.Target, e.Primary, e.Secondary, e.Request}
}

func (k requestKey) result() string {
	return fmt.Sprintf("%02x%02x%02x%02x%s", k.source, k.target, k.primary, k.secondary, k.data)
}

func sessionBus(t *testing.T, frozen frozenSession) *replayWire {
	t.Helper()
	wire := &replayWire{replies: make(map[requestKey][]byte), seen: make(map[requestKey]int)}
	for _, frame := range frozen.Sends {
		if frame.Reply != nil {
			frame.Request = frame.Data
			wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
		}
	}
	for _, frame := range frozen.Acquisitions {
		if frame.Reply == nil || strings.HasPrefix(frame.Step, "write_") {
			continue
		}
		frame.Request = frame.Data
		wire.replies[frame.key()] = hexBytes(t, *frame.Reply)
	}
	return wire
}

type scriptReply struct {
	data []byte
	err  error
}

func scriptReplies(t *testing.T, key requestKey, attempts []rowExchange) []scriptReply {
	t.Helper()
	var replies []scriptReply
	for _, attempt := range attempts {
		if got := attempt.key(); got != key {
			t.Fatalf("recorded request changed within case: %v != %v", got, key)
		}
		var reply scriptReply
		if attempt.SendError != "" {
			reply.err = errors.New(attempt.SendError)
		}
		if attempt.Reply != nil {
			reply.data = hexBytes(t, *attempt.Reply)
		}
		replies = append(replies, reply)
	}
	return replies
}

func hexBytes(t *testing.T, data string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(data)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

type replayWire struct {
	mu                sync.Mutex
	pending, frame    []byte
	escaped, complete bool
	replies           map[requestKey][]byte
	respond           map[requestKey][]scriptReply
	readError         error
	seen              map[requestKey]int
	written           []requestKey
}

func (w *replayWire) ReadByte() (byte, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.pending) == 0 {
		if w.readError != nil {
			err := w.readError
			w.readError = nil
			return 0, err
		}
		return 0, buserrors.ErrTimeout
	}
	b := w.pending[0]
	w.pending = w.pending[1:]
	return b, nil
}

func (w *replayWire) Write(payload []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, symbol := range payload {
		w.pending = append(w.pending, symbol)
		w.feed(symbol)
	}
	return len(payload), nil
}

func (w *replayWire) StartArbitration(byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.frame, w.escaped, w.complete = w.frame[:0], false, false
	return nil
}

func (*replayWire) ArbitrationSendsSource() bool { return false }
func (*replayWire) Close() error                 { return nil }

func (w *replayWire) writes() []requestKey {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]requestKey(nil), w.written...)
}

func (w *replayWire) count(key requestKey) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[key]
}

func (w *replayWire) feed(symbol byte) {
	if symbol == protocol.SymbolSyn {
		w.frame, w.escaped, w.complete = w.frame[:0], false, false
		return
	}
	if w.complete {
		return
	}
	if w.escaped {
		w.escaped = false
		if symbol == 0 {
			symbol = protocol.SymbolEscape
		} else {
			symbol = protocol.SymbolSyn
		}
	} else if symbol == protocol.SymbolEscape {
		w.escaped = true
		return
	}
	w.frame = append(w.frame, symbol)
	if len(w.frame) < 6 || len(w.frame) != 6+int(w.frame[4]) {
		return
	}
	w.complete = true
	frame := w.frame
	key := requestKey{frame[0], frame[1], frame[2], frame[3], hex.EncodeToString(frame[5 : len(frame)-1])}
	if key.secondary == 9 && strings.HasPrefix(key.data, "0e") ||
		key.secondary == 0x24 && strings.HasPrefix(key.data, "0201") ||
		key.secondary == 0x55 && strings.HasPrefix(key.data, "a6") {
		w.written = append(w.written, key)
	}
	reply := w.replies[key]
	attempt := w.seen[key]
	w.seen[key]++
	if script, scripted := w.respond[key]; scripted {
		reply = nil
		if attempt < len(script) {
			if script[attempt].err != nil {
				w.readError = script[attempt].err
				return
			}
			reply = script[attempt].data
		}
	}
	if reply == nil {
		w.pending = append(w.pending, protocol.SymbolSyn)
		return
	}
	segment := append([]byte{byte(len(reply))}, reply...)
	w.pending = append(w.pending, protocol.SymbolAck)
	for _, b := range append(segment, protocol.CRC(segment)) {
		switch b {
		case protocol.SymbolEscape:
			w.pending = append(w.pending, protocol.SymbolEscape, 0)
		case protocol.SymbolSyn:
			w.pending = append(w.pending, protocol.SymbolEscape, 1)
		default:
			w.pending = append(w.pending, b)
		}
	}
}
