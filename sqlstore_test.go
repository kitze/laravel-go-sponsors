package sponsors

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.laravel.com/db"
)

type stubSQLState struct {
	mu           sync.Mutex
	lockRows     map[string]int64
	blockInserts bool
	queries      []string
}

type stubDBDriver struct {
	state *stubSQLState
}

func (d *stubDBDriver) Schemes() []string { return []string{"postgres"} }

func (d *stubDBDriver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	conn := &stubConnector{state: d.state}
	pool := sql.OpenDB(cfg.WrapConnector(conn))
	cfg.Apply(pool)
	return pool, db.Postgres, nil
}

func (d *stubDBDriver) Failure(error) db.Failure { return db.OtherFailure }
func (d *stubDBDriver) Code(error) string        { return "" }

type stubConnector struct{ state *stubSQLState }

func (c *stubConnector) Connect(context.Context) (driver.Conn, error) {
	return &stubConn{state: c.state}, nil
}

func (c *stubConnector) Driver() driver.Driver { return stubDriverOnly{} }

type stubDriverOnly struct{}

func (stubDriverOnly) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }

type stubConn struct{ state *stubSQLState }

func (c *stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubConn) Close() error                        { return nil }
func (c *stubConn) Begin() (driver.Tx, error)           { return stubTx{}, nil }
func (c *stubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return stubTx{}, nil
}

func (c *stubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.queries = append(c.state.queries, query)

	q := strings.ToLower(strings.TrimSpace(query))
	if strings.HasPrefix(q, "update sponsor_inventory_locks") {
		key, _ := args[0].Value.(string)
		if v, ok := c.state.lockRows[key]; ok {
			c.state.lockRows[key] = v + 1
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	}
	if strings.HasPrefix(q, "insert into sponsor_inventory_locks") {
		if c.state.blockInserts {
			return driver.RowsAffected(0), nil
		}
		key, _ := args[0].Value.(string)
		if _, ok := c.state.lockRows[key]; !ok {
			c.state.lockRows[key] = 0
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	}
	return driver.RowsAffected(0), nil
}

type stubTx struct{}

func (stubTx) Commit() error   { return nil }
func (stubTx) Rollback() error { return nil }

func TestSQLStoreAcquireInventoryLockEnforcesRowLockAndSeedsMissingRow(t *testing.T) {
	state := &stubSQLState{lockRows: map[string]int64{}}
	conn, err := db.Open(db.Config{URL: "postgres://stub@localhost/test"}, &stubDBDriver{state: state})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer func() { _ = conn.Close() }()

	store := NewSQLStore()
	ctx := conn.Context(context.Background())

	// 1. Missing lock row -> auto-inserts ON CONFLICT DO NOTHING and locks with version=1.
	if err := store.acquireInventoryLock(ctx, PlacementGrid); err != nil {
		t.Fatalf("acquireInventoryLock missing row: %v", err)
	}
	if got := state.lockRows["grid"]; got != 1 {
		t.Fatalf("expected grid lock version=1 after seed+lock, got %d", got)
	}

	// 2. Existing lock row -> updates in place without extra insert.
	before := len(state.queries)
	if err := store.acquireInventoryLock(ctx, PlacementGrid); err != nil {
		t.Fatalf("acquireInventoryLock existing row: %v", err)
	}
	if got := state.lockRows["grid"]; got != 2 {
		t.Fatalf("expected grid lock version=2, got %d", got)
	}
	if len(state.queries)-before != 1 {
		t.Fatalf("expected single UPDATE query when lock row exists, got %d", len(state.queries)-before)
	}

	// 3. Unseedable / persistently missing lock row (RowsAffected != 1) -> fails closed with ErrStorage!
	state.blockInserts = true
	if err := store.acquireInventoryLock(ctx, PlacementSpotlight); !errors.Is(err, ErrStorage) {
		t.Fatalf("expected ErrStorage when lock row cannot be acquired, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Full transactional READ COMMITTED in-memory relational driver for SQLStore
// ---------------------------------------------------------------------------

var sponsorColNames = []string{
	"id", "external_id", "placement", "duration", "duration_days", "status",
	"name", "tagline", "url", "logo_url", "badge", "owner_email", "owner_user_id",
	"polar_checkout_id", "polar_order_id", "expected_amount_cents", "paid_amount_cents",
	"weight", "starts_at", "ends_at", "created_at", "updated_at",
}

type fakeSQLDB struct {
	mu             sync.Mutex
	nextID         int64
	rows           map[int64]*Sponsor
	lockRows       map[string]int64
	placementLocks map[string]*sync.Mutex
	beforeExec     func(normalizedQuery string, args []driver.NamedValue)
}

func newFakeSQLDB() *fakeSQLDB {
	return &fakeSQLDB{
		nextID:         1,
		rows:           make(map[int64]*Sponsor),
		lockRows:       make(map[string]int64),
		placementLocks: make(map[string]*sync.Mutex),
	}
}

func (f *fakeSQLDB) placementMutex(key string) *sync.Mutex {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.placementLocks[key]
	if !ok {
		m = &sync.Mutex{}
		f.placementLocks[key] = m
	}
	return m
}

type fakeDBDriver struct{ db *fakeSQLDB }

func (d *fakeDBDriver) Schemes() []string { return []string{"postgres"} }
func (d *fakeDBDriver) Failure(err error) db.Failure {
	if err != nil && isSQLUniqueErr(err) {
		return db.UniqueViolation
	}
	return db.OtherFailure
}
func (d *fakeDBDriver) Code(error) string { return "" }

func (d *fakeDBDriver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	conn := &fakeConnector{db: d.db}
	pool := sql.OpenDB(cfg.WrapConnector(conn))
	pool.SetMaxOpenConns(16)
	cfg.Apply(pool)
	return pool, db.Postgres, nil
}

type fakeConnector struct{ db *fakeSQLDB }

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeConn{db: c.db}, nil
}
func (c *fakeConnector) Driver() driver.Driver { return stubDriverOnly{} }

type fakeConn struct {
	db *fakeSQLDB
	tx *fakeTx
}

type fakeTx struct {
	conn       *fakeConn
	staged     map[int64]*Sponsor
	stagedLock map[string]int64
	heldLocks  map[string]*sync.Mutex
	closed     bool
}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *fakeConn) Close() error                        { return nil }
func (c *fakeConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	tx := &fakeTx{
		conn:       c,
		staged:     make(map[int64]*Sponsor),
		stagedLock: make(map[string]int64),
		heldLocks:  make(map[string]*sync.Mutex),
	}
	c.tx = tx
	return tx, nil
}

func (t *fakeTx) releaseLocks() {
	keys := make([]string, 0, len(t.heldLocks))
	for k := range t.heldLocks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		t.heldLocks[k].Unlock()
	}
	t.heldLocks = nil
}

func (t *fakeTx) Commit() error {
	if t.closed {
		return nil
	}
	t.closed = true
	defer func() {
		t.conn.tx = nil
		t.releaseLocks()
	}()

	f := t.conn.db
	f.mu.Lock()
	defer f.mu.Unlock()

	// Validate unique constraints across committed + staged before applying.
	merged := make(map[int64]*Sponsor, len(f.rows)+len(t.staged))
	for id, r := range f.rows {
		cp := r.Clone()
		merged[id] = &cp
	}
	for id, r := range t.staged {
		cp := r.Clone()
		merged[id] = &cp
	}
	if err := checkUniqueConstraints(merged); err != nil {
		return err
	}
	f.rows = merged
	for k, v := range t.stagedLock {
		f.lockRows[k] = v
	}
	return nil
}

func (t *fakeTx) Rollback() error {
	if t.closed {
		return nil
	}
	t.closed = true
	t.staged = nil
	t.stagedLock = nil
	t.conn.tx = nil
	t.releaseLocks()
	return nil
}

func checkUniqueConstraints(rows map[int64]*Sponsor) error {
	seenExt := make(map[string]int64, len(rows))
	seenChk := make(map[string]int64, len(rows))
	seenOrd := make(map[string]int64, len(rows))
	for id, r := range rows {
		if prev, ok := seenExt[r.ExternalID]; ok && prev != id {
			return fmt.Errorf("UNIQUE constraint failed: sponsors.external_id (%s)", r.ExternalID)
		}
		seenExt[r.ExternalID] = id
		if r.PolarCheckoutID != nil && *r.PolarCheckoutID != "" {
			if prev, ok := seenChk[*r.PolarCheckoutID]; ok && prev != id {
				return fmt.Errorf("UNIQUE constraint failed: sponsors.polar_checkout_id (%s)", *r.PolarCheckoutID)
			}
			seenChk[*r.PolarCheckoutID] = id
		}
		if r.PolarOrderID != nil && *r.PolarOrderID != "" {
			if prev, ok := seenOrd[*r.PolarOrderID]; ok && prev != id {
				return fmt.Errorf("UNIQUE constraint failed: sponsors.polar_order_id (%s)", *r.PolarOrderID)
			}
			seenOrd[*r.PolarOrderID] = id
		}
	}
	return nil
}

func normalizeSQL(q string) string {
	return strings.Join(strings.Fields(strings.ToLower(q)), " ")
}

func (c *fakeConn) snapshotLocked() map[int64]*Sponsor {
	merged := make(map[int64]*Sponsor, len(c.db.rows))
	for id, r := range c.db.rows {
		cp := r.Clone()
		merged[id] = &cp
	}
	if c.tx != nil {
		for id, r := range c.tx.staged {
			cp := r.Clone()
			merged[id] = &cp
		}
	}
	return merged
}

func (c *fakeConn) writeRowLocked(rec *Sponsor) error {
	merged := c.snapshotLocked()
	cp := rec.Clone()
	merged[cp.ID] = &cp
	if err := checkUniqueConstraints(merged); err != nil {
		return err
	}
	if c.tx != nil {
		c.tx.staged[cp.ID] = &cp
	} else {
		c.db.rows[cp.ID] = &cp
	}
	return nil
}

func argString(v any) string {
	if v == nil {
		return ""
	}
	s, _ := v.(string)
	return s
}

func argStringPtr(v any) *string {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		return nil
	}
	return &s
}

func argInt64(v any) int64 {
	if v == nil {
		return 0
	}
	n, _ := v.(int64)
	return n
}

func argInt64Ptr(v any) *int64 {
	if v == nil {
		return nil
	}
	n, ok := v.(int64)
	if !ok {
		return nil
	}
	return &n
}

func argIntPtr(v any) *int {
	if v == nil {
		return nil
	}
	n, ok := v.(int64)
	if !ok {
		return nil
	}
	i := int(n)
	return &i
}

func argTime(v any) time.Time {
	t, _ := v.(time.Time)
	return t
}

func (c *fakeConn) lockRow(key string) {
	if c.tx == nil {
		return
	}
	if _, held := c.tx.heldLocks[key]; !held {
		m := c.db.placementMutex(key)
		m.Lock()
		c.tx.heldLocks[key] = m
	}
}

func (c *fakeConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	nq := normalizeSQL(query)

	if hook := c.db.beforeExec; hook != nil {
		hook(nq, args)
	}

	// Row-level placement lock acquisition (held until tx Commit/Rollback).
	if strings.HasPrefix(nq, "update sponsor_inventory_locks set version = version + 1 where lock_key =") {
		key := argString(args[0].Value)
		c.lockRow("lock:" + key)
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		v, exists := c.db.lockRows[key]
		if c.tx != nil {
			if sv, ok := c.tx.stagedLock[key]; ok {
				v = sv
				exists = true
			}
		}
		if !exists {
			return driver.RowsAffected(0), nil
		}
		if c.tx != nil {
			c.tx.stagedLock[key] = v + 1
		} else {
			c.db.lockRows[key] = v + 1
		}
		return driver.RowsAffected(1), nil
	}

	if strings.HasPrefix(nq, "insert into sponsor_inventory_locks") {
		key := argString(args[0].Value)
		c.db.mu.Lock()
		defer c.db.mu.Unlock()
		if _, ok := c.db.lockRows[key]; !ok {
			if c.tx != nil {
				if _, sok := c.tx.stagedLock[key]; !sok {
					c.tx.stagedLock[key] = 0
					return driver.RowsAffected(1), nil
				}
				return driver.RowsAffected(0), nil
			}
			c.db.lockRows[key] = 0
			return driver.RowsAffected(1), nil
		}
		return driver.RowsAffected(0), nil
	}

	// Acquire row-level exclusive lock on single-row sponsors UPDATEs before reading/evaluating WHERE,
	// matching PostgreSQL READ COMMITTED UPDATE row-lock + predicate re-evaluation semantics.
	if strings.HasPrefix(nq, "update sponsors ") && strings.Contains(nq, "where external_id =") {
		var extID string
		switch {
		case strings.Contains(nq, "set polar_checkout_id ="):
			extID = argString(args[2].Value)
		case strings.Contains(nq, "set status =") && strings.Contains(nq, "polar_order_id =") && strings.Contains(nq, "starts_at ="):
			extID = argString(args[6].Value)
		case strings.Contains(nq, "set status =") && strings.Contains(nq, "polar_order_id ="):
			extID = argString(args[4].Value)
		case strings.Contains(nq, "set status =") && strings.Contains(nq, "starts_at ="):
			extID = argString(args[4].Value)
		case strings.Contains(nq, "set name ="):
			extID = argString(args[6].Value)
		case strings.Contains(nq, "set status =") && strings.Contains(nq, "and status ="):
			extID = argString(args[2].Value)
		}
		if extID != "" {
			c.lockRow("sponsor:" + extID)
		}
	}

	c.db.mu.Lock()
	defer c.db.mu.Unlock()
	snap := c.snapshotLocked()

	switch {
	case strings.Contains(nq, "update sponsors set polar_checkout_id =") && strings.Contains(nq, "and (polar_checkout_id is null or polar_checkout_id ="):
		cid := argString(args[0].Value)
		updatedAt := argTime(args[1].Value)
		extID := argString(args[2].Value)
		wantStatus := argString(args[3].Value)
		wantCID := argString(args[4].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && r.Status == wantStatus && (r.PolarCheckoutID == nil || *r.PolarCheckoutID == wantCID) {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.PolarCheckoutID = &cid
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "polar_order_id =") && strings.Contains(nq, "starts_at ="):
		status := argString(args[0].Value)
		orderID := argString(args[1].Value)
		paid := argInt64(args[2].Value)
		startsAt := argInt64(args[3].Value)
		endsAt := argInt64Ptr(args[4].Value)
		updatedAt := argTime(args[5].Value)
		extID := argString(args[6].Value)
		wantStatus := argString(args[7].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && r.Status == wantStatus {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.Status = status
		matched.PolarOrderID = &orderID
		matched.PaidAmountCents = &paid
		matched.StartsAt = &startsAt
		matched.EndsAt = endsAt
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "polar_order_id =") && !strings.Contains(nq, "starts_at ="):
		status := argString(args[0].Value)
		orderID := argString(args[1].Value)
		paid := argInt64(args[2].Value)
		updatedAt := argTime(args[3].Value)
		extID := argString(args[4].Value)
		wantStatus := argString(args[5].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && r.Status == wantStatus {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.Status = status
		matched.PolarOrderID = &orderID
		matched.PaidAmountCents = &paid
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "starts_at =") && !strings.Contains(nq, "polar_order_id ="):
		status := argString(args[0].Value)
		startsAt := argInt64(args[1].Value)
		endsAt := argInt64Ptr(args[2].Value)
		updatedAt := argTime(args[3].Value)
		extID := argString(args[4].Value)
		wantStatus := argString(args[5].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && r.Status == wantStatus {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.Status = status
		matched.StartsAt = &startsAt
		matched.EndsAt = endsAt
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set name =") && strings.Contains(nq, "status in"):
		name := argString(args[0].Value)
		tagline := argString(args[1].Value)
		targetURL := argString(args[2].Value)
		logoURL := argStringPtr(args[3].Value)
		badge := argStringPtr(args[4].Value)
		updatedAt := argTime(args[5].Value)
		extID := argString(args[6].Value)
		s1 := argString(args[7].Value)
		s2 := argString(args[8].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && (r.Status == s1 || r.Status == s2) {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.Name = name
		matched.Tagline = tagline
		matched.URL = targetURL
		matched.LogoURL = logoURL
		matched.Badge = badge
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "where external_id =") && strings.Contains(nq, "and status ="):
		target := argString(args[0].Value)
		updatedAt := argTime(args[1].Value)
		extID := argString(args[2].Value)
		wantStatus := argString(args[3].Value)
		var matched *Sponsor
		for _, r := range snap {
			if r.ExternalID == extID && r.Status == wantStatus {
				cp := r.Clone()
				matched = &cp
				break
			}
		}
		if matched == nil {
			return driver.RowsAffected(0), nil
		}
		matched.Status = target
		matched.UpdatedAt = updatedAt
		if err := c.writeRowLocked(matched); err != nil {
			return nil, err
		}
		return driver.RowsAffected(1), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "ends_at is not null and ends_at <="):
		target := argString(args[0].Value)
		updatedAt := argTime(args[1].Value)
		wantStatus := argString(args[2].Value)
		notDur := argString(args[3].Value)
		nowSecs := argInt64(args[4].Value)
		var count int64
		for _, r := range snap {
			if r.Status == wantStatus && r.Duration != notDur && r.EndsAt != nil && *r.EndsAt <= nowSecs {
				cp := r.Clone()
				cp.Status = target
				cp.UpdatedAt = updatedAt
				if err := c.writeRowLocked(&cp); err != nil {
					return nil, err
				}
				count++
			}
		}
		return driver.RowsAffected(count), nil

	case strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "created_at <="):
		target := argString(args[0].Value)
		updatedAt := argTime(args[1].Value)
		wantStatus := argString(args[2].Value)
		cutoff := argTime(args[3].Value)
		var count int64
		for _, r := range snap {
			if r.Status == wantStatus && !r.CreatedAt.After(cutoff) {
				cp := r.Clone()
				cp.Status = target
				cp.UpdatedAt = updatedAt
				if err := c.writeRowLocked(&cp); err != nil {
					return nil, err
				}
				count++
			}
		}
		return driver.RowsAffected(count), nil
	}

	return nil, fmt.Errorf("fakeSQLDB: unsupported Exec query: %s", nq)
}

func (c *fakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	nq := normalizeSQL(query)
	c.db.mu.Lock()
	defer c.db.mu.Unlock()

	if strings.HasPrefix(nq, "insert into sponsors") && strings.Contains(nq, "returning id") {
		id := c.db.nextID
		c.db.nextID++
		rec := &Sponsor{
			ID:                  id,
			ExternalID:          argString(args[0].Value),
			Placement:           argString(args[1].Value),
			Duration:            argString(args[2].Value),
			DurationDays:        argIntPtr(args[3].Value),
			Status:              argString(args[4].Value),
			Name:                argString(args[5].Value),
			Tagline:             argString(args[6].Value),
			URL:                 argString(args[7].Value),
			LogoURL:             argStringPtr(args[8].Value),
			Badge:               argStringPtr(args[9].Value),
			OwnerEmail:          argStringPtr(args[10].Value),
			OwnerUserID:         argStringPtr(args[11].Value),
			PolarCheckoutID:     argStringPtr(args[12].Value),
			PolarOrderID:        argStringPtr(args[13].Value),
			ExpectedAmountCents: argInt64Ptr(args[14].Value),
			PaidAmountCents:     argInt64Ptr(args[15].Value),
			Weight:              int(argInt64(args[16].Value)),
			StartsAt:            argInt64Ptr(args[17].Value),
			EndsAt:              argInt64Ptr(args[18].Value),
			CreatedAt:           argTime(args[19].Value),
			UpdatedAt:           argTime(args[20].Value),
		}
		if err := c.writeRowLocked(rec); err != nil {
			return nil, err
		}
		return &fakeRows{cols: []string{"id"}, data: [][]driver.Value{{id}}}, nil
	}

	snap := c.snapshotLocked()

	if strings.HasPrefix(nq, "select count(*) from sponsors where status =") {
		wantStatus := argString(args[0].Value)
		wantPlace := argString(args[1].Value)
		lifeKind := argString(args[2].Value)
		nowSecs := argInt64(args[3].Value)
		var cnt int64
		for _, r := range snap {
			if r.Status == wantStatus && r.Placement == wantPlace && (r.Duration == lifeKind || (r.EndsAt != nil && *r.EndsAt > nowSecs)) {
				cnt++
			}
		}
		return &fakeRows{cols: []string{"count"}, data: [][]driver.Value{{cnt}}}, nil
	}

	var matched []Sponsor
	switch {
	case strings.Contains(nq, "from sponsors where external_id ="):
		extID := argString(args[0].Value)
		for _, r := range snap {
			if r.ExternalID == extID {
				matched = append(matched, r.Clone())
			}
		}
	case strings.Contains(nq, "from sponsors where polar_checkout_id ="):
		cid := argString(args[0].Value)
		for _, r := range snap {
			if r.PolarCheckoutID != nil && *r.PolarCheckoutID == cid {
				matched = append(matched, r.Clone())
			}
		}
	case strings.Contains(nq, "from sponsors where polar_order_id ="):
		oid := argString(args[0].Value)
		for _, r := range snap {
			if r.PolarOrderID != nil && *r.PolarOrderID == oid {
				matched = append(matched, r.Clone())
			}
		}
	case strings.Contains(nq, "from sponsors where status =") && strings.Contains(nq, "and placement =") && strings.Contains(nq, "ends_at >"):
		wantStatus := argString(args[0].Value)
		wantPlace := argString(args[1].Value)
		lifeKind := argString(args[2].Value)
		nowSecs := argInt64(args[3].Value)
		for _, r := range snap {
			if r.Status == wantStatus && r.Placement == wantPlace && (r.Duration == lifeKind || (r.EndsAt != nil && *r.EndsAt > nowSecs)) {
				matched = append(matched, r.Clone())
			}
		}
	case strings.Contains(nq, "from sponsors where status =") && strings.Contains(nq, "and placement ="):
		wantStatus := argString(args[0].Value)
		wantPlace := argString(args[1].Value)
		for _, r := range snap {
			if r.Status == wantStatus && r.Placement == wantPlace {
				matched = append(matched, r.Clone())
			}
		}
	case strings.Contains(nq, "from sponsors where status =") && strings.Contains(nq, "starts_at is not null"):
		wantStatus := argString(args[0].Value)
		nowSecs := argInt64(args[1].Value)
		lifeKind := argString(args[2].Value)
		nowSecs2 := argInt64(args[3].Value)
		for _, r := range snap {
			if r.Status == wantStatus && r.StartsAt != nil && *r.StartsAt <= nowSecs && (r.Duration == lifeKind || (r.EndsAt != nil && *r.EndsAt > nowSecs2)) {
				matched = append(matched, r.Clone())
			}
		}
		sort.Slice(matched, func(i, j int) bool {
			if *matched[i].StartsAt != *matched[j].StartsAt {
				return *matched[i].StartsAt < *matched[j].StartsAt
			}
			return matched[i].ID < matched[j].ID
		})
	case strings.Contains(nq, "from sponsors where owner_user_id ="):
		owner := argString(args[0].Value)
		limit := int(argInt64(args[1].Value))
		offset := int(argInt64(args[2].Value))
		for _, r := range snap {
			if r.OwnerUserID != nil && *r.OwnerUserID == owner {
				matched = append(matched, r.Clone())
			}
		}
		sort.Slice(matched, func(i, j int) bool {
			if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
				return matched[i].CreatedAt.After(matched[j].CreatedAt)
			}
			return matched[i].ID > matched[j].ID
		})
		if offset >= len(matched) {
			matched = nil
		} else {
			end := offset + limit
			if end > len(matched) {
				end = len(matched)
			}
			matched = matched[offset:end]
		}
	default:
		return nil, fmt.Errorf("fakeSQLDB: unsupported Query: %s", nq)
	}

	data := make([][]driver.Value, 0, len(matched))
	for _, s := range matched {
		data = append(data, sponsorToDriverRow(s))
	}
	return &fakeRows{cols: sponsorColNames, data: data}, nil
}

func sponsorToDriverRow(s Sponsor) []driver.Value {
	var durDays any
	if s.DurationDays != nil {
		durDays = int64(*s.DurationDays)
	}
	var logo, badge, email, owner, chk, ord any
	if s.LogoURL != nil {
		logo = *s.LogoURL
	}
	if s.Badge != nil {
		badge = *s.Badge
	}
	if s.OwnerEmail != nil {
		email = *s.OwnerEmail
	}
	if s.OwnerUserID != nil {
		owner = *s.OwnerUserID
	}
	if s.PolarCheckoutID != nil {
		chk = *s.PolarCheckoutID
	}
	if s.PolarOrderID != nil {
		ord = *s.PolarOrderID
	}
	var exp, paid, starts, ends any
	if s.ExpectedAmountCents != nil {
		exp = *s.ExpectedAmountCents
	}
	if s.PaidAmountCents != nil {
		paid = *s.PaidAmountCents
	}
	if s.StartsAt != nil {
		starts = *s.StartsAt
	}
	if s.EndsAt != nil {
		ends = *s.EndsAt
	}
	return []driver.Value{
		s.ID, s.ExternalID, s.Placement, s.Duration, durDays, s.Status,
		s.Name, s.Tagline, s.URL, logo, badge, email, owner,
		chk, ord, exp, paid, int64(s.Weight), starts, ends, s.CreatedAt, s.UpdatedAt,
	}
}

type fakeRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openFakeSQLStore(t *testing.T) (context.Context, *SQLStore, *fakeSQLDB) {
	t.Helper()
	fdb := newFakeSQLDB()
	conn, err := db.Open(db.Config{URL: "postgres://fake@localhost/sponsors"}, &fakeDBDriver{db: fdb})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn.Context(context.Background()), NewSQLStore(), fdb
}

// ---------------------------------------------------------------------------
// Shared store-contract tests across MemoryStore and SQLStore
// ---------------------------------------------------------------------------

func TestStoreContractRefundPersistenceRetriesSpotlightQueueAndConcurrency(t *testing.T) {
	backends := []struct {
		name string
		init func(t *testing.T) (context.Context, Store)
	}{
		{
			name: "MemoryStore",
			init: func(t *testing.T) (context.Context, Store) {
				return context.Background(), NewMemoryStore()
			},
		},
		{
			name: "SQLStore",
			init: func(t *testing.T) (context.Context, Store) {
				ctx, st, _ := openFakeSQLStore(t)
				return ctx, st
			},
		},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			ctx, store := b.init(t)

			var nowMu sync.Mutex
			now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			getNow := func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}

			cfg := DefaultConfig()
			cfg.Store = store
			cfg.MaxGridSlots = 2
			cfg.Now = getNow
			svc, err := NewService(cfg)
			if err != nil {
				t.Fatalf("NewService: %v", err)
			}

			// 1. Spotlight FIFO queue + lifetime lock: verify SpotlightAvailability keeps QueuedCount == 3 with NextFreeAt == nil!
			for i, ext := range []string{"sp_w1", "sp_w2"} {
				bk := NewCreateBooking(PlacementSpotlight, DurationWeek, fmt.Sprintf("Week%d", i+1), "Weekly spotlight", fmt.Sprintf("https://w%d.dev", i+1))
				bk.ExternalID = ext
				if _, err := svc.CreatePendingBooking(ctx, bk); err != nil {
					t.Fatalf("create %s: %v", ext, err)
				}
				if _, err := svc.ActivatePaid(ctx, ext, "ord_"+ext, 10000); err != nil {
					t.Fatalf("activate %s: %v", ext, err)
				}
			}
			life := NewCreateBooking(PlacementSpotlight, DurationLifetime, "Forever", "Lifetime spotlight", "https://life.dev")
			life.ExternalID = "sp_life"
			if _, err := svc.CreatePendingBooking(ctx, life); err != nil {
				t.Fatalf("create life: %v", err)
			}
			late := NewCreateBooking(PlacementSpotlight, DurationDay, "LateSpot", "Late spotlight", "https://late.dev")
			late.ExternalID = "sp_late_spot"
			if _, err := svc.CreatePendingBooking(ctx, late); err != nil {
				t.Fatalf("create late: %v", err)
			}

			if _, err := svc.ActivatePaid(ctx, "sp_life", "ord_life", 500000); err != nil {
				t.Fatalf("activate life: %v", err)
			}

			spotAvail, err := svc.SpotlightAvailability(ctx)
			if err != nil {
				t.Fatalf("SpotlightAvailability: %v", err)
			}
			if !spotAvail.LifetimeTaken || spotAvail.QueuedCount != 3 || spotAvail.NextFreeAt != nil {
				t.Fatalf("expected LifetimeTaken=true QueuedCount=3 NextFreeAt=nil, got %+v", spotAvail)
			}

			// 2. Paid spotlight after lifetime lock -> ErrRefundRequired AND persisted in store (not rolled back!).
			if _, err := svc.ActivatePaid(ctx, "sp_late_spot", "ord_late_spot", 2500); !errors.Is(err, ErrRefundRequired) {
				t.Fatalf("expected ErrRefundRequired on spotlight lifetime conflict, got %v", err)
			}
			reloadedSpot, err := svc.FindByExternalID(ctx, "sp_late_spot")
			if err != nil || reloadedSpot == nil {
				t.Fatalf("reload sp_late_spot: rec=%+v err=%v", reloadedSpot, err)
			}
			if reloadedSpot.Status != string(StatusRefundRequired) ||
				reloadedSpot.PolarOrderID == nil || *reloadedSpot.PolarOrderID != "ord_late_spot" ||
				reloadedSpot.PaidAmountCents == nil || *reloadedSpot.PaidAmountCents != 2500 {
				t.Fatalf("refund_required state not persisted on spotlight: %+v", reloadedSpot)
			}
			// Replay same order & amount -> still ErrRefundRequired; mismatched amount -> ErrConflict.
			if _, err := svc.ActivatePaid(ctx, "sp_late_spot", "ord_late_spot", 2500); !errors.Is(err, ErrRefundRequired) {
				t.Fatalf("expected ErrRefundRequired on refund replay, got %v", err)
			}
			if _, err := svc.ActivatePaid(ctx, "sp_late_spot", "ord_late_spot", 9999); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict on mismatched refund replay amount, got %v", err)
			}

			// 3. Concurrent grid activations: 6 bookings race for MaxGridSlots=2 -> 2 active, 4 persisted refund_required!
			const racers = 6
			for i := 0; i < racers; i++ {
				gb := NewCreateBooking(PlacementGrid, DurationMonth, fmt.Sprintf("Grid%d", i), "Grid sponsor", fmt.Sprintf("https://grid%d.dev", i))
				gb.ExternalID = fmt.Sprintf("grid_%d", i)
				if _, err := svc.CreatePendingBooking(ctx, gb); err != nil {
					t.Fatalf("create grid_%d: %v", i, err)
				}
			}
			var activeCount, refundCount int32
			var wg sync.WaitGroup
			for i := 0; i < racers; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					_, err := svc.ActivatePaid(ctx, fmt.Sprintf("grid_%d", idx), fmt.Sprintf("ord_grid_%d", idx), 9900)
					if err == nil {
						atomic.AddInt32(&activeCount, 1)
					} else if errors.Is(err, ErrRefundRequired) {
						atomic.AddInt32(&refundCount, 1)
					} else {
						t.Errorf("grid_%d unexpected error: %v", idx, err)
					}
				}(i)
			}
			wg.Wait()
			if activeCount != 2 || refundCount != 4 {
				t.Fatalf("expected 2 active and 4 refund_required, got active=%d refund=%d", activeCount, refundCount)
			}
			persistedActive, persistedRefund := 0, 0
			for i := 0; i < racers; i++ {
				rec, err := svc.FindByExternalID(ctx, fmt.Sprintf("grid_%d", i))
				if err != nil || rec == nil {
					t.Fatalf("reload grid_%d: rec=%+v err=%v", i, rec, err)
				}
				switch rec.Status {
				case string(StatusActive):
					persistedActive++
				case string(StatusRefundRequired):
					persistedRefund++
					if rec.PolarOrderID == nil || *rec.PolarOrderID != fmt.Sprintf("ord_grid_%d", i) ||
						rec.PaidAmountCents == nil || *rec.PaidAmountCents != 9900 {
						t.Fatalf("grid_%d refund_required missing persisted payment details: %+v", i, rec)
					}
				default:
					t.Fatalf("grid_%d unexpected persisted status %q", i, rec.Status)
				}
			}
			if persistedActive != 2 || persistedRefund != 4 {
				t.Fatalf("expected persisted 2 active + 4 refund_required, got active=%d refund=%d", persistedActive, persistedRefund)
			}

			// 4. Complimentary activation retry idempotency + rejecting paid booking as complimentary!
			// Free one grid slot first so we can test complimentary activation.
			for i := 0; i < racers; i++ {
				rec, _ := svc.FindByExternalID(ctx, fmt.Sprintf("grid_%d", i))
				if rec != nil && rec.Status == string(StatusActive) {
					// Paid booking must reject ActivateComplimentary with ErrConflict.
					if _, err := svc.ActivateComplimentary(ctx, rec.ExternalID); !errors.Is(err, ErrConflict) {
						t.Fatalf("expected ErrConflict for ActivateComplimentary on active paid booking, got %v", err)
					}
					if _, err := svc.CancelBooking(ctx, rec.ExternalID); err != nil {
						t.Fatalf("cancel grid slot: %v", err)
					}
					break
				}
			}
			comp := NewCreateBooking(PlacementGrid, DurationMonth, "Comp", "Complimentary sponsor", "https://comp.dev")
			comp.ExternalID = "sp_comp"
			if _, err := svc.CreatePendingBooking(ctx, comp); err != nil {
				t.Fatalf("create comp: %v", err)
			}
			c1, err := svc.ActivateComplimentary(ctx, "sp_comp")
			if err != nil {
				t.Fatalf("ActivateComplimentary first: %v", err)
			}
			c2, err := svc.ActivateComplimentary(ctx, "sp_comp")
			if err != nil {
				t.Fatalf("ActivateComplimentary retry must succeed idempotently, got %v", err)
			}
			if c1.ID != c2.ID || c1.StartsAt == nil || c2.StartsAt == nil || *c1.StartsAt != *c2.StartsAt {
				t.Fatalf("ActivateComplimentary retry altered booking: first=%+v second=%+v", c1, c2)
			}

			// 5. Terminal transition retry parity: repeated cancel & reject succeed idempotently; incompatible transitions conflict.
			pCancel := NewCreateBooking(PlacementGrid, DurationDay, "CancelMe", "To be canceled", "https://cancel.dev")
			pCancel.ExternalID = "sp_cancel_retry"
			// Free capacity isn't needed if we create with grid not full (max=2, currently 2 active -> cancel comp first).
			if _, err := svc.CancelBooking(ctx, "sp_comp"); err != nil {
				t.Fatalf("cancel comp: %v", err)
			}
			if _, err := svc.CreatePendingBooking(ctx, pCancel); err != nil {
				t.Fatalf("create cancel retry: %v", err)
			}
			if _, err := svc.CancelBooking(ctx, "sp_cancel_retry"); err != nil {
				t.Fatalf("first cancel: %v", err)
			}
			if _, err := svc.CancelBooking(ctx, "sp_cancel_retry"); err != nil {
				t.Fatalf("repeated cancel must be idempotent, got %v", err)
			}
			if _, err := svc.RejectPending(ctx, "sp_cancel_retry"); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict rejecting canceled booking, got %v", err)
			}

			pReject := NewCreateBooking(PlacementGrid, DurationDay, "RejectMe", "To be rejected", "https://reject.dev")
			pReject.ExternalID = "sp_reject_retry"
			if _, err := svc.CreatePendingBooking(ctx, pReject); err != nil {
				t.Fatalf("create reject retry: %v", err)
			}
			if _, err := svc.RejectPending(ctx, "sp_reject_retry"); err != nil {
				t.Fatalf("first reject: %v", err)
			}
			if _, err := svc.RejectPending(ctx, "sp_reject_retry"); err != nil {
				t.Fatalf("repeated reject must be idempotent, got %v", err)
			}
			if _, err := svc.CancelBooking(ctx, "sp_reject_retry"); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict canceling rejected booking, got %v", err)
			}
		})
	}
}

func TestSQLStoreConcurrentAttachCheckoutIDAndStatusTransitionCAS(t *testing.T) {
	ctx, store, fdb := openFakeSQLStore(t)
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)

	cfg := DefaultConfig()
	cfg.Store = store
	cfg.Now = func() time.Time { return now }
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. Two simultaneous AttachCheckoutID calls with different checkout IDs -> exactly one succeeds, other gets ErrConflict.
	b := NewCreateBooking(PlacementGrid, DurationMonth, "RaceChk", "Attach checkout race", "https://racechk.dev")
	b.ExternalID = "sp_attach_race"
	if _, err := svc.CreatePendingBooking(ctx, b); err != nil {
		t.Fatalf("CreatePendingBooking: %v", err)
	}

	var okCount, conflictCount int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, cid := range []string{"chk_winner_a", "chk_winner_b"} {
		wg.Add(1)
		go func(checkoutID string) {
			defer wg.Done()
			<-start
			err := svc.AttachCheckoutID(ctx, "sp_attach_race", checkoutID)
			if err == nil {
				atomic.AddInt32(&okCount, 1)
			} else if errors.Is(err, ErrConflict) {
				atomic.AddInt32(&conflictCount, 1)
			} else {
				t.Errorf("AttachCheckoutID(%s) unexpected err: %v", checkoutID, err)
			}
		}(cid)
	}
	close(start)
	wg.Wait()
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected exactly 1 success and 1 conflict, got ok=%d conflict=%d", okCount, conflictCount)
	}
	rec, err := svc.FindByExternalID(ctx, "sp_attach_race")
	if err != nil || rec == nil || rec.PolarCheckoutID == nil {
		t.Fatalf("reload sp_attach_race: rec=%+v err=%v", rec, err)
	}
	// Repeating the winning checkout ID remains idempotent.
	if err := svc.AttachCheckoutID(ctx, "sp_attach_race", *rec.PolarCheckoutID); err != nil {
		t.Fatalf("repeating winning checkout ID failed: %v", err)
	}

	// 2. Simulated READ COMMITTED concurrent activation between RejectPending's SELECT and UPDATE:
	// CAS predicate `where external_id = ? and status = ?` must prevent overwriting active with rejected!
	bCAS := NewCreateBooking(PlacementGrid, DurationMonth, "CASBook", "Status transition CAS", "https://cas.dev")
	bCAS.ExternalID = "sp_cas_transition"
	if _, err := svc.CreatePendingBooking(ctx, bCAS); err != nil {
		t.Fatalf("CreatePendingBooking CAS: %v", err)
	}

	var injected atomic.Bool
	fdb.beforeExec = func(nq string, args []driver.NamedValue) {
		if strings.Contains(nq, "update sponsors set status =") && strings.Contains(nq, "where external_id =") &&
			len(args) >= 4 && argString(args[0].Value) == string(StatusRejected) &&
			argString(args[2].Value) == "sp_cas_transition" && injected.CompareAndSwap(false, true) {
			// Commit a concurrent paid activation right before RejectPending executes its UPDATE.
			if _, err := svc.ActivatePaid(ctx, "sp_cas_transition", "ord_concurrent_win", 9900); err != nil {
				t.Errorf("concurrent ActivatePaid failed: %v", err)
			}
		}
	}
	defer func() { fdb.beforeExec = nil }()

	if _, err := svc.RejectPending(ctx, "sp_cas_transition"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when RejectPending races committed activation, got %v", err)
	}
	afterCAS, err := svc.FindByExternalID(ctx, "sp_cas_transition")
	if err != nil || afterCAS == nil || afterCAS.Status != string(StatusActive) {
		t.Fatalf("active booking must not be overwritten by racing RejectPending: got %+v err=%v", afterCAS, err)
	}
}
