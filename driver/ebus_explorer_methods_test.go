package driver

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var explorerMethodNames = []string{
	"devices_without_profile", "explorer_identification", "explorer_read", "explorer_scan_cancel",
	"explorer_scan_results", "explorer_scan_start", "explorer_scan_status", "record_device",
}

func TestExplorerReadsAndSerialsMatchTheGatewayReads(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	for _, read := range recorded.Reads {
		t.Run(read.Method+" "+string(read.Arguments), func(t *testing.T) {
			got := f.object(t, read.Method, string(read.Arguments))
			if !reflect.DeepEqual(got, read.Result) {
				t.Errorf("returned\n%v, the gateway returns\n%v", got, read.Result)
			}
			if frames := retainedCallsFrames(f.built); !slices.Equal(frames, read.Frames) {
				t.Errorf("sent %v, the gateway sends %v", frames, read.Frames)
			}
		})
	}
}

func TestExplorerSerialOfASilentDeviceCarriesTheDriverError(t *testing.T) {
	f := newAdmittedExplorerFixture(t, nil)
	_, driverErr := f.factory.ExplorerIdentificationChunk(explorerTestKey, context.Background(), 0, 0x26, 0x24)
	if driverErr == nil || ExplorerSourceUnavailable(driverErr) {
		t.Fatalf("the driver read of a silent device = %v", driverErr)
	}
	retainedCallsFrames(f.built)
	got := f.object(t, "explorer_identification", `{"target":38}`)
	var want []string
	for chunk := 0x24; chunk <= 0x27; chunk++ {
		want = append(want, fmt.Sprintf("chunk 0x%02x: %v", chunk, driverErr))
	}
	if got["serial"] != "" || got["error"] != strings.Join(want, "; ") || !reflect.DeepEqual(got["chunks"], []any{"", "", "", ""}) {
		t.Fatalf("identification = %v", got)
	}
	// Each of the four chunks has its three attempts.
	if frames := retainedCallsFrames(f.built); len(frames) != 12 {
		t.Fatalf("frames = %v", frames)
	}
}

func TestExplorerScanResultPages(t *testing.T) {
	recorded := loadExplorerRecording(t)
	f := newAdmittedExplorerFixture(t, recorded.Replies)
	page := func(arguments string, offset, limit, count float64, first any) {
		t.Helper()
		got := f.object(t, "explorer_scan_results", arguments)
		results := explorerList(got, "results")
		if got["offset"] != offset || got["limit"] != limit || got["count"] != count || float64(len(results)) != count {
			t.Fatalf("%s = %v", arguments, got)
		}
		if first == nil {
			if got["results"] != nil {
				t.Fatalf("%s = %v, want no results", arguments, got)
			}
		} else if results[0].(map[string]any)["addr"] != first {
			t.Fatalf("%s begins at %v, want %v", arguments, results[0], first)
		}
	}
	page("{}", 0, 100, 0, nil)
	f.start(t, `{"kind":"b509","target":8,"b509_addr_max":5}`)
	f.finished(t)
	page("", 0, 100, 6, 0.0)
	page(`{"offset":2,"limit":3}`, 2, 3, 3, 2.0)
	page(`{"offset":4,"limit":30}`, 4, 30, 2, 4.0)
	page(`{"offset":-1,"limit":-1}`, -1, 100, 6, 0.0)
	page(`{"offset":6}`, 6, 100, 0, nil)
}

func TestExplorerStatusBeforeAnyScanIsIdle(t *testing.T) {
	f := newAdmittedExplorerFixture(t, nil)
	want := decodeMethodJSON(t, `{"phase":"idle","kind":"","target":0,"source":0,"opcode":0,"started_utc":"",`+
		`"progress":{"current_group":0,"current_instance":0,"current_addr":0,"percent":0,"description":""},`+
		`"total_reads":0,"completed_reads":0}`)
	if got := f.object(t, "explorer_scan_status", "{}"); !reflect.DeepEqual(any(got), want) {
		t.Fatalf("status = %v", got)
	}
	if got := f.object(t, "explorer_scan_cancel", "{}"); got["status"] != "no_active_scan" {
		t.Fatalf("cancel = %v", got)
	}
}

func TestExplorerRefusedOperationsSendNothing(t *testing.T) {
	f := newAdmittedExplorerFixture(t, nil)
	for _, tc := range []struct{ method, arguments, code, message string }{
		{"explorer_scan_start", `{"target":0}`, explorerCodeArgument, "target address required"},
		{"explorer_scan_start", `{"target":256}`, explorerCodeArgument, "target must be 0-255"},
		{"explorer_scan_start", `{"target":21,"source":256}`, explorerCodeArgument, "source must be"},
		{"explorer_scan_start", `{"target":21,"opcode":-1}`, explorerCodeArgument, "opcode must be"},
		{"explorer_scan_start", `{"target":21,"group_min":256}`, explorerCodeArgument, "group_min must be"},
		{"explorer_scan_start", `{"target":21,"group_max":256}`, explorerCodeArgument, "group_max must be"},
		{"explorer_scan_start", `{"target":21,"instance_max":256}`, explorerCodeArgument, "instance_max must be"},
		{"explorer_scan_start", `{"target":21,"register_max":65536}`, explorerCodeArgument, "register_max must be 0-65535"},
		{"explorer_scan_start", `{"target":21,"b509_addr_min":65536}`, explorerCodeArgument, "b509_addr_min must be"},
		{"explorer_scan_start", `{"target":21,"b509_addr_max":65536}`, explorerCodeArgument, "b509_addr_max must be"},
		{"explorer_scan_start", `{"target":21,"kind":"b510"}`, explorerCodeArgument, "unknown scan kind: b510"},
		{"explorer_scan_start", `{"target":21,"opcode":13}`, explorerCodeProfile, "b524 opcode 0x0D"},
		{"explorer_scan_start", `{"target":21,"kind":"b509","opcode":2}`, explorerCodeProfile, "b509 opcode 0x02"},
		{"explorer_scan_start", `{"target":21,"source":16}`, explorerCodeSource, "requested source 0x10"},
		{"explorer_read", `{"target":21,"addr":1,"group":0,"kind":"b510"}`, explorerCodeArgument, "unknown read kind: b510"},
		{"explorer_read", `{"target":21,"addr":65536,"group":0}`, explorerCodeArgument, "addr must be"},
		{"explorer_read", `{"target":21,"addr":1,"group":256}`, explorerCodeArgument, "group must be"},
		{"explorer_read", `{"target":21,"addr":1,"group":0,"instance":256}`, explorerCodeArgument, "instance must be"},
		{"explorer_read", `{"target":21,"addr":1,"group":0,"opcode":13}`, explorerCodeProfile, "b524 opcode 0x0D"},
		{"explorer_read", `{"target":8,"addr":1,"kind":"b509","opcode":2}`, explorerCodeProfile, "b509 opcode 0x02"},
		{"explorer_read", `{"target":8,"addr":1,"kind":"b509","source":16}`, explorerCodeSource, "requested source 0x10"},
		{"explorer_identification", `{"target":256}`, explorerCodeArgument, "target must be"},
		{"explorer_identification", `{"target":8,"source":16}`, explorerCodeSource, "requested source 0x10"},
	} {
		reply := f.object(t, tc.method, tc.arguments)
		failure, _ := reply["error"].(map[string]any)
		message, _ := failure["message"].(string)
		if failure["code"] != tc.code || !strings.Contains(message, tc.message) || len(reply) != 1 {
			t.Errorf("%s %s = %v, want %s %q", tc.method, tc.arguments, reply, tc.code, tc.message)
		}
	}
	if got := f.object(t, "explorer_scan_status", "{}"); got["phase"] != explorerScanIdle {
		t.Errorf("a refused start changed the status: %v", got)
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Errorf("refused operations sent %v", frames)
	}
}

func TestExplorerMethodsWithoutAnAdmittedSourceAreUnavailable(t *testing.T) {
	f := newExplorerFixture(t, nil)
	for _, tc := range []struct{ method, arguments string }{
		{"explorer_scan_start", `{"target":21}`},
		{"explorer_read", `{"target":21,"group":0,"addr":1}`},
		{"explorer_identification", `{"target":8}`},
	} {
		reply := f.object(t, tc.method, tc.arguments)
		if explorerCode(reply) != explorerCodeSource {
			t.Errorf("%s = %v", tc.method, reply)
		}
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := f.registry.methods[tc.method](cancelled, []byte(tc.arguments)); !errors.Is(err, context.Canceled) {
			t.Errorf("%s of a cancelled caller = %v", tc.method, err)
		}
	}
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Errorf("sent %v", frames)
	}
}

func TestExplorerMethodArgumentsThatCannotBeDecoded(t *testing.T) {
	f := newAdmittedExplorerFixture(t, nil)
	refuse := func(method, arguments, name string) {
		t.Helper()
		result, err := f.registry.methods[method](context.Background(), []byte(arguments))
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s %s = %s, %v, want an error naming %q", method, arguments, result, err, name)
		}
	}
	for _, method := range explorerMethodNames {
		refuse(method, `[]`, "decode arguments")
		refuse(method, `{"other":1}`, `"other"`)
	}
	refuse("explorer_scan_start", `{}`, `"target" is required`)
	refuse("explorer_read", `{"addr":1,"group":0}`, `"target" is required`)
	refuse("explorer_read", `{"target":21,"group":0}`, `"addr" is required`)
	refuse("explorer_read", `{"target":21,"addr":1}`, `"group" is required`)
	refuse("explorer_identification", `{}`, `"target" is required`)
	if frames := retainedCallsFrames(f.built); len(frames) != 0 {
		t.Errorf("sent %v", frames)
	}
}

func TestExplorerSerialFormat(t *testing.T) {
	for input, want := range map[string]string{
		"":                                    "",
		"\x00 \xffshort\xff \x00":             "short",
		"2112345678901234567890123456":        "21-12-34-5678901234-5678-901234-56",
		"21123456789012345678901234XX":        "21-12-34-5678901234-5678-901234-XX",
		"211234567890123456789012345678extra": "21-12-34-5678901234-5678-901234-56",
		"2112345678901234567890123X567":       "2112345678901234567890123X567",
	} {
		if got := formatExplorerSerial([]byte(input)); got != want {
			t.Errorf("serial of %q = %q, want %q", input, got, want)
		}
	}
}
