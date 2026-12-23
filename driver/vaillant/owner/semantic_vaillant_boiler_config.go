package owner

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Project-Helianthus/helianthus-ebusgo/engine"
	"github.com/Project-Helianthus/helianthus-ebusreg/driver/rows/native"
)

// vaillantConfigWriteResult is the native outcome of a boiler or system
// configuration write: Success reports a confirmed write and Error carries
// the reason of a refused or failed one. The writer adapters map it to the
// GraphQL and MCP results with the same field names.
type vaillantConfigWriteResult struct {
	Success bool
	Error   string
}

// VaillantBoilerConfigWriter writes one boiler configuration field and
// returns the native result.
type VaillantBoilerConfigWriter interface {
	SetBoilerConfig(ctx context.Context, fieldName string, rawValue string) vaillantConfigWriteResult
}

// VaillantSystemConfigWriter writes one system configuration field and
// returns the native result.
type VaillantSystemConfigWriter interface {
	SetSystemConfig(ctx context.Context, fieldName string, rawValue string) vaillantConfigWriteResult
}

type boilerConfigFieldSpec struct {
	addrs []uint16
	min   float64
	max   float64
	codec boilerConfigCodec
}

type boilerConfigCodec uint8

const (
	boilerConfigCodecTempData2c boilerConfigCodec = iota
	boilerConfigCodecUCH
)

var boilerConfigFieldSpecs = map[string]boilerConfigFieldSpec{
	"maximum_heating_flow_temperature_setpoint": {addrs: []uint16{boilerB509FlowsetHcMaxC, boilerB509FlowsetHcMaxCFallback}, min: 20, max: 80, codec: boilerConfigCodecTempData2c},
	"maximum_dhw_flow_temperature_setpoint":     boilerTemperatureFieldSpec(boilerB509FlowsetHwcMaxC),
	"heating_partial_load_power":                {addrs: []uint16{boilerB509PartloadHcKw}, min: 0, max: 40, codec: boilerConfigCodecUCH},
	"dhw_partial_load_power":                    {addrs: []uint16{boilerB509PartloadHwcKw}, min: 0, max: 40, codec: boilerConfigCodecUCH},
}

// boilerTemperatureFieldSpec takes the bounds of a setting from its native
// write row.
func boilerTemperatureFieldSpec(register uint16) boilerConfigFieldSpec {
	min, max, _ := native.BoilerTemperatureBounds(register)
	return boilerConfigFieldSpec{addrs: []uint16{register}, min: float64(min), max: float64(max), codec: boilerConfigCodecTempData2c}
}

// Boiler setter keys with a writer of their own codec. The 0x4904 key carries
// the documentation name of its register, which the documentation marks
// provisional; its one-byte integer write is unchanged.
const (
	boilerConfigKeyInstallerPhoneNumber   = "installer_phone_number"
	boilerConfigKeyCentralHeatingPumpMode = "central_heating_pump_mode"
)

func (p *vaillantSemanticPoller) SetBoilerConfig(ctx context.Context, fieldName string, rawValue string) vaillantConfigWriteResult {
	if p == nil {
		return vaillantConfigWriteResult{Success: false, Error: "boiler config writer unavailable"}
	}

	// Handle BCD phone number specially (not float64-based).
	if fieldName == boilerConfigKeyInstallerPhoneNumber {
		return p.writeBoilerPhoneBCD(ctx, rawValue)
	}
	// Handle the 0x4904 register as a one-byte integer (not float64-based).
	if fieldName == boilerConfigKeyCentralHeatingPumpMode {
		return p.writeBoilerInstallerMenuCode(ctx, rawValue)
	}

	spec, ok := boilerConfigFieldSpecs[fieldName]
	if !ok {
		allKeys := make([]string, 0, len(boilerConfigFieldSpecs)+2)
		for key := range boilerConfigFieldSpecs {
			allKeys = append(allKeys, key)
		}
		allKeys = append(allKeys, boilerConfigKeyInstallerPhoneNumber, boilerConfigKeyCentralHeatingPumpMode)
		slices.Sort(allKeys)
		return vaillantConfigWriteResult{
			Success: false,
			Error:   fmt.Sprintf("unknown boiler field %q (allowed: %s)", fieldName, strings.Join(allKeys, ", ")),
		}
	}

	value, err := parseBoilerConfigValue(rawValue, spec)
	if err != nil {
		return vaillantConfigWriteResult{Success: false, Error: err.Error()}
	}

	p.mu.Lock()
	boilerAddress := p.boilerAddress
	p.mu.Unlock()
	if boilerAddress == 0 {
		return vaillantConfigWriteResult{Success: false, Error: "unsupported source: boiler B509 address unavailable"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	payload, normalizedValue, err := encodeBoilerConfigPayload(fieldName, spec, value)
	if err != nil {
		return vaillantConfigWriteResult{Success: false, Error: err.Error()}
	}
	addr := p.resolveB509BoilerConfigAddr(ctx, boilerAddress, spec)
	if err := p.writeB509Value(ctx, boilerAddress, addr, payload); err != nil {
		return vaillantConfigWriteResult{Success: false, Error: fmt.Sprintf("b509 write failed: %v", err)}
	}
	p.fenceB509WriteConfirmShadow(boilerAddress, addr)
	readback, ok := p.readB509ValueLive(ctx, boilerAddress, addr)
	if !ok || len(readback) < len(payload) {
		return vaillantConfigWriteResult{Success: false, Error: "b509 write confirm failed: read-back unavailable"}
	}
	if !slices.Equal(readback[:len(payload)], payload) {
		return vaillantConfigWriteResult{Success: false, Error: "b509 write confirm failed: read-back mismatch"}
	}

	p.retainConfirmedBoilerConfig(fieldName, normalizedValue)
	p.publishBoilerStatus(semanticSnapshotSourceLive)
	return vaillantConfigWriteResult{Success: true}
}

func (p *vaillantSemanticPoller) retainConfirmedBoilerConfig(fieldName string, value float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.boiler = boilerSnapshotWithConfigValue(p.boiler, fieldName, value)
}

func (p *vaillantSemanticPoller) fenceB509WriteConfirmShadow(target byte, addr uint16) {
	if p == nil || target == 0 {
		return
	}
	p.mu.Lock()
	if sample, exists := p.boilerCeilings[addr]; exists && sample.owner.route.target == target {
		delete(p.boilerCeilings, addr)
	}
	p.mu.Unlock()
	if p.shadow == nil {
		return
	}

	key := engine.NewB509WatchKey(target, addr)
	p.shadow.Invalidate(engine.ShadowInvalidation{
		Key:           key,
		Reason:        engine.ShadowInvalidationReasonExternalWrite,
		Source:        engine.ShadowInvalidationSourceActive,
		InvalidatedAt: p.now(),
	})
}

func (p *vaillantSemanticPoller) writeBoilerPhoneBCD(ctx context.Context, rawValue string) vaillantConfigWriteResult {
	payload, decoded, err := native.EncodeBoilerPhoneNumber(rawValue)
	if err != nil {
		return vaillantConfigWriteResult{Success: false, Error: err.Error()}
	}

	p.mu.Lock()
	boilerAddress := p.boilerAddress
	p.mu.Unlock()
	if boilerAddress == 0 {
		return vaillantConfigWriteResult{Success: false, Error: "boiler B509 address unavailable"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if err := p.writeB509Value(ctx, boilerAddress, boilerB509PhoneNumber, payload); err != nil {
		return vaillantConfigWriteResult{Success: false, Error: fmt.Sprintf("b509 write failed: %v", err)}
	}

	p.retainConfirmedBoilerPhone(decoded)
	p.publishBoilerStatus(semanticSnapshotSourceLive)
	return vaillantConfigWriteResult{Success: true}
}

func (p *vaillantSemanticPoller) retainConfirmedBoilerPhone(value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.boiler = boilerSnapshotWithStringConfigValue(p.boiler, boilerConfigKeyInstallerPhoneNumber, value)
}

func (p *vaillantSemanticPoller) writeBoilerInstallerMenuCode(ctx context.Context, rawValue string) vaillantConfigWriteResult {
	trimmed := strings.TrimSpace(rawValue)
	value, err := strconv.Atoi(trimmed)
	if err != nil {
		return vaillantConfigWriteResult{Success: false, Error: fmt.Sprintf("invalid integer %q: %v", rawValue, err)}
	}
	if value < 0 || value > 255 {
		return vaillantConfigWriteResult{Success: false, Error: fmt.Sprintf("value %d out of range [0, 255]", value)}
	}

	p.mu.Lock()
	boilerAddress := p.boilerAddress
	p.mu.Unlock()
	if boilerAddress == 0 {
		return vaillantConfigWriteResult{Success: false, Error: "boiler B509 address unavailable"}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	payload := []byte{byte(value)}
	if err := p.writeB509Value(ctx, boilerAddress, boilerB509InstallerMenuCode, payload); err != nil {
		return vaillantConfigWriteResult{Success: false, Error: fmt.Sprintf("b509 write failed: %v", err)}
	}

	p.mu.Lock()
	p.boiler = boilerSnapshotWithIntConfigValue(p.boiler, boilerConfigKeyCentralHeatingPumpMode, value)
	p.mu.Unlock()

	p.publishBoilerStatus(semanticSnapshotSourceLive)
	return vaillantConfigWriteResult{Success: true}
}

func boilerSnapshotWithStringConfigValue(existing *vaillantBoilerSnapshot, fieldName, value string) *vaillantBoilerSnapshot {
	snapshot := cloneBoilerSnapshot(existing)
	if snapshot == nil {
		snapshot = &vaillantBoilerSnapshot{}
	}
	switch fieldName {
	case "installer_phone_number":
		snapshot.PhoneNumber = &value
	}
	return snapshot
}

func boilerSnapshotWithIntConfigValue(existing *vaillantBoilerSnapshot, fieldName string, value int) *vaillantBoilerSnapshot {
	snapshot := cloneBoilerSnapshot(existing)
	if snapshot == nil {
		snapshot = &vaillantBoilerSnapshot{}
	}
	switch fieldName {
	case boilerConfigKeyCentralHeatingPumpMode:
		snapshot.InstallerMenuCode = &value
	}
	return snapshot
}

func parseBoilerConfigValue(rawValue string, spec boilerConfigFieldSpec) (float64, error) {
	value, err := strconv.ParseFloat(strings.TrimSpace(rawValue), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid boiler value %q: %v", rawValue, err)
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("invalid boiler value %q: finite number required", rawValue)
	}
	if value < spec.min || value > spec.max {
		return 0, fmt.Errorf("value %.4g out of range [%.4g, %.4g]", value, spec.min, spec.max)
	}
	return value, nil
}

func boilerSnapshotWithConfigValue(existing *vaillantBoilerSnapshot, fieldName string, value float64) *vaillantBoilerSnapshot {
	snapshot := cloneBoilerSnapshot(existing)
	if snapshot == nil {
		snapshot = &vaillantBoilerSnapshot{}
	}

	switch fieldName {
	case "maximum_heating_flow_temperature_setpoint":
		snapshot.FlowsetHcMaxC = cloneFloat64Ptr(&value)
	case "maximum_dhw_flow_temperature_setpoint":
		snapshot.FlowsetHwcMaxC = cloneFloat64Ptr(&value)
	case "heating_partial_load_power":
		snapshot.PartloadHcKW = cloneFloat64Ptr(&value)
	case "dhw_partial_load_power":
		snapshot.PartloadHwcKW = cloneFloat64Ptr(&value)
	}

	return snapshot
}

func encodeBoilerConfigPayload(fieldName string, spec boilerConfigFieldSpec, value float64) ([]byte, float64, error) {
	switch spec.codec {
	case boilerConfigCodecTempData2c:
		payload := encodeTempData2c(value)
		normalizedValue, ok := decodeData2c(payload)
		if !ok {
			return nil, 0, fmt.Errorf("invalid boiler value %.4g for %s: data2c normalization failed", value, fieldName)
		}
		return payload, normalizedValue, nil
	case boilerConfigCodecUCH:
		payload, ok := encodeUCH(value)
		if !ok {
			return nil, 0, fmt.Errorf("invalid boiler value %.4g for %s: whole-number kW required", value, fieldName)
		}
		return payload, float64(payload[0]), nil
	default:
		return nil, 0, fmt.Errorf("unsupported boiler field codec for %s", fieldName)
	}
}

func (p *vaillantSemanticPoller) readB509BoilerConfigFloat(ctx context.Context, target byte, fieldName string) *float64 {
	spec, ok := boilerConfigFieldSpecs[fieldName]
	if !ok {
		return nil
	}
	for _, addr := range spec.addrs {
		raw, ok := p.readB509Value(ctx, target, addr)
		if !ok {
			continue
		}
		value, ok := decodeBoilerConfigRaw(spec, raw)
		if !ok {
			continue
		}
		return &value
	}
	return nil
}

func (p *vaillantSemanticPoller) resolveB509BoilerConfigAddr(ctx context.Context, target byte, spec boilerConfigFieldSpec) uint16 {
	for _, addr := range spec.addrs {
		raw, ok := p.readB509Value(ctx, target, addr)
		if !ok {
			continue
		}
		if _, ok := decodeBoilerConfigRaw(spec, raw); ok {
			return addr
		}
	}
	if len(spec.addrs) == 0 {
		return 0
	}
	return spec.addrs[0]
}

func decodeBoilerConfigRaw(spec boilerConfigFieldSpec, raw []byte) (float64, bool) {
	switch spec.codec {
	case boilerConfigCodecTempData2c:
		return decodeData2c(raw)
	case boilerConfigCodecUCH:
		value, ok := decodeUCH(raw)
		return float64(value), ok
	default:
		return 0, false
	}
}
