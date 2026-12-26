package output

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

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
	LegacyController() *LegacyPlaneRecord
}

type energyReadSource interface {
	EnergyTotalsForRead(context.Context) *EnergyTotals
}

// RegisterQueryView publishes the instance-scoped native fields declared by the query view.
func RegisterQueryView(registry semdriver.NativeRegistry, instance semdriver.InstanceKey, source ViewSource, roots ...QueryViewRoot) error {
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
		"legacy_controller":             viewGetter(source.LegacyController),
	}
	if energy, ok := source.(energyReadSource); ok {
		query["energy_totals"] = contextualViewGetter(energy.EnergyTotalsForRead)
	}
	for _, root := range roots {
		query[root.name] = root.reader
	}
	index := newQueryViewIndex()
	for _, attr := range viewAttributes {
		if attr.Record != "query" {
			continue
		}
		root, present := query[attr.Field]
		if !present {
			if isDeviceQueryRecord(attr.GoType) || (len(roots) == 0 && isBusQueryRecord(attr.GoType)) {
				continue
			}
			return fmt.Errorf("no retained reader for %s", attr.Key.Local)
		}
		if err := index.add(attr, viewPath{root: &root}, root.fieldType); err != nil {
			return err
		}
	}
	return index.register(registry, instance)
}

// QueryViewRoot binds a driver-owned record to a query field descriptor.
type QueryViewRoot struct {
	name   string
	reader viewRoot
}

// BusQueryRoot binds a retained bus reader and its optional limit projection.
func BusQueryRoot[T any](name string, get func() T, limit semdriver.ViewProjector, available bool) QueryViewRoot {
	root := viewGetter(get)
	root.limit = limit
	root.unavailable = !available
	return QueryViewRoot{name: name, reader: root}
}

// WithInput names the optional input of the root's projector in place of "limit".
func (r QueryViewRoot) WithInput(name string) QueryViewRoot {
	r.reader.input = name
	return r
}

// ContextualBusQueryRoot binds a bus or device record reader that uses the native read context.
// A nil record reports unavailable data. The nullable argument declares the field's view type.
func ContextualBusQueryRoot[T any](name string, get func(context.Context) (*T, error), limit semdriver.ViewProjector, nullable bool) QueryViewRoot {
	fieldType := reflect.TypeOf((*T)(nil))
	if !nullable {
		fieldType = fieldType.Elem()
	}
	root := viewRoot{
		fieldType: fieldType,
		limit:     limit,
		get: func(ctx context.Context) (reflect.Value, error) {
			value, err := get(ctx)
			if err != nil || value == nil {
				return reflect.Value{}, err
			}
			result := reflect.ValueOf(value)
			if !nullable {
				result = result.Elem()
			}
			return result, nil
		},
	}
	return QueryViewRoot{name: name, reader: root}
}

// AddressQueryRoot binds a nullable record selected by the address input. The retained value holds the record
// of every address; the projector selects the requested one. A nil map reports unavailable data.
func AddressQueryRoot[T any](name string, get func(context.Context) (map[int]T, error), project semdriver.ViewProjector) QueryViewRoot {
	return QueryViewRoot{name: name, reader: viewRoot{
		fieldType: reflect.TypeOf((*T)(nil)),
		input:     "address",
		limit:     project,
		get: func(ctx context.Context) (reflect.Value, error) {
			records, err := get(ctx)
			if err != nil || records == nil {
				return reflect.Value{}, err
			}
			return reflect.ValueOf(records), nil
		},
	}}
}

type viewRoot struct {
	get         func(context.Context) (reflect.Value, error)
	fieldType   reflect.Type
	input       string // The name of the input of the limit projector; empty means "limit".
	limit       semdriver.ViewProjector
	unavailable bool
}

func viewGetter[T any](get func() T) viewRoot {
	return contextualViewGetter(func(context.Context) T { return get() })
}

func contextualViewGetter[T any](get func(context.Context) T) viewRoot {
	return viewRoot{
		get:       func(ctx context.Context) (reflect.Value, error) { return reflect.ValueOf(get(ctx)), nil },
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

func newQueryViewIndex() queryViewIndex {
	records := make(map[string]string, len(viewTreeNodes))
	for _, record := range viewTreeNodes {
		records[record.GoType] = record.Key.Local
	}
	return queryViewIndex{records: records, paths: map[string][]viewPath{}, types: map[string]semdriver.ViewType{}}
}

// EncodeQueryValue encodes a query view record, or a list of them, with the field names and values
// that the query view gives it.
func EncodeQueryValue(value any) ([]byte, error) {
	index := newQueryViewIndex()
	return json.Marshal(index.encode(reflect.ValueOf(value)))
}

func (index *queryViewIndex) add(attr viewField, path viewPath, fieldType reflect.Type) error {
	viewType, element, err := index.viewType(fieldType)
	if err != nil {
		return fmt.Errorf("%s: %w", attr.Key.Local, err)
	}
	if viewType.List && isDriverQueryRecord(attr.GoType) && attr.Key.Local != "bus_admission_source_selection.rejected_candidates" {
		viewType.Nullable = false
	}
	if isEnergyQueryObservationField(attr) {
		viewType.Nullable = true
	}
	index.paths[attr.Key.Local] = append(index.paths[attr.Key.Local], path)
	index.types[attr.Key.Local] = viewType
	if !viewType.Record {
		return nil
	}
	// The three bus roots expose the same status. Bind its members through the summary.
	if viewType.Name == "bus_observability_status" && attr.Record != "bus_summary" {
		return nil
	}
	// A device repeats the energy totals of the query root, which already binds their members.
	if attr.Key.Local == "device.energy_totals" {
		return nil
	}
	// The devices root already binds the device members.
	if attr.Key.Local == "query.device" {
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

func (index *queryViewIndex) viewType(fieldType reflect.Type) (semdriver.ViewType, reflect.Type, error) {
	var shape semdriver.ViewType
	element := fieldType
	// Raw bytes have the form that they have in the MCP record: base64 text.
	if fieldType == reflect.TypeOf([]byte(nil)) {
		return semdriver.ViewType{Name: "String", Nullable: true}, element, nil
	}
	switch fieldType.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array:
		element = fieldType.Elem()
		shape.List = fieldType.Kind() != reflect.Pointer
		shape.Nullable = fieldType.Kind() != reflect.Array
		if fieldType.Name() != "" || (fieldType.Kind() == reflect.Slice && element.Kind() == reflect.Uint8) {
			return shape, nil, fmt.Errorf("unsupported view type %s", fieldType)
		}
	}
	if record := index.recordName(element); record != "" {
		shape.Name, shape.Record = record, true
	} else {
		shape.Name = queryViewScalar(element)
	}
	if shape.Name == "" {
		return shape, nil, fmt.Errorf("unsupported view type %s", fieldType)
	}
	return shape, element, nil
}

func (index *queryViewIndex) recordName(t reflect.Type) string {
	if t.Kind() == reflect.Struct && (t.PkgPath() == reflect.TypeOf(Zone{}).PkgPath() || isDriverQueryRecord(t.Name())) {
		return index.records[t.Name()]
	}
	return ""
}

func queryViewScalar(t reflect.Type) string {
	switch t {
	case reflect.TypeOf(""), reflect.TypeOf(time.Time{}),
		reflect.TypeOf(ManagingDeviceRole("")), reflect.TypeOf(FunctionModuleSemanticMode("")),
		reflect.TypeOf(FunctionModuleSemanticDegradedReason("")), reflect.TypeOf(VaillantRegulatorCapability("")),
		reflect.TypeOf(EnergyFreshnessState("")), reflect.TypeOf(EnergyProvenance("")):
		return "String"
	case reflect.TypeOf(false):
		return "Boolean"
	case reflect.TypeOf(int(0)), reflect.TypeOf(byte(0)):
		return "Int"
	case reflect.TypeOf(float64(0)):
		return "Float"
	default:
		return ""
	}
}

const queryViewRecordPrefix = "ebusreg_"

func (index *queryViewIndex) register(registry semdriver.NativeRegistry, instance semdriver.InstanceKey) error {
	node := registry.Root()
	positions := map[string]int{}
	spec := semdriver.ViewSpec{Root: queryViewRecordPrefix + "query"}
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
		recordName := queryViewRecordPrefix + attr.Record
		if shape.Record {
			shape.Name = queryViewRecordPrefix + shape.Name
		}
		position, exists := positions[recordName]
		if !exists {
			position = len(spec.Records)
			positions[recordName] = position
			spec.Records = append(spec.Records, semdriver.ViewRecord{Name: recordName})
		}
		record := &spec.Records[position]
		field := semdriver.ViewField{Name: attr.Field, Type: shape, Unit: attr.Unit, Member: key}
		if attr.Record == "query" {
			if root := index.paths[attr.Key.Local][0].root; root.limit != nil {
				field.Inputs = []semdriver.ViewInput{{Name: cmp.Or(root.input, "limit"), Type: semdriver.ViewInputInt32}}
				field.Project = root.limit
			}
		}
		record.Fields = append(record.Fields, field)
	}
	return registry.View(spec)
}

func (index *queryViewIndex) reader(attr viewField) semdriver.NativeReader {
	return func(ctx context.Context) ([]byte, error) {
		var values []reflect.Value
		snapshots := map[*viewRoot]reflect.Value{}
		for _, path := range index.paths[attr.Key.Local] {
			if path.root.unavailable {
				continue
			}
			snapshot, held := snapshots[path.root]
			if !held {
				var err error
				snapshot, err = path.root.get(ctx)
				if err != nil {
					return nil, err
				}
				snapshots[path.root] = snapshot
			}
			if !snapshot.IsValid() {
				continue
			}
			values = retainedValues(snapshot, path.fields, attr, values)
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

func retainedValues(value reflect.Value, fields []int, attr viewField, out []reflect.Value) []reflect.Value {
	if len(fields) == 0 {
		return append(out, value)
	}
	switch value.Kind() {
	case reflect.Pointer:
		if !value.IsNil() {
			return retainedValues(value.Elem(), fields, attr, out)
		}
	case reflect.Slice, reflect.Array:
		for i := 0; i < value.Len(); i++ {
			out = retainedValues(value.Index(i), fields, attr, out)
		}
	case reflect.Struct:
		field := value.Field(fields[0])
		if len(fields) == 1 {
			return append(out, energyQueryFieldValue(attr, value, field))
		}
		return retainedValues(field, fields[1:], attr, out)
	}
	return out
}

func (index *queryViewIndex) encode(value reflect.Value) any {
	switch value.Kind() {
	case reflect.Invalid:
		return nil
	case reflect.Pointer:
		if value.IsNil() {
			return nil
		}
		return index.encode(value.Elem())
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.IsNil() {
			return nil
		}
		if value.Type() == reflect.TypeOf([]byte(nil)) {
			return value.Bytes()
		}
		list := make([]any, value.Len())
		for i := range list {
			list[i] = index.encode(value.Index(i))
		}
		return list
	case reflect.Map:
		records := make(map[string]any, value.Len())
		for _, key := range value.MapKeys() {
			records[fmt.Sprint(key)] = index.encode(value.MapIndex(key))
		}
		return records
	case reflect.Struct:
		name := index.recordName(value.Type())
		if name == "" {
			return value.Interface()
		}
		record := map[string]any{}
		for _, attr := range viewAttributes {
			if attr.Record == name {
				field := energyQueryFieldValue(attr, value, value.FieldByName(attr.GoField))
				record[attr.Field] = index.encode(field)
			}
		}
		return record
	default:
		return value.Interface()
	}
}
