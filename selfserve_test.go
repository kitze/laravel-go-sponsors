package sponsors

import (
	"context"
	"strings"
	"testing"
	"time"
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
