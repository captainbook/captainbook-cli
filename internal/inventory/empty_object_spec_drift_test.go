package inventory

// Spec drift for emptyObjectKeys, both directions.
//
// emptyObjectNormalizerRT rewrites `[]` into `{}` by KEY NAME, which is the only
// thing a round-tripper can key on — it sees a body, not the schema position the
// body came from. That makes the key list a claim about the spec, and the claim
// has two halves that fail independently:
//
//	TestSpecDrift_SpecDictionariesAreNormalized — spec→list: every property the
//	    spec declares as a response-side DICTIONARY is covered. This is the
//	    direction that matters on a sync: a new `additionalProperties` field is a
//	    latent `json: cannot unmarshal array` the whole suite is otherwise blind
//	    to, because every fixture in the repo spells an empty dictionary `{}`
//	    the way the spec says it and the way PHP never does.
//	TestSpecDrift_NormalizedKeysAreSpecDictionaries — list→spec: every name in
//	    the list IS such a dictionary, and — the load-bearing half — is NEVER an
//	    array on the response side. `guests` and `answers` are dictionaries on
//	    `StoreBookingRequest` and ARRAYS on `Booking`; adding either would rewrite
//	    a legitimately empty guest list into `{}` and trade this bug for its
//	    mirror image. The request side is irrelevant here and deliberately not
//	    read: this layer only ever touches responses.
//
// Neither direction proves the rewrite REACHES the wire — that is
// TestEmptyObjectNormalizer_*, TestNew_InstallsEmptyObjectNormalizerAndResponseLog
// and cmd/inventory's TestWire_BulkUpdateDryRunEmptyDictionaries.
//
// And one thing neither direction claims: that DICTIONARY is the whole risk. A
// `type: object` WITH declared properties decodes into a Go struct, and `[]`
// fails that unmarshal too — bulk-update's own `diff.before` is exactly that
// shape, and it is covered here only because some OTHER endpoint declares
// `before` free-form. The classification is narrow on purpose: PHP renders `[]`
// only for an EMPTY associative array, which a resource with fixed keys does not
// produce, and widening it would flag most of the response surface and pin
// nothing. So a struct-shaped object that the server can legitimately send empty
// is still invisible to this pair — read the new response schemas by hand on
// every sync, which CLAUDE.md already asks for.

import (
	"os"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// dictionariesNotNormalized are response-side dictionary properties deliberately
// left out of emptyObjectKeys. Key: property name. Value: why.
//
// An entry is a DECISION with a reason attached, not a suppression. Keep it
// empty unless a name is ambiguous enough that rewriting it would do harm.
var dictionariesNotNormalized = map[string]string{}

// specKinds is the set of effective shapes one schema can take. A property can
// hold more than one when the spec spells it as a oneOf/anyOf union.
type specKinds struct {
	dictionary bool // type: object with additionalProperties, or with no properties — decodes to a Go map
	array      bool
}

// loadResponseShapes returns property name → the shapes that name takes anywhere
// under a RESPONSE schema in the vendored spec.
//
// It walks only `paths.*.*.responses`, following $ref (including the shared
// `components/responses` envelopes every error status points at), oneOf/anyOf/
// allOf branches, array `items` and `additionalProperties` values. Reading
// `components/schemas` wholesale instead would pull the request bodies back in,
// and the request side is exactly what makes two of these names ambiguous.
func loadResponseShapes(t *testing.T) map[string]specKinds {
	t.Helper()

	raw, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read vendored spec: %v", err)
	}
	var root map[string]any
	if err := yaml.Unmarshal(raw, &root); err != nil {
		t.Fatalf("parse vendored spec: %v", err)
	}

	w := &shapeWalker{root: root, out: map[string]specKinds{}}

	paths, _ := root["paths"].(map[string]any)
	if len(paths) == 0 {
		t.Fatal("vendored spec has no paths; the walk below would pass vacuously")
	}
	for _, pathItem := range paths {
		ops, _ := pathItem.(map[string]any)
		for _, opv := range ops {
			op, ok := opv.(map[string]any)
			if !ok {
				continue
			}
			responses, _ := op["responses"].(map[string]any)
			for _, rv := range responses {
				resp := w.deref(rv)
				content, _ := resp["content"].(map[string]any)
				for _, cv := range content {
					c, _ := cv.(map[string]any)
					if c == nil {
						continue
					}
					w.walk(c["schema"], 0)
				}
			}
		}
	}
	if len(w.out) == 0 {
		t.Fatal("walked every response schema and found no properties at all")
	}
	return w.out
}

type shapeWalker struct {
	root map[string]any
	out  map[string]specKinds
}

// deref resolves a local $ref to the node it names. A non-ref node is returned
// as-is; an unresolvable or cyclic one as nil.
func (w *shapeWalker) deref(v any) map[string]any {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		if seen[ref] || !strings.HasPrefix(ref, "#/") {
			return nil
		}
		seen[ref] = true
		var cur any = w.root
		for _, seg := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			node, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = node[seg]
		}
		v = cur
	}
	return nil
}

// typeHas reports whether a schema's `type` includes want. The spec spells a
// nullable object as `type: [object, "null"]`, so this has to accept a list.
func typeHas(s map[string]any, want string) bool {
	switch v := s["type"].(type) {
	case string:
		return v == want
	case []any:
		for _, e := range v {
			if e == want {
				return true
			}
		}
	}
	return false
}

// kinds returns the shapes a schema can take, descending through union
// branches. A `type: object` is a DICTIONARY when it declares
// `additionalProperties` or no `properties` at all — those are the two spellings
// oapi-codegen turns into a Go map, which is what `[]` fails to unmarshal into.
func (w *shapeWalker) kinds(v any, depth int) specKinds {
	var k specKinds
	if depth > 12 {
		return k
	}
	s := w.deref(v)
	if s == nil {
		return k
	}
	for _, comb := range []string{"oneOf", "anyOf", "allOf"} {
		branches, _ := s[comb].([]any)
		for _, b := range branches {
			bk := w.kinds(b, depth+1)
			k.dictionary = k.dictionary || bk.dictionary
			k.array = k.array || bk.array
		}
	}
	if typeHas(s, "array") {
		k.array = true
	}
	if typeHas(s, "object") {
		_, hasAP := s["additionalProperties"]
		_, hasProps := s["properties"]
		if hasAP || !hasProps {
			k.dictionary = true
		}
	}
	return k
}

// walk records the shape of every property reachable from s.
func (w *shapeWalker) walk(v any, depth int) {
	if depth > 25 {
		return
	}
	s := w.deref(v)
	if s == nil {
		return
	}
	if props, ok := s["properties"].(map[string]any); ok {
		for name, pv := range props {
			k := w.kinds(pv, 0)
			cur := w.out[name]
			cur.dictionary = cur.dictionary || k.dictionary
			cur.array = cur.array || k.array
			w.out[name] = cur
			w.walk(pv, depth+1)
		}
	}
	w.walk(s["items"], depth+1)
	w.walk(s["additionalProperties"], depth+1)
	for _, comb := range []string{"oneOf", "anyOf", "allOf"} {
		branches, _ := s[comb].([]any)
		for _, b := range branches {
			w.walk(b, depth+1)
		}
	}
}

// TestSpecDrift_SpecDictionariesAreNormalized is the spec→list direction: a
// response field the spec declares as a dictionary is one PHP can render `[]`,
// so it must be covered here or excluded on purpose.
//
// This is the direction a spec sync trips. A documentation-only bump that adds
// one `additionalProperties` field to a preview ships a response the CLI cannot
// decode AT ALL — not a missing field, the whole body — and no other test in the
// repo can see it, because every fixture spells an empty dictionary the way the
// spec says it rather than the way the server does.
func TestSpecDrift_SpecDictionariesAreNormalized(t *testing.T) {
	shapes := loadResponseShapes(t)

	var missing []string
	dictionaries := 0
	for name, k := range shapes {
		if !k.dictionary {
			continue
		}
		dictionaries++
		if emptyObjectKeys[name] {
			continue
		}
		if _, excused := dictionariesNotNormalized[name]; excused {
			continue
		}
		missing = append(missing, name)
	}
	sort.Strings(missing)

	if dictionaries == 0 {
		t.Fatal("found no dictionary-shaped response properties; this test would pass vacuously")
	}
	if len(missing) > 0 {
		t.Errorf("response fields the spec declares as dictionaries but emptyObjectKeys "+
			"does not cover: %v\n"+
			"PHP renders an empty associative array as `[]`, which fails the generated "+
			"decode for a `type: object` field and discards the ENTIRE response. Add each "+
			"name to emptyObjectKeys in transport.go, or to dictionariesNotNormalized with "+
			"a reason.", missing)
	}

	// A stale exemption pre-approves a name that may come back for a different
	// reason, so an entry matching nothing is a failure rather than dead weight.
	for name, why := range dictionariesNotNormalized {
		if !shapes[name].dictionary {
			t.Errorf("dictionariesNotNormalized[%q] (%s) is not a dictionary-shaped "+
				"response property in the spec; delete the entry", name, why)
		}
	}
}

// TestSpecDrift_NormalizedKeysAreSpecDictionaries is the list→spec direction.
//
// The second assertion is the load-bearing one. The rewrite keys on a NAME, so a
// name the spec uses for an array somewhere on the response side turns this
// layer from a fix into a corruption: an empty list becomes `{}` and the decode
// fails in the opposite direction. `Booking.guests` and `Booking.answers` are
// exactly that, which is why the request side is not read here and why neither
// name is in the list.
func TestSpecDrift_NormalizedKeysAreSpecDictionaries(t *testing.T) {
	shapes := loadResponseShapes(t)

	var stale, ambiguous []string
	for name := range emptyObjectKeys {
		k := shapes[name]
		if !k.dictionary {
			stale = append(stale, name)
		}
		if k.array {
			ambiguous = append(ambiguous, name)
		}
	}
	sort.Strings(stale)
	sort.Strings(ambiguous)

	if len(stale) > 0 {
		t.Errorf("emptyObjectKeys names that are not dictionary-shaped response "+
			"properties in the spec: %v\nEach one rewrites nothing; delete it.", stale)
	}
	if len(ambiguous) > 0 {
		t.Errorf("emptyObjectKeys names the spec ALSO declares as an array on the "+
			"response side: %v\nRewriting `[]` to `{}` under one of these corrupts a "+
			"legitimately empty list. Remove the name.", ambiguous)
	}
}

// TestSpecDrift_BookingGuestsStayAmbiguous pins the reason the two directions
// above read responses only, with the one case that proves it is not theoretical.
//
// `guests` and `answers` are dictionaries on StoreBookingRequest and arrays on
// Booking. Were the walk widened to components/schemas — the obvious
// simplification, and what every other drift test in this repo does — both names
// would land in emptyObjectKeys and `"guests": []` on a booking with no guests
// would be rewritten into `{}`.
func TestSpecDrift_BookingGuestsStayAmbiguous(t *testing.T) {
	shapes := loadResponseShapes(t)

	for _, name := range []string{"guests", "answers"} {
		if !shapes[name].array {
			t.Errorf("%q is no longer an array on the response side; the premise of "+
				"reading responses only has changed, so re-check whether it belongs "+
				"in emptyObjectKeys", name)
		}
		if emptyObjectKeys[name] {
			t.Errorf("%q is in emptyObjectKeys but the spec declares it an array on "+
				"the response side", name)
		}
	}
}
