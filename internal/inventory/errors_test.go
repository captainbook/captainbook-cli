package inventory

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func int64Ptr(n int64) *int64 { return &n }

// TestUserMessages walks every typed error in the taxonomy and asserts both
// the developer-facing Error() and user-facing UserMessage() outputs. Adding
// a new typed error: append a row here.
func TestUserMessages(t *testing.T) {
	cases := []struct {
		name        string
		err         UserMessenger
		wantError   string
		wantMessage string
	}{
		{
			name:        "AuthError",
			err:         &AuthError{Message: "expired"},
			wantError:   "UNAUTHENTICATED: expired",
			wantMessage: "token expired or revoked. Run `ceebee config use <profile>` to switch, or refresh your token.",
		},
		{
			name:        "AuthError_no_message",
			err:         &AuthError{},
			wantError:   "UNAUTHENTICATED",
			wantMessage: "token expired or revoked. Run `ceebee config use <profile>` to switch, or refresh your token.",
		},
		{
			name: "AbilityMissingError",
			err: &AbilityMissingError{
				Needed: Write,
				Have:   Set{Read},
			},
			wantError: `token missing required ability "cli:write" (have [cli:read])`,
			wantMessage: "This command requires the \"cli:write\" ability, but your token doesn't have it.\n" +
				"Granted abilities: [cli:read]\n" +
				"Ask an admin to issue a token with the missing ability, " +
				"or switch profiles with --profile <name>.",
		},
		{
			// The role-permission cause, which is what Laravel's policy denial
			// sends. Spec 1.75.0 removed the only cause subscribing fixed, so
			// the paragraph below must name three states and must not send an
			// operator to the billing page; these are exact strings so that
			// re-adding the trial sentence fails here rather than passing as
			// "contains the server's reason".
			name: "ForbiddenError",
			err: &ForbiddenError{
				Message: "This action is unauthorized.",
			},
			wantError: "FORBIDDEN: This action is unauthorized.",
			wantMessage: "This action is unauthorized.\n" +
				"  Three states answer FORBIDDEN and the fixes differ: the token's abilities " +
				"(`ceebee inventory whoami` lists them), the role permissions of the user it was " +
				"issued to (Settings → Users), or a request that crossed tenants (wrong --profile). " +
				"The server's own sentence says which; all three are permissions, and nothing about " +
				"the account's plan or billing moves any of them.",
		},
		{
			// The server always writes a message; this is the "body carried
			// none" floor, which must not claim one of the three causes.
			name:      "ForbiddenError_no_message",
			err:       &ForbiddenError{},
			wantError: "FORBIDDEN",
			wantMessage: "refused (403 FORBIDDEN)\n" +
				"  Three states answer FORBIDDEN and the fixes differ: the token's abilities " +
				"(`ceebee inventory whoami` lists them), the role permissions of the user it was " +
				"issued to (Settings → Users), or a request that crossed tenants (wrong --profile). " +
				"The server's own sentence says which; all three are permissions, and nothing about " +
				"the account's plan or billing moves any of them.",
		},
		{
			// The envelope's `hint` is server-authored remediation, and the
			// FORBIDDEN constructor reads Hint off the envelope, so the
			// rendering has to show it or the field is plumbed to nowhere.
			//
			// The fixture is the ability cause, the one the spec says carries a
			// hint (1.1.0: the message names the missing ability instead of
			// Sanctum's generic sentence, "and carries a `hint`"). It used to
			// be `inventory:write`, an ability this API does not have — the
			// whole set is `cli:read` / `cli:write` / `cli:cs`.
			//
			// Value: protects=the server's hint on a 403 reaches the operator below the three-cause paragraph; fails_when=the registry stops copying env.Error.Hint, or UserMessage drops the hint branch; why_new=no row exercised ForbiddenError.Hint; seam=none; no_claim=nothing about which cause the hint describes
			name: "ForbiddenError_with_hint",
			err: &ForbiddenError{
				Message: "This token is not scoped to the `cli:cs` ability.",
				Hint:    "Add the `cli:cs` ability to this token in Settings → API tokens, or re-issue it.",
			},
			wantError: "FORBIDDEN: This token is not scoped to the `cli:cs` ability.",
			wantMessage: "This token is not scoped to the `cli:cs` ability.\n" +
				"  Three states answer FORBIDDEN and the fixes differ: the token's abilities " +
				"(`ceebee inventory whoami` lists them), the role permissions of the user it was " +
				"issued to (Settings → Users), or a request that crossed tenants (wrong --profile). " +
				"The server's own sentence says which; all three are permissions, and nothing about " +
				"the account's plan or billing moves any of them.\n" +
				"  hint: Add the `cli:cs` ability to this token in Settings → API tokens, or re-issue it.",
		},
		{
			name:        "NotFoundError",
			err:         &NotFoundError{ResourceType: "product", ID: "prod_42"},
			wantError:   "NOT_FOUND: product prod_42",
			wantMessage: "product prod_42 not found",
		},
		{
			name: "ValidationError_multi_field",
			err: &ValidationError{FieldErrors: map[string][]string{
				"capacity": {"must be at least 0"},
				"from":     {"is required", "must be a date"},
			}},
			wantError: "VALIDATION_FAILED (2 fields)",
			wantMessage: "validation failed:\n" +
				"  - capacity: must be at least 0\n" +
				"  - from: is required\n" +
				"  - from: must be a date",
		},
		{
			name:        "ValidationError_empty",
			err:         &ValidationError{},
			wantError:   "VALIDATION_FAILED (0 fields)",
			wantMessage: "validation failed",
		},
		{
			name:        "IdempotencyConflictError",
			err:         &IdempotencyConflictError{Key: "01HXY"},
			wantError:   "IDEMPOTENCY_CONFLICT: key=01HXY",
			wantMessage: "idempotency key 01HXY was already used for a different request — either a different body, or a different endpoint/resource (a key is bound to the operation it was first used on). Use one key per operation: mint a new one (omit --idempotency-key) or supply a fresh UUIDv7.",
		},
		{
			name:        "IdempotencyInProgressError",
			err:         &IdempotencyInProgressError{Key: "01HXY"},
			wantError:   "IDEMPOTENCY_IN_PROGRESS: key=01HXY",
			wantMessage: "idempotency key 01HXY is currently being processed. Try again in a moment.",
		},
		{
			name:        "IdempotencyUnknownError",
			err:         &IdempotencyUnknownError{Key: "01HXY"},
			wantError:   "IDEMPOTENCY_UNKNOWN: key=01HXY",
			wantMessage: "idempotency key 01HXY expired (server prunes stale keys every 5 min). Retry the command with a fresh key (omit --idempotency-key to auto-mint).",
		},
		{
			name:        "DiscountNotApplicableError",
			err:         &DiscountNotApplicableError{DiscountID: "disc_7", Reason: "minimum spend not met"},
			wantError:   "DISCOUNT_NOT_APPLICABLE: discount=disc_7 reason=minimum spend not met",
			wantMessage: "discount disc_7 cannot be applied: minimum spend not met",
		},
		{
			name:        "ResourceInUseError",
			err:         &ResourceInUseError{ResourceType: "category", RelatedType: "product"},
			wantError:   "RESOURCE_IN_USE: category blocked by product",
			wantMessage: "category cannot be deleted: product still references it",
		},
		{
			name:        "AvailabilityHasConfirmedBookingError_single",
			err:         &AvailabilityHasConfirmedBookingError{AvailabilityID: "av_42"},
			wantError:   "AVAILABILITY_HAS_CONFIRMED_BOOKING: availability=av_42",
			wantMessage: "availability av_42 cannot be deleted: it has a confirmed booking. Cancel or move the booking first.",
		},
		{
			name:        "AvailabilityHasConfirmedBookingError_bulk_with_sample",
			err:         &AvailabilityHasConfirmedBookingError{TotalBlocked: 7, SampleAvailabilityIDs: []string{"av_1", "av_2", "av_3"}},
			wantError:   "AVAILABILITY_HAS_CONFIRMED_BOOKING: total_blocked=7",
			wantMessage: "7 availability rows in the matched range have confirmed bookings; entire bulk-delete rejected. Sample blocking ids (up to 20): av_1, av_2, av_3. Cancel/move the bookings or narrow the range.",
		},
		{
			name:        "AvailabilityHasConfirmedBookingError_bulk_no_sample",
			err:         &AvailabilityHasConfirmedBookingError{TotalBlocked: 3},
			wantError:   "AVAILABILITY_HAS_CONFIRMED_BOOKING: total_blocked=3",
			wantMessage: "3 availability rows in the matched range have confirmed bookings; entire bulk-delete rejected. Cancel/move the bookings or narrow the range.",
		},
		{
			name:      "BookingResourceStateStaleError_with_tokens",
			err:       &BookingResourceStateStaleError{Expected: "tok_old", Current: "tok_new"},
			wantError: "BOOKING_RESOURCE_STATE_STALE: expected=tok_old current=tok_new",
			wantMessage: "booking resources changed since you read them; the write was rejected to avoid clobbering the newer state.\n" +
				"  sent token: tok_old\n" +
				"  current token: tok_new\n" +
				"  Re-read with `bookings get <id>` (or `bookings list --include resources`), confirm the assignment still makes sense, then resend with the fresh --expected-resource-state-token. Do NOT retry the same body.",
		},
		{
			name:      "BookingResourceStateStaleError_bare",
			err:       &BookingResourceStateStaleError{},
			wantError: "BOOKING_RESOURCE_STATE_STALE: expected= current=",
			wantMessage: "booking resources changed since you read them; the write was rejected to avoid clobbering the newer state.\n" +
				"  Re-read with `bookings get <id>` (or `bookings list --include resources`), confirm the assignment still makes sense, then resend with the fresh --expected-resource-state-token. Do NOT retry the same body.",
		},
		{
			name: "BookingResourceConflictError_full",
			err: &BookingResourceConflictError{
				Message: "The requested booking resource state is not valid.",
				Rejections: []BookingResourceRejection{
					{ResourceID: "77", Code: "EQUIPMENT_RESOURCE_IS_MAIN", Message: "A booking holds exactly one."},
					{ResourceID: "91", Code: "AUXILIARY_RESOURCE_NOT_ON_PRODUCT_OPTION", Message: "Attach it to the product option first."},
				},
			},
			wantError: "BOOKING_RESOURCE_CONFLICT (2 rejections)",
			wantMessage: "requested resource assignment is not allowed:\n" +
				"  - resource 77: EQUIPMENT_RESOURCE_IS_MAIN\n" +
				"      A booking holds exactly one.\n" +
				"  - resource 91: AUXILIARY_RESOURCE_NOT_ON_PRODUCT_OPTION\n" +
				"      Attach it to the product option first.\n" +
				"  List valid candidates with `bookings available-resources <id>` (main), `bookings available-equipment-resources <id>` (equipment) or `bookings available-auxiliary-resources <id>` (auxiliary) and pick from those.",
		},
		{
			// No rejections: fall back to the envelope's own sentence rather
			// than printing a bare heading with nothing under it.
			name:      "BookingResourceConflictError_message_only",
			err:       &BookingResourceConflictError{Message: "resource is not attached to this product option"},
			wantError: "BOOKING_RESOURCE_CONFLICT (0 rejections)",
			wantMessage: "requested resource assignment is not allowed: resource is not attached to this product option\n" +
				"  List valid candidates with `bookings available-resources <id>` (main), `bookings available-equipment-resources <id>` (equipment) or `bookings available-auxiliary-resources <id>` (auxiliary) and pick from those.",
		},
		{
			name:      "TicketReissueNotConfirmedError_full",
			err:       &TicketReissueNotConfirmedError{From: "VOUCHER", To: "TICKET", AffectedBookings: 12, CustomersNotified: false, Hint: "Preview it with --dry-run."},
			wantError: "TICKET_REISSUE_NOT_CONFIRMED: VOUCHER->TICKET bookings=12",
			wantMessage: "changing the ticket type reissues tickets (VOUCHER -> TICKET) for 12 existing booking(s), " +
				"invalidating the tickets or vouchers those customers already received.\n" +
				"  Customers are NOT notified — you have to resend their tickets yourself.\n" +
				"  hint: Preview it with --dry-run.\n" +
				"  Preview the blast radius with --dry-run (never refused), then resend with --confirm-ticket-reissue to go ahead. The refusal released the idempotency key, so the retry may reuse it.",
		},
		{
			// The renderer branches on customers_notified; so must the refusal.
			// A hardcoded "NOT notified" becomes a lie the moment the server
			// starts notifying — told exactly when the operator is deciding
			// whether to destroy live tickets.
			name:      "TicketReissueNotConfirmedError_customers_notified",
			err:       &TicketReissueNotConfirmedError{From: "VOUCHER", To: "TICKET", AffectedBookings: 4, CustomersNotified: true},
			wantError: "TICKET_REISSUE_NOT_CONFIRMED: VOUCHER->TICKET bookings=4",
			wantMessage: "changing the ticket type reissues tickets (VOUCHER -> TICKET) for 4 existing booking(s), " +
				"invalidating the tickets or vouchers those customers already received.\n" +
				"  Preview the blast radius with --dry-run (never refused), then resend with --confirm-ticket-reissue to go ahead. The refusal released the idempotency key, so the retry may reuse it.",
		},
		{
			// affected_bookings 0 is not a refusal the server raises, but the
			// renderer must not claim "0 existing booking(s)" if it ever sees it.
			name:      "TicketReissueNotConfirmedError_bare",
			err:       &TicketReissueNotConfirmedError{},
			wantError: "TICKET_REISSUE_NOT_CONFIRMED: -> bookings=0",
			wantMessage: "changing the ticket type reissues tickets.\n" +
				"  Customers are NOT notified — you have to resend their tickets yourself.\n" +
				"  Preview the blast radius with --dry-run (never refused), then resend with --confirm-ticket-reissue to go ahead. The refusal released the idempotency key, so the retry may reuse it.",
		},
		{
			name:      "BookingResourceConflictError_bare",
			err:       &BookingResourceConflictError{},
			wantError: "BOOKING_RESOURCE_CONFLICT (0 rejections)",
			wantMessage: "requested resource assignment is not allowed\n" +
				"  List valid candidates with `bookings available-resources <id>` (main), `bookings available-equipment-resources <id>` (equipment) or `bookings available-auxiliary-resources <id>` (auxiliary) and pick from those.",
		},
		{
			name:        "WorkflowNotEditableError_with_status_and_hint",
			err:         &WorkflowNotEditableError{Status: "active", Hint: "Deactivate first."},
			wantError:   "WORKFLOW_NOT_EDITABLE: status=active",
			wantMessage: "workflow is not editable (current status: active). Trigger and step writes require status ∈ {DRAFT, PAUSED}. Run `workflows deactivate <id>` first, or use shell PATCH (name/description/notify_on_fail/max_credits_per_run) which is allowed on ACTIVE.\n  hint: Deactivate first.",
		},
		{
			name:        "WorkflowNotEditableError_bare",
			err:         &WorkflowNotEditableError{},
			wantError:   "WORKFLOW_NOT_EDITABLE",
			wantMessage: "workflow is not editable. Trigger and step writes require status ∈ {DRAFT, PAUSED}. Run `workflows deactivate <id>` first, or use shell PATCH (name/description/notify_on_fail/max_credits_per_run) which is allowed on ACTIVE.",
		},
		{
			name: "WorkflowNotActivatableError_with_failures",
			err: &WorkflowNotActivatableError{
				Hint: "Fix the validation errors below and try activating again.",
				Errors: []WorkflowActivationFailure{
					{Code: "NO_TRIGGER", Message: "Workflow has no trigger step."},
					{Code: "INVALID_STEP_CONFIG", Message: "Step config invalid.", StepID: int64Ptr(42)},
				},
			},
			wantError: "WORKFLOW_NOT_ACTIVATABLE (2 failures)",
			wantMessage: "workflow cannot be activated:\n" +
				"  - NO_TRIGGER: Workflow has no trigger step.\n" +
				"  - INVALID_STEP_CONFIG (step 42): Step config invalid.\n" +
				"  hint: Fix the validation errors below and try activating again.",
		},
		{
			name:        "WorkflowNotActivatableError_empty",
			err:         &WorkflowNotActivatableError{Hint: "see logs"},
			wantError:   "WORKFLOW_NOT_ACTIVATABLE (0 failures)",
			wantMessage: "workflow cannot be activated\n  hint: see logs",
		},
		{
			name:        "PayloadTooLargeError",
			err:         &PayloadTooLargeError{ActualBytes: 12 * 1024 * 1024, MaxBytes: 10 * 1024 * 1024},
			wantError:   "PAYLOAD_TOO_LARGE: actual=12582912 max=10485760",
			wantMessage: "file is 12 MB; plan max is 10 MB",
		},
		{
			name:        "UnsupportedMediaTypeError",
			err:         &UnsupportedMediaTypeError{Got: "image/bmp", Allowed: []string{"image/jpeg", "image/png"}},
			wantError:   "UNSUPPORTED_MEDIA_TYPE: got=image/bmp allowed=[image/jpeg image/png]",
			wantMessage: "media type image/bmp not allowed; expected one of: image/jpeg, image/png",
		},
		{
			name:        "RateLimitError",
			err:         &RateLimitError{RetryAfter: 30 * time.Second},
			wantError:   "RATE_LIMITED: retry_after=30s",
			wantMessage: "rate limited; retry after 30s",
		},
		{
			name:        "ServerError",
			err:         &ServerError{Status: 503, RequestID: "req_01HXY"},
			wantError:   "server error: status=503 request_id=req_01HXY",
			wantMessage: "server error (status 503, request_id: req_01HXY); contact support if this persists",
		},
		{
			name: "ResponseDriftError",
			err: &ResponseDriftError{
				Status:   200,
				Body:     []byte("???"),
				ParseErr: errors.New("invalid character '?'"),
			},
			wantError:   "response drift: status=200 parse_err=invalid character '?'",
			wantMessage: "server returned an unexpected response shape (status 200). The CLI may be out of date — try upgrading. Underlying parse error: invalid character '?'",
		},
		{
			// The 1.60.0 case: the type does not fit the step holding it. The
			// server's own sentence does not say the fix may be the STEP type,
			// so the message adds the pairing rule.
			name: "InvalidStepConfigError_action_type",
			err: &InvalidStepConfigError{
				Message:     "Step config does not match the action schema.",
				FieldErrors: map[string][]string{"action_type": {`Unknown delay type "send_email".`}},
				Hint:        "Check the action_type and the required config fields.",
			},
			wantError: "INVALID_STEP_CONFIG (1 fields)",
			wantMessage: "Step config does not match the action schema.\n" +
				"  - action_type: Unknown delay type \"send_email\".\n" +
				"  A type has to fit the step holding it: step_type=delay takes action_type=delay " +
				"and nothing else, delay_until takes delay_until, and step_type=action takes any " +
				"other action type. `ceebee inventory workflows nodes` lists the catalogue with " +
				"each type's config.\n" +
				"  hint: Check the action_type and the required config fields.",
		},
		{
			// A rules() failure on the config itself: same code, no pairing
			// advice, and the field names are what the caller needs.
			name: "InvalidStepConfigError_config_fields",
			err: &InvalidStepConfigError{
				Message: "Step config does not match the action schema.",
				FieldErrors: map[string][]string{
					"template_id": {"The template id field is required."},
					"channel":     {"The selected channel is invalid."},
				},
			},
			wantError: "INVALID_STEP_CONFIG (2 fields)",
			wantMessage: "Step config does not match the action schema.\n" +
				"  - channel: The selected channel is invalid.\n" +
				"  - template_id: The template id field is required.",
		},
		{
			// details dropped by the server: degrade to a sentence, never to
			// a swallowed refusal.
			name:        "InvalidStepConfigError_no_details",
			err:         &InvalidStepConfigError{},
			wantError:   "INVALID_STEP_CONFIG (0 fields)",
			wantMessage: "step config does not match the action schema",
		},
		{
			name:        "RawAPIError_with_code",
			err:         &RawAPIError{Code: "BOOKING_ALREADY_CANCELLED", Status: 409, Message: "Booking is already cancelled."},
			wantError:   "BOOKING_ALREADY_CANCELLED (status 409): Booking is already cancelled.",
			wantMessage: "BOOKING_ALREADY_CANCELLED: Booking is already cancelled.",
		},
		{
			name:        "RawAPIError_no_code",
			err:         &RawAPIError{Status: 418, Message: "I'm a teapot"},
			wantError:   "api error (status 418): I'm a teapot",
			wantMessage: "I'm a teapot",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Error(); got != tc.wantError {
				t.Errorf("Error() mismatch:\n  got: %q\n want: %q", got, tc.wantError)
			}
			if got := tc.err.UserMessage(); got != tc.wantMessage {
				t.Errorf("UserMessage() mismatch:\n  got: %q\n want: %q", got, tc.wantMessage)
			}
		})
	}
}

// TestValidationErrorDeterministicOrder asserts that field names sort
// alphabetically (so output is stable across map-iteration orders) and
// per-field messages preserve their slice order.
func TestValidationErrorDeterministicOrder(t *testing.T) {
	ve := &ValidationError{FieldErrors: map[string][]string{
		"zeta":  {"z1", "z2"},
		"alpha": {"a1"},
		"mu":    {"m1"},
	}}
	want := "validation failed:\n" +
		"  - alpha: a1\n" +
		"  - mu: m1\n" +
		"  - zeta: z1\n" +
		"  - zeta: z2"
	for i := 0; i < 5; i++ {
		if got := ve.UserMessage(); got != want {
			t.Fatalf("iteration %d: order non-deterministic\n got:\n%s\nwant:\n%s", i, got, want)
		}
	}
}

// TestParseError covers the realistic-body branches of the registry plus
// the three fallbacks (ServerError, ResponseDriftError, RawAPIError). Every
// returned error is also asserted to implement UserMessenger so we can't
// accidentally land a typed error that the cobra rendering path can't use.
func TestParseError(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		check  func(t *testing.T, err error)
	}{
		{
			name:   "UNAUTHENTICATED maps to AuthError",
			status: 401,
			body: `{
				"meta": {"request_id":"req_X"},
				"error": {"code":"UNAUTHENTICATED","message":"Missing or invalid bearer token.","retriable":false}
			}`,
			check: func(t *testing.T, err error) {
				var ae *AuthError
				if !errors.As(err, &ae) {
					t.Fatalf("want *AuthError, got %T: %v", err, err)
				}
				if ae.Message != "Missing or invalid bearer token." {
					t.Errorf("wrong Message: %q", ae.Message)
				}
			},
		},
		{
			name:   "ABILITY_MISSING maps to *AbilityMissingError",
			status: 403,
			body: `{
				"meta": {"request_id":"req_Y"},
				"error": {
					"code":"ABILITY_MISSING",
					"message":"Token lacks required ability.",
					"retriable":false,
					"details": {"needed":"cli:write","have":["cli:read"]}
				}
			}`,
			check: func(t *testing.T, err error) {
				var am *AbilityMissingError
				if !errors.As(err, &am) {
					t.Fatalf("want *AbilityMissingError, got %T: %v", err, err)
				}
				if am.Needed != Write {
					t.Errorf("wrong Needed: %q", am.Needed)
				}
				if len(am.Have) != 1 || am.Have[0] != Read {
					t.Errorf("wrong Have: %v", am.Have)
				}
			},
		},
		{
			name:   "NOT_FOUND maps to NotFoundError",
			status: 404,
			body: `{
				"meta":{"request_id":"req_Z"},
				"error":{"code":"NOT_FOUND","message":"product not found","retriable":false,
				         "details":{"resource_type":"product","id":"prod_42"}}
			}`,
			check: func(t *testing.T, err error) {
				var nf *NotFoundError
				if !errors.As(err, &nf) {
					t.Fatalf("want *NotFoundError, got %T", err)
				}
				if nf.ResourceType != "product" || nf.ID != "prod_42" {
					t.Errorf("wrong fields: %+v", nf)
				}
			},
		},
		{
			// FORBIDDEN earned a registry entry in the 1.60.0 sync; before it
			// reached RawAPIError, which prefixes the code onto the sentence
			// and carries no remediation. The envelope here is the ability
			// denial of spec 1.1.0, whose message names the ability.
			//
			// It used to be the trial refusal of 1.58.0, which spec 1.75.0
			// removed from every endpoint — a fixture of a body the server no
			// longer sends passes for the wrong reason, since the client
			// renders whatever sentence arrives.
			name:   "FORBIDDEN maps to *ForbiddenError and keeps the server's sentence",
			status: 403,
			body: `{
				"meta":{"request_id":"req_F"},
				"error":{"code":"FORBIDDEN",
				         "message":"This token is not scoped to the ` + "`cli:cs`" + ` ability.",
				         "retriable":false}
			}`,
			check: func(t *testing.T, err error) {
				var fe *ForbiddenError
				if !errors.As(err, &fe) {
					t.Fatalf("want *ForbiddenError, got %T", err)
				}
				if !strings.Contains(fe.UserMessage(), "not scoped to the `cli:cs` ability") {
					t.Errorf("UserMessage dropped the server's reason: %q", fe.UserMessage())
				}
				if !strings.Contains(fe.UserMessage(), "whoami") {
					t.Errorf("UserMessage names no way to check the other causes: %q", fe.UserMessage())
				}
				// 1.75.0: nothing on this API is lifted by subscribing, so the
				// remediation must not mention a trial or a paid plan.
				for _, gone := range []string{"free trial", "subscrib"} {
					if strings.Contains(fe.UserMessage(), gone) {
						t.Errorf("UserMessage still sends a 403 to the billing page (%q): %q", gone, fe.UserMessage())
					}
				}
			},
		},
		{
			// Spec 1.60.0 routes a misspelt or mismatched step type through
			// this code, and `details.errors` is the only place that says
			// which. RawAPIError carried `message` alone, so the whole
			// explanation used to be dropped.
			name:   "INVALID_STEP_CONFIG extracts details.errors",
			status: 422,
			body: `{
				"meta":{"request_id":"req_S"},
				"error":{
					"code":"INVALID_STEP_CONFIG",
					"message":"Step config does not match the action schema.",
					"hint":"Check the action_type and the required config fields.",
					"retriable":false,
					"details":{"errors":{"action_type":["Unknown delay type \"send_email\"."]}}
				}
			}`,
			check: func(t *testing.T, err error) {
				var se *InvalidStepConfigError
				if !errors.As(err, &se) {
					t.Fatalf("want *InvalidStepConfigError, got %T", err)
				}
				got := se.FieldErrors["action_type"]
				if len(got) != 1 || got[0] != `Unknown delay type "send_email".` {
					t.Fatalf("details.errors not extracted: %+v", se.FieldErrors)
				}
				if se.Hint != "Check the action_type and the required config fields." {
					t.Errorf("hint dropped: %q", se.Hint)
				}
				if !strings.Contains(se.UserMessage(), "step_type=delay takes action_type=delay") {
					t.Errorf("UserMessage does not state the pairing rule: %q", se.UserMessage())
				}
			},
		},
		{
			// The decode is best-effort: `details` is additionalProperties,
			// so a server that stops sending `errors` must still produce a
			// refusal with its sentence, not a nil error or a panic.
			name:   "INVALID_STEP_CONFIG without details still refuses",
			status: 422,
			body: `{
				"meta":{"request_id":"req_S2"},
				"error":{"code":"INVALID_STEP_CONFIG","message":"Step config does not match the action schema.","retriable":false}
			}`,
			check: func(t *testing.T, err error) {
				var se *InvalidStepConfigError
				if !errors.As(err, &se) {
					t.Fatalf("want *InvalidStepConfigError, got %T", err)
				}
				if len(se.FieldErrors) != 0 {
					t.Errorf("invented field errors: %+v", se.FieldErrors)
				}
				if se.UserMessage() != "Step config does not match the action schema." {
					t.Errorf("UserMessage = %q", se.UserMessage())
				}
			},
		},
		{
			// `details` is additionalProperties: true, so `errors` can arrive
			// in a shape decodeFieldErrors cannot read — for example the flat
			// list shape the VALIDATION_FAILED envelope uses. The decode is
			// best-effort by design: a shape it cannot read must degrade to
			// the server's sentence, never to a panic or a swallowed refusal.
			//
			// Value: protects=an unreadable details.errors still yields a typed INVALID_STEP_CONFIG with the server's sentence; fails_when=decodeFieldErrors stops tolerating a wrong type and the constructor panics or returns nil; why_new=only the absent-details case was covered, not the wrong-shape one; seam=none; no_claim=does not pin which shapes the server may send
			name:   "INVALID_STEP_CONFIG with an unreadable details.errors degrades",
			status: 422,
			body: `{
				"meta":{"request_id":"req_S3"},
				"error":{"code":"INVALID_STEP_CONFIG","message":"Step config does not match the action schema.","retriable":false,
				         "details":{"errors":["action_type is unknown"]}}
			}`,
			check: func(t *testing.T, err error) {
				var se *InvalidStepConfigError
				if !errors.As(err, &se) {
					t.Fatalf("want *InvalidStepConfigError, got %T", err)
				}
				if len(se.FieldErrors) != 0 {
					t.Errorf("read field errors out of a shape it cannot read: %+v", se.FieldErrors)
				}
				if se.UserMessage() != "Step config does not match the action schema." {
					t.Errorf("UserMessage = %q, want the server's bare sentence", se.UserMessage())
				}
			},
		},
		{
			name:   "VALIDATION_FAILED with flat details (spec example shape)",
			status: 422,
			body: `{
				"meta":{"request_id":"req_V"},
				"error":{
					"code":"VALIDATION_FAILED",
					"message":"The request body has invalid fields.",
					"retriable":false,
					"details":{
						"capacity":["The capacity must be at least 0."],
						"from":["The from field is required."]
					}
				}
			}`,
			check: func(t *testing.T, err error) {
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("want *ValidationError, got %T", err)
				}
				if len(ve.FieldErrors) != 2 {
					t.Fatalf("want 2 field errors, got %d: %+v", len(ve.FieldErrors), ve.FieldErrors)
				}
				if ve.FieldErrors["capacity"][0] != "The capacity must be at least 0." {
					t.Errorf("wrong capacity msg: %v", ve.FieldErrors["capacity"])
				}
			},
		},
		{
			name:   "VALIDATION_FAILED with nested field_errors detail",
			status: 422,
			body: `{
				"meta":{"request_id":"req_V"},
				"error":{
					"code":"VALIDATION_FAILED",
					"message":"bad",
					"retriable":false,
					"details":{"field_errors":{"name":["required"]}}
				}
			}`,
			check: func(t *testing.T, err error) {
				var ve *ValidationError
				if !errors.As(err, &ve) {
					t.Fatalf("want *ValidationError, got %T", err)
				}
				if got := ve.FieldErrors["name"]; len(got) != 1 || got[0] != "required" {
					t.Errorf("nested field_errors not extracted: %+v", ve.FieldErrors)
				}
			},
		},
		{
			name:   "IDEMPOTENCY_CONFLICT carries key",
			status: 409,
			body: `{
				"meta":{"request_id":"req_I"},
				"error":{"code":"IDEMPOTENCY_CONFLICT","message":"reused","retriable":false,
				         "details":{"key":"01HXY"}}
			}`,
			check: func(t *testing.T, err error) {
				var e *IdempotencyConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *IdempotencyConflictError, got %T", err)
				}
				if e.Key != "01HXY" {
					t.Errorf("wrong key: %q", e.Key)
				}
			},
		},
		{
			name:   "IDEMPOTENCY_IN_PROGRESS carries key",
			status: 409,
			body: `{"meta":{},"error":{"code":"IDEMPOTENCY_IN_PROGRESS","message":"x","retriable":true,
			         "details":{"key":"01HXY"}}}`,
			check: func(t *testing.T, err error) {
				var e *IdempotencyInProgressError
				if !errors.As(err, &e) {
					t.Fatalf("want *IdempotencyInProgressError, got %T", err)
				}
				if e.Key != "01HXY" {
					t.Errorf("wrong key: %q", e.Key)
				}
			},
		},
		{
			name:   "IDEMPOTENCY_UNKNOWN carries key",
			status: 409,
			body: `{"meta":{},"error":{"code":"IDEMPOTENCY_UNKNOWN","message":"x","retriable":false,
			         "details":{"key":"01HXY"}}}`,
			check: func(t *testing.T, err error) {
				var e *IdempotencyUnknownError
				if !errors.As(err, &e) {
					t.Fatalf("want *IdempotencyUnknownError, got %T", err)
				}
			},
		},
		{
			name:   "DISCOUNT_NOT_APPLICABLE carries discount_id and reason",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"DISCOUNT_NOT_APPLICABLE",
				"message":"discount cannot be applied",
				"retriable":false,
				"details":{"discount_id":"disc_7","reason":"minimum spend not met"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *DiscountNotApplicableError
				if !errors.As(err, &e) {
					t.Fatalf("want *DiscountNotApplicableError, got %T", err)
				}
				if e.DiscountID != "disc_7" || e.Reason != "minimum spend not met" {
					t.Errorf("wrong fields: %+v", e)
				}
			},
		},
		{
			name:   "DISCOUNT_NOT_APPLICABLE falls back to message when reason missing",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"DISCOUNT_NOT_APPLICABLE",
				"message":"already redeemed",
				"retriable":false,
				"details":{"discount_id":"disc_7"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *DiscountNotApplicableError
				if !errors.As(err, &e) {
					t.Fatalf("want *DiscountNotApplicableError, got %T", err)
				}
				if e.Reason != "already redeemed" {
					t.Errorf("expected fallback to message, got %q", e.Reason)
				}
			},
		},
		{
			name:   "RESOURCE_IN_USE",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"RESOURCE_IN_USE","message":"category in use","retriable":false,
				"details":{"resource_type":"category","related_type":"product"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *ResourceInUseError
				if !errors.As(err, &e) {
					t.Fatalf("want *ResourceInUseError, got %T", err)
				}
				if e.ResourceType != "category" || e.RelatedType != "product" {
					t.Errorf("wrong fields: %+v", e)
				}
			},
		},
		{
			name:   "AVAILABILITY_HAS_CONFIRMED_BOOKING (single delete shape)",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"AVAILABILITY_HAS_CONFIRMED_BOOKING","message":"row has confirmed booking","retriable":false,
				"details":{"availability_id":"av_42"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *AvailabilityHasConfirmedBookingError
				if !errors.As(err, &e) {
					t.Fatalf("want *AvailabilityHasConfirmedBookingError, got %T", err)
				}
				if e.AvailabilityID != "av_42" {
					t.Errorf("wrong AvailabilityID: %q", e.AvailabilityID)
				}
				if e.TotalBlocked != 0 || len(e.SampleAvailabilityIDs) != 0 {
					t.Errorf("bulk fields should be unset on single-delete shape: %+v", e)
				}
			},
		},
		{
			name:   "AVAILABILITY_HAS_CONFIRMED_BOOKING (bulk delete shape)",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"AVAILABILITY_HAS_CONFIRMED_BOOKING","message":"7 rows have confirmed bookings","retriable":false,
				"details":{"total_blocked":7,"sample_availability_ids":["av_1","av_2","av_3"]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *AvailabilityHasConfirmedBookingError
				if !errors.As(err, &e) {
					t.Fatalf("want *AvailabilityHasConfirmedBookingError, got %T", err)
				}
				if e.AvailabilityID != "" {
					t.Errorf("single-delete field should be unset on bulk shape: %q", e.AvailabilityID)
				}
				if e.TotalBlocked != 7 {
					t.Errorf("wrong TotalBlocked: %d", e.TotalBlocked)
				}
				if len(e.SampleAvailabilityIDs) != 3 {
					t.Errorf("wrong sample ids: %v", e.SampleAvailabilityIDs)
				}
			},
		},
		{
			name:   "BOOKING_RESOURCE_STATE_STALE carries both tokens",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_STATE_STALE","message":"stale","retriable":false,
				"details":{"expected_resource_state_token":"tok_old","current_resource_state_token":"tok_new"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceStateStaleError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceStateStaleError, got %T", err)
				}
				if e.Expected != "tok_old" || e.Current != "tok_new" {
					t.Errorf("wrong tokens: %+v", e)
				}
			},
		},
		{
			name:   "BOOKING_RESOURCE_STATE_STALE tolerates short detail keys",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_STATE_STALE","message":"stale","retriable":false,
				"details":{"expected":"tok_old","current":"tok_new"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceStateStaleError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceStateStaleError, got %T", err)
				}
				if e.Expected != "tok_old" || e.Current != "tok_new" {
					t.Errorf("wrong tokens: %+v", e)
				}
			},
		},
		{
			// The wire shape the server actually sends: every refused id in one
			// `rejections[]`, each with the code naming the field it was sent in.
			name:   "BOOKING_RESOURCE_CONFLICT reports every rejection",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_CONFLICT","message":"The requested booking resource state is not valid.","retriable":false,
				"details":{"rejections":[
					{"resource_id":"77","code":"EQUIPMENT_RESOURCE_IS_MAIN","message":"A booking holds exactly one."},
					{"resource_id":"91","code":"MAIN_RESOURCE_NOT_AVAILABLE","message":"Already on an overlapping departure."}
				]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceConflictError, got %T", err)
				}
				if len(e.Rejections) != 2 {
					t.Fatalf("want 2 rejections, got %d", len(e.Rejections))
				}
				if e.Rejections[0].ResourceID != "77" || e.Rejections[0].Code != "EQUIPMENT_RESOURCE_IS_MAIN" {
					t.Errorf("wrong first rejection: %+v", e.Rejections[0])
				}
				if e.Rejections[1].ResourceID != "91" || e.Rejections[1].Code != "MAIN_RESOURCE_NOT_AVAILABLE" {
					t.Errorf("wrong second rejection: %+v", e.Rejections[1])
				}
				// Both codes must survive into what the user reads — that is the
				// whole point of decoding them.
				msg := e.UserMessage()
				for _, want := range []string{"EQUIPMENT_RESOURCE_IS_MAIN", "MAIN_RESOURCE_NOT_AVAILABLE", "77", "91"} {
					if !strings.Contains(msg, want) {
						t.Errorf("UserMessage missing %q:\n%s", want, msg)
					}
				}
			},
		},
		{
			// resource_id is cast to a string server-side, but a bare number
			// must not drop the id from the message.
			name:   "BOOKING_RESOURCE_CONFLICT with numeric resource_id",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_CONFLICT","message":"not valid","retriable":false,
				"details":{"rejections":[{"resource_id":77,"code":"MAIN_RESOURCE_NOT_ON_PRODUCT_OPTION","message":"Attach it first."}]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceConflictError, got %T", err)
				}
				if len(e.Rejections) != 1 || e.Rejections[0].ResourceID != "77" {
					t.Fatalf("wrong rejections: %+v", e.Rejections)
				}
			},
		},
		{
			name:   "BOOKING_RESOURCE_CONFLICT falls back to top-level message",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_CONFLICT","message":"resource is not attached to this product option","retriable":false,
				"details":{}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceConflictError, got %T", err)
				}
				if len(e.Rejections) != 0 {
					t.Errorf("Rejections should be empty: %+v", e.Rejections)
				}
				if e.Message != "resource is not attached to this product option" {
					t.Errorf("wrong Message: %q", e.Message)
				}
			},
		},
		{
			// details carries the same four keys the 200 returns under
			// `ticket_reissue`, so the preview and the refusal render alike.
			name:   "TICKET_REISSUE_NOT_CONFIRMED carries the reissue block",
			status: 422,
			body: `{"meta":{},"error":{
				"code":"TICKET_REISSUE_NOT_CONFIRMED","message":"Changing the ticket type reissues tickets.",
				"hint":"Preview it with dry_run: true.","retriable":false,
				"details":{"delivery_method_from":"VOUCHER","delivery_method_to":"TICKET","affected_bookings":12,"customers_notified":false}
			}}`,
			check: func(t *testing.T, err error) {
				var e *TicketReissueNotConfirmedError
				if !errors.As(err, &e) {
					t.Fatalf("want *TicketReissueNotConfirmedError, got %T", err)
				}
				if e.From != "VOUCHER" || e.To != "TICKET" {
					t.Errorf("wrong methods: %+v", e)
				}
				if e.AffectedBookings != 12 {
					t.Errorf("wrong AffectedBookings: %d", e.AffectedBookings)
				}
				if !strings.Contains(e.UserMessage(), "12 existing booking(s)") {
					t.Errorf("blast radius missing from message:\n%s", e.UserMessage())
				}
			},
		},
		{
			// A rejections array of the wrong shape must not lose the error:
			// fall back to the envelope message rather than returning nothing.
			name:   "BOOKING_RESOURCE_CONFLICT tolerates a malformed rejections field",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_CONFLICT","message":"not valid","retriable":false,
				"details":{"rejections":"not-an-array"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceConflictError, got %T", err)
				}
				if len(e.Rejections) != 0 {
					t.Errorf("want no rejections from a malformed field, got %+v", e.Rejections)
				}
				if !strings.Contains(e.UserMessage(), "not valid") {
					t.Errorf("envelope message must survive:\n%s", e.UserMessage())
				}
			},
		},
		{
			// A null id still carries a usable code; the message just omits
			// the "resource N:" prefix rather than printing "resource <nil>".
			name:   "BOOKING_RESOURCE_CONFLICT tolerates a null resource_id",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"BOOKING_RESOURCE_CONFLICT","message":"not valid","retriable":false,
				"details":{"rejections":[{"resource_id":null,"code":"MAIN_RESOURCE_NOT_AVAILABLE","message":"busy"}]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *BookingResourceConflictError
				if !errors.As(err, &e) {
					t.Fatalf("want *BookingResourceConflictError, got %T", err)
				}
				if len(e.Rejections) != 1 || e.Rejections[0].ResourceID != "" {
					t.Fatalf("want one rejection with an empty id, got %+v", e.Rejections)
				}
				msg := e.UserMessage()
				if !strings.Contains(msg, "MAIN_RESOURCE_NOT_AVAILABLE") {
					t.Errorf("code must survive a null id:\n%s", msg)
				}
				if strings.Contains(msg, "resource :") {
					t.Errorf("empty id must not render a dangling prefix:\n%s", msg)
				}
			},
		},
		{
			name:   "WORKFLOW_NOT_EDITABLE carries status + hint",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"WORKFLOW_NOT_EDITABLE","message":"not editable","hint":"Deactivate first.","retriable":false,
				"details":{"status":"active"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *WorkflowNotEditableError
				if !errors.As(err, &e) {
					t.Fatalf("want *WorkflowNotEditableError, got %T", err)
				}
				if e.Status != "active" {
					t.Errorf("wrong Status: %q", e.Status)
				}
				if e.Hint != "Deactivate first." {
					t.Errorf("wrong Hint: %q", e.Hint)
				}
			},
		},
		{
			name:   "WORKFLOW_NOT_EDITABLE tolerates alternate workflow_status key",
			status: 409,
			body: `{"meta":{},"error":{
				"code":"WORKFLOW_NOT_EDITABLE","message":"x","retriable":false,
				"details":{"workflow_status":"active"}
			}}`,
			check: func(t *testing.T, err error) {
				var e *WorkflowNotEditableError
				if !errors.As(err, &e) {
					t.Fatalf("want *WorkflowNotEditableError, got %T", err)
				}
				if e.Status != "active" {
					t.Errorf("wrong Status from workflow_status fallback: %q", e.Status)
				}
			},
		},
		{
			name:   "WORKFLOW_NOT_ACTIVATABLE extracts errors[] with step_id",
			status: 422,
			body: `{"meta":{},"error":{
				"code":"WORKFLOW_NOT_ACTIVATABLE",
				"message":"Workflow cannot be activated.",
				"hint":"Fix the validation errors below and try activating again.",
				"retriable":false,
				"details":{"errors":[
					{"code":"NO_TRIGGER","message":"Workflow has no trigger step."},
					{"code":"INVALID_STEP_CONFIG","message":"Step config invalid.","step_id":42}
				]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *WorkflowNotActivatableError
				if !errors.As(err, &e) {
					t.Fatalf("want *WorkflowNotActivatableError, got %T", err)
				}
				if len(e.Errors) != 2 {
					t.Fatalf("want 2 failures, got %d: %+v", len(e.Errors), e.Errors)
				}
				if e.Errors[0].Code != "NO_TRIGGER" || e.Errors[0].StepID != nil {
					t.Errorf("first failure mis-decoded: %+v", e.Errors[0])
				}
				if e.Errors[1].Code != "INVALID_STEP_CONFIG" || e.Errors[1].StepID == nil || *e.Errors[1].StepID != 42 {
					t.Errorf("second failure mis-decoded: %+v", e.Errors[1])
				}
				if e.Hint == "" {
					t.Error("Hint dropped")
				}
			},
		},
		{
			name:   "PAYLOAD_TOO_LARGE parses byte counts",
			status: 413,
			body: `{"meta":{},"error":{
				"code":"PAYLOAD_TOO_LARGE","message":"big","retriable":false,
				"details":{"actual_bytes":12582912,"max_bytes":10485760}
			}}`,
			check: func(t *testing.T, err error) {
				var e *PayloadTooLargeError
				if !errors.As(err, &e) {
					t.Fatalf("want *PayloadTooLargeError, got %T", err)
				}
				if e.ActualBytes != 12582912 || e.MaxBytes != 10485760 {
					t.Errorf("wrong byte fields: %+v", e)
				}
			},
		},
		{
			name:   "UNSUPPORTED_MEDIA_TYPE",
			status: 415,
			body: `{"meta":{},"error":{
				"code":"UNSUPPORTED_MEDIA_TYPE","message":"nope","retriable":false,
				"details":{"got":"image/bmp","allowed":["image/jpeg","image/png"]}
			}}`,
			check: func(t *testing.T, err error) {
				var e *UnsupportedMediaTypeError
				if !errors.As(err, &e) {
					t.Fatalf("want *UnsupportedMediaTypeError, got %T", err)
				}
				if e.Got != "image/bmp" || len(e.Allowed) != 2 {
					t.Errorf("wrong fields: %+v", e)
				}
			},
		},
		{
			name:   "RATE_LIMITED parses retry_after_seconds from body",
			status: 429,
			body: `{"meta":{},"error":{
				"code":"RATE_LIMITED","message":"slow down","retriable":true,
				"details":{"retry_after_seconds":42}
			}}`,
			check: func(t *testing.T, err error) {
				var e *RateLimitError
				if !errors.As(err, &e) {
					t.Fatalf("want *RateLimitError, got %T", err)
				}
				if e.RetryAfter != 42*time.Second {
					t.Errorf("wrong retry-after: %v", e.RetryAfter)
				}
			},
		},
		{
			name:   "INTERNAL_ERROR maps to ServerError",
			status: 500,
			body:   `{"meta":{"request_id":"req_S"},"error":{"code":"INTERNAL_ERROR","message":"boom","retriable":false}}`,
			check: func(t *testing.T, err error) {
				var e *ServerError
				if !errors.As(err, &e) {
					t.Fatalf("want *ServerError, got %T", err)
				}
				if e.Status != 500 || e.RequestID != "req_S" {
					t.Errorf("wrong fields: %+v", e)
				}
			},
		},
		{
			name:   "5xx with no recognized code maps to ServerError",
			status: 502,
			body:   `{"meta":{"request_id":"req_5"},"error":{"code":"BAD_GATEWAY","message":"upstream","retriable":true}}`,
			check: func(t *testing.T, err error) {
				var e *ServerError
				if !errors.As(err, &e) {
					t.Fatalf("want *ServerError, got %T: %v", err, err)
				}
				if e.RequestID != "req_5" {
					t.Errorf("expected request_id propagated, got %q", e.RequestID)
				}
			},
		},
		{
			name:   "5xx with unparseable body falls back to ServerError",
			status: 503,
			body:   `<html>oops</html>`,
			check: func(t *testing.T, err error) {
				var e *ServerError
				if !errors.As(err, &e) {
					t.Fatalf("want *ServerError, got %T: %v", err, err)
				}
				if e.Status != 503 {
					t.Errorf("wrong status: %d", e.Status)
				}
			},
		},
		{
			name:   "4xx with unknown code falls back to RawAPIError",
			status: 409,
			body:   `{"meta":{},"error":{"code":"BOOKING_ALREADY_CANCELLED","message":"already cancelled","retriable":false}}`,
			check: func(t *testing.T, err error) {
				var e *RawAPIError
				if !errors.As(err, &e) {
					t.Fatalf("want *RawAPIError, got %T: %v", err, err)
				}
				if e.Code != "BOOKING_ALREADY_CANCELLED" || e.Message != "already cancelled" {
					t.Errorf("wrong fields: %+v", e)
				}
			},
		},
		{
			name:   "4xx with unparseable body falls back to RawAPIError carrying body",
			status: 400,
			body:   `not json`,
			check: func(t *testing.T, err error) {
				var e *RawAPIError
				if !errors.As(err, &e) {
					t.Fatalf("want *RawAPIError, got %T: %v", err, err)
				}
				if !strings.Contains(e.Message, "not json") {
					t.Errorf("expected raw body in message, got %q", e.Message)
				}
			},
		},
		{
			name:   "2xx triggers ResponseDriftError (caller misuse)",
			status: 200,
			body:   `{"meta":{},"data":{}}`,
			check: func(t *testing.T, err error) {
				var e *ResponseDriftError
				if !errors.As(err, &e) {
					t.Fatalf("want *ResponseDriftError, got %T: %v", err, err)
				}
				if e.Status != 200 {
					t.Errorf("wrong status: %d", e.Status)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ParseError(tc.status, []byte(tc.body))
			if err == nil {
				t.Fatal("want error, got nil")
			}
			tc.check(t, err)
			// Every typed error in the inventory taxonomy must implement
			// UserMessenger so the cobra error handler can render it.
			if _, ok := err.(UserMessenger); !ok {
				t.Errorf("returned error %T does not implement UserMessenger", err)
			}
		})
	}
}

// TestParseRetryAfter covers both the delta-seconds and HTTP-date paths,
// plus the empty/garbage cases that should yield 0.
func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name   string
		header string
		want   time.Duration
		fuzzy  bool // for HTTP-date case where exact compare is brittle
	}{
		{name: "empty", header: "", want: 0},
		{name: "whitespace", header: "   ", want: 0},
		{name: "junk", header: "not a number", want: 0},
		{name: "seconds", header: "42", want: 42 * time.Second},
		{name: "zero seconds", header: "0", want: 0},
		{name: "negative seconds rejected", header: "-5", want: 0},
		{
			name:   "http date in the future",
			header: time.Now().Add(2 * time.Hour).UTC().Format(time.RFC1123),
			fuzzy:  true,
		},
		{
			name:   "http date in the past returns zero",
			header: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC1123),
			want:   0,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseRetryAfter(tc.header)
			if tc.fuzzy {
				// We expect somewhere in the (1h, 3h) window to absorb the
				// RFC1123 second-resolution truncation and a tiny clock skew.
				if got < time.Hour || got > 3*time.Hour {
					t.Errorf("HTTP-date got %v, want roughly 2h", got)
				}
				return
			}
			if got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestWithRetryAfter ensures the helper folds Retry-After header data into
// a *RateLimitError without affecting other error types.
func TestWithRetryAfter(t *testing.T) {
	t.Run("sets retry on RateLimitError", func(t *testing.T) {
		base := &RateLimitError{}
		out := WithRetryAfter(base, 30*time.Second)
		var rl *RateLimitError
		if !errors.As(out, &rl) {
			t.Fatalf("expected *RateLimitError, got %T", out)
		}
		if rl.RetryAfter != 30*time.Second {
			t.Errorf("retry not applied: %v", rl.RetryAfter)
		}
	})
	t.Run("preserves existing retry when header is zero", func(t *testing.T) {
		base := &RateLimitError{RetryAfter: 5 * time.Second}
		out := WithRetryAfter(base, 0)
		var rl *RateLimitError
		_ = errors.As(out, &rl)
		if rl.RetryAfter != 5*time.Second {
			t.Errorf("body-side retry was clobbered: %v", rl.RetryAfter)
		}
	})
	t.Run("noop on other types", func(t *testing.T) {
		base := &AuthError{Message: "x"}
		out := WithRetryAfter(base, 10*time.Second)
		if out != base {
			t.Errorf("expected unchanged error, got %v", out)
		}
	})
}

// TestParseError_FlatErrorStringBody covers the shape admission gates answer
// with. WorkflowsIncludedInSubscription returns exactly this, with 404, for a
// tenant whose plan excludes workflows — and `GET /workflow-nodes` is the only
// way a caller learns the workflow vocabulary, so this is a path real users hit.
//
// Before the flat shape was handled, the envelope parser failed (its `error` is
// an object) and the raw bytes became the message, so the user read a line of
// JSON under a status that says "not found" when the real answer is "not on your
// plan".
func TestParseError_FlatErrorStringBody(t *testing.T) {
	const msg = "Workflows are not included in your subscription plan."
	err := ParseError(404, []byte(`{"error":"`+msg+`"}`))

	var raw *RawAPIError
	if !errors.As(err, &raw) {
		t.Fatalf("ParseError returned %T, want *RawAPIError", err)
	}
	if raw.Message != msg {
		t.Errorf("Message = %q, want %q", raw.Message, msg)
	}
	if raw.Code != "" {
		t.Errorf("Code = %q, want empty so UserMessage prints the sentence alone", raw.Code)
	}
	// The whole point: the user reads the server's sentence, not JSON.
	if got := raw.UserMessage(); got != msg {
		t.Errorf("UserMessage() = %q, want %q", got, msg)
	}
	if strings.Contains(raw.UserMessage(), "{") {
		t.Errorf("UserMessage() still looks like JSON: %q", raw.UserMessage())
	}
}

// TestParseError_FlatShapeDoesNotShadowTheEnvelope pins the boundary. The flat
// branch must not intercept bodies the registry already understands, and junk
// must still reach the raw-body fallback — that arm exists so the user sees
// SOMETHING rather than a generic "api error".
func TestParseError_FlatShapeDoesNotShadowTheEnvelope(t *testing.T) {
	t.Run("proper envelope still routes by code", func(t *testing.T) {
		err := ParseError(404, []byte(`{"error":{"code":"NOT_FOUND","message":"gone","details":{"resource_type":"product","id":"p_1"}}}`))
		var nf *NotFoundError
		if !errors.As(err, &nf) {
			t.Fatalf("ParseError returned %T, want *NotFoundError", err)
		}
		if nf.ResourceType != "product" || nf.ID != "p_1" {
			t.Errorf("NotFoundError = %+v, want product/p_1", nf)
		}
	})

	t.Run("junk body still preserves the raw bytes", func(t *testing.T) {
		err := ParseError(400, []byte(`<html>502 upstream</html>`))
		var raw *RawAPIError
		if !errors.As(err, &raw) {
			t.Fatalf("ParseError returned %T, want *RawAPIError", err)
		}
		if !strings.Contains(raw.Message, "502 upstream") {
			t.Errorf("Message = %q, want the raw body preserved", raw.Message)
		}
	})

	t.Run("non-string error value is not the flat shape", func(t *testing.T) {
		// Neither the envelope nor the flat shape. It must not be reported as a
		// message of "42"; the raw body is the honest answer.
		err := ParseError(400, []byte(`{"error":42}`))
		var raw *RawAPIError
		if !errors.As(err, &raw) {
			t.Fatalf("ParseError returned %T, want *RawAPIError", err)
		}
		if raw.Message != `{"error":42}` {
			t.Errorf("Message = %q, want the raw body", raw.Message)
		}
	})

	t.Run("empty error string is not a usable message", func(t *testing.T) {
		err := ParseError(400, []byte(`{"error":"   "}`))
		var raw *RawAPIError
		if !errors.As(err, &raw) {
			t.Fatalf("ParseError returned %T, want *RawAPIError", err)
		}
		if raw.Message != `{"error":"   "}` {
			t.Errorf("Message = %q, want the raw body rather than a blank message", raw.Message)
		}
	})

	t.Run("5xx still becomes ServerError", func(t *testing.T) {
		err := ParseError(503, []byte(`{"error":"down for maintenance"}`))
		var se *ServerError
		if !errors.As(err, &se) {
			t.Fatalf("ParseError returned %T, want *ServerError", err)
		}
	})
}

// TestKeyReleasingConflictError_NamesTheKeyItTellsYouToReuse is the regression
// test for advice that named a lever the CLI did not hand over.
//
// The message says to retry "under the SAME key", and the type carried no key.
// The CLI mints a UUIDv7 per invocation and prints it nowhere — it reaches
// ~/.ceebee/audit.jsonl and no other surface — so the obvious retry, re-running
// the command, mints a FRESH key and takes the second booking this very message
// warns about. Two independent reviewers raised it before it was fixed.
//
// Value: protects=a key-releasing 409 names the key to reuse and the flag that reuses it, whenever the key is known; fails_when=the Key field is dropped, left unpopulated, or the message stops naming --idempotency-key; why_new=the sibling test asserts the code and the no-double-booking sentence but nothing carried or checked the key; seam=none; no_claim=does not prove the key reaches this type in the real CLI, which TestWire_KeyReleasing409ReportsTheKeyTheServerSaw covers
func TestKeyReleasingConflictError_NamesTheKeyItTellsYouToReuse(t *testing.T) {
	const key = "01a1c127-3a90-7071-9211-0a37b60358ae"

	t.Run("with a key it names the key and the flag", func(t *testing.T) {
		e := &KeyReleasingConflictError{Code: "CAPACITY_UNAVAILABLE", Message: "Full.", Key: key}
		msg := e.UserMessage()
		for _, want := range []string{key, "--idempotency-key", "double booking"} {
			if !strings.Contains(msg, want) {
				t.Errorf("UserMessage() = %q, want it to contain %q", msg, want)
			}
		}
		// The old wording told the caller to reuse a key it never showed. If
		// that sentence comes back while a key IS known, the advice is
		// unactionable again.
		if strings.Contains(msg, "under the SAME key once the cause clears") {
			t.Errorf("UserMessage() still gives the keyless instruction although the key is known: %q", msg)
		}
		if !strings.Contains(e.Error(), key) {
			t.Errorf("Error() = %q, want the key for logs and %%v", e.Error())
		}
	})

	// An unknown key must not invent one or print an empty slot: a caller who
	// passed --idempotency-key themselves already has it.
	t.Run("without a key it still reads correctly", func(t *testing.T) {
		e := &KeyReleasingConflictError{Code: "NO_RESOURCE_AVAILABLE", Message: "None free."}
		msg := e.UserMessage()
		if !strings.Contains(msg, "SAME key") {
			t.Errorf("UserMessage() = %q, want the same-key instruction when no key is known", msg)
		}
		for _, bad := range []string{"()", "--idempotency-key \n", "key="} {
			if strings.Contains(msg, bad) {
				t.Errorf("UserMessage() = %q, want no empty slot (%q)", msg, bad)
			}
		}
		if strings.Contains(e.Error(), "key=") {
			t.Errorf("Error() = %q, want no empty key slot", e.Error())
		}
	})
}

// TestParseError_KeyReleasingConflicts covers the three booking 409s spec
// 1.47.0 added, and the one thing a RawAPIError fallback cannot say.
//
// The server's sentence explains what went wrong. Nothing on the wire says
// what to do about the idempotency KEY — and every OTHER 409 on this API
// replays a stored response, so the habit the rest of the surface teaches
// (mint a fresh key, try again) is exactly wrong here. The spec: "minting a new
// one for it is how a retry becomes a double booking."
//
// Value: protects=the three key-releasing 409s surface as a typed error whose message tells the caller to retry under the SAME key; fails_when=a code is dropped from the registry (it falls back to RawAPIError and the retry advice disappears) or the advice stops naming the key; why_new=all three codes are new in this spec sync and nothing mapped them; seam=none
func TestParseError_KeyReleasingConflicts(t *testing.T) {
	for _, code := range []string{"CAPACITY_UNAVAILABLE", "DEPARTURE_NOT_BOOKABLE", "NO_RESOURCE_AVAILABLE"} {
		t.Run(code, func(t *testing.T) {
			body := `{"meta":{"request_id":"req_1"},"error":{"code":"` + code +
				`","message":"The departure is full.","retriable":true}}`
			err := ParseError(409, []byte(body))

			var kr *KeyReleasingConflictError
			if !errors.As(err, &kr) {
				t.Fatalf("want *KeyReleasingConflictError, got %T: %v", err, err)
			}
			if kr.Code != code {
				t.Errorf("Code = %q, want %q", kr.Code, code)
			}
			um, ok := err.(UserMessenger)
			if !ok {
				t.Fatalf("%T does not implement UserMessenger, so the cobra path cannot render it", err)
			}
			msg := um.UserMessage()
			// The server's own sentence has to survive — the advice is in
			// addition to the reason, not instead of it.
			if !strings.Contains(msg, "The departure is full.") {
				t.Errorf("UserMessage dropped the server's reason: %q", msg)
			}
			// And the part no other surface states.
			if !strings.Contains(msg, "SAME key") {
				t.Errorf("UserMessage does not tell the caller to retry under the same key, "+
					"which is the only thing this type adds over RawAPIError: %q", msg)
			}
		})
	}

	// The contrast case, which is what makes the advice meaningful: a 409 that
	// DOES persist must not pick up the same message. If it did, the advice
	// would be noise on every conflict rather than a distinction.
	t.Run("a replaying 409 is not treated as key-releasing", func(t *testing.T) {
		body := `{"meta":{"request_id":"req_2"},"error":{"code":"IDEMPOTENCY_CONFLICT",` +
			`"message":"Key already used with a different body.","retriable":false}}`
		err := ParseError(409, []byte(body))
		var kr *KeyReleasingConflictError
		if errors.As(err, &kr) {
			t.Fatalf("IDEMPOTENCY_CONFLICT was typed as key-releasing; it replays its stored response")
		}
	})
}

// TestParseError_PlanLimitReached covers the 403 that is an ENTITLEMENT rather
// than a permission (spec 1.38.0-1.40.0).
//
// The distinction is the actionable part: `FORBIDDEN` means this token or role
// may not do it, so fixing the token helps; this means the ACCOUNT has run out,
// so nothing about the request helps and a caller reading it as a permissions
// problem retries forever. The three `details` keys are what turn it into a
// sentence an operator can act on.
//
// Value: protects=PLAN_LIMIT_REACHED surfaces its plan_item/limit/current and says the request cannot be fixed; fails_when=the code leaves the registry, or limit/current are decoded through an int (a string "41" would silently print as 0, reading as "this plan includes none"); why_new=the code is new in this sync and nothing mapped it; seam=none
func TestParseError_PlanLimitReached(t *testing.T) {
	// `limit` and `current` arrive as JSON NUMBERS here...
	numeric := `{"meta":{"request_id":"req_3"},"error":{"code":"PLAN_LIMIT_REACHED",` +
		`"message":"Your plan includes 41 products.","retriable":false,` +
		`"details":{"plan_item":"products","limit":41,"current":41}}}`
	err := ParseError(403, []byte(numeric))

	var pl *PlanLimitReachedError
	if !errors.As(err, &pl) {
		t.Fatalf("want *PlanLimitReachedError, got %T: %v", err, err)
	}
	if pl.PlanItem != "products" || pl.Limit != "41" || pl.Current != "41" {
		t.Errorf("details not read: %+v", pl)
	}
	um, ok := err.(UserMessenger)
	if !ok {
		t.Fatalf("%T does not implement UserMessenger", err)
	}
	msg := um.UserMessage()
	for _, want := range []string{"products", "41", "ENTITLEMENT", "upgrade"} {
		if !strings.Contains(msg, want) {
			t.Errorf("UserMessage is missing %q: %q", want, msg)
		}
	}

	// ...and as JSON STRINGS on another, which is why they are read as raw
	// scalars. Decoded through an int64 a quoted "41" fails and reports 0,
	// which an operator reads as "this plan includes none".
	stringy := `{"meta":{"request_id":"req_4"},"error":{"code":"PLAN_LIMIT_REACHED",` +
		`"message":"Your plan includes 5 resources.","retriable":false,` +
		`"details":{"plan_item":"resources","limit":"5","current":"5"}}}`
	err = ParseError(403, []byte(stringy))
	if !errors.As(err, &pl) {
		t.Fatalf("want *PlanLimitReachedError, got %T: %v", err, err)
	}
	if pl.Limit != "5" || pl.Current != "5" {
		t.Errorf("a string-spelled limit was lost: %+v", pl)
	}

	// Absent details must not panic or invent a limit. `details` is
	// `additionalProperties: true`, so this shape is legal.
	bare := `{"meta":{"request_id":"req_5"},"error":{"code":"PLAN_LIMIT_REACHED",` +
		`"message":"Plan allowance exhausted.","retriable":false}}`
	err = ParseError(403, []byte(bare))
	if !errors.As(err, &pl) {
		t.Fatalf("want *PlanLimitReachedError, got %T: %v", err, err)
	}
	if got := err.(UserMessenger).UserMessage(); !strings.Contains(got, "Plan allowance exhausted.") {
		t.Errorf("UserMessage dropped the server's reason when details were absent: %q", got)
	}
}

// TestParseError_PlanLimitReachedPartialDetails is the regression test for a
// sentence that rendered its own blanks.
//
// `error.details` is `additionalProperties: true`, so a payload carrying
// `plan_item` with no `limit`/`current` is legal — and the first version of
// UserMessage branched only on an empty PlanItem, printing
// "(products:  of  used)". The two numbers it blanked are the ones that decide
// what the operator does next.
//
// Value: protects=a PLAN_LIMIT_REACHED with partial details renders a complete sentence with no empty slots; fails_when=UserMessage goes back to branching on PlanItem alone; why_new=the existing cases cover all-three and none, which are the two halves that already worked; seam=none
func TestParseError_PlanLimitReachedPartialDetails(t *testing.T) {
	for _, tc := range []struct{ name, details string }{
		{"plan_item only", `{"plan_item":"products"}`},
		{"missing limit", `{"plan_item":"products","current":41}`},
		{"missing current", `{"plan_item":"products","limit":41}`},
		{"null limit", `{"plan_item":"products","limit":null,"current":41}`},
		// The numbers without the label: dropping them because plan_item is
		// absent loses the part that decides what the operator does next.
		{"numbers but no plan_item", `{"limit":41,"current":41}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"meta":{"request_id":"r1"},"error":{"code":"PLAN_LIMIT_REACHED",` +
				`"message":"Plan allowance exhausted.","retriable":false,"details":` + tc.details + `}}`
			err := ParseError(403, []byte(body))
			var pl *PlanLimitReachedError
			if !errors.As(err, &pl) {
				t.Fatalf("want *PlanLimitReachedError, got %T", err)
			}
			msg := err.(UserMessenger).UserMessage()
			// The specific shape of the bug: a blank slot between words.
			for _, blank := range []string{" of  used", "(products:  of", ":  of"} {
				if strings.Contains(msg, blank) {
					t.Errorf("UserMessage renders a blank slot (%q): %q", blank, msg)
				}
			}
			if !strings.Contains(msg, "Plan allowance exhausted.") {
				t.Errorf("UserMessage dropped the server's reason: %q", msg)
			}
			if strings.Contains(tc.details, `"plan_item"`) && !strings.Contains(msg, "products") {
				t.Errorf("UserMessage dropped the plan item it does know: %q", msg)
			}
			// Whatever numbers the payload carried must survive — including
			// `current` with no `limit`, which used to print
			// "(allowance: products)" and drop the 41 entirely.
			if (strings.Contains(tc.details, `"limit":41`) || strings.Contains(tc.details, `"current":41`)) &&
				!strings.Contains(msg, "41") {
				t.Errorf("UserMessage dropped the number it does know: %q", msg)
			}
			if !strings.Contains(msg, "ENTITLEMENT") {
				t.Errorf("UserMessage dropped the entitlement-not-permission distinction: %q", msg)
			}
		})
	}

	// The complete-details path must still produce the richer sentence.
	full := `{"meta":{"request_id":"r1"},"error":{"code":"PLAN_LIMIT_REACHED",` +
		`"message":"Your plan includes 41 products.","retriable":false,` +
		`"details":{"plan_item":"products","limit":41,"current":41}}}`
	msg := ParseError(403, []byte(full)).(UserMessenger).UserMessage()
	if !strings.Contains(msg, "41 of 41 used") {
		t.Errorf("the complete-details sentence regressed: %q", msg)
	}
}

// TestPlanLimitReachedError_ErrorStringHasNoBlankSlots is the same assertion on
// the OTHER renderer, which is where the fix had not reached.
//
// UserMessage was restructured to branch on which details arrived; Error() kept
// a flat three-slot Sprintf, so an absent or partial `details` printed
// "PLAN_LIMIT_REACHED: item= limit= current=" — and three empty slots do not
// read as "the server did not say", they read as "the allowance is empty",
// which is a different and wrong fact about the account.
//
// What this does NOT protect, corrected after /qa checked it instead of
// assuming it: no CLI path prints this string. An earlier version of this
// comment claimed the audit log recorded it. It does not — the row carries
// `error_code` and no message — and cmd/root.go reaches UserMessage first for
// any type implementing UserMessenger, `--verbose` included. The test is worth
// keeping because Error() is part of the type's contract and arm 1 of that
// handler (`*api.ExitError`) prints `exitErr.Err`, so a future wrap would
// expose it; it is not evidence of an operator-visible bug repaired.
//
// Value: protects=Error() names only the detail slots the payload carried, on every partial shape; fails_when=Error() goes back to a flat three-slot format string; why_new=the partial-details test next door asserts on UserMessage only, and nothing covered Error(); seam=none; no_claim=any operator-visible surface (no CLI path prints Error() today; the audit row carries error_code, not the message)
func TestPlanLimitReachedError_ErrorStringHasNoBlankSlots(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     *PlanLimitReachedError
		want    []string // substrings that must appear
		notWant []string // substrings that must not
	}{
		{
			name: "all three",
			err:  &PlanLimitReachedError{PlanItem: "products", Limit: "41", Current: "41"},
			want: []string{"item=products", "limit=41", "current=41"},
			// A bare "current=" would match "current=41" here, so the
			// trailing-slot case is left to the generic check below; these two
			// can still be spelled as a key followed by a space.
			notWant: []string{"item= ", "limit= "},
		},
		{
			name:    "plan_item only",
			err:     &PlanLimitReachedError{PlanItem: "products"},
			want:    []string{"item=products"},
			notWant: []string{"limit=", "current="},
		},
		{
			name:    "numbers but no plan_item",
			err:     &PlanLimitReachedError{Limit: "41", Current: "41"},
			want:    []string{"limit=41", "current=41"},
			notWant: []string{"item="},
		},
		{
			// Nothing in details, but the server sent a sentence. Logging a
			// bare code throws away the only context there was.
			name:    "no details, message only",
			err:     &PlanLimitReachedError{Message: "Plan allowance exhausted."},
			want:    []string{"PLAN_LIMIT_REACHED", "Plan allowance exhausted."},
			notWant: []string{"item=", "limit=", "current="},
		},
		{
			// Nothing at all: the code alone, and no empty slots after it.
			name:    "wholly empty",
			err:     &PlanLimitReachedError{},
			want:    []string{"PLAN_LIMIT_REACHED"},
			notWant: []string{"item=", "limit=", "current=", ": "},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.err.Error()
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("Error() = %q, want it to contain %q", got, w)
				}
			}
			for _, n := range tc.notWant {
				if strings.Contains(got, n) {
					t.Errorf("Error() = %q, want it NOT to contain %q — that is the blank-slot shape", got, n)
				}
			}
			// The general form of the defect, independent of the cases above:
			// no key may be followed by nothing.
			for _, key := range []string{"item=", "limit=", "current="} {
				if i := strings.Index(got, key); i >= 0 {
					rest := got[i+len(key):]
					if rest == "" || strings.HasPrefix(rest, " ") {
						t.Errorf("Error() = %q leaves %q with no value", got, key)
					}
				}
			}
		})
	}
}
