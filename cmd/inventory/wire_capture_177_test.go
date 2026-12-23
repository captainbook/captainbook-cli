package inventory

// Wire-level capture for the cli-v1 1.76.0 → 1.77.0 sync.
//
// 1.77.0 adds one trigger, `inbound_message_received`, and changes what three
// reads return. The enum drift test catches the missing token; two things it
// cannot see are pinned here:
//
//   - `config.channels` has three states with three meanings. Absent is "every
//     channel, including future ones", a list is "only these", and an EMPTY list
//     is a 422. `config` is free-form in the spec, so nothing else notices a body
//     builder that drops the empty list and turns a refusal into the broadest
//     possible rule.
//   - A run the caller may not read comes back 200 with `redacted: true` and a
//     null `error_message`. The marker is the only thing separating "withheld"
//     from "the step failed and recorded no reason", so it has to survive every
//     output format, `table` (the default for a read) above all.

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TestWire_InboundMessageTriggerChannels covers the three states of `channels`.
//
// Value: protects=inbound_message_received passes the enum gate and channels reaches the server exactly as typed, with absent and empty kept apart; fails_when=the token leaves the flag's enum run, or the body builder drops an empty list or invents a config; why_new=config is free-form so no drift direction reads channels, and absent vs empty is the difference between every channel and a 422; seam=capture
func TestWire_InboundMessageTriggerChannels(t *testing.T) {
	cases := []struct {
		name   string
		config string // "" = flag not passed
		want   any    // expected body["config"]; nil = key absent
	}{
		{"omitted hears every channel", "", nil},
		{"one channel", `{"channels":["airbnb"]}`, map[string]any{"channels": []any{"airbnb"}}},
		{"both channels", `{"channels":["whatsapp","airbnb"]}`, map[string]any{"channels": []any{"whatsapp", "airbnb"}}},
		{"empty list stays an empty list", `{"channels":[]}`, map[string]any{"channels": []any{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"workflows", "trigger", "create", "wf_1", "--action-type", "inbound_message_received"}
			if tc.config != "" {
				args = append(args, "--config", tc.config)
			}
			_, body, hit, err := capture(t, args...)
			if !hit {
				t.Fatalf("refused before the request: %v", err)
			}
			if body["action_type"] != "inbound_message_received" {
				t.Errorf("action_type = %#v (body: %v)", body["action_type"], body)
			}
			got, present := body["config"]
			if tc.want == nil {
				if present {
					t.Errorf("config = %#v was sent for an omitted --config", got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("config = %#v, want %#v", got, tc.want)
			}
		})
	}
}

const (
	redactedContext = `{"redacted":true,"message":{"channel":"airbnb","id":"9001"},"conversation":{"channel":"airbnb","id":"77"}}`

	redactedLog = `{"id":5,"execution_id":41,"step_id":12,"status":"failed",` +
		`"input_data":` + redactedContext + `,"output_data":{"redacted":true},"error_message":null,` +
		`"exception_type":null,"credits_cost":1,"executed_at":"2026-12-22T12:00:00+00:00",` +
		`"created_at":"2026-12-22T12:00:00+00:00"}`

	redactedExecution = `"id":41,"workflow_id":"wf_1","status":"failed","fail_reason":null,"credits_cost":1,` +
		`"trigger_data":` + redactedContext
)

// TestWire_RedactedRunKeepsItsMarker drives the three reads 1.77.0 changed.
//
// Value: protects=redacted:true and the message id reach the operator from list, get and logs in json, table and csv; fails_when=a renderer drops or flattens nested objects, leaving a failed step with a blank error and no sign it was withheld; why_new=the response is a 200 with declared fields, so no drift direction and no status pairing can see it; seam=testNewRunner+fakeServer
func TestWire_RedactedRunKeepsItsMarker(t *testing.T) {
	cases := []struct {
		name string
		data string
		args []string
		// markers is how many redacted objects the body carries; every one
		// must render.
		markers int
	}{
		{"list", `[{` + redactedExecution + `}]`, []string{"workflow-executions", "list"}, 1},
		{"get", `{` + redactedExecution + `,"failed_log":` + redactedLog + `}`, []string{"workflow-executions", "get", "41"}, 3},
		{"logs", `[` + redactedLog + `]`, []string{"workflow-executions", "logs", "41"}, 2},
	}
	for _, tc := range cases {
		for _, format := range []string{"json", "table", "csv"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				out, hit, err := runAgainst(t, http.StatusOK,
					`{"meta":{"request_id":"r1"},"data":`+tc.data+`}`,
					append(append([]string{}, tc.args...), "--format", format)...)
				if !hit {
					t.Fatal("the read never reached the server")
				}
				if err != nil {
					t.Fatalf("a redacted run failed to render: %v", err)
				}
				if got := strings.Count(out, "redacted"); got != tc.markers {
					t.Errorf("output carries %d redacted markers, want %d\n--- output ---\n%s", got, tc.markers, out)
				}
				if !strings.Contains(out, "9001") {
					t.Errorf("the message id did not survive\n--- output ---\n%s", out)
				}
			})
		}
	}
}
