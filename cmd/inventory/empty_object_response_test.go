package inventory

// End-to-end cover for the PHP empty-dictionary response shape, driven through
// the REAL registered command tree.
//
// The bug these pin: `availabilities bulk-update <setting> … --dry-run` returned
// 200 with a complete preview and the CLI printed nothing but
//
//	json: cannot unmarshal array into Go struct field .data.skip_reasons of type map[string]int
//
// PHP has one type for a list and a dictionary, so an empty associative array
// serialises as `[]`; the spec declares `skip_reasons` and `notes`
// `type: object`; oapi-codegen types them `map[string]int`; and the generated
// `Parse…Response` returns `(nil, err)` on that unmarshal, discarding the status
// and the body with it. The commit path was unaffected — the 202 schema declares
// neither field — so the only broken half was the preview an operator runs
// BEFORE approving a bulk write.
//
// Why these live here and not only in internal/inventory: that package proves
// the bytes get rewritten, which is necessary and not sufficient. The rewrite
// has to be installed in the chain the production Runner builds, and the thing
// an operator actually lost was the rendered preview, several layers above the
// round-tripper. A unit test on normalizeEmptyObjects passes just as happily
// with the layer wired nowhere.

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// runTree drives the registered tree against a stub server and returns what
// reached stdout, stderr and the caller.
func runTree(t *testing.T, handler http.HandlerFunc, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	_, runner := fakeServer(t, handler)

	prevShared := sharedRunner
	sharedRunner = &Runner{}
	prevNew := testNewRunner
	testNewRunner = func() (*Runner, error) { return runner, nil }
	t.Cleanup(func() {
		testNewRunner = prevNew
		sharedRunner = prevShared
	})

	var out, errBuf bytes.Buffer
	root := Cmd()
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errBuf)
	err = root.Execute()
	// The runner writes the rendered body to its own Out, which the tree points
	// at cmd.OutOrStdout(); read both so a change in that wiring shows up as a
	// failure here rather than as a silently empty assertion.
	if b, ok := runner.Out.(*bytes.Buffer); ok && b != &out {
		out.Write(b.Bytes())
	}
	if b, ok := runner.Err.(*bytes.Buffer); ok && b != &errBuf {
		errBuf.Write(b.Bytes())
	}
	return out.String(), errBuf.String(), err
}

// jsonHandler answers every request with one canned body and status.
func jsonHandler(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// TestWire_BulkUpdateDryRunEmptyDictionaries is the reported bug, end to end and
// for all five settings.
//
// All five are covered rather than the two in the report because they share one
// Run closure and one response schema: a fix that reached `capacity` and
// `pricing` reaches the other three, and asserting that is cheaper than
// explaining later why only two were checked.
func TestWire_BulkUpdateDryRunEmptyDictionaries(t *testing.T) {
	// The shape the server actually sends: both dictionaries empty, spelled the
	// way PHP spells them.
	const body = `{"data":{"would_apply":true,"total_matched":31,"would_update":31,` +
		`"would_skip":0,"skip_reasons":[],"notes":[]},"meta":{"request_id":"r1"}}`

	cases := []struct {
		setting string
		args    []string
	}{
		{"capacity", []string{"--operator", "set_to", "--value", "10"}},
		{"booking-status", []string{"--is-bookable=false"}},
		{"pricing", []string{"--fares", `[{"pricing_tier_id":"pt_1","amount":13000}]`}},
		{"start-time", []string{"--start-time", "09:30", "--end-time", "17:00"}},
		{"end-time", []string{"--start-time", "09:30", "--end-time", "17:00"}},
	}

	for _, tc := range cases {
		t.Run(tc.setting, func(t *testing.T) {
			args := append([]string{"availabilities", "bulk-update", tc.setting,
				"--availability-ids", "101,102", "--dry-run"}, tc.args...)
			stdout, _, err := runTree(t, jsonHandler(http.StatusOK, body), args...)
			if err != nil {
				t.Fatalf("dry-run failed: %v", err)
			}
			// The counts are the whole point of a preview. Asserting only that
			// err is nil would pass for a command that printed nothing.
			for _, want := range []string{"total_matched", "31", "would_apply"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("preview is missing %q\nstdout: %s", want, stdout)
				}
			}
		})
	}
}

// TestWire_BulkUpdateDryRunRejectsNothingWhenDictionariesArePopulated is the
// other side of the same response: a preview that REFUSES rows still decodes,
// and the per-reason counts survive. Without this the suite could not tell a
// working rewrite from one that replaced every dictionary with `{}`.
func TestWire_BulkUpdateDryRunRejectsNothingWhenDictionariesArePopulated(t *testing.T) {
	const body = `{"data":{"would_apply":true,"total_matched":31,"would_update":29,` +
		`"would_skip":2,"skip_reasons":{"has_active_bookings":2},` +
		`"notes":{"has_live_bookings":7}},"meta":{"request_id":"r1"}}`

	stdout, _, err := runTree(t, jsonHandler(http.StatusOK, body),
		"availabilities", "bulk-update", "capacity",
		"--availability-ids", "101", "--operator", "set_to", "--value", "10", "--dry-run")
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	for _, want := range []string{"has_active_bookings", "has_live_bookings", "7"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("preview is missing %q\nstdout: %s", want, stdout)
		}
	}
}

// TestWire_BulkUpdateCommitStillWorks guards the half that was never broken. The
// 202 schema declares neither dictionary, so a rewrite that somehow mangled a
// commit response would be a regression introduced by the fix itself.
func TestWire_BulkUpdateCommitStillWorks(t *testing.T) {
	const body = `{"data":{"bulk_update_id":"bu_7","total_matched":31,"status":"queued"},` +
		`"meta":{"request_id":"r1"}}`

	stdout, stderr, err := runTree(t, jsonHandler(http.StatusAccepted, body),
		"availabilities", "bulk-update", "capacity",
		"--availability-ids", "101", "--operator", "set_to", "--value", "10")
	if err != nil {
		t.Fatalf("commit failed: %v", err)
	}
	if !strings.Contains(stdout, "bu_7") {
		t.Errorf("commit body missing bulk_update_id\nstdout: %s", stdout)
	}
	if !strings.Contains(stderr, "BULK_UPDATE_ACCEPTED bulk_update_id=bu_7") {
		t.Errorf("async side-channel signal missing\nstderr: %s", stderr)
	}
}

// TestWire_RefusalWithEmptyDetailsKeepsTheServerSentence is the error-envelope
// half, and it is the worse one: `error.details` is `additionalProperties: true`
// on EVERY refusal the spec declares, so one `"details": []` replaced the
// server's sentence with a JSON type error on any endpoint at all. A validation
// refusal naming the offending field printed
// `json: cannot unmarshal array into Go struct field Error.error.details of type
// map[string]interface {}` instead.
func TestWire_RefusalWithEmptyDetailsKeepsTheServerSentence(t *testing.T) {
	const body = `{"error":{"code":"VALIDATION_ERROR",` +
		`"message":"The capacity must be at least 0.","details":[]},` +
		`"meta":{"request_id":"r1"}}`

	_, _, err := runTree(t, jsonHandler(http.StatusUnprocessableEntity, body),
		"availabilities", "bulk-update", "capacity",
		"--availability-ids", "101", "--operator", "set_to", "--value", "10")
	if err == nil {
		t.Fatal("expected the 422 to surface as an error")
	}
	if !strings.Contains(err.Error(), "The capacity must be at least 0.") {
		t.Errorf("the server's sentence was lost: %v", err)
	}
	if strings.Contains(err.Error(), "cannot unmarshal") {
		t.Errorf("a JSON type error reached the user instead of the refusal: %v", err)
	}
}

// TestWire_DryRunDiffWithEmptyBeforeStillRenders covers the SILENT variant.
//
// Every case above fails loudly. `diff.before` does not: tryParseDiffEnvelope
// returns (nil, false) when the envelope will not decode, so a preview whose
// `before` arrived as `[]` rendered nothing, exited 0, and reported no error —
// an operator asking "what will this change?" got silence and no reason to
// distrust it.
func TestWire_DryRunDiffWithEmptyBeforeStillRenders(t *testing.T) {
	const body = `{"data":{"would_apply":true,"diff":{"before":[],"after":{"capacity":10}}},` +
		`"meta":{"request_id":"r1"}}`

	_, runner := fakeServer(t, jsonHandler(http.StatusOK, body))
	prevShared := sharedRunner
	sharedRunner = &Runner{}
	prevNew := testNewRunner
	testNewRunner = func() (*Runner, error) { return runner, nil }
	t.Cleanup(func() {
		testNewRunner = prevNew
		sharedRunner = prevShared
	})

	var out bytes.Buffer
	root := Cmd()
	// Table format is the path that walks the diff; JSON mode dumps the body and
	// would pass without the envelope ever being parsed.
	root.SetArgs([]string{"--format", "table",
		"availabilities", "bulk-update", "capacity",
		"--availability-ids", "101", "--operator", "set_to", "--value", "10", "--dry-run"})
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if !strings.Contains(out.String(), "capacity") {
		t.Errorf("the diff rendered nothing; the field being added is invisible\nstdout: %s", out.String())
	}
}
