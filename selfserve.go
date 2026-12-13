package sponsors

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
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

const (
	setupTokenVersionV2         = "v2"
	setupTokenVersionV2Checkout = "v2c"
	maxCheckoutRateLimitIPs     = 10_000
)

type clientIPContextKey struct{}

// WithClientIP attaches a client IP address to ctx for per-IP rate limiting in StartSiteCheckout.
func WithClientIP(ctx context.Context, ip string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, clientIPContextKey{}, normalizeClientIP(ip))
}

func normalizeClientIP(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(trimmed); err == nil && host != "" {
		trimmed = host
	}
	trimmed = strings.Trim(trimmed, "[]")
	if parsed := net.ParseIP(trimmed); parsed != nil {
		return parsed.String()
	}
	return trimmed
}

func clientIPFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(clientIPContextKey{}).(string); ok && v != "" {
		return v
	}
	if p, ok := ctx.(interface{ IP() string }); ok {
		if ip := normalizeClientIP(p.IP()); ip != "" {
			return ip
		}
	}
	return ""
}

func canUpdateCreativeStatus(status string) bool {
	return status == string(StatusPending) || status == string(StatusActive)
}

func isPendingSetupPlaceholder(sp Sponsor) bool {
	return sp.Badge != nil && *sp.Badge == PendingSetupBadge
}

func resolveSitePricing(cfg Config) (monthlyCents, yearlyMonthlyCents, yearlyTotalCents, savingsPct int64) {
	monthlyCents = cfg.MonthlyPriceCents
	if monthlyCents <= 0 {
		monthlyCents = DefaultSiteMonthlyPriceCents
	}

	yearlyTotalCents = cfg.YearlyTotalCents
	if yearlyTotalCents <= 0 {
		if cfg.YearlyMonthlyPriceCents > 0 && cfg.YearlyMonthlyPriceCents <= math.MaxInt64/12 {
			yearlyTotalCents = cfg.YearlyMonthlyPriceCents * 12
		} else {
			yearlyTotalCents = DefaultSiteYearlyTotalCents
		}
	}

	yearlyMonthlyCents = yearlyTotalCents / 12
	if yearlyTotalCents%12 >= 6 {
		yearlyMonthlyCents++
	}

	if monthlyCents > 0 && monthlyCents <= math.MaxInt64/12 {
		annualAtMonthly := monthlyCents * 12
		if annualAtMonthly > yearlyTotalCents {
			savingsPct = ((annualAtMonthly - yearlyTotalCents) * 100) / annualAtMonthly
		}
	}
	return monthlyCents, yearlyMonthlyCents, yearlyTotalCents, savingsPct
}

func resolveSelfServeSetupOriginAndPath(cfg Config) (string, string, error) {
	var origin string
	if rawSiteURL := strings.TrimSpace(cfg.SiteURL); rawSiteURL != "" {
		parsed, err := ValidateHTTPSURL(rawSiteURL)
		if err != nil {
			return "", "", invalidConfigError("SiteURL must be a valid https:// origin: " + err.Error())
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", "", invalidConfigError("SiteURL must not contain query parameters or fragments")
		}
		origin = strings.TrimRight(parsed.String(), "/")
	} else if rawDomain := strings.TrimSpace(cfg.SiteDomain); rawDomain != "" {
		parsed, err := ValidateHTTPSURL("https://" + rawDomain)
		if err != nil {
			return "", "", invalidConfigError("SiteDomain must be a valid hostname: " + err.Error())
		}
		if (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", "", invalidConfigError("SiteDomain must be a bare hostname without path, query, or fragment")
		}
		origin = "https://" + parsed.Host
	} else {
		return "", "", invalidConfigError("SiteURL or SiteDomain must be configured for self-serve checkout")
	}

	setupPath := strings.TrimSpace(cfg.SetupPath)
	if setupPath == "" {
		setupPath = "/sponsors/setup"
	}
	if !strings.HasPrefix(setupPath, "/") {
		return "", "", invalidConfigError("SetupPath must start with '/'")
	}
	validSetupPath, err := validateRootRelativePath(setupPath, "SetupPath", false)
	if err != nil {
		return "", "", invalidConfigError(err.Error())
	}
	return origin, validSetupPath, nil
}

func (s *Service) checkSelfServeAPIReady(cfg Config) (string, string, error) {
	if strings.TrimSpace(cfg.SetupSecret) == "" {
		return "", "", invalidConfigError("SetupSecret must be configured for self-serve checkout")
	}
	if _, ok := s.getStore().(CreativeUpdater); !ok {
		return "", "", invalidConfigError("configured sponsor store does not support UpdateCreative")
	}
	return resolveSelfServeSetupOriginAndPath(cfg)
}

func isDirectCheckoutReady(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	_, err := ValidateHTTPSURL(trimmed)
	return err == nil
}

func (s *Service) planReadiness(cfg Config, productID, directURL string) (apiReady, directReady bool) {
	_, _, apiErr := s.checkSelfServeAPIReady(cfg)
	apiReady = cfg.CreatePolarCheckout != nil && strings.TrimSpace(productID) != "" && apiErr == nil
	directReady = isDirectCheckoutReady(directURL)
	return apiReady, directReady
}

func formatUSDCents(cents int64) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	dollars := cents / 100
	rem := cents % 100
	if rem == 0 {
		return fmt.Sprintf("%s$%d", sign, dollars)
	}
	return fmt.Sprintf("%s$%d.%02d", sign, dollars, rem)
}

func (s *Service) setupTokenTTL() time.Duration {
	if ttl := s.Config().SetupTokenTTL; ttl > 0 {
		return ttl
	}
	return DefaultSetupTokenTTL
}

func computeSetupTokenMAC(secret, version, externalID, checkoutID string, exp int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	if version == setupTokenVersionV2Checkout {
		fmt.Fprintf(mac, "sponsor-setup:v2c:%d:%s:%d:%s:%d", len(externalID), externalID, len(checkoutID), checkoutID, exp)
	} else {
		fmt.Fprintf(mac, "sponsor-setup:v2:%d:%s:%d", len(externalID), externalID, exp)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

func parseSetupToken(token string) (version string, exp int64, sig string, ok bool) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return "", 0, "", false
	}
	version = parts[0]
	if version != setupTokenVersionV2 && version != setupTokenVersionV2Checkout {
		return "", 0, "", false
	}
	parsedExp, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || parsedExp <= 0 {
		return "", 0, "", false
	}
	sig = parts[2]
	if len(sig) != 64 {
		return "", 0, "", false
	}
	return version, parsedExp, sig, true
}

// SignSetupToken generates a time-bound, tamper-proof HMAC-SHA256 v2 token (`v2.<unix-exp>.<hmac>`)
// for a booking's setup page. Returns "" (fails closed) when SetupSecret or externalID is empty.
func (s *Service) SignSetupToken(externalID string) string {
	secret := strings.TrimSpace(s.Config().SetupSecret)
	ext := strings.TrimSpace(externalID)
	if secret == "" || ext == "" {
		return ""
	}
	exp := s.now().Add(s.setupTokenTTL()).Unix()
	sig := computeSetupTokenMAC(secret, setupTokenVersionV2, ext, "", exp)
	return fmt.Sprintf("%s.%d.%s", setupTokenVersionV2, exp, sig)
}

// SignSetupTokenForCheckout generates a time-bound and checkout-bound HMAC-SHA256 token
// (`v2c.<unix-exp>.<hmac>`) binding externalID, checkoutID, and expiration.
// Returns "" (fails closed) when SetupSecret, externalID, or checkoutID is empty.
func (s *Service) SignSetupTokenForCheckout(externalID, checkoutID string) string {
	secret := strings.TrimSpace(s.Config().SetupSecret)
	ext := strings.TrimSpace(externalID)
	cid := strings.TrimSpace(checkoutID)
	if secret == "" || ext == "" || cid == "" {
		return ""
	}
	exp := s.now().Add(s.setupTokenTTL()).Unix()
	sig := computeSetupTokenMAC(secret, setupTokenVersionV2Checkout, ext, cid, exp)
	return fmt.Sprintf("%s.%d.%s", setupTokenVersionV2Checkout, exp, sig)
}

// VerifySetupToken performs constant-time HMAC and expiration verification for a v2 setup token.
// Fails closed (returns false) when SetupSecret is empty, the token is expired, or the format is invalid.
func (s *Service) VerifySetupToken(externalID, token string) bool {
	secret := strings.TrimSpace(s.Config().SetupSecret)
	ext := strings.TrimSpace(externalID)
	if secret == "" || ext == "" {
		return false
	}
	version, exp, sig, ok := parseSetupToken(token)
	if !ok || version != setupTokenVersionV2 {
		return false
	}
	if s.now().Unix() > exp {
		return false
	}
	expected := computeSetupTokenMAC(secret, setupTokenVersionV2, ext, "", exp)
	return hmac.Equal([]byte(expected), []byte(sig))
}

// VerifySetupTokenForCheckout performs constant-time HMAC and expiration verification for either
// a checkout-bound (`v2c`) token (strictly requiring matching checkoutID) or a booking-bound (`v2`) token.
// Fails closed when SetupSecret is empty or the token is expired or invalid.
func (s *Service) VerifySetupTokenForCheckout(externalID, checkoutID, token string) bool {
	secret := strings.TrimSpace(s.Config().SetupSecret)
	ext := strings.TrimSpace(externalID)
	if secret == "" || ext == "" {
		return false
	}
	version, exp, sig, ok := parseSetupToken(token)
	if !ok {
		return false
	}
	if s.now().Unix() > exp {
		return false
	}
	if version == setupTokenVersionV2 {
		expected := computeSetupTokenMAC(secret, setupTokenVersionV2, ext, "", exp)
		return hmac.Equal([]byte(expected), []byte(sig))
	}
	cid := strings.TrimSpace(checkoutID)
	if cid == "" {
		return false
	}
	expected := computeSetupTokenMAC(secret, setupTokenVersionV2Checkout, ext, cid, exp)
	return hmac.Equal([]byte(expected), []byte(sig))
}

func (s *Service) verifyBookingSetupToken(ctx context.Context, externalID, token string) (*Sponsor, error) {
	if strings.TrimSpace(s.Config().SetupSecret) == "" {
		return nil, invalidConfigError("SetupSecret must be configured for setup tokens")
	}
	ext := strings.TrimSpace(externalID)
	version, exp, _, ok := parseSetupToken(token)
	if !ok || ext == "" || s.now().Unix() > exp {
		return nil, invalidInputError("invalid or expired setup token")
	}
	if version == setupTokenVersionV2 {
		if !s.VerifySetupToken(ext, token) {
			return nil, invalidInputError("invalid or expired setup token")
		}
		booking, err := s.FindByExternalID(ctx, ext)
		if err != nil {
			return nil, err
		}
		if booking == nil {
			return nil, notFoundError()
		}
		return booking, nil
	}

	booking, err := s.FindByExternalID(ctx, ext)
	if err != nil {
		return nil, err
	}
	if booking == nil || booking.PolarCheckoutID == nil || !s.VerifySetupTokenForCheckout(ext, *booking.PolarCheckoutID, token) {
		return nil, invalidInputError("invalid or expired setup token")
	}
	return booking, nil
}

func (s *Service) allowCheckoutIP(ctx context.Context) error {
	cfg := s.Config()
	if cfg.DisableCheckoutRateLimit {
		return nil
	}
	limit := cfg.CheckoutRateLimit
	if limit <= 0 {
		limit = DefaultCheckoutRateLimit
	}
	window := cfg.CheckoutRateWindow
	if window <= 0 {
		window = DefaultCheckoutRateWindow
	}

	key := clientIPFromContext(ctx)
	if key == "" {
		key = "_default"
	}

	now := s.now()
	cutoff := now.Add(-window)

	s.checkoutRLMu.Lock()
	defer s.checkoutRLMu.Unlock()

	if s.checkoutRL == nil {
		s.checkoutRL = make(map[string][]time.Time)
	}

	entries := s.checkoutRL[key]
	kept := entries[:0]
	for _, ts := range entries {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= limit {
		s.checkoutRL[key] = kept
		return rateLimitedError("too many sponsor checkout attempts; please try again shortly")
	}

	if _, exists := s.checkoutRL[key]; !exists && len(s.checkoutRL) >= maxCheckoutRateLimitIPs {
		var oldestKey string
		var oldestTime time.Time
		for k, times := range s.checkoutRL {
			pruned := times[:0]
			for _, ts := range times {
				if ts.After(cutoff) {
					pruned = append(pruned, ts)
				}
			}
			if len(pruned) == 0 {
				delete(s.checkoutRL, k)
				continue
			}
			s.checkoutRL[k] = pruned
			last := pruned[len(pruned)-1]
			if oldestKey == "" || last.Before(oldestTime) {
				oldestKey = k
				oldestTime = last
			}
		}
		if len(s.checkoutRL) >= maxCheckoutRateLimitIPs && oldestKey != "" {
			delete(s.checkoutRL, oldestKey)
		}
	}

	s.checkoutRL[key] = append(kept, now)
	return nil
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
	booking, err := s.getStore().FindByExternalID(ctx, validExt)
	if err != nil {
		return Sponsor{}, err
	}
	if booking == nil {
		return Sponsor{}, notFoundError()
	}
	if !canUpdateCreativeStatus(booking.Status) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot update creative", booking.ExternalID, booking.Status))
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
// For explicit local-storage error handling (e.g. HTTP handlers), prefer BuildPublicPayloadE.
func (s *Service) BuildPublicPayload(ctx context.Context, houseFallbacks []HouseSponsor) PublicSiteSponsorsPayload {
	payload, _ := s.buildPublicPayload(ctx, houseFallbacks)
	return payload
}

// BuildPublicPayloadE builds the public sponsors payload and returns an error if querying local
// sponsor inventory or grid availability fails, preventing callers from caching empty local feeds.
func (s *Service) BuildPublicPayloadE(ctx context.Context, houseFallbacks []HouseSponsor) (PublicSiteSponsorsPayload, error) {
	payload, err := s.buildPublicPayload(ctx, houseFallbacks)
	if err != nil {
		return PublicSiteSponsorsPayload{}, err
	}
	return payload, nil
}

func (s *Service) buildPublicPayload(ctx context.Context, houseFallbacks []HouseSponsor) (PublicSiteSponsorsPayload, error) {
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

	perks := slices.Clone(cfg.Perks)
	if len(perks) == 0 {
		perks = DefaultSitePerks(siteName)
	}

	monthlyCents, yearlyMonthlyCents, yearlyTotalCents, savingsPct := resolveSitePricing(cfg)

	monthlyAPIReady, monthlyDirectReady := s.planReadiness(cfg, cfg.PolarMonthlyProductID, cfg.PolarMonthlyCheckoutURL)
	yearlyAPIReady, yearlyDirectReady := s.planReadiness(cfg, cfg.PolarYearlyProductID, cfg.PolarYearlyCheckoutURL)
	monthlyReady := monthlyAPIReady || monthlyDirectReady
	yearlyReady := yearlyAPIReady || yearlyDirectReady

	savingsBadge := ""
	if savingsPct > 0 {
		savingsBadge = fmt.Sprintf("Save %d%%", savingsPct)
	}

	plans := []SiteSponsorPlan{
		{
			Interval:          IntervalYearly,
			PriceCents:        yearlyTotalCents,
			MonthlyEquivCents: yearlyMonthlyCents,
			Label:             fmt.Sprintf("%s/mo", formatUSDCents(yearlyMonthlyCents)),
			SubLabel:          fmt.Sprintf("Billed %s yearly", formatUSDCents(yearlyTotalCents)),
			SavingsBadge:      savingsBadge,
			Enabled:           yearlyReady,
		},
		{
			Interval:          IntervalMonthly,
			PriceCents:        monthlyCents,
			MonthlyEquivCents: monthlyCents,
			Label:             fmt.Sprintf("%s/mo", formatUSDCents(monthlyCents)),
			SubLabel:          "Billed monthly · cancel anytime",
			Enabled:           monthlyReady,
		},
	}

	// 1. Collect local configured paid bookings first so direct site sponsors always appear prominently.
	items := make([]SiteSponsorItem, 0, cfg.MaxGridSlots)
	seen := make(map[string]struct{})

	now := s.now()
	day := utcDayFromUnix(now.Unix())
	store := s.getStore()
	liveLocal, liveErr := store.ListLiveActive(ctx, now)
	gridAvail, gridErr := store.GridAvailability(ctx, cfg.MaxGridSlots, now)
	localErr := errors.Join(liveErr, gridErr)

	activeCount := 0
	maxSlots := cfg.MaxGridSlots
	if gridErr == nil {
		activeCount = gridAvail.ActiveCount
		maxSlots = gridAvail.MaxSlots
	}

	if liveErr == nil && len(liveLocal) > 0 {
		configured := make([]Sponsor, 0, len(liveLocal))
		for _, sp := range liveLocal {
			if isPendingSetupPlaceholder(sp) {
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

	paidPool := make([]HouseSponsor, 0, len(remoteItems))
	if remoteErr == nil && len(remoteItems) > 0 {
		for _, item := range remoteItems {
			paidPool = append(paidPool, item.ToHouseSponsor())
		}
	}

	housePool := slices.Clone(houseFallbacks)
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
		ActiveCount:       activeCount,
		MaxSlots:          maxSlots,
	}, localErr
}

func directCheckoutURLWithEmail(rawURL, email string) (string, error) {
	parsed, err := ValidateHTTPSURL(rawURL)
	if err != nil {
		return "", invalidConfigError("invalid Polar checkout link URL")
	}
	if trimmedEmail := strings.TrimSpace(email); trimmedEmail != "" {
		validEmail, err := validateEmail(trimmedEmail)
		if err != nil {
			return "", err
		}
		q := parsed.Query()
		q.Set("customer_email", validEmail)
		parsed.RawQuery = q.Encode()
	}
	return parsed.String(), nil
}

// StartSiteCheckout creates a pending single-site sponsor booking and opens a Polar checkout session
// that redirects straight to the self-serve ad setup page upon completion. When server-side Polar
// API credentials are not yet active, it falls back seamlessly to a configured Polar Checkout Link.
func (s *Service) StartSiteCheckout(ctx context.Context, req SiteCheckoutRequest) (SiteCheckoutResponse, error) {
	if err := s.allowCheckoutIP(ctx); err != nil {
		return SiteCheckoutResponse{}, err
	}

	cfg := s.Config()

	interval, ok := ParseSponsorInterval(req.Interval)
	if !ok {
		return SiteCheckoutResponse{}, invalidInputError("interval must be 'monthly' or 'yearly'")
	}

	validatedEmail := ""
	if trimmedEmail := strings.TrimSpace(req.Email); trimmedEmail != "" {
		validEmail, err := validateEmail(trimmedEmail)
		if err != nil {
			return SiteCheckoutResponse{}, err
		}
		validatedEmail = validEmail
	}

	monthlyCents, _, yearlyTotalCents, _ := resolveSitePricing(cfg)

	var productID string
	var directCheckoutURL string
	var expectedCents int64
	var dur Duration
	if interval == IntervalYearly {
		productID = strings.TrimSpace(cfg.PolarYearlyProductID)
		directCheckoutURL = strings.TrimSpace(cfg.PolarYearlyCheckoutURL)
		expectedCents = yearlyTotalCents
		dur = DurationYear
	} else {
		productID = strings.TrimSpace(cfg.PolarMonthlyProductID)
		directCheckoutURL = strings.TrimSpace(cfg.PolarMonthlyCheckoutURL)
		expectedCents = monthlyCents
		dur = DurationMonth
	}

	siteURL, setupPath, apiReadyErr := s.checkSelfServeAPIReady(cfg)
	if cfg.CreatePolarCheckout == nil || productID == "" || apiReadyErr != nil {
		if directCheckoutURL != "" {
			checkoutURL, err := directCheckoutURLWithEmail(directCheckoutURL, validatedEmail)
			if err != nil {
				return SiteCheckoutResponse{}, err
			}
			return SiteCheckoutResponse{CheckoutURL: checkoutURL}, nil
		}
		if cfg.CreatePolarCheckout == nil || productID == "" {
			return SiteCheckoutResponse{}, invalidConfigError(fmt.Sprintf("Polar checkout is not configured for %s sponsorship", interval))
		}
		return SiteCheckoutResponse{}, apiReadyErr
	}

	bookingInput := NewCreateBooking(
		PlacementGrid,
		dur,
		"New Sponsor",
		"Pending ad configuration",
		siteURL,
	)
	bookingInput.Badge = PendingSetupBadge
	bookingInput.OwnerEmail = validatedEmail
	bookingInput.ExpectedAmountCents = &expectedCents

	booking, err := s.CreatePendingBooking(ctx, bookingInput)
	if err != nil {
		return SiteCheckoutResponse{}, err
	}

	cancelPending := func() error {
		base := ctx
		if base == nil {
			base = context.Background()
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
		defer cancel()
		_, cleanupErr := s.CancelBooking(cleanupCtx, booking.ExternalID)
		return cleanupErr
	}

	token := s.SignSetupToken(booking.ExternalID)
	if token == "" {
		origErr := invalidConfigError("SetupSecret must be configured for self-serve checkout")
		if cleanupErr := cancelPending(); cleanupErr != nil {
			return SiteCheckoutResponse{}, errors.Join(origErr, cleanupErr)
		}
		return SiteCheckoutResponse{}, origErr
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
		CustomerEmail: validatedEmail,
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
		cleanupErr := cancelPending()
		if errors.Is(err, ErrInvalidConfig) && directCheckoutURL != "" {
			checkoutURL, linkErr := directCheckoutURLWithEmail(directCheckoutURL, validatedEmail)
			if linkErr == nil {
				return SiteCheckoutResponse{CheckoutURL: checkoutURL}, nil
			}
		}
		if cleanupErr != nil {
			return SiteCheckoutResponse{}, errors.Join(err, cleanupErr)
		}
		return SiteCheckoutResponse{}, err
	}

	parsedCheckoutURL, urlErr := ValidateHTTPSURL(session.CheckoutURL)
	if urlErr != nil {
		origErr := invalidConfigError("Polar checkout returned an invalid checkout URL: " + urlErr.Error())
		if cleanupErr := cancelPending(); cleanupErr != nil {
			return SiteCheckoutResponse{}, errors.Join(origErr, cleanupErr)
		}
		return SiteCheckoutResponse{}, origErr
	}

	if checkoutID := strings.TrimSpace(session.CheckoutID); checkoutID != "" {
		base := ctx
		if base == nil {
			base = context.Background()
		}
		attachCtx, cancelAttach := context.WithTimeout(context.WithoutCancel(base), 5*time.Second)
		defer cancelAttach()
		if err := s.AttachCheckoutID(attachCtx, booking.ExternalID, checkoutID); err != nil {
			return SiteCheckoutResponse{}, fmt.Errorf("failed to attach Polar checkout %q to booking %q: %w", checkoutID, booking.ExternalID, err)
		}
		if checkoutToken := s.SignSetupTokenForCheckout(booking.ExternalID, checkoutID); checkoutToken != "" {
			setupBase = fmt.Sprintf("%s%s?booking=%s&token=%s",
				siteURL,
				setupPath,
				url.QueryEscape(booking.ExternalID),
				url.QueryEscape(checkoutToken),
			)
		}
	}

	return SiteCheckoutResponse{
		CheckoutURL: parsedCheckoutURL.String(),
		BookingID:   booking.ExternalID,
		SetupURL:    setupBase,
	}, nil
}

// GetSetupState fetches the booking for the post-checkout ad setup page, verifying the HMAC setup token
// and optionally polling Polar checkout verification if payment just completed before webhook delivery.
func (s *Service) GetSetupState(ctx context.Context, externalID, token, checkoutID string) (SetupStateResponse, error) {
	booking, err := s.verifyBookingSetupToken(ctx, externalID, token)
	if err != nil {
		return SetupStateResponse{}, err
	}

	cfg := s.Config()
	if booking.Status == string(StatusPending) && cfg.VerifyPolarCheckout != nil {
		cid := strings.TrimSpace(checkoutID)
		if cid == "{CHECKOUT_ID}" {
			cid = ""
		}
		storedCID := ""
		if booking.PolarCheckoutID != nil {
			storedCID = strings.TrimSpace(*booking.PolarCheckoutID)
		}
		if storedCID != "" {
			if cid == "" {
				cid = storedCID
			} else if cid != storedCID {
				return SetupStateResponse{}, invalidInputError("checkout_id does not match booking")
			}
		}
		if cid != "" {
			ver, err := cfg.VerifyPolarCheckout(ctx, cid)
			if err != nil {
				return SetupStateResponse{}, err
			}
			if ver.Paid && strings.TrimSpace(ver.OrderID) != "" {
				activated, err := s.ActivatePaid(ctx, booking.ExternalID, ver.OrderID, ver.PaidAmountCents)
				if errors.Is(err, ErrRefundRequired) {
					reloaded, reloadErr := s.FindByExternalID(ctx, booking.ExternalID)
					if reloadErr != nil {
						return SetupStateResponse{}, reloadErr
					}
					if reloaded == nil {
						return SetupStateResponse{}, notFoundError()
					}
					booking = reloaded
				} else if err != nil {
					return SetupStateResponse{}, err
				} else {
					booking = &activated
				}
			}
		}
	}

	return s.bookingToSetupState(booking), nil
}

// SaveSetupCreative verifies the setup token and updates the booking's sponsor ad creative.
func (s *Service) SaveSetupCreative(ctx context.Context, externalID, token string, input SetupCreativeInput) (SetupStateResponse, error) {
	booking, err := s.verifyBookingSetupToken(ctx, externalID, token)
	if err != nil {
		return SetupStateResponse{}, err
	}

	updated, err := s.UpdateCreative(ctx, booking.ExternalID, input)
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
		found, err := s.FindByCheckoutID(ctx, strings.TrimSpace(checkoutID))
		if err != nil {
			return nil, false, err
		}
		if found != nil {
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
	configured := !isPendingSetupPlaceholder(*b)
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
		payload, err := s.BuildPublicPayloadE(r, houseFallbacks)
		if err != nil {
			return web.JSON(map[string]any{"message": "Sponsor inventory temporarily unavailable."}).
				WithStatus(http.StatusServiceUnavailable).
				WithHeader("Cache-Control", "no-store")
		}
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
		clientIP := normalizeClientIP(r.IP())
		if clientIP == "" && r.Request != nil {
			clientIP = normalizeClientIP(r.RemoteAddr)
		}
		ctx := WithClientIP(r, clientIP)
		resp, err := s.StartSiteCheckout(ctx, req)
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
	status := http.StatusInternalServerError
	var domainErr *Error

	switch {
	case errors.Is(err, ErrInvalidConfig):
		status = http.StatusServiceUnavailable
	case errors.As(err, &domainErr):
		status = domainErr.StatusCode()
	case errors.Is(err, ErrRateLimited):
		status = http.StatusTooManyRequests
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrUnderpayment):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrConflict),
		errors.Is(err, ErrRefundRequired),
		errors.Is(err, ErrGridCapacityFull),
		errors.Is(err, ErrSpotlightLifetimeTaken):
		status = http.StatusConflict
	case errors.Is(err, ErrRemoteFeed):
		status = http.StatusBadGateway
	case errors.Is(err, ErrStorage):
		status = http.StatusInternalServerError
	}

	return web.JSON(map[string]any{"message": err.Error()}).WithStatus(status)
}
