package owner

import (
	"context"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

// ConfigWriteResult is the native outcome of a configuration write.
type ConfigWriteResult = vaillantConfigWriteResult

// SetBoilerConfig writes one boiler configuration field.
func (a *Acquisition) SetBoilerConfig(ctx context.Context, fieldName, rawValue string) ConfigWriteResult {
	return a.poller.SetBoilerConfig(ctx, fieldName, rawValue)
}

// SetSystemConfig writes one system configuration field.
func (a *Acquisition) SetSystemConfig(ctx context.Context, fieldName, rawValue string) ConfigWriteResult {
	return a.poller.SetSystemConfig(ctx, fieldName, rawValue)
}

// SetZoneTimeProgram writes a weekday of the heating or cooling program of a zone.
func (a *Acquisition) SetZoneTimeProgram(ctx context.Context, kind string, zone, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	result, err := a.poller.SetZoneTimeProgram(ctx, kind, zone, weekday, timeProgramSlotsFromMCP(slots))
	return mcpTimeProgramWriteResult(result, err)
}

// SetDhwTimeProgram writes a weekday of the hot-water program.
func (a *Acquisition) SetDhwTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	result, err := a.poller.SetDhwTimeProgram(ctx, weekday, timeProgramSlotsFromMCP(slots))
	return mcpTimeProgramWriteResult(result, err)
}

// SetCirculationTimeProgram writes a weekday of the circulation pump program.
func (a *Acquisition) SetCirculationTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	result, err := a.poller.SetCirculationTimeProgram(ctx, weekday, timeProgramSlotsFromMCP(slots))
	return mcpTimeProgramWriteResult(result, err)
}

// SetSilentTimeProgram writes a weekday of the silent mode program.
func (a *Acquisition) SetSilentTimeProgram(ctx context.Context, weekday int, slots []output.MCPTimeProgramSlot) (*output.MCPTimeProgramWriteResult, error) {
	result, err := a.poller.SetSilentTimeProgram(ctx, weekday, timeProgramSlotsFromMCP(slots))
	return mcpTimeProgramWriteResult(result, err)
}
