package sponsors

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.laravel.com/web"
)

// PendingSetupBadge marks frictionless checkout bookings that have not yet submitted their
// ad title/description/URL/logo on the post-checkout setup page so placeholders never leak live.
const PendingSetupBadge = "__pending_setup__"

// SiteSponsorItem is a normalized public sponsor entry exposed by PublicSiteSponsorsPayload.
type SiteSponsorItem struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Tagline string  `json:"tagline"`
	URL     string  `json:"url"`
	LogoURL *string `json:"logoUrl,omitempty"`
	Badge   *string `json:"badge,omitempty"`
	IsHouse bool    `json:"isHouse"`
	IsLocal bool    `json:"isLocal,omitempty"`
}

// SiteSponsorPlan describes a single-site self-serve sponsorship billing tier.
type SiteSponsorPlan struct {
	Interval          SponsorInterval `json:"interval"`
	PriceCents        int64           `json:"priceCents"`
	MonthlyEquivCents int64           `json:"monthlyEquivCents"`
	Label             string          `json:"label"`
	SubLabel          string          `json:"subLabel"`
	SavingsBadge      string          `json:"savingsBadge,omitempty"`
	Enabled           bool            `json:"enabled"`
}

// SiteSponsorInfo describes the host product for the reusable @kitze/sponsors-react modal.
type SiteSponsorInfo struct {
	Name        string   `json:"name"`
	Domain      string   `json:"domain"`
	Perks       []string `json:"perks"`
	SetupPath   string   `json:"setupPath"`
	CheckoutAPI string   `json:"checkoutApi"`
	SetupAPI    string   `json:"setupApi"`
}

// PublicSiteSponsorsPayload is the complete JSON / Inertia contract consumed by @kitze/sponsors-react.
type PublicSiteSponsorsPayload struct {
	Items              []SiteSponsorItem `json:"items"`
	CheckoutURL        string            `json:"checkoutUrl"`
	NetworkCheckoutURL string            `json:"networkCheckoutUrl"`
	Site               SiteSponsorInfo   `json:"site"`
	Plans              []SiteSponsorPlan `json:"plans"`
	SiteCheckoutReady  bool              `json:"siteCheckoutReady"`
	ActiveCount        int               `json:"activeCount"`
	MaxSlots           int               `json:"maxSlots"`
}

// SiteCheckoutRequest starts a frictionless Polar checkout for a single-site sponsorship.
type SiteCheckoutRequest struct {
	Interval string `json:"interval"` // "monthly" | "yearly"
	Email    string `json:"email,omitempty"`
}

// SiteCheckoutResponse returns the Polar checkout redirect URL plus signed post-checkout setup link.
type SiteCheckoutResponse struct {
	CheckoutURL string `json:"checkoutUrl"`
	BookingID   string `json:"bookingId"`
	SetupURL    string `json:"setupUrl"`
}

// SetupStateResponse describes a sponsor booking on the post-checkout ad configuration page.
type SetupStateResponse struct {
	BookingID  string  `json:"bookingId"`
	Status     string  `json:"status"`
	Paid       bool    `json:"paid"`
	Configured bool    `json:"configured"`
	Duration   string  `json:"duration"`
	SiteName   string  `json:"siteName"`
	SiteDomain string  `json:"siteDomain"`
	Name       string  `json:"name"`
	Tagline    string  `json:"tagline"`
	URL        string  `json:"url"`
	LogoURL    *string `json:"logoUrl,omitempty"`
	Badge      *string `json:"badge,omitempty"`
}

// SetupCreativeInput is the JSON body submitted by a sponsor on the post-checkout setup page.
type SetupCreativeInput struct {
	Token   string `json:"token,omitempty"`
	Name    string `json:"name"`
	Tagline string `json:"tagline"`
	URL     string `json:"url"`
	LogoURL string `json:"logoUrl,omitempty"`
	Badge   string `json:"badge,omitempty"`
}

// DefaultSitePerks returns crisp default single-site sponsorship benefits when none are customized.
func DefaultSitePerks(siteName string) []string {
	target := strings.TrimSpace(siteName)
	if target == "" {
		target = "this site"
	}
	return []string{
		"Featured in the Sponsors rail across every page of " + target,
		"Native square tiles woven into search results on desktop & mobile",
		"Self-serve title, tagline, URL & icon setup right after checkout",
		"Instant activation once paid — update your creative or cancel anytime",
	}
}

// SignSetupToken generates a deterministic, tamper-proof HMAC-SHA256 token for a booking's setup page.
func (s *Service) SignSetupToken(externalID string) string {
	secret := strings.TrimSpace(s.Config().SetupSecret)
	if secret == "" {
		secret = "kitze-sponsors-setup-fallback-key"
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("sponsor-setup:v1:" + strings.TrimSpace(externalID)))
	return hex.EncodeToString(mac.Sum(nil))[:32]
}

// VerifySetupToken performs a constant-time HMAC verification for a booking's setup token.
func (s *Service) VerifySetupToken(externalID, token string) bool {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" || strings.TrimSpace(externalID) == "" {
		return false
	}
	expected := s.SignSetupToken(externalID)
	return hmac.Equal([]byte(expected), []byte(trimmed))
}

// UpdateCreative validates and updates a booking's sponsor-facing title, tagline, URL, logo, and badge.
func (s *Service) UpdateCreative(ctx context.Context, externalID string, input SetupCreativeInput) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	name, err := validateText("name", input.Name, MinSponsorNameChars, maxNameChars)
	if err != nil {
		return Sponsor{}, err
	}
	tagline, err := validateText("tagline", input.Tagline, MinSponsorDescriptionChars, maxTaglineChars)
	if err != nil {
		return Sponsor{}, err
	}
	parsedURL, err := ValidateHTTPSURL(input.URL)
	if err != nil {
		return Sponsor{}, invalidInputError(err.Error())
	}

	var logoURL *string
	if trimmed := strings.TrimSpace(input.LogoURL); trimmed != "" {
		validLogo, err := ValidateLogoURL(trimmed)
		if err != nil {
			return Sponsor{}, invalidInputError("logoUrl: " + err.Error())
		}
		logoURL = &validLogo
	}

	var badge *string
	if trimmed := strings.TrimSpace(input.Badge); trimmed != "" && trimmed != PendingSetupBadge {
		validBadge, err := validateText("badge", trimmed, 1, maxBadgeChars)
		if err != nil {
			return Sponsor{}, err
		}
		badge = &validBadge
	}

	updater, ok := s.getStore().(CreativeUpdater)
	if !ok {
		return Sponsor{}, invalidConfigError("configured sponsor store does not support UpdateCreative")
	}
	return updater.UpdateCreative(ctx, validExt, CreativeUpdate{
		Name:    name,
		Tagline: tagline,
		URL:     parsedURL.String(),
		LogoURL: logoURL,
		Badge:   badge,
	}, s.now())
}

// BuildPublicPayload merges local DB-backed paid sponsors (excluding unconfigured placeholders),
// live remote Kitze network sponsors (cached with stale-while-revalidate), and optional house fallbacks,
// alongside single-site self-serve pricing & checkout configuration.
func (s *Service) BuildPublicPayload(ctx context.Context, houseFallbacks []HouseSponsor) PublicSiteSponsorsPayload {
	cfg := s.Config()
	refTag := cfg.NormalizedRefTag()
	if refTag == "" {
		refTag = cfg.SiteDomain
	}

	netBase := strings.TrimSpace(cfg.NetworkCheckoutURL)
	if netBase == "" {
		netBase = DefaultSponsorCheckoutURL
	}
	networkCheckout := WithRefParam(netBase, refTag)

	siteName := strings.TrimSpace(cfg.SiteName)
	if siteName == "" {
		siteName = "this site"
	}
	siteDomain := strings.TrimSpace(cfg.SiteDomain)
	if siteDomain == "" {
		siteDomain = refTag
	}
	setupPath := strings.TrimSpace(cfg.SetupPath)
	if setupPath == "" {
		setupPath = "/sponsors/setup"
	}

	perks := cfg.Perks
	if len(perks) == 0 {
		perks = DefaultSitePerks(siteName)
	}

	monthlyCents := cfg.MonthlyPriceCents
	if monthlyCents <= 0 {
		monthlyCents = DefaultSiteMonthlyPriceCents
	}
	yearlyMonthlyCents := cfg.YearlyMonthlyPriceCents
	if yearlyMonthlyCents <= 0 {
		yearlyMonthlyCents = DefaultSiteYearlyMonthlyPriceCents
	}
	yearlyTotalCents := cfg.YearlyTotalCents
	if yearlyTotalCents <= 0 {
		yearlyTotalCents = DefaultSiteYearlyTotalCents
	}

	monthlyReady := (cfg.CreatePolarCheckout != nil && strings.TrimSpace(cfg.PolarMonthlyProductID) != "") ||
		strings.TrimSpace(cfg.PolarMonthlyCheckoutURL) != ""
	yearlyReady := (cfg.CreatePolarCheckout != nil && strings.TrimSpace(cfg.PolarYearlyProductID) != "") ||
		strings.TrimSpace(cfg.PolarYearlyCheckoutURL) != ""

	savingsPct := int64(0)
	if monthlyCents > yearlyMonthlyCents && monthlyCents > 0 {
		savingsPct = ((monthlyCents - yearlyMonthlyCents) * 100) / monthlyCents
	}
	savingsBadge := ""
	if savingsPct > 0 {
		savingsBadge = fmt.Sprintf("Save %d%%", savingsPct)
	}

	plans := []SiteSponsorPlan{
		{
			Interval:          IntervalYearly,
			PriceCents:        yearlyTotalCents,
			MonthlyEquivCents: yearlyMonthlyCents,
			Label:             fmt.Sprintf("$%d/mo", yearlyMonthlyCents/100),
			SubLabel:          fmt.Sprintf("Billed $%d yearly", yearlyTotalCents/100),
			SavingsBadge:      savingsBadge,
			Enabled:           yearlyReady,
		},
		{
			Interval:          IntervalMonthly,
			PriceCents:        monthlyCents,
			MonthlyEquivCents: monthlyCents,
			Label:             fmt.Sprintf("$%d/mo", monthlyCents/100),
			SubLabel:          "Billed monthly · cancel anytime",
			Enabled:           monthlyReady,
		},
	}

	// 1. Collect local configured paid bookings first so direct site sponsors always appear prominently.
	localConfigured := make(map[string]struct{})
	items := make([]SiteSponsorItem, 0, cfg.MaxGridSlots)
	seen := make(map[string]struct{})

	now := s.now()
	day := utcDayFromUnix(now.Unix())
	liveLocal, err := s.getStore().ListLiveActive(ctx, now)
	if err == nil && len(liveLocal) > 0 {
		configured := make([]Sponsor, 0, len(liveLocal))
		for _, sp := range liveLocal {
			if sp.Badge != nil && *sp.Badge == PendingSetupBadge {
				continue
			}
			configured = append(configured, sp)
		}
		sortDailyWeighted(configured, day, func(sp Sponsor) (string, int) {
			return sp.ExternalID, sp.Weight
		})
		for _, sp := range configured {
			if _, dup := seen[sp.ExternalID]; dup {
				continue
			}
			seen[sp.ExternalID] = struct{}{}
			localConfigured[sp.ExternalID] = struct{}{}
			items = append(items, SiteSponsorItem{
				ID:      sp.ExternalID,
				Name:    sp.Name,
				Tagline: sp.Tagline,
				URL:     WithRefParam(sp.URL, refTag),
				LogoURL: cloneStringPtr(sp.LogoURL),
				Badge:   cloneStringPtr(sp.Badge),
				IsHouse: false,
				IsLocal: true,
			})
		}
	}

	// 2. Fetch remote Kitze network sponsors (bounded 2s timeout, cached in-memory) and weave in
	// Kitze's own products (houseFallbacks) so both paid sponsors and Kitze's product catalog show across apps.
	fetchCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	remoteItems, remoteErr := s.FetchRemoteFeed(fetchCtx)

	remoteIDs := make(map[string]struct{}, len(remoteItems))
	paidPool := make([]HouseSponsor, 0, len(remoteItems))
	if remoteErr == nil && len(remoteItems) > 0 {
		for _, item := range remoteItems {
			h := item.ToHouseSponsor()
			remoteIDs[h.ID] = struct{}{}
			paidPool = append(paidPool, h)
		}
	}

	housePool := houseFallbacks
	if len(housePool) == 0 {
		housePool = KitzeProducts(siteDomain)
	}

	// Deterministic daily rotation on both pools, interleaving Kitze's products subtly into the paid pool
	// while keeping paid sponsors prominent at the top.
	sortDailyWeighted(paidPool, day, func(h HouseSponsor) (string, int) {
		w := h.Weight
		if w <= 0 {
			w = 1
		}
		return h.ID, w
	})
	sortDailyWeighted(housePool, day, func(h HouseSponsor) (string, int) {
		w := h.Weight
		if w <= 0 {
			w = 1
		}
		return h.ID, w
	})

	appendHouse := func(h HouseSponsor, isHouse bool) {
		if _, dup := seen[h.ID]; dup {
			return
		}
		if h.Badge == PendingSetupBadge {
			return
		}
		seen[h.ID] = struct{}{}
		var logoPtr, badgePtr *string
		if strings.TrimSpace(h.LogoURL) != "" {
			l := strings.TrimSpace(h.LogoURL)
			logoPtr = &l
		}
		if strings.TrimSpace(h.Badge) != "" {
			b := strings.TrimSpace(h.Badge)
			badgePtr = &b
		}
		items = append(items, SiteSponsorItem{
			ID:      h.ID,
			Name:    h.Name,
			Tagline: h.Tagline,
			URL:     WithRefParam(h.URL, refTag),
			LogoURL: logoPtr,
			Badge:   badgePtr,
			IsHouse: isHouse,
			IsLocal: false,
		})
	}

	pi, hi := 0, 0
	for pi < len(paidPool) || hi < len(housePool) {
		// Emit 2 paid sponsors then 1 Kitze product for a balanced rhythm across rails & grids.
		for k := 0; k < 2 && pi < len(paidPool); k++ {
			appendHouse(paidPool[pi], false)
			pi++
		}
		if hi < len(housePool) {
			appendHouse(housePool[hi], true)
			hi++
		}
	}

	return PublicSiteSponsorsPayload{
		Items:              items,
		CheckoutURL:        networkCheckout,
		NetworkCheckoutURL: networkCheckout,
		Site: SiteSponsorInfo{
			Name:        siteName,
			Domain:      siteDomain,
			Perks:       perks,
			SetupPath:   setupPath,
			CheckoutAPI: "/api/sponsors/checkout",
			SetupAPI:    "/api/sponsors/setup",
		},
		Plans:             plans,
		SiteCheckoutReady: monthlyReady || yearlyReady,
		ActiveCount:       len(localConfigured),
		MaxSlots:          cfg.MaxGridSlots,
	}
}

func directCheckoutURLWithEmail(rawURL, email string) (string, error) {
	parsed, err := ValidateHTTPSURL(rawURL)
	if err != nil {
		return "", invalidConfigError("invalid Polar checkout link URL")
	}
	if trimmedEmail := strings.TrimSpace(email); trimmedEmail != "" {
		q := parsed.Query()
		q.Set("customer_email", trimmedEmail)
		parsed.RawQuery = q.Encode()
	}
	return parsed.String(), nil
}

// StartSiteCheckout creates a pending single-site sponsor booking and opens a Polar checkout session
// that redirects straight to the self-serve ad setup page upon completion. When server-side Polar
// API credentials are not yet active, it falls back seamlessly to a configured Polar Checkout Link.
func (s *Service) StartSiteCheckout(ctx context.Context, req SiteCheckoutRequest) (SiteCheckoutResponse, error) {
	cfg := s.Config()

	interval, ok := ParseSponsorInterval(req.Interval)
	if !ok {
		return SiteCheckoutResponse{}, invalidInputError("interval must be 'monthly' or 'yearly'")
	}

	var productID string
	var directCheckoutURL string
	var expectedCents int64
	var dur Duration
	if interval == IntervalYearly {
		productID = strings.TrimSpace(cfg.PolarYearlyProductID)
		directCheckoutURL = strings.TrimSpace(cfg.PolarYearlyCheckoutURL)
		expectedCents = cfg.YearlyTotalCents
		if expectedCents <= 0 {
			expectedCents = DefaultSiteYearlyTotalCents
		}
		dur = DurationYear
	} else {
		productID = strings.TrimSpace(cfg.PolarMonthlyProductID)
		directCheckoutURL = strings.TrimSpace(cfg.PolarMonthlyCheckoutURL)
		expectedCents = cfg.MonthlyPriceCents
		if expectedCents <= 0 {
			expectedCents = DefaultSiteMonthlyPriceCents
		}
		dur = DurationMonth
	}

	if cfg.CreatePolarCheckout == nil || productID == "" {
		if directCheckoutURL != "" {
			checkoutURL, err := directCheckoutURLWithEmail(directCheckoutURL, req.Email)
			if err != nil {
				return SiteCheckoutResponse{}, err
			}
			return SiteCheckoutResponse{CheckoutURL: checkoutURL}, nil
		}
		return SiteCheckoutResponse{}, invalidConfigError(fmt.Sprintf("Polar checkout is not configured for %s sponsorship", interval))
	}

	siteURL := strings.TrimRight(strings.TrimSpace(cfg.SiteURL), "/")
	if siteURL == "" {
		if cfg.SiteDomain != "" {
			siteURL = "https://" + cfg.SiteDomain
		} else {
			siteURL = DefaultSponsorCheckoutURL
		}
	}
	placeholderURL := siteURL
	if _, err := ValidateHTTPSURL(placeholderURL); err != nil {
		placeholderURL = DefaultSponsorCheckoutURL
	}

	bookingInput := NewCreateBooking(
		PlacementGrid,
		dur,
		"New Sponsor",
		"Pending ad configuration",
		placeholderURL,
	)
	bookingInput.Badge = PendingSetupBadge
	bookingInput.OwnerEmail = strings.TrimSpace(req.Email)
	bookingInput.ExpectedAmountCents = &expectedCents

	booking, err := s.CreatePendingBooking(ctx, bookingInput)
	if err != nil {
		return SiteCheckoutResponse{}, err
	}

	token := s.SignSetupToken(booking.ExternalID)
	setupPath := strings.TrimSpace(cfg.SetupPath)
	if setupPath == "" {
		setupPath = "/sponsors/setup"
	}
	setupBase := fmt.Sprintf("%s%s?booking=%s&token=%s",
		siteURL,
		setupPath,
		url.QueryEscape(booking.ExternalID),
		url.QueryEscape(token),
	)
	successURL := setupBase + "&checkout_id={CHECKOUT_ID}"

	session, err := cfg.CreatePolarCheckout(ctx, PolarCheckoutRequest{
		ProductID:     productID,
		CustomerEmail: strings.TrimSpace(req.Email),
		SuccessURL:    successURL,
		BookingID:     booking.ExternalID,
		Interval:      interval,
		Metadata: map[string]any{
			"kind":               "site_sponsorship",
			"sponsor_booking_id": booking.ExternalID,
			"site":               cfg.SiteDomain,
			"interval":           string(interval),
		},
	})
	if err != nil {
		_, _ = s.CancelBooking(ctx, booking.ExternalID)
		if errors.Is(err, ErrInvalidConfig) && directCheckoutURL != "" {
			checkoutURL, linkErr := directCheckoutURLWithEmail(directCheckoutURL, req.Email)
			if linkErr == nil {
				return SiteCheckoutResponse{CheckoutURL: checkoutURL}, nil
			}
		}
		return SiteCheckoutResponse{}, err
	}

	if strings.TrimSpace(session.CheckoutID) != "" {
		if err := s.AttachCheckoutID(ctx, booking.ExternalID, session.CheckoutID); err != nil {
			return SiteCheckoutResponse{}, err
		}
	}

	return SiteCheckoutResponse{
		CheckoutURL: session.CheckoutURL,
		BookingID:   booking.ExternalID,
		SetupURL:    setupBase,
	}, nil
}

// GetSetupState fetches the booking for the post-checkout ad setup page, verifying the HMAC setup token
// and optionally polling Polar checkout verification if payment just completed before webhook delivery.
func (s *Service) GetSetupState(ctx context.Context, externalID, token, checkoutID string) (SetupStateResponse, error) {
	if !s.VerifySetupToken(externalID, token) {
		return SetupStateResponse{}, invalidInputError("invalid or expired setup token")
	}

	booking, err := s.FindByExternalID(ctx, externalID)
	if err != nil {
		return SetupStateResponse{}, err
	}
	if booking == nil {
		return SetupStateResponse{}, notFoundError()
	}

	cfg := s.Config()
	if booking.Status == string(StatusPending) && cfg.VerifyPolarCheckout != nil {
		cid := strings.TrimSpace(checkoutID)
		if cid == "" && booking.PolarCheckoutID != nil {
			cid = strings.TrimSpace(*booking.PolarCheckoutID)
		}
		if cid != "" && cid != "{CHECKOUT_ID}" {
			if ver, err := cfg.VerifyPolarCheckout(ctx, cid); err == nil && ver.Paid && ver.OrderID != "" {
				if activated, err := s.ActivatePaid(ctx, booking.ExternalID, ver.OrderID, ver.PaidAmountCents); err == nil {
					booking = &activated
				}
			}
		}
	}

	return s.bookingToSetupState(booking), nil
}

// SaveSetupCreative verifies the setup token and updates the booking's sponsor ad creative.
func (s *Service) SaveSetupCreative(ctx context.Context, externalID, token string, input SetupCreativeInput) (SetupStateResponse, error) {
	if !s.VerifySetupToken(externalID, token) {
		return SetupStateResponse{}, invalidInputError("invalid or expired setup token")
	}

	updated, err := s.UpdateCreative(ctx, externalID, input)
	if err != nil {
		return SetupStateResponse{}, err
	}
	return s.bookingToSetupState(&updated), nil
}

// HandlePolarOrderPaid activates a pending single-site sponsor booking when Polar delivers order.paid.
// Returns (sponsor, true, nil) when the order matched a sponsor booking, or (nil, false, nil) otherwise.
func (s *Service) HandlePolarOrderPaid(
	ctx context.Context,
	orderID, checkoutID string,
	paidAmountCents int64,
	metadata map[string]any,
) (*Sponsor, bool, error) {
	bookingID := ""
	if metadata != nil {
		if v, ok := metadata["sponsor_booking_id"].(string); ok {
			bookingID = strings.TrimSpace(v)
		}
	}

	if bookingID == "" && strings.TrimSpace(checkoutID) != "" {
		if found, err := s.FindByCheckoutID(ctx, strings.TrimSpace(checkoutID)); err == nil && found != nil {
			bookingID = found.ExternalID
		}
	}
	if bookingID == "" {
		return nil, false, nil
	}

	activated, err := s.ActivatePaid(ctx, bookingID, orderID, paidAmountCents)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, nil
		}
		return nil, true, err
	}
	return &activated, true, nil
}

func (s *Service) bookingToSetupState(b *Sponsor) SetupStateResponse {
	cfg := s.Config()
	configured := b.Badge == nil || *b.Badge != PendingSetupBadge
	name := b.Name
	tagline := b.Tagline
	targetURL := b.URL
	var badge *string
	if !configured {
		name = ""
		tagline = ""
		targetURL = ""
	} else {
		badge = cloneStringPtr(b.Badge)
	}
	return SetupStateResponse{
		BookingID:  b.ExternalID,
		Status:     b.Status,
		Paid:       b.Status == string(StatusActive) || b.PolarOrderID != nil,
		Configured: configured,
		Duration:   b.Duration,
		SiteName:   cfg.SiteName,
		SiteDomain: cfg.SiteDomain,
		Name:       name,
		Tagline:    tagline,
		URL:        targetURL,
		LogoURL:    cloneStringPtr(b.LogoURL),
		Badge:      badge,
	}
}

// PublicFeedHandler returns a reusable Laravel for Go web handler for GET /api/sponsors.
func (s *Service) PublicFeedHandler(houseFallbacks []HouseSponsor) web.Handler {
	return func(r *web.Request) *web.Response {
		payload := s.BuildPublicPayload(r, houseFallbacks)
		return web.JSON(payload).WithHeader("Cache-Control", "public, max-age=60")
	}
}

// CreateCheckoutHandler returns a reusable Laravel for Go web handler for POST /api/sponsors/checkout.
func (s *Service) CreateCheckoutHandler() web.Handler {
	return func(r *web.Request) *web.Response {
		var req SiteCheckoutRequest
		if err := r.BindInto(&req); err != nil {
			return web.Abortf(http.StatusUnprocessableEntity, "Invalid checkout request.")
		}
		resp, err := s.StartSiteCheckout(r, req)
		if err != nil {
			return sponsorErrorResponse(err)
		}
		return web.JSON(resp).WithHeader("Cache-Control", "no-store")
	}
}

// GetSetupHandler returns a reusable Laravel for Go web handler for GET /api/sponsors/setup/{booking}.
func (s *Service) GetSetupHandler() web.Handler {
	return func(r *web.Request) *web.Response {
		bookingID := strings.TrimSpace(r.PathValue("booking"))
		token := strings.TrimSpace(r.URL.Query().Get("token"))
		checkoutID := strings.TrimSpace(r.URL.Query().Get("checkout_id"))

		state, err := s.GetSetupState(r, bookingID, token, checkoutID)
		if err != nil {
			return sponsorErrorResponse(err)
		}
		return web.JSON(state).WithHeader("Cache-Control", "no-store")
	}
}

// SaveSetupHandler returns a reusable Laravel for Go web handler for POST /api/sponsors/setup/{booking}.
func (s *Service) SaveSetupHandler() web.Handler {
	return func(r *web.Request) *web.Response {
		bookingID := strings.TrimSpace(r.PathValue("booking"))
		var input SetupCreativeInput
		if err := r.BindInto(&input); err != nil {
			return web.Abortf(http.StatusUnprocessableEntity, "Invalid sponsor creative payload.")
		}
		token := strings.TrimSpace(input.Token)
		if token == "" {
			token = strings.TrimSpace(r.URL.Query().Get("token"))
		}
		state, err := s.SaveSetupCreative(r, bookingID, token, input)
		if err != nil {
			return sponsorErrorResponse(err)
		}
		return web.JSON(state).WithHeader("Cache-Control", "no-store")
	}
}

func sponsorErrorResponse(err error) *web.Response {
	status := http.StatusUnprocessableEntity
	switch {
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrGridCapacityFull), errors.Is(err, ErrSpotlightLifetimeTaken), errors.Is(err, ErrConflict):
		status = http.StatusConflict
	case errors.Is(err, ErrInvalidConfig):
		status = http.StatusServiceUnavailable
	}
	return web.JSON(map[string]any{"message": err.Error()}).WithStatus(status)
}
