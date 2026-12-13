package sponsors_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/crypt"

	"github.com/kitze/laravel-go-sponsors"
)

func newTestApp(t *testing.T, extraEnv map[string]string, pkgs ...laravel.Package) *laravel.App {
	t.Helper()
	envMap := map[string]string{
		"APP_NAME":             "SponsorsTest",
		"APP_ENV":              "testing",
		"APP_KEY":              crypt.GenerateKey(crypt.AES256CBC),
		"APP_URL":              "https://example.test",
		"CACHE_STORE":          "memory",
		"SESSION_DRIVER":       "memory",
		"QUEUE_CONNECTION":     "sync",
		"OTEL_SDK_DISABLED":    "true",
		"BROADCAST_CONNECTION": "discard",
		"FEATURE_STORE":        "memory",
	}
	for k, v := range extraEnv {
		envMap[k] = v
	}
	env := config.NewEnv(envMap)
	app, err := laravel.New(laravel.Options{
		Env:      env,
		Config:   config.FromEnv(env),
		Packages: pkgs,
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	return app
}

func int64Ptr(v int64) *int64 { return &v }
func strPtr(v string) *string { return &v }

func TestURLValidationRefParamAndDailyWeightedDeterminism(t *testing.T) {
	t.Parallel()

	// Strict HTTPS validation rejects http, embedded creds, control chars.
	if _, err := sponsors.ValidateHTTPSURL("https://example.com/landing?utm=1"); err != nil {
		t.Fatalf("expected valid https url, got %v", err)
	}
	for _, bad := range []string{
		"http://example.com",
		"javascript:alert(1)",
		"https://user:pass@example.com",
		"https://example.com/\nfoo",
		"",
	} {
		if _, err := sponsors.ValidateHTTPSURL(bad); err == nil {
			t.Fatalf("expected ValidateHTTPSURL(%q) to fail", bad)
		}
	}

	// Untrusted logo rejects relative paths; house logo accepts safe root-relative but blocks traversal/query.
	if _, err := sponsors.ValidateLogoURL("/sponsors/logo.png"); err == nil {
		t.Fatalf("expected ValidateLogoURL to reject relative path")
	}
	if _, err := sponsors.ValidateHouseLogoURL("/sponsors/logo.png"); err != nil {
		t.Fatalf("expected safe house logo path, got %v", err)
	}
	for _, badHouseLogo := range []string{
		"//evil.com/x.png",
		"/sponsors/logo.png?logout=1",
		"/sponsors/../secret.png",
		"/sponsors/%2e%2e/secret.png",
		`/sponsors\x.png`,
	} {
		if _, err := sponsors.ValidateHouseLogoURL(badHouseLogo); err == nil {
			t.Fatalf("expected ValidateHouseLogoURL(%q) to fail", badHouseLogo)
		}
	}
	if _, err := sponsors.ValidateHouseURL("/advertise?source=footer#top"); err != nil {
		t.Fatalf("expected safe house url with query/fragment, got %v", err)
	}

	// WithRefParam preserves existing params & fragments, does not overwrite existing ref, skips root-relative.
	if got := sponsors.WithRefParam("https://acme.dev/path?a=1#hero", "kitze"); got != "https://acme.dev/path?a=1&ref=kitze#hero" {
		t.Fatalf("unexpected WithRefParam result: %q", got)
	}
	if got := sponsors.WithRefParam("https://acme.dev/?ref=existing", "kitze"); got != "https://acme.dev/?ref=existing" {
		t.Fatalf("WithRefParam should not overwrite existing ref: %q", got)
	}
	if got := sponsors.WithRefParam("/advertise", "kitze"); got != "/advertise" {
		t.Fatalf("WithRefParam should leave root-relative path unchanged: %q", got)
	}

	// DailyWeightedScore is deterministic and higher weights score higher on average.
	s1, r1 := sponsors.DailyWeightedScore(20_000, "acme", 10)
	s2, r2 := sponsors.DailyWeightedScore(20_000, "acme", 10)
	if s1 != s2 || r1 != r2 {
		t.Fatalf("expected deterministic score")
	}
	sHeavy, _ := sponsors.DailyWeightedScore(20_000, "acme", 100)
	if sHeavy <= s1 {
		t.Fatalf("expected higher weight (100) to yield higher score than weight 10: %f vs %f", sHeavy, s1)
	}
}

func TestSpotlightFIFOQueueLifetimeLockAndConcurrentGridCapacity(t *testing.T) {
	t.Parallel()

	nowMu := sync.Mutex{}
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(next time.Time) {
		nowMu.Lock()
		defer nowMu.Unlock()
		now = next
	}

	cfg := sponsors.DefaultConfig()
	cfg.RefTag = "kitze-app"
	cfg.MaxGridSlots = 2
	cfg.Now = getNow

	svc, err := sponsors.NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// Create two spotlight week bookings and verify FIFO queuing + order idempotency + underpayment.
	b1 := sponsors.NewCreateBooking(sponsors.PlacementSpotlight, sponsors.DurationWeek, "Alpha", "First spotlight", "https://alpha.dev")
	b1.ExternalID = "sp_alpha"
	b1.ExpectedAmountCents = int64Ptr(10_000)
	b1.OwnerUserID = "user-1"
	if _, err := svc.CreatePendingBooking(ctx, b1); err != nil {
		t.Fatalf("CreatePendingBooking b1: %v", err)
	}
	if err := svc.AttachCheckoutID(ctx, "sp_alpha", "chk_1"); err != nil {
		t.Fatalf("AttachCheckoutID: %v", err)
	}
	// Idempotent same checkout ID
	if err := svc.AttachCheckoutID(ctx, "sp_alpha", "chk_1"); err != nil {
		t.Fatalf("AttachCheckoutID idempotent: %v", err)
	}
	// Conflicting checkout ID rejected
	if err := svc.AttachCheckoutID(ctx, "sp_alpha", "chk_other"); !errors.Is(err, sponsors.ErrConflict) {
		t.Fatalf("expected ErrConflict on mismatched checkout ID, got %v", err)
	}

	// Underpayment fails cleanly with ErrUnderpayment (422)
	if _, err := svc.ActivatePaid(ctx, "sp_alpha", "ord_1", 9_999); !errors.Is(err, sponsors.ErrUnderpayment) {
		t.Fatalf("expected ErrUnderpayment, got %v", err)
	}

	act1, err := svc.ActivatePaid(ctx, "sp_alpha", "ord_1", 10_000)
	if err != nil {
		t.Fatalf("ActivatePaid b1: %v", err)
	}
	if act1.StartsAt == nil || act1.EndsAt == nil || *act1.StartsAt != now.Unix() || *act1.EndsAt != now.Unix()+7*86_400 {
		t.Fatalf("unexpected b1 window: starts=%v ends=%v", act1.StartsAt, act1.EndsAt)
	}

	// Exact replay succeeds idempotently; cross-booking order reuse conflicts!
	replay1, err := svc.ActivatePaid(ctx, "sp_alpha", "ord_1", 10_000)
	if err != nil || replay1.ID != act1.ID {
		t.Fatalf("expected idempotent replay, got %v %v", replay1, err)
	}

	b2 := sponsors.NewCreateBooking(sponsors.PlacementSpotlight, sponsors.DurationWeek, "Beta", "Second spotlight", "https://beta.dev")
	b2.ExternalID = "sp_beta"
	if _, err := svc.CreatePendingBooking(ctx, b2); err != nil {
		t.Fatalf("CreatePendingBooking b2: %v", err)
	}
	if _, err := svc.ActivatePaid(ctx, "sp_beta", "ord_1", 10_000); !errors.Is(err, sponsors.ErrConflict) {
		t.Fatalf("expected ErrConflict on cross-booking order reuse, got %v", err)
	}

	// b2 queues immediately after b1's ends_at!
	act2, err := svc.ActivatePaid(ctx, "sp_beta", "ord_2", 10_000)
	if err != nil {
		t.Fatalf("ActivatePaid b2: %v", err)
	}
	if *act2.StartsAt != *act1.EndsAt || *act2.EndsAt != *act1.EndsAt+7*86_400 {
		t.Fatalf("expected FIFO queueing right after b1, got starts=%d ends=%d", *act2.StartsAt, *act2.EndsAt)
	}

	// Lifetime spotlight booking queued after b2, then late paid spotlight triggers refund_required!
	bLife := sponsors.NewCreateBooking(sponsors.PlacementSpotlight, sponsors.DurationLifetime, "Omega", "Forever sponsor", "https://omega.dev")
	bLife.ExternalID = "sp_life"
	if _, err := svc.CreatePendingBooking(ctx, bLife); err != nil {
		t.Fatalf("CreatePendingBooking life: %v", err)
	}
	bLate := sponsors.NewCreateBooking(sponsors.PlacementSpotlight, sponsors.DurationDay, "Late", "Too late", "https://late.dev")
	bLate.ExternalID = "sp_late"
	if _, err := svc.CreatePendingBooking(ctx, bLate); err != nil {
		t.Fatalf("CreatePendingBooking late: %v", err)
	}

	actLife, err := svc.ActivatePaid(ctx, "sp_life", "ord_life", 500_000)
	if err != nil {
		t.Fatalf("ActivatePaid life: %v", err)
	}
	if actLife.EndsAt != nil || *actLife.StartsAt != *act2.EndsAt {
		t.Fatalf("expected lifetime starts=%d ends=nil, got starts=%v ends=%v", *act2.EndsAt, actLife.StartsAt, actLife.EndsAt)
	}

	// Now activating bLate must transition it to refund_required and return ErrRefundRequired!
	if _, err := svc.ActivatePaid(ctx, "sp_late", "ord_late", 1_000); !errors.Is(err, sponsors.ErrRefundRequired) {
		t.Fatalf("expected ErrRefundRequired after lifetime lock, got %v", err)
	}
	lateRec, err := svc.FindByExternalID(ctx, "sp_late")
	if err != nil || lateRec == nil || lateRec.Status != string(sponsors.StatusRefundRequired) {
		t.Fatalf("expected sp_late status=refund_required, got %+v err=%v", lateRec, err)
	}
	// New spotlight pending booking fails fast with ErrSpotlightLifetimeTaken!
	if _, err := svc.CreatePendingBooking(ctx, sponsors.NewCreateBooking(sponsors.PlacementSpotlight, sponsors.DurationDay, "Blocked", "Nope", "https://blocked.dev")); !errors.Is(err, sponsors.ErrSpotlightLifetimeTaken) {
		t.Fatalf("expected ErrSpotlightLifetimeTaken, got %v", err)
	}

	// Concurrent grid activations: 6 pending bookings race for MaxGridSlots=2.
	// Exactly 2 must become active and 4 must become refund_required!
	const racers = 6
	for i := 0; i < racers; i++ {
		gb := sponsors.NewCreateBooking(sponsors.PlacementGrid, sponsors.DurationMonth, fmt.Sprintf("Grid%d", i), "Grid sponsor", fmt.Sprintf("https://grid%d.dev", i))
		gb.ExternalID = fmt.Sprintf("grid_%d", i)
		if _, err := svc.CreatePendingBooking(ctx, gb); err != nil {
			t.Fatalf("CreatePendingBooking grid_%d: %v", i, err)
		}
	}

	var activeCount, refundCount int32
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := svc.ActivatePaid(ctx, fmt.Sprintf("grid_%d", idx), fmt.Sprintf("ord_grid_%d", idx), 5_000)
			if err == nil {
				atomic.AddInt32(&activeCount, 1)
			} else if errors.Is(err, sponsors.ErrRefundRequired) {
				atomic.AddInt32(&refundCount, 1)
			} else {
				t.Errorf("unexpected error for grid_%d: %v", idx, err)
			}
		}(i)
	}
	wg.Wait()
	if activeCount != 2 || refundCount != 4 {
		t.Fatalf("expected exactly 2 active and 4 refund_required, got active=%d refund=%d", activeCount, refundCount)
	}

	// ActiveSlots returns paid spotlight (Alpha) + 2 paid grid sponsors with ?ref=kitze-app applied!
	house := []sponsors.HouseSponsor{
		sponsors.NewSpotlightHouseSponsor("house_spot", "Advertise", "Claim spotlight", "/advertise"),
		sponsors.NewGridHouseSponsor("house_grid", "House Grid", "Fallback ad", "https://house.dev"),
	}
	slots, err := svc.ActiveSlots(ctx, house)
	if err != nil {
		t.Fatalf("ActiveSlots: %v", err)
	}
	if slots.Spotlight == nil || slots.Spotlight.ID != "sp_alpha" || slots.Spotlight.IsHouse {
		t.Fatalf("expected paid spotlight sp_alpha, got %+v", slots.Spotlight)
	}
	if !strings.Contains(slots.Spotlight.URL, "ref=kitze-app") {
		t.Fatalf("expected ref tag on spotlight URL, got %q", slots.Spotlight.URL)
	}
	if len(slots.Grid) != 2 {
		t.Fatalf("expected 2 grid slots, got %d", len(slots.Grid))
	}

	// Advance clock 8 days -> Alpha expired, Beta is now live spotlight, ExpireEnded marks Alpha expired.
	setNow(now.Add(8 * 24 * time.Hour))
	expired, err := svc.ExpireEnded(ctx)
	if err != nil || expired != 1 {
		t.Fatalf("expected 1 expired (Alpha), got %d err=%v", expired, err)
	}
	slotsNext, err := svc.ActiveSlots(ctx, house)
	if err != nil || slotsNext.Spotlight == nil || slotsNext.Spotlight.ID != "sp_beta" {
		t.Fatalf("expected Beta live after Alpha ends, got %+v err=%v", slotsNext.Spotlight, err)
	}
}

func TestRemoteFeedCachingStaleWhileRevalidateAndFaultTolerance(t *testing.T) {
	t.Parallel()

	var calls int32
	var failUpstream atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Mix valid items (with aliases), malformed entries, unsafe URLs, relative logos, unknown placements.
		_, _ = w.Write([]byte(`{
			"sponsors": [
				{"id":"acme","name":"Acme","description":"Dev tools","href":"https://acme.dev","imageUrl":"https://cdn.acme.dev/logo.png","tier":"grid","weight":50},
				{"id":"bad-http","name":"Unsafe","tagline":"No http","url":"http://insecure.dev"},
				{"id":"rel-logo","name":"RelLogo","tagline":"Drops relative logo","url":"https://safe.dev","logo_url":"/logout"},
				{"id":"bad-tier","name":"UnknownTier","tagline":"Rejected","url":"https://tier.dev","placement":"sidebar"},
				"totally-malformed-string-entry"
			]
		}`))
	}))
	defer srv.Close()

	var mu sync.Mutex
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	cfg := sponsors.DefaultConfig()
	cfg.RemoteFeedURL = srv.URL
	cfg.AllowInsecureRemoteFeed = true
	cfg.RemoteCacheTTLSecs = 60
	cfg.RemoteStaleTTLSecs = 300
	cfg.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	svc, err := sponsors.NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	// 1. Cold fetch succeeds, parses aliases, skips invalid/http/unknown-tier/malformed items, drops relative logo.
	items, err := svc.FetchRemoteFeed(ctx)
	if err != nil {
		t.Fatalf("FetchRemoteFeed initial: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 valid items (acme + rel-logo), got %d: %+v", len(items), items)
	}
	if items[0].ID != "acme" || items[0].Tagline != "Dev tools" || items[0].LogoURL == nil || *items[0].LogoURL != "https://cdn.acme.dev/logo.png" {
		t.Fatalf("unexpected first item: %+v", items[0])
	}
	if items[1].ID != "rel-logo" || items[1].LogoURL != nil {
		t.Fatalf("expected relative logo dropped on rel-logo, got %+v", items[1])
	}

	// 2. Within fresh TTL (30s later), cached response is returned with zero new HTTP calls.
	mu.Lock()
	now = now.Add(30 * time.Second)
	mu.Unlock()
	if _, err := svc.FetchRemoteFeed(ctx); err != nil {
		t.Fatalf("FetchRemoteFeed cached: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 upstream call while fresh, got %d", got)
	}

	// 3. After fresh TTL expires (70s) AND upstream returns 503 -> stale-while-revalidate fallback serves cached items!
	failUpstream.Store(true)
	mu.Lock()
	now = now.Add(40 * time.Second)
	mu.Unlock()
	staleItems, err := svc.FetchRemoteFeed(ctx)
	if err != nil {
		t.Fatalf("expected stale fallback instead of error during outage, got %v", err)
	}
	if len(staleItems) != 2 || staleItems[0].ID != "acme" {
		t.Fatalf("unexpected stale fallback items: %+v", staleItems)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("expected refresh attempt (2 calls total), got %d", got)
	}

	// 4. Past stale TTL window (400s later) with upstream still failing -> returns ErrRemoteFeed.
	mu.Lock()
	now = now.Add(400 * time.Second)
	mu.Unlock()
	if _, err := svc.FetchRemoteFeed(ctx); !errors.Is(err, sponsors.ErrRemoteFeed) {
		t.Fatalf("expected ErrRemoteFeed after stale window expired, got %v", err)
	}
}

func TestRemoteFeedSlowOutageServesStaleAndRejectsNullCollections(t *testing.T) {
	t.Parallel()

	// 1. Slow upstream outage after fresh TTL expires: caller with short deadline still receives valid stale items.
	var mu sync.Mutex
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	var blockUpstream atomic.Bool
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if blockUpstream.Load() {
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sponsors":[{"id":"s1","name":"Acme","tagline":"Tools","url":"https://acme.dev"}]}`))
	}))
	defer func() {
		close(unblock)
		srv.Close()
	}()

	cfg := sponsors.DefaultConfig()
	cfg.RemoteFeedURL = srv.URL
	cfg.AllowInsecureRemoteFeed = true
	cfg.RemoteCacheTTLSecs = 30
	cfg.RemoteStaleTTLSecs = 300
	cfg.Now = getNow

	svc, err := sponsors.NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Prime cache.
	initial, err := svc.FetchRemoteFeed(context.Background())
	if err != nil || len(initial) != 1 || initial[0].ID != "s1" {
		t.Fatalf("initial FetchRemoteFeed: items=%+v err=%v", initial, err)
	}

	// Advance past fresh TTL (within stale TTL) and stall upstream.
	mu.Lock()
	now = now.Add(60 * time.Second)
	mu.Unlock()
	blockUpstream.Store(true)

	shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	stale, err := svc.FetchRemoteFeed(shortCtx)
	if err != nil {
		t.Fatalf("expected stale fallback during slow upstream outage, got %v", err)
	}
	if len(stale) != 1 || stale[0].ID != "s1" {
		t.Fatalf("unexpected stale items: %+v", stale)
	}

	// 2. JSON null feed collections must fail with ErrRemoteFeed (or serve stale), while [] clears the feed.
	var bodyMu sync.Mutex
	responseBody := `{"sponsors":[{"id":"keep","name":"KeepCo","tagline":"Kept","url":"https://keep.dev"}]}`
	nullSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyMu.Lock()
		b := responseBody
		bodyMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(b))
	}))
	defer nullSrv.Close()

	// Cold fetch with {"sponsors":null} and {"data":null} must return ErrRemoteFeed.
	for _, nullPayload := range []string{`{"sponsors":null}`, `{"data":null}`} {
		bodyMu.Lock()
		responseBody = nullPayload
		bodyMu.Unlock()

		coldCfg := sponsors.DefaultConfig()
		coldCfg.RemoteFeedURL = nullSrv.URL
		coldCfg.AllowInsecureRemoteFeed = true
		coldCfg.RemoteCacheTTLSecs = 0
		coldSvc, err := sponsors.NewService(coldCfg)
		if err != nil {
			t.Fatalf("NewService cold: %v", err)
		}
		if _, err := coldSvc.FetchRemoteFeed(context.Background()); !errors.Is(err, sponsors.ErrRemoteFeed) {
			t.Fatalf("expected ErrRemoteFeed for %s, got %v", nullPayload, err)
		}
	}

	// Warm cache: {"sponsors":null} must trigger stale fallback rather than wiping cached items; [] clears cache.
	bodyMu.Lock()
	responseBody = `{"sponsors":[{"id":"keep","name":"KeepCo","tagline":"Kept","url":"https://keep.dev"}]}`
	bodyMu.Unlock()

	var now2Mu sync.Mutex
	now2 := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	warmCfg := sponsors.DefaultConfig()
	warmCfg.RemoteFeedURL = nullSrv.URL
	warmCfg.AllowInsecureRemoteFeed = true
	warmCfg.RemoteCacheTTLSecs = 30
	warmCfg.RemoteStaleTTLSecs = 300
	warmCfg.Now = func() time.Time {
		now2Mu.Lock()
		defer now2Mu.Unlock()
		return now2
	}
	warmSvc, err := sponsors.NewService(warmCfg)
	if err != nil {
		t.Fatalf("NewService warm: %v", err)
	}
	primed, err := warmSvc.FetchRemoteFeed(context.Background())
	if err != nil || len(primed) != 1 {
		t.Fatalf("primed FetchRemoteFeed: items=%+v err=%v", primed, err)
	}

	bodyMu.Lock()
	responseBody = `{"sponsors":null}`
	bodyMu.Unlock()
	now2Mu.Lock()
	now2 = now2.Add(60 * time.Second)
	now2Mu.Unlock()

	gotStale, err := warmSvc.FetchRemoteFeed(context.Background())
	if err != nil || len(gotStale) != 1 || gotStale[0].ID != "keep" {
		t.Fatalf("expected stale cache preserved when upstream sends sponsors:null, got items=%+v err=%v", gotStale, err)
	}

	// Explicit empty array [] validly clears the feed.
	bodyMu.Lock()
	responseBody = `{"sponsors":[]}`
	bodyMu.Unlock()
	now2Mu.Lock()
	now2 = now2.Add(60 * time.Second)
	now2Mu.Unlock()

	cleared, err := warmSvc.FetchRemoteFeed(context.Background())
	if err != nil || len(cleared) != 0 {
		t.Fatalf("expected explicit [] to clear feed, got items=%+v err=%v", cleared, err)
	}
}

func TestMasterHubHelpersAndLaravelPackageIntegration(t *testing.T) {
	t.Parallel()

	// PublicSponsorFeed camelCase shape.
	item := sponsors.NewPublicSponsorItem("gifs-matte", "Matte", "Useful product for builders", "https://matte.app", nil)
	feed := sponsors.NewPublicSponsorFeed(sponsors.DefaultSponsorCheckoutURL, []sponsors.PublicSponsorItem{item}, strPtr("gifs.so"))
	raw, err := json.Marshal(feed)
	if err != nil {
		t.Fatalf("json.Marshal feed: %v", err)
	}
	if !strings.Contains(string(raw), `"amountCents":14900`) || !strings.Contains(string(raw), `"site":"gifs.so"`) {
		t.Fatalf("unexpected feed JSON: %s", string(raw))
	}

	// Site, repo, ref, artwork, entitlement, README, pending changes, prefill.
	if site, err := sponsors.ValidateSponsorSite("WWW.Gifs.SO"); err != nil || site != "gifs.so" {
		t.Fatalf("ValidateSponsorSite: %q %v", site, err)
	}
	if repo, err := sponsors.ValidateSponsorRepo("kitze/react-hanger"); err != nil || repo != "kitze/react-hanger" {
		t.Fatalf("ValidateSponsorRepo: %q %v", repo, err)
	}
	if ref := sponsors.SanitizeRef("  kitze/repo?bad!<script>  "); ref != "kitze/repobadscript" {
		t.Fatalf("unexpected SanitizeRef: %q", ref)
	}

	products := sponsors.SponsorProducts{
		Monthly:             "prod_month",
		Yearly:              "prod_year",
		BFMonthlyDiscountID: sponsors.DefaultPolarSponsorBFMonthlyDiscountID,
	}
	// EU VAT order: total 18029 - tax 3129 = 14900 net -> entitled Monthly.
	ent := sponsors.CheckSponsorEntitlement(sponsors.SponsorOrderInput{
		ProductID:   "prod_month",
		Currency:    "USD",
		TotalAmount: int64Ptr(18_029),
		TaxAmount:   int64Ptr(3_129),
	}, products)
	if !ent.Entitled || ent.Interval != sponsors.IntervalMonthly {
		t.Fatalf("expected Monthly entitlement, got %+v", ent)
	}
	// Black Friday monthly discount requires matching discount ID.
	entBF := sponsors.CheckSponsorEntitlement(sponsors.SponsorOrderInput{
		ProductID:  "prod_month",
		Currency:   "usd",
		DiscountID: sponsors.DefaultPolarSponsorBFMonthlyDiscountID,
		NetAmount:  int64Ptr(sponsors.SponsorBFMonthlyCents),
	}, products)
	if !entBF.Entitled || entBF.Interval != sponsors.IntervalMonthly {
		t.Fatalf("expected BF Monthly entitlement, got %+v", entBF)
	}
	entBadCurrency := sponsors.CheckSponsorEntitlement(sponsors.SponsorOrderInput{
		ProductID: "prod_year",
		Currency:  "EUR",
		NetAmount: int64Ptr(sponsors.SponsorYearlyCents),
	}, products)
	if entBadCurrency.Entitled || entBadCurrency.Rejection != sponsors.RejectionCurrencyMismatch {
		t.Fatalf("expected currency-mismatch, got %+v", entBadCurrency)
	}

	// README table rendering matches expected 3-column HTML layout.
	readme := sponsors.RenderSponsorReadme([]sponsors.PublicSponsorItem{item}, "kitze/react-hanger")
	if !strings.Contains(readme, "<h3>Sponsors</h3>") || !strings.Contains(readme, `colspan="2"`) || !strings.Contains(readme, "Your product here") {
		t.Fatalf("unexpected README markup:\n%s", readme)
	}

	// PendingSponsorChanges round-trip & unknown field rejection.
	artworkBase := "https://assets.kitze.io"
	ownArt := artworkBase + "/sponsors/" + strings.Repeat("a", 24) + "/" + strings.Repeat("b", 64) + ".webp"
	if !sponsors.IsOwnArtworkURL(ownArt, artworkBase) {
		t.Fatalf("expected IsOwnArtworkURL true")
	}
	pc := sponsors.PendingSponsorChanges{
		Name:        "  Matte  ",
		Description: "  Useful product for builders  ",
		URL:         "https://matte.app",
		ImageURL:    &ownArt,
	}
	pcJSON, err := pc.ToJSON(artworkBase)
	if err != nil {
		t.Fatalf("PendingSponsorChanges.ToJSON: %v", err)
	}
	parsedPC, err := sponsors.ParsePendingSponsorChangesJSON(pcJSON, artworkBase)
	if err != nil || parsedPC.Name != "Matte" {
		t.Fatalf("ParsePendingSponsorChangesJSON: %+v %v", parsedPC, err)
	}
	if _, err := sponsors.ParsePendingSponsorChangesJSON(`{"name":"Ab","description":"Valid desc","url":"https://a.dev","extra":1}`, ""); err == nil {
		t.Fatalf("expected unknown field rejection")
	}

	// Checkout prefill skips freemail domains.
	p1 := sponsors.PrefillFromCheckout("Acme Inc", "", "founder@acme.dev")
	if p1.Name != "Acme Inc" || p1.URL != "https://acme.dev" {
		t.Fatalf("unexpected prefill: %+v", p1)
	}
	p2 := sponsors.PrefillFromCheckout("", "Alice", "alice@gmail.com")
	if p2.Name != "Alice" || p2.URL != "" {
		t.Fatalf("expected empty url for freemail, got %+v", p2)
	}

	// Laravel package registration & From(ctx) lookup.
	app := newTestApp(t, map[string]string{
		"SPONSORS_REF_TAG":        "laravel-go",
		"SPONSORS_MAX_GRID_SLOTS": "4",
	}, sponsors.New())

	appCtx := app.Context(context.Background())
	svc := sponsors.From(appCtx)
	if svc == nil {
		t.Fatalf("expected sponsors.From(ctx) to return registered *Service")
	}
	if svc.Config().RefTag != "laravel-go" || svc.Config().MaxGridSlots != 4 {
		t.Fatalf("unexpected registered config: %+v", svc.Config())
	}

	// Complimentary activation + house fallback through registered service.
	booking := sponsors.NewCreateBooking(sponsors.PlacementGrid, sponsors.DurationMonth, "CompCo", "Partner tool", "https://comp.dev")
	booking.ExternalID = "comp_1"
	if _, err := svc.CreatePendingBooking(appCtx, booking); err != nil {
		t.Fatalf("CreatePendingBooking: %v", err)
	}
	if _, err := svc.ActivateComplimentary(appCtx, "comp_1"); err != nil {
		t.Fatalf("ActivateComplimentary: %v", err)
	}
	active, err := svc.ActiveSlots(appCtx, []sponsors.HouseSponsor{
		sponsors.NewSpotlightHouseSponsor("house_1", "Sponsor Here", "Feature your product", "/advertise"),
	})
	if err != nil {
		t.Fatalf("ActiveSlots: %v", err)
	}
	if active.Spotlight == nil || !active.Spotlight.IsHouse || active.Spotlight.URL != "/advertise" {
		t.Fatalf("expected house spotlight /advertise, got %+v", active.Spotlight)
	}
	if len(active.Grid) != 1 || active.Grid[0].URL != "https://comp.dev?ref=laravel-go" {
		t.Fatalf("unexpected grid slots: %+v", active.Grid)
	}
}

func TestSecurityRegressionsPlacementCanonicalizationPruneOverflowSingleFlightAndStrictJSON(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Non-canonical placement ("GRID", "SPOTLIGHT") must be normalized and enforced in inventory & lifetime locks.
	cfg := sponsors.DefaultConfig()
	cfg.MaxGridSlots = 1
	now := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	cfg.Now = func() time.Time { return now }
	svc, err := sponsors.NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	g1 := sponsors.NewCreateBooking(sponsors.Placement("GRID"), sponsors.DurationMonth, "GridA", "First", "https://a.dev")
	g1.ExternalID = "grid_upper_1"
	createdG1, err := svc.CreatePendingBooking(ctx, g1)
	if err != nil {
		t.Fatalf("CreatePendingBooking GRID: %v", err)
	}
	if createdG1.Placement != string(sponsors.PlacementGrid) {
		t.Fatalf("expected canonical placement %q, got %q", sponsors.PlacementGrid, createdG1.Placement)
	}
	if _, err := svc.ActivatePaid(ctx, "grid_upper_1", "ord_u1", 5000); err != nil {
		t.Fatalf("ActivatePaid grid_upper_1: %v", err)
	}
	// Grid is now full (1/1) -> creating another GRID booking must fail fast with ErrGridCapacityFull.
	g2 := sponsors.NewCreateBooking(sponsors.Placement(" Grid "), sponsors.DurationMonth, "GridB", "Second", "https://b.dev")
	g2.ExternalID = "grid_upper_2"
	if _, err := svc.CreatePendingBooking(ctx, g2); !errors.Is(err, sponsors.ErrGridCapacityFull) {
		t.Fatalf("expected ErrGridCapacityFull for non-canonical placement, got %v", err)
	}

	// Same for SPOTLIGHT lifetime lock.
	s1 := sponsors.NewCreateBooking(sponsors.Placement("SPOTLIGHT"), sponsors.DurationLifetime, "SpotA", "Forever", "https://spot.dev")
	s1.ExternalID = "spot_upper_1"
	if _, err := svc.CreatePendingBooking(ctx, s1); err != nil {
		t.Fatalf("CreatePendingBooking SPOTLIGHT: %v", err)
	}
	if _, err := svc.ActivatePaid(ctx, "spot_upper_1", "ord_s1", 50000); err != nil {
		t.Fatalf("ActivatePaid spot_upper_1: %v", err)
	}
	s2 := sponsors.NewCreateBooking(sponsors.Placement("Spotlight"), sponsors.DurationDay, "SpotB", "Blocked", "https://spot2.dev")
	if _, err := svc.CreatePendingBooking(ctx, s2); !errors.Is(err, sponsors.ErrSpotlightLifetimeTaken) {
		t.Fatalf("expected ErrSpotlightLifetimeTaken for non-canonical placement, got %v", err)
	}

	// 2. PruneStalePending must reject overflowing olderThanSecs rather than wrapping to a future cutoff.
	if _, err := svc.PruneStalePending(ctx, 18_446_744_073); !errors.Is(err, sponsors.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on duration overflow, got %v", err)
	}

	// 3. ParsePendingSponsorChangesJSON must reject trailing JSON values or garbage.
	for _, trailing := range []string{
		`{"name":"Acme","description":"Valid description","url":"https://acme.dev"} {"extra":true}`,
		`{"name":"Acme","description":"Valid description","url":"https://acme.dev"} GARBAGE`,
	} {
		if _, err := sponsors.ParsePendingSponsorChangesJSON(trailing, ""); !errors.Is(err, sponsors.ErrInvalidInput) {
			t.Fatalf("expected ErrInvalidInput for trailing payload %q, got %v", trailing, err)
		}
	}

	// 4. MemoryStore.CreatePending must enforce uniqueness on pre-set PolarCheckoutID / PolarOrderID.
	st := sponsors.NewMemoryStore()
	chkID := "chk_dup"
	ordID := "ord_dup"
	if _, err := st.CreatePending(ctx, sponsors.Sponsor{ExternalID: "dup_1", PolarCheckoutID: &chkID, PolarOrderID: &ordID}); err != nil {
		t.Fatalf("first CreatePending: %v", err)
	}
	if _, err := st.CreatePending(ctx, sponsors.Sponsor{ExternalID: "dup_2", PolarCheckoutID: &chkID}); !errors.Is(err, sponsors.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate PolarCheckoutID, got %v", err)
	}
	if _, err := st.CreatePending(ctx, sponsors.Sponsor{ExternalID: "dup_3", PolarOrderID: &ordID}); !errors.Is(err, sponsors.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate PolarOrderID, got %v", err)
	}

	// 5. Single-flight remote feed fetch must not fail concurrent waiters when the leader cancels early.
	unblock := make(chan struct{})
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-unblock
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sponsors":[{"id":"s1","name":"Acme","tagline":"Tools","url":"https://acme.dev"}]}`))
	}))
	defer srv.Close()

	fCfg := sponsors.DefaultConfig()
	fCfg.RemoteFeedURL = srv.URL
	fCfg.AllowInsecureRemoteFeed = true
	fSvc, err := sponsors.NewService(fCfg)
	if err != nil {
		t.Fatalf("NewService feed: %v", err)
	}

	leaderCtx, cancelLeader := context.WithCancel(ctx)
	leaderErrCh := make(chan error, 1)
	go func() {
		_, err := fSvc.FetchRemoteFeed(leaderCtx)
		leaderErrCh <- err
	}()
	<-started

	waiterDone := make(chan struct{})
	var waiterItems []sponsors.RemoteSponsor
	var waiterErr error
	go func() {
		defer close(waiterDone)
		waiterItems, waiterErr = fSvc.FetchRemoteFeed(ctx)
	}()

	// Let waiter join the flight, then cancel leader before upstream finishes.
	time.Sleep(20 * time.Millisecond)
	cancelLeader()
	if err := <-leaderErrCh; !errors.Is(err, sponsors.ErrRemoteFeed) {
		t.Fatalf("expected canceled leader to get ErrRemoteFeed, got %v", err)
	}

	close(unblock)
	<-waiterDone
	if waiterErr != nil || len(waiterItems) != 1 || waiterItems[0].ID != "s1" {
		t.Fatalf("waiter must succeed despite leader cancel: items=%+v err=%v", waiterItems, waiterErr)
	}
}
