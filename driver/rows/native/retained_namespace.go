package native

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"

	"github.com/Project-Helianthus/helianthus-ebusreg/vaillant/nativepoints"
)

type registerFilter struct {
	Group    *byte  `json:"group"`
	Instance *byte  `json:"instance"`
	Name     string `json:"name"`
}

type registerObservation struct {
	RetainedRegister
	Age          time.Duration             `json:"age_ns"`
	DecodeError  string                    `json:"decode_error,omitempty"`
	DecodeDetail *nativepoints.DecodeError `json:"decode_detail,omitempty"`
}

// DeclareScopedRetainedRegisters exposes retained replies in the supplied device scope.
func DeclareScopedRetainedRegisters(registry semdriver.NativeRegistry, node semdriver.NodeRef, scope semdriver.ScopeID,
	snapshot func() ([]RetainedRegister, error), now func() time.Time) error {
	return registry.Method(node, semdriver.MethodSpec{
		Local: "retained_registers", Schema: "ebusreg.retained_registers", Scope: scope,
	}, func(_ context.Context, input []byte) ([]byte, error) {
		var filter registerFilter
		if err := json.Unmarshal(input, &filter); err != nil {
			return nil, err
		}
		at := now()
		retained, err := snapshot()
		if err != nil {
			return nil, err
		}
		entries := SelectRetainedRegisters(retained, filter.Group, filter.Instance, filter.Name)
		result := make([]registerObservation, 0, len(entries))
		for _, entry := range entries {
			observation := registerObservation{RetainedRegister: entry, Age: entry.Age(at)}
			if entry.DecodeError != nil {
				observation.DecodeError = entry.DecodeError.Error()
				errors.As(entry.DecodeError, &observation.DecodeDetail)
			}
			result = append(result, observation)
		}
		return json.Marshal(result)
	})
}
