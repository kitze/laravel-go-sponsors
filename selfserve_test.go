package sponsors

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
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
	cfg.SiteDomain = "everyicon.dev"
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

	// M5: Fractional dollar prices are formatted accurately instead of integer-truncated,
	// and yearly monthly-equivalent is derived from the authoritative YearlyTotalCents (83750 / 12 = 6979.16 -> $69.79/mo).
	payload := svc.BuildPublicPayload(context.Background(), nil)
	if len(payload.Plans) != 2 {
		t.Fatalf("expected 2 plans, got %d", len(payload.Plans))
	}
	if payload.Plans[0].Label != "$69.79/mo" || payload.Plans[0].SubLabel != "Billed $837.50 yearly" {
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

type faultInjectStore struct {
	*MemoryStore
	findByCheckoutErr   error
	listLiveActiveErr   error
	gridAvailabilityErr error
	attachCheckoutErr   error
	cancelBookingErr    error
	cancelSawCanceled   bool
}

func (f *faultInjectStore) FindByCheckoutID(ctx context.Context, polarCheckoutID string) (*Sponsor, error) {
	if f.findByCheckoutErr != nil {
		return nil, f.findByCheckoutErr
	}
	return f.MemoryStore.FindByCheckoutID(ctx, polarCheckoutID)
}

func (f *faultInjectStore) ListLiveActive(ctx context.Context, now time.Time) ([]Sponsor, error) {
	if f.listLiveActiveErr != nil {
		return nil, f.listLiveActiveErr
	}
	return f.MemoryStore.ListLiveActive(ctx, now)
}

func (f *faultInjectStore) GridAvailability(ctx context.Context, maxGridSlots int, now time.Time) (GridAvailability, error) {
	if f.gridAvailabilityErr != nil {
		return GridAvailability{}, f.gridAvailabilityErr
	}
	return f.MemoryStore.GridAvailability(ctx, maxGridSlots, now)
}

func (f *faultInjectStore) AttachCheckoutID(ctx context.Context, externalID, polarCheckoutID string, now time.Time) error {
	if f.attachCheckoutErr != nil {
		return f.attachCheckoutErr
	}
	return f.MemoryStore.AttachCheckoutID(ctx, externalID, polarCheckoutID, now)
}

func (f *faultInjectStore) CancelBooking(ctx context.Context, externalID string, now time.Time) (Sponsor, error) {
	if ctx.Err() != nil {
		f.cancelSawCanceled = true
	}
	if f.cancelBookingErr != nil {
		return Sponsor{}, f.cancelBookingErr
	}
	return f.MemoryStore.CancelBooking(ctx, externalID, now)
}

// storeWithoutCreativeUpdater intentionally implements Store but NOT CreativeUpdater.
type storeWithoutCreativeUpdater struct {
	inner Store
}

func (w *storeWithoutCreativeUpdater) CreatePending(ctx context.Context, r Sponsor) (Sponsor, error) {
	return w.inner.CreatePending(ctx, r)
}
func (w *storeWithoutCreativeUpdater) AttachCheckoutID(ctx context.Context, ext, cid string, now time.Time) error {
	return w.inner.AttachCheckoutID(ctx, ext, cid, now)
}
func (w *storeWithoutCreativeUpdater) ActivatePaid(ctx context.Context, ext, oid string, paid int64, maxGrid int, now time.Time) (Sponsor, error) {
	return w.inner.ActivatePaid(ctx, ext, oid, paid, maxGrid, now)
}
func (w *storeWithoutCreativeUpdater) ActivateComplimentary(ctx context.Context, ext string, maxGrid int, now time.Time) (Sponsor, error) {
	return w.inner.ActivateComplimentary(ctx, ext, maxGrid, now)
}
func (w *storeWithoutCreativeUpdater) CancelBooking(ctx context.Context, ext string, now time.Time) (Sponsor, error) {
	return w.inner.CancelBooking(ctx, ext, now)
}
func (w *storeWithoutCreativeUpdater) RejectPending(ctx context.Context, ext string, now time.Time) (Sponsor, error) {
	return w.inner.RejectPending(ctx, ext, now)
}
func (w *storeWithoutCreativeUpdater) MarkRefundRequired(ctx context.Context, ext string, now time.Time) (Sponsor, error) {
	return w.inner.MarkRefundRequired(ctx, ext, now)
}
func (w *storeWithoutCreativeUpdater) ExpireEnded(ctx context.Context, now time.Time) (int64, error) {
	return w.inner.ExpireEnded(ctx, now)
}
func (w *storeWithoutCreativeUpdater) PruneStalePending(ctx context.Context, cutoff, now time.Time) (int64, error) {
	return w.inner.PruneStalePending(ctx, cutoff, now)
}
func (w *storeWithoutCreativeUpdater) SpotlightAvailability(ctx context.Context, now time.Time) (SpotlightAvailability, error) {
	return w.inner.SpotlightAvailability(ctx, now)
}
func (w *storeWithoutCreativeUpdater) GridAvailability(ctx context.Context, maxGrid int, now time.Time) (GridAvailability, error) {
	return w.inner.GridAvailability(ctx, maxGrid, now)
}
func (w *storeWithoutCreativeUpdater) ListLiveActive(ctx context.Context, now time.Time) ([]Sponsor, error) {
	return w.inner.ListLiveActive(ctx, now)
}
func (w *storeWithoutCreativeUpdater) FindByExternalID(ctx context.Context, ext string) (*Sponsor, error) {
	return w.inner.FindByExternalID(ctx, ext)
}
func (w *storeWithoutCreativeUpdater) FindByCheckoutID(ctx context.Context, cid string) (*Sponsor, error) {
	return w.inner.FindByCheckoutID(ctx, cid)
}
func (w *storeWithoutCreativeUpdater) FindByOrderID(ctx context.Context, oid string) (*Sponsor, error) {
	return w.inner.FindByOrderID(ctx, oid)
}
func (w *storeWithoutCreativeUpdater) ListForOwner(ctx context.Context, owner string, limit, offset int) ([]Sponsor, error) {
	return w.inner.ListForOwner(ctx, owner, limit, offset)
}

func TestHandlePolarOrderPaidPropagatesCheckoutLookupStorageErrors(t *testing.T) {
	dbErr := storageError(errors.New("db connection refused"))
	store := &faultInjectStore{
		MemoryStore:       NewMemoryStore(),
		findByCheckoutErr: dbErr,
	}
	cfg := DefaultConfig()
	cfg.Store = store
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	sp, matched, err := svc.HandlePolarOrderPaid(context.Background(), "ord_1", "chk_1", 9900, nil)
	if err == nil || !errors.Is(err, ErrStorage) {
		t.Fatalf("expected ErrStorage propagated from FindByCheckoutID, got sp=%v matched=%v err=%v", sp, matched, err)
	}
	if sp != nil || matched {
		t.Fatalf("expected nil sponsor and matched=false on lookup error, got sp=%v matched=%v", sp, matched)
	}
}

func TestGetSetupStateReflectsRefundRequiredAndPropagatesErrors(t *testing.T) {
	var verifyErr error
	var verifyResult PolarCheckoutVerification

	cfg := DefaultConfig()
	cfg.SiteDomain = "everyicon.dev"
	cfg.SetupSecret = "setup-secret"
	cfg.MaxGridSlots = 1
	cfg.PolarMonthlyProductID = "prod_m"
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{CheckoutID: "chk_race", CheckoutURL: "https://buy.polar.sh/chk_race"}, nil
	}
	cfg.VerifyPolarCheckout = func(context.Context, string) (PolarCheckoutVerification, error) {
		return verifyResult, verifyErr
	}

	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// Start checkout while grid has capacity (0/1).
	resp, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{Interval: "monthly"})
	if err != nil {
		t.Fatalf("StartSiteCheckout: %v", err)
	}
	tok := svc.SignSetupToken(resp.BookingID)

	// Fill the sole grid slot before verification completes.
	filler := NewCreateBooking(PlacementGrid, DurationMonth, "Filler", "Takes sole slot", "https://filler.dev")
	filler.ExternalID = "sp_filler"
	if _, err := svc.CreatePendingBooking(ctx, filler); err != nil {
		t.Fatalf("CreatePendingBooking filler: %v", err)
	}
	if _, err := svc.ActivatePaid(ctx, "sp_filler", "ord_filler", 9900); err != nil {
		t.Fatalf("ActivatePaid filler: %v", err)
	}

	// Transient provider error must propagate instead of silently claiming unpaid/pending.
	verifyErr = errors.New("polar API 503")
	if _, err := svc.GetSetupState(ctx, resp.BookingID, tok, "chk_race"); err == nil {
		t.Fatal("expected VerifyPolarCheckout error to propagate from GetSetupState")
	}

	// Underpayment activation error must propagate.
	verifyErr = nil
	verifyResult = PolarCheckoutVerification{Paid: true, OrderID: "ord_under", PaidAmountCents: 100}
	if _, err := svc.GetSetupState(ctx, resp.BookingID, tok, "chk_race"); !errors.Is(err, ErrUnderpayment) {
		t.Fatalf("expected ErrUnderpayment propagated from GetSetupState, got %v", err)
	}

	// Full-grid paid checkout transitions to refund_required and GetSetupState returns actual persisted state!
	verifyResult = PolarCheckoutVerification{Paid: true, OrderID: "ord_refund", PaidAmountCents: DefaultSiteMonthlyPriceCents}
	state, err := svc.GetSetupState(ctx, resp.BookingID, tok, "chk_race")
	if err != nil {
		t.Fatalf("GetSetupState on refund_required: %v", err)
	}
	if state.Status != string(StatusRefundRequired) || !state.Paid {
		t.Fatalf("expected status=refund_required and paid=true, got %+v", state)
	}
}

func TestStartSiteCheckoutCleanupDetachedContextAttachFailureAndInvalidProviderURL(t *testing.T) {
	// 1. Provider fails with already-canceled request context: CancelBooking still succeeds via detached context.
	store := &faultInjectStore{MemoryStore: NewMemoryStore()}
	var createdBookingID string
	cfg := DefaultConfig()
	cfg.Store = store
	cfg.SiteDomain = "everyicon.dev"
	cfg.SetupSecret = "setup-secret"
	cfg.PolarMonthlyProductID = "prod_m"
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		createdBookingID = req.BookingID
		return PolarCheckoutResult{}, context.Canceled
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	// Cancel inside provider callback to simulate client disconnect mid-request.
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		createdBookingID = req.BookingID
		cancel()
		return PolarCheckoutResult{}, context.Canceled
	}
	svc, _ = NewService(cfg)

	if _, err := svc.StartSiteCheckout(canceledCtx, SiteCheckoutRequest{Interval: "monthly"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if store.cancelSawCanceled {
		t.Fatal("CancelBooking cleanup must use detached context, not the canceled request context")
	}
	rec, err := svc.FindByExternalID(context.Background(), createdBookingID)
	if err != nil || rec == nil || rec.Status != string(StatusCanceled) {
		t.Fatalf("expected booking canceled after provider failure, got %+v err=%v", rec, err)
	}

	// 2. Cleanup store failure is joined with provider error instead of silently discarded.
	cleanupErr := storageError(errors.New("cleanup db down"))
	store.cancelBookingErr = cleanupErr
	providerErr := errors.New("polar timeout")
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{}, providerErr
	}
	svc, _ = NewService(cfg)
	_, err = svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"})
	if !errors.Is(err, providerErr) || !errors.Is(err, ErrStorage) {
		t.Fatalf("expected joined provider + cleanup error, got %v", err)
	}
	store.cancelBookingErr = nil

	// 3. Invalid provider CheckoutURL cancels pending booking and returns ErrInvalidConfig.
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		createdBookingID = req.BookingID
		return PolarCheckoutResult{CheckoutID: "chk_bad_url", CheckoutURL: "javascript:alert(1)"}, nil
	}
	svc, _ = NewService(cfg)
	if _, err := svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for invalid checkout URL, got %v", err)
	}
	rec, _ = svc.FindByExternalID(context.Background(), createdBookingID)
	if rec == nil || rec.Status != string(StatusCanceled) {
		t.Fatalf("expected booking canceled on invalid checkout URL, got %+v", rec)
	}

	// 4. AttachCheckoutID failure after valid provider session preserves booking as pending for reconciliation.
	store.attachCheckoutErr = storageError(errors.New("transient attach error"))
	cfg.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
		createdBookingID = req.BookingID
		return PolarCheckoutResult{CheckoutID: "chk_orphaned", CheckoutURL: "https://buy.polar.sh/chk_orphaned"}, nil
	}
	svc, _ = NewService(cfg)
	_, err = svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"})
	if !errors.Is(err, ErrStorage) || !strings.Contains(err.Error(), "chk_orphaned") {
		t.Fatalf("expected wrapped ErrStorage referencing chk_orphaned, got %v", err)
	}
	rec, _ = svc.FindByExternalID(context.Background(), createdBookingID)
	if rec == nil || rec.Status != string(StatusPending) {
		t.Fatalf("booking must remain pending for reconciliation after attach failure, got %+v", rec)
	}
}

func TestBuildPublicPayloadConcurrentHouseFallbacksNoRaceAndImmutable(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SiteName = "EveryIcon"
	cfg.SiteDomain = "everyicon.dev"
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	house := []HouseSponsor{
		NewHouseSponsor("h1", "Alpha", "First house", "https://alpha.dev"),
		NewHouseSponsor("h2", "Beta", "Second house", "https://beta.dev"),
		NewHouseSponsor("h3", "Gamma", "Third house", "https://gamma.dev"),
		NewHouseSponsor("h4", "Delta", "Fourth house", "https://delta.dev"),
	}
	origOrder := []string{"h1", "h2", "h3", "h4"}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				p := svc.BuildPublicPayload(context.Background(), house)
				if len(p.Items) != 4 {
					t.Errorf("expected 4 items, got %d", len(p.Items))
				}
			}
		}()
	}
	wg.Wait()

	for i, wantID := range origOrder {
		if house[i].ID != wantID {
			t.Fatalf("houseFallbacks mutated in place at index %d: got %q, want %q", i, house[i].ID, wantID)
		}
	}
}

func TestUnconfiguredPlaceholderExcludedFromActiveSlotsAndPublicPayloadButCountsOccupancy(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.SiteDomain = "everyicon.dev"
	cfg.SiteURL = "https://everyicon.dev"
	cfg.SetupSecret = "setup-secret"
	cfg.MaxGridSlots = 4
	cfg.PolarMonthlyProductID = "prod_m"
	cfg.Now = func() time.Time { return now }
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{CheckoutID: "chk_ph_1", CheckoutURL: "https://buy.polar.sh/chk_ph_1"}, nil
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// 1. Add a spotlight-only active sponsor: ActiveCount (grid occupancy) must remain 0.
	spot := NewCreateBooking(PlacementSpotlight, DurationWeek, "SpotCo", "Spotlight ad", "https://spot.dev")
	spot.ExternalID = "sp_spot_only"
	if _, err := svc.CreatePendingBooking(ctx, spot); err != nil {
		t.Fatalf("create spot: %v", err)
	}
	if _, err := svc.ActivatePaid(ctx, "sp_spot_only", "ord_spot", 10000); err != nil {
		t.Fatalf("activate spot: %v", err)
	}
	pSpot := svc.BuildPublicPayload(ctx, nil)
	if pSpot.ActiveCount != 0 {
		t.Fatalf("expected grid ActiveCount=0 with spotlight-only booking, got %d", pSpot.ActiveCount)
	}

	// 2. Start & pay for a self-serve grid checkout (unconfigured placeholder).
	checkout, err := svc.StartSiteCheckout(ctx, SiteCheckoutRequest{Interval: "monthly"})
	if err != nil {
		t.Fatalf("StartSiteCheckout: %v", err)
	}
	if _, _, err := svc.HandlePolarOrderPaid(ctx, "ord_ph_1", "chk_ph_1", DefaultSiteMonthlyPriceCents, nil); err != nil {
		t.Fatalf("HandlePolarOrderPaid: %v", err)
	}

	// Neither ActiveSlots nor BuildPublicPayload may expose the unconfigured placeholder.
	slots, err := svc.ActiveSlots(ctx, nil)
	if err != nil {
		t.Fatalf("ActiveSlots: %v", err)
	}
	if len(slots.Grid) != 0 {
		t.Fatalf("ActiveSlots must exclude unconfigured placeholder, got %+v", slots.Grid)
	}
	pUnconf := svc.BuildPublicPayload(ctx, nil)
	for _, it := range pUnconf.Items {
		if it.ID == checkout.BookingID {
			t.Fatalf("BuildPublicPayload must exclude unconfigured placeholder, got %+v", it)
		}
	}
	// Grid occupancy MUST still count the active unconfigured grid booking (1/4), matching GridAvailability.
	avail, err := svc.GridAvailability(ctx)
	if err != nil {
		t.Fatalf("GridAvailability: %v", err)
	}
	if avail.ActiveCount != 1 || pUnconf.ActiveCount != avail.ActiveCount || pUnconf.MaxSlots != avail.MaxSlots {
		t.Fatalf("public payload occupancy (%d/%d) must match GridAvailability (%d/%d)", pUnconf.ActiveCount, pUnconf.MaxSlots, avail.ActiveCount, avail.MaxSlots)
	}

	// 3. Configure creative -> now appears in BOTH ActiveSlots and BuildPublicPayload.
	tok := svc.SignSetupToken(checkout.BookingID)
	if _, err := svc.SaveSetupCreative(ctx, checkout.BookingID, tok, SetupCreativeInput{
		Name:    "ConfiguredCo",
		Tagline: "Real sponsor creative ready",
		URL:     "https://configured.dev",
	}); err != nil {
		t.Fatalf("SaveSetupCreative: %v", err)
	}

	slotsAfter, err := svc.ActiveSlots(ctx, nil)
	if err != nil {
		t.Fatalf("ActiveSlots after setup: %v", err)
	}
	if len(slotsAfter.Grid) != 1 || slotsAfter.Grid[0].Name != "ConfiguredCo" {
		t.Fatalf("expected ConfiguredCo in ActiveSlots, got %+v", slotsAfter.Grid)
	}
	pAfter := svc.BuildPublicPayload(ctx, nil)
	if pAfter.ActiveCount != 1 {
		t.Fatalf("expected ActiveCount=1 after setup, got %d", pAfter.ActiveCount)
	}
	foundLocal := false
	for _, it := range pAfter.Items {
		if it.ID == checkout.BookingID && it.Name == "ConfiguredCo" {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("expected ConfiguredCo in BuildPublicPayload items, got %+v", pAfter.Items)
	}
}

func TestPublicFeedHandlerReturns503NoStoreOnLocalStorageOutage(t *testing.T) {
	store := &faultInjectStore{
		MemoryStore:       NewMemoryStore(),
		listLiveActiveErr: storageError(errors.New("sqlite busy")),
	}
	cfg := DefaultConfig()
	cfg.Store = store
	cfg.SiteDomain = "everyicon.dev"
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	if _, err := svc.BuildPublicPayloadE(context.Background(), nil); !errors.Is(err, ErrStorage) {
		t.Fatalf("expected ErrStorage from BuildPublicPayloadE, got %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/sponsors", nil)
	resp := svc.PublicFeedHandler(nil)(web.NewRequest(req))
	if resp.Status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on local storage failure, got %d", resp.Status)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on outage, got %q", cc)
	}
}

func TestCheckoutReadinessRequiresCreativeUpdaterAndValidSiteConfig(t *testing.T) {
	// 1. Custom store omitting CreativeUpdater disables API self-serve checkout and never calls provider.
	providerCalled := false
	cfg := DefaultConfig()
	cfg.Store = &storeWithoutCreativeUpdater{inner: NewMemoryStore()}
	cfg.SiteDomain = "everyicon.dev"
	cfg.SetupSecret = "setup-secret"
	cfg.PolarMonthlyProductID = "prod_m"
	cfg.PolarYearlyProductID = "prod_y"
	cfg.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		providerCalled = true
		return PolarCheckoutResult{CheckoutID: "chk_1", CheckoutURL: "https://buy.polar.sh/chk_1"}, nil
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	payload := svc.BuildPublicPayload(context.Background(), nil)
	if payload.SiteCheckoutReady {
		t.Fatal("expected SiteCheckoutReady=false when store lacks CreativeUpdater")
	}
	for _, p := range payload.Plans {
		if p.Enabled {
			t.Fatalf("expected plan %s disabled without CreativeUpdater", p.Interval)
		}
	}
	if _, err := svc.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig without CreativeUpdater, got %v", err)
	}
	if providerCalled {
		t.Fatal("CreatePolarCheckout must not be called when store lacks CreativeUpdater")
	}

	// 2. Missing both SiteURL and SiteDomain fails with ErrInvalidConfig instead of falling back to kitze.io/sponsors.
	cfgNoSite := DefaultConfig()
	cfgNoSite.SetupSecret = "setup-secret"
	cfgNoSite.PolarMonthlyProductID = "prod_m"
	cfgNoSite.CreatePolarCheckout = func(context.Context, PolarCheckoutRequest) (PolarCheckoutResult, error) {
		return PolarCheckoutResult{CheckoutID: "chk_nosite", CheckoutURL: "https://buy.polar.sh/chk_nosite"}, nil
	}
	svcNoSite, err := NewService(cfgNoSite)
	if err != nil {
		t.Fatalf("NewService no site: %v", err)
	}
	if svcNoSite.BuildPublicPayload(context.Background(), nil).SiteCheckoutReady {
		t.Fatal("expected SiteCheckoutReady=false when SiteURL and SiteDomain are both empty")
	}
	if _, err := svcNoSite.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig with missing site config, got %v", err)
	}

	// 3. Domain-only config and trailing-slash SiteURL produce clean setup URLs without double slashes.
	for _, tc := range []struct {
		name       string
		siteURL    string
		siteDomain string
		wantPrefix string
	}{
		{name: "domain-only", siteDomain: "everyicon.dev", wantPrefix: "https://everyicon.dev/sponsors/setup?booking="},
		{name: "trailing-slash", siteURL: "https://everyicon.dev/", wantPrefix: "https://everyicon.dev/sponsors/setup?booking="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotSuccessURL string
			c := DefaultConfig()
			c.SiteURL = tc.siteURL
			c.SiteDomain = tc.siteDomain
			c.SetupSecret = "setup-secret"
			c.PolarMonthlyProductID = "prod_m"
			c.CreatePolarCheckout = func(_ context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error) {
				gotSuccessURL = req.SuccessURL
				return PolarCheckoutResult{CheckoutID: "chk_ok", CheckoutURL: "https://buy.polar.sh/chk_ok"}, nil
			}
			s, err := NewService(c)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			resp, err := s.StartSiteCheckout(context.Background(), SiteCheckoutRequest{Interval: "monthly"})
			if err != nil {
				t.Fatalf("StartSiteCheckout: %v", err)
			}
			if !strings.HasPrefix(gotSuccessURL, tc.wantPrefix) {
				t.Fatalf("expected SuccessURL prefix %q, got %q", tc.wantPrefix, gotSuccessURL)
			}
			if !strings.HasPrefix(resp.SetupURL, tc.wantPrefix) {
				t.Fatalf("expected SetupURL prefix %q, got %q", tc.wantPrefix, resp.SetupURL)
			}
		})
	}
}

func TestAnnualPricingConsistencyAndSavingsDerivation(t *testing.T) {
	cases := []struct {
		name             string
		monthlyCents     int64
		yearlyTotalCents int64
		wantMonthlyEquiv int64
		wantYearlyLabel  string
		wantSavingsBadge string
	}{
		{
			name:             "annual-equals-12x-monthly-zero-savings",
			monthlyCents:     9900,
			yearlyTotalCents: 118800,
			wantMonthlyEquiv: 9900,
			wantYearlyLabel:  "$99/mo",
			wantSavingsBadge: "",
		},
		{
			name:             "annual-more-expensive-than-monthly",
			monthlyCents:     9900,
			yearlyTotalCents: 130000,
			wantMonthlyEquiv: 10833,
			wantYearlyLabel:  "$108.33/mo",
			wantSavingsBadge: "",
		},
		{
			name:             "default-30-percent-savings",
			monthlyCents:     9900,
			yearlyTotalCents: 82800,
			wantMonthlyEquiv: 6900,
			wantYearlyLabel:  "$69/mo",
			wantSavingsBadge: "Save 30%",
		},
		{
			name:             "fractional-round-half-up",
			monthlyCents:     10000,
			yearlyTotalCents: 83750,
			wantMonthlyEquiv: 6979,
			wantYearlyLabel:  "$69.79/mo",
			wantSavingsBadge: "Save 30%",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.MonthlyPriceCents = tc.monthlyCents
			cfg.YearlyTotalCents = tc.yearlyTotalCents
			// Intentionally leave YearlyMonthlyPriceCents at default (6900) to verify YearlyTotalCents is authoritative.
			svc, err := NewService(cfg)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}
			payload := svc.BuildPublicPayload(context.Background(), nil)
			yearly := payload.Plans[0]
			if yearly.MonthlyEquivCents != tc.wantMonthlyEquiv || yearly.Label != tc.wantYearlyLabel || yearly.SavingsBadge != tc.wantSavingsBadge {
				t.Fatalf("got yearly plan %+v, want equiv=%d label=%q badge=%q",
					yearly, tc.wantMonthlyEquiv, tc.wantYearlyLabel, tc.wantSavingsBadge)
			}
		})
	}
}

func TestSponsorErrorResponseStatusCodes(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "invalid-config-domain", err: invalidConfigError("missing key"), wantStatus: http.StatusServiceUnavailable},
		{name: "invalid-config-sentinel", err: fmt.Errorf("wrap: %w", ErrInvalidConfig), wantStatus: http.StatusServiceUnavailable},
		{name: "invalid-input", err: invalidInputError("bad field"), wantStatus: http.StatusUnprocessableEntity},
		{name: "underpayment", err: underpaymentError(9900, 1000), wantStatus: http.StatusUnprocessableEntity},
		{name: "not-found", err: notFoundError(), wantStatus: http.StatusNotFound},
		{name: "conflict", err: conflictError("dup"), wantStatus: http.StatusConflict},
		{name: "refund-required", err: refundRequiredError("full"), wantStatus: http.StatusConflict},
		{name: "refund-required-wrapped", err: fmt.Errorf("wrap: %w", ErrRefundRequired), wantStatus: http.StatusConflict},
		{name: "grid-full", err: gridCapacityFullError(), wantStatus: http.StatusConflict},
		{name: "spotlight-lifetime", err: spotlightLifetimeTakenError(), wantStatus: http.StatusConflict},
		{name: "rate-limited", err: rateLimitedError("slow down"), wantStatus: http.StatusTooManyRequests},
		{name: "remote-feed", err: remoteFeedError("upstream 500"), wantStatus: http.StatusBadGateway},
		{name: "remote-feed-wrapped", err: fmt.Errorf("wrap: %w", ErrRemoteFeed), wantStatus: http.StatusBadGateway},
		{name: "storage-domain", err: storageError(errors.New("pg down")), wantStatus: http.StatusInternalServerError},
		{name: "storage-sentinel", err: fmt.Errorf("wrap: %w", ErrStorage), wantStatus: http.StatusInternalServerError},
		{name: "unknown-db-error", err: errors.New("connection reset by peer"), wantStatus: http.StatusInternalServerError},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := sponsorErrorResponse(tc.err)
			if resp.Status != tc.wantStatus {
				t.Fatalf("sponsorErrorResponse(%v) status = %d, want %d", tc.err, resp.Status, tc.wantStatus)
			}
		})
	}
}
