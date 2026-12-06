package sponsors

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	MinCustomDurationDays = 1
	MaxCustomDurationDays = 3650
	MinWeight             = 1
	MaxWeight             = 100
)

// Placement represents the inventory slot type for a sponsorship booking.
type Placement string

const (
	PlacementSpotlight Placement = "spotlight"
	PlacementGrid      Placement = "grid"
)

// ParsePlacement parses a case-insensitive placement string.
func ParsePlacement(raw string) (Placement, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "spotlight":
		return PlacementSpotlight, true
	case "grid":
		return PlacementGrid, true
	default:
		return "", false
	}
}

// Duration represents the duration tier for a sponsorship booking.
// Built-in tiers use fixed day counts (Day=1, Week=7, Month=30, Quarter=90, HalfYear=182, Year=365);
// Lifetime carries nil duration days; Custom supports 1..=3650 days.
type Duration struct {
	Kind       string
	CustomDays int
}

var (
	DurationDay      = Duration{Kind: "day"}
	DurationWeek     = Duration{Kind: "week"}
	DurationMonth    = Duration{Kind: "month"}
	DurationQuarter  = Duration{Kind: "quarter"}
	DurationHalfYear = Duration{Kind: "half_year"}
	DurationYear     = Duration{Kind: "year"}
	DurationLifetime = Duration{Kind: "lifetime"}
)

// CustomDuration creates a custom duration of N days (validated to 1..=3650).
func CustomDuration(days int) Duration {
	return Duration{Kind: "custom", CustomDays: days}
}

// String returns the canonical duration label ("day", "week", ..., "lifetime", "custom").
func (d Duration) String() string {
	return d.Kind
}

// IsLifetime reports whether this duration is the lifetime tier.
func (d Duration) IsLifetime() bool {
	return d.Kind == "lifetime"
}

// Days returns the fixed day count for this duration, or nil for Lifetime.
func (d Duration) Days() (*int, error) {
	var n int
	switch d.Kind {
	case "day":
		n = 1
	case "week":
		n = 7
	case "month":
		n = 30
	case "quarter":
		n = 90
	case "half_year":
		n = 182
	case "year":
		n = 365
	case "lifetime":
		return nil, nil
	case "custom":
		if d.CustomDays < MinCustomDurationDays || d.CustomDays > MaxCustomDurationDays {
			return nil, fmt.Errorf("custom duration_days must be between %d and %d", MinCustomDurationDays, MaxCustomDurationDays)
		}
		n = d.CustomDays
	default:
		return nil, fmt.Errorf("unsupported sponsor duration %q", d.Kind)
	}
	return &n, nil
}

// ParseDuration parses a stored duration label and optional day count, verifying consistency.
func ParseDuration(raw string, durationDays *int) (Duration, error) {
	var parsed Duration
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "day":
		parsed = DurationDay
	case "week":
		parsed = DurationWeek
	case "month":
		parsed = DurationMonth
	case "quarter":
		parsed = DurationQuarter
	case "half_year":
		parsed = DurationHalfYear
	case "year":
		parsed = DurationYear
	case "lifetime":
		parsed = DurationLifetime
	case "custom":
		if durationDays == nil {
			return Duration{}, fmt.Errorf("custom duration requires duration_days")
		}
		dur := CustomDuration(*durationDays)
		if _, err := dur.Days(); err != nil {
			return Duration{}, err
		}
		return dur, nil
	default:
		return Duration{}, fmt.Errorf("unsupported sponsor duration %q", raw)
	}

	expected, err := parsed.Days()
	if err != nil {
		return Duration{}, err
	}
	if parsed.IsLifetime() {
		if durationDays != nil {
			return Duration{}, fmt.Errorf("lifetime duration must have duration_days = nil")
		}
		return parsed, nil
	}
	if durationDays != nil && expected != nil && *durationDays != *expected {
		return Duration{}, fmt.Errorf("duration %q expects %d days, found %d", parsed.Kind, *expected, *durationDays)
	}
	return parsed, nil
}

// Status is the lifecycle state of a sponsorship booking.
type Status string

const (
	StatusPending        Status = "pending"
	StatusActive         Status = "active"
	StatusExpired        Status = "expired"
	StatusCanceled       Status = "canceled"
	StatusRejected       Status = "rejected"
	StatusRefundRequired Status = "refund_required"
)

// ParseStatus parses a case-insensitive sponsor status string.
func ParseStatus(raw string) (Status, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "pending":
		return StatusPending, true
	case "active":
		return StatusActive, true
	case "expired":
		return StatusExpired, true
	case "canceled":
		return StatusCanceled, true
	case "rejected":
		return StatusRejected, true
	case "refund_required":
		return StatusRefundRequired, true
	default:
		return "", false
	}
}

// Sponsor represents a stored sponsorship booking record.
// Note: contains internal owner and billing fields; expose SponsorView at public response boundaries.
type Sponsor struct {
	ID                  int64     `json:"id"`
	ExternalID          string    `json:"external_id"`
	Placement           string    `json:"placement"`
	Duration            string    `json:"duration"`
	DurationDays        *int      `json:"duration_days,omitempty"`
	Status              string    `json:"status"`
	Name                string    `json:"name"`
	Tagline             string    `json:"tagline"`
	URL                 string    `json:"url"`
	LogoURL             *string   `json:"logo_url,omitempty"`
	Badge               *string   `json:"badge,omitempty"`
	OwnerEmail          *string   `json:"owner_email,omitempty"`
	OwnerUserID         *string   `json:"owner_user_id,omitempty"`
	PolarCheckoutID     *string   `json:"polar_checkout_id,omitempty"`
	PolarOrderID        *string   `json:"polar_order_id,omitempty"`
	ExpectedAmountCents *int64    `json:"expected_amount_cents,omitempty"`
	PaidAmountCents     *int64    `json:"paid_amount_cents,omitempty"`
	Weight              int       `json:"weight"`
	StartsAt            *int64    `json:"starts_at,omitempty"`
	EndsAt              *int64    `json:"ends_at,omitempty"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// ParsedPlacement returns the parsed Placement enum and ok flag.
func (s Sponsor) ParsedPlacement() (Placement, bool) {
	return ParsePlacement(s.Placement)
}

// ParsedStatus returns the parsed Status enum and ok flag.
func (s Sponsor) ParsedStatus() (Status, bool) {
	return ParseStatus(s.Status)
}

// ParsedDuration parses and validates the booking's duration tier and day count.
func (s Sponsor) ParsedDuration() (Duration, error) {
	return ParseDuration(s.Duration, s.DurationDays)
}

// IsLifetime reports strictly whether this booking's duration tier is lifetime.
func (s Sponsor) IsLifetime() bool {
	return s.Duration == DurationLifetime.Kind
}

// Clone returns a deep copy of the Sponsor record.
func (s Sponsor) Clone() Sponsor {
	cp := s
	cp.DurationDays = cloneIntPtr(s.DurationDays)
	cp.LogoURL = cloneStringPtr(s.LogoURL)
	cp.Badge = cloneStringPtr(s.Badge)
	cp.OwnerEmail = cloneStringPtr(s.OwnerEmail)
	cp.OwnerUserID = cloneStringPtr(s.OwnerUserID)
	cp.PolarCheckoutID = cloneStringPtr(s.PolarCheckoutID)
	cp.PolarOrderID = cloneStringPtr(s.PolarOrderID)
	cp.ExpectedAmountCents = cloneInt64Ptr(s.ExpectedAmountCents)
	cp.PaidAmountCents = cloneInt64Ptr(s.PaidAmountCents)
	cp.StartsAt = cloneInt64Ptr(s.StartsAt)
	cp.EndsAt = cloneInt64Ptr(s.EndsAt)
	return cp
}

// CreateBooking is the input payload for creating a new pending sponsorship booking.
type CreateBooking struct {
	ExternalID          string
	Placement           Placement
	Duration            Duration
	Name                string
	Tagline             string
	URL                 string
	LogoURL             string
	Badge               string
	OwnerEmail          string
	OwnerUserID         string
	ExpectedAmountCents *int64
	Weight              int
}

// NewCreateBooking constructs a CreateBooking with default Weight=1.
func NewCreateBooking(placement Placement, duration Duration, name, tagline, targetURL string) CreateBooking {
	return CreateBooking{
		Placement: placement,
		Duration:  duration,
		Name:      name,
		Tagline:   tagline,
		URL:       targetURL,
		Weight:    1,
	}
}

// SpotlightAvailability reports the current FIFO spotlight queue state.
type SpotlightAvailability struct {
	LifetimeTaken bool   `json:"lifetime_taken"`
	NextFreeAt    *int64 `json:"next_free_at,omitempty"`
	QueuedCount   int    `json:"queued_count"`
}

// GridAvailability reports the current fixed-capacity grid inventory state.
type GridAvailability struct {
	ActiveCount    int  `json:"active_count"`
	MaxSlots       int  `json:"max_slots"`
	RemainingSlots int  `json:"remaining_slots"`
	IsFull         bool `json:"is_full"`
}

// HouseSponsor is a server-defined fallback ad used to fill empty spotlight or grid slots.
// Unlike untrusted paid bookings and remote feeds, HouseSponsors may use safe root-relative links
// (e.g. /advertise) and root-relative asset paths (e.g. /sponsors/house.png).
type HouseSponsor struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Tagline   string     `json:"tagline"`
	URL       string     `json:"url"`
	LogoURL   string     `json:"logo_url,omitempty"`
	Badge     string     `json:"badge,omitempty"`
	Placement *Placement `json:"placement,omitempty"`
	Weight    int        `json:"weight"`
}

// NewHouseSponsor creates a general house fallback eligible for either spotlight or grid slots.
func NewHouseSponsor(id, name, tagline, targetURL string) HouseSponsor {
	return HouseSponsor{
		ID:      id,
		Name:    name,
		Tagline: tagline,
		URL:     targetURL,
		Weight:  1,
	}
}

// NewGridHouseSponsor creates a house fallback restricted to grid slots.
func NewGridHouseSponsor(id, name, tagline, targetURL string) HouseSponsor {
	p := PlacementGrid
	h := NewHouseSponsor(id, name, tagline, targetURL)
	h.Placement = &p
	return h
}

// NewSpotlightHouseSponsor creates a house fallback restricted to the spotlight slot.
func NewSpotlightHouseSponsor(id, name, tagline, targetURL string) HouseSponsor {
	p := PlacementSpotlight
	h := NewHouseSponsor(id, name, tagline, targetURL)
	h.Placement = &p
	return h
}

// SponsorView is the public view model returned by Service.ActiveSlots.
// Callers rendering into HTML must still apply output escaping and rel="sponsored noopener noreferrer".
type SponsorView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Tagline   string    `json:"tagline"`
	URL       string    `json:"url"`
	LogoURL   *string   `json:"logo_url,omitempty"`
	Badge     *string   `json:"badge,omitempty"`
	Placement Placement `json:"placement"`
	Weight    int       `json:"weight"`
	IsHouse   bool      `json:"is_house"`
}

// ActiveSponsors is the resolved live sponsor inventory for the current UTC day.
type ActiveSponsors struct {
	Spotlight *SponsorView  `json:"spotlight"`
	Grid      []SponsorView `json:"grid"`
	UTCDay    int64         `json:"utc_day"`
}

// RemoteSponsor represents a normalized sponsor entry fetched from a remote JSON feed.
// Returned items carry untagged canonical https:// URLs; RefTag is applied at render time in ActiveSlots.
type RemoteSponsor struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Tagline   string  `json:"tagline"`
	URL       string  `json:"url"`
	LogoURL   *string `json:"logo_url,omitempty"`
	Badge     *string `json:"badge,omitempty"`
	Placement *string `json:"placement,omitempty"`
	Weight    int     `json:"weight"`
}

// NewRemoteSponsor constructs a RemoteSponsor programmatically with Weight=1.
func NewRemoteSponsor(id, name, tagline, targetURL string) RemoteSponsor {
	return RemoteSponsor{
		ID:      id,
		Name:    name,
		Tagline: tagline,
		URL:     targetURL,
		Weight:  1,
	}
}

// ToHouseSponsor converts a RemoteSponsor into a HouseSponsor suitable for Service.ActiveSlots.
func (r RemoteSponsor) ToHouseSponsor() HouseSponsor {
	h := NewHouseSponsor(r.ID, r.Name, r.Tagline, r.URL)
	if r.LogoURL != nil {
		h.LogoURL = *r.LogoURL
	}
	if r.Badge != nil {
		h.Badge = *r.Badge
	}
	if r.Placement != nil {
		if p, ok := ParsePlacement(*r.Placement); ok {
			h.Placement = &p
		}
	}
	h.Weight = clampWeight(r.Weight)
	return h
}

// UnmarshalJSON supports flexible remote feed field aliases matching laravel-rust-sponsors:
// tagline/description, url/href/link, logo_url/imageUrl/image_url/logo, placement/tier.
func (r *RemoteSponsor) UnmarshalJSON(data []byte) error {
	type rawRemote struct {
		ID          string  `json:"id"`
		Name        string  `json:"name"`
		Tagline     *string `json:"tagline"`
		Description *string `json:"description"`
		URL         *string `json:"url"`
		Href        *string `json:"href"`
		Link        *string `json:"link"`
		LogoURL     *string `json:"logo_url"`
		ImageURL    *string `json:"imageUrl"`
		ImageURLSnk *string `json:"image_url"`
		Logo        *string `json:"logo"`
		Badge       *string `json:"badge"`
		Placement   *string `json:"placement"`
		Tier        *string `json:"tier"`
		Weight      *int    `json:"weight"`
	}
	var raw rawRemote
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	urlVal := firstNonNilString(raw.URL, raw.Href, raw.Link)
	if raw.Name == "" || urlVal == nil || *urlVal == "" {
		return fmt.Errorf("remote sponsor requires name and url")
	}
	r.ID = raw.ID
	r.Name = raw.Name
	if s := firstNonNilString(raw.Tagline, raw.Description); s != nil {
		r.Tagline = *s
	} else {
		r.Tagline = ""
	}
	r.URL = *urlVal
	r.LogoURL = firstNonNilString(raw.LogoURL, raw.ImageURL, raw.ImageURLSnk, raw.Logo)
	r.Badge = raw.Badge
	r.Placement = firstNonNilString(raw.Placement, raw.Tier)
	if raw.Weight != nil {
		r.Weight = *raw.Weight
	} else {
		r.Weight = 1
	}
	return nil
}

func firstNonNilString(ptrs ...*string) *string {
	for _, p := range ptrs {
		if p != nil {
			cp := *p
			return &cp
		}
	}
	return nil
}

func clampWeight(w int) int {
	if w < MinWeight {
		return MinWeight
	}
	if w > MaxWeight {
		return MaxWeight
	}
	return w
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
