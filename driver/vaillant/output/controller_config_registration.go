package output

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/writes"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ControllerConfigSource sends one native configuration request through the
// observed controller. Indexed surfaces name the native position.
type ControllerConfigSource interface {
	SetControllerConfig(context.Context, string, *byte, string, string) error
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
	return nil
}

func invokeControllerConfig(ctx context.Context, data []byte, surface string, writer ControllerConfigSource) ([]byte, error) {
	indexed := surface == "set_zone_config" || surface == "set_circuit_config"
	return invokeConfigWrite(ctx, data, surface, "", indexed, writer)
}

func invokeConfigWrite(ctx context.Context, data []byte, surface, field string, indexed bool, writer ControllerConfigSource) ([]byte, error) {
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
	if err := writer.SetControllerConfig(ctx, surface, args.Index, field, *args.Value); err != nil {
		return nil, err
	}
	return []byte(`{"success":true}`), nil
}
