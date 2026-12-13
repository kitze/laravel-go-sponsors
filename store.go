package sponsors

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

const secondsPerDay int64 = 86_400

// CreativeUpdate holds sponsor-editable creative fields updated during post-checkout ad setup.
type CreativeUpdate struct {
	Name    string
	Tagline string
	URL     string
	LogoURL *string
	Badge   *string
}

// CreativeUpdater is an optional Store capability for self-serve ad creative updates.
type CreativeUpdater interface {
	UpdateCreative(ctx context.Context, externalID string, update CreativeUpdate, now time.Time) (Sponsor, error)
}

// Store defines the persistence and atomic inventory locking contract for sponsorship bookings.
// Implementations must serialize concurrent spotlight and grid activations per placement.
type Store interface {
	CreatePending(ctx context.Context, record Sponsor) (Sponsor, error)
	AttachCheckoutID(ctx context.Context, externalID, polarCheckoutID string, now time.Time) error
	ActivatePaid(ctx context.Context, externalID, polarOrderID string, paidAmountCents int64, maxGridSlots int, now time.Time) (Sponsor, error)
	ActivateComplimentary(ctx context.Context, externalID string, maxGridSlots int, now time.Time) (Sponsor, error)
	CancelBooking(ctx context.Context, externalID string, now time.Time) (Sponsor, error)
	RejectPending(ctx context.Context, externalID string, now time.Time) (Sponsor, error)
	MarkRefundRequired(ctx context.Context, externalID string, now time.Time) (Sponsor, error)
	ExpireEnded(ctx context.Context, now time.Time) (int64, error)
	PruneStalePending(ctx context.Context, cutoff, now time.Time) (int64, error)
	SpotlightAvailability(ctx context.Context, now time.Time) (SpotlightAvailability, error)
	GridAvailability(ctx context.Context, maxGridSlots int, now time.Time) (GridAvailability, error)
	ListLiveActive(ctx context.Context, now time.Time) ([]Sponsor, error)
	FindByExternalID(ctx context.Context, externalID string) (*Sponsor, error)
	FindByCheckoutID(ctx context.Context, polarCheckoutID string) (*Sponsor, error)
	FindByOrderID(ctx context.Context, polarOrderID string) (*Sponsor, error)
	ListForOwner(ctx context.Context, ownerUserID string, limit, offset int) ([]Sponsor, error)
}

// MemoryStore is a concurrency-safe in-memory Store that enforces unique constraints,
// atomic FIFO spotlight queuing, single-lifetime spotlight locks, and fixed grid capacity.
type MemoryStore struct {
	mu           sync.Mutex
	nextID       int64
	byID         map[int64]*Sponsor
	byExternalID map[string]int64
	byCheckoutID map[string]int64
	byOrderID    map[string]int64
}

// NewMemoryStore creates an initialized concurrency-safe MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		nextID:       1,
		byID:         make(map[int64]*Sponsor),
		byExternalID: make(map[string]int64),
		byCheckoutID: make(map[string]int64),
		byOrderID:    make(map[string]int64),
	}
}

func (m *MemoryStore) CreatePending(_ context.Context, record Sponsor) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.byExternalID[record.ExternalID]; exists {
		return Sponsor{}, conflictError(fmt.Sprintf("sponsor booking with external_id %q already exists", record.ExternalID))
	}
	if record.PolarCheckoutID != nil && *record.PolarCheckoutID != "" {
		if _, exists := m.byCheckoutID[*record.PolarCheckoutID]; exists {
			return Sponsor{}, conflictError("polar_checkout_id is already attached to another booking")
		}
	}
	if record.PolarOrderID != nil && *record.PolarOrderID != "" {
		if _, exists := m.byOrderID[*record.PolarOrderID]; exists {
			return Sponsor{}, conflictError("polar_order_id is already bound to another booking")
		}
	}

	cp := record.Clone()
	cp.ID = m.nextID
	m.nextID++

	m.byID[cp.ID] = &cp
	m.byExternalID[cp.ExternalID] = cp.ID
	if cp.PolarCheckoutID != nil && *cp.PolarCheckoutID != "" {
		m.byCheckoutID[*cp.PolarCheckoutID] = cp.ID
	}
	if cp.PolarOrderID != nil && *cp.PolarOrderID != "" {
		m.byOrderID[*cp.PolarOrderID] = cp.ID
	}
	return cp.Clone(), nil
}

func (m *MemoryStore) AttachCheckoutID(_ context.Context, externalID, polarCheckoutID string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return notFoundError()
	}
	rec := m.byID[id]

	if existingID, taken := m.byCheckoutID[polarCheckoutID]; taken && existingID != id {
		return conflictError("polar_checkout_id is already attached to another booking")
	}

	if rec.Status != string(StatusPending) {
		return conflictError(fmt.Sprintf("booking %q has status %q and cannot attach a checkout ID", rec.ExternalID, rec.Status))
	}
	if rec.PolarCheckoutID != nil && *rec.PolarCheckoutID != polarCheckoutID {
		return conflictError(fmt.Sprintf("booking %q already has a different polar_checkout_id attached", rec.ExternalID))
	}

	cid := polarCheckoutID
	rec.PolarCheckoutID = &cid
	rec.UpdatedAt = now.UTC()
	m.byCheckoutID[polarCheckoutID] = id
	return nil
}

func (m *MemoryStore) ActivatePaid(_ context.Context, externalID, polarOrderID string, paidAmountCents int64, maxGridSlots int, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowSecs := now.UTC().Unix()

	// 1. Order-to-booking binding check: NEVER return another booking when external_id differs!
	if existingID, ok := m.byOrderID[polarOrderID]; ok {
		existing := m.byID[existingID]
		if existing.ExternalID != externalID {
			return Sponsor{}, conflictError("polar_order_id is already bound to a different booking")
		}
		if existing.Status == string(StatusRefundRequired) {
			if existing.PaidAmountCents != nil && *existing.PaidAmountCents == paidAmountCents {
				return Sponsor{}, refundRequiredError("booking is already marked refund_required for this order")
			}
			return Sponsor{}, conflictError(fmt.Sprintf("polar_order_id replay for booking %q has mismatched paid_amount_cents", existing.ExternalID))
		}
		if isMatchingPaidReplay(existing, polarOrderID, paidAmountCents) {
			return existing.Clone(), nil
		}
		return Sponsor{}, conflictError(fmt.Sprintf("polar_order_id replay for booking %q does not match committed status or payment amount", existing.ExternalID))
	}

	// 2. Look up booking by external_id.
	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	booking := m.byID[id]

	// 3. Check already-active / expired / non-pending bookings.
	if booking.Status == string(StatusActive) {
		if isMatchingPaidReplay(booking, polarOrderID, paidAmountCents) {
			return booking.Clone(), nil
		}
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q is already active under a different order", booking.ExternalID))
	}
	if isMatchingPaidReplay(booking, polarOrderID, paidAmountCents) {
		return booking.Clone(), nil
	}
	if booking.Status != string(StatusPending) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
	}

	// 4. Verify paid amount against expected_amount_cents when configured.
	if booking.ExpectedAmountCents != nil && paidAmountCents < *booking.ExpectedAmountCents {
		return Sponsor{}, underpaymentError(*booking.ExpectedAmountCents, paidAmountCents)
	}

	// 5. Parse placement and duration strictly.
	placement, ok := booking.ParsedPlacement()
	if !ok {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has unsupported placement %q", booking.ExternalID, booking.Placement))
	}
	dur, err := booking.ParsedDuration()
	if err != nil {
		return Sponsor{}, conflictError(err.Error())
	}
	durDays, err := dur.Days()
	if err != nil {
		return Sponsor{}, conflictError(err.Error())
	}

	// 6. Check inventory capacity / FIFO queue under the exclusive lock.
	var startsAt int64
	switch placement {
	case PlacementSpotlight:
		start, lifetimeTaken := m.computeSpotlightStartLocked(nowSecs)
		if lifetimeTaken {
			oid := polarOrderID
			paid := paidAmountCents
			booking.Status = string(StatusRefundRequired)
			booking.PolarOrderID = &oid
			booking.PaidAmountCents = &paid
			booking.UpdatedAt = now.UTC()
			m.byOrderID[polarOrderID] = booking.ID
			return Sponsor{}, refundRequiredError("spotlight slot is permanently claimed by a lifetime sponsor")
		}
		startsAt = start
	case PlacementGrid:
		if m.countActiveGridLocked(nowSecs) >= maxGridSlots {
			oid := polarOrderID
			paid := paidAmountCents
			booking.Status = string(StatusRefundRequired)
			booking.PolarOrderID = &oid
			booking.PaidAmountCents = &paid
			booking.UpdatedAt = now.UTC()
			m.byOrderID[polarOrderID] = booking.ID
			return Sponsor{}, refundRequiredError("all grid sponsor slots are currently full")
		}
		startsAt = nowSecs
	}

	var endsAt *int64
	if !dur.IsLifetime() && durDays != nil {
		e := startsAt + int64(*durDays)*secondsPerDay
		endsAt = &e
	}

	oid := polarOrderID
	paid := paidAmountCents
	s := startsAt
	booking.Status = string(StatusActive)
	booking.StartsAt = &s
	booking.EndsAt = endsAt
	booking.PolarOrderID = &oid
	booking.PaidAmountCents = &paid
	booking.UpdatedAt = now.UTC()
	m.byOrderID[polarOrderID] = booking.ID

	return booking.Clone(), nil
}

func (m *MemoryStore) ActivateComplimentary(_ context.Context, externalID string, maxGridSlots int, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowSecs := now.UTC().Unix()
	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	booking := m.byID[id]

	if isActiveComplimentary(booking) {
		return booking.Clone(), nil
	}
	if booking.Status == string(StatusActive) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q is already active as a paid booking", booking.ExternalID))
	}
	if booking.Status != string(StatusPending) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
	}

	placement, ok := booking.ParsedPlacement()
	if !ok {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has unsupported placement %q", booking.ExternalID, booking.Placement))
	}
	dur, err := booking.ParsedDuration()
	if err != nil {
		return Sponsor{}, conflictError(err.Error())
	}
	durDays, err := dur.Days()
	if err != nil {
		return Sponsor{}, conflictError(err.Error())
	}

	var startsAt int64
	switch placement {
	case PlacementSpotlight:
		start, lifetimeTaken := m.computeSpotlightStartLocked(nowSecs)
		if lifetimeTaken {
			return Sponsor{}, spotlightLifetimeTakenError()
		}
		startsAt = start
	case PlacementGrid:
		if m.countActiveGridLocked(nowSecs) >= maxGridSlots {
			return Sponsor{}, gridCapacityFullError()
		}
		startsAt = nowSecs
	}

	var endsAt *int64
	if !dur.IsLifetime() && durDays != nil {
		e := startsAt + int64(*durDays)*secondsPerDay
		endsAt = &e
	}

	s := startsAt
	booking.Status = string(StatusActive)
	booking.StartsAt = &s
	booking.EndsAt = endsAt
	booking.UpdatedAt = now.UTC()
	return booking.Clone(), nil
}

func (m *MemoryStore) CancelBooking(_ context.Context, externalID string, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	rec := m.byID[id]
	if rec.Status == string(StatusCanceled) {
		return rec.Clone(), nil
	}
	if rec.Status != string(StatusPending) && rec.Status != string(StatusActive) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot be canceled", rec.ExternalID, rec.Status))
	}
	rec.Status = string(StatusCanceled)
	rec.UpdatedAt = now.UTC()
	return rec.Clone(), nil
}

func (m *MemoryStore) RejectPending(_ context.Context, externalID string, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	rec := m.byID[id]
	if rec.Status == string(StatusRejected) {
		return rec.Clone(), nil
	}
	if rec.Status != string(StatusPending) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot be rejected", rec.ExternalID, rec.Status))
	}
	rec.Status = string(StatusRejected)
	rec.UpdatedAt = now.UTC()
	return rec.Clone(), nil
}

func (m *MemoryStore) MarkRefundRequired(_ context.Context, externalID string, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	rec := m.byID[id]
	if rec.Status == string(StatusRefundRequired) {
		return rec.Clone(), nil
	}
	if rec.Status != string(StatusPending) && rec.Status != string(StatusActive) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot be marked refund_required", rec.ExternalID, rec.Status))
	}
	rec.Status = string(StatusRefundRequired)
	rec.UpdatedAt = now.UTC()
	return rec.Clone(), nil
}

func (m *MemoryStore) ExpireEnded(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowSecs := now.UTC().Unix()
	var count int64
	for _, rec := range m.byID {
		if rec.Status == string(StatusActive) && !rec.IsLifetime() && rec.EndsAt != nil && *rec.EndsAt <= nowSecs {
			rec.Status = string(StatusExpired)
			rec.UpdatedAt = now.UTC()
			count++
		}
	}
	return count, nil
}

func (m *MemoryStore) PruneStalePending(_ context.Context, cutoff, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var count int64
	for _, rec := range m.byID {
		if rec.Status == string(StatusPending) && !rec.CreatedAt.After(cutoff) {
			rec.Status = string(StatusExpired)
			rec.UpdatedAt = now.UTC()
			count++
		}
	}
	return count, nil
}

func (m *MemoryStore) SpotlightAvailability(_ context.Context, now time.Time) (SpotlightAvailability, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowSecs := now.UTC().Unix()
	queuedCount := 0
	lifetimeTaken := false
	var maxEnd *int64

	for _, rec := range m.byID {
		p, ok := rec.ParsedPlacement()
		if rec.Status != string(StatusActive) || !ok || p != PlacementSpotlight {
			continue
		}
		if rec.IsLifetime() {
			queuedCount++
			lifetimeTaken = true
			continue
		}
		if rec.EndsAt != nil && *rec.EndsAt > nowSecs {
			queuedCount++
			end := *rec.EndsAt
			if maxEnd == nil || end > *maxEnd {
				e := end
				maxEnd = &e
			}
		}
	}

	var nextFree *int64
	if !lifetimeTaken {
		nextFree = maxEnd
	}
	return SpotlightAvailability{
		LifetimeTaken: lifetimeTaken,
		NextFreeAt:    nextFree,
		QueuedCount:   queuedCount,
	}, nil
}

func (m *MemoryStore) GridAvailability(_ context.Context, maxGridSlots int, now time.Time) (GridAvailability, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	activeCount := m.countActiveGridLocked(now.UTC().Unix())
	remaining := maxGridSlots - activeCount
	if remaining < 0 {
		remaining = 0
	}
	return GridAvailability{
		ActiveCount:    activeCount,
		MaxSlots:       maxGridSlots,
		RemainingSlots: remaining,
		IsFull:         activeCount >= maxGridSlots,
	}, nil
}

func (m *MemoryStore) ListLiveActive(_ context.Context, now time.Time) ([]Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	nowSecs := now.UTC().Unix()
	out := make([]Sponsor, 0)
	for _, rec := range m.byID {
		if rec.Status != string(StatusActive) || rec.StartsAt == nil || *rec.StartsAt > nowSecs {
			continue
		}
		if !rec.IsLifetime() && (rec.EndsAt == nil || *rec.EndsAt <= nowSecs) {
			continue
		}
		out = append(out, rec.Clone())
	}

	sort.Slice(out, func(i, j int) bool {
		si, sj := *out[i].StartsAt, *out[j].StartsAt
		if si != sj {
			return si < sj
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryStore) FindByExternalID(_ context.Context, externalID string) (*Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return nil, nil
	}
	cp := m.byID[id].Clone()
	return &cp, nil
}

func (m *MemoryStore) FindByCheckoutID(_ context.Context, polarCheckoutID string) (*Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byCheckoutID[polarCheckoutID]
	if !ok {
		return nil, nil
	}
	cp := m.byID[id].Clone()
	return &cp, nil
}

func (m *MemoryStore) FindByOrderID(_ context.Context, polarOrderID string) (*Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byOrderID[polarOrderID]
	if !ok {
		return nil, nil
	}
	cp := m.byID[id].Clone()
	return &cp, nil
}

func (m *MemoryStore) ListForOwner(_ context.Context, ownerUserID string, limit, offset int) ([]Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	matches := make([]Sponsor, 0)
	for _, rec := range m.byID {
		if rec.OwnerUserID != nil && *rec.OwnerUserID == ownerUserID {
			matches = append(matches, rec.Clone())
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if !matches[i].CreatedAt.Equal(matches[j].CreatedAt) {
			return matches[i].CreatedAt.After(matches[j].CreatedAt)
		}
		return matches[i].ID > matches[j].ID
	})

	if offset >= len(matches) {
		return []Sponsor{}, nil
	}
	end := offset + limit
	if end > len(matches) {
		end = len(matches)
	}
	return matches[offset:end], nil
}

func (m *MemoryStore) UpdateCreative(_ context.Context, externalID string, update CreativeUpdate, now time.Time) (Sponsor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	id, ok := m.byExternalID[externalID]
	if !ok {
		return Sponsor{}, notFoundError()
	}
	rec := m.byID[id]
	if !canUpdateCreativeStatus(rec.Status) {
		return Sponsor{}, conflictError(fmt.Sprintf("booking %q has status %q and cannot update creative", rec.ExternalID, rec.Status))
	}
	rec.Name = update.Name
	rec.Tagline = update.Tagline
	rec.URL = update.URL
	rec.LogoURL = cloneStringPtr(update.LogoURL)
	rec.Badge = cloneStringPtr(update.Badge)
	rec.UpdatedAt = now.UTC()
	return rec.Clone(), nil
}

func (m *MemoryStore) computeSpotlightStartLocked(nowSecs int64) (start int64, lifetimeTaken bool) {
	var maxEnd *int64
	for _, rec := range m.byID {
		p, ok := rec.ParsedPlacement()
		if rec.Status != string(StatusActive) || !ok || p != PlacementSpotlight {
			continue
		}
		if rec.IsLifetime() {
			return 0, true
		}
		if rec.EndsAt != nil && *rec.EndsAt > nowSecs {
			end := *rec.EndsAt
			if maxEnd == nil || end > *maxEnd {
				e := end
				maxEnd = &e
			}
		}
	}
	if maxEnd == nil || *maxEnd < nowSecs {
		return nowSecs, false
	}
	return *maxEnd, false
}

func (m *MemoryStore) countActiveGridLocked(nowSecs int64) int {
	count := 0
	for _, rec := range m.byID {
		p, ok := rec.ParsedPlacement()
		if rec.Status != string(StatusActive) || !ok || p != PlacementGrid {
			continue
		}
		if rec.IsLifetime() || (rec.EndsAt != nil && *rec.EndsAt > nowSecs) {
			count++
		}
	}
	return count
}

func isActiveComplimentary(booking *Sponsor) bool {
	return booking != nil &&
		booking.Status == string(StatusActive) &&
		booking.PolarOrderID == nil &&
		booking.PaidAmountCents == nil
}

func isMatchingPaidReplay(booking *Sponsor, orderID string, paidAmountCents int64) bool {
	if booking == nil {
		return false
	}
	status, ok := booking.ParsedStatus()
	if !ok || (status != StatusActive && status != StatusExpired) {
		return false
	}
	return booking.PolarOrderID != nil && *booking.PolarOrderID == orderID &&
		booking.PaidAmountCents != nil && *booking.PaidAmountCents == paidAmountCents
}
