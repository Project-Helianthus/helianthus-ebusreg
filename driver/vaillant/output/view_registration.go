package output

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// ViewSource supplies retained installation state for the native query view.
type ViewSource interface {
	Zones() []Zone
	DHW() *DhwStatus
	Circuits() []CircuitStatus
	RadioDevices() []RadioDevice
	FunctionModuleSemanticMode() FunctionModuleSemanticMode
	FunctionModuleInterpretation() FunctionModuleInterpretation
	Solar() *SolarStatus
	Cylinders() []CylinderStatus
	EnergyTotals() *EnergyTotals
	BoilerStatus() *BoilerStatus
	System() *SystemStatus
	Schedules() *ScheduleStatus
	AdapterHardwareInfo() *AdapterHardwareInfo
	VaillantRegulatorCapability() VaillantRegulatorCapability
}

// RegisterQueryView publishes the instance-scoped native fields declared by the query view.
func RegisterQueryView(registry semdriver.NativeRegistry, instance semdriver.InstanceKey, source ViewSource) error {
	query := map[string]viewRoot{
		"zones":                         viewGetter(source.Zones),
		"dhw":                           viewGetter(source.DHW),
		"circuits":                      viewGetter(source.Circuits),
		"radio_devices":                 viewGetter(source.RadioDevices),
		"fm5_semantic_mode":             viewGetter(source.FunctionModuleSemanticMode),
		"fm5_interpretation":            viewGetter(source.FunctionModuleInterpretation),
		"solar":                         viewGetter(source.Solar),
		"cylinders":                     viewGetter(source.Cylinders),
		"energy_totals":                 viewGetter(source.EnergyTotals),
		"boiler_status":                 viewGetter(source.BoilerStatus),
		"system":                        viewGetter(source.System),
		"schedules":                     viewGetter(source.Schedules),
		"adapter_hardware_info":         viewGetter(source.AdapterHardwareInfo),
		"vaillant_regulator_capability": viewGetter(source.VaillantRegulatorCapability),
	}
	records := make(map[string]string, len(viewTreeNodes))
	for _, record := range viewTreeNodes {
		records[record.GoType] = record.Key.Local
	}
	index := queryViewIndex{
		records: records, paths: map[string][]viewPath{}, types: map[string]semdriver.ViewType{},
	}
	for _, attr := range viewAttributes {
		if attr.Record != "query" {
			continue
		}
		root, present := query[attr.Field]
		if !present {
			return fmt.Errorf("no retained reader for %s", attr.Key.Local)
		}
		if err := index.add(attr, viewPath{root: &root}, root.fieldType); err != nil {
			return err
		}
	}
	return index.register(registry, instance)
}

type viewRoot struct {
	get       func() reflect.Value
	fieldType reflect.Type
}

func viewGetter[T any](get func() T) viewRoot {
	return viewRoot{
		get:       func() reflect.Value { return reflect.ValueOf(get()) },
		fieldType: reflect.TypeOf((*T)(nil)).Elem(),
	}
}

type queryViewIndex struct {
	records map[string]string
	paths   map[string][]viewPath
	types   map[string]semdriver.ViewType
}

type viewPath struct {
	root   *viewRoot
	fields []int
}

func (index *queryViewIndex) add(attr viewField, path viewPath, fieldType reflect.Type) error {
	viewType, element := index.viewType(fieldType)
	index.paths[attr.Key.Local] = append(index.paths[attr.Key.Local], path)
	index.types[attr.Key.Local] = viewType
	if !viewType.Record {
		return nil
	}
	for _, field := range viewAttributes {
		if field.Record != viewType.Name {
			continue
		}
		goField, ok := element.FieldByName(field.GoField)
		if !ok || len(goField.Index) != 1 || !goField.IsExported() {
			return fmt.Errorf("no retained field for %s", field.Key.Local)
		}
		child := viewPath{root: path.root, fields: append(append([]int(nil), path.fields...), goField.Index[0])}
		if err := index.add(field, child, goField.Type); err != nil {
			return err
		}
	}
	return nil
}

func (index *queryViewIndex) viewType(fieldType reflect.Type) (semdriver.ViewType, reflect.Type) {
	var shape semdriver.ViewType
	for {
		switch fieldType.Kind() {
		case reflect.Pointer:
			shape.Nullable = true
		case reflect.Slice:
			shape.List, shape.Nullable = true, true
		case reflect.Array:
			shape.List = true
		default:
			shape.Name = fieldType.Name()
			if record := index.records[shape.Name]; record != "" {
				shape.Name, shape.Record = record, true
			}
			return shape, fieldType
		}
		fieldType = fieldType.Elem()
	}
}

func (index *queryViewIndex) register(registry semdriver.NativeRegistry, instance semdriver.InstanceKey) error {
	node := registry.Root()
	positions := map[string]int{}
	spec := semdriver.ViewSpec{Root: "ebusreg_query"}
	for _, attr := range viewAttributes {
		shape, ok := index.types[attr.Key.Local]
		if !ok {
			continue
		}
		key := semdriver.MemberKey{
			Namespace: semdriver.NamespaceID(attr.Key.Namespace), Instance: instance,
			Node: semdriver.NodeID(node.ID), Local: semdriver.MemberID(attr.Key.Local),
		}
		if err := registry.ReadMember(node, semdriver.MemberSpec{
			Local: key.Local, Schema: semdriver.SchemaRef(attr.Key.Namespace + "." + attr.Key.Local),
			Mode: "retained", Scope: semdriver.ScopeID(attr.Key.Namespace),
		}, index.reader(attr)); err != nil {
			return fmt.Errorf("register %s: %w", key.Local, err)
		}
		recordName := attr.Record
		if recordName == "query" {
			recordName = spec.Root
		}
		position, exists := positions[recordName]
		if !exists {
			position = len(spec.Records)
			positions[recordName] = position
			spec.Records = append(spec.Records, semdriver.ViewRecord{Name: recordName})
		}
		record := &spec.Records[position]
		record.Fields = append(record.Fields, semdriver.ViewField{Name: attr.Field, Type: shape, Unit: attr.Unit, Member: key})
	}
	return registry.View(spec)
}

func (index *queryViewIndex) reader(attr viewField) semdriver.NativeReader {
	return func(context.Context) ([]byte, error) {
		var values []reflect.Value
		snapshots := map[*viewRoot]reflect.Value{}
		for _, path := range index.paths[attr.Key.Local] {
			snapshot, held := snapshots[path.root]
			if !held {
				snapshot = path.root.get()
				snapshots[path.root] = snapshot
			}
			values = retainedValues(snapshot, path.fields, values)
		}
		switch len(values) {
		case 0:
			return nil, fmt.Errorf("no retained record for %s", attr.Key.Local)
		case 1:
			return json.Marshal(index.encode(values[0]))
		default:
			return nil, fmt.Errorf("ambiguous retained record for %s", attr.Key.Local)
		}
	}
}

func retainedValues(value reflect.Value, fields []int, out []reflect.Value) []reflect.Value {
	if len(fields) == 0 {
		return append(out, value)
	}
	switch value.Kind() {
	case reflect.Pointer:
		if !value.IsNil() {
			return retainedValues(value.Elem(), fields, out)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			out = retainedValues(value.Index(i), fields, out)
		}
	case reflect.Struct:
		return retainedValues(value.Field(fields[0]), fields[1:], out)
	}
	return out
}

func (index *queryViewIndex) encode(value reflect.Value) any {
	shape, _ := index.viewType(value.Type())
	if !shape.Record {
		return value.Interface()
	}
	switch value.Kind() {
	case reflect.Pointer:
		if value.IsNil() {
			return nil
		}
		return index.encode(value.Elem())
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.IsNil() {
			return nil
		}
		list := make([]any, value.Len())
		for i := range list {
			list[i] = index.encode(value.Index(i))
		}
		return list
	default:
		record := map[string]any{}
		for _, attr := range viewAttributes {
			if attr.Record == shape.Name {
				record[attr.Field] = index.encode(value.FieldByName(attr.GoField))
			}
		}
		return record
	}
}
