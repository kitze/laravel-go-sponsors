package sponsors

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.laravel.com/web"
)

func TestSelfServeCheckoutPolarActivationAndCreativeSetup(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)

	var lastCheckoutReq PolarCheckoutRequest
	svc, err := NewService(Config{
		RefTag:                  "everyicon.dev",
		SiteName:                "EveryIcon",
		SiteDomain:              "everyicon.dev",
		SiteURL:                 "https://everyicon.dev",
		MaxGridSlots:            24,
		MonthlyPriceCents:       9900,
		YearlyMonthlyPriceCents: 6900,
		YearlyTotalCents:        82800,
		PolarMonthlyProductID:   "prod_monthly_123",
		PolarYearlyProductID:    "prod_yearly_456",
		SetupSecret:             "super-secret-signing-key",
		Now:                     func() time.Time { return now },
		CreatePolarCheckout: func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
			lastCheckoutReq = req
			return PolarCheckoutResult{
				CheckoutID:  "chk_polar_999",
				CheckoutURL: "https://buy.polar.sh/checkout/chk_polar_999",
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()

	// 1. Start yearly checkout
	checkout, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{
		Interval: "yearly",
		Email:    "founder@acme.dev",
	})
	if err != nil {
		t.Fatalf("StartSiteCheckout: %v", err)
	}
	if checkout.CheckoutURL != "https://buy.polar.sh/checkout/chk_polar_999" {
		t.Fatalf("unexpected checkout url: %s", checkout.CheckoutURL)
	}
	if lastCheckoutReq.ProductID != "prod_yearly_456" {
		t.Fatalf("expected yearly product id, got %s", lastCheckoutReq.ProductID)
	}
	if !strings.Contains(lastCheckoutReq.SuccessURL, "/sponsors/setup?booking="+checkout.BookingID) {
		t.Fatalf("expected setup success URL, got %s", lastCheckoutReq.SuccessURL)
	}

	// 2. Polar webhook arrives -> booking becomes active, but NOT leaked into public feed until creative is configured!
	activated, matched, err := svc.HandlePolarOrderPaid(ctx, "ord_123", "chk_polar_999", 82800, map[string]any{
		"sponsor_booking_id": checkout.BookingID,
	})
	if err != nil || !matched || activated == nil {
		t.Fatalf("HandlePolarOrderPaid failed: matched=%v err=%v", matched, err)
	}

	payloadBeforeSetup := svc.BuildPublicPayload(ctx, nil)
	for _, item := range payloadBeforeSetup.Items {
		if item.IsLocal {
			t.Fatalf("expected unconfigured placeholder booking to stay hidden, got local item %+v", item)
		}
		if item.ID == "kitze-everyicon" {
			t.Fatalf("expected current site domain everyicon.dev to be excluded from KitzeProducts")
		}
	}
	if len(payloadBeforeSetup.Items) < 15 {
		t.Fatalf("expected canonical Kitze products in public feed, got %d items", len(payloadBeforeSetup.Items))
	}
	if !payloadBeforeSetup.SiteCheckoutReady || len(payloadBeforeSetup.Plans) != 2 {
		t.Fatalf("expected site checkout ready with 2 plans, got %+v", payloadBeforeSetup)
	}

	// 3. Reject bad setup token
	if _, err := svc.GetSetupState(ctx, checkout.BookingID, "wrong-token", ""); err == nil {
		t.Fatal("expected invalid setup token to fail")
	}

	// 4. Valid setup token reads clean empty form state (paid=true, configured=false)
	token := svc.SignSetupToken(checkout.BookingID)
	state, err := svc.GetSetupState(ctx, checkout.BookingID, token, "")
	if err != nil {
		t.Fatalf("GetSetupState: %v", err)
	}
	if !state.Paid || state.Configured || state.Name != "" {
		t.Fatalf("expected paid=true configured=false empty name, got %+v", state)
	}

	// 5. Buyer saves real ad creative -> immediately appears live in public payload with ?ref=everyicon.dev!
	saved, err := svc.SaveSetupCreative(ctx, checkout.BookingID, token, SetupCreativeInput{
		Name:    "Acme Cloud",
		Tagline: "Zero-config edge Postgres for indie builders.",
		URL:     "https://acme.dev",
		LogoURL: "https://acme.dev/logo.png",
	})
	if err != nil {
		t.Fatalf("SaveSetupCreative: %v", err)
	}
	if !saved.Configured || saved.Name != "Acme Cloud" {
		t.Fatalf("expected configured Acme Cloud, got %+v", saved)
	}

	payloadAfterSetup := svc.BuildPublicPayload(ctx, nil)
	if payloadAfterSetup.ActiveCount != 1 {
		t.Fatalf("expected 1 live local sponsor activeCount, got %d", payloadAfterSetup.ActiveCount)
	}
	item := payloadAfterSetup.Items[0]
	if item.Name != "Acme Cloud" || !item.IsLocal || item.IsHouse || item.URL != "https://acme.dev?ref=everyicon.dev" {
		t.Fatalf("unexpected live sponsor item: %+v", item)
	}
}

func TestStartSiteCheckoutFallsBackToPolarCheckoutLink(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SiteName = "EveryIcon"
	cfg.SiteDomain = "everyicon.dev"
	cfg.SetupSecret = "test-setup-secret"
	cfg.PolarYearlyProductID = "prod_yearly"
	cfg.PolarYearlyCheckoutURL = "https://buy.polar.sh/polar_cl_yearly_test"
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{}, ErrInvalidConfig
	}

	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	resp, err := svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{
		Interval: "yearly",
		Email:    "founder@acme.dev",
	})
	if err != nil {
		t.Fatalf("StartSiteCheckout fallback failed: %v", err)
	}
	want := "https://buy.polar.sh/polar_cl_yearly_test?customer_email=founder%40acme.dev"
	if resp.CheckoutURL != want {
		t.Fatalf("expected %q, got %q", want, resp.CheckoutURL)
	}
}

func TestSetupTokenFailClosedWhenSecretEmpty(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SiteName = "EveryIcon"
	cfg.SiteDomain = "everyicon.dev"
	cfg.PolarYearlyProductID = "prod_yearly"
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{CheckoutID: "chk_1", CheckoutURL: "https://buy.polar.sh/chk_1"}, nil
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// SignSetupToken / SignSetupTokenForCheckout must fail closed ("")
	if tok := svc.SignSetupToken("sp_test"); tok != "" {
		t.Fatalf("expected empty setup token when SetupSecret is empty, got %q", tok)
	}
	if tok := svc.SignSetupTokenForCheckout("sp_test", "chk_1"); tok != "" {
		t.Fatalf("expected empty checkout setup token when SetupSecret is empty, got %q", tok)
	}

	// VerifySetupToken must reject empty tokens AND forged tokens signed with the old fallback key
	mac := hmac.New(sha256.New, []byte("kitze-sponsors-setup-fallback-key"))
	mac.Write([]byte("sponsor-setup:v1:sp_test"))
	legacyForged := hex.EncodeToString(mac.Sum(nil))[:32]
	if svc.VerifySetupToken("sp_test", legacyForged) {
		t.Fatal("VerifySetupToken must reject tokens forged with removed fallback key")
	}
	if svc.VerifySetupToken("sp_test", "") {
		t.Fatal("VerifySetupToken must reject empty token")
	}

	// StartSiteCheckout with server-side Polar checkout fails closed with ErrInvalidConfig
	if _, err := svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "yearly"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig when SetupSecret is empty, got %v", err)
	}

	// GetSetupState and SaveSetupCreative fail closed with ErrInvalidConfig
	if _, err := svc.GetSetupState(context.Background(), "sp_test", "v2.9999999999."+strings.Repeat("a", 64), ""); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig from GetSetupState, got %v", err)
	}
	if _, err := svc.SaveSetupCreative(context.Background(), "sp_test", "v2.9999999999."+strings.Repeat("a", 64), SetupCreativeInput{
		Name:    "Acme",
		Tagline: "Valid tagline text",
		URL:     "https://acme.dev",
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig from SaveSetupCreative, got %v", err)
	}

	// Setup HTTP handlers return 503 Service Unavailable when SetupSecret is missing
	httpReq := httptest.NewRequest(http.MethodGet, "/api/sponsors/setup/sp_test?token=abc", nil)
	httpReq.SetPathValue("booking", "sp_test")
	resp := svc.GetSetupHandler()(web.NewRequest(httpReq))
	if resp.Status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from GetSetupHandler without SetupSecret, got %d", resp.Status)
	}

	saveReq := httptest.NewRequest(http.MethodPost, "/api/sponsors/setup/sp_test", bytes.NewBufferString(`{"token":"abc","name":"Acme","tagline":"Valid tagline","url":"https://acme.dev"}`))
	saveReq.Header.Set("Content-Type", "application/json")
	saveReq.SetPathValue("booking", "sp_test")
	saveResp := svc.SaveSetupHandler()(web.NewRequest(saveReq))
	if saveResp.Status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 from SaveSetupHandler without SetupSecret, got %d", saveResp.Status)
	}
}

func TestSetupTokenTimeBoundAndCheckoutBoundVerification(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		mu.Lock()
		defer mu.Unlock()
		now = next
	}

	cfg := DefaultConfig()
	cfg.SiteName = "EveryIcon"
	cfg.SiteDomain = "everyicon.dev"
	cfg.SiteURL = "https://everyicon.dev"
	cfg.SetupSecret = "strong-test-secret-0123456789"
	cfg.SetupTokenTTL = 2 * time.Hour
	cfg.PolarMonthlyProductID = "prod_monthly"
	cfg.Now = getNow
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{
			CheckoutID:  "chk_bound_1",
			CheckoutURL: "https://buy.polar.sh/chk_bound_1",
		}, nil
	}

	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()
	checkout, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{Interval: "monthly"})
	if err != nil {
		t.Fatalf("StartSiteCheckout: %v", err)
	}

	parsedSetup, err := url.Parse(checkout.SetupURL)
	if err != nil {
		t.Fatalf("parse SetupURL: %v", err)
	}
	checkoutTok := parsedSetup.Query().Get("token")
	if !strings.HasPrefix(checkoutTok, "v2c.") {
		t.Fatalf("expected checkout-bound v2c token in SetupURL, got %q", checkoutTok)
	}

	// Checkout-bound token verifies only for the matching booking + checkout ID
	if !svc.VerifySetupTokenForCheckout(checkout.BookingID, "chk_bound_1", checkoutTok) {
		t.Fatal("expected v2c token to verify for matching checkoutID")
	}
	if svc.VerifySetupTokenForCheckout(checkout.BookingID, "chk_other", checkoutTok) {
		t.Fatal("expected v2c token to fail for mismatched checkoutID")
	}
	if svc.VerifySetupTokenForCheckout("sp_other", "chk_bound_1", checkoutTok) {
		t.Fatal("expected v2c token to fail for mismatched externalID")
	}
	// VerifySetupToken (unbound) rejects v2c tokens
	if svc.VerifySetupToken(checkout.BookingID, checkoutTok) {
		t.Fatal("expected VerifySetupToken to reject checkout-bound v2c token")
	}
	// GetSetupState accepts the v2c token because booking.PolarCheckoutID matches
	if _, err := svc.GetSetupState(ctx, checkout.BookingID, checkoutTok, ""); err != nil {
		t.Fatalf("GetSetupState with v2c token failed: %v", err)
	}

	// Plain v2 token works before expiry, rejects legacy v1 and rejects after expiry
	v2Tok := svc.SignSetupToken(checkout.BookingID)
	if !strings.HasPrefix(v2Tok, "v2.") {
		t.Fatalf("expected v2 token prefix, got %q", v2Tok)
	}
	if !svc.VerifySetupToken(checkout.BookingID, v2Tok) {
		t.Fatal("expected v2 token to verify before expiry")
	}
	legacyMac := hmac.New(sha256.New, []byte(cfg.SetupSecret))
	legacyMac.Write([]byte("sponsor-setup:v1:" + checkout.BookingID))
	legacyV1 := hex.EncodeToString(legacyMac.Sum(nil))[:32]
	if svc.VerifySetupToken(checkout.BookingID, legacyV1) {
		t.Fatal("expected legacy v1 token to be rejected")
	}

	// Advance clock past 2-hour TTL -> both v2 and v2c tokens MUST fail!
	setNow(now.Add(2*time.Hour + time.Second))
	if svc.VerifySetupToken(checkout.BookingID, v2Tok) {
		t.Fatal("expected expired v2 token to be rejected")
	}
	if svc.VerifySetupTokenForCheckout(checkout.BookingID, "chk_bound_1", checkoutTok) {
		t.Fatal("expected expired v2c token to be rejected")
	}
	if _, err := svc.GetSetupState(ctx, checkout.BookingID, checkoutTok, ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for expired token in GetSetupState, got %v", err)
	}
	if _, err := svc.SaveSetupCreative(ctx, checkout.BookingID, v2Tok, SetupCreativeInput{
		Name:    "Acme",
		Tagline: "Valid tagline here",
		URL:     "https://acme.dev",
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for expired token in SaveSetupCreative, got %v", err)
	}
}

func TestGetSetupStateRequiresMatchingPolarCheckoutID(t *testing.T) {
	var verifiedIDs []string
	cfg := DefaultConfig()
	cfg.SetupSecret = "secret-key"
	cfg.PolarMonthlyProductID = "prod_m"
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{CheckoutID: "chk_expected", CheckoutURL: "https://buy.polar.sh/chk_expected"}, nil
	}
	cfg.VerifyPolarCheckout = func(_ context.Context, checkoutID string) (PolarCheckoutVerification, error) {
		verifiedIDs = append(verifiedIDs, checkoutID)
		return PolarCheckoutVerification{Paid: true, OrderID: "ord_verified", PaidAmountCents: DefaultSiteMonthlyPriceCents}, nil
	}

	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	ctx := context.Background()
	resp, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{Interval: "monthly"})
	if err != nil {
		t.Fatalf("StartSiteCheckout: %v", err)
	}
	tok := svc.SignSetupToken(resp.BookingID)

	// Mismatched checkout_id must be rejected without calling VerifyPolarCheckout or activating!
	if _, err := svc.GetSetupState(ctx, resp.BookingID, tok, "chk_attacker_other"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for mismatched checkout_id, got %v", err)
	}
	if len(verifiedIDs) != 0 {
		t.Fatalf("VerifyPolarCheckout must not be called on mismatched checkout_id, got calls %v", verifiedIDs)
	}
	booking, err := svc.FindByExternalID(ctx, resp.BookingID)
	if err != nil || booking == nil || booking.Status != string(StatusPending) {
		t.Fatalf("booking must remain pending after mismatched checkout_id, got %+v err=%v", booking, err)
	}

	// Matching checkout_id activates cleanly
	state, err := svc.GetSetupState(ctx, resp.BookingID, tok, "chk_expected")
	if err != nil {
		t.Fatalf("GetSetupState with matching checkout_id failed: %v", err)
	}
	if !state.Paid || state.Status != string(StatusActive) {
		t.Fatalf("expected paid active booking, got %+v", state)
	}
	if len(verifiedIDs) != 1 || verifiedIDs[0] != "chk_expected" {
		t.Fatalf("expected VerifyPolarCheckout called with chk_expected, got %v", verifiedIDs)
	}
}

func TestUpdateCreativeRejectsDisallowedBookingStatuses(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		mu.Lock()
		defer mu.Unlock()
		now = next
	}

	cfg := DefaultConfig()
	cfg.SetupSecret = "secret-key"
	cfg.Now = getNow
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	creative := SetupCreativeInput{
		Name:    "Acme",
		Tagline: "Zero-config edge database",
		URL:     "https://acme.dev",
	}

	// 1. Canceled booking -> rejected
	bCanceled := NewCreateBooking(PlacementGrid, DurationMonth, "Init", "Init tagline", "https://init.dev")
	bCanceled.ExternalID = "sp_canceled"
	if _, err := svc.CreatePendingBooking(ctx, bCanceled); err != nil {
		t.Fatalf("create canceled: %v", err)
	}
	if _, err := svc.CancelBooking(ctx, "sp_canceled"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if _, err := svc.UpdateCreative(ctx, "sp_canceled", creative); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating canceled booking, got %v", err)
	}

	// 2. Rejected booking -> rejected
	bRejected := NewCreateBooking(PlacementGrid, DurationMonth, "Init", "Init tagline", "https://init.dev")
	bRejected.ExternalID = "sp_rejected"
	if _, err := svc.CreatePendingBooking(ctx, bRejected); err != nil {
		t.Fatalf("create rejected: %v", err)
	}
	if _, err := svc.RejectPending(ctx, "sp_rejected"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if _, err := svc.UpdateCreative(ctx, "sp_rejected", creative); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating rejected booking, got %v", err)
	}

	// 3. Refund-required booking -> rejected
	bRefund := NewCreateBooking(PlacementGrid, DurationMonth, "Init", "Init tagline", "https://init.dev")
	bRefund.ExternalID = "sp_refund"
	if _, err := svc.CreatePendingBooking(ctx, bRefund); err != nil {
		t.Fatalf("create refund: %v", err)
	}
	if _, err := svc.MarkRefundRequired(ctx, "sp_refund"); err != nil {
		t.Fatalf("mark refund_required: %v", err)
	}
	if _, err := svc.UpdateCreative(ctx, "sp_refund", creative); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating refund_required booking, got %v", err)
	}
	tok := svc.SignSetupToken("sp_refund")
	if _, err := svc.SaveSetupCreative(ctx, "sp_refund", tok, creative); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict via SaveSetupCreative on refund_required booking, got %v", err)
	}

	// 4. Expired booking -> rejected
	bExpired := NewCreateBooking(PlacementGrid, DurationDay, "Init", "Init tagline", "https://init.dev")
	bExpired.ExternalID = "sp_expired"
	if _, err := svc.CreatePendingBooking(ctx, bExpired); err != nil {
		t.Fatalf("create expired: %v", err)
	}
	if _, err := svc.ActivateComplimentary(ctx, "sp_expired"); err != nil {
		t.Fatalf("activate: %v", err)
	}
	setNow(now.Add(48 * time.Hour))
	if n, err := svc.ExpireEnded(ctx); err != nil || n != 1 {
		t.Fatalf("ExpireEnded: n=%d err=%v", n, err)
	}
	if _, err := svc.UpdateCreative(ctx, "sp_expired", creative); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict updating expired booking, got %v", err)
	}
}

func TestStartSiteCheckoutRateLimitEmailValidationAndFractionalPlanLabels(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		mu.Lock()
		defer mu.Unlock()
		now = next
	}

	cfg := DefaultConfig()
	cfg.SiteName = "EveryIcon"
	cfg.SiteDomain = "everyicon.dev"
	cfg.MonthlyPriceCents = 9950
	cfg.YearlyMonthlyPriceCents = 6975
	cfg.YearlyTotalCents = 83750
	cfg.PolarYearlyCheckoutURL = "https://buy.polar.sh/polar_cl_yearly"
	cfg.PolarMonthlyCheckoutURL = "https://buy.polar.sh/polar_cl_monthly"
	cfg.CheckoutRateLimit = 2
	cfg.CheckoutRateWindow = time.Minute
	cfg.Now = getNow

	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// M5: Fractional dollar prices are formatted accurately instead of integer-truncated!
	payload := svc.BuildPublicPayload(context.Background(), nil)
	if len(payload.Plans) != 2 {
		t.Fatalf("expected 2 plans, got %d", len(payload.Plans))
	}
	if payload.Plans[0].Label != "$69.75/mo" || payload.Plans[0].SubLabel != "Billed $837.50 yearly" {
		t.Fatalf("unexpected yearly fractional plan labels: %+v", payload.Plans[0])
	}
	if payload.Plans[1].Label != "$99.50/mo" {
		t.Fatalf("unexpected monthly fractional plan label: %+v", payload.Plans[1])
	}

	// M4: Invalid emails are rejected BEFORE directCheckoutURLWithEmail!
	for _, badEmail := range []string{
		"not-an-email",
		"bad@nodot",
		"bad@.com",
		"bad@example.",
		"foo bar@acme.dev",
		"Attacker <a@b.com>",
	} {
		ctx := WithClientIP(context.Background(), "198.51.100."+badEmail) // unique key per invalid email test
		if _, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{
			Interval: "yearly",
			Email:    badEmail,
		}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for bad email %q, got %v", badEmail, err)
		}
	}

	// M2: Per-IP rate limit blocks after limit reached, isolates different IPs, and resets after window!
	ip1 := WithClientIP(context.Background(), "203.0.113.10:55123")
	ip1DifferentPort := WithClientIP(context.Background(), "203.0.113.10:55999")
	ip2 := WithClientIP(context.Background(), "203.0.113.20:44111")

	if _, err := svc.StartSiteCheckout(ip1, SiteCheckoutRequest{Interval: "yearly", Email: "a@acme.dev"}); err != nil {
		t.Fatalf("1st checkout ip1 failed: %v", err)
	}
	if _, err := svc.StartSiteCheckout(ip1DifferentPort, SiteCheckoutRequest{Interval: "monthly", Email: "b@acme.dev"}); err != nil {
		t.Fatalf("2nd checkout ip1 failed: %v", err)
	}
	if _, err := svc.StartSiteCheckout(ip1, SiteCheckoutRequest{Interval: "yearly"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("3rd checkout ip1 expected ErrRateLimited, got %v", err)
	}

	// Handler maps ErrRateLimited to HTTP 429
	httpReq := httptest.NewRequest(http.MethodPost, "/api/sponsors/checkout", bytes.NewBufferString(`{"interval":"yearly"}`))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.RemoteAddr = "203.0.113.10:60000"
	httpResp := svc.CreateCheckoutHandler()(web.NewRequest(httpReq))
	if httpResp.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests from CreateCheckoutHandler, got %d", httpResp.Status)
	}

	// Different IP is unaffected
	if _, err := svc.StartSiteCheckout(ip2, SiteCheckoutRequest{Interval: "yearly"}); err != nil {
		t.Fatalf("checkout ip2 should succeed, got %v", err)
	}

	// Advancing clock past 1 minute window resets ip1
	setNow(now.Add(61 * time.Second))
	if _, err := svc.StartSiteCheckout(ip1, SiteCheckoutRequest{Interval: "yearly"}); err != nil {
		t.Fatalf("checkout ip1 after window reset failed: %v", err)
	}
}
