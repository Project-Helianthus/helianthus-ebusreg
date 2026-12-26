package output

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ControllerConfigSource sends one native configuration request through the
// observed controller. Indexed surfaces name the native position. The returned
// bytes are the value the controller reported back.
type ControllerConfigSource interface {
	SetControllerConfig(context.Context, string, *byte, string, string) ([]byte, error)
}

// namedControllerSettings are the named operations of settings that have no row
// in the write inventory. Their result is the two-byte value read back.
var namedControllerSettings = [...]struct {
	operation, surface, field string
	indexed                   bool
}{
	{"ebusreg.operation.frost_protection_delay_time", "set_system_config", "frost_protection_delay_time", false},
	{"ebusreg.operation.circuit_frost_protection_mode", "set_circuit_config", "circuit_frost_protection_mode", true},
}

// DeclareControllerConfigMethods exposes the legacy configuration surfaces on
// the controller node.
func DeclareControllerConfigMethods(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID, writer ControllerConfigSource) error {
	for _, surface := range []string{"set_zone_config", "set_circuit_config", "set_system_config", "ebus_v1_semantic_system_set_config"} {
		spec := semdriver.MethodSpec{Local: semdriver.MemberID(surface), Schema: "ebusreg.controller_config_write", Scope: scope}
		if err := registry.Method(node, spec, func(ctx context.Context, data []byte) ([]byte, error) {
			return invokeControllerConfig(ctx, data, surface, writer)
		}); err != nil {
			return err
		}
	}
	return declareIndexedControllerConfig(registry, node, scope, writer)
}

func declareIndexedControllerConfig(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID, writer ControllerConfigSource) error {
	rows, err := writes.Inventory()
	if err != nil {
		return err
	}
	registered := make(map[string]bool)
	for _, row := range rows {
		if row.Selector.Family != "local" || row.Form == "unknown" || registered[row.Operation] {
			continue
		}
		spec := semdriver.MethodSpec{Local: semdriver.MemberID(row.Operation), Schema: "ebusreg.controller_config_write", Scope: scope}
		if err := registry.Method(node, spec, func(ctx context.Context, data []byte) ([]byte, error) {
			return invokeConfigWrite(ctx, data, row.Surface, row.Key, row.Selector.Instance == "binding", writer)
		}); err != nil {
			return err
		}
		registered[row.Operation] = true
	}
	for _, setting := range namedControllerSettings {
		spec := semdriver.MethodSpec{Local: semdriver.MemberID(setting.operation), Schema: "ebusreg.controller_config_write", Scope: scope}
		if err := registry.Method(node, spec, func(ctx context.Context, data []byte) ([]byte, error) {
			readback, err := writeConfig(ctx, data, setting.surface, setting.field, setting.indexed, writer)
			if err != nil {
				return nil, err
			}
			if len(readback) != 2 {
				return nil, errors.New("controller configuration readback is not a two-byte value")
			}
			return json.Marshal(struct {
				Success bool   `json:"success"`
				Value   uint16 `json:"value"`
			}{true, binary.LittleEndian.Uint16(readback)})
		}); err != nil {
			return err
		}
	}
	return nil
}

func invokeControllerConfig(ctx context.Context, data []byte, surface string, writer ControllerConfigSource) ([]byte, error) {
	indexed := surface == "set_zone_config" || surface == "set_circuit_config"
	return invokeConfigWrite(ctx, data, surface, "", indexed, writer)
}

func invokeConfigWrite(ctx context.Context, data []byte, surface, field string, indexed bool, writer ControllerConfigSource) ([]byte, error) {
	if _, err := writeConfig(ctx, data, surface, field, indexed, writer); err != nil {
		return nil, err
	}
	return []byte(`{"success":true}`), nil
}

func writeConfig(ctx context.Context, data []byte, surface, field string, indexed bool, writer ControllerConfigSource) ([]byte, error) {
	var args struct {
		Index *byte   `json:"index"`
		Field string  `json:"field"`
		Value *string `json:"value"`
	}
	if err := json.Unmarshal(data, &args); err != nil {
		return nil, err
	}
	if field == "" && surface != "thermal.operation.set_mode" {
		field = args.Field
	}
	if (field == "" && surface != "thermal.operation.set_mode") || (args.Field != "" && args.Field != field) ||
		args.Value == nil || indexed != (args.Index != nil) {
		return nil, errors.New("incomplete controller configuration arguments")
	}
	return writer.SetControllerConfig(ctx, surface, args.Index, field, *args.Value)
}
