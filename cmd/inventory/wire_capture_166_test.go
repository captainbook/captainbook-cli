package inventory

// Wire-level capture for the cli-v1 1.63.0 → 1.66.0 sync.
//
// This sync is the gift-certificate lifecycle: a voucher now carries a buyer
// and a recipient, a delivery date and a delivered-at, and a sixth status.
// Three of those four are response fields, which no drift direction in this
// repo pins — they are covered by the renderer and the cookbooks instead. The
// fourth, `deliver_at`, is a new REQUEST field, and it arrives with a rule the
// request itself settles: it requires `send_now`.
//
// So this file splits the same way the 1.60.0 and 1.63.0 files do.
//
//   - The refusal cases assert hit=false. A gate is only a gate if the request
//     does not leave.
//   - The pass-through cases assert hit=true, which is the half a drift test
//     structurally cannot see. A gate that refuses a body the server would have
//     taken makes a documented shape unreachable from the CLI, and the operator
//     has no way around it. The deliver_at/expires_at ordering is deliberately
//     in this second group: the server compares instants in a timezone the CLI
//     does not know, so the CLI does not pre-empt it.
//   - The last group covers `scheduled`, the status a cert can READ but not be
//     filtered by, because the query parameter's enum does not list it.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/captainbook/captainbook-cli/internal/api"
	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
)

// issueArgs is the required half of `gift-certificates issue`, so each case
// below carries only the flags it is actually about.
func issueArgs(extra ...string) []string {
	base := []string{"gift-certificates", "issue",
		"--available-gift-certificate-id", "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		"--recipient-email", "recipient@example.test",
		"--recipient-name", "Alex Doe",
		"--amount", "10000"}
	return append(base, extra...)
}

// -----------------------------------------------------------------------------
// 1.66.0 — deliver_at reaches the wire
// -----------------------------------------------------------------------------

// TestWire_DeliverAtReachesTheServer is the plain declared-but-unwired guard: a
// flag can exist, match the spec's type and bound, and never be put in the
// body, with every drift direction green.
//
// Both halves are asserted together because a deferred delivery is the PAIR.
// `deliver_at` arriving without `send_now` is the body the server refuses, so a
// wiring that dropped `send_now` would send exactly what the gate above it
// exists to prevent.
//
// Value: protects=--deliver-at and --send-now both reach the request body, under their spec JSON keys; fails_when=the field map loses the deliver-at entry or the flag is declared without being wired; why_new=deliver_at is new in 1.66.0 and nothing else watches the body; seam=captureReq
func TestWire_DeliverAtReachesTheServer(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{
			name: "both flags typed",
			args: issueArgs("--send-now=true", "--deliver-at", "2026-12-24"),
		},
		{
			// The gate reads the assembled body, not the flags, so a schedule
			// pushed in through --data is the same wire request.
			name: "the pair supplied through --data",
			args: issueArgs("--data", `{"send_now":true,"deliver_at":"2026-12-24"}`),
		},
		{
			// Mixed: the flag supplies one half and --data the other. The
			// overlay is what makes this worth its own case.
			name: "--send-now flag plus --data deliver_at",
			args: issueArgs("--send-now=true", "--data", `{"deliver_at":"2026-12-24"}`),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, body, hit, err := capture(t, tc.args...)
			if !hit {
				t.Fatalf("the request never reached the server: %v", err)
			}
			if got := body["deliver_at"]; got != "2026-12-24" {
				t.Errorf("deliver_at = %v, want 2026-12-24 — the schedule never reached the wire", got)
			}
			if got := body["send_now"]; got != true {
				t.Errorf("send_now = %v, want true — a deferred send with send_now missing is the 422 the pair exists to avoid", got)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// 1.66.0 — the deferred-delivery gate
// -----------------------------------------------------------------------------

// TestWire_DeliverAtWithoutSendNowNeverReachesTheServer covers the refusal.
//
// The flags read as alternatives — "deliver at the 24th" and "send now" look
// mutually exclusive — so an agent reaches for --deliver-at alone and means
// "schedule it". The server answers that with a 422 whose wording is about
// `send_now`, a field the operator never typed. Refusing here lets the message
// name the flags that were typed and say what the pair means.
//
// Value: protects=a schedule with no send_now is refused locally, before the request, naming both flags; fails_when=the gate is dropped from the issue closure or stops reading the assembled body, so the pair costs a server round trip and a 422 about a field the operator never set; why_new=deliver_at and its rule are new in 1.66.0; seam=captureReq
func TestWire_DeliverAtWithoutSendNowNeverReachesTheServer(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantWord string
	}{
		{
			name:     "--send-now omitted entirely",
			args:     issueArgs("--deliver-at", "2026-12-24"),
			wantWord: "no --send-now",
		},
		{
			name:     "--send-now explicitly false",
			args:     issueArgs("--send-now=false", "--deliver-at", "2026-12-24"),
			wantWord: "send_now: false",
		},
		{
			name:     "both supplied through --data",
			args:     issueArgs("--data", `{"send_now":false,"deliver_at":"2026-12-24"}`),
			wantWord: "send_now: false",
		},
		{
			name:     "deliver_at through --data with no send_now anywhere",
			args:     issueArgs("--data", `{"deliver_at":"2026-12-24"}`),
			wantWord: "no --send-now",
		},
		{
			// The two spellings the server's `boolean` rule accepts for false
			// besides the JSON literal. Reachable only through --data, and
			// provably false there, so the gate judges them.
			name:     "send_now as the numeric 0",
			args:     issueArgs("--data", `{"send_now":0,"deliver_at":"2026-12-24"}`),
			wantWord: "send_now: 0",
		},
		{
			name:     `send_now as the string "0"`,
			args:     issueArgs("--data", `{"send_now":"0","deliver_at":"2026-12-24"}`),
			wantWord: "send_now: 0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, hit, err := capture(t, tc.args...)
			if hit {
				t.Error("the request reached the server — the 422 is what the local gate exists to avoid")
			}
			if err == nil {
				t.Fatal("the unsendable schedule was accepted")
			}
			if !strings.Contains(err.Error(), tc.wantWord) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantWord)
			}
			// The sentence has to carry the correction, not just the refusal.
			// An operator who read --deliver-at as "instead of sending now"
			// needs to be told the two are a pair.
			if !strings.Contains(err.Error(), "requires --send-now=true") {
				t.Errorf("error = %q, want it to name the flag the schedule needs", err.Error())
			}
			if !strings.Contains(err.Error(), "2026-12-24") {
				t.Errorf("error = %q, want it to quote the date that was scheduled", err.Error())
			}
			var ee *api.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("want *api.ExitError so the shell sees a validation exit, got %T", err)
			}
			if ee.Code != api.ExitValidation {
				t.Errorf("exit code = %d, want %d (validation)", ee.Code, api.ExitValidation)
			}
		})
	}
}

// TestWire_DeliverAtTheGateCannotJudgeStillReachesTheServer is the mirror
// image, and the half that keeps the gate honest.
//
// Every case here is a body the CLI must pass on: either there is no schedule
// at all, or the truth of `send_now` is something only the server's own
// coercion settles. The last case is the deliberate non-gate — the ordering of
// `deliver_at` against `expires_at` — and it is pinned here so that a later
// "while we're at it" gate has to delete an assertion that says why not.
//
// Value: protects=the deferred-delivery gate refuses only what it can prove, so an empty or null deliver_at, an unjudgeable send_now and a deliver_at past expires_at all still reach the server; fails_when=the gate starts treating a non-string deliver_at as a schedule, judges send_now spellings outside the server's boolean rule, or grows a local deliver_at/expires_at comparison the CLI cannot do in the server's timezone; why_new=the new gate's pass-through arms had no coverage; seam=captureReq; no_claim=says nothing about what the server answers for these bodies
func TestWire_DeliverAtTheGateCannotJudgeStillReachesTheServer(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{
			// No schedule: the server's own `empty($deliverAt)` returns early
			// and refuses nothing, so neither may the CLI.
			name: "deliver_at null through --data",
			args: issueArgs("--data", `{"deliver_at":null}`),
		},
		{
			name: "deliver_at empty through --data",
			args: issueArgs("--data", `{"deliver_at":""}`),
		},
		{
			// `--deliver-at ""` is a typed flag carrying an empty value, which
			// on a mutation is a legitimate "no value" rather than a filter
			// mistake. It must read as no schedule, not as one with no sender.
			name: "--deliver-at given an empty value",
			args: issueArgs("--deliver-at", ""),
		},
		{
			// Not a string: the server's `date` rule names a malformed value
			// better than this gate could, and inventing a second vocabulary
			// for it is the mistake the composed gates are written to avoid.
			name: "deliver_at as a number",
			args: issueArgs("--data", `{"deliver_at":20261224}`),
		},
		{
			// "1" and 1 both pass the server's `boolean` rule and both read
			// TRUE through $request->boolean(). Refusing either would make a
			// legal MCP-shaped body unreachable from the CLI.
			name: "send_now as the string 1",
			args: issueArgs("--data", `{"send_now":"1","deliver_at":"2026-12-24"}`),
		},
		{
			name: "send_now as the numeric 1",
			args: issueArgs("--data", `{"send_now":1,"deliver_at":"2026-12-24"}`),
		},
		{
			// Outside the six spellings the `boolean` rule accepts. The server
			// refuses it on the rule itself, with a better message than a gate
			// guessing at PHP's coercion.
			name: "send_now as a word the boolean rule does not take",
			args: issueArgs("--data", `{"send_now":"yes","deliver_at":"2026-12-24"}`),
		},
		{
			// THE DELIBERATE NON-GATE. The server compares the two as instants
			// parsed in the app timezone; the CLI knows neither that timezone
			// nor how Carbon reads a bare date, so a local comparison could
			// refuse a pair hours apart that the server would have taken.
			name: "a delivery scheduled after expires_at",
			args: issueArgs("--send-now=true", "--deliver-at", "2026-12-25",
				"--expires-at", "2026-12-01T00:00:00Z"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, hit, err := capture(t, tc.args...)
			if !hit {
				t.Errorf("the CLI refused a body only the server can judge: %v", err)
			}
		})
	}
}

// TestGiftCerts_SendNowIsProvablyFalse pins the gate's one judgement call
// directly, because the wire tests reach it only through bodies.
//
// The set is not "falsy in Go" and not "falsy in PHP": it is the subset of the
// six spellings the server's `boolean` rule accepts that are false. Anything
// else — a float, a word, an object — fails that rule on its own terms, so the
// honest answer here is "cannot say", which travels to the server.
//
// Value: protects=the gate calls false only the spellings the server's boolean rule accepts as false; fails_when=the predicate is widened to Go-style truthiness (a 0.0 or an empty object reading as false) and starts refusing requests the server judges differently; why_new=the wire tests exercise it only through assembled bodies; seam=none
func TestGiftCerts_SendNowIsProvablyFalse(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want bool
	}{
		{name: "absent", in: nil, want: true},
		{name: "json false", in: false, want: true},
		{name: "numeric 0", in: json.Number("0"), want: true},
		{name: `string "0"`, in: "0", want: true},
		{name: "json true", in: true, want: false},
		{name: "numeric 1", in: json.Number("1"), want: false},
		{name: `string "1"`, in: "1", want: false},
		{name: `string "false" fails the boolean rule, not this gate`, in: "false", want: false},
		{name: "a float the boolean rule rejects", in: json.Number("0.0"), want: false},
		{name: "an object is not a boolean at all", in: map[string]any{}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sendNowIsProvablyFalse(tc.in); got != tc.want {
				t.Errorf("sendNowIsProvablyFalse(%#v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestAudit_RefusedDeferredDeliveryRecordsTheJudgedBody covers what the audit
// file holds for a call that never happened.
//
// A locally refused mutation is the one case where the audit row is the ONLY
// record: there is no server log of it anywhere. The row has to say the CLI
// made the decision (`CLIENT_REFUSED`, not a missing error_code that reads as a
// transport failure) and has to carry the schedule that was refused, since
// `deliver_at` is the field the operator will ask about.
//
// Value: protects=a locally refused deferred delivery still writes an audit row, marked CLIENT_REFUSED, carrying the deliver_at that was judged and hashing the ASSEMBLED body rather than the raw --data; fails_when=the issue closure returns the refusal without its WireBody, or deliver-at is dropped from ForensicFields, leaving the only record of the attempt silent about what was scheduled; why_new=the gate is new and no row shape was pinned for it; seam=testNewRunner+fakeServer
func TestAudit_RefusedDeferredDeliveryRecordsTheJudgedBody(t *testing.T) {
	var hit bool
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hit = true
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{},"meta":{"request_id":"r1"}}`))
	})

	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	logger, err := invpkg.NewFileLogger(auditPath)
	if err != nil {
		t.Fatalf("new audit logger: %v", err)
	}
	runner.AuditLogger = logger

	prevShared := sharedRunner
	sharedRunner = &Runner{}
	prev := testNewRunner
	testNewRunner = func() (*Runner, error) { return runner, nil }
	t.Cleanup(func() {
		testNewRunner = prev
		sharedRunner = prevShared
	})

	// --data alongside the flags on purpose: it makes the RAW body and the
	// ASSEMBLED body different documents, which is the only way the digest
	// assertion below can tell them apart.
	root := Cmd()
	root.SetArgs(issueArgs("--deliver-at", "2026-12-24",
		"--data", `{"sender_message":"happy birthday"}`))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil {
		t.Fatal("the unsendable schedule was accepted")
	}

	if hit {
		t.Error("the request reached the server")
	}

	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	line := strings.TrimSpace(string(raw))
	if line == "" {
		t.Fatal("audit log is empty: a refused mutation wrote no row, so nothing records the attempt")
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(line), &row); err != nil {
		t.Fatalf("audit row is not JSON: %q", line)
	}
	if got := row["error_code"]; got != "CLIENT_REFUSED" {
		t.Errorf("error_code = %v, want CLIENT_REFUSED — a blank one reads as a transport failure", got)
	}
	if got := row["command"]; got != "POST /gift-certs/issued" {
		t.Errorf("command = %v, want POST /gift-certs/issued", got)
	}
	forensic, _ := row["forensic_summary"].(map[string]any)
	if got := forensic["deliver-at"]; got != "2026-12-24" {
		t.Errorf("forensic_summary deliver-at = %v, want the schedule that was refused", got)
	}
	// send-now was never typed, so it must be ABSENT rather than recorded as
	// false: the row says what the operator did, and "did not pass the flag"
	// is the finding.
	if _, ok := forensic["send-now"]; ok {
		t.Errorf("forensic_summary carries send-now %v for a flag that was never typed", forensic["send-now"])
	}
	// The digest has to be of the body the GATE JUDGED, not of the raw --data
	// runMutation falls back to when a closure returns no result. A nonempty
	// check cannot tell those apart: the fallback digest is nonempty too (it is
	// the digest of the --data bytes, or of nothing at all when there are
	// none), so the only assertion with a regression behind it is the exact
	// value.
	wantBody, err := json.Marshal(map[string]any{
		"available_gift_certificate_id": "6ba7b810-9dad-11d1-80b4-00c04fd430c8",
		"recipient_email":               "recipient@example.test",
		"recipient_name":                "Alex Doe",
		"amount":                        10000,
		"sender_message":                "happy birthday",
		"deliver_at":                    "2026-12-24",
	})
	if err != nil {
		t.Fatalf("marshal the expected assembled body: %v", err)
	}
	got, _ := row["body_sha256"].(string)
	if want := sha256Hex(wantBody); got != want {
		if got == sha256Hex([]byte(`{"sender_message":"happy birthday"}`)) {
			t.Fatalf("body_sha256 is the digest of the raw --data: the refusal lost its WireBody " +
				"and the row records the fragment the operator typed rather than the document the " +
				"gate judged")
		}
		t.Errorf("body_sha256 = %q, want %q (the digest of the assembled body)", got, want)
	}
}

// -----------------------------------------------------------------------------
// 1.66.0 — `scheduled` reads but does not filter
// -----------------------------------------------------------------------------

// TestWire_StatusScheduledNeverReachesTheServer covers the asymmetry 1.66.0
// shipped: the GiftCertificate schema's status enum gained `scheduled`, and the
// list endpoint's `status` query parameter did NOT.
//
// That is the trap, and it is a reasonable mistake: an agent reads
// "status": "scheduled" off a list and narrows by it. The server answers 422.
// The enum gate that reads the leading run of the flag's description refuses it
// locally instead — this test pins that the description's run was not "helpfully"
// widened to the six states the response can carry.
//
// Value: protects=--status scheduled is refused locally against the five filterable states; fails_when=scheduled is added to the status flag's leading enum run, which would send a value the query parameter does not accept and turn a local refusal into a 422; why_new=scheduled is new in 1.66.0 and exists only on the response side; seam=captureReq
func TestWire_StatusScheduledNeverReachesTheServer(t *testing.T) {
	_, _, hit, err := capture(t, "gift-certificates", "list-issued", "--status", "scheduled")
	if hit {
		t.Error("the request reached the server — the query parameter's enum has no scheduled, so this is a 422")
	}
	if err == nil {
		t.Fatal("--status scheduled was accepted")
	}
	for _, want := range []string{"scheduled", "active", "redeemed", "partial", "void", "expired"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), want)
		}
	}
}

// TestWire_FilterableStatusesStillReachTheServer is the mirror: the five states
// the parameter does document still go out, so the test above cannot pass by
// the flag refusing everything.
//
// Value: protects=each documented status value reaches the server as the status query parameter; fails_when=the enum gate narrows further, or the status flag stops being wired to the query; why_new=the refusal above needs its negative case; seam=captureReq
func TestWire_FilterableStatusesStillReachTheServer(t *testing.T) {
	for _, status := range []string{"active", "redeemed", "partial", "void", "expired"} {
		t.Run(status, func(t *testing.T) {
			q, _, hit, err := capture(t, "gift-certificates", "list-issued", "--status", status)
			if !hit {
				t.Fatalf("a documented status was refused: %v", err)
			}
			if got := q.Get("status"); got != status {
				t.Errorf("status query = %q, want %q", got, status)
			}
		})
	}
}
