package sponsors

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

const (
	MaxURLBytes               = 2048
	MaxRefTagBytes            = 128
	MaxGridSlotsLimit         = 100
	MaxRemoteCacheTTLSecs     = 86_400
	DefaultRemoteCacheTTLSecs = 300
	DefaultRemoteStaleTTLSecs = 3600
	DefaultMaxGridSlots       = 6

	DefaultSiteMonthlyPriceCents       int64 = 9_900
	DefaultSiteYearlyMonthlyPriceCents int64 = 6_900
	DefaultSiteYearlyTotalCents        int64 = 82_800

	DefaultSetupTokenTTL      = 7 * 24 * time.Hour
	DefaultCheckoutRateLimit  = 10
	DefaultCheckoutRateWindow = time.Minute
)

// PolarCheckoutRequest carries the payload needed by an app's Polar client to open a checkout session.
type PolarCheckoutRequest struct {
	ProductID     string
	CustomerEmail string
	SuccessURL    string
	BookingID     string
	Interval      SponsorInterval
	Metadata      map[string]any
}

// PolarCheckoutResult is the checkout session returned by Polar.
type PolarCheckoutResult struct {
	CheckoutID  string
	CheckoutURL string
}

// PolarCheckoutVerification describes the live payment state of a Polar checkout session.
type PolarCheckoutVerification struct {
	Paid            bool
	OrderID         string
	PaidAmountCents int64
}

// Config controls the sponsors service, inventory ceiling, outbound referral tags,
// optional remote JSON feed fetching/caching, and self-serve single-site checkout.
type Config struct {
	// RefTag is optionally appended as ?ref=... on outbound https:// sponsor URLs
	// without clobbering existing query parameters or an existing ref param.
	// Env: SPONSORS_REF_TAG
	RefTag string

	// RemoteFeedURL is an optional HTTPS JSON feed URL (e.g. https://www.kitze.io/api/sponsors).
	// Env: SPONSORS_REMOTE_FEED_URL
	RemoteFeedURL string

	// AllowInsecureRemoteFeed relaxes the strict https:// check on RemoteFeedURL strictly for
	// loopback hosts (localhost, 127.0.0.1, ::1) during local testing. Never enables non-loopback HTTP.
	AllowInsecureRemoteFeed bool

	// RemoteCacheTTLSecs is the fresh cache TTL in seconds for RemoteFeedURL (0 disables caching, max 86400).
	// Env: SPONSORS_REMOTE_CACHE_TTL_SECS (default 300)
	RemoteCacheTTLSecs int64

	// RemoteStaleTTLSecs is how long a stale cached remote feed may still be served as a fallback
	// if an upstream refresh fails after RemoteCacheTTLSecs expires (0 disables stale fallback).
	// Env: SPONSORS_REMOTE_STALE_TTL_SECS (default 3600)
	RemoteStaleTTLSecs int64

	// MaxGridSlots is the maximum number of concurrent grid sponsor slots (0..=100).
	// Env: SPONSORS_MAX_GRID_SLOTS (default 6)
	MaxGridSlots int

	// SiteName is the display name of the host product (e.g. "EveryIcon").
	// Env: SPONSORS_SITE_NAME (fallback: APP_NAME)
	SiteName string

	// SiteDomain is the public domain shown in the self-serve sponsor dialog (e.g. "everyicon.dev").
	// Env: SPONSORS_SITE_DOMAIN (fallback: host of APP_URL)
	SiteDomain string

	// SiteURL is the canonical origin used to build post-checkout setup return URLs (e.g. "https://everyicon.dev").
	// Env: APP_URL
	SiteURL string

	// SetupPath is the frontend path where buyers configure their ad after Polar checkout (default "/sponsors/setup").
	SetupPath string

	// MonthlyPriceCents is the single-site monthly sponsorship price in USD cents (default 9900 = $99/mo).
	// Env: SPONSORS_MONTHLY_CENTS
	MonthlyPriceCents int64

	// YearlyMonthlyPriceCents is the effective per-month price when billed annually (default 6900 = $69/mo).
	// Env: SPONSORS_YEARLY_MONTHLY_CENTS
	YearlyMonthlyPriceCents int64

	// YearlyTotalCents is the total annual checkout amount in USD cents (default 82800 = $828/yr).
	// Env: SPONSORS_YEARLY_TOTAL_CENTS
	YearlyTotalCents int64

	// PolarMonthlyProductID is the Polar product ID for single-site monthly sponsorship.
	// Env: SPONSORS_POLAR_MONTHLY_PRODUCT_ID
	PolarMonthlyProductID string

	// PolarYearlyProductID is the Polar product ID for single-site yearly sponsorship.
	// Env: SPONSORS_POLAR_YEARLY_PRODUCT_ID
	PolarYearlyProductID string

	// PolarMonthlyCheckoutURL is an optional direct Polar Checkout Link (https://buy.polar.sh/polar_cl_...)
	// for monthly sponsorship, used when server-side Polar API sessions are not configured.
	// Env: SPONSORS_POLAR_MONTHLY_CHECKOUT_URL
	PolarMonthlyCheckoutURL string

	// PolarYearlyCheckoutURL is an optional direct Polar Checkout Link (https://buy.polar.sh/polar_cl_...)
	// for yearly sponsorship, used when server-side Polar API sessions are not configured.
	// Env: SPONSORS_POLAR_YEARLY_CHECKOUT_URL
	PolarYearlyCheckoutURL string

	// NetworkCheckoutURL is the URL for sponsoring across all of Kitze's projects (default https://www.kitze.io/sponsors).
	// Env: SPONSORS_NETWORK_CHECKOUT_URL
	NetworkCheckoutURL string

	// SetupSecret signs stateless HMAC setup tokens for post-checkout ad configuration.
	// Required for self-serve checkout and setup endpoints (fails closed when empty).
	// Env: SPONSORS_SETUP_SECRET (fallback: APP_KEY)
	SetupSecret string

	// SetupTokenTTL controls how long signed setup tokens remain valid (default 7 days when <= 0).
	SetupTokenTTL time.Duration

	// CheckoutRateLimit sets the maximum StartSiteCheckout attempts per IP per CheckoutRateWindow
	// (default 10 when <= 0).
	CheckoutRateLimit int

	// CheckoutRateWindow sets the sliding window duration for per-IP checkout rate limiting
	// (default 1 minute when <= 0).
	CheckoutRateWindow time.Duration

	// DisableCheckoutRateLimit disables the built-in per-IP rate limiter on StartSiteCheckout.
	DisableCheckoutRateLimit bool

	// Perks lists the single-site sponsorship perks displayed inside the sponsor checkout dialog.
	Perks []string

	// CreatePolarCheckout creates a Polar checkout session for frictionless single-site checkout.
	CreatePolarCheckout func(ctx context.Context, req PolarCheckoutRequest) (PolarCheckoutResult, error)

	// VerifyPolarCheckout optionally verifies whether a Polar checkout session has already paid
	// when a buyer lands on the setup page before webhook delivery completes.
	VerifyPolarCheckout func(ctx context.Context, checkoutID string) (PolarCheckoutVerification, error)

	// Store overrides the default in-memory concurrency-safe sponsor booking store.
	Store Store

	// HTTPClient overrides the HTTP client used to fetch RemoteFeedURL.
	// If nil, a hardened client with a 10s timeout and redirects disabled is created.
	HTTPClient *http.Client

	// Now overrides the clock used for activation, expiry, daily shuffling, and cache TTLs.
	Now func() time.Time
}

// DefaultConfig returns a Config initialized with the standard defaults.
func DefaultConfig() Config {
	return Config{
		RemoteCacheTTLSecs:      DefaultRemoteCacheTTLSecs,
		RemoteStaleTTLSecs:      DefaultRemoteStaleTTLSecs,
		MaxGridSlots:            DefaultMaxGridSlots,
		SetupPath:               "/sponsors/setup",
		MonthlyPriceCents:       DefaultSiteMonthlyPriceCents,
		YearlyMonthlyPriceCents: DefaultSiteYearlyMonthlyPriceCents,
		YearlyTotalCents:        DefaultSiteYearlyTotalCents,
		NetworkCheckoutURL:      DefaultSponsorCheckoutURL,
	}
}

// NormalizedRefTag returns a trimmed non-empty referral tag, or "" when unset.
func (c Config) NormalizedRefTag() string {
	return strings.TrimSpace(c.RefTag)
}

// ValidatedRemoteFeedURL validates and parses RemoteFeedURL (or returns nil when unset).
func (c Config) ValidatedRemoteFeedURL() (*url.URL, error) {
	raw := strings.TrimSpace(c.RemoteFeedURL)
	if raw == "" {
		return nil, nil
	}
	if c.AllowInsecureRemoteFeed {
		return validateFeedURLAllowLoopbackHTTP(raw)
	}
	return ValidateHTTPSURL(raw)
}

// Validate checks all configuration fields at boot or construction time.
func (c Config) Validate() error {
	if tag := c.NormalizedRefTag(); tag != "" {
		if len(tag) > MaxRefTagBytes || hasControlOrWhitespace(tag) {
			return fmt.Errorf("SPONSORS_REF_TAG must be 1..=%d printable non-whitespace bytes", MaxRefTagBytes)
		}
	}

	if _, err := c.ValidatedRemoteFeedURL(); err != nil {
		return err
	}

	if c.RemoteCacheTTLSecs < 0 || c.RemoteCacheTTLSecs > MaxRemoteCacheTTLSecs {
		return fmt.Errorf("SPONSORS_REMOTE_CACHE_TTL_SECS must be between 0 and %d", MaxRemoteCacheTTLSecs)
	}

	if c.RemoteStaleTTLSecs < 0 || c.RemoteStaleTTLSecs > MaxRemoteCacheTTLSecs {
		return fmt.Errorf("SPONSORS_REMOTE_STALE_TTL_SECS must be between 0 and %d", MaxRemoteCacheTTLSecs)
	}

	if c.MaxGridSlots < 0 || c.MaxGridSlots > MaxGridSlotsLimit {
		return fmt.Errorf("SPONSORS_MAX_GRID_SLOTS must be between 0 and %d", MaxGridSlotsLimit)
	}

	return nil
}

// ValidateHTTPSURL validates an outbound sponsor or feed URL: strictly https://, non-empty host,
// no embedded credentials (user:pass@), no ASCII control characters, and <= 2048 bytes.
func ValidateHTTPSURL(raw string) (*url.URL, error) {
	parsed, err := parseStrictURL(raw, false)
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func validateFeedURLAllowLoopbackHTTP(raw string) (*url.URL, error) {
	return parseStrictURL(raw, true)
}

func parseStrictURL(raw string, allowLoopbackHTTP bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxURLBytes {
		return nil, fmt.Errorf("URL must be 1..=%d bytes", MaxURLBytes)
	}
	if hasASCIIControl(trimmed) {
		return nil, fmt.Errorf("URL must not contain control characters")
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := parsed.Hostname()
	if host == "" {
		return nil, fmt.Errorf("URL must include a valid host")
	}
	if scheme != "https" {
		if !(allowLoopbackHTTP && scheme == "http" && isLoopbackHost(host)) {
			return nil, fmt.Errorf("URL must use the https:// scheme")
		}
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("URL must not contain embedded credentials")
	}
	return parsed, nil
}

func isLoopbackHost(host string) bool {
	lower := strings.ToLower(strings.TrimSpace(host))
	return lower == "localhost" || lower == "127.0.0.1" || lower == "::1"
}

// ValidateLogoURL validates an untrusted sponsor or remote-feed logo URL: strictly https:// ONLY.
// Relative paths are rejected to prevent same-origin cookie-bearing GET CSRF in <img src>.
func ValidateLogoURL(raw string) (string, error) {
	parsed, err := ValidateHTTPSURL(raw)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// ValidateHouseLogoURL validates a logo URL for a trusted server-defined HouseSponsor: either a
// strict https:// URL or a safe root-relative asset path starting with a single '/' (rejecting
// '//', backslashes, whitespace, control chars, '?', '#', '.', '..', and percent-encoded dot/slash).
func ValidateHouseLogoURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "/") {
		return validateRootRelativePath(trimmed, "logo_url", false)
	}
	parsed, err := ValidateHTTPSURL(trimmed)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

// ValidateHouseURL validates a destination link URL for a trusted server-defined HouseSponsor:
// either a strict https:// URL or a safe root-relative internal link such as /advertise.
func ValidateHouseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "/") {
		return validateRootRelativePath(trimmed, "url", true)
	}
	parsed, err := ValidateHTTPSURL(trimmed)
	if err != nil {
		return "", err
	}
	return parsed.String(), nil
}

func validateRootRelativePath(trimmed, field string, allowQueryOrFragment bool) (string, error) {
	if trimmed == "" || len(trimmed) > MaxURLBytes {
		return "", fmt.Errorf("%s must be 1..=%d bytes", field, MaxURLBytes)
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b < 0x20 || b == 0x7f || b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			return "", fmt.Errorf("%s must not contain whitespace or control characters", field)
		}
	}
	if strings.HasPrefix(trimmed, "//") {
		return "", fmt.Errorf("%s must not be protocol-relative ('//...')", field)
	}
	if strings.ContainsRune(trimmed, '\\') {
		return "", fmt.Errorf("%s must not contain backslashes", field)
	}
	if !allowQueryOrFragment && strings.ContainsAny(trimmed, "?#") {
		return "", fmt.Errorf("%s root-relative asset paths must not contain '?' or '#'", field)
	}
	pathPart := trimmed
	if idx := strings.IndexAny(pathPart, "?#"); idx >= 0 {
		pathPart = pathPart[:idx]
	}
	lower := strings.ToLower(pathPart)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return "", fmt.Errorf("%s must not contain percent-encoded dot or slash segments", field)
	}
	for _, seg := range strings.Split(pathPart, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%s must not contain '.' or '..' path traversal segments", field)
		}
	}
	return trimmed, nil
}

func hasASCIIControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}
