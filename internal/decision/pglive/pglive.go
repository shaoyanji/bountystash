// Package pglive is a test helper for running the decision plane's PostgreSQL
// stores against a real server. It is imported only from _test.go files.
//
// Open skips the calling test unless BOUNTYSTASH_TEST_PG_DSN is set. The DSN
// must be a direct (non-pooled) connection: the stores rely on
// transaction-scoped advisory locks and set_config(..., true).
//
// Each Open creates a scratch schema, applies every file in db/migrations to
// it, and drops the schema (and any roles it created) when the test ends.
package pglive

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// EnvDSN is the environment variable holding the test server DSN.
const EnvDSN = "BOUNTYSTASH_TEST_PG_DSN"

// Env is a migrated scratch schema on a real server.
type Env struct {
	T      *testing.T
	Schema string
	// Owner is a pool connected as the DSN's role (usually the database
	// owner, which may bypass row-level security) with search_path set to
	// the scratch schema.
	Owner *sql.DB

	dsn   string
	roles []string
	admin *sql.DB
}

// Open creates the scratch schema and applies the migrations.
func Open(t *testing.T) *Env {
	t.Helper()
	dsn := os.Getenv(EnvDSN)
	if dsn == "" {
		t.Skip(EnvDSN + " not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(redact(err, dsn))
	}
	t.Cleanup(func() { admin.Close() })
	e := &Env{T: t, Schema: fmt.Sprintf("bs_decision_test_%d", time.Now().UnixNano()), dsn: dsn, admin: admin}
	if _, err := admin.Exec("CREATE SCHEMA " + e.Schema); err != nil {
		t.Fatal(redact(err, dsn))
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + e.Schema + " CASCADE"); err != nil {
			t.Errorf("drop scratch schema %s: %v", e.Schema, redact(err, dsn))
		}
		// Roles are cluster-wide. Dropping the schema first removes every
		// privilege they hold, so DROP ROLE needs no DROP OWNED BY (which
		// Neon's owner role is not allowed to run for roles it created).
		for _, r := range e.roles {
			if _, err := admin.Exec("DROP ROLE IF EXISTS " + r); err != nil {
				t.Errorf("drop role %s: %v", r, redact(err, dsn))
			}
		}
	})
	e.Owner = e.open(dsn)
	var cur string
	if err := e.Owner.QueryRow(`SELECT current_schema()`).Scan(&cur); err != nil || cur != e.Schema {
		t.Fatalf("scratch schema not selected: current_schema=%q err=%v", cur, redact(err, dsn))
	}
	files, err := filepath.Glob(filepath.Join(migrationsDir(), "00*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found in %s", migrationsDir())
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.Owner.Exec(string(b)); err != nil {
			t.Fatalf("migration %s: %v", filepath.Base(f), redact(err, dsn))
		}
	}
	return e
}

func migrationsDir() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "db", "migrations")
}

// open returns a pool for dsn whose connections run in the scratch schema.
//
// The schema is selected with SET search_path after each connection is made,
// not with a search_path startup parameter: Neon's proxy silently drops that
// parameter, which would put the migrations in public.
func (e *Env) open(dsn string) *sql.DB {
	e.T.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		e.T.Fatal("parse DSN")
	}
	schema := e.Schema
	cfg.AfterConnect = func(ctx context.Context, c *pgconn.PgConn) error {
		return c.Exec(ctx, "SET search_path TO "+schema).Close()
	}
	db := stdlib.OpenDB(*cfg)
	e.T.Cleanup(func() { db.Close() })
	return db
}

// NewOwnerPool returns another pool as the DSN's role, so two pools can model
// two server processes sharing one database.
func (e *Env) NewOwnerPool() *sql.DB { return e.open(e.dsn) }

// OwnerBypassesRLS reports whether the DSN's role ignores row-level security
// (superuser or BYPASSRLS), in which case tests as that role cannot show RLS.
func (e *Env) OwnerBypassesRLS() bool {
	e.T.Helper()
	var bypass bool
	if err := e.admin.QueryRow(`SELECT rolbypassrls OR rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&bypass); err != nil {
		e.T.Fatal(redact(err, e.dsn))
	}
	return bypass
}

// AppRole creates a login role that owns nothing, cannot bypass RLS, and has
// only table privileges (including TRUNCATE) in the scratch schema. It returns
// a pool connected as that role. The role is dropped when the test ends.
func (e *Env) AppRole() *sql.DB {
	e.T.Helper()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		e.T.Fatal(err)
	}
	role := "bs_app_" + hex.EncodeToString(rnd[:])
	var pw [16]byte
	if _, err := rand.Read(pw[:]); err != nil {
		e.T.Fatal(err)
	}
	password := hex.EncodeToString(pw[:])
	stmts := []string{
		fmt.Sprintf(`CREATE ROLE %s LOGIN PASSWORD '%s' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`, role, password),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA %s TO %s`, e.Schema, role),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE, TRUNCATE ON ALL TABLES IN SCHEMA %s TO %s`, e.Schema, role),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA %s TO %s`, e.Schema, role),
	}
	for _, s := range stmts {
		if _, err := e.admin.Exec(s); err != nil {
			e.T.Fatalf("create app role: %v", redact(err, e.dsn))
		}
	}
	e.roles = append(e.roles, role)
	u, err := url.Parse(e.dsn)
	if err != nil {
		e.T.Fatal("parse DSN")
	}
	u.User = url.UserPassword(role, password)
	return e.open(u.String())
}

// redact removes the DSN from an error message.
func redact(err error, dsn string) error {
	if err == nil || dsn == "" {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), dsn, "<DSN>"))
}
