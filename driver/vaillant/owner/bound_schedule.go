package owner

import (
	"context"
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusreg/registry"
)

type boundSchedule struct {
	poller    *vaillantSemanticPoller
	target    byte
	authority registry.QualifiedIdentityAuthority
}

type scheduleDispatchKey struct{}

type scheduleDispatch struct {
	witness registry.QualifiedIdentityWitness
	source  byte
}

func (s boundSchedule) admitted() (registry.QualifiedIdentityWitness, byte, bool) {
	witness := s.poller.nativeDeviceWitness(s.target)
	source, _ := s.poller.sourceAndCompanion()
	return witness, source, witness.IdentityAuthority == s.authority && source != 0
}

func (s boundSchedule) dispatch(ctx context.Context) (context.Context, error) {
	witness, source, admitted := s.admitted()
	if !admitted {
		return nil, errors.New("time program device route is no longer admitted")
	}
	dispatch := scheduleDispatch{source: source, witness: witness}
	return context.WithValue(ctx, scheduleDispatchKey{}, dispatch), nil
}

func (p *vaillantSemanticPoller) scheduleDispatchCurrent(ctx context.Context, source, target byte) bool {
	if !p.admissionDispatchCurrent(ctx, source) {
		return false
	}
	dispatch, bound := ctx.Value(scheduleDispatchKey{}).(scheduleDispatch)
	if !bound {
		return true
	}
	p.mu.Lock()
	current := p.source == source && p.controller == target && p.installationCtx != nil && p.installationCtx.Err() == nil
	p.mu.Unlock()
	schedule := semanticPollSchedule{pollMu: &p.pollMu}
	_, suspended := schedule.suspension()
	return current && !suspended && ctx.Err() == nil && source == dispatch.source && target == dispatch.witness.Address &&
		p.nativeDeviceWitness(target) == dispatch.witness
}

func (s boundSchedule) SetZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	ctx, err := s.dispatch(ctx)
	if err != nil {
		return nil, err
	}
	return s.poller.SetZoneTimeProgram(ctx, kind, zone, weekday, slots)
}

func (s boundSchedule) SetDhwTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	ctx, err := s.dispatch(ctx)
	if err != nil {
		return nil, err
	}
	return s.poller.SetDhwTimeProgram(ctx, weekday, slots)
}

func (s boundSchedule) SetCirculationTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	ctx, err := s.dispatch(ctx)
	if err != nil {
		return nil, err
	}
	return s.poller.SetCirculationTimeProgram(ctx, weekday, slots)
}

func (s boundSchedule) SetSilentTimeProgram(ctx context.Context, weekday int, slots []vaillantTimeProgramSlot) (*vaillantTimeProgramWriteResult, error) {
	ctx, err := s.dispatch(ctx)
	if err != nil {
		return nil, err
	}
	return s.poller.SetSilentTimeProgram(ctx, weekday, slots)
}
