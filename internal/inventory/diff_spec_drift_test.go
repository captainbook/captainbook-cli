package inventory

// Response-side spec drift, both directions.
//
// Every other drift test in this repo reads the REQUEST side: operations,
// request-body fields, query parameters, flag types, bounds, enums, abilities.
// None of them looks at what the spec says comes back, which left the whole
// response surface pinned by nothing.
//
// The cost was measured, not hypothetical. The cli-v1 1.66.0 sync added
// `recipient_customer_id`, `deliver_at` and `delivered_at` to `GiftCertificate`
// and a sixth member to its `status` enum — four response changes — and the
// only failure in the entire suite was the one new REQUEST field. The response
// half was found by reading the diff. In the other direction,
// `RenderGiftCertificateDiff` carried `last_used_at` in both its timestamp set
// and its field order, and that name appears nowhere in the vendored spec: a
// line that had never rendered anything, with nothing able to say so.
//
//	TestSpecDrift_TunedRendererFieldsExistInSpec — renderer→spec: every field a
//	    tuned renderer formats or orders is a real property of that response
//	    schema. Catches the stale-name class.
//	TestSpecDrift_SpecTimestampsAndMoneyAreTuned — spec→renderer: every
//	    date-time and every Money property of that schema is tuned. Catches the
//	    1.66.0 class, where the spec grows a field the renderer has never heard
//	    of.
//
// What this pair deliberately does NOT claim: that `order` is complete. A field
// missing from it still renders, just at the end in alphabetical order, and
// demanding every property be ordered would turn a cosmetic preference into a
// failing build on every spec addition. The two value classes that MISREAD —
// an instant printed as a raw ISO string, minor units printed as a number — are
// the ones asserted here.

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// moneyRef is the schema every monetary field points at, directly or through a
// nullable union.
const moneyRef = "#/components/schemas/Money"

// tunedFieldsNotInSpec are names a tuned renderer carries that the spec does
// not declare. Key: "Resource.field". Value: why it is kept anyway.
//
// Keep this empty. A name here renders nothing — the renderer is describing a
// field the API does not emit — so the honest fix is almost always deletion.
var tunedFieldsNotInSpec = map[string]string{}

// untunedSpecFields are date-time or Money properties a renderer deliberately
// leaves alone. Key: "Resource.field". Value: why.
//
// An entry is a DECISION with a reason attached, not a suppression.
var untunedSpecFields = map[string]string{
	// Declared and always null: `pricing_tiers` has no timestamp columns at
	// all, which is also why `GET /pricing-tiers?since=` is a 422. Tuning a
	// field that is null on every row would be formatting nothing.
	"PricingTier.created_at": "always null — no such column on pricing_tiers (spec says so on the field)",
	"PricingTier.updated_at": "always null — no such column on pricing_tiers (spec says so on the field)",
}

// specProp is the part of a response property this file reads.
type specProp struct {
	isDateTime bool
	isMoney    bool
}

// loadResponseSchemas returns schema name → property name → specProp for every
// component schema in the vendored spec.
//
// It resolves a property through oneOf/anyOf/allOf branches, which is how the
// spec spells a nullable one: `amount` is
// `oneOf: [{type: "null"}, {$ref: Money}]` and `expires_at` is
// `type: [string, "null"], format: date-time`. Reading only the top level would
// see neither as money or as a date, and every assertion below would pass
// vacuously on exactly the fields that matter.
func loadResponseSchemas(t *testing.T) map[string]map[string]specProp {
	t.Helper()

	raw, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read vendored spec: %v", err)
	}
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]yaml.Node `yaml:"properties"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse vendored spec: %v", err)
	}

	out := make(map[string]map[string]specProp, len(doc.Components.Schemas))
	for name, schema := range doc.Components.Schemas {
		props := make(map[string]specProp, len(schema.Properties))
		for propName, node := range schema.Properties {
			node := node
			props[propName] = readProp(&node)
		}
		out[name] = props
	}
	return out
}

// readProp walks one property node, following union branches.
func readProp(node *yaml.Node) specProp {
	var p specProp
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		switch n.Kind {
		case yaml.SequenceNode:
			for _, child := range n.Content {
				walk(child)
			}
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				key, value := n.Content[i].Value, n.Content[i+1]
				switch key {
				case "format":
					if value.Value == "date-time" {
						p.isDateTime = true
					}
				case "$ref":
					if value.Value == moneyRef {
						p.isMoney = true
					}
				case "oneOf", "anyOf", "allOf":
					walk(value)
				}
			}
		}
	}
	walk(node)
	return p
}

// TestSpecDrift_TunedRendererFieldsExistInSpec is the renderer→spec direction:
// every field named in a tuning set is a property the API actually emits.
//
// A name that is not costs nothing at runtime, which is exactly why it survives
// — it is a line of a renderer that has never run, and it reads to the next
// maintainer as a field that exists.
func TestSpecDrift_TunedRendererFieldsExistInSpec(t *testing.T) {
	schemas := loadResponseSchemas(t)

	var missing []string
	used := map[string]bool{}
	checked := 0
	for resource, tuning := range tunedDiffFields {
		props, ok := schemas[resource]
		if !ok {
			t.Errorf("no %q schema in the vendored spec, so its renderer's tuning is unpinned — "+
				"either the schema was renamed upstream or the map key is wrong", resource)
			continue
		}
		named := map[string]bool{}
		for f := range tuning.money {
			named[f] = true
		}
		for f := range tuning.timestamps {
			named[f] = true
		}
		for _, f := range tuning.order {
			named[f] = true
		}
		for field := range named {
			checked++
			if _, ok := props[field]; ok {
				continue
			}
			key := resource + "." + field
			if reason, allowed := tunedFieldsNotInSpec[key]; allowed {
				t.Logf("allowed tuned field absent from the spec: %s (%s)", key, reason)
				used[key] = true
				continue
			}
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)

	if len(missing) > 0 {
		t.Errorf("%d tuned field(s) are not properties of their response schema:\n  %s\n\n"+
			"The renderer is formatting or ordering something the API does not emit, so the "+
			"line never runs and reads as documentation of a field that exists. Delete it, or "+
			"add it to tunedFieldsNotInSpec with the reason it stays.",
			len(missing), strings.Join(missing, "\n  "))
	}

	reportDeadEntries(t, "tunedFieldsNotInSpec", tunedFieldsNotInSpec, used)

	// Fail closed. A loader that returned nothing, or a tuning table that lost
	// its entries, would make every assertion above pass vacuously.
	if checked == 0 {
		t.Fatal("checked 0 tuned fields — the spec loader or the tuning table is broken, not the renderers")
	}
	if len(schemas) == 0 {
		t.Fatal("parsed 0 component schemas from the spec — the loader is broken")
	}
	t.Logf("verified %d tuned fields across %d renderers", checked, len(tunedDiffFields))
}

// TestSpecDrift_SpecTimestampsAndMoneyAreTuned is the spec→renderer direction,
// and the half that can see absence.
//
// This is the 1.66.0 case: the spec grew `deliver_at` and `delivered_at` as
// `format: date-time`, the renderer knew neither, and nothing failed. An
// untuned instant renders as its raw ISO string beside four formatted siblings,
// and untuned Money renders as minor units — 10000 where every neighbour says
// € 100.00. Both read as a different kind of value than they are, which is the
// one way a diff can mislead an operator about a number they are approving.
func TestSpecDrift_SpecTimestampsAndMoneyAreTuned(t *testing.T) {
	schemas := loadResponseSchemas(t)

	var untuned []string
	used := map[string]bool{}
	checked := 0
	for resource, tuning := range tunedDiffFields {
		props, ok := schemas[resource]
		if !ok {
			continue // already reported by the direction above
		}
		for field, prop := range props {
			var want string
			switch {
			case prop.isMoney && !tuning.money[field]:
				want = "moneyFields"
			case prop.isDateTime && !tuning.timestamps[field]:
				want = "timestampFields"
			default:
				continue
			}
			checked++
			key := resource + "." + field
			if reason, allowed := untunedSpecFields[key]; allowed {
				t.Logf("allowed untuned spec field: %s (%s)", key, reason)
				used[key] = true
				continue
			}
			untuned = append(untuned, fmt.Sprintf("%s → missing from %s", key, want))
		}
	}
	sort.Strings(untuned)

	if len(untuned) > 0 {
		t.Errorf("%d response field(s) the renderer does not format:\n  %s\n\n"+
			"A date-time renders as a raw ISO string and Money renders as minor units, in both "+
			"cases beside formatted siblings. Add the field to the resource's tuning in "+
			"tunedDiffFields (and to its order while you are there), or add it to "+
			"untunedSpecFields with the reason it is deliberately left raw.",
			len(untuned), strings.Join(untuned, "\n  "))
	}

	reportDeadEntries(t, "untunedSpecFields", untunedSpecFields, used)

	// Fail closed differently from the test above: this one counts only
	// MISMATCHES, so a zero is the healthy state and cannot double as a
	// liveness check. Assert the inputs instead.
	if len(schemas) == 0 {
		t.Fatal("parsed 0 component schemas from the spec — the loader is broken")
	}
	if n := len(schemas["GiftCertificate"]); n == 0 {
		t.Fatal("parsed 0 properties for GiftCertificate — the loader stopped reading properties")
	}
	t.Logf("compared %d tuned resources against the spec's response schemas", len(tunedDiffFields))
}

// TestLoadResponseSchemas_ReadsNullableUnions covers the loader's one piece of
// real logic, because both tests above fail OPEN if it stops resolving unions:
// a property read as neither money nor date-time is simply never asserted on,
// and the suite stays green while the pin is gone.
//
// Every shape here is one the vendored spec actually uses.
func TestLoadResponseSchemas_ReadsNullableUnions(t *testing.T) {
	schemas := loadResponseSchemas(t)
	gift := schemas["GiftCertificate"]
	if len(gift) == 0 {
		t.Fatal("no GiftCertificate properties parsed")
	}

	cases := []struct {
		field        string
		wantDateTime bool
		wantMoney    bool
	}{
		// oneOf: [{type: null}, {$ref: Money}] — the nullable-money shape.
		{field: "amount", wantMoney: true},
		{field: "remaining_amount", wantMoney: true},
		// type: [string, "null"] with format: date-time — the nullable instant.
		{field: "expires_at", wantDateTime: true},
		{field: "deliver_at", wantDateTime: true},
		{field: "delivered_at", wantDateTime: true},
		// Neither, and the one that would be read as both if the walker
		// followed `description` text or leaked state between properties.
		{field: "status"},
		{field: "recipient_customer_id"},
	}

	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			got, ok := gift[tc.field]
			if !ok {
				t.Fatalf("GiftCertificate.%s is not in the parsed schema", tc.field)
			}
			if got.isDateTime != tc.wantDateTime {
				t.Errorf("isDateTime = %v, want %v", got.isDateTime, tc.wantDateTime)
			}
			if got.isMoney != tc.wantMoney {
				t.Errorf("isMoney = %v, want %v", got.isMoney, tc.wantMoney)
			}
		})
	}
}

// reportDeadEntries fails on an allow-list entry nothing matched.
//
// A stale exemption is drift of its own, and the quiet kind: it reads as a
// standing decision about a field that no longer exists, and it silently
// pre-approves that name if it ever comes back for a different reason. Both
// lists here started with two such entries — written for GiftCertificate
// timestamps the schema does not declare — and nothing would have said so.
func reportDeadEntries(t *testing.T, name string, list map[string]string, used map[string]bool) {
	t.Helper()
	var dead []string
	for key := range list {
		if !used[key] {
			dead = append(dead, key)
		}
	}
	sort.Strings(dead)
	if len(dead) > 0 {
		t.Errorf("%d %s entry/entries matched nothing:\n  %s\n\n"+
			"The field is no longer in the spec, or no longer tuned, so the exemption is "+
			"stale. Delete it.", len(dead), name, strings.Join(dead, "\n  "))
	}
}
