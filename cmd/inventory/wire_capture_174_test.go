package inventory

// Wire-level capture for the cli-v1 1.68.0 → 1.74.0 sync.
//
// Three releases in this range change what a caller may send, and each one is
// invisible to a different drift direction:
//
//   - 1.71.0/1.72.0 are documentation-only UPSTREAM and a new surface HERE. The
//     twelve single-object reads always honoured `include_trashed`; declaring it
//     is what made the CLI expose a flag per documented parameter. Both drift
//     directions now agree the flag and the parameter exist, which is exactly
//     the state the --product-id/--availability-id gate was in while it could
//     never fire. Only a request the server receives says the flag is wired.
//   - 1.73.0 changes nothing a caller sends, so there is deliberately no
//     request-shape test for it. What it changes is reach — a pricing-tier write
//     now pushes the channels and releases matching per-slot overrides — which
//     lives entirely server-side and is pinned in the help text instead.
//   - 1.74.0 adds request fields (`airbnb_reason`, `airbnb_message`, the four
//     location itinerary fields, `product_id`), one LOCAL refusal, and three
//     refusals whose actionable content is in `error.details` rather than in the
//     code or the message.
//
// The local/server split is the one this file series keeps: each LOCAL-refusal
// case asserts the server received NOTHING, and each legal pair asserts it did.
// The server-refusal cases are the mirror image and assert the request DID
// arrive, since an assertion about a response the CLI never fetched would pass
// for the wrong reason.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	invpkg "github.com/captainbook/captainbook-cli/internal/inventory"
)

// TestWire_IncludeTrashedReachesEveryByIdRead is the whole of 1.72.0 on this
// side of the wire.
//
// Twelve `show()` implementations already lifted the SoftDeletes scope when
// handed `include_trashed`; the spec simply did not say so, and this CLI exposes
// one flag per documented parameter, so `--include-trashed` existed on none of
// them. Adding twelve flags in one sync is twelve chances to declare one and
// never pass it to the generated Params — and that failure is green in both
// drift directions, which only ask whether the flag and the parameter exist.
// The repo has already paid for it once: the --product-id/--availability-id
// exclusion gate read two int flags through FlagString and could never fire,
// with the compiler, both drift directions and the whole suite green.
//
// Absence is asserted alongside presence. These closures send the parameter only
// when the flag is true, which is deliberate — the by-id reads do NOT validate
// their query, so `include_trashed=false` is as inert as omitting it, and a
// closure that sent `false` unconditionally would be indistinguishable here
// without the second half.
//
// Value: protects=--include-trashed on each of the twelve by-id reads reaches the server as include_trashed=true, and is absent when unset; fails_when=a flag is declared but never assigned to the generated Params, or is wired to send an unconditional false; why_new=both drift directions only check that the flag and the spec parameter exist, which is the exact state a gate that could never fire was already shipped in; seam=testNewRunner+fakeServer
func TestWire_IncludeTrashedReachesEveryByIdRead(t *testing.T) {
	// One row per operation the 1.72.0 note names. The spec lists twelve; the
	// count is asserted below so a row silently dropped from this table is a
	// failure rather than a smaller run.
	cases := []struct {
		name string
		args []string
		path string
	}{
		{"products get", []string{"products", "get", "pr_1"}, "/products/pr_1"},
		{"product-options get", []string{"product-options", "get", "po_1"}, "/product-options/po_1"},
		{"availabilities get", []string{"availabilities", "get", "av_1"}, "/availabilities/av_1"},
		{"pricing-categories get", []string{"pricing-categories", "get", "pc_1"}, "/pricing-categories/pc_1"},
		{"discounts get", []string{"discounts", "get", "di_1"}, "/discounts/di_1"},
		{"gift-certificates get-issued", []string{"gift-certificates", "get-issued", "gc_1"}, "/gift-certs/issued/gc_1"},
		{"customers get", []string{"customers", "get", "cu_1"}, "/customers/cu_1"},
		{"bookings get", []string{"bookings", "get", "bk_1"}, "/bookings/bk_1"},
		{"transactions get", []string{"transactions", "get", "tx_1"}, "/transactions/tx_1"},
		{"answers get", []string{"answers", "get", "an_1"}, "/answers/an_1"},
		{"questions get", []string{"questions", "get", "qu_1"}, "/questions/qu_1"},
		{"resources get", []string{"resources", "get", "re_1"}, "/resources/re_1"},
	}
	if len(cases) != 12 {
		t.Fatalf("this table covers %d reads; spec 1.72.0 declares the parameter on twelve "+
			"single-object reads, so a row was dropped", len(cases))
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, _, req, hit, err := captureReq(t, append(append([]string{}, tc.args...), "--include-trashed")...)
			if !hit {
				t.Fatalf("no request reached the server: %v", err)
			}
			// The path is asserted because every other guard reads the
			// DECLARED CommandDef.Path; a closure calling a sibling generated
			// operation would satisfy both drift directions and send
			// include_trashed to the wrong row.
			if req.Path != tc.path {
				t.Errorf("request path = %q, want %q", req.Path, tc.path)
			}
			if got := q.Get("include_trashed"); got != "true" {
				t.Errorf("include_trashed = %q, want \"true\" (full query: %v).\n"+
					"      The flag is declared and the spec declares the parameter, so both "+
					"drift directions pass whether or not this value is ever assigned to the "+
					"generated Params.", got, q)
			}

			q, _, _, hit, err = captureReq(t, tc.args...)
			if !hit {
				t.Fatalf("no request reached the server without the flag: %v", err)
			}
			if _, present := q["include_trashed"]; present {
				t.Errorf("include_trashed = %q was sent with the flag unset; these reads do not "+
					"validate their query, so an unconditional false is inert on the server and "+
					"would make the assertion above pass for a closure that never reads the flag",
					q.Get("include_trashed"))
			}
		})
	}
}

// TestWire_AvailabilityDeleteAirbnbPairIsRefusedLocally is the local half of
// 1.74.0's one new gate.
//
// `airbnb_reason` and `airbnb_message` are required TOGETHER, and only when the
// departure holds Airbnb bookings — which the CLI cannot see. What it can see is
// the whole pairing, because both halves are flags on this invocation, and that
// is why this one is gated locally where `--deliver-at` against `--expires-at`
// and `steps create --parent-step-id` are not: those need server-side state, and
// a local gate on them could only refuse calls the server would have taken.
//
// The failure the gate prevents is quiet, not loud. On a departure holding
// Airbnb bookings, one flag without the other buys a 422 a round trip later. On
// one holding none, both fields are IGNORED — so the delete succeeds, and the
// operator believes a reason and a guest message were recorded when nothing was
// sent to Airbnb at all.
//
// Value: protects=availabilities delete refuses --airbnb-reason without --airbnb-message (and the reverse) before any request, naming both flags; fails_when=the pairing gate is dropped, so a half-specified Airbnb cancellation reaches the server and is silently ignored on a non-Airbnb departure; why_new=no drift direction can see a gate that refuses before the request, and the coverage test only asks whether the two fields are reachable; seam=testNewRunner+fakeServer
func TestWire_AvailabilityDeleteAirbnbPairIsRefusedLocally(t *testing.T) {
	cases := []struct {
		name  string
		extra []string
	}{
		{"reason without message", []string{"--airbnb-reason", "WEATHER"}},
		{"message without reason", []string{"--airbnb-message", "Storm forecast, sorry."}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"availabilities", "delete", "av_1"}, tc.extra...)
			_, _, hit, err := capture(t, args...)
			if err == nil {
				t.Fatal("a half-specified Airbnb cancellation was accepted")
			}
			if hit {
				t.Error("the request reached the server: the gate must refuse BEFORE the call, " +
					"or a departure with no Airbnb bookings silently accepts a delete the " +
					"operator believes carried a reason and a guest message")
			}
			for _, want := range []string{"--airbnb-reason", "--airbnb-message"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to name %s — the operator has to be told which "+
						"half is missing", err, want)
				}
			}
		})
	}

	// The gate reads the ASSEMBLED body, so --data is neither a way around it
	// nor a way into it. Both halves below were wrong while the check ran on
	// the flags alone: the first was refused although the body it would have
	// sent carries the whole pair, and the second sailed through although the
	// body carries half of one.
	t.Run("the pair split across --data and a flag is accepted", func(t *testing.T) {
		_, body, hit, err := capture(t, "availabilities", "delete", "av_1",
			"--data", `{"airbnb_message":"Storm warning for the bay; we have to cancel."}`,
			"--airbnb-reason", "WEATHER")
		if err != nil {
			t.Fatalf("a complete pair was refused: %v", err)
		}
		if !hit {
			t.Fatal("the request never reached the server, so a body carrying both fields was " +
				"refused for missing one of them")
		}
		if got := body["airbnb_reason"]; got != "WEATHER" {
			t.Errorf("airbnb_reason = %v, want WEATHER", got)
		}
		if got := body["airbnb_message"]; got == nil || got == "" {
			t.Errorf("body = %v, want the --data half carried through", body)
		}
	})

	t.Run("a half pair inside --data alone is refused", func(t *testing.T) {
		for _, half := range []string{
			`{"airbnb_reason":"WEATHER"}`,
			`{"airbnb_message":"Storm forecast, sorry."}`,
			// A key set to null is what the server reads as not sent, so it
			// must not satisfy the other half either.
			`{"airbnb_reason":"WEATHER","airbnb_message":null}`,
		} {
			_, _, hit, err := capture(t, "availabilities", "delete", "av_1", "--data", half)
			if err == nil {
				t.Errorf("--data %s was accepted: the gate reads the body, not the flags, or a "+
					"half-specified cancellation reaches the server by the one route that "+
					"bypasses it", half)
			}
			if hit {
				t.Errorf("--data %s reached the server", half)
			}
		}
	})

	t.Run("unknown reason is refused by the enum gate", func(t *testing.T) {
		_, _, hit, err := capture(t, "availabilities", "delete", "av_1",
			"--airbnb-reason", "STORM", "--airbnb-message", "Storm forecast, sorry.")
		if err == nil {
			t.Fatal("an unknown Airbnb reason was accepted")
		}
		if hit {
			t.Error("the request reached the server with a reason Airbnb does not accept")
		}
		if !strings.Contains(err.Error(), "airbnb-reason") {
			t.Errorf("error = %v, want it to name --airbnb-reason", err)
		}
	})
}

// TestWire_AvailabilityDeleteBodyShapes pins the body on all three legal shapes
// of this DELETE, which is the request this sync changed most.
//
// Until 1.74.0 the spec declared no requestBody here at all and the CLI attached
// `{"dry_run":true}` through a RequestEditorFn standing in for the generated
// *WithBody variant codegen therefore never emitted. The variant now exists, the
// editor is gone, and every call carries a body — `{}` on a plain commit, where
// it used to carry none. That is the kind of change nothing else in the suite can
// see: no drift direction reads a body the CLI builds by hand, and the editor's
// own unit test asserted a property of the helper rather than of the request.
//
// Value: protects=availabilities delete sends {} on a commit, dry_run on a preview, and both Airbnb fields under their spec keys when the pair is given; fails_when=the generated *WithBody call is passed the wrong content type or a stale body map, or --data overlay stops reaching the wire; why_new=the body was built by hand behind a reqEditor and only the editor, not the request, was ever asserted on; seam=testNewRunner+fakeServer
func TestWire_AvailabilityDeleteBodyShapes(t *testing.T) {
	t.Run("plain commit carries an empty object", func(t *testing.T) {
		_, body, req, hit, err := captureReq(t, "availabilities", "delete", "av_1")
		if !hit {
			t.Fatalf("no request reached the server: %v", err)
		}
		if req.Method != http.MethodDelete || req.Path != "/availabilities/av_1" {
			t.Errorf("request = %s %s, want DELETE /availabilities/av_1", req.Method, req.Path)
		}
		if len(body) != 0 {
			t.Errorf("body = %v, want an empty object: a commit says nothing, and a stray "+
				"dry_run here would preview a delete the operator asked to apply", body)
		}
		if got := req.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json — an empty one is what a nil "+
				"body reader produces through the generated builder", got)
		}
	})

	t.Run("preview carries dry_run and nothing else", func(t *testing.T) {
		_, body, hit, err := capture(t, "availabilities", "delete", "av_1", "--dry-run")
		if !hit {
			t.Fatalf("no request reached the server: %v", err)
		}
		if got, ok := body["dry_run"].(bool); !ok || !got {
			t.Errorf("body dry_run = %v, want true — without it the server treats this as a "+
				"real soft-delete", body["dry_run"])
		}
		if len(body) != 1 {
			t.Errorf("body = %v, want dry_run alone", body)
		}
	})

	t.Run("the legal Airbnb pair reaches the wire under the spec's keys", func(t *testing.T) {
		const msg = "Trail washed out; we are so sorry."
		_, body, hit, err := capture(t, "availabilities", "delete", "av_1",
			"--airbnb-reason", "WEATHER", "--airbnb-message", msg)
		if !hit {
			t.Fatalf("no request reached the server: %v", err)
		}
		if got := body["airbnb_reason"]; got != "WEATHER" {
			t.Errorf("airbnb_reason = %v, want WEATHER", got)
		}
		if got := body["airbnb_message"]; got != msg {
			t.Errorf("airbnb_message = %v, want %q — Airbnb sends this verbatim to every guest, "+
				"so a dropped or mangled value is a message the guests never get", got, msg)
		}
		if _, present := body["dry_run"]; present {
			t.Errorf("body = %v carries dry_run on a commit", body)
		}
	})

	t.Run("--data is overlaid, typed flags win", func(t *testing.T) {
		_, body, hit, err := capture(t, "availabilities", "delete", "av_1",
			"--data", `{"airbnb_reason":"OTHER","debug":"x"}`,
			"--airbnb-reason", "EMERGENCY", "--airbnb-message", "Guide hospitalised.")
		if !hit {
			t.Fatalf("no request reached the server: %v", err)
		}
		if got := body["debug"]; got != "x" {
			t.Errorf("body = %v, want the --data field carried through", body)
		}
		if got := body["airbnb_reason"]; got != "EMERGENCY" {
			t.Errorf("airbnb_reason = %v, want the typed flag to win over --data", got)
		}
	})
}

// TestWire_LocationsProductIdUnionReachesTheServer pins the second query
// parameter in this tree typed as a oneOf.
//
// `PositiveIntegerId` is "an integer or a digit string", so codegen emits a
// union struct whose only field is an unexported json.RawMessage — the same
// shape as `bookings list --include`, and unreachable for the same reason if the
// generated form-encoder ever stops producing a usable value. The failure is
// silent in the direction that matters: a dropped `product_id` returns EVERY
// location in the tenant, and a page of locations is not obviously the wrong
// page. A JSON-quoted `"42"` is the other half, and the server's validator
// rejects `"05"`-shaped values, so a quoted id is a 422 for a reason the caller
// cannot see in their own command line.
//
// Value: protects=locations list --product-id sends product_id=42 verbatim through the generated union type; fails_when=a codegen bump changes the union's form encoding so the filter sends nothing or a JSON-quoted value; why_new=the only other union query param in the tree has its own test for this and this one is new in 1.74.0; seam=testNewRunner+fakeServer
func TestWire_LocationsProductIdUnionReachesTheServer(t *testing.T) {
	q, _, hit, err := capture(t, "locations", "list", "--product-id", "42")
	if !hit {
		t.Fatalf("no request reached the server: %v", err)
	}
	got := q.Get("product_id")
	if got != "42" {
		t.Errorf("product_id = %q, want \"42\" (full query: %v).\n"+
			"      An absent filter returns every location in the tenant, which reads as a "+
			"legitimate page.", got, q)
	}
	if strings.Contains(got, `"`) {
		t.Errorf("product_id = %q is JSON-quoted; the union marshalled itself onto the query "+
			"string, and the server's validator refuses that spelling", got)
	}
}

// TestWire_LocationItineraryFieldsReachTheServer covers the four request fields
// 1.74.0 added to both location writes.
//
// They are typed rather than free-form for a reason the coverage test cannot
// check: `duration_minutes` is what MAKES a location an itinerary step, and
// `itinerary_position` REORDERS the product's locations — a write that reached
// the server with the wrong JSON key, or with an int rendered as a string, is a
// silent no-op on a field whose whole purpose is to change the shape of the
// experience a channel sells.
//
// Both commands are driven because the two closures carry separate field maps,
// which is exactly how one of them could be wired and the other not.
//
// Value: protects=--description, --duration-minutes, --step-photo-id and --itinerary-position reach both location writes under their spec keys and as JSON numbers; fails_when=a field map entry is misspelled or omitted on one of the two closures, making the flag a silent no-op; why_new=the coverage test only asks whether each field has a flag somewhere, not whether the flag's value reaches the wire on the command declaring it; seam=testNewRunner+fakeServer
func TestWire_LocationItineraryFieldsReachTheServer(t *testing.T) {
	itinerary := []string{
		"--description", "Walk the old harbour wall.",
		"--duration-minutes", "45",
		"--step-photo-id", "9001",
		"--itinerary-position", "3",
	}
	cases := []struct {
		name string
		args []string
	}{
		{
			name: "create",
			args: append([]string{"locations", "create",
				"--type", "VISITED", "--name", "Harbour wall", "--address", "Quay 1",
				"--attach-to", "product", "--attach-to-id", "pr_1"}, itinerary...),
		},
		{
			name: "update",
			args: append([]string{"locations", "update", "lo_1"}, itinerary...),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, body, hit, err := capture(t, tc.args...)
			if !hit {
				t.Fatalf("no request reached the server: %v", err)
			}
			if got := body["description"]; got != "Walk the old harbour wall." {
				t.Errorf("description = %v, want the flag's value", got)
			}
			// Numbers, not strings: the spec types all three as integers, and
			// the server's validator runs `numeric` before `integer`, so a
			// quoted value is accepted and a quoted NON-number would not be —
			// which makes a string here look fine until the day it is not.
			for field, want := range map[string]float64{
				"duration_minutes":   45,
				"step_photo_id":      9001,
				"itinerary_position": 3,
			} {
				got, ok := body[field].(float64)
				if !ok {
					t.Errorf("%s = %#v, want a JSON number", field, body[field])
					continue
				}
				if got != want {
					t.Errorf("%s = %v, want %v", field, got, want)
				}
			}
		})
	}
}

// airbnbGuestDetails is the `details` payload the server attaches to
// AIRBNB_CANCELLATION_REQUIRED, in the AirbnbGuest shape the spec closes on.
const airbnbGuestDetails = `"airbnb_guests":[` +
	`{"booking_id":"bk_71","availability_id":"av_1","name":"Dana Reyes","guests":4,` +
	`"confirmation_code":"HMABC123","status":"confirmed","airbnb_url":"https://airbnb.com/hosting/reservations/HMABC123"},` +
	`{"booking_id":"bk_72","availability_id":"av_1","name":"Sam Okafor","guests":2,` +
	`"confirmation_code":null,"status":"pending","airbnb_url":null}],` +
	`"airbnb_reasons":["EMERGENCY","GUEST_ALTER","GUEST_REQUIREMENTS","BAD_GUEST","WEATHER","OTHER"]`

// runAgainst drives one command against a server answering a fixed status and
// body, and returns the rendered output plus the error.
//
// It exists because the three Airbnb refusals are about a RESPONSE, and
// capture() answers 200 to everything. Shared by the four tests below so the
// setup stops being four copies of the same twelve lines.
func runAgainst(t *testing.T, status int, respBody string, args ...string) (out string, hit bool, err error) {
	t.Helper()
	_, runner := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		hit = true
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	})

	prevShared := sharedRunner
	sharedRunner = &Runner{}
	prev := testNewRunner
	testNewRunner = func() (*Runner, error) { return runner, nil }
	t.Cleanup(func() {
		testNewRunner = prev
		sharedRunner = prevShared
	})

	// The buffer goes on the COMMAND: bindCommands overwrites runner.Out with
	// cmd.OutOrStdout() on every invocation, so a buffer attached to the runner
	// alone can never receive a rendered result.
	buf := &bytes.Buffer{}
	root := Cmd()
	root.SetArgs(args)
	root.SetOut(buf)
	root.SetErr(&bytes.Buffer{})
	err = root.Execute()
	return buf.String(), hit, err
}

// TestWire_AirbnbCancellationRequiredNamesTheGuests drives the 422 that stands
// between an operator and an Airbnb departure.
//
// The code alone is not a remedy. `error.details.airbnb_guests` is the blast
// radius — who is about to be cancelled and messaged — and
// `error.details.airbnb_reasons` is the vocabulary of the flag they now have to
// pass. RawAPIError carries `code` and `message` and drops `details` entirely,
// so an unregistered code here would refuse the call and name no way out of it.
// The pending guest is in the fixture on purpose: a pending Airbnb HOLD blocks
// the delete, which is the part nothing else on this surface would lead an
// operator to expect.
//
// Value: protects=a 422 AIRBNB_CANCELLATION_REQUIRED surfaces every guest from details, the accepted reasons, and the command that clears the departure; fails_when=the code is unregistered or its constructor stops reading details, leaving a refusal that names no remedy; why_new=no drift direction reads a response body, and the pairing guard above it reads only a status; seam=testNewRunner+fakeServer
func TestWire_AirbnbCancellationRequiredNamesTheGuests(t *testing.T) {
	body := `{"meta":{"request_id":"r1"},"error":{` +
		`"code":"AIRBNB_CANCELLATION_REQUIRED",` +
		`"message":"This departure holds Airbnb bookings.",` +
		`"retriable":false,"details":{` + airbnbGuestDetails + `}}}`

	out, hit, err := runAgainst(t, http.StatusUnprocessableEntity, body,
		"availabilities", "delete", "av_1")
	if !hit {
		t.Fatal("the request never reached the server: the CLI cannot know whether a " +
			"departure holds Airbnb bookings, so it must not refuse this locally")
	}
	if err == nil {
		t.Fatal("a 422 AIRBNB_CANCELLATION_REQUIRED was reported as success")
	}
	if strings.Contains(out, "would_apply") {
		t.Errorf("a refused call still rendered a preview: %q", out)
	}

	um, ok := err.(invpkg.UserMessenger)
	if !ok {
		t.Fatalf("%T does not implement UserMessenger, so cmd/root.go cannot render it", err)
	}
	msg := um.UserMessage()
	for _, want := range []string{
		"Dana Reyes",                          // the confirmed guest
		"Sam Okafor",                          // the PENDING hold, which also blocks the delete
		"pending",                             // and says which is which
		"HMABC123",                            // Airbnb's own reservation code
		"availability=av_1",                   // the id the way out needs as its argument
		"--airbnb-reason", "--airbnb-message", // the way out
		"WEATHER", // one of the reasons the server listed
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("UserMessage() = %q\nwant it to carry %q", msg, want)
		}
	}
	if !strings.Contains(msg, "Nothing changed") {
		t.Errorf("UserMessage() = %q, want it to say the refusal changed nothing — otherwise an "+
			"operator cannot tell this apart from a partial cancellation", msg)
	}
}

// TestWire_AirbnbRefusalNamesEveryDepartureToClear is the other half of that
// refusal, and the one where the guest line has to carry an id.
//
// AIRBNB_CANCELLATION_REQUIRED is not only raised by the availability delete:
// `products delete` and `product-options delete` are refused with it too, and
// neither calls Airbnb. There the guests span SEVERAL departures, and every
// surface printing them ends in the same instruction — clear each departure with
// `availabilities delete <id>`, one at a time. A line naming the booking but not
// the departure leaves the operator to map bookings to availabilities by hand,
// through a list call the refusal does not tell them to make.
//
// Value: protects=the Airbnb refusal names the availability_id of every guest, so the delete it instructs can be run from the message alone; fails_when=AirbnbGuest.Line() stops rendering AvailabilityID, which it already parses, leaving a product-wide refusal that names bookings and no departures; why_new=the 422 test above runs on one departure, where the id is also the command's own argument and a dropped field is invisible; seam=testNewRunner+fakeServer
func TestWire_AirbnbRefusalNamesEveryDepartureToClear(t *testing.T) {
	body := `{"meta":{"request_id":"r1"},"error":{` +
		`"code":"AIRBNB_CANCELLATION_REQUIRED",` +
		`"message":"Two future departures hold Airbnb bookings.",` +
		`"retriable":false,"details":{"airbnb_guests":[` +
		`{"booking_id":"bk_71","availability_id":"av_may","name":"Dana Reyes","guests":4,` +
		`"confirmation_code":"HMABC123","status":"confirmed","airbnb_url":null},` +
		`{"booking_id":"bk_90","availability_id":"av_june","name":"Sam Okafor","guests":2,` +
		`"confirmation_code":null,"status":"pending","airbnb_url":null}]}}}`

	_, hit, err := runAgainst(t, http.StatusUnprocessableEntity, body,
		"products", "delete", "prd_7")
	if !hit {
		t.Fatal("the request never reached the server")
	}
	if err == nil {
		t.Fatal("a 422 AIRBNB_CANCELLATION_REQUIRED on a product delete was reported as success")
	}
	um, ok := err.(invpkg.UserMessenger)
	if !ok {
		t.Fatalf("%T does not implement UserMessenger", err)
	}
	msg := um.UserMessage()
	for _, want := range []string{"availability=av_may", "availability=av_june"} {
		if !strings.Contains(msg, want) {
			t.Errorf("UserMessage() = %q\nwant it to carry %q: the message tells the operator to "+
				"delete each departure, so it has to name them", msg, want)
		}
	}
}

// TestWire_AirbnbBookingLockedCarriesThePortalURL drives the 409 raised by
// cancel, comp, reschedule and refund.
//
// `error.details.airbnb_url` IS the fix: the operation is not available from
// here, and the only thing the operator can do with the refusal is open the
// reservation where it CAN be done. Four commands share the code and the server's
// own sentence is what distinguishes them, so the message is carried verbatim
// rather than restated — refund's reason (Airbnb holds the guest's payment, so a
// refund recorded here would refund nobody) is different from the other three's,
// and a CLI-authored sentence would have to pick one.
//
// Value: protects=a 409 AIRBNB_BOOKING_LOCKED surfaces details.airbnb_url, the server's own sentence, and the whole-departure alternative, on every command that can raise it; fails_when=the code is unregistered so details is dropped, or the CLI substitutes its own sentence for the server's; why_new=nothing in the suite reads an error detail on these four commands and no drift direction reads a response body at all; seam=testNewRunner+fakeServer
func TestWire_AirbnbBookingLockedCarriesThePortalURL(t *testing.T) {
	const url = "https://airbnb.com/hosting/reservations/HMABC123"
	cases := []struct {
		name    string
		args    []string
		message string
	}{
		{
			name:    "cancel",
			args:    []string{"bookings", "cancel", "bk_71", "--reason", "weather", "--refund-policy", "full"},
			message: "Airbnb cancels whole departures only.",
		},
		{
			name:    "comp",
			args:    []string{"bookings", "comp", "bk_71", "--reason", "goodwill"},
			message: "A comp cancels the booking, which Airbnb does not allow here.",
		},
		{
			name:    "reschedule",
			args:    []string{"bookings", "reschedule", "bk_71", "--availability-id", "88"},
			message: "Only the guest can request a change on Airbnb.",
		},
		{
			name:    "refund",
			args:    []string{"bookings", "refund", "bk_71", "--amount", "1000", "--reason", "goodwill"},
			message: "Airbnb holds the guest's payment; refund it on Airbnb.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"meta":{"request_id":"r1"},"error":{` +
				`"code":"AIRBNB_BOOKING_LOCKED",` +
				`"message":"` + tc.message + `",` +
				`"retriable":false,"details":{"airbnb_url":"` + url + `"}}}`

			_, hit, err := runAgainst(t, http.StatusConflict, body, tc.args...)
			if !hit {
				t.Fatal("the request never reached the server: the CLI cannot tell an Airbnb " +
					"booking from any other, so it must not refuse this locally")
			}
			if err == nil {
				t.Fatal("a 409 AIRBNB_BOOKING_LOCKED was reported as success")
			}
			um, ok := err.(invpkg.UserMessenger)
			if !ok {
				t.Fatalf("%T does not implement UserMessenger", err)
			}
			msg := um.UserMessage()
			if !strings.Contains(msg, url) {
				t.Errorf("UserMessage() = %q, want it to carry details.airbnb_url (%s) — that URL "+
					"is the only action available on this refusal", msg, url)
			}
			if !strings.Contains(msg, tc.message) {
				t.Errorf("UserMessage() = %q, want the server's own sentence %q: four commands "+
					"share this code and only the message says why THIS one is refused",
					msg, tc.message)
			}
			if !strings.Contains(msg, "availabilities delete") {
				t.Errorf("UserMessage() = %q, want it to name the one command that CAN clear an "+
					"Airbnb departure", msg)
			}
		})
	}
}

// TestWire_AirbnbCancellationConflictsSayWhatToDoWithTheKey covers the two 409s
// that interrupt a cancellation already in flight at Airbnb.
//
// Both release their Idempotency-Key when retriable, and nothing in the envelope
// says so. The habit the rest of this surface teaches is to mint a fresh key and
// retry; here the right move is the IDENTICAL call under the SAME key, which
// skips the guests Airbnb already cancelled. The key is minted per invocation
// and printed nowhere else, so advice to reuse it has to name it.
//
// `retriable` is read off the envelope rather than assumed per code:
// AIRBNB_CANCELLATION_FAILED is retriable only when Airbnb's own failure is, and
// telling someone to retry a refusal under Airbnb's host policy is telling them
// to call Airbnb again for nothing.
//
// Value: protects=both Airbnb 409s surface Airbnb's own reason, say whether anything changed, and name the released idempotency key only when the envelope says retriable; fails_when=the codes fall through to RawAPIError and lose the key advice, or a retriable flag is hardcoded per code rather than read from the response; why_new=no test drives either code and the key-release wiring is a second, separate branch from the booking 409s'; seam=testNewRunner+fakeServer
func TestWire_AirbnbCancellationConflictsSayWhatToDoWithTheKey(t *testing.T) {
	const key = "01a1c127-6473-78d1-bae6-0de5abd05564"
	cases := []struct {
		name      string
		code      string
		retriable bool
		message   string
		wantKey   bool
		wantText  []string
		denyText  []string
	}{
		{
			name:      "incomplete is retriable and resumes",
			code:      "AIRBNB_CANCELLATION_INCOMPLETE",
			retriable: true,
			message:   "Airbnb cancelled 1 of 2 reservations; the second account did not respond.",
			wantKey:   true,
			wantText: []string{
				"second account did not respond",
				"Re-run the IDENTICAL call",
				"--idempotency-key " + key,
			},
		},
		{
			name:      "failed and retriable changed nothing",
			code:      "AIRBNB_CANCELLATION_FAILED",
			retriable: true,
			message:   "Another cancellation of this departure is already running.",
			wantKey:   true,
			wantText: []string{
				"already running",
				"Nothing changed in CaptainBook",
				"--idempotency-key " + key,
			},
		},
		{
			name:      "failed and not retriable says so instead of advising a retry",
			code:      "AIRBNB_CANCELLATION_FAILED",
			retriable: false,
			message:   "Airbnb refused: the reservation is outside the host cancellation window.",
			wantKey:   false,
			wantText: []string{
				"outside the host cancellation window",
				"Not retriable",
			},
			// The key advice must NOT ride along here: a refusal that will
			// answer the same way forever has no retry to prepare for, and
			// offering the key invites one.
			denyText: []string{"--idempotency-key"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"meta":{"request_id":"r1"},"error":{` +
				`"code":"` + tc.code + `",` +
				`"message":"` + tc.message + `",` +
				`"retriable":` + map[bool]string{true: "true", false: "false"}[tc.retriable] + `}}`

			_, hit, err := runAgainst(t, http.StatusConflict, body,
				"availabilities", "delete", "av_1",
				"--airbnb-reason", "WEATHER", "--airbnb-message", "Storm forecast.",
				"--idempotency-key", key)
			if !hit {
				t.Fatal("the request never reached the server")
			}
			if err == nil {
				t.Fatalf("a 409 %s was reported as success", tc.code)
			}
			um, ok := err.(invpkg.UserMessenger)
			if !ok {
				t.Fatalf("%T does not implement UserMessenger", err)
			}
			msg := um.UserMessage()
			if !strings.Contains(msg, tc.code) {
				t.Errorf("UserMessage() = %q, want it to name %s: the two codes mean different "+
					"things about what already happened", msg, tc.code)
			}
			for _, want := range tc.wantText {
				if !strings.Contains(msg, want) {
					t.Errorf("UserMessage() = %q\nwant it to carry %q", msg, want)
				}
			}
			for _, deny := range tc.denyText {
				if strings.Contains(msg, deny) {
					t.Errorf("UserMessage() = %q\nmust NOT offer %q on a refusal that is not "+
						"retriable", msg, deny)
				}
			}
			if tc.wantKey && !strings.Contains(msg, key) {
				t.Errorf("UserMessage() = %q, want the released key named: it is minted per "+
					"invocation and printed nowhere else, so the advice names a lever nothing "+
					"hands over", msg)
			}
		})
	}
}

// TestWire_AirbnbDryRunPreviewListsEveryGuest is the response-side half of the
// delete, and the one with the sharpest consequence.
//
// `data.airbnb_guests` is a SIBLING of `diff`, not a field inside it, so a table
// render that walked only the diff dropped it in silence — the same shape of bug
// as ticket_reissue and guest_mix_warnings, both of which are in DiffEnvelope for
// this reason. Here the preview is the ONLY place anyone sees who is about to be
// cancelled, and the commit it precedes cancels every reservation on the
// departure through Airbnb, messages all of them, may charge the host, and cannot
// be undone. A preview rendering a one-line row deletion and nothing else is the
// diff misleading someone about what they are approving.
//
// Value: protects=the dry-run preview of availabilities delete names every Airbnb guest, their status and the irreversibility, in table output; fails_when=airbnb_guests stops being parsed off the envelope or the renderer drops the block, leaving a preview that shows only the row deletion; why_new=the response-side drift test covers only the tuned renderers' field formatting and claims nothing about sibling keys of diff; seam=testNewRunner+fakeServer
func TestWire_AirbnbDryRunPreviewListsEveryGuest(t *testing.T) {
	body := `{"meta":{"request_id":"r1"},"data":{` +
		`"would_apply":true,` +
		`"diff":{"before":{"deleted_at":null},"after":{"deleted_at":"2026-12-19T10:00:00Z"}},` +
		`"airbnb_guests":[` +
		`{"booking_id":"bk_71","availability_id":"av_1","name":"Dana Reyes","guests":4,` +
		`"confirmation_code":"HMABC123","status":"confirmed","airbnb_url":"https://airbnb.com/hosting/reservations/HMABC123"},` +
		`{"booking_id":"bk_72","availability_id":"av_1","name":"Sam Okafor","guests":2,` +
		`"confirmation_code":null,"status":"pending","airbnb_url":null}]}}`

	out, hit, err := runAgainst(t, http.StatusOK, body,
		"availabilities", "delete", "av_1", "--dry-run", "--format", "table")
	if !hit {
		t.Fatal("the request never reached the server")
	}
	if err != nil {
		t.Fatalf("the preview failed: %v", err)
	}
	for _, want := range []string{
		"Dana Reyes",
		"Sam Okafor",
		"pending", // a pending Airbnb hold is cancelled too
		"HMABC123",
		"cannot be undone",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("preview output = %q\nwant it to carry %q — this is the only place the "+
				"operator sees who the commit cancels", out, want)
		}
	}
	if !strings.Contains(out, "Airbnb may charge you") && !strings.Contains(out, "host cancellation policy") {
		t.Errorf("preview output = %q, want it to name the host cancellation policy: the commit "+
			"can cost the operator money and the preview is where they decide", out)
	}

	// The JSON format must not be changed by any of this: an agent parsing the
	// envelope reads airbnb_guests itself, and a renderer that rewrote the body
	// would break that.
	outJSON, _, err := runAgainst(t, http.StatusOK, body,
		"availabilities", "delete", "av_1", "--dry-run", "--format", "json")
	if err != nil {
		t.Fatalf("the JSON preview failed: %v", err)
	}
	var parsed map[string]any
	if jerr := json.Unmarshal([]byte(outJSON), &parsed); jerr != nil {
		t.Fatalf("json output is not JSON: %q", outJSON)
	}
	data, _ := parsed["data"].(map[string]any)
	if _, ok := data["airbnb_guests"]; !ok {
		t.Errorf("json output dropped data.airbnb_guests: %q", outJSON)
	}
}
