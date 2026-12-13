package sponsors

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.laravel.com/db"
)

// SQLStore persists sponsorship bookings in SQL (`sponsors` + `sponsor_inventory_locks`)
// using Laravel for Go's database connection (`go.laravel.com/db`), supporting both SQLite and PostgreSQL.
type SQLStore struct{}

// NewSQLStore returns a SQL-backed Store + CreativeUpdater compatible with the standard sponsors migration.
func NewSQLStore() *SQLStore { return &SQLStore{} }

type sponsorSQLRow struct {
	ID                  int64     `db:"id"`
	ExternalID          string    `db:"external_id"`
	Placement           string    `db:"placement"`
	Duration            string    `db:"duration"`
	DurationDays        *int      `db:"duration_days"`
	Status              string    `db:"status"`
	Name                string    `db:"name"`
	Tagline             string    `db:"tagline"`
	URL                 string    `db:"url"`
	LogoURL             *string   `db:"logo_url"`
	Badge               *string   `db:"badge"`
	OwnerEmail          *string   `db:"owner_email"`
	OwnerUserID         *string   `db:"owner_user_id"`
	PolarCheckoutID     *string   `db:"polar_checkout_id"`
	PolarOrderID        *string   `db:"polar_order_id"`
	ExpectedAmountCents *int64    `db:"expected_amount_cents"`
	PaidAmountCents     *int64    `db:"paid_amount_cents"`
	Weight              int       `db:"weight"`
	StartsAt            *int64    `db:"starts_at"`
	EndsAt              *int64    `db:"ends_at"`
	CreatedAt           time.Time `db:"created_at"`
	UpdatedAt           time.Time `db:"updated_at"`
}

const sponsorSelectCols = `id, external_id, placement, duration, duration_days, status, name, tagline, url,
	logo_url, badge, owner_email, owner_user_id, polar_checkout_id, polar_order_id,
	expected_amount_cents, paid_amount_cents, weight, starts_at, ends_at, created_at, updated_at`

func (r sponsorSQLRow) toSponsor() Sponsor {
	return Sponsor{
		ID:                  r.ID,
		ExternalID:          r.ExternalID,
		Placement:           r.Placement,
		Duration:            r.Duration,
		DurationDays:        cloneIntPtr(r.DurationDays),
		Status:              r.Status,
		Name:                r.Name,
		Tagline:             r.Tagline,
		URL:                 r.URL,
		LogoURL:             cloneStringPtr(r.LogoURL),
		Badge:               cloneStringPtr(r.Badge),
		OwnerEmail:          cloneStringPtr(r.OwnerEmail),
		OwnerUserID:         cloneStringPtr(r.OwnerUserID),
		PolarCheckoutID:     cloneStringPtr(r.PolarCheckoutID),
		PolarOrderID:        cloneStringPtr(r.PolarOrderID),
		ExpectedAmountCents: cloneInt64Ptr(r.ExpectedAmountCents),
		PaidAmountCents:     cloneInt64Ptr(r.PaidAmountCents),
		Weight:              r.Weight,
		StartsAt:            cloneInt64Ptr(r.StartsAt),
		EndsAt:              cloneInt64Ptr(r.EndsAt),
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
	}
}

func (s *SQLStore) CreatePending(ctx context.Context, record Sponsor) (Sponsor, error) {
	id, err := db.SelectOne[int64](ctx,
		`insert into sponsors
		  (external_id, placement, duration, duration_days, status, name, tagline, url,
		   logo_url, badge, owner_email, owner_user_id, polar_checkout_id, polar_order_id,
		   expected_amount_cents, paid_amount_cents, weight, starts_at, ends_at, created_at, updated_at)
		 values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 returning id`,
		record.ExternalID, record.Placement, record.Duration, record.DurationDays, record.Status,
		record.Name, record.Tagline, record.URL, record.LogoURL, record.Badge,
		record.OwnerEmail, record.OwnerUserID, record.PolarCheckoutID, record.PolarOrderID,
		record.ExpectedAmountCents, record.PaidAmountCents, record.Weight,
		record.StartsAt, record.EndsAt, record.CreatedAt.UTC(), record.UpdatedAt.UTC(),
	)
	if err != nil {
		if isSQLUniqueErr(err) {
			return Sponsor{}, conflictError("sponsor booking already exists")
		}
		return Sponsor{}, err
	}
	cp := record.Clone()
	cp.ID = id
	return cp, nil
}

func (s *SQLStore) AttachCheckoutID(ctx context.Context, externalID, polarCheckoutID string, now time.Time) error {
	return db.Transaction(ctx, func(txCtx context.Context) error {
		res, err := db.Exec(txCtx,
			`update sponsors
			 set polar_checkout_id = ?, updated_at = ?
			 where external_id = ?
			   and status = ?
			   and (polar_checkout_id is null or polar_checkout_id = ?)`,
			polarCheckoutID, now.UTC(), externalID, string(StatusPending), polarCheckoutID,
		)
		if err != nil {
			if isSQLUniqueErr(err) {
				return conflictError("polar_checkout_id is already attached to another booking")
			}
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return storageError(err)
		}
		if affected == 1 {
			return nil
		}
		if affected > 1 {
			return storageError(fmt.Errorf("AttachCheckoutID updated %d rows for %q, expected 1", affected, externalID))
		}

		rec, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if rec == nil {
			return notFoundError()
		}
		if rec.Status != string(StatusPending) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot attach a checkout ID", rec.ExternalID, rec.Status))
		}
		if rec.PolarCheckoutID != nil && *rec.PolarCheckoutID != polarCheckoutID {
			return conflictError(fmt.Sprintf("booking %q already has a different polar_checkout_id attached", rec.ExternalID))
		}
		return conflictError(fmt.Sprintf("booking %q changed concurrently while attaching checkout ID", rec.ExternalID))
	})
}

func (s *SQLStore) ActivatePaid(ctx context.Context, externalID, polarOrderID string, paidAmountCents int64, maxGridSlots int, now time.Time) (Sponsor, error) {
	var out Sponsor
	var outcome error
	err := db.Transaction(ctx, func(txCtx context.Context) error {
		nowSecs := now.UTC().Unix()

		if byOrder, err := s.FindByOrderID(txCtx, polarOrderID); err != nil {
			return err
		} else if byOrder != nil {
			if byOrder.ExternalID != externalID {
				return conflictError("polar_order_id is already bound to a different booking")
			}
			if byOrder.Status == string(StatusRefundRequired) {
				if byOrder.PaidAmountCents != nil && *byOrder.PaidAmountCents == paidAmountCents {
					outcome = refundRequiredError("booking is already marked refund_required for this order")
					return nil
				}
				return conflictError("polar_order_id replay has mismatched paid_amount_cents")
			}
			if isMatchingPaidReplay(byOrder, polarOrderID, paidAmountCents) {
				out = *byOrder
				return nil
			}
			return conflictError("polar_order_id replay does not match committed status or payment amount")
		}

		booking, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if booking == nil {
			return notFoundError()
		}
		if booking.Status == string(StatusActive) {
			if isMatchingPaidReplay(booking, polarOrderID, paidAmountCents) {
				out = *booking
				return nil
			}
			return conflictError("booking is already active under a different order")
		}
		if booking.Status != string(StatusPending) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
		}
		if booking.ExpectedAmountCents != nil && paidAmountCents < *booking.ExpectedAmountCents {
			return underpaymentError(*booking.ExpectedAmountCents, paidAmountCents)
		}

		placement, ok := booking.ParsedPlacement()
		if !ok {
			return invalidInputError("invalid placement")
		}
		dur, err := booking.ParsedDuration()
		if err != nil {
			return invalidInputError(err.Error())
		}
		days, err := dur.Days()
		if err != nil {
			return invalidInputError(err.Error())
		}

		if err := s.acquireInventoryLock(txCtx, placement); err != nil {
			return err
		}

		// Re-check order and booking state after acquiring the placement lock so Postgres
		// READ COMMITTED transactions cannot act on a stale pre-lock snapshot.
		if byOrder, err := s.FindByOrderID(txCtx, polarOrderID); err != nil {
			return err
		} else if byOrder != nil {
			if byOrder.ExternalID != externalID {
				return conflictError("polar_order_id is already bound to a different booking")
			}
			if byOrder.Status == string(StatusRefundRequired) {
				if byOrder.PaidAmountCents != nil && *byOrder.PaidAmountCents == paidAmountCents {
					outcome = refundRequiredError("booking is already marked refund_required for this order")
					return nil
				}
				return conflictError("polar_order_id replay has mismatched paid_amount_cents")
			}
			if isMatchingPaidReplay(byOrder, polarOrderID, paidAmountCents) {
				out = *byOrder
				return nil
			}
			return conflictError("polar_order_id replay does not match committed status or payment amount")
		}
		booking, err = s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if booking == nil {
			return notFoundError()
		}
		if booking.Status == string(StatusActive) {
			if isMatchingPaidReplay(booking, polarOrderID, paidAmountCents) {
				out = *booking
				return nil
			}
			return conflictError("booking is already active under a different order")
		}
		if booking.Status != string(StatusPending) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
		}
		if booking.ExpectedAmountCents != nil && paidAmountCents < *booking.ExpectedAmountCents {
			return underpaymentError(*booking.ExpectedAmountCents, paidAmountCents)
		}

		var startsAt int64
		var endsAt *int64

		switch placement {
		case PlacementSpotlight:
			start, lifetimeTaken, err := s.computeSpotlightStart(txCtx, nowSecs)
			if err != nil {
				return err
			}
			if lifetimeTaken {
				res, err := db.Exec(txCtx,
					`update sponsors set status = ?, polar_order_id = ?, paid_amount_cents = ?, updated_at = ? where external_id = ? and status = ?`,
					string(StatusRefundRequired), polarOrderID, paidAmountCents, now.UTC(), externalID, string(StatusPending),
				)
				if err != nil {
					if isSQLUniqueErr(err) {
						return conflictError("polar_order_id is already bound to a different booking")
					}
					return err
				}
				affected, err := res.RowsAffected()
				if err != nil {
					return storageError(err)
				}
				if affected != 1 {
					return conflictError(fmt.Sprintf("booking %q is no longer pending", externalID))
				}
				outcome = refundRequiredError("spotlight lifetime lock already active")
				return nil
			}
			startsAt = start
		case PlacementGrid:
			activeCount, err := s.countActiveGrid(txCtx, nowSecs)
			if err != nil {
				return err
			}
			if maxGridSlots <= 0 || activeCount >= maxGridSlots {
				res, err := db.Exec(txCtx,
					`update sponsors set status = ?, polar_order_id = ?, paid_amount_cents = ?, updated_at = ? where external_id = ? and status = ?`,
					string(StatusRefundRequired), polarOrderID, paidAmountCents, now.UTC(), externalID, string(StatusPending),
				)
				if err != nil {
					if isSQLUniqueErr(err) {
						return conflictError("polar_order_id is already bound to a different booking")
					}
					return err
				}
				affected, err := res.RowsAffected()
				if err != nil {
					return storageError(err)
				}
				if affected != 1 {
					return conflictError(fmt.Sprintf("booking %q is no longer pending", externalID))
				}
				outcome = refundRequiredError("grid capacity is full")
				return nil
			}
			startsAt = nowSecs
		}

		if days != nil {
			e := startsAt + int64(*days)*secondsPerDay
			endsAt = &e
		}

		res, err := db.Exec(txCtx,
			`update sponsors
			 set status = ?, polar_order_id = ?, paid_amount_cents = ?, starts_at = ?, ends_at = ?, updated_at = ?
			 where external_id = ? and status = ?`,
			string(StatusActive), polarOrderID, paidAmountCents, startsAt, endsAt, now.UTC(), externalID, string(StatusPending),
		)
		if err != nil {
			if isSQLUniqueErr(err) {
				return conflictError("polar_order_id is already bound to a different booking")
			}
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return storageError(err)
		}
		if affected != 1 {
			return conflictError(fmt.Sprintf("booking %q is no longer pending", externalID))
		}
		updated, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if updated == nil {
			return notFoundError()
		}
		out = *updated
		return nil
	})
	if err != nil {
		return Sponsor{}, err
	}
	return out, outcome
}

func (s *SQLStore) ActivateComplimentary(ctx context.Context, externalID string, maxGridSlots int, now time.Time) (Sponsor, error) {
	var out Sponsor
	err := db.Transaction(ctx, func(txCtx context.Context) error {
		nowSecs := now.UTC().Unix()
		booking, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if booking == nil {
			return notFoundError()
		}
		if isActiveComplimentary(booking) {
			out = *booking
			return nil
		}
		if booking.Status == string(StatusActive) {
			return conflictError(fmt.Sprintf("booking %q is already active as a paid booking", booking.ExternalID))
		}
		if booking.Status != string(StatusPending) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
		}
		placement, ok := booking.ParsedPlacement()
		if !ok {
			return invalidInputError("invalid placement")
		}
		dur, err := booking.ParsedDuration()
		if err != nil {
			return invalidInputError(err.Error())
		}
		days, err := dur.Days()
		if err != nil {
			return invalidInputError(err.Error())
		}

		if err := s.acquireInventoryLock(txCtx, placement); err != nil {
			return err
		}

		booking, err = s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if booking == nil {
			return notFoundError()
		}
		if isActiveComplimentary(booking) {
			out = *booking
			return nil
		}
		if booking.Status == string(StatusActive) {
			return conflictError(fmt.Sprintf("booking %q is already active as a paid booking", booking.ExternalID))
		}
		if booking.Status != string(StatusPending) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot be activated", booking.ExternalID, booking.Status))
		}

		var startsAt int64
		var endsAt *int64
		switch placement {
		case PlacementSpotlight:
			start, lifetimeTaken, err := s.computeSpotlightStart(txCtx, nowSecs)
			if err != nil {
				return err
			}
			if lifetimeTaken {
				return spotlightLifetimeTakenError()
			}
			startsAt = start
		case PlacementGrid:
			activeCount, err := s.countActiveGrid(txCtx, nowSecs)
			if err != nil {
				return err
			}
			if maxGridSlots <= 0 || activeCount >= maxGridSlots {
				return gridCapacityFullError()
			}
			startsAt = nowSecs
		}
		if days != nil {
			e := startsAt + int64(*days)*secondsPerDay
			endsAt = &e
		}
		res, err := db.Exec(txCtx,
			`update sponsors set status = ?, starts_at = ?, ends_at = ?, updated_at = ? where external_id = ? and status = ?`,
			string(StatusActive), startsAt, endsAt, now.UTC(), externalID, string(StatusPending),
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return storageError(err)
		}
		if affected != 1 {
			return conflictError(fmt.Sprintf("booking %q is no longer pending", externalID))
		}
		updated, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if updated == nil {
			return notFoundError()
		}
		out = *updated
		return nil
	})
	return out, err
}

func (s *SQLStore) acquireInventoryLock(ctx context.Context, placement Placement) error {
	res, err := db.Exec(ctx, `update sponsor_inventory_locks set version = version + 1 where lock_key = ?`, string(placement))
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return storageError(err)
	}
	if affected == 1 {
		return nil
	}
	if affected > 1 {
		return storageError(fmt.Errorf("sponsor_inventory_locks updated %d rows for %q, expected 1", affected, placement))
	}

	insertSQL := `insert into sponsor_inventory_locks (lock_key, version) values (?, 0) on conflict (lock_key) do nothing`
	if conn := db.From(ctx); conn != nil {
		switch conn.Dialect() {
		case db.MySQL, db.MariaDB:
			insertSQL = `insert ignore into sponsor_inventory_locks (lock_key, version) values (?, 0)`
		}
	}
	if _, err := db.Exec(ctx, insertSQL, string(placement)); err != nil {
		return err
	}

	res, err = db.Exec(ctx, `update sponsor_inventory_locks set version = version + 1 where lock_key = ?`, string(placement))
	if err != nil {
		return err
	}
	affected, err = res.RowsAffected()
	if err != nil {
		return storageError(err)
	}
	if affected != 1 {
		return storageError(fmt.Errorf("failed to acquire sponsor_inventory_locks row for %q (affected=%d)", placement, affected))
	}
	return nil
}

func (s *SQLStore) UpdateCreative(ctx context.Context, externalID string, update CreativeUpdate, now time.Time) (Sponsor, error) {
	var out Sponsor
	err := db.Transaction(ctx, func(txCtx context.Context) error {
		rec, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if rec == nil {
			return notFoundError()
		}
		if !canUpdateCreativeStatus(rec.Status) {
			return conflictError(fmt.Sprintf("booking %q has status %q and cannot update creative", rec.ExternalID, rec.Status))
		}
		res, err := db.Exec(txCtx,
			`update sponsors set name = ?, tagline = ?, url = ?, logo_url = ?, badge = ?, updated_at = ? where external_id = ? and status in (?, ?)`,
			update.Name, update.Tagline, update.URL, update.LogoURL, update.Badge, now.UTC(), externalID, string(StatusPending), string(StatusActive),
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return storageError(err)
		}
		if affected != 1 {
			return conflictError(fmt.Sprintf("booking %q cannot update creative in its current status", externalID))
		}
		updated, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if updated == nil {
			return notFoundError()
		}
		out = *updated
		return nil
	})
	return out, err
}

func (s *SQLStore) CancelBooking(ctx context.Context, externalID string, now time.Time) (Sponsor, error) {
	return s.transitionStatus(ctx, externalID, StatusCanceled, []Status{StatusPending, StatusActive}, now)
}

func (s *SQLStore) RejectPending(ctx context.Context, externalID string, now time.Time) (Sponsor, error) {
	return s.transitionStatus(ctx, externalID, StatusRejected, []Status{StatusPending}, now)
}

func (s *SQLStore) MarkRefundRequired(ctx context.Context, externalID string, now time.Time) (Sponsor, error) {
	return s.transitionStatus(ctx, externalID, StatusRefundRequired, []Status{StatusPending, StatusActive, StatusRefundRequired}, now)
}

func (s *SQLStore) transitionStatus(ctx context.Context, externalID string, target Status, allowed []Status, now time.Time) (Sponsor, error) {
	var out Sponsor
	err := db.Transaction(ctx, func(txCtx context.Context) error {
		rec, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if rec == nil {
			return notFoundError()
		}
		if rec.Status == string(target) {
			out = *rec
			return nil
		}
		ok := false
		for _, a := range allowed {
			if rec.Status == string(a) {
				ok = true
				break
			}
		}
		if !ok {
			return conflictError(fmt.Sprintf("booking %q cannot transition from %q to %q", externalID, rec.Status, target))
		}
		res, err := db.Exec(txCtx,
			`update sponsors set status = ?, updated_at = ? where external_id = ? and status = ?`,
			string(target), now.UTC(), externalID, rec.Status,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return storageError(err)
		}
		if affected == 0 {
			current, err := s.FindByExternalID(txCtx, externalID)
			if err != nil {
				return err
			}
			if current == nil {
				return notFoundError()
			}
			if current.Status == string(target) {
				out = *current
				return nil
			}
			return conflictError(fmt.Sprintf("booking %q status changed concurrently to %q", externalID, current.Status))
		}
		if affected != 1 {
			return storageError(fmt.Errorf("transitionStatus updated %d rows for %q, expected 1", affected, externalID))
		}
		updated, err := s.FindByExternalID(txCtx, externalID)
		if err != nil {
			return err
		}
		if updated == nil {
			return notFoundError()
		}
		out = *updated
		return nil
	})
	return out, err
}

func (s *SQLStore) ExpireEnded(ctx context.Context, now time.Time) (int64, error) {
	res, err := db.Exec(ctx,
		`update sponsors set status = ?, updated_at = ?
		 where status = ? and duration != ? and ends_at is not null and ends_at <= ?`,
		string(StatusExpired), now.UTC(), string(StatusActive), DurationLifetime.Kind, now.UTC().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *SQLStore) PruneStalePending(ctx context.Context, cutoff, now time.Time) (int64, error) {
	res, err := db.Exec(ctx,
		`update sponsors set status = ?, updated_at = ?
		 where status = ? and created_at <= ?`,
		string(StatusExpired), now.UTC(), string(StatusPending), cutoff.UTC(),
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *SQLStore) SpotlightAvailability(ctx context.Context, now time.Time) (SpotlightAvailability, error) {
	nowSecs := now.UTC().Unix()
	rows, err := db.Select[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors
		 where status = ? and placement = ? and (duration = ? or (ends_at is not null and ends_at > ?))`,
		string(StatusActive), string(PlacementSpotlight), DurationLifetime.Kind, nowSecs,
	)
	if err != nil {
		return SpotlightAvailability{}, err
	}
	queuedCount := 0
	lifetimeTaken := false
	var maxEnd *int64
	for _, r := range rows {
		if r.Duration == DurationLifetime.Kind {
			queuedCount++
			lifetimeTaken = true
			continue
		}
		if r.EndsAt != nil && *r.EndsAt > nowSecs {
			queuedCount++
			end := *r.EndsAt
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

func (s *SQLStore) GridAvailability(ctx context.Context, maxGridSlots int, now time.Time) (GridAvailability, error) {
	active, err := s.countActiveGrid(ctx, now.UTC().Unix())
	if err != nil {
		return GridAvailability{}, err
	}
	rem := maxGridSlots - active
	if rem < 0 {
		rem = 0
	}
	return GridAvailability{
		ActiveCount:    active,
		MaxSlots:       maxGridSlots,
		RemainingSlots: rem,
		IsFull:         maxGridSlots <= 0 || rem == 0,
	}, nil
}

func (s *SQLStore) ListLiveActive(ctx context.Context, now time.Time) ([]Sponsor, error) {
	nowSecs := now.UTC().Unix()
	rows, err := db.Select[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors
		 where status = ?
		   and starts_at is not null and starts_at <= ?
		   and (duration = ? or (ends_at is not null and ends_at > ?))
		 order by starts_at asc, id asc`,
		string(StatusActive), nowSecs, DurationLifetime.Kind, nowSecs,
	)
	if err != nil {
		return nil, err
	}
	out := make([]Sponsor, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toSponsor())
	}
	return out, nil
}

func (s *SQLStore) FindByExternalID(ctx context.Context, externalID string) (*Sponsor, error) {
	row, err := db.SelectOne[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors where external_id = ?`, externalID,
	)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sp := row.toSponsor()
	return &sp, nil
}

func (s *SQLStore) FindByCheckoutID(ctx context.Context, polarCheckoutID string) (*Sponsor, error) {
	row, err := db.SelectOne[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors where polar_checkout_id = ?`, polarCheckoutID,
	)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sp := row.toSponsor()
	return &sp, nil
}

func (s *SQLStore) FindByOrderID(ctx context.Context, polarOrderID string) (*Sponsor, error) {
	row, err := db.SelectOne[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors where polar_order_id = ?`, polarOrderID,
	)
	if db.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sp := row.toSponsor()
	return &sp, nil
}

func (s *SQLStore) ListForOwner(ctx context.Context, ownerUserID string, limit, offset int) ([]Sponsor, error) {
	rows, err := db.Select[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors where owner_user_id = ? order by created_at desc, id desc limit ? offset ?`,
		ownerUserID, limit, offset,
	)
	if err != nil {
		return nil, err
	}
	out := make([]Sponsor, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.toSponsor())
	}
	return out, nil
}

func (s *SQLStore) computeSpotlightStart(ctx context.Context, nowSecs int64) (int64, bool, error) {
	rows, err := db.Select[sponsorSQLRow](ctx,
		`select `+sponsorSelectCols+` from sponsors where status = ? and placement = ?`,
		string(StatusActive), string(PlacementSpotlight),
	)
	if err != nil {
		return 0, false, err
	}
	var maxEnd *int64
	for _, r := range rows {
		if r.Duration == DurationLifetime.Kind {
			return 0, true, nil
		}
		if r.EndsAt != nil && *r.EndsAt > nowSecs {
			if maxEnd == nil || *r.EndsAt > *maxEnd {
				e := *r.EndsAt
				maxEnd = &e
			}
		}
	}
	if maxEnd == nil || *maxEnd < nowSecs {
		return nowSecs, false, nil
	}
	return *maxEnd, false, nil
}

func (s *SQLStore) countActiveGrid(ctx context.Context, nowSecs int64) (int, error) {
	count, err := db.SelectOne[int](ctx,
		`select count(*) from sponsors
		 where status = ? and placement = ? and (duration = ? or (ends_at is not null and ends_at > ?))`,
		string(StatusActive), string(PlacementGrid), DurationLifetime.Kind, nowSecs,
	)
	return count, err
}

func isSQLUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key")
}
