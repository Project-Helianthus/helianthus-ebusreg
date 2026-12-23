package owner

import (
	"context"
	"reflect"
	"testing"

	"github.com/Project-Helianthus/helianthus-ebusreg/driver/vaillant/output"
)

func TestAcquisitionWritersForwardNativeValidation(t *testing.T) {
	a := NewAcquisition(Config{}, Substrate{})
	ctx := context.Background()
	for _, tc := range []struct {
		got, want ConfigWriteResult
	}{
		{a.SetBoilerConfig(ctx, "heating_partial_load_power", "41"), a.poller.SetBoilerConfig(ctx, "heating_partial_load_power", "41")},
		{a.SetSystemConfig(ctx, "installer_phone_number", "12a"), a.poller.SetSystemConfig(ctx, "installer_phone_number", "12a")},
	} {
		if tc.got.Success || tc.got.Error == "" || tc.got != tc.want {
			t.Errorf("configuration refusal = %+v, want %+v", tc.got, tc.want)
		}
	}

	zone, zoneErr := a.SetZoneTimeProgram(ctx, "heating", 3, 2, nil)
	dhw, dhwErr := a.SetDhwTimeProgram(ctx, 7, nil)
	circulation, circulationErr := a.SetCirculationTimeProgram(ctx, 7, nil)
	silent, silentErr := a.SetSilentTimeProgram(ctx, 1, nil)
	for _, tc := range []struct {
		got  *output.MCPTimeProgramWriteResult
		err  error
		want string
	}{
		{zone, zoneErr, "zone must be 0-2"},
		{dhw, dhwErr, "weekday must be 0-6"},
		{circulation, circulationErr, "weekday must be 0-6"},
		{silent, silentErr, "slots array must not be empty"},
	} {
		if tc.err != nil || !reflect.DeepEqual(tc.got, &output.MCPTimeProgramWriteResult{Error: tc.want}) {
			t.Errorf("schedule refusal = %+v, %v, want %q", tc.got, tc.err, tc.want)
		}
	}
}
