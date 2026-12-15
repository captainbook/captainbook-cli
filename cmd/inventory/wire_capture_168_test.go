package inventory

// Wire-level capture for the cli-v1 1.66.0 → 1.68.0 sync.
//
// This sync is unusual for this file series: nothing a caller SENDS changed.
// 1.67.0 is documentation-only and 1.68.0 moves one refusal earlier in the
// server's own pipeline, so there is no new field, flag, bound or enum to pin,
// and the whole suite stayed green across the vendoring — which is exactly the
// blind spot CLAUDE.md records. A drift test reads declarations; a behaviour
// that only exists in the pairing of a REQUEST SHAPE with a RESPONSE STATUS is
// invisible to every direction of the biconditional.
//
// What 1.68.0 makes newly reachable is that pairing. `POST /bookings` with
// `dry_run: true` could not answer `409 DEPARTURE_NOT_BOOKABLE` before — a
// per-group party with nobody in the primary pricing category previewed `200`
// with `would_apply: true` and was refused on the commit — so no test in this
// repo has ever driven a refusal through the dry-run path. Two things have to
// hold on it and neither is asserted anywhere else:
//
//   - The preview must report the refusal. A dry run's success path renders a
//     diff envelope, and a dry-run-specific response path that read `data`
//     without consulting the status would print "would apply" for a booking the
//     server just refused. That is the failure mode the server-side fix exists
//     to remove, and re-introducing it on the client would be indistinguishable
//     to an operator reading a card.
//   - The server's own message must survive. `error.message` names the pricing
//     category to add, and the spec is explicit that it is "the only thing that
//     separates this from the four above" — the other four causes of this code
//     carry no such hint. A refusal rendered without it says a booking is
//     impossible and does not say what to change.
//
// The requests themselves are asserted to ARRIVE, both on the preview and on
// the commit. That is the mirror-image assertion this repo keeps for a rule it
// deliberately does not pre-empt: the CLI cannot see a product's pricing mode
// or which of its categories is primary from a `--guests` object, so a local
// gate here could only refuse parties the server would have taken. Same
// reasoning as `--deliver-at` against `--expires-at` (1.66.0) and
// `workflows steps create --parent-step-id`.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
)

// primaryCategoryRefusal is the body the server answers a per-group party with
// no primary-category guest. The message is the server's shape: a sentence
// naming the category to add.
const primaryCategoryRefusal = `{"meta":{"request_id":"r1"},"error":{` +
	`"code":"DEPARTURE_NOT_BOOKABLE",` +
	`"message":"This departure is priced per group and needs at least one guest in the Driver category.",` +
	`"retriable":false}}`

// TestWire_DepartureNotBookableOnADryRunIsARefusal drives the 409 through both
// halves of the preview/commit pair 1.68.0 brought into line.
//
// The dry-run case is the new one. The commit case is here as the control: it
// is the path that has always refused, so if the two diverge the difference is
// the dry run's, which is the whole question.
//
// Value: protects=a 409 DEPARTURE_NOT_BOOKABLE on a dry-run POST /bookings is surfaced as a refusal carrying the server's message, and the preview request still reaches the wire; fails_when=a dry-run response path renders data without checking the status, or the primary-category rule gets a local gate the CLI cannot evaluate correctly; why_new=the status/dry_run pairing is reachable only from spec 1.68.0, so no test has ever driven a refusal through the preview path; seam=testNewRunner+fakeServer
func TestWire_DepartureNotBookableOnADryRunIsARefusal(t *testing.T) {
	const key = "01a1c127-6473-78d1-bae6-0de5abd05564"

	cases := []struct {
		name       string
		extra      []string
		wantDryRun bool
	}{
		{
			// The party is two guests in category 31 — a secondary category on
			// a per-group product, with the price sitting on the primary the
			// mix omits.
			name:       "preview",
			extra:      []string{"--guests", `{"31":2}`, "--idempotency-key", key, "--dry-run"},
			wantDryRun: true,
		},
		{
			name:       "commit",
			extra:      []string{"--guests", `{"31":2}`, "--idempotency-key", key},
			wantDryRun: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hit bool
			var gotBody []byte
			_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
				hit = true
				if r.Body != nil {
					gotBody, _ = io.ReadAll(r.Body)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(primaryCategoryRefusal))
			})

			// The buffer goes on the COMMAND, not on the runner: bindCommands
			// overwrites runner.Out with cmd.OutOrStdout() on every invocation,
			// so a buffer attached to the runner alone can never receive a
			// rendered result and the assertion below would pass vacuously.
			out := &bytes.Buffer{}

			prevShared := sharedRunner
			sharedRunner = &Runner{}
			prev := testNewRunner
			testNewRunner = func() (*Runner, error) { return runner, nil }
			t.Cleanup(func() {
				testNewRunner = prev
				sharedRunner = prevShared
			})

			root := Cmd()
			root.SetArgs(createArgs(tc.extra...))
			root.SetOut(out)
			root.SetErr(&bytes.Buffer{})
			err := root.Execute()

			// 1. The request left. A local gate on the guest mix would make a
			//    legal party unbookable from the CLI with no way around it.
			if !hit {
				t.Fatal("the request never reached the server: the CLI refused a guest mix " +
					"locally, and it cannot know which pricing category is primary")
			}
			var body map[string]any
			if jerr := json.Unmarshal(gotBody, &body); jerr != nil {
				t.Fatalf("server received a body that is not JSON: %q", gotBody)
			}
			if got, ok := body["dry_run"].(bool); ok != tc.wantDryRun || got != tc.wantDryRun {
				t.Errorf("request body dry_run = %v (present=%v), want %v — the case is about "+
					"the %s path and must exercise it", body["dry_run"], ok, tc.wantDryRun, tc.name)
			}

			// 2. The refusal is reported as one.
			if err == nil {
				t.Fatal("a 409 DEPARTURE_NOT_BOOKABLE was reported as success — on a dry run " +
					"that means an operator is handed a card for a booking the commit refuses")
			}

			// 3. Nothing was rendered as an applicable preview.
			if got := out.String(); strings.Contains(got, "would_apply") || strings.Contains(got, "diff") {
				t.Errorf("a refused call still rendered a diff envelope: %q", got)
			}

			// 4. The server's sentence survives, because it is the only thing
			//    that names the category to add.
			um, ok := err.(invpkg.UserMessenger)
			if !ok {
				t.Fatalf("%T does not implement UserMessenger, so cmd/root.go cannot render it", err)
			}
			msg := um.UserMessage()
			if !strings.Contains(msg, "Driver category") {
				t.Errorf("UserMessage() = %q, want it to carry the server's own message — "+
					"the four other causes of this code carry no category, so dropping it "+
					"leaves the operator with a refusal and no remedy", msg)
			}

			// 5. The key advice rides along on the preview too. The spec is
			//    explicit that this refusal RELEASES its key on both halves,
			//    and the habit the rest of the surface teaches — mint a fresh
			//    key and retry — is exactly wrong here.
			if !strings.Contains(msg, key) || !strings.Contains(msg, "--idempotency-key") {
				t.Errorf("UserMessage() = %q, want it to name the released key and the flag "+
					"that passes it back", msg)
			}
		})
	}
}

// TestAudit_DryRunDepartureNotBookableRecordsTheCodeAndThePreview pins the row
// the audit file keeps for the refusal above.
//
// `skills/index.md` tells an agent to read `error_code` to recover WHICH
// refusal it hit and whether the idempotency key may be reused, and
// TestErrorCode_CoversEveryRegisteredCode pins that mapping for every code in
// the catalogue — but from a hand-built error, not through the real path. The
// gap this closes is `dry_run`: the row is the only record that distinguishes a
// refused PREVIEW from a refused booking attempt, and on a key-releasing 409
// that distinction is what tells a later reader whether anything was ever
// attempted against the departure.
//
// Value: protects=a server-refused dry run writes an audit row carrying error_code DEPARTURE_NOT_BOOKABLE, dry_run true and the 409; fails_when=the preview path stops recording dry_run, or a registered code loses its errorCode() case and the row goes silent about which refusal occurred; why_new=the existing code-catalogue test builds the error by hand and no row shape was pinned for a refused preview; seam=testNewRunner+fakeServer
func TestAudit_DryRunDepartureNotBookableRecordsTheCodeAndThePreview(t *testing.T) {
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(primaryCategoryRefusal))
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

	root := Cmd()
	root.SetArgs(createArgs("--guests", `{"31":2}`, "--dry-run"))
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil {
		t.Fatal("the refused preview was reported as success")
	}

	raw, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	line := strings.TrimSpace(string(raw))
	if line == "" {
		t.Fatal("audit log is empty: a refused preview wrote no row")
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(line), &row); err != nil {
		t.Fatalf("audit row is not JSON: %q", line)
	}
	if got := row["error_code"]; got != "DEPARTURE_NOT_BOOKABLE" {
		t.Errorf("error_code = %v, want DEPARTURE_NOT_BOOKABLE — error_code is omitempty, so a "+
			"missing errorCode() case removes the field rather than blanking it, and the row "+
			"stops saying which refusal occurred", got)
	}
	if got, ok := row["dry_run"].(bool); !ok || !got {
		t.Errorf("dry_run = %v, want true — the row is the only record that this was a preview "+
			"rather than an attempt on the departure", row["dry_run"])
	}
	if got, ok := row["status"].(float64); !ok || int(got) != http.StatusConflict {
		t.Errorf("status = %v, want 409", row["status"])
	}
	if got := row["command"]; got != "POST /bookings" {
		t.Errorf("command = %v, want POST /bookings", got)
	}
}
