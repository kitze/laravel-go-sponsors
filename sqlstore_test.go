package sponsors

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"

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
