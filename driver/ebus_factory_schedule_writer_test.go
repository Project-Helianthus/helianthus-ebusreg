package driver

import (
	"context"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

type indexedScheduleWriter struct {
	t        *testing.T
	admitted func() error
}

func (s indexedScheduleWriter) SetZoneTimeProgram(_ context.Context, kind string, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if kind != "cooling" || zone != 1 || weekday != 2 || len(slots) != 1 || slots[0].TemperatureC == nil || *slots[0].TemperatureC != 20 {
		s.t.Fatal("zone method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) SetDhwTimeProgram(_ context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if weekday != 3 || len(slots) != 1 || slots[0].TemperatureC != nil {
		s.t.Fatal("DHW method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) SetCirculationTimeProgram(_ context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if weekday != 4 || len(slots) != 1 || slots[0].TemperatureC != nil {
		s.t.Fatal("circulation method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) SetSilentTimeProgram(_ context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	if weekday != 5 || len(slots) != 1 || slots[0].TemperatureC != nil {
		s.t.Fatal("silent method changed its arguments")
	}
	return s.result()
}

func (s indexedScheduleWriter) result() (*output.MCPTimeProgramWriteResult, error) {
	if s.admitted != nil {
		if err := s.admitted(); err != nil {
			return nil, err
		}
	}
	return &output.MCPTimeProgramWriteResult{Success: true}, nil
}
