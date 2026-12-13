// Package sponsors implements sponsorship slot inventory (one-of-one FIFO spotlight queue,
// lifetime spotlight lock, fixed-capacity grid slots), deterministic daily weighted shuffling,
// house ad fallbacks, hardened remote JSON feed fetching with TTL and stale-while-revalidate
// fallback, and master sponsor hub helpers as a reusable Laravel for Go package.
package sponsors

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	laravel "go.laravel.com"
)

const (
	maxNameChars       = 120
	maxTaglineChars    = 255
	maxBadgeChars      = 64
	maxExternalIDBytes = 64
	maxIDBytes         = 128
	maxEmailBytes      = 255
	maxRemoteFeedBytes = 512 * 1024
	maxRemoteFeedItems = 100
	defaultOwnerLimit  = 100
	maxOwnerLimit      = 200
	defaultFeedTimeout = 10 * time.Second
)

type cachedFeedEntry struct {
	items      []RemoteSponsor
	fetchedAt  time.Time
	freshUntil time.Time
	staleUntil time.Time
}

type feedFlight struct {
	done  chan struct{}
	items []RemoteSponsor
	err   error
}

// Service manages sponsor inventory, bookings, deterministic daily rotation, and remote feeds.
// Service also implements laravel.Package via New(...) and Register(*laravel.Registrar).
type Service struct {
	configure []func(*Config)

	mu         sync.RWMutex
	cfg        Config
	store      Store
	httpClient *http.Client
	nowFn      func() time.Time

	feedMu      sync.Mutex
	feedCache   map[string]*cachedFeedEntry
	feedFlights map[string]*feedFlight

	checkoutRLMu sync.Mutex
	checkoutRL   map[string][]time.Time
}

// New creates a sponsors laravel.Package for registration in laravel.Options.Packages.
// Configuration is loaded from SPONSORS_* environment variables and customized by configure callbacks.
func New(configure ...func(*Config)) *Service {
	return &Service{
		configure:   configure,
		feedCache:   make(map[string]*cachedFeedEntry),
		feedFlights: make(map[string]*feedFlight),
	}
}

// NewService validates cfg and constructs a ready-to-use standalone *Service.
func NewService(cfg Config) (*Service, error) {
	s := &Service{
		feedCache:   make(map[string]*cachedFeedEntry),
		feedFlights: make(map[string]*feedFlight),
	}
	if err := s.init(cfg); err != nil {
		return nil, err
	}
	return s, nil
}

// Register implements laravel.Package, loading SPONSORS_* environment variables,
// validating configuration, and binding *Service into the Laravel application container.
func (s *Service) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.RefTag = env.String("SPONSORS_REF_TAG", "")
	cfg.RemoteFeedURL = env.String("SPONSORS_REMOTE_FEED_URL", "")
	cfg.RemoteCacheTTLSecs = int64(env.Int("SPONSORS_REMOTE_CACHE_TTL_SECS", DefaultRemoteCacheTTLSecs))
	cfg.RemoteStaleTTLSecs = int64(env.Int("SPONSORS_REMOTE_STALE_TTL_SECS", DefaultRemoteStaleTTLSecs))
	cfg.MaxGridSlots = env.Int("SPONSORS_MAX_GRID_SLOTS", DefaultMaxGridSlots)
	cfg.SiteName = env.String("SPONSORS_SITE_NAME", env.String("APP_NAME", ""))
	cfg.SiteURL = strings.TrimRight(strings.TrimSpace(env.String("APP_URL", "")), "/")
	cfg.SiteDomain = env.String("SPONSORS_SITE_DOMAIN", "")
	if cfg.SiteDomain == "" && cfg.SiteURL != "" {
		if parsed, err := url.Parse(cfg.SiteURL); err == nil {
			cfg.SiteDomain = strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
		}
	}
	if v := int64(env.Int("SPONSORS_MONTHLY_CENTS", int(DefaultSiteMonthlyPriceCents))); v > 0 {
		cfg.MonthlyPriceCents = v
	}
	if v := int64(env.Int("SPONSORS_YEARLY_MONTHLY_CENTS", int(DefaultSiteYearlyMonthlyPriceCents))); v > 0 {
		cfg.YearlyMonthlyPriceCents = v
	}
	if v := int64(env.Int("SPONSORS_YEARLY_TOTAL_CENTS", int(DefaultSiteYearlyTotalCents))); v > 0 {
		cfg.YearlyTotalCents = v
	}
	cfg.PolarMonthlyProductID = strings.TrimSpace(env.String("SPONSORS_POLAR_MONTHLY_PRODUCT_ID", ""))
	cfg.PolarYearlyProductID = strings.TrimSpace(env.String("SPONSORS_POLAR_YEARLY_PRODUCT_ID", ""))
	cfg.PolarMonthlyCheckoutURL = strings.TrimSpace(env.String("SPONSORS_POLAR_MONTHLY_CHECKOUT_URL", ""))
	cfg.PolarYearlyCheckoutURL = strings.TrimSpace(env.String("SPONSORS_POLAR_YEARLY_CHECKOUT_URL", ""))
	if netURL := strings.TrimSpace(env.String("SPONSORS_NETWORK_CHECKOUT_URL", "")); netURL != "" {
		cfg.NetworkCheckoutURL = netURL
	}
	cfg.SetupSecret = strings.TrimSpace(env.String("SPONSORS_SETUP_SECRET", env.String("APP_KEY", "")))

	for _, fn := range s.configure {
		if fn != nil {
			fn(&cfg)
		}
	}

	if err := s.init(cfg); err != nil {
		return err
	}
	app.Services(s)
	return nil
}

// From retrieves the registered sponsors *Service from ctx's Laravel application container.
func From(ctx context.Context) *Service {
	return laravel.ServicesOf[*Service](ctx)
}

func (s *Service) init(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return invalidConfigError(err.Error())
	}

	store := cfg.Store
	if store == nil {
		store = NewMemoryStore()
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var clientCopy http.Client
	if cfg.HTTPClient != nil {
		clientCopy = *cfg.HTTPClient
	}
	if clientCopy.Timeout <= 0 {
		clientCopy.Timeout = defaultFeedTimeout
	}
	// Always disable redirects on remote feed fetches to prevent SSRF redirect pivots.
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	s.mu.Lock()
	s.cfg = cfg
	s.store = store
	s.httpClient = &clientCopy
	s.nowFn = nowFn
	s.mu.Unlock()
	return nil
}

// Config returns a copy of the active Config.
func (s *Service) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

func (s *Service) now() time.Time {
	s.mu.RLock()
	fn := s.nowFn
	s.mu.RUnlock()
	if fn == nil {
		return time.Now().UTC()
	}
	return fn().UTC()
}

func (s *Service) getStore() Store {
	s.mu.RLock()
	st := s.store
	s.mu.RUnlock()
	return st
}

// CreatePendingBooking validates input and current inventory availability, then creates a pending booking.
func (s *Service) CreatePendingBooking(ctx context.Context, input CreateBooking) (Sponsor, error) {
	var externalID string
	if strings.TrimSpace(input.ExternalID) != "" {
		validID, err := validateExternalID(input.ExternalID)
		if err != nil {
			return Sponsor{}, err
		}
		externalID = validID
	} else {
		externalID = "sp_" + randomHex(12)
	}

	placement, ok := ParsePlacement(string(input.Placement))
	if !ok {
		return Sponsor{}, invalidInputError(fmt.Sprintf("unsupported placement %q", input.Placement))
	}

	name, err := validateText("name", input.Name, 1, maxNameChars)
	if err != nil {
		return Sponsor{}, err
	}
	tagline, err := validateText("tagline", input.Tagline, 1, maxTaglineChars)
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
			return Sponsor{}, invalidInputError(err.Error())
		}
		logoURL = &validLogo
	}

	var badge *string
	if trimmed := strings.TrimSpace(input.Badge); trimmed != "" {
		validBadge, err := validateText("badge", trimmed, 1, maxBadgeChars)
		if err != nil {
			return Sponsor{}, err
		}
		badge = &validBadge
	}

	var ownerEmail *string
	if trimmed := strings.TrimSpace(input.OwnerEmail); trimmed != "" {
		validEmail, err := validateEmail(trimmed)
		if err != nil {
			return Sponsor{}, err
		}
		ownerEmail = &validEmail
	}

	var ownerUserID *string
	if input.OwnerUserID != "" {
		validOwner, err := validateIdentifier("owner_user_id", input.OwnerUserID, maxIDBytes)
		if err != nil {
			return Sponsor{}, err
		}
		ownerUserID = &validOwner
	}

	if input.ExpectedAmountCents != nil && *input.ExpectedAmountCents < 0 {
		return Sponsor{}, invalidInputError("expected_amount_cents must be non-negative")
	}

	weight := input.Weight
	if weight == 0 {
		weight = 1
	}
	if weight < MinWeight || weight > MaxWeight {
		return Sponsor{}, invalidInputError(fmt.Sprintf("weight must be between %d and %d", MinWeight, MaxWeight))
	}

	durDays, err := input.Duration.Days()
	if err != nil {
		return Sponsor{}, invalidInputError(err.Error())
	}

	// Fail fast before checkout if inventory is permanently closed or currently full.
	switch placement {
	case PlacementSpotlight:
		avail, err := s.SpotlightAvailability(ctx)
		if err != nil {
			return Sponsor{}, err
		}
		if avail.LifetimeTaken {
			return Sponsor{}, spotlightLifetimeTakenError()
		}
	case PlacementGrid:
		avail, err := s.GridAvailability(ctx)
		if err != nil {
			return Sponsor{}, err
		}
		if avail.IsFull {
			return Sponsor{}, gridCapacityFullError()
		}
	}

	now := s.now()
	rec := Sponsor{
		ExternalID:          externalID,
		Placement:           string(placement),
		Duration:            input.Duration.String(),
		DurationDays:        durDays,
		Status:              string(StatusPending),
		Name:                name,
		Tagline:             tagline,
		URL:                 parsedURL.String(),
		LogoURL:             logoURL,
		Badge:               badge,
		OwnerEmail:          ownerEmail,
		OwnerUserID:         ownerUserID,
		ExpectedAmountCents: cloneInt64Ptr(input.ExpectedAmountCents),
		Weight:              weight,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	return s.getStore().CreatePending(ctx, rec)
}

// AttachCheckoutID associates a Polar checkout session ID with a pending booking.
// Idempotent when called repeatedly with the same ID while pending; rejects conflicts.
func (s *Service) AttachCheckoutID(ctx context.Context, externalID, polarCheckoutID string) error {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return err
	}
	validCheckout, err := validateIdentifier("polar_checkout_id", polarCheckoutID, maxIDBytes)
	if err != nil {
		return err
	}
	return s.getStore().AttachCheckoutID(ctx, validExt, validCheckout, s.now())
}

// ActivatePaid atomically activates a paid booking after payment verification.
//
// Enforces order-bound idempotency (external_id + polar_order_id + paid_amount_cents),
// underpayment rejection, atomic FIFO spotlight queuing, lifetime spotlight lock, and
// grid capacity checks. If post-payment activation hits a lifetime lock or full grid,
// transitions the booking to refund_required and returns ErrRefundRequired.
func (s *Service) ActivatePaid(ctx context.Context, externalID, polarOrderID string, paidAmountCents int64) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	validOrder, err := validateIdentifier("polar_order_id", polarOrderID, maxIDBytes)
	if err != nil {
		return Sponsor{}, err
	}
	if paidAmountCents < 0 {
		return Sponsor{}, invalidInputError("paid_amount_cents must be non-negative")
	}
	return s.getStore().ActivatePaid(ctx, validExt, validOrder, paidAmountCents, s.Config().MaxGridSlots, s.now())
}

// ActivateComplimentary atomically activates an unpaid/admin-granted booking without a Polar order.
// Enforces the exact same FIFO spotlight, lifetime lock, and grid capacity invariants as ActivatePaid,
// returning ErrSpotlightLifetimeTaken or ErrGridCapacityFull without marking refund_required.
func (s *Service) ActivateComplimentary(ctx context.Context, externalID string) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	return s.getStore().ActivateComplimentary(ctx, validExt, s.Config().MaxGridSlots, s.now())
}

// CancelBooking cancels a pending or active booking.
func (s *Service) CancelBooking(ctx context.Context, externalID string) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	return s.getStore().CancelBooking(ctx, validExt, s.now())
}

// RejectPending rejects a pending booking during moderation.
func (s *Service) RejectPending(ctx context.Context, externalID string) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	return s.getStore().RejectPending(ctx, validExt, s.now())
}

// MarkRefundRequired marks a pending or active booking as refund_required (idempotent if already marked).
func (s *Service) MarkRefundRequired(ctx context.Context, externalID string) (Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return Sponsor{}, err
	}
	return s.getStore().MarkRefundRequired(ctx, validExt, s.now())
}

// ExpireEnded retires active non-lifetime bookings whose ends_at <= now.
func (s *Service) ExpireEnded(ctx context.Context) (int64, error) {
	return s.getStore().ExpireEnded(ctx, s.now())
}

// PruneStalePending expires abandoned pending bookings created at or before now - olderThanSecs.
func (s *Service) PruneStalePending(ctx context.Context, olderThanSecs int64) (int64, error) {
	if olderThanSecs <= 0 || olderThanSecs > math.MaxInt64/int64(time.Second) {
		return 0, invalidInputError("older_than_secs must be positive and within supported duration range")
	}
	now := s.now()
	cutoff := now.Add(-time.Duration(olderThanSecs) * time.Second)
	return s.getStore().PruneStalePending(ctx, cutoff, now)
}

// SpotlightAvailability inspects the current FIFO spotlight queue.
func (s *Service) SpotlightAvailability(ctx context.Context) (SpotlightAvailability, error) {
	return s.getStore().SpotlightAvailability(ctx, s.now())
}

// GridAvailability inspects current fixed-capacity grid slot availability.
func (s *Service) GridAvailability(ctx context.Context) (GridAvailability, error) {
	return s.getStore().GridAvailability(ctx, s.Config().MaxGridSlots, s.now())
}

// ActiveSlots is a strictly read-only query returning the live spotlight and deterministically
// daily-shuffled grid sponsors, filling empty slots from houseFallbacks when provided.
func (s *Service) ActiveSlots(ctx context.Context, houseFallbacks []HouseSponsor) (ActiveSponsors, error) {
	now := s.now()
	day := utcDayFromUnix(now.Unix())
	live, err := s.getStore().ListLiveActive(ctx, now)
	if err != nil {
		return ActiveSponsors{}, err
	}

	var paidSpotlight *Sponsor
	paidGrid := make([]Sponsor, 0)
	usedIDs := make(map[string]struct{})

	for i := range live {
		sp := live[i]
		if isPendingSetupPlaceholder(sp) {
			continue
		}
		placement, ok := sp.ParsedPlacement()
		if !ok {
			continue
		}
		switch placement {
		case PlacementSpotlight:
			if paidSpotlight == nil {
				cp := sp
				paidSpotlight = &cp
				usedIDs[sp.ExternalID] = struct{}{}
			}
		case PlacementGrid:
			usedIDs[sp.ExternalID] = struct{}{}
			paidGrid = append(paidGrid, sp)
		}
	}

	cfg := s.Config()
	refTag := cfg.NormalizedRefTag()

	var spotlight *SponsorView
	if paidSpotlight != nil {
		v := sponsorToView(*paidSpotlight, PlacementSpotlight, refTag)
		spotlight = &v
	}

	sortDailyWeighted(paidGrid, day, func(sp Sponsor) (string, int) {
		return sp.ExternalID, sp.Weight
	})

	maxGrid := cfg.MaxGridSlots
	grid := make([]SponsorView, 0, maxGrid)
	for i := 0; i < len(paidGrid) && len(grid) < maxGrid; i++ {
		grid = append(grid, sponsorToView(paidGrid[i], PlacementGrid, refTag))
	}

	seenHouse := make(map[string]struct{})
	validHouse := make([]normalizedHouse, 0, len(houseFallbacks))
	for _, raw := range houseFallbacks {
		norm, ok := normalizeHouseSponsor(raw)
		if !ok {
			continue
		}
		if _, dup := seenHouse[norm.id]; dup {
			continue
		}
		seenHouse[norm.id] = struct{}{}
		if _, used := usedIDs[norm.id]; used {
			continue
		}
		validHouse = append(validHouse, norm)
	}

	if spotlight == nil && len(validHouse) > 0 {
		candidates := make([]normalizedHouse, 0, len(validHouse))
		for _, h := range validHouse {
			if h.placement != nil && *h.placement == PlacementSpotlight {
				candidates = append(candidates, h)
			}
		}
		if len(candidates) == 0 {
			for _, h := range validHouse {
				if h.placement == nil {
					candidates = append(candidates, h)
				}
			}
		}
		if len(candidates) > 0 {
			sortDailyWeighted(candidates, day, func(h normalizedHouse) (string, int) {
				return h.id, h.weight
			})
			chosen := candidates[0]
			usedIDs[chosen.id] = struct{}{}
			v := houseToView(chosen, PlacementSpotlight, refTag)
			spotlight = &v
		}
	}

	if len(grid) < maxGrid && len(validHouse) > 0 {
		candidates := make([]normalizedHouse, 0, len(validHouse))
		for _, h := range validHouse {
			if h.placement != nil && *h.placement == PlacementSpotlight {
				continue
			}
			if _, used := usedIDs[h.id]; used {
				continue
			}
			candidates = append(candidates, h)
		}
		sortDailyWeighted(candidates, day, func(h normalizedHouse) (string, int) {
			return h.id, h.weight
		})
		for _, h := range candidates {
			if len(grid) >= maxGrid {
				break
			}
			usedIDs[h.id] = struct{}{}
			grid = append(grid, houseToView(h, PlacementGrid, refTag))
		}
	}

	return ActiveSponsors{
		Spotlight: spotlight,
		Grid:      grid,
		UTCDay:    day,
	}, nil
}

// FetchRemoteFeed fetches, validates, and optionally caches untagged sponsors from RemoteFeedURL.
// Returns an empty slice when RemoteFeedURL is unset.
//
// Hardening & resilience:
//   - Disables HTTP redirects and caps upstream body size (512 KiB) and item count (100).
//   - Validates every item independently so one malformed item never breaks the feed.
//   - Requires strict https:// for both url and logo_url; rejects unknown explicit placements.
//   - Caches normalized untagged items with fresh TTL (RemoteCacheTTLSecs) and serves stale
//     cached entries within RemoteStaleTTLSecs if an upstream refresh fails.
func (s *Service) FetchRemoteFeed(ctx context.Context) ([]RemoteSponsor, error) {
	cfg := s.Config()
	feedURL, err := cfg.ValidatedRemoteFeedURL()
	if err != nil {
		return nil, invalidConfigError(err.Error())
	}
	if feedURL == nil {
		return []RemoteSponsor{}, nil
	}

	urlStr := feedURL.String()
	sum := sha256.Sum256([]byte(urlStr))
	cacheKey := "sponsors:remote_feed:v2:" + hex.EncodeToString(sum[:])

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}

	if cfg.RemoteCacheTTLSecs <= 0 {
		return s.fetchRemoteFeedUpstream(baseCtx, urlStr)
	}

	now := s.now()
	s.feedMu.Lock()
	if entry, ok := s.feedCache[cacheKey]; ok && now.Before(entry.freshUntil) {
		out := cloneRemoteSponsors(entry.items)
		s.feedMu.Unlock()
		return out, nil
	}
	staleEntry := s.feedCache[cacheKey]
	flight, inFlight := s.feedFlights[cacheKey]
	if !inFlight {
		flight = &feedFlight{done: make(chan struct{})}
		s.feedFlights[cacheKey] = flight
		s.feedMu.Unlock()

		s.mu.RLock()
		timeout := s.httpClient.Timeout
		s.mu.RUnlock()
		if timeout <= 0 {
			timeout = defaultFeedTimeout
		}

		// Detach the shared single-flight fetch from the leader's request cancellation
		// so one caller with a short deadline cannot poison concurrent waiters.
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(baseCtx), timeout)
			defer cancel()

			items, fetchErr := s.fetchRemoteFeedUpstream(fetchCtx, urlStr)
			completedAt := s.now()

			s.feedMu.Lock()
			delete(s.feedFlights, cacheKey)
			if fetchErr == nil {
				freshUntil := completedAt.Add(time.Duration(cfg.RemoteCacheTTLSecs) * time.Second)
				staleUntil := freshUntil
				if cfg.RemoteStaleTTLSecs > 0 {
					staleUntil = freshUntil.Add(time.Duration(cfg.RemoteStaleTTLSecs) * time.Second)
				}
				s.feedCache[cacheKey] = &cachedFeedEntry{
					items:      cloneRemoteSponsors(items),
					fetchedAt:  completedAt,
					freshUntil: freshUntil,
					staleUntil: staleUntil,
				}
				flight.items = items
				flight.err = nil
			} else if staleEntry != nil && cfg.RemoteStaleTTLSecs > 0 && completedAt.Before(staleEntry.staleUntil) {
				// Stale-while-revalidate fallback: if upstream failed but a stale copy is still within its window, serve it!
				flight.items = cloneRemoteSponsors(staleEntry.items)
				flight.err = nil
			} else {
				flight.err = fetchErr
			}
			close(flight.done)
			s.feedMu.Unlock()
		}()
	} else {
		s.feedMu.Unlock()
	}

	select {
	case <-flight.done:
		if flight.err != nil {
			return nil, flight.err
		}
		return cloneRemoteSponsors(flight.items), nil
	case <-baseCtx.Done():
		if staleEntry != nil && cfg.RemoteStaleTTLSecs > 0 && s.now().Before(staleEntry.staleUntil) {
			return cloneRemoteSponsors(staleEntry.items), nil
		}
		return nil, remoteFeedError("context canceled while waiting for remote feed")
	}
}

func (s *Service) fetchRemoteFeedUpstream(ctx context.Context, feedURL string) ([]RemoteSponsor, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, remoteFeedError("failed to build remote feed request")
	}
	req.Header.Set("Accept", "application/json")

	s.mu.RLock()
	client := s.httpClient
	s.mu.RUnlock()

	resp, err := client.Do(req)
	if err != nil {
		return nil, remoteFeedError("upstream request failed")
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, remoteFeedError(fmt.Sprintf("remote feed returned HTTP %d", resp.StatusCode))
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteFeedBytes+1))
	if err != nil {
		return nil, remoteFeedError("failed reading remote feed body")
	}
	if len(body) > maxRemoteFeedBytes {
		return nil, remoteFeedError(fmt.Sprintf("remote feed body exceeds %d byte limit", maxRemoteFeedBytes))
	}

	rawItems, err := decodeRemoteFeedEnvelope(body)
	if err != nil {
		return nil, remoteFeedError("invalid JSON feed envelope")
	}
	if len(rawItems) > maxRemoteFeedItems {
		rawItems = rawItems[:maxRemoteFeedItems]
	}

	sanitized := make([]RemoteSponsor, 0, len(rawItems))
	seenIDs := make(map[string]struct{}, len(rawItems))

	for _, rawItem := range rawItems {
		var item RemoteSponsor
		if err := json.Unmarshal(rawItem, &item); err != nil {
			continue
		}

		name, err := validateText("name", item.Name, 1, maxNameChars)
		if err != nil {
			continue
		}

		parsedURL, err := ValidateHTTPSURL(item.URL)
		if err != nil {
			continue
		}
		validatedURL := parsedURL.String()

		// Remote feed logos MUST be strict https:// URLs (never root-relative paths).
		var validatedLogo *string
		if item.LogoURL != nil {
			if trimmed := strings.TrimSpace(*item.LogoURL); trimmed != "" {
				if validLogo, err := ValidateLogoURL(trimmed); err == nil {
					validatedLogo = &validLogo
				}
			}
		}

		// Reject unknown explicit placements rather than broadening to spotlight eligibility.
		var validatedPlacement *string
		if item.Placement != nil {
			if trimmed := strings.TrimSpace(*item.Placement); trimmed != "" {
				p, ok := ParsePlacement(trimmed)
				if !ok {
					continue
				}
				ps := string(p)
				validatedPlacement = &ps
			}
		}

		var id string
		trimmedID := strings.TrimSpace(item.ID)
		if trimmedID == "" {
			h := sha256.Sum256([]byte(validatedURL))
			id = "remote:" + hex.EncodeToString(h[:])[:16]
		} else {
			validID, err := validateExternalID(trimmedID)
			if err != nil {
				continue
			}
			id = validID
		}

		if _, dup := seenIDs[id]; dup {
			continue
		}
		seenIDs[id] = struct{}{}

		tagline := sanitizeOptionalText(item.Tagline, maxTaglineChars)
		var badge *string
		if item.Badge != nil {
			if b := sanitizeOptionalText(*item.Badge, maxBadgeChars); b != "" {
				badge = &b
			}
		}

		sanitized = append(sanitized, RemoteSponsor{
			ID:        id,
			Name:      name,
			Tagline:   tagline,
			URL:       validatedURL,
			LogoURL:   validatedLogo,
			Badge:     badge,
			Placement: validatedPlacement,
			Weight:    clampWeight(item.Weight),
		})
	}

	return sanitized, nil
}

func decodeFeedList(raw json.RawMessage) ([]json.RawMessage, error) {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	if list == nil {
		return nil, errors.New("feed collection must be an array")
	}
	return list, nil
}

func decodeRemoteFeedEnvelope(body []byte) ([]json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, errors.New("empty body")
	}
	if strings.HasPrefix(trimmed, "[") {
		return decodeFeedList(body)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	if rawList, ok := obj["sponsors"]; ok {
		return decodeFeedList(rawList)
	}
	if rawList, ok := obj["data"]; ok {
		return decodeFeedList(rawList)
	}
	return nil, errors.New("missing sponsors or data array")
}

// FindByExternalID looks up a sponsorship booking by its public external_id.
func (s *Service) FindByExternalID(ctx context.Context, externalID string) (*Sponsor, error) {
	validExt, err := validateExternalID(externalID)
	if err != nil {
		return nil, err
	}
	return s.getStore().FindByExternalID(ctx, validExt)
}

// FindByCheckoutID looks up a sponsorship booking by its Polar checkout ID.
func (s *Service) FindByCheckoutID(ctx context.Context, polarCheckoutID string) (*Sponsor, error) {
	validID, err := validateIdentifier("polar_checkout_id", polarCheckoutID, maxIDBytes)
	if err != nil {
		return nil, err
	}
	return s.getStore().FindByCheckoutID(ctx, validID)
}

// FindByOrderID looks up a sponsorship booking by its Polar order ID.
func (s *Service) FindByOrderID(ctx context.Context, polarOrderID string) (*Sponsor, error) {
	validID, err := validateIdentifier("polar_order_id", polarOrderID, maxIDBytes)
	if err != nil {
		return nil, err
	}
	return s.getStore().FindByOrderID(ctx, validID)
}

// ListForOwner lists bookings owned by ownerUserID ordered newest first (capped at 100 rows).
func (s *Service) ListForOwner(ctx context.Context, ownerUserID string) ([]Sponsor, error) {
	return s.ListForOwnerPaginated(ctx, ownerUserID, defaultOwnerLimit, 0)
}

// ListForOwnerPaginated lists bookings owned by ownerUserID with bounded pagination (limit 1..=200).
func (s *Service) ListForOwnerPaginated(ctx context.Context, ownerUserID string, limit, offset int) ([]Sponsor, error) {
	validOwner, err := validateIdentifier("owner_user_id", ownerUserID, maxIDBytes)
	if err != nil {
		return nil, err
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxOwnerLimit {
		limit = maxOwnerLimit
	}
	if offset < 0 {
		offset = 0
	}
	return s.getStore().ListForOwner(ctx, validOwner, limit, offset)
}

// WithRefParam safely appends ?ref=<refTag> (or &ref=<refTag>) to an outbound https:// URL
// without clobbering existing query parameters, fragments, or an existing ref parameter.
// Root-relative links (e.g. /advertise) and non-HTTPS strings are returned unchanged.
func WithRefParam(rawURL, refTag string) string {
	tag := strings.TrimSpace(refTag)
	if tag == "" {
		return rawURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || strings.ToLower(parsed.Scheme) != "https" || parsed.Host == "" {
		return rawURL
	}
	if parsed.Query().Has("ref") {
		return parsed.String()
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery += "&ref=" + url.QueryEscape(tag)
	} else {
		parsed.RawQuery = "ref=" + url.QueryEscape(tag)
	}
	return parsed.String()
}

// DailyWeightedScore computes the deterministic Efraimidis-Spirakis daily weighted score
// derived from SHA-256(utcDay + ":" + id).
// Uses 52 random bits plus a half-unit offset (((raw >> 12) + 0.5) / 2^52) so u is strictly in (0, 1).
func DailyWeightedScore(utcDay int64, id string, weight int) (float64, uint64) {
	h := sha256.New()
	h.Write([]byte(strconv.FormatInt(utcDay, 10)))
	h.Write([]byte{':'})
	h.Write([]byte(id))
	digest := h.Sum(nil)

	raw := binary.BigEndian.Uint64(digest[:8])
	u := (float64(raw>>12) + 0.5) / float64(uint64(1)<<52)
	effectiveWeight := float64(clampWeight(weight))
	return math.Log(u) / effectiveWeight, raw
}

func sortDailyWeighted[T any](items []T, utcDay int64, keyFn func(T) (string, int)) {
	type keyed struct {
		item  T
		score float64
		raw   uint64
		id    string
	}
	wrapped := make([]keyed, len(items))
	for i, it := range items {
		id, w := keyFn(it)
		score, raw := DailyWeightedScore(utcDay, id, w)
		wrapped[i] = keyed{item: it, score: score, raw: raw, id: id}
	}
	sort.Slice(wrapped, func(i, j int) bool {
		if wrapped[i].score != wrapped[j].score {
			return wrapped[i].score > wrapped[j].score
		}
		if wrapped[i].raw != wrapped[j].raw {
			return wrapped[i].raw > wrapped[j].raw
		}
		return wrapped[i].id < wrapped[j].id
	})
	for i, w := range wrapped {
		items[i] = w.item
	}
}

type normalizedHouse struct {
	id        string
	name      string
	tagline   string
	url       string
	logoURL   *string
	badge     *string
	placement *Placement
	weight    int
}

func normalizeHouseSponsor(raw HouseSponsor) (normalizedHouse, bool) {
	id, err := validateExternalID(strings.TrimSpace(raw.ID))
	if err != nil {
		return normalizedHouse{}, false
	}
	name, err := validateText("name", raw.Name, 1, maxNameChars)
	if err != nil {
		return normalizedHouse{}, false
	}
	tagline := sanitizeOptionalText(raw.Tagline, maxTaglineChars)
	validURL, err := ValidateHouseURL(raw.URL)
	if err != nil {
		return normalizedHouse{}, false
	}
	var logoURL *string
	if trimmed := strings.TrimSpace(raw.LogoURL); trimmed != "" {
		validLogo, err := ValidateHouseLogoURL(trimmed)
		if err != nil {
			return normalizedHouse{}, false
		}
		logoURL = &validLogo
	}
	var badge *string
	if b := sanitizeOptionalText(raw.Badge, maxBadgeChars); b != "" {
		badge = &b
	}
	var placement *Placement
	if raw.Placement != nil {
		p, ok := ParsePlacement(string(*raw.Placement))
		if !ok {
			return normalizedHouse{}, false
		}
		placement = &p
	}
	return normalizedHouse{
		id:        id,
		name:      name,
		tagline:   tagline,
		url:       validURL,
		logoURL:   logoURL,
		badge:     badge,
		placement: placement,
		weight:    clampWeight(raw.Weight),
	}, true
}

func sponsorToView(sp Sponsor, placement Placement, refTag string) SponsorView {
	canonicalURL := sp.URL
	if parsed, err := ValidateHTTPSURL(sp.URL); err == nil {
		canonicalURL = parsed.String()
	}
	outURL := canonicalURL
	if refTag != "" {
		outURL = WithRefParam(canonicalURL, refTag)
	}
	var logoURL *string
	if sp.LogoURL != nil {
		if valid, err := ValidateLogoURL(*sp.LogoURL); err == nil {
			logoURL = &valid
		}
	}
	return SponsorView{
		ID:        sp.ExternalID,
		Name:      sp.Name,
		Tagline:   sp.Tagline,
		URL:       outURL,
		LogoURL:   logoURL,
		Badge:     cloneStringPtr(sp.Badge),
		Placement: placement,
		Weight:    clampWeight(sp.Weight),
		IsHouse:   false,
	}
}

func houseToView(h normalizedHouse, placement Placement, refTag string) SponsorView {
	outURL := h.url
	if refTag != "" && strings.HasPrefix(h.url, "https://") {
		outURL = WithRefParam(h.url, refTag)
	}
	return SponsorView{
		ID:        h.id,
		Name:      h.name,
		Tagline:   h.tagline,
		URL:       outURL,
		LogoURL:   cloneStringPtr(h.logoURL),
		Badge:     cloneStringPtr(h.badge),
		Placement: placement,
		Weight:    h.weight,
		IsHouse:   true,
	}
}

func cloneRemoteSponsors(src []RemoteSponsor) []RemoteSponsor {
	out := make([]RemoteSponsor, len(src))
	for i, item := range src {
		out[i] = RemoteSponsor{
			ID:        item.ID,
			Name:      item.Name,
			Tagline:   item.Tagline,
			URL:       item.URL,
			LogoURL:   cloneStringPtr(item.LogoURL),
			Badge:     cloneStringPtr(item.Badge),
			Placement: cloneStringPtr(item.Placement),
			Weight:    item.Weight,
		}
	}
	return out
}

func utcDayFromUnix(unixSecs int64) int64 {
	d := unixSecs / secondsPerDay
	if unixSecs < 0 && unixSecs%secondsPerDay != 0 {
		d--
	}
	return d
}

func randomHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func validateExternalID(raw string) (string, error) {
	if raw == "" || len(raw) > maxExternalIDBytes {
		return "", invalidInputError(fmt.Sprintf("external_id must be 1..=%d bytes", maxExternalIDBytes))
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if !isASCIIAlnum(b) && b != '_' && b != '.' && b != ':' && b != '-' {
			return "", invalidInputError("external_id must contain only ASCII [A-Za-z0-9_.:-]")
		}
	}
	return raw, nil
}

func validateIdentifier(field, raw string, maxBytes int) (string, error) {
	if raw == "" || len(raw) > maxBytes {
		return "", invalidInputError(fmt.Sprintf("%s must be 1..=%d bytes", field, maxBytes))
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b >= 0x7f {
			return "", invalidInputError(fmt.Sprintf("%s must be printable non-whitespace ASCII without leading/trailing whitespace", field))
		}
	}
	return raw, nil
}

func isForbiddenTextRune(r rune) bool {
	if unicode.IsControl(r) {
		return true
	}
	return (r >= 0x200B && r <= 0x200F) ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2060 && r <= 0x2069) ||
		r == 0xFEFF
}

func validateText(field, raw string, minChars, maxChars int) (string, error) {
	trimmed := strings.TrimSpace(raw)
	count := utf8.RuneCountInString(trimmed)
	if count < minChars || count > maxChars {
		return "", invalidInputError(fmt.Sprintf("%s must be %d..=%d characters", field, minChars, maxChars))
	}
	for _, r := range trimmed {
		if isForbiddenTextRune(r) {
			return "", invalidInputError(fmt.Sprintf("%s must not contain control, zero-width, or bidi characters", field))
		}
	}
	return trimmed, nil
}

func sanitizeOptionalText(raw string, maxChars int) string {
	trimmed := strings.TrimSpace(raw)
	var b strings.Builder
	count := 0
	for _, r := range trimmed {
		if count >= maxChars {
			break
		}
		if isForbiddenTextRune(r) {
			continue
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func validateEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxEmailBytes {
		return "", invalidInputError("email must be a valid email address")
	}
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if b <= 0x20 || b == 0x7f {
			return "", invalidInputError("email must be a valid email address")
		}
	}
	local, domain, ok := strings.Cut(trimmed, "@")
	if !ok {
		return "", invalidInputError("email must contain '@'")
	}
	if local == "" || domain == "" || strings.ContainsRune(domain, '@') || !strings.ContainsRune(domain, '.') {
		return "", invalidInputError("email must be a valid email address")
	}
	for _, label := range strings.Split(domain, ".") {
		if label == "" {
			return "", invalidInputError("email must be a valid email address")
		}
	}
	parsed, err := mail.ParseAddress(trimmed)
	if err != nil || parsed.Name != "" || parsed.Address != trimmed {
		return "", invalidInputError("email must be a valid email address")
	}
	return trimmed, nil
}
