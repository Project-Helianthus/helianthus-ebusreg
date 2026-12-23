package driver

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"
)

// The walk of a register scan over the bus and the decoding of its replies, in the order of the Portal
// Explorer: groups, then instances, then registers.

// retryExplorerRead reads with the attempts, timeout and backoff of the Portal Explorer. A refusal, for a
// source that is not admitted or a profile that is not a read, is not retried.
func retryExplorerRead(ctx context.Context, read func(context.Context) ([]byte, error)) ([]byte, error) {
	var lastErr error
	for attempt := range explorerMaxAttempts {
		attemptCtx, cancel := context.WithTimeout(ctx, explorerReadTimeout)
		data, err := read(attemptCtx)
		cancel()
		if err == nil {
			return data, nil
		}
		if ExplorerSourceUnavailable(err) || errors.Is(err, ErrExplorerReadProfile) {
			return nil, err
		}
		lastErr = err
		if attempt < explorerMaxAttempts-1 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(explorerRetryBackoff):
			}
		}
	}
	return nil, lastErr
}

// scanRead is one read of a scan. end is set when the scan has to end and the read has no result; failed
// is the failure of a read that the scan records and passes.
func (s *explorerScans) scanRead(ctx context.Context, read func(context.Context) ([]byte, error)) (data []byte, failed, end error) {
	if s.stopped(ctx) {
		return nil, nil, errExplorerScanInterrupted
	}
	data, err := retryExplorerRead(ctx, read)
	switch {
	case err != nil && s.stopped(ctx):
		return nil, nil, errExplorerScanInterrupted
	case ExplorerSourceUnavailable(err):
		return nil, nil, err
	}
	return data, err, nil
}

type explorerInstanceTarget struct{ group, instance byte }

func explorerDefault(value, fallback int) int {
	if value == 0 {
		return fallback
	}
	return value
}

// runB524 discovers the groups, then the instances of the instanced groups, then reads the registers.
func (s *explorerScans) runB524(ctx context.Context, scan *explorerScan, request explorerScanRequest) error {
	instanceMax := explorerDefault(int(request.InstanceMax), 0x0A)
	registerMax := explorerDefault(int(request.RegisterMax), 0x20)
	groups, err := s.scanGroups(ctx, scan, int(request.GroupMin), explorerDefault(int(request.GroupMax), 0x10))
	if err != nil {
		return err
	}
	targets, err := s.scanInstances(ctx, scan, groups, instanceMax)
	if err != nil {
		return err
	}
	return s.scanRegisterTargets(ctx, scan, targets, registerMax)
}

func (s *explorerScans) scanGroups(ctx context.Context, scan *explorerScan, first, last int) ([]explorerGroupResult, error) {
	target, source, opcode := scan.state.Target, scan.state.Source, scan.state.Opcode
	var groups []explorerGroupResult
	for number := first; number <= last; number++ {
		group := byte(number)
		data, failed, end := s.scanRead(ctx, func(attempt context.Context) ([]byte, error) {
			return s.factory.ExplorerB524GroupDescriptor(s.key, attempt, source, target, opcode, group)
		})
		if end != nil {
			return nil, end
		}
		result := explorerGroup(group, data, failed)
		groups = append(groups, result)
		s.addGroup(scan, result, explorerProgress{
			CurrentGroup: group, Percent: ((number - first + 1) * 100) / (last - first + 1),
			Description: fmt.Sprintf("Discovering group 0x%02x", group),
		})
	}
	return groups, nil
}

// explorerGroup reads a group descriptor reply. A failed or short reply, NaN and zero mean no group; the
// value one marks an instanced group.
func explorerGroup(group byte, data []byte, failed error) explorerGroupResult {
	result := explorerGroupResult{Group: group, GroupHex: fmt.Sprintf("%02x", group)}
	if failed != nil || len(data) < 4 {
		return result
	}
	payload := explorerPayload(data, group, 0x0000)
	if len(payload) < 4 {
		return result
	}
	value := explorerFloat(payload)
	if !math.IsNaN(float64(value)) && !math.IsInf(float64(value), 0) {
		result.Value = value
	}
	result.Exists = !math.IsNaN(float64(value)) && value != 0
	result.Instanced = result.Exists && value == 1
	return result
}

func (s *explorerScans) scanInstances(ctx context.Context, scan *explorerScan, groups []explorerGroupResult, instanceMax int) ([]explorerInstanceTarget, error) {
	target, source, opcode := scan.state.Target, scan.state.Source, scan.state.Opcode
	total := 0
	for _, group := range groups {
		if group.Exists && group.Instanced {
			total += instanceMax + 1
		}
	}
	s.step(scan, func(state *explorerScanState) {
		state.Phase, state.TotalReads = explorerScanInstanceDiscovery, total
	})
	var targets []explorerInstanceTarget
	for _, group := range groups {
		if !group.Exists {
			continue
		}
		if !group.Instanced {
			targets = append(targets, explorerInstanceTarget{group: group.Group})
			continue
		}
		for number := 0; number <= instanceMax; number++ {
			instance := byte(number)
			data, failed, end := s.scanRead(ctx, func(attempt context.Context) ([]byte, error) {
				return s.factory.ExplorerB524Instance(s.key, attempt, source, target, opcode, group.Group, instance)
			})
			if end != nil {
				return nil, end
			}
			s.step(scan, func(state *explorerScanState) {
				state.CompletedReads++
				state.Progress = explorerProgress{
					CurrentGroup: group.Group, CurrentInstance: instance,
					Percent:     (state.CompletedReads * 100) / max(total, 1),
					Description: fmt.Sprintf("Probing group 0x%02x instance 0x%02x", group.Group, instance),
				}
			})
			// A reply with data, other than the single zero byte, marks a present instance.
			if failed == nil && len(data) > 0 && (len(data) != 1 || data[0] != 0x00) {
				targets = append(targets, explorerInstanceTarget{group.Group, instance})
			}
		}
	}
	return targets, nil
}

func (s *explorerScans) scanRegisterTargets(ctx context.Context, scan *explorerScan, targets []explorerInstanceTarget, registerMax int) error {
	target, source, opcode := scan.state.Target, scan.state.Source, scan.state.Opcode
	total := len(targets) * (registerMax + 1)
	s.step(scan, func(state *explorerScanState) {
		state.Phase, state.TotalReads, state.CompletedReads = explorerScanRegisters, total, 0
	})
	for _, found := range targets {
		for number := 0; number <= registerMax; number++ {
			addr := uint16(number)
			data, failed, end := s.scanRead(ctx, func(attempt context.Context) ([]byte, error) {
				return s.factory.ExplorerB524Register(s.key, attempt, source, target, opcode, found.group, found.instance, addr)
			})
			if end != nil {
				return end
			}
			s.addResult(scan, explorerB524Result(found.group, found.instance, addr, data, failed), total, explorerProgress{
				CurrentGroup: found.group, CurrentInstance: found.instance, CurrentAddr: addr,
				Description: fmt.Sprintf("Reading GG=0x%02x II=0x%02x RR=0x%04x", found.group, found.instance, addr),
			})
		}
	}
	return nil
}

func (s *explorerScans) runB509(ctx context.Context, scan *explorerScan, request explorerScanRequest) error {
	target, source, opcode, total := scan.state.Target, scan.state.Source, scan.state.Opcode, scan.state.TotalReads
	for number := int(request.B509AddrMin); number <= explorerDefault(int(request.B509AddrMax), 0xFF); number++ {
		addr := uint16(number)
		data, failed, end := s.scanRead(ctx, func(attempt context.Context) ([]byte, error) {
			return s.factory.ExplorerB509Register(s.key, attempt, source, target, opcode, addr)
		})
		if end != nil {
			return end
		}
		s.addResult(scan, explorerB509Result(addr, data, failed), total, explorerProgress{
			CurrentAddr: addr, Description: fmt.Sprintf("Reading B509 addr 0x%04x", addr),
		})
	}
	return nil
}

func explorerB524Result(group, instance byte, addr uint16, data []byte, failed error) explorerRegisterResult {
	result := explorerRegisterResult{Group: group, Instance: instance, Addr: addr, AddrHex: fmt.Sprintf("%04x", addr)}
	if failed != nil {
		result.Error = failed.Error()
		return result
	}
	result.setValue(explorerPayload(data, group, addr))
	return result
}

func explorerB509Result(addr uint16, data []byte, failed error) explorerRegisterResult {
	result := explorerRegisterResult{Addr: addr, AddrHex: fmt.Sprintf("%04x", addr)}
	if failed != nil {
		result.Error = failed.Error()
		return result
	}
	result.setValue(data)
	return result
}

// setValue keeps the value bytes and, of four or more, the little-endian float that they spell.
func (r *explorerRegisterResult) setValue(value []byte) {
	if len(value) == 0 {
		r.Error = "no data in response"
		return
	}
	r.RawHex, r.RawLen = hex.EncodeToString(value), len(value)
	if len(value) >= 4 {
		if number := float64(explorerFloat(value)); !math.IsNaN(number) && !math.IsInf(number, 0) {
			r.DefaultFloat = number
		}
	}
}

func explorerFloat(value []byte) float32 {
	return math.Float32frombits(uint32(value[0]) | uint32(value[1])<<8 | uint32(value[2])<<16 | uint32(value[3])<<24)
}

// explorerPayload returns the value bytes of a B524 reply. The group and address of the request select the
// header form: five bytes [kind, instance, group, address] or four bytes [kind, group, address]. A reply
// that matches neither is returned whole.
func explorerPayload(data []byte, group byte, addr uint16) []byte {
	if len(data) < 4 {
		return nil
	}
	if len(data) >= 5 && data[2] == group && uint16(data[3])|uint16(data[4])<<8 == addr {
		return data[5:]
	}
	if data[1] == group && uint16(data[2])|uint16(data[3])<<8 == addr {
		return data[4:]
	}
	return data
}
