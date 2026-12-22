package inventory

// Wire-level capture for the cli-v1 1.75.0 → 1.76.0 sync.
//
// 1.76.0 is documentation-only: `POST /availabilities/bulk-update` with
// `setting=pricing, dry_run: true` now cuts its `diff` listing to a BYTE budget
// rather than 100 rows, so `preview_limit` is the number of slots the listing
// actually carries and falls as the payload writes more price tiers (100 at one
// tier, 85 at two, 40 at six). Nothing a caller sends changed, the suite was
// green across the vendoring, and the spec's new paragraph ends on the only
// instruction that matters to a client: read `total_matched` / `total_changed`
// for the range, "never infer the range from the length of the listing".
//
// The table renderer did exactly that. A bulk preview's counts are SIBLINGS of
// `diff` — the class CLAUDE.md records for ticket_reissue, guest_mix_warnings
// and airbnb_guests — and the renderer walked only the diff, so `--format
// table` printed the listing and nothing else: no total, no truncation, no
// `total_changed`. On every OTHER setting it was worse, because those previews
// carry no diff at all and the render read "(no field changes)" for a preview
// whose `would_update` was 200.
//
// JSON output was never affected (it is the raw body), which is why both
// formats are asserted below: the fix must reach the table and leave the JSON
// byte-for-byte alone.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// pricingPreviewTruncated is a 1.76.0 pricing preview whose listing was cut:
// 240 departures matched, two listed. `skip_reasons` and `notes` are spelled
// `[]` because that is what PHP sends for an empty dictionary — the fixture
// says what the server does, not what the spec declares.
const pricingPreviewTruncated = `{"meta":{"request_id":"r1"},"data":{` +
	`"would_apply":true,"side_effects":[],` +
	`"total_matched":240,"would_update":240,"would_skip":0,"skip_reasons":[],"notes":[],` +
	`"total_changed":180,"preview_limit":2,"preview_truncated":true,"status":"preview",` +
	`"diff":{` +
	`"before":{"availabilities":[` +
	`{"id":"av_1","starts_at":"2026-07-01T09:00:00+02:00","fares":[{"pricing_tier_id":"pt_a","amount":9000,"is_override":false}]},` +
	`{"id":"av_2","starts_at":"2026-07-02T09:00:00+02:00","fares":[{"pricing_tier_id":"pt_a","amount":9000,"is_override":false}]}]},` +
	`"after":{"availabilities":[` +
	`{"id":"av_1","starts_at":"2026-07-01T09:00:00+02:00","changed":true,"fares":[{"pricing_tier_id":"pt_a","amount":9500,"is_override":true}]},` +
	`{"id":"av_2","starts_at":"2026-07-02T09:00:00+02:00","changed":true,"fares":[{"pricing_tier_id":"pt_a","amount":9500,"is_override":true}]}]}}}}`

var pricingPreviewArgs = []string{
	"availabilities", "bulk-update", "pricing",
	"--product-option-id", "88", "--from", "2026-07-01", "--to", "2026-08-01",
	"--fares", `[{"pricing_tier_id":"pt_a","amount":9500}]`, "--dry-run",
}

// TestWire_PricingPreviewRendersTheRangeNotJustTheListing drives a truncated
// pricing preview through table output.
//
// Value: protects=the table render of a bulk-update pricing dry run carries total_matched, total_changed and a statement that the listing was cut, and how far; fails_when=the renderer walks only diff again (or Totals stops being parsed), leaving a sample listing as the only thing an operator sees; why_new=spec 1.76.0 made the listing a byte-budgeted sample whose length varies with tier count, and no drift direction reads a sibling of diff; seam=testNewRunner+fakeServer
func TestWire_PricingPreviewRendersTheRangeNotJustTheListing(t *testing.T) {
	out, hit, err := runAgainst(t, http.StatusOK, pricingPreviewTruncated,
		append(append([]string{}, pricingPreviewArgs...), "--format", "table")...)
	if !hit {
		t.Fatal("the preview never reached the server")
	}
	if err != nil {
		t.Fatalf("the preview failed: %v", err)
	}
	for _, want := range []string{
		"matched:        240",
		"price changes:  180",
		"not refusal-aware",
		"would skip:     0", // a zero is a finding; absent and zero must stay apart
		"Listing cut: the rows above show 2 of 240 matched slot(s)",
		"never read the range from its length",
		"av_1", // the sample still renders
		"Run without --dry-run to apply.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table preview missing %q\n--- output ---\n%s", want, out)
		}
	}
	// `[]` dictionaries normalise to empty maps and must not print a heading
	// with nothing under it.
	for _, unwanted := range []string{"skip reasons:", "notes (changing anyway):", "(no field changes)"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("table preview carries %q, which this body gives no grounds for\n--- output ---\n%s", unwanted, out)
		}
	}

	// JSON is the raw body. The renderer change must not touch it: an agent
	// reads preview_limit / preview_truncated from there itself.
	outJSON, _, err := runAgainst(t, http.StatusOK, pricingPreviewTruncated,
		append(append([]string{}, pricingPreviewArgs...), "--format", "json")...)
	if err != nil {
		t.Fatalf("the JSON preview failed: %v", err)
	}
	var parsed struct {
		Data map[string]any `json:"data"`
	}
	if jerr := json.Unmarshal([]byte(outJSON), &parsed); jerr != nil {
		t.Fatalf("json output is not JSON: %q", outJSON)
	}
	if parsed.Data["preview_limit"] != float64(2) || parsed.Data["preview_truncated"] != true ||
		parsed.Data["total_matched"] != float64(240) {
		t.Errorf("JSON preview lost the counts: %v", parsed.Data)
	}
	if strings.Contains(outJSON, "Listing cut") {
		t.Errorf("table prose leaked into JSON output: %q", outJSON)
	}
}

// TestWire_PricingPreviewNotTruncatedSaysNothingAboutCutting is the other
// branch: a range short enough to list whole must not claim it was cut.
//
// Value: protects=the "Listing cut" line fires only on preview_truncated: true; fails_when=the line keys on preview_limit's presence (always sent on pricing) instead of the flag, so every pricing preview claims a cut; why_new=1.76.0 made preview_limit vary, which is exactly when a check keyed on it would look plausible; seam=testNewRunner+fakeServer
func TestWire_PricingPreviewNotTruncatedSaysNothingAboutCutting(t *testing.T) {
	body := strings.Replace(pricingPreviewTruncated, `"preview_truncated":true`, `"preview_truncated":false`, 1)
	body = strings.Replace(body, `"total_matched":240,"would_update":240`, `"total_matched":2,"would_update":2`, 1)
	out, _, err := runAgainst(t, http.StatusOK, body,
		append(append([]string{}, pricingPreviewArgs...), "--format", "table")...)
	if err != nil {
		t.Fatalf("the preview failed: %v", err)
	}
	if strings.Contains(out, "Listing cut") {
		t.Errorf("an untruncated preview claims its listing was cut\n--- output ---\n%s", out)
	}
	if !strings.Contains(out, "matched:        2") {
		t.Errorf("totals missing from an untruncated preview\n--- output ---\n%s", out)
	}
}

// TestWire_NonPricingBulkPreviewShowsCountsNotNoChanges is the setting where
// the old render was not merely incomplete but wrong. A capacity preview has
// `diff: null`, so the render said "(no field changes)" and stopped — over a
// body saying 200 departures would be written and 40 refused.
//
// Value: protects=a non-pricing bulk-update dry run renders would_update, would_skip and every skip reason, and does not say "(no field changes)"; fails_when=Totals is dropped, or the empty-diff line ignores it; why_new=the sibling-of-diff guard in CLAUDE.md was applied per key as each one appeared, and the bulk counts predate it; seam=testNewRunner+fakeServer
func TestWire_NonPricingBulkPreviewShowsCountsNotNoChanges(t *testing.T) {
	body := `{"meta":{"request_id":"r1"},"data":{"would_apply":true,"diff":null,"side_effects":[],` +
		`"total_matched":240,"would_update":200,"would_skip":40,` +
		`"skip_reasons":{"capacity_below_booked":40},"notes":[],"status":"preview"}}`

	var gotDryRun any
	var hit bool
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hit = true
		raw, _ := io.ReadAll(r.Body)
		var sent map[string]any
		_ = json.Unmarshal(raw, &sent)
		gotDryRun = sent["dry_run"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	out := runWithRunner(t, runner,
		"availabilities", "bulk-update", "capacity",
		"--product-option-id", "88", "--from", "2026-07-01", "--to", "2026-08-01",
		"--operator", "set_to", "--value", "10", "--dry-run", "--format", "table")
	if !hit {
		t.Fatal("the preview never reached the server")
	}
	if gotDryRun != true {
		t.Fatalf("dry_run on the wire = %v; a preview without it is a live bulk write", gotDryRun)
	}
	for _, want := range []string{
		"matched:        240",
		"would update:   200",
		"would skip:     40",
		"capacity_below_booked: 40",
		"read the totals below",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("capacity preview missing %q\n--- output ---\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"(no field changes)", "Listing cut", "price changes:"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("capacity preview carries %q\n--- output ---\n%s", unwanted, out)
		}
	}
}

// runWithRunner executes one command against an already-built runner and
// returns the rendered output. runAgainst's second half, for a test that needs
// its own handler to read the request body.
func runWithRunner(t *testing.T, runner *Runner, args ...string) string {
	t.Helper()
	prevShared := sharedRunner
	sharedRunner = &Runner{}
	prev := testNewRunner
	testNewRunner = func() (*Runner, error) { return runner, nil }
	t.Cleanup(func() {
		testNewRunner = prev
		sharedRunner = prevShared
	})
	buf := &bytes.Buffer{}
	root := Cmd()
	root.SetArgs(args)
	root.SetOut(buf)
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("command failed: %v", err)
	}
	return buf.String()
}
