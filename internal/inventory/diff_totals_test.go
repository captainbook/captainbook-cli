package inventory

import (
	"bytes"
	"strings"
	"testing"
)

// TestParseBulkTotals_ShapesItMustSurvive pins the decode contract the render
// relies on: counts are read separately from the envelope, so a count block
// that does not decode is DROPPED rather than failing the diff, and a body that
// carries none of them yields nil, which keeps "(no field changes)" on every
// non-bulk preview exactly as it was.
//
// Value: protects=ParseBulkTotals returns nil for a body with no counts and for one whose counts do not decode, and keeps a zero apart from absence; fails_when=the counts are folded into DiffEnvelope's own decode (a non-map data.notes elsewhere then discards the whole diff), or empty() treats a zero as absent; why_new=Totals is the first DiffEnvelope sibling decoded on its own; seam=pure function
func TestParseBulkTotals_ShapesItMustSurvive(t *testing.T) {
	if got := ParseBulkTotals([]byte(`{"data":{"would_apply":true,"diff":{"before":{"a":1},"after":{"a":2}}}}`)); got != nil {
		t.Errorf("no counts in the body; want nil, got %+v", got)
	}
	if got := ParseBulkTotals([]byte(`{"data":{"total_matched":3,"notes":"free text"}}`)); got != nil {
		t.Errorf("notes is not a dictionary here; want the block dropped, got %+v", got)
	}
	got := ParseBulkTotals([]byte(`{"data":{"would_skip":0}}`))
	if got == nil || got.WouldSkip == nil || *got.WouldSkip != 0 {
		t.Fatalf("would_skip: 0 must survive as a zero, got %+v", got)
	}
}

// TestRenderDiff_TotalsTruncatedWithoutALimit covers the one branch the wire
// tests cannot reach with a server-shaped body: preview_truncated true with no
// preview_limit beside it. The line must still say the listing was cut rather
// than print "0 of N" or nothing.
//
// Value: protects=the truncation line renders without preview_limit and never invents a number; fails_when=the line dereferences PreviewLimit unguarded (panic) or is skipped when it is absent; why_new=preview_limit is optional in the 1.76.0 schema; seam=pure function
func TestRenderDiff_TotalsTruncatedWithoutALimit(t *testing.T) {
	truncated := true
	var buf bytes.Buffer
	env := DiffEnvelope{WouldApply: true, Totals: &BulkTotals{PreviewTruncated: &truncated}}
	if err := RenderDiff(&buf, "Availability", env); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "Listing cut: the rows above show only part of the range") {
		t.Errorf("want the cut named without a count\n--- output ---\n%s", out)
	}
	if strings.Contains(out, "(no field changes)") {
		t.Errorf("a preview with totals must not say \"(no field changes)\"\n--- output ---\n%s", out)
	}
}

// TestRenderDiff_NoTotalsKeepsTheOldEmptyLine is the control: a diff envelope
// without counts (every non-bulk dry run) renders as it did before.
//
// Value: protects=non-bulk previews keep "(no field changes)" and gain no Totals heading; fails_when=empty() reports a nil block as non-empty, or the heading is written unconditionally; why_new=renderDiff gained a branch on Totals; seam=pure function
func TestRenderDiff_NoTotalsKeepsTheOldEmptyLine(t *testing.T) {
	var buf bytes.Buffer
	if err := RenderDiff(&buf, "Product", DiffEnvelope{WouldApply: true}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "(no field changes)") || strings.Contains(out, "Totals") {
		t.Errorf("non-bulk empty preview changed shape\n--- output ---\n%s", out)
	}
}
