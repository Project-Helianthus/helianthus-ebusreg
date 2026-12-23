package driver

import (
	"context"
	"fmt"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/owner"
	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// Explorer reads serve the Portal Explorer's existing B524 group descriptor, instance and
// register reads, B509 register reads and B509 identification chunks through the admitted
// driver instance. They replace a gateway-owned bus with one narrowly typed operation per read.
//
// Callable API. Every operation is a method of Factory and takes the instance key and the
// caller's context, then the requested source and the target address, then the read's own
// fields. All inputs are standard-library types. The result is a detached copy of the
// response data (non-nil and possibly empty for an empty response) or an error:
//
//	ExplorerB524GroupDescriptor(key, ctx, source, target, opcode, group)
//	ExplorerB524Instance(key, ctx, source, target, opcode, group, instance)
//	ExplorerB524Register(key, ctx, source, target, opcode, group, instance, addr)
//	ExplorerB509Register(key, ctx, source, target, opcode, addr)
//	ExplorerIdentificationChunk(key, ctx, source, target, chunk)
//
// The driver builds the request frame (frame type from the target, primary and secondary byte
// of the read, and its data bytes) and nothing else. Parsing of the response, retries with their
// backoff, per-attempt timeouts, scheduling, progress, formatting and HTTP responses stay with
// the caller. One call is one exchange: the driver never retries. Only read profiles are
// accepted: B524 opcodes 0x02 and 0x06, B509 opcodes 0x0D and 0x29 and identification chunks
// 0x24 to 0x27. Any other value fails with ErrExplorerReadProfile before anything is sent.
// There is no raw sender, no transport handle and no write.
//
// Lifecycle. Each call resolves its key to the factory's current instance and binds the attempt
// to that instance's running generation and current source admission. The attempt is refused
// before any send when the key is unknown, the instance is not running or not admitted, the
// admission was withdrawn or replaced, or the requested source is nonzero and differs from the
// admitted one. A zero source selects the admitted source. The admission is checked again after
// the exchange lock is taken and after the exchange: an admission that ended during the exchange
// discards the response and fails as unavailable. The exchange shares the instance's exchange
// lock, so reads of one instance never overlap its own polling or each other, and the
// instance's mutex is not held during the send. The attempt is also bound to the running generation
// that was resolved for the key: once that generation begins stopping, even while its admission is
// still live, a queued read sends nothing and an in-flight one discards its response, both as
// unavailable, and a key that is replaced later is never resolved again for the attempt. A caller that is already cancelled, or is
// cancelled during the exchange, receives its own context error and the admission is unaffected.
// Instances at other keys are independent.
//
// Source unavailability. Test errors.Is(err, ErrExplorerSourceUnavailable) or
// ExplorerSourceUnavailable(err). A true result means no admitted source served the attempt, which
// is the condition the Portal reports as unavailable and for which it must not fall back to a
// configured or earlier source address. Every other error, including a transport failure, a
// context error and ErrExplorerEmptyResponse (a completed exchange with no response frame), is
// an ordinary failure that the caller handles as it does today.
//
// Integration point for gateway issue 1888. Where the Portal constructs its Explorer with the
// gateway-owned bus and a source provider, construct it with the registered Factory and the
// instance key instead, forward each read to the matching operation with the Portal's own
// source, and map ExplorerSourceUnavailable to ErrExplorerSourceUnavailable of the Portal.
// Existing retained bus snapshots and the named method router are not part of this path.

// ErrExplorerSourceUnavailable means the instance has no admitted source for an explorer read.
// Test it with errors.Is or ExplorerSourceUnavailable. Every other error is an ordinary failure of
// the exchange or of the request.
var ErrExplorerSourceUnavailable = owner.ErrExplorerSourceUnavailable

// ErrExplorerEmptyResponse means the exchange completed without a response frame.
var ErrExplorerEmptyResponse = owner.ErrExplorerEmptyResponse

// ErrExplorerReadProfile means the opcode or chunk is not a supported read profile. Nothing was sent.
var ErrExplorerReadProfile = owner.ErrExplorerReadProfile

// ExplorerSourceUnavailable reports whether err is a source-admission failure of an explorer read.
func ExplorerSourceUnavailable(err error) bool {
	return owner.ExplorerSourceUnavailable(err)
}

// ExplorerB524GroupDescriptor sends one B524 group descriptor request to target and returns a copy of the response data.
// A zero source selects the admitted source; any other value must equal it.
func (f *Factory) ExplorerB524GroupDescriptor(key string, ctx context.Context, source, target, opcode, group byte) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerB524GroupDescriptor(dispatch, source, target, opcode, group)
}

// ExplorerB524Instance sends one B524 instance request to target and returns a copy of the response data.
// A zero source selects the admitted source; any other value must equal it.
func (f *Factory) ExplorerB524Instance(key string, ctx context.Context, source, target, opcode, group, instance byte) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerB524Instance(dispatch, source, target, opcode, group, instance)
}

// ExplorerB524Register sends one B524 register read to target and returns a copy of the response data.
// A zero source selects the admitted source; any other value must equal it.
func (f *Factory) ExplorerB524Register(key string, ctx context.Context, source, target, opcode, group, instance byte, addr uint16) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerB524Register(dispatch, source, target, opcode, group, instance, addr)
}

// ExplorerB509Register sends one B509 register read to target and returns a copy of the response data.
// A zero source selects the admitted source; any other value must equal it.
func (f *Factory) ExplorerB509Register(key string, ctx context.Context, source, target, opcode byte, addr uint16) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerB509Register(dispatch, source, target, opcode, addr)
}

// ExplorerIdentificationChunk sends one B509 identification chunk request to target and returns a copy of the response data.
// A zero source selects the admitted source; any other value must equal it.
func (f *Factory) ExplorerIdentificationChunk(key string, ctx context.Context, source, target, chunk byte) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerIdentificationChunk(dispatch, source, target, chunk)
}

// explorerIdentify sends one identification request (07 04) to target for the device record.
func (f *Factory) explorerIdentify(key string, ctx context.Context, source, target byte) ([]byte, error) {
	acquired, dispatch, cancel, err := f.explorerAcquisition(key, ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	return acquired.ExplorerIdentification(dispatch, source, target)
}

type explorerAdmitted struct {
	acquired *owner.Acquisition
	dispatch context.Context
	cancel   context.CancelFunc
	err      error
}

// explorerAcquisition binds the attempt to the instance's current admission and running generation.
// The lookup takes the instance mutex, which startup holds while it selects its source, so it gives
// up when the caller's context ends first and reports the caller's own error. When the lookup result
// and the caller's end are both ready the caller is read again synchronously and outranks either
// result; an abandoned or outranked lookup releases its binding.
func (f *Factory) explorerAcquisition(key string, ctx context.Context) (*owner.Acquisition, context.Context, context.CancelFunc, error) {
	lookup := func() explorerAdmitted {
		acquired, dispatch, cancel, err := f.explorerBinding(semdriver.InstanceKey(key), ctx)
		if err != nil {
			err = fmt.Errorf("%w: %w", owner.ErrExplorerSourceUnavailable, err)
		}
		return explorerAdmitted{acquired, dispatch, cancel, err}
	}
	var result explorerAdmitted
	if ctx == nil {
		result = lookup()
	} else {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		done := make(chan explorerAdmitted, 1)
		go func() { done <- lookup() }()
		select {
		case result = <-done:
			if err := ctx.Err(); err != nil {
				if result.cancel != nil {
					result.cancel()
				}
				return nil, nil, nil, err
			}
		case <-ctx.Done():
			go func() {
				if abandoned := <-done; abandoned.cancel != nil {
					abandoned.cancel()
				}
			}()
			return nil, nil, nil, ctx.Err()
		}
	}
	if result.err != nil {
		return nil, nil, nil, result.err
	}
	return result.acquired, result.dispatch, result.cancel, nil
}

// explorerBinding binds the attempt to the exact instance and running generation resolved for the
// key, together with that instance's current admission. The instance is not resolved again later,
// so a key that is replaced afterwards never turns the attempt into one on the new generation. The
// generation's stopping signal travels with the dispatch and is read synchronously by the exchange.
func (f *Factory) explorerBinding(key semdriver.InstanceKey, ctx context.Context) (*owner.Acquisition, context.Context, context.CancelFunc, error) {
	built, err := f.admissionInstance(key)
	if err != nil {
		return nil, nil, nil, err
	}
	built.mu.Lock()
	defer built.mu.Unlock()
	if built.cancel == nil {
		return nil, nil, nil, fmt.Errorf("instance %q is not running", key)
	}
	f.mu.Lock()
	run, current := built.run, f.instances[key] == built
	f.mu.Unlock()
	if !current {
		return nil, nil, nil, fmt.Errorf("instance %q was replaced", key)
	}
	var stopping <-chan struct{}
	if run != nil {
		stopping = run.stopping
		select {
		case <-stopping:
			return nil, nil, nil, fmt.Errorf("instance %q is stopping", key)
		default:
		}
	}
	dispatch, cancel := built.acquired.AdmissionContext(ctx)
	if dispatch == nil {
		return nil, nil, nil, fmt.Errorf("instance %q is not running", key)
	}
	return built.acquired, owner.ExplorerBindStopping(dispatch, stopping), cancel, nil
}
