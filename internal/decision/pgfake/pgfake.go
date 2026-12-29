// Package pgfake is an in-process database/sql driver used only by tests. It
// does not parse SQL. Tests register handlers keyed by a substring of the
// statement text, and the driver supplies the pieces that matter for store
// correctness: transactions with rollback, per-tenant advisory locks held
// until the transaction ends, and the app.tenant_id setting.
package pgfake

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

// Handler executes one statement. It runs with DB.Mu held.
type Handler func(tx *Tx, query string, args []driver.Value) (cols []string, rows [][]driver.Value, err error)

type entry struct {
	contains string
	h        Handler
}

type failRule struct {
	contains string
	err      error
}

// DB is the shared fake server state.
type DB struct {
	Mu       sync.Mutex // guards test-owned tables; held around every handler call
	handlers []entry
	fails    []failRule
	log      []string
	lmu      sync.Mutex
	locks    map[string]*sync.Mutex
}

// New returns an empty fake server.
func New() *DB { return &DB{locks: map[string]*sync.Mutex{}} }

// Handle registers h for statements containing the substring. First match wins.
func (d *DB) Handle(contains string, h Handler) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	d.handlers = append(d.handlers, entry{contains, h})
}

// FailOn makes every statement containing the substring fail with err.
func (d *DB) FailOn(contains string, err error) {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	d.fails = append(d.fails, failRule{contains, err})
}

// ClearFailures removes all FailOn rules.
func (d *DB) ClearFailures() {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	d.fails = nil
}

// Statements returns a copy of the statement log.
func (d *DB) Statements() []string {
	d.Mu.Lock()
	defer d.Mu.Unlock()
	return append([]string(nil), d.log...)
}

// Open returns a *sql.DB backed by the fake server.
func (d *DB) Open() *sql.DB { return sql.OpenDB(connector{d}) }

// Tx is the per-transaction context passed to handlers.
type Tx struct {
	Tenant string // value of app.tenant_id set with set_config
	d      *DB
	undo   []func()
	held   map[string]*sync.Mutex
}

// OnRollback registers fn to undo a side effect if the transaction rolls back.
func (t *Tx) OnRollback(fn func()) { t.undo = append(t.undo, fn) }

func (t *Tx) lock(key string) {
	if _, ok := t.held[key]; ok {
		return
	}
	t.d.lmu.Lock()
	m, ok := t.d.locks[key]
	if !ok {
		m = &sync.Mutex{}
		t.d.locks[key] = m
	}
	t.d.lmu.Unlock()
	m.Lock()
	if t.held == nil {
		t.held = map[string]*sync.Mutex{}
	}
	t.held[key] = m
}

func (t *Tx) release() {
	for k, m := range t.held {
		m.Unlock()
		delete(t.held, k)
	}
}

func (t *Tx) rollback() {
	t.d.Mu.Lock()
	for i := len(t.undo) - 1; i >= 0; i-- {
		t.undo[i]()
	}
	t.undo = nil
	t.d.Mu.Unlock()
	t.release()
}

type connector struct{ d *DB }

func (c connector) Connect(context.Context) (driver.Conn, error) { return &conn{d: c.d}, nil }
func (c connector) Driver() driver.Driver                        { return drv{c.d} }

type drv struct{ d *DB }

func (d drv) Open(string) (driver.Conn, error) { return &conn{d: d.d}, nil }

type conn struct {
	d  *DB
	tx *Tx
}

func (c *conn) Prepare(q string) (driver.Stmt, error) { return &stmt{c: c, q: q}, nil }
func (c *conn) Close() error                          { return nil }
func (c *conn) Begin() (driver.Tx, error) {
	if c.tx != nil {
		return nil, errors.New("pgfake: nested transaction")
	}
	c.tx = &Tx{d: c.d}
	return c, nil
}

// BeginTx accepts (and ignores) isolation and read-only options.
func (c *conn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) { return c.Begin() }

func (c *conn) Commit() error {
	if c.tx == nil {
		return errors.New("pgfake: no transaction")
	}
	c.tx.release()
	c.tx = nil
	return nil
}
func (c *conn) Rollback() error {
	if c.tx == nil {
		return nil
	}
	c.tx.rollback()
	c.tx = nil
	return nil
}

type stmt struct {
	c *conn
	q string
}

func (s *stmt) Close() error  { return nil }
func (s *stmt) NumInput() int { return -1 }
func (s *stmt) Exec(args []driver.Value) (driver.Result, error) {
	cols, rows, err := s.run(args)
	_ = cols
	return driver.RowsAffected(len(rows)), err
}
func (s *stmt) Query(args []driver.Value) (driver.Rows, error) {
	cols, rows, err := s.run(args)
	if err != nil {
		return nil, err
	}
	if len(rows) > 0 && len(cols) != len(rows[0]) { // handlers may omit column names
		cols = make([]string, len(rows[0]))
		for i := range cols {
			cols[i] = fmt.Sprintf("c%d", i+1)
		}
	}
	return &rowset{cols: cols, rows: rows}, nil
}

func (s *stmt) run(args []driver.Value) ([]string, [][]driver.Value, error) {
	c, d := s.c, s.c.d
	auto := c.tx == nil
	tx := c.tx
	if auto {
		tx = &Tx{d: d}
	}
	finish := func(err error) {
		if !auto {
			return
		}
		if err != nil {
			tx.rollback()
		} else {
			tx.release()
		}
	}
	q := s.q
	switch {
	case strings.Contains(q, "pg_advisory_xact_lock"):
		key := fmt.Sprint(args[0])
		tx.lock(key)
		finish(nil)
		return []string{"pg_advisory_xact_lock"}, [][]driver.Value{{nil}}, nil
	case strings.Contains(q, "set_config("):
		tx.Tenant = fmt.Sprint(args[0])
		finish(nil)
		return []string{"set_config"}, [][]driver.Value{{tx.Tenant}}, nil
	}
	d.Mu.Lock()
	d.log = append(d.log, q)
	var h Handler
	var ferr error
	for _, f := range d.fails {
		if strings.Contains(q, f.contains) {
			ferr = f.err
			break
		}
	}
	if ferr == nil {
		for _, e := range d.handlers {
			if strings.Contains(q, e.contains) {
				h = e.h
				break
			}
		}
	}
	var cols []string
	var rows [][]driver.Value
	err := ferr
	if err == nil {
		if h == nil {
			err = fmt.Errorf("pgfake: no handler for statement: %.80s", q)
		} else {
			cols, rows, err = h(tx, q, args)
		}
	}
	d.Mu.Unlock()
	finish(err)
	return cols, rows, err
}

type rowset struct {
	cols []string
	rows [][]driver.Value
	i    int
}

func (r *rowset) Columns() []string { return r.cols }
func (r *rowset) Close() error      { return nil }
func (r *rowset) Next(dest []driver.Value) error {
	if r.i >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.i])
	r.i++
	return nil
}

// StateError mimics a server error carrying an SQLSTATE.
type StateError struct {
	Code string
	Msg  string
}

func (e *StateError) Error() string    { return fmt.Sprintf("ERROR: %s (SQLSTATE %s)", e.Msg, e.Code) }
func (e *StateError) SQLState() string { return e.Code }
