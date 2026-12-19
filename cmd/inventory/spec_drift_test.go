package inventory

// TestSpecDrift catches the bug class that has shipped four times during
// inventory CLI v1 review: drift between flag-name → JSON-key mappings
// and the spec, plus drift between enum tokens in flag descriptions and
// the spec enum. The test is fully static: it walks the AST of
// cmd/inventory/*.go to extract every CommandDef literal and the field
// map inside its Run closure, then cross-checks against the spec at
// api/inventory/cli-v1.yaml.
//
// Two assertions per command:
//   1. Every JSON key in JSONBodyFromArgs's third arg must be either a
//      property of the spec's request body schema OR a query parameter
//      on the operation. A typo (e.g. send_email vs send_now) fails
//      loudly.
//   2. Every FlagDef.Description with a leading "tok|tok|tok" run is
//      compared to the spec's enum list for the matching field
//      (case-sensitive, set-equal). A drifted description (e.g.
//      "confirmed|pending|cancelled" vs spec "ON_HOLD|CONFIRMED|...")
//      fails loudly.
//
// Bypasses: read-only commands without a JSONBodyFromArgs call are
// covered by Check 2 only. Hand-written outliers (bulk-update,
// uploadCmd) are covered separately because they don't sit inside a
// CommandDef literal.

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"gopkg.in/yaml.v3"

	"github.com/captainbook/captainbook-cli/internal/docscan"
)

// -----------------------------------------------------------------------------
// AST walker — extracts CommandDef literals from cmd/inventory/*.go.
// -----------------------------------------------------------------------------

type cmdLit struct {
	File     string
	Use      string
	Verb     string
	Path     string
	Ability  string // "cli:read" / "cli:write" / "cli:cs"; "" when ungated (whoami)
	Flags    []flagLit
	FieldMap map[string]string // flag name → JSON key, from JSONBodyFromArgs map literal
}

type flagLit struct {
	Name        string
	Description string
}

func walkInventoryCmdLits(t *testing.T) []cmdLit {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		// Skip _test.go files; they're not production CommandDefs.
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.AllErrors)
	if err != nil {
		t.Fatalf("parser.ParseDir: %v", err)
	}
	var out []cmdLit
	for _, pkg := range pkgs {
		for fname, file := range pkg.Files {
			short := filepath.Base(fname)
			ast.Inspect(file, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				switch {
				case isSliceOfCommandDefType(cl.Type):
					// `[]CommandDef{ {…}, {…} }` — inner Elts are
					// CommandDef literals with Type == nil; recurse.
					for _, elt := range cl.Elts {
						if inner, ok := elt.(*ast.CompositeLit); ok {
							if lit := extractCmdLit(short, inner); lit.Verb != "" {
								out = append(out, lit)
							}
						}
					}
					return false
				case isCommandDefType(cl.Type):
					// Standalone `CommandDef{…}` — used inside
					// bulkUpdateDef and similar helpers.
					if lit := extractCmdLit(short, cl); lit.Verb != "" {
						out = append(out, lit)
					}
					return false
				}
				return true
			})
		}
	}
	return out
}

func extractCmdLit(file string, cl *ast.CompositeLit) cmdLit {
	lit := cmdLit{File: file}
	for _, elt := range cl.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		name, ok := kv.Key.(*ast.Ident)
		if !ok {
			continue
		}
		switch name.Name {
		case "Use":
			lit.Use = stringLit(kv.Value)
		case "Verb":
			lit.Verb = stringLit(kv.Value)
		case "Path":
			lit.Path = stringLit(kv.Value)
		case "Ability":
			lit.Ability = abilityConstValue(kv.Value)
		case "Flags":
			lit.Flags = parseFlagsLit(kv.Value)
		case "Run":
			lit.FieldMap = parseRunFieldMap(kv.Value)
		}
	}
	return lit
}

func isCommandDefType(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "CommandDef"
}

// isSliceOfCommandDefType matches `[]CommandDef`.
func isSliceOfCommandDefType(e ast.Expr) bool {
	at, ok := e.(*ast.ArrayType)
	if !ok || at.Len != nil {
		return false
	}
	return isCommandDefType(at.Elt)
}

func stringLit(e ast.Expr) string {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return ""
	}
	// Strip quotes; doesn't handle escape sequences but our descriptions
	// are plain ASCII enums so it's fine.
	s := bl.Value
	if len(s) >= 2 && (s[0] == '"' || s[0] == '`') {
		s = s[1 : len(s)-1]
	}
	return s
}

func parseFlagsLit(e ast.Expr) []flagLit {
	cl, ok := e.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	var out []flagLit
	for _, elt := range cl.Elts {
		fl, ok := elt.(*ast.CompositeLit)
		if !ok {
			continue
		}
		var f flagLit
		for _, fkv := range fl.Elts {
			kv, ok := fkv.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			id, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			switch id.Name {
			case "Name":
				f.Name = stringLit(kv.Value)
			case "Description":
				f.Description = stringLit(kv.Value)
			}
		}
		if f.Name != "" {
			out = append(out, f)
		}
	}
	return out
}

// parseRunFieldMap walks a Run func literal's body, finds the first call
// to a body-builder helper that takes a flag-name → json-key map, and
// extracts the map. Recognized helpers:
//   - JSONBodyFromArgs(args, dryRun, fieldMap)              // arg[2]
//   - triggerOrStepBody(args, fieldMap)                     // arg[1]
//
// New helpers must be registered here, otherwise their field maps
// silently skip TestSpecDrift_FieldMapKeysExistInSpec.
func parseRunFieldMap(e ast.Expr) map[string]string {
	fl, ok := e.(*ast.FuncLit)
	if !ok {
		return nil
	}
	// Helper name → index of the field-map arg in the call's Args slice.
	helpers := map[string]int{
		"JSONBodyFromArgs":  2,
		"triggerOrStepBody": 1,
	}
	var found map[string]string
	ast.Inspect(fl.Body, func(n ast.Node) bool {
		if found != nil {
			return false
		}
		ce, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		ident, ok := ce.Fun.(*ast.Ident)
		if !ok {
			return true
		}
		mapArgIdx, ok := helpers[ident.Name]
		if !ok {
			return true
		}
		if len(ce.Args) <= mapArgIdx {
			return true
		}
		mapLit, ok := ce.Args[mapArgIdx].(*ast.CompositeLit)
		if !ok {
			// nil literal (Ident "nil") or a non-literal expression — no
			// statically-checkable field map. Treat as empty.
			return true
		}
		out := map[string]string{}
		for _, elt := range mapLit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k := stringLit(kv.Key)
			v := stringLit(kv.Value)
			if k != "" && v != "" {
				out[k] = v
			}
		}
		found = out
		return false
	})
	return found
}

// -----------------------------------------------------------------------------
// Spec parser — flattens api/inventory/cli-v1.yaml into op + field maps.
// -----------------------------------------------------------------------------

type specDoc struct {
	ops     map[string]*opDef                // "VERB /path" → op
	schemas map[string]map[string]*specField // ref name → field map
}

type opDef struct {
	Verb        string
	Path        string
	QueryParams map[string]*specField // query-param name → field
	BodyRef     string                // "#/components/schemas/X" (empty if inline)
	BodyInline  map[string]*specField // populated when body is inline (not a $ref)
}

type specField struct {
	Type string
	Enum []string
	Ref  string // present when this property is itself a $ref
}

func loadSpecDoc(t *testing.T) *specDoc {
	t.Helper()
	data, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	doc := &specDoc{
		ops:     map[string]*opDef{},
		schemas: map[string]map[string]*specField{},
	}

	// Components / schemas — flatten properties for direct lookups.
	if comps, ok := raw["components"].(map[string]any); ok {
		if schemas, ok := comps["schemas"].(map[string]any); ok {
			for name, schema := range schemas {
				m, ok := schema.(map[string]any)
				if !ok {
					continue
				}
				flat := flattenSchema(m, raw)
				doc.schemas["#/components/schemas/"+name] = flat
			}
		}
	}

	// Paths × verbs.
	paths, _ := raw["paths"].(map[string]any)
	for path, pv := range paths {
		verbs, ok := pv.(map[string]any)
		if !ok {
			continue
		}
		for verb, op := range verbs {
			if !isHTTPVerb(verb) {
				continue
			}
			opMap, ok := op.(map[string]any)
			if !ok {
				continue
			}
			d := &opDef{
				Verb:        strings.ToUpper(verb),
				Path:        path,
				QueryParams: map[string]*specField{},
			}
			// Parameters (query, path, header).
			if params, ok := opMap["parameters"].([]any); ok {
				for _, p := range params {
					pm := resolveRefMaybe(p, raw)
					if pm == nil {
						continue
					}
					if in, _ := pm["in"].(string); in != "query" {
						continue
					}
					name, _ := pm["name"].(string)
					if name == "" {
						continue
					}
					schema, _ := pm["schema"].(map[string]any)
					d.QueryParams[name] = parseSpecField(schema)
				}
			}
			// Request body.
			if rb, ok := opMap["requestBody"].(map[string]any); ok {
				if content, ok := rb["content"].(map[string]any); ok {
					if appj, ok := content["application/json"].(map[string]any); ok {
						if schema, ok := appj["schema"].(map[string]any); ok {
							if ref, _ := schema["$ref"].(string); ref != "" {
								d.BodyRef = ref
							} else {
								d.BodyInline = flattenSchema(schema, raw)
							}
						}
					}
				}
			}
			doc.ops[d.Verb+" "+d.Path] = d
		}
	}
	return doc
}

func isHTTPVerb(s string) bool {
	switch strings.ToLower(s) {
	case "get", "post", "patch", "put", "delete", "options", "head":
		return true
	}
	return false
}

func resolveRefMaybe(node any, root map[string]any) map[string]any {
	m, ok := node.(map[string]any)
	if !ok {
		return nil
	}
	if ref, ok := m["$ref"].(string); ok && ref != "" {
		// Single-hop ref: "#/components/parameters/IdempotencyKey" etc.
		parts := strings.Split(strings.TrimPrefix(ref, "#/"), "/")
		cur := any(root)
		for _, p := range parts {
			cm, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = cm[p]
		}
		if rm, ok := cur.(map[string]any); ok {
			return rm
		}
		return nil
	}
	return m
}

func flattenSchema(schema map[string]any, root map[string]any) map[string]*specField {
	out := map[string]*specField{}
	// Resolve $ref if the schema itself is a ref.
	schema = resolveRefMaybe(schema, root)
	if schema == nil {
		return out
	}
	// Direct properties.
	if props, ok := schema["properties"].(map[string]any); ok {
		for name, prop := range props {
			pm, ok := prop.(map[string]any)
			if !ok {
				continue
			}
			out[name] = parseSpecField(pm)
		}
	}
	// allOf composition: merge each sub-schema's properties.
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, sub := range allOf {
			subMap := resolveRefMaybe(sub, root)
			for k, v := range flattenSchema(subMap, root) {
				out[k] = v
			}
		}
	}
	return out
}

func parseSpecField(schema map[string]any) *specField {
	if schema == nil {
		return &specField{}
	}
	f := &specField{}
	if t, ok := schema["type"].(string); ok {
		f.Type = t
	}
	if ref, ok := schema["$ref"].(string); ok {
		f.Ref = ref
	}
	if enum, ok := schema["enum"].([]any); ok {
		for _, v := range enum {
			if s, ok := v.(string); ok {
				f.Enum = append(f.Enum, s)
			}
		}
	}
	return f
}

func (s *specDoc) findOp(verb, path string) *opDef {
	return s.ops[verb+" "+path]
}

// bodyField returns the spec field for a JSON key on the request body,
// resolving the BodyRef into components/schemas if needed.
func (s *specDoc) bodyField(op *opDef, jsonKey string) *specField {
	if op == nil {
		return nil
	}
	if op.BodyInline != nil {
		if f, ok := op.BodyInline[jsonKey]; ok {
			return f
		}
	}
	if op.BodyRef != "" {
		if schema, ok := s.schemas[op.BodyRef]; ok {
			if f, ok := schema[jsonKey]; ok {
				return f
			}
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Helpers — set comparison. extractEnumTokens lives in inventory.go now
// because makeRunE uses it for client-side flag validation.
// -----------------------------------------------------------------------------

func kebabToSnake(s string) string { return strings.ReplaceAll(s, "-", "_") }

// -----------------------------------------------------------------------------
// The actual tests.
// -----------------------------------------------------------------------------

// TestSpecDrift_FieldMapKeysExistInSpec asserts every JSON key in every
// JSONBodyFromArgs map literal is a real property of the corresponding
// spec request body (or, where the closure misuses the map for query
// params, a query parameter on the operation). dry_run is exempt — it's
// injected by the helper independent of the field map.
func TestSpecDrift_FieldMapKeysExistInSpec(t *testing.T) {
	spec := loadSpecDoc(t)
	cmds := walkInventoryCmdLits(t)
	if len(cmds) == 0 {
		t.Fatal("no CommandDef literals found — AST walker broken")
	}
	for _, c := range cmds {
		// Look up the spec op for EVERY command (not just ones with a
		// non-empty FieldMap). A typo in Verb/Path is its own bug class
		// — the audit log records a non-existent endpoint and forensic
		// correlation with server access logs breaks. Skipping
		// FieldMap-less commands here would let those slip through.
		op := spec.findOp(c.Verb, c.Path)
		if op == nil {
			t.Errorf("[%s] %q: no spec operation for %s %s (verb/path typo? — audit will record a non-existent endpoint)",
				c.File, c.Use, c.Verb, c.Path)
			continue
		}
		for flagName, jsonKey := range c.FieldMap {
			if jsonKey == "dry_run" {
				continue
			}
			if spec.bodyField(op, jsonKey) != nil {
				continue
			}
			if _, ok := op.QueryParams[jsonKey]; ok {
				continue
			}
			t.Errorf("[%s] %q (%s %s): flag --%s maps to JSON key %q but spec has no such body property or query param",
				c.File, c.Use, c.Verb, c.Path, flagName, jsonKey)
		}
	}
}

// TestSpecDrift_IdempotencyKeyThreaded asserts every gen.<Mutation>Params
// literal in cmd/inventory/*.go sets the IdempotencyKey field. Without
// it, the transport's idempotencyKeyRT mints a SECOND UUIDv7 on the
// wire, audit logs a different key from what hits the server, and
// forensic correlation breaks. This is the structural shape of the
// "every mutation closure must thread the key" rule.
//
// The set of "mutation Params" is derived statically from the gen
// package: any Params struct that declares a field literally typed
// `*IdempotencyKey` is a mutation params and MUST have the field set
// at construction.
// sortedKeys returns a map's keys in sorted order, for deterministic messages.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestCommandDefIntegrity_ForensicFieldsNameRealFlags asserts every
// ForensicFields entry names a flag the command actually declares.
//
// This is not a style rule, it is a dead-config check, and the invariant is
// exact. args.Flags is populated by exactly one loop, over def.Flags:
//
//	for _, fd := range def.Flags {
//	    if !cmd.Flags().Changed(fd.Name) { continue }
//	    args.Flags[fd.Name] = v
//	}
//
// and forensicSummary emits a key only when args.Flags has it:
//
//	for _, name := range def.ForensicFields {
//	    if v, ok := args.Flags[name]; ok { out[name] = v }
//	}
//
// So an entry whose name is not in Flags can NEVER be emitted. It reads like
// audit coverage and provides none — the worst kind of wrong, because the gap
// is invisible until someone needs the log. This shipped once already: a
// `confirm-ticket-reissue` entry sat in `products create` (which has no such
// flag; only update does) and nothing caught it.
//
// Both sides are read from the LIVE cobra tree rather than the CommandDef AST,
// and that is load-bearing rather than incidental. Commands may assign either
// Flags or ForensicFields from a variable instead of an inline literal
// (`Flags: resendBookingConfirmationFlags`; `availabilities bulk-update`
// assembles its ForensicFields in a loop), and the AST parser only understands
// literals. An AST-based check does not merely lose precision on those — it
// skips them in silence, and a `checked == 0` guard cannot notice because the
// literal-based commands keep the count healthy. The live tree has no such
// blind spot, and it is also what actually populates args.Flags, which is what
// this invariant is about.
//
// What this test deliberately does NOT check is whether the RIGHT flags are
// listed. "Business-meaningful" is a judgment call and belongs in review.
func TestCommandDefIntegrity_ForensicFieldsNameRealFlags(t *testing.T) {
	checked, commands := 0, 0
	var walk func(cm *cobra.Command)
	walk = func(cm *cobra.Command) {
		if raw := cm.Annotations["forensicFields"]; raw != "" {
			commands++
			declared := map[string]bool{}
			cm.Flags().VisitAll(func(f *pflag.Flag) { declared[f.Name] = true })
			for _, name := range strings.Split(raw, ",") {
				name = strings.TrimSpace(name)
				if name == "" {
					continue
				}
				checked++
				if declared[name] {
					continue
				}
				t.Errorf("%q: ForensicFields lists %q, but the command declares no such flag.\n"+
					"  forensic_summary can only ever emit keys present in args.Flags, and args.Flags is\n"+
					"  built solely from Flags — so this entry is dead and the audit log will silently\n"+
					"  omit it. Either add the flag or drop the entry.\n"+
					"  declared flags: %s",
					cm.CommandPath(), name, strings.Join(sortedKeys(declared), ", "))
			}
		}
		for _, child := range cm.Commands() {
			walk(child)
		}
	}
	walk(Cmd())

	if checked == 0 {
		t.Fatal("checked 0 ForensicFields entries — the annotation or the walker is broken, not the commands")
	}
	t.Logf("verified %d ForensicFields entries across %d commands", checked, commands)
}

func TestSpecDrift_IdempotencyKeyThreaded(t *testing.T) {
	mutationParams := mutationParamsTypes(t)
	if len(mutationParams) == 0 {
		t.Fatal("no mutation Params types found — gen package walker broken")
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.AllErrors)
	if err != nil {
		t.Fatalf("parser.ParseDir: %v", err)
	}
	for _, pkg := range pkgs {
		for fname, file := range pkg.Files {
			short := filepath.Base(fname)
			ast.Inspect(file, func(n ast.Node) bool {
				cl, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				name, isGen := genParamsName(cl.Type)
				if !isGen {
					return true
				}
				if !mutationParams[name] {
					return true
				}
				// Found a mutation Params literal — does it set
				// IdempotencyKey to a non-trivial value? `nil`,
				// missing, or a wrong value all break audit/wire
				// correlation; only `args.IdempotencyKeyUUID` (used
				// from runMutation) and `&parsedKey` (the multipart
				// upload outlier's local) are accepted.
				var keyValue ast.Expr
				for _, elt := range cl.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "IdempotencyKey" {
						keyValue = kv.Value
						break
					}
				}
				pos := fset.Position(cl.Pos())
				if keyValue == nil {
					t.Errorf("[%s:%d] gen.%s literal does NOT set IdempotencyKey — audit/wire keys will diverge",
						short, pos.Line, name)
					return true
				}
				if !isAcceptedIdempotencyKeyExpr(keyValue) {
					t.Errorf("[%s:%d] gen.%s.IdempotencyKey is %s — must be args.IdempotencyKeyUUID (or the multipart outlier's &parsedKey)",
						short, pos.Line, name, exprToString(keyValue))
				}
				return true
			})
		}
	}
}

// isAcceptedIdempotencyKeyExpr returns true when the given expression
// is one of the two known-correct value expressions for Params.IdempotencyKey:
//   - args.IdempotencyKeyUUID (the runMutation thread)
//   - &parsedKey (the uploadCmd multipart outlier's local)
//
// Anything else (nil, &someOtherVar, helper-call, etc.) is a bug.
func isAcceptedIdempotencyKeyExpr(e ast.Expr) bool {
	if se, ok := e.(*ast.SelectorExpr); ok {
		if x, ok := se.X.(*ast.Ident); ok && x.Name == "args" && se.Sel.Name == "IdempotencyKeyUUID" {
			return true
		}
	}
	if u, ok := e.(*ast.UnaryExpr); ok && u.Op.String() == "&" {
		if id, ok := u.X.(*ast.Ident); ok && id.Name == "parsedKey" {
			return true
		}
	}
	return false
}

func exprToString(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return exprToString(v.X) + "." + v.Sel.Name
	case *ast.UnaryExpr:
		return v.Op.String() + exprToString(v.X)
	case *ast.BasicLit:
		return v.Value
	}
	return "<unrecognized expr>"
}

// mutationParamsTypes returns the set of gen.<Name>Params type names
// that declare an IdempotencyKey field. Statically derived from
// internal/inventory/gen/inventory.gen.go via a small AST walk so the
// test stays accurate as the spec evolves.
func mutationParamsTypes(t *testing.T) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "../../internal/inventory/gen/inventory.gen.go", nil, parser.AllErrors)
	if err != nil {
		t.Fatalf("parse gen file: %v", err)
	}
	out := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		ts, ok := n.(*ast.TypeSpec)
		if !ok {
			return true
		}
		st, ok := ts.Type.(*ast.StructType)
		if !ok {
			return true
		}
		if !strings.HasSuffix(ts.Name.Name, "Params") {
			return true
		}
		for _, field := range st.Fields.List {
			if len(field.Names) == 0 || field.Names[0].Name != "IdempotencyKey" {
				continue
			}
			// Must be *IdempotencyKey to count.
			star, ok := field.Type.(*ast.StarExpr)
			if !ok {
				continue
			}
			if id, ok := star.X.(*ast.Ident); ok && id.Name == "IdempotencyKey" {
				out[ts.Name.Name] = true
			}
		}
		return true
	})
	return out
}

// genParamsName matches `gen.NameParams` in a CompositeLit.Type and
// returns "NameParams". Returns "", false when the type isn't a gen
// package selector.
func genParamsName(e ast.Expr) (string, bool) {
	se, ok := e.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	pkg, ok := se.X.(*ast.Ident)
	if !ok || pkg.Name != "gen" {
		return "", false
	}
	if !strings.HasSuffix(se.Sel.Name, "Params") {
		return "", false
	}
	return se.Sel.Name, true
}

// TestSpecDrift_FlagDescriptionEnumsMatchSpec asserts every FlagDef
// whose Description starts with a "tok|tok|tok" run matches the spec
// enum at the corresponding field. Catches the booking-status /
// gift-cert-status / transaction-type drift class.
func TestSpecDrift_FlagDescriptionEnumsMatchSpec(t *testing.T) {
	spec := loadSpecDoc(t)
	// Driven by the LIVE cobra tree, with the AST consulted only for the
	// JSONBodyFromArgs field map, which exists nowhere else.
	//
	// Two rewrites got here. The first read descriptions from the AST, so
	// hoisting one into a const took it out of view. The second read them live
	// but still ITERATED the AST's flag list — and `parseFlagsLit` returns nil
	// unless `Flags:` is a composite literal, which neither `bulk-delete`
	// (`Flags: availabilityScopeFlags()`) nor the bulk-update CommandDef
	// (`Flags: flags`) is. So every flag on the five bulk-update subcommands,
	// `--operator` among them, was still unchecked: a bogus token added to its
	// enum description left the whole suite green. Iterating the live index
	// means a flag is checked because it EXISTS on the command, not because of
	// how its declaration happens to be written.
	live := liveFlagUsages(t)
	fieldMaps := astFieldMaps(t)
	compared := 0
	for key, usages := range live {
		op := spec.findOp(key.Verb, key.Path)
		if op == nil {
			continue // already reported by the FieldMap test
		}
		jsonKey := fieldMaps[key.Verb+" "+key.Path][key.Flag]
		if jsonKey == "" {
			jsonKey = kebabToSnake(key.Flag)
		}
		var specEnum []string
		if sf := spec.bodyField(op, jsonKey); sf != nil && sf.Enum != nil {
			specEnum = sf.Enum
		} else if qp, ok := op.QueryParams[jsonKey]; ok && qp.Enum != nil {
			specEnum = qp.Enum
		}
		if specEnum == nil {
			// The spec does not constrain this field with an enum — the
			// description's pipes document valid client values the server does
			// not enforce. Skip.
			continue
		}
		// Several commands can share one operation (the five bulk-update
		// subcommands do), so every distinct description for the key is
		// checked rather than one standing in for the rest.
		for _, usage := range usages {
			tokens := extractEnumTokens(usage)
			if tokens == nil {
				continue
			}
			compared++
			if !docscan.SameValues(tokens, specEnum) {
				t.Errorf("%s %s: flag --%s description tokens %v don't match spec enum %v",
					key.Verb, key.Path, key.Flag, tokens, specEnum)
			}
		}
	}

	// Fail closed, with a floor rather than just non-zero: a traversal that
	// quietly stopped resolving most flags would still clear a `> 0` check.
	// 48 is the count at cli-v1 1.74.0, which added `availabilities delete
	// --airbnb-reason`; raise it, never lower it.
	const floor = 48
	if compared < floor {
		t.Fatalf("compared only %d flag description enum runs, want at least %d — "+
			"the walker lost coverage rather than the descriptions getting cleaner", compared, floor)
	}
	t.Logf("compared %d flag description enum runs against the spec", compared)
}

// astFieldMaps indexes each operation's JSONBodyFromArgs flag-to-JSON-key map,
// the one thing the live cobra tree does not carry.
//
// Keyed "VERB /path". Where several CommandDefs share an operation their maps
// are merged; a flag appearing in more than one with DIFFERENT keys is reported
// rather than silently resolved to whichever was walked last.
func astFieldMaps(t *testing.T) map[string]map[string]string {
	t.Helper()
	out := map[string]map[string]string{}
	for _, c := range walkInventoryCmdLits(t) {
		if c.Verb == "" || c.Path == "" || len(c.FieldMap) == 0 {
			continue
		}
		k := c.Verb + " " + c.Path
		if out[k] == nil {
			out[k] = map[string]string{}
		}
		for flag, jsonKey := range c.FieldMap {
			if prev, ok := out[k][flag]; ok && prev != jsonKey {
				t.Errorf("%s: --%s maps to %q in one CommandDef and %q in another; "+
					"the enum check cannot pick between them", k, flag, prev, jsonKey)
				continue
			}
			out[k][flag] = jsonKey
		}
	}
	return out
}

// liveFlagKey identifies one flag on one spec operation.
type liveFlagKey struct {
	Verb string
	Path string
	Flag string
}

// liveFlagUsages indexes every registered flag's REAL description — what cobra
// will print — by the operation its command is annotated with. Several commands
// may share one operation, so the value is the set of distinct descriptions
// found, deduplicated but never collapsed to one.
func liveFlagUsages(t *testing.T) map[liveFlagKey][]string {
	t.Helper()
	out := map[liveFlagKey][]string{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		verb, path := c.Annotations["verb"], c.Annotations["path"]
		if verb != "" && path != "" {
			c.LocalFlags().VisitAll(func(f *pflag.Flag) {
				if globalFlagNames[f.Name] {
					return
				}
				k := liveFlagKey{verb, path, f.Name}
				for _, seen := range out[k] {
					if seen == f.Usage {
						return
					}
				}
				out[k] = append(out[k], f.Usage)
			})
		}
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	walk(Cmd())
	if len(out) == 0 {
		t.Fatal("indexed 0 live flags — the walker is broken")
	}
	return out
}

// abilityConstValue maps the `Ability:` field's AST expression to the
// wire string the constant carries. The field is written as a qualified
// constant (`invpkg.CS`) in every production CommandDef; anything else
// returns "" and is reported as unrecognized by the caller rather than
// silently passing.
func abilityConstValue(e ast.Expr) string {
	se, ok := e.(*ast.SelectorExpr)
	if !ok {
		return ""
	}
	if x, ok := se.X.(*ast.Ident); !ok || x.Name != "invpkg" {
		return ""
	}
	switch se.Sel.Name {
	case "Read":
		return "cli:read"
	case "Write":
		return "cli:write"
	case "CS":
		return "cli:cs"
	}
	return ""
}

// TestSpecDrift_AbilitiesMatchSpec locks each CommandDef's Ability to the
// spec. Abilities are hand-mirrored (D34) because the spec states them in
// prose rather than as an enum, and that hand-mirroring has now drifted
// twice: bookings cancel (issue #19) and gift-certs void (spec 1.1.0 moved
// it to cli:cs while the CommandDef kept cli:write and a comment citing a
// spec line number that had since moved).
//
// A wrong Ability breaks in both directions. Too permissive and preflight
// waves a token through into a server 403, wasting the local gate that
// exists precisely to avoid that round trip. Too restrictive and we refuse
// a call the server would have allowed.
//
// Two checks, because the spec exposes the cli:cs set two different ways
// and neither alone is sufficient:
//
//  1. Per-operation: an operation whose `description` says "Requires the
//     `cli:X` ability" pins every CommandDef bound to that (verb, path).
//     Exact, but the spec only annotates a couple of operations.
//  2. Cardinality: the securitySchemes prose commits to a specific number
//     of cli:cs routes ("the five routes gated on `abilities:cli:cs`").
//     Coarse, but it covers the routes check 1 says nothing about — a
//     route silently entering or leaving the CS set moves the count.
//
// Check 2 counts distinct (verb, path) pairs, not CommandDefs: resend
// confirmation is deliberately exposed as two commands (`bookings
// resend-confirmation` and `notifications resend`) over one route.
func TestSpecDrift_AbilitiesMatchSpec(t *testing.T) {
	cmds := walkInventoryCmdLits(t)
	if len(cmds) == 0 {
		t.Fatal("no CommandDef literals found — AST walker broken")
	}

	// --- Check 1: operations that name their required ability in prose. ---
	for opKey, ability := range specDeclaredAbilities(t) {
		matched := 0
		for _, c := range cmds {
			if c.Verb+" "+c.Path != opKey {
				continue
			}
			matched++
			if c.Ability != ability {
				got := c.Ability
				if got == "" {
					got = "(unset or unrecognized)"
				}
				t.Errorf("[%s] %q (%s): binds Ability %s, but the spec's operation description requires %s",
					c.File, c.Use, opKey, got, ability)
			}
		}
		if matched == 0 {
			t.Errorf("spec declares %s on %s but no CommandDef binds that route", ability, opKey)
		}
	}

	// --- Check 2: the cli:cs route count the spec commits to. ---
	want := specCSRouteCount(t)
	routes := map[string]bool{}
	for _, c := range cmds {
		if c.Ability == "cli:cs" {
			routes[c.Verb+" "+c.Path] = true
		}
	}
	if len(routes) != want {
		var got []string
		for r := range routes {
			got = append(got, r)
		}
		sort.Strings(got)
		t.Errorf("CLI binds %d distinct cli:cs routes, spec says %d.\nBound: %v\n"+
			"Either a route moved between cli:write and cli:cs, or the spec's count changed — reconcile against the securitySchemes ability table.",
			len(routes), want, got)
	}
}

// specDeclaredAbilities returns "VERB /path" → "cli:x" for every operation
// whose description states its required ability outright.
func specDeclaredAbilities(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	out, err := parseSpecDeclaredAbilities(data)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return out
}

// declaredAbilityRe matches the phrasing the spec uses when it pins an
// operation's ability inline: "Requires the `cli:cs` ability".
var declaredAbilityRe = regexp.MustCompile("Requires the `(cli:[a-z]+)` ability")

// parseSpecDeclaredAbilities is the pure half of specDeclaredAbilities: spec
// bytes in, "VERB /path" → "cli:x" out. Split from the testing.T wrapper so
// the regexp and the empty-result guard are directly unit-testable — the
// guard exists to catch a spec rewording, and a guard that has never been
// exercised is a guard nobody has checked.
func parseSpecDeclaredAbilities(data []byte) (map[string]string, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("yaml.Unmarshal: %w", err)
	}
	out := map[string]string{}
	paths, _ := raw["paths"].(map[string]any)
	for path, pv := range paths {
		verbs, ok := pv.(map[string]any)
		if !ok {
			continue
		}
		for verb, op := range verbs {
			if !isHTTPVerb(verb) {
				continue
			}
			opMap, ok := op.(map[string]any)
			if !ok {
				continue
			}
			desc, _ := opMap["description"].(string)
			if m := declaredAbilityRe.FindStringSubmatch(desc); m != nil {
				out[strings.ToUpper(verb)+" "+path] = m[1]
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no operation description declares a required ability — the spec's phrasing changed; re-anchor declaredAbilityRe")
	}
	return out, nil
}

// specCSRouteCount reads the number of cli:cs routes out of the ability
// table in the securitySchemes description ("the five routes gated on
// `abilities:cli:cs`"). Written as an English numeral in prose, so it is
// matched against a small word list.
//
// A miss is a hard failure, not a skip: the whole point of this test is
// that an unnoticed change in the CS set ships. If the spec rewords the
// sentence, that is exactly when a human should re-read the table.
func specCSRouteCount(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	n, err := parseCSRouteCount(data)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return n
}

// csRouteCountRe matches the sentence in the securitySchemes ability table
// that commits to a specific number of cli:cs routes.
var csRouteCountRe = regexp.MustCompile("the ([a-z]+) routes gated on `abilities:cli:cs`")

// numeralWords maps the English numerals the spec plausibly uses. Both this
// map and csRouteCountRe are the failure-prone parts of the cardinality
// check, so parseCSRouteCount is split out and unit-tested directly.
var numeralWords = map[string]int{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
}

func parseCSRouteCount(data []byte) (int, error) {
	m := csRouteCountRe.FindSubmatch(data)
	if m == nil {
		return 0, errors.New("could not find the cli:cs route count in the spec's ability table — the wording changed; re-read the securitySchemes table and re-anchor csRouteCountRe")
	}
	n, ok := numeralWords[string(m[1])]
	if !ok {
		return 0, fmt.Errorf("cli:cs route count %q is not a numeral this test knows — extend numeralWords", m[1])
	}
	return n, nil
}

// TestSpecDriftHelpers_ParseAbilityAnnotations covers the parsing that
// TestSpecDrift_AbilitiesMatchSpec depends on, including the guards that
// only fire when the spec's prose changes. Those guards are the reason the
// drift check can't silently pass on a reworded spec, so they get fixtures
// rather than waiting for a real rewording to exercise them.
func TestSpecDriftHelpers_ParseAbilityAnnotations(t *testing.T) {
	t.Run("declared abilities: happy path", func(t *testing.T) {
		got, err := parseSpecDeclaredAbilities([]byte(`
paths:
  /gift-certs/issued/{id}/void:
    post:
      description: |
        Requires the ` + "`cli:cs`" + ` ability. Voiding kills an instrument.
    get:
      description: No ability stated here.
  /products:
    post:
      description: |
        Requires the ` + "`cli:write`" + ` ability.
`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := map[string]string{
			"POST /gift-certs/issued/{id}/void": "cli:cs",
			"POST /products":                    "cli:write",
		}
		if len(got) != len(want) {
			t.Fatalf("got %d entries %v, want %d %v", len(got), got, len(want), want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("got[%q] = %q, want %q", k, got[k], v)
			}
		}
	})

	t.Run("declared abilities: rewording is an error, not an empty pass", func(t *testing.T) {
		// The exact failure mode the guard exists for: a spec that still
		// describes the ability, in words the regexp no longer matches.
		_, err := parseSpecDeclaredAbilities([]byte(`
paths:
  /gift-certs/issued/{id}/void:
    post:
      description: This endpoint needs the cli:cs scope.
`))
		if err == nil {
			t.Fatal("expected an error when no description matches the phrasing, got nil — a reworded spec would silently pass the drift check")
		}
		if !strings.Contains(err.Error(), "re-anchor") {
			t.Errorf("error %q should tell the maintainer to re-anchor the regexp", err)
		}
	})

	t.Run("declared abilities: malformed yaml", func(t *testing.T) {
		if _, err := parseSpecDeclaredAbilities([]byte("paths: [unclosed")); err == nil {
			t.Fatal("expected a yaml error, got nil")
		}
	})

	t.Run("cs route count: happy path", func(t *testing.T) {
		n, err := parseCSRouteCount([]byte("plus issued gift-cert **void** — the five routes gated on `abilities:cli:cs` (they sit in two groups)."))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if n != 5 {
			t.Errorf("got %d, want 5", n)
		}
	})

	t.Run("cs route count: rewording is an error", func(t *testing.T) {
		_, err := parseCSRouteCount([]byte("the 5 routes gated on `abilities:cli:cs`"))
		if err == nil {
			t.Fatal("expected an error when the numeral is a digit, got nil")
		}
		if !strings.Contains(err.Error(), "re-anchor") {
			t.Errorf("error %q should tell the maintainer to re-anchor the regexp", err)
		}
	})

	t.Run("cs route count: unknown numeral", func(t *testing.T) {
		_, err := parseCSRouteCount([]byte("the eleven routes gated on `abilities:cli:cs`"))
		if err == nil {
			t.Fatal("expected an error for a numeral outside the word list, got nil")
		}
		if !strings.Contains(err.Error(), "numeralWords") {
			t.Errorf("error %q should name the map to extend", err)
		}
	})
}

// TestSpecDriftHelpers_AbilityConstValue covers the AST→wire-string mapping,
// including the unrecognized-expression fallback that no production
// CommandDef reaches today (all of them write invpkg.Read/Write/CS). A
// CommandDef that stopped using the qualified constant would otherwise read
// as ability "" and slip past the mismatch check as a false pass.
func TestSpecDriftHelpers_AbilityConstValue(t *testing.T) {
	cases := []struct {
		expr string
		want string
	}{
		{"invpkg.Read", "cli:read"},
		{"invpkg.Write", "cli:write"},
		{"invpkg.CS", "cli:cs"},
		{"invpkg.Unknown", ""}, // new constant the mapper doesn't know
		{"inventory.CS", ""},   // different package qualifier
		{"CS", ""},             // dot-imported / unqualified
		{`"cli:cs"`, ""},       // raw string instead of the constant
	}
	for _, tc := range cases {
		e, err := parser.ParseExpr(tc.expr)
		if err != nil {
			t.Fatalf("ParseExpr(%q): %v", tc.expr, err)
		}
		if got := abilityConstValue(e); got != tc.want {
			t.Errorf("abilityConstValue(%s) = %q, want %q", tc.expr, got, tc.want)
		}
	}
}

// currencyReq records how a request schema treats its `currency` property.
type currencyReq struct {
	Declared bool // the schema has a `currency` property at all
	Required bool // ...and lists it in `required:`
}

// parseCurrencyRequirements maps "#/components/schemas/X" → how schema X
// treats `currency`. Split from the testing.T wrapper so the required-list
// handling is unit-testable.
func parseCurrencyRequirements(data []byte) (map[string]currencyReq, error) {
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("yaml.Unmarshal: %w", err)
	}
	comps, _ := raw["components"].(map[string]any)
	schemas, _ := comps["schemas"].(map[string]any)
	out := map[string]currencyReq{}
	for name, s := range schemas {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		props, _ := m["properties"].(map[string]any)
		if _, has := props["currency"]; !has {
			continue
		}
		req := currencyReq{Declared: true}
		if reqList, ok := m["required"].([]any); ok {
			for _, r := range reqList {
				if s, _ := r.(string); s == "currency" {
					req.Required = true
					break
				}
			}
		}
		out["#/components/schemas/"+name] = req
	}
	if len(out) == 0 {
		return nil, errors.New("no request schema declares a `currency` property — the spec's money shape changed; re-check parseCurrencyRequirements")
	}
	return out, nil
}

// TestSpecDrift_CurrencyFlagTracksSpecRequirement locks a deliberate
// asymmetry that reads like an oversight and has already been reported as
// one: the CLI exposes --currency on the three CREATE commands whose spec
// schema lists currency in `required:`, and on NOTHING else — not on any
// update, not on `gift-certificates issue`, not on `pricing-tiers create`.
//
// The omission is the point. None of these tables has a currency column, so
// the field is dropped on persist ("There is no per-record currency to
// change", cli-v1.yaml). Since spec 1.4.0 it is also validated against the
// account currency. Where the spec makes it optional, sending it therefore
// has exactly two outcomes: it matches and changes nothing, or it mismatches
// and takes the whole write down with a 422. A flag whose best case is a
// no-op and whose worst case is a failed update is a footgun, and an agent
// driving the CLI is exactly who trips it — spec 1.4.0's own changelog
// describes an agent relaying a bogus currency back to an operator as
// confirmation. Where the spec makes it required we have no choice, so it
// gets a flag.
//
// Callers who genuinely need to send it on an optional endpoint still can,
// via --data '{"currency":"EUR"}'.
//
// If a future spec gives one of these tables a real currency column, this
// test fails and the flag should be added deliberately rather than by
// pattern-matching against create.
//
// conditionallyRequiredCurrency records the schemas where `required:` cannot
// answer the question, because the requirement is conditional on ANOTHER field
// in the same body. The rule above is binary and those schemas are a third
// state, so each one is named here with what makes it required — not
// suppressed, decided.
var conditionallyRequiredCurrency = map[string]string{
	// 1.47.0. StoreBookingRequest.deposit is money ALREADY RECEIVED and
	// `currency` is "Required alongside a NON-ZERO deposit, and must equal the
	// account currency". So unlike the six optional-currency schemas this flag
	// is neither a no-op nor a footgun: without it --deposit is unusable for
	// any non-zero amount except through --data, and the whole point of the
	// field is that the server validates the currency rather than converting,
	// so the amount is recorded exactly as sent. `bookings create` refuses a
	// non-zero --deposit with no --currency locally; see
	// validateStoreBookingBody.
	"#/components/schemas/StoreBookingRequest": "required alongside a non-zero deposit",
}

func TestSpecDrift_CurrencyFlagTracksSpecRequirement(t *testing.T) {
	data, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	reqs, err := parseCurrencyRequirements(data)
	if err != nil {
		t.Fatalf("%v", err)
	}
	spec := loadSpecDoc(t)

	checked := 0
	for _, c := range walkInventoryCmdLits(t) {
		op := spec.findOp(c.Verb, c.Path)
		if op == nil || op.BodyRef == "" {
			continue
		}
		cr, ok := reqs[op.BodyRef]
		if !ok || !cr.Declared {
			continue // this operation's body has no currency property
		}
		if why, conditional := conditionallyRequiredCurrency[op.BodyRef]; conditional {
			// Still counted, so a schema leaving this map does not silently
			// drop out of the census the floor check below guards.
			checked++
			t.Logf("%s: currency is conditionally required (%s) — the required-list rule does not decide it", op.BodyRef, why)
			continue
		}
		checked++

		hasFlag := false
		for _, f := range c.Flags {
			if f.Name == "currency" {
				hasFlag = true
				break
			}
		}
		switch {
		case cr.Required && !hasFlag:
			t.Errorf("[%s] %q (%s %s): spec lists currency in `required:` on %s, but the command declares no --currency flag — the request cannot be built",
				c.File, c.Use, c.Verb, c.Path, op.BodyRef)
		case !cr.Required && hasFlag:
			t.Errorf("[%s] %q (%s %s): spec makes currency OPTIONAL on %s, but the command declares a --currency flag. "+
				"Optional currency is dropped on persist and validated against the account currency, so the flag can only no-op or 422 the write. "+
				"Remove it, or update this test if the field became storable.",
				c.File, c.Use, c.Verb, c.Path, op.BodyRef)
		}
	}
	if checked == 0 {
		t.Fatal("no command was matched to a currency-bearing request schema — the walker or the spec's schema names changed")
	}
}

// TestSpecDriftHelpers_ParseCurrencyRequirements covers the required-list
// handling, including the guard that fires if the spec's money shape changes
// out from under the rule above.
func TestSpecDriftHelpers_ParseCurrencyRequirements(t *testing.T) {
	got, err := parseCurrencyRequirements([]byte(`
components:
  schemas:
    CreateThingRequest:
      required: [name, currency]
      properties:
        name: { type: string }
        currency: { type: string }
    UpdateThingRequest:
      properties:
        currency: { type: string }
    NoCurrencyRequest:
      required: [name]
      properties:
        name: { type: string }
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c := got["#/components/schemas/CreateThingRequest"]; !c.Declared || !c.Required {
		t.Errorf("CreateThingRequest: got %+v, want declared+required", c)
	}
	if c := got["#/components/schemas/UpdateThingRequest"]; !c.Declared || c.Required {
		t.Errorf("UpdateThingRequest: got %+v, want declared, not required", c)
	}
	if _, ok := got["#/components/schemas/NoCurrencyRequest"]; ok {
		t.Error("NoCurrencyRequest has no currency property and must not appear in the map")
	}

	if _, err := parseCurrencyRequirements([]byte("components: {schemas: {Foo: {properties: {name: {type: string}}}}}")); err == nil {
		t.Fatal("expected an error when no schema declares currency, got nil — a spec reshape would silently disable the flag rule")
	}
}

// -----------------------------------------------------------------------------
// Flag TYPE vs spec type.
//
// Closes the hole TODOS.md recorded for a long time: every other drift check
// compares flag NAMES, JSON keys, enums and abilities, and none of them compares
// a flag's Go type against the type the spec gives that parameter. So the CLI
// declared `string` flags against `type: integer` query params for several
// releases and nothing noticed — until upstream tightened the generated types
// and the compiler noticed for us, in twelve places at once.
//
// A compiler catching it is luck, not a guard: it only worked because codegen
// happened to produce a mismatched Go type. A `string` flag against a `type:
// integer` param that oapi-codegen still models as *string would sail through.
//
// This reads the LIVE cobra tree, not the AST. That is deliberate and it is the
// single most important design decision in this test: an AST walker reads a
// non-literal field value as EMPTY and skips the entity in SILENCE, so a
// loop-built Flags list would simply not be checked and the count-based
// fail-closed guard below could not tell. `bindCommands` annotates verb/path
// onto the live command precisely so tests can work from the real object.
// -----------------------------------------------------------------------------

// globalFlagNames are added to every command by bindCommands, not declared by a
// CommandDef, so they have no spec parameter to compare against.
var globalFlagNames = map[string]bool{
	"data": true, "dry-run": true, "format": true, "idempotency-key": true,
	"profile": true, "verbose": true, "help": true,
}

// flagTypeExceptions are flags whose declared type deliberately differs from the
// spec's scalar type. Key: "VERB /path --flag". Value: why.
var flagTypeExceptions = map[string]string{}

// expectedFlagType maps a spec scalar type to the CommandDef flag type that
// carries it. Returns "" when the spec type is not an unambiguous scalar, in
// which case this test asserts nothing rather than guessing.
func expectedFlagType(specType string) string {
	switch specType {
	case "integer":
		return "int"
	case "boolean":
		return "bool"
	case "string":
		return "string"
	default:
		// "array", "object", a union, or absent. A union is the interesting one:
		// `include` is "one value or a list of them" and `PositiveIntegerId` is
		// "an integer or a digit string", and in both cases more than one flag
		// type is legitimate. Asserting here would manufacture false failures.
		return ""
	}
}

func TestSpecDrift_FlagTypesMatchSpecTypes(t *testing.T) {
	doc := loadSpecDoc(t)

	// The comparison reads cobra's own type name straight off the live flag
	// (pflag.Flag.Value.Type()) and compares it with what expectedFlagType
	// derives from the spec. There is deliberately no CommandDef-type-to-cobra-name
	// lookup table here: a table would be a third statement of the mapping that
	// could drift from the two real ones.
	//
	// "json" flags are registered as cobra strings and validated on collection;
	// the spec types those fields as object/array, which expectedFlagType
	// declines to assert on.

	checked := 0
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		verb, path := c.Annotations["verb"], c.Annotations["path"]
		if verb != "" && path != "" {
			op := doc.ops[verb+" "+path]
			if op != nil {
				c.Flags().VisitAll(func(f *pflag.Flag) {
					if globalFlagNames[f.Name] {
						return
					}
					param := strings.ReplaceAll(f.Name, "-", "_")

					// Query parameter first, then the request body.
					var field *specField
					if qp, ok := op.QueryParams[param]; ok {
						field = qp
					} else if op.BodyRef != "" {
						if flat, ok := doc.schemas[op.BodyRef]; ok {
							field = flat[param]
						}
					} else if op.BodyInline != nil {
						field = op.BodyInline[param]
					}
					if field == nil {
						// No spec field by this name. Whether that is a problem
						// is the other tests' question (field maps, coverage);
						// this one only compares types it can resolve.
						return
					}
					want := expectedFlagType(field.Type)
					if want == "" {
						return
					}
					// Count the COMPARISON, not the match. Counting only
					// matches meant a run in which every flag type disagreed
					// reported "the walker is broken, not the CLI" — pointing
					// the reader away from the real failure.
					checked++
					got := f.Value.Type()
					if got == want {
						return
					}
					key := verb + " " + path + " --" + f.Name
					if reason, ok := flagTypeExceptions[key]; ok {
						t.Logf("allowed flag-type exception: %s (%s)", key, reason)
						return
					}
					t.Errorf("[%s] --%s is declared %q but the spec types %s as %q (want a %q flag).\n"+
						"      A flag whose type disagrees with the spec either fails to compile against the "+
						"generated client or silently sends the wrong JSON type.",
						c.CommandPath(), f.Name, got, param, field.Type, want)
				})
			}
		}
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	walk(Cmd())

	// Guard the guard. A walker that resolves nothing passes vacuously, which is
	// exactly the silent-skip failure this test is built to avoid.
	if checked == 0 {
		t.Fatal("resolved 0 flag/spec type pairs — the walker or the spec parser is broken, not the CLI")
	}
	t.Logf("compared %d flag types against spec parameter types", checked)
}

// TestSpecDrift_FlagMaxMatchesSpecMaximum is the spec→flag direction for upper
// bounds, and the mirror of the `minimum`/`Min` pairing.
//
// The gap it closes: `FlagDef.Max` was added to end the "lower bound alone was
// enforced" asymmetry, and the only reader of it
// (TestWire_FlagDefMaxIsEnforcedForEveryBoundedFlag) asserts that a DECLARED
// bound is enforced. That cannot see a bound the spec declares and the CommandDef
// omits — so `--limit` kept advertising "(1-200, default 50)" in its own help
// text while passing 201 straight to a server whose spec caps it at 200, which
// is verbatim the failure the statistics lane already paid for and the one
// FlagDef.Max exists to prevent.
//
// Reads the LIVE cobra tree for the flags and the annotation, for the reason
// the rest of this package does, and parses the spec's `maximum` directly
// rather than teaching specDoc about it — the same choice, for the same reason,
// as parseCurrencyRequirements and specRequires.
//
// Float flags are out of scope: FlagDef.Max is an int bound, so a spec maximum
// on a float field (`discount_pct`, 0-100) cannot be expressed by it. Those are
// listed as unbounded rather than silently passed.
//
// Value: protects=every int flag whose spec parameter or body field declares a maximum carries the matching FlagDef.Max; fails_when=a flag with a spec maximum is added or kept with no Max, or its Max drifts from the spec's number; why_new=nothing compared a spec maximum against the CLI and 27 --limit flags were unbounded against a documented cap; seam=none
func TestSpecDrift_FlagMaxMatchesSpecMaximum(t *testing.T) {
	maxima := specMaxima(t)
	if len(maxima) == 0 {
		t.Fatal("parsed no spec maxima — the reader broke, not the CLI")
	}

	var missing, wrong, invented, floats []string
	checked := 0

	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		verb, path := c.Annotations["verb"], c.Annotations["path"]
		if verb != "" && path != "" {
			declared := map[string]int{}
			for _, pair := range strings.Split(c.Annotations["intMaxes"], ",") {
				name, rawMax, ok := strings.Cut(pair, "=")
				if !ok {
					continue
				}
				if n, err := strconv.Atoi(rawMax); err == nil {
					declared[name] = n
				}
			}
			c.LocalFlags().VisitAll(func(f *pflag.Flag) {
				want, ok := maxima[verb+" "+path+"."+kebabToSnake(f.Name)]
				if !ok {
					// The OTHER direction, and the one that let an invented
					// bound ship: a flag declaring Max where the spec declares
					// no maximum is a CLI-only refusal of a value the server
					// takes. `TimeValue.day_count` has only `default: 0`, and a
					// 365 copied from the create/update schemas made the
					// documented same-day value unreachable on that path.
					if got, present := declared[f.Name]; present {
						invented = append(invented, fmt.Sprintf(
							"%s --%s declares Max %d, but the spec declares no maximum for it",
							c.CommandPath(), f.Name, got))
					}
					return
				}
				switch f.Value.Type() {
				case "int":
					checked++
					got, present := declared[f.Name]
					switch {
					case !present:
						missing = append(missing, fmt.Sprintf("%s --%s (spec maximum %d)",
							c.CommandPath(), f.Name, want))
					case got != want:
						wrong = append(wrong, fmt.Sprintf("%s --%s declares Max %d, spec says %d",
							c.CommandPath(), f.Name, got, want))
					}
				case "float64", "float32":
					floats = append(floats, fmt.Sprintf("%s --%s (spec maximum %d; FlagDef.Max is an int bound)",
						c.CommandPath(), f.Name, want))
				}
			})
		}
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	walk(Cmd())

	sort.Strings(missing)
	sort.Strings(wrong)
	if len(missing) > 0 {
		t.Errorf("%d int flag(s) whose spec parameter declares a maximum carry no FlagDef.Max:\n  %s\n\n"+
			"An advertised bound the CLI does not enforce costs a round trip to have the CLI's own "+
			"help text read back as a server validation failure. Declare Max, or widen this test's "+
			"scope deliberately.", len(missing), strings.Join(missing, "\n  "))
	}
	if len(wrong) > 0 {
		t.Errorf("%d flag bound(s) disagree with the spec:\n  %s", len(wrong), strings.Join(wrong, "\n  "))
	}
	sort.Strings(invented)
	if len(invented) > 0 {
		t.Errorf("%d flag(s) declare an upper bound the spec does not:\n  %s\n\n"+
			"A bound the contract does not state is a CLI-only refusal: the server accepts the "+
			"value and the CLI never sends it. Drop the Max, or get the bound into the spec.",
			len(invented), strings.Join(invented, "\n  "))
	}
	for _, f := range floats {
		t.Logf("not bounded (float flag): %s", f)
	}

	const floor = 20
	if checked < floor {
		t.Fatalf("compared only %d int flags against a spec maximum, want at least %d — the spec "+
			"reader or the tree walker lost coverage", checked, floor)
	}

	// A single count is satisfied by the query-parameter branch alone (26 of the
	// 31 comparisons come from the shared Limit $ref), so the request-body walk
	// could stop resolving and this test would stay green. Name one key from
	// each construction pattern instead: a count proves the extractor found
	// SOMETHING, never that it found EVERYTHING.
	for _, probe := range []struct{ what, key string }{
		{"a $ref'd component query parameter", "GET /products.limit"},
		{"an inline query parameter", "GET /resource-calendar.limit"},
		{"a request-body property", "POST /pricing-categories.max_per_resource"},
		{"a request-body property on a composed schema", "POST /availabilities.day_count"},
	} {
		if _, ok := maxima[probe.key]; !ok {
			t.Errorf("specMaxima lost %s (%s): the reader stopped resolving that shape, so every "+
				"bound reached only through it is now unchecked", probe.what, probe.key)
		}
	}
	t.Logf("compared %d int flag bounds against the spec", checked)
}

// specMaxima maps "VERB /path.field" → the `maximum` the spec declares for that
// query parameter or request-body property. Resolves a `$ref` one level, which
// is how the shared Limit parameter reaches most list operations.
func specMaxima(t *testing.T) map[string]int { return specBounds(t, "maximum") }

// specBounds maps "VERB /path.field" -> the named JSON Schema bound the spec
// declares for that query parameter or request-body property.
func specBounds(t *testing.T, keyword string) map[string]int {
	t.Helper()
	raw, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}

	resolve := func(n any) map[string]any {
		m, _ := n.(map[string]any)
		for i := 0; i < 8 && m != nil; i++ {
			ref, ok := m["$ref"].(string)
			if !ok {
				return m
			}
			cur := any(doc)
			for _, seg := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
				cm, ok := cur.(map[string]any)
				if !ok {
					return nil
				}
				cur = cm[seg]
			}
			m, _ = cur.(map[string]any)
		}
		return m
	}
	intOf := func(v any) (int, bool) {
		switch n := v.(type) {
		case int:
			return n, true
		case float64:
			return int(n), true
		}
		return 0, false
	}

	out := map[string]int{}
	paths, _ := doc["paths"].(map[string]any)
	for path, item := range paths {
		pm, _ := item.(map[string]any)
		for method, opAny := range pm {
			switch method {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			op, _ := opAny.(map[string]any)
			key := strings.ToUpper(method) + " " + path

			// Query parameters, including a $ref'd component parameter.
			params, _ := op["parameters"].([]any)
			for _, p := range params {
				pr := resolve(p)
				if pr == nil {
					continue
				}
				name, _ := pr["name"].(string)
				sch := resolve(pr["schema"])
				if name == "" || sch == nil {
					continue
				}
				if n, ok := intOf(sch[keyword]); ok {
					out[key+"."+name] = n
				}
			}

			// Request-body properties.
			rb := resolve(op["requestBody"])
			if rb == nil {
				continue
			}
			content, _ := rb["content"].(map[string]any)
			aj, _ := content["application/json"].(map[string]any)
			body := resolve(aj["schema"])
			if body == nil {
				continue
			}
			// Flatten one allOf level, which is how the bookable-product and
			// envelope schemas compose.
			schemas := []map[string]any{body}
			if allOf, ok := body["allOf"].([]any); ok {
				for _, sub := range allOf {
					if m := resolve(sub); m != nil {
						schemas = append(schemas, m)
					}
				}
			}
			for _, sch := range schemas {
				props, _ := sch["properties"].(map[string]any)
				for name, propAny := range props {
					prop := resolve(propAny)
					if prop == nil {
						continue
					}
					if n, ok := intOf(prop[keyword]); ok {
						out[key+"."+name] = n
					}
				}
			}
		}
	}
	return out
}

// TestSpecDrift_FlagMinMatchesSpecMinimum is the mirror the Max assertion's own
// doc comment promised and this sync did not have.
//
// It is not symmetry for its own sake: the absence of this direction is exactly
// how a regression shipped inside this PR. Rolling `Max` out across the int
// flags also stamped `Min: 1` onto `--day-count`, whose spec `minimum` is **0**
// with `default: 0` and whose documentation calls 0 "an ordinary same-day
// session" — so collapsing a multi-day departure back to one day became
// locally unreachable, and nothing failed. `intMins` had exactly one reader
// (TestWire_FlagDefMaxIsEnforcedForEveryBoundedFlag's sibling), and it checks
// that a DECLARED bound is enforced, never that the bound is the contract's.
//
// A flag may legitimately declare Min where the spec declares none: `minimum: 0`
// is the JSON Schema default for an unsigned id and several ids are typed
// `PositiveIntegerId` through a $ref this reader does not follow. So a Min the
// spec does not state is reported as unverified rather than failed, while a Min
// that CONTRADICTS a stated minimum fails.
//
// Both inequalities fail, and both absences are accounted for, because this
// started out half a mirror. It failed only on `got > want`, so a bound looser
// than the contract passed silently, and it returned early when the flag
// declared no Min at all, so a spec floor with no local bound was never
// compared. The Max side had already closed the second of those with its
// `missing` arm.
//
// Of those two, `missing` is the one that does the work TODAY, and the
// distinction matters for anyone reading the `got != want` line as proven: every
// minimum the spec currently states is 0 or 1, and the only declarable Min below
// 1 is 0 — which, because FlagDef.Min's zero value means unbounded, is
// indistinguishable from declaring nothing and lands in `missing`. So the
// under-minimum hole is closed by `missing`, and `got != want` is a guard that
// becomes reachable the first time upstream states a minimum above 1. It is kept
// because it is the correct assertion and costs nothing, not because a live flag
// exercises it.
//
// Value: protects=every int flag's lower bound equals the spec's minimum, in both directions, and no stated minimum goes undeclared; fails_when=a rollout stamps Min onto a flag whose spec minimum is lower (as happened to --day-count in this very PR), a Min drifts below a stated minimum, or a flag with a spec minimum declares no Min; why_new=nothing compared Min against the contract in either direction; seam=none
func TestSpecDrift_FlagMinMatchesSpecMinimum(t *testing.T) {
	minima := specBounds(t, "minimum")
	if len(minima) == 0 {
		t.Fatal("parsed no spec minima — the reader broke, not the CLI")
	}

	var wrong, missing, unverified, inexpressible []string
	checked := 0

	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		verb, path := c.Annotations["verb"], c.Annotations["path"]
		if verb != "" && path != "" {
			declared := map[string]int{}
			for _, pair := range strings.Split(c.Annotations["intMins"], ",") {
				name, rawMin, ok := strings.Cut(pair, "=")
				if !ok {
					continue
				}
				if n, err := strconv.Atoi(rawMin); err == nil {
					declared[name] = n
				}
			}
			c.LocalFlags().VisitAll(func(f *pflag.Flag) {
				if f.Value.Type() != "int" {
					return
				}
				got, present := declared[f.Name]
				want, stated := minima[verb+" "+path+"."+kebabToSnake(f.Name)]
				switch {
				case !stated:
					// A Min the spec does not state. `minimum: 0` is the JSON
					// Schema default for an unsigned id and several ids are
					// typed `PositiveIntegerId` through a $ref this reader does
					// not follow, so this is reported rather than failed.
					if present {
						unverified = append(unverified, fmt.Sprintf("%s --%s (Min %d; spec states no minimum here, "+
							"often a PositiveIntegerId $ref)", c.CommandPath(), f.Name, got))
					}
				case !present:
					// The spec→flag direction, and the half this test shipped
					// without: a spec that states a floor and a flag that
					// declares none accepts every value below it locally and
					// hands the server a request it refuses. This is the
					// `missing` arm the Max mirror already had.
					//
					// `minimum: 0` is exempt because FlagDef cannot express it.
					// `Min` is an int whose zero value MEANS unbounded, so
					// `Min: 0` and "no Min" are one declaration and no edit
					// could satisfy this arm. Logged so the limit is visible
					// rather than silent.
					if want == 0 {
						inexpressible = append(inexpressible, fmt.Sprintf(
							"%s --%s (spec minimum 0; FlagDef.Min's zero value means unbounded)",
							c.CommandPath(), f.Name))
						return
					}
					missing = append(missing, fmt.Sprintf("%s --%s (spec minimum %d)",
						c.CommandPath(), f.Name, want))
				default:
					// Both sides stated: the bound must be the contract's
					// number, not merely no stricter than it. `got > want`
					// alone let a looser bound pass; `got != want` closes both
					// ways, as the Max side does. The looser half is not
					// reachable with today's spec minima (see the doc comment)
					// — the `missing` arm above is what catches that in
					// practice.
					checked++
					if got != want {
						relation := "stricter than"
						consequence := "the values between are refused locally and accepted by the server"
						if got < want {
							relation = "looser than"
							consequence = "the values between are accepted locally and refused by the server"
						}
						wrong = append(wrong, fmt.Sprintf(
							"%s --%s declares Min %d, %s the spec's minimum of %d — %s",
							c.CommandPath(), f.Name, got, relation, want, consequence))
					}
				}
			})
		}
		for _, child := range c.Commands() {
			walk(child)
		}
	}
	walk(Cmd())

	sort.Strings(wrong)
	if len(wrong) > 0 {
		t.Errorf("%d flag lower bound(s) disagree with the spec:\n  %s",
			len(wrong), strings.Join(wrong, "\n  "))
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("%d flag(s) declare no Min where the spec states a minimum, so under-minimum "+
			"values reach the wire:\n  %s", len(missing), strings.Join(missing, "\n  "))
	}
	sort.Strings(unverified)
	for _, u := range unverified {
		t.Logf("Min not verified against a stated minimum: %s", u)
	}
	// One line, not 41. These are a known structural gap rather than per-flag
	// news, and printed individually they bury the `unverified` lines, which
	// are the ones worth reading.
	sort.Strings(inexpressible)
	if len(inexpressible) > 0 {
		t.Logf("%d flag(s) carry a spec minimum of 0 that FlagDef.Min cannot express "+
			"(its zero value means unbounded), so a negative value reaches the wire; see TODOS.md:\n  %s",
			len(inexpressible), strings.Join(inexpressible, "\n  "))
	}
	if checked == 0 {
		t.Fatalf("compared no flag Min against a stated spec minimum — the reader or the walker " +
			"lost coverage, and this is the direction that let --day-count's Min: 1 ship")
	}
	t.Logf("compared %d flag lower bounds against the spec (%d unverified, %d inexpressible)",
		checked, len(unverified), len(inexpressible))
}

// TestSpecDrift_NestedItemBoundsMatchSpec closes the hole the two scalar-bound
// drift tests above leave open.
//
// specBounds reads top-level query parameters and top-level request-body
// properties, which is every bound a FlagDef can carry. But four bounds in this
// package live one level deeper — inside an array's `items` schema — and so are
// hand-copied Go constants that no test compares to the contract:
//
//	companionsMaxItems    <- companions.maxItems
//	companionMaxQuantity  <- PricingCategoryCompanionInput.min_quantity.maximum
//	bookableListMin/Max   <- options / pricing_categories min/maxItems
//
// Their BEHAVIOUR is pinned (the cap bites at 21, min_quantity 1000 is
// refused), which is exactly why this direction is needed: a behavioural test
// asserting the CLI refuses entry 21 stays green forever after upstream raises
// maxItems to 50, and the CLI then refuses, locally, 30 lists the server takes.
//
// Value: protects=the four nested array-item bounds hand-copied into Go equal the spec's own numbers; fails_when=upstream moves maxItems or min_quantity's maximum and the constant is not followed, so the CLI refuses a payload the server accepts; why_new=specBounds reads only top-level properties, so no existing drift test can see an items-level bound; seam=none; no_claim=says nothing about bounds expressed as inline literals rather than named constants
func TestSpecDrift_NestedItemBoundsMatchSpec(t *testing.T) {
	raw, err := os.ReadFile("../../api/inventory/cli-v1.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	schemas, _ := doc["components"].(map[string]any)
	components, _ := schemas["schemas"].(map[string]any)
	if len(components) == 0 {
		t.Fatal("parsed no component schemas — the reader broke, not the CLI")
	}

	// dig walks a path of map keys, descending through an allOf whenever the
	// next key is not present directly: CreateBookableProductRequest composes
	// its two lists into an allOf branch rather than naming them at the top.
	var dig func(node any, path []string) (any, bool)
	dig = func(node any, path []string) (any, bool) {
		if len(path) == 0 {
			return node, true
		}
		m, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		if next, ok := m[path[0]]; ok {
			return dig(next, path[1:])
		}
		for _, sub := range toSlice(m["allOf"]) {
			if v, ok := dig(sub, path); ok {
				return v, true
			}
		}
		return nil, false
	}

	for _, tc := range []struct {
		name string
		got  int
		path []string
	}{
		{
			name: "companions.maxItems",
			got:  companionsMaxItems,
			path: []string{"CreatePricingCategoryRequest", "properties", "companions", "maxItems"},
		},
		{
			// Both halves of what the constant actually gates. One validator
			// (parseCompanionsValue) serves create AND update, so pinning only
			// the create schema leaves the update path free to drift: upstream
			// raises Update's maxItems, the constant stays on Create's number,
			// and `pricing-categories update` refuses locally a link set the
			// server takes. Same bound, two declarations, two rows.
			name: "companions.maxItems (update)",
			got:  companionsMaxItems,
			path: []string{"UpdatePricingCategoryRequest", "properties", "companions", "maxItems"},
		},
		{
			name: "companion min_quantity.maximum",
			got:  companionMaxQuantity,
			path: []string{"PricingCategoryCompanionInput", "properties", "min_quantity", "maximum"},
		},
		{
			name: "options.minItems",
			got:  bookableListMin,
			path: []string{"CreateBookableProductRequest", "properties", "options", "minItems"},
		},
		{
			name: "options.maxItems",
			got:  bookableListMax,
			path: []string{"CreateBookableProductRequest", "properties", "options", "maxItems"},
		},
		{
			name: "pricing_categories.minItems",
			got:  bookableListMin,
			path: []string{"CreateBookableProductRequest", "properties", "pricing_categories", "minItems"},
		},
		{
			name: "pricing_categories.maxItems",
			got:  bookableListMax,
			path: []string{"CreateBookableProductRequest", "properties", "pricing_categories", "maxItems"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, ok := dig(any(components), tc.path)
			if !ok {
				// Not "the CLI is wrong": the bound vanished from the spec, or
				// the schema was renamed. Either way the constant it feeds is
				// now unanchored and that is the news.
				t.Fatalf("the spec declares no %s at components.schemas.%s — the constant feeding "+
					"it (%d) is now pinned to nothing", tc.name, strings.Join(tc.path, "."), tc.got)
			}
			want, ok := node.(int)
			if !ok {
				t.Fatalf("%s is %#v, not an integer bound", tc.name, node)
			}
			if tc.got != want {
				t.Errorf("the Go constant for %s is %d, the spec says %d — a nested bound the CLI "+
					"enforces locally has drifted from the contract, so the CLI now refuses a "+
					"payload the server accepts (or accepts one it refuses)", tc.name, tc.got, want)
			}
		})
	}
}

// toSlice normalises a YAML sequence node that may be absent.
func toSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
