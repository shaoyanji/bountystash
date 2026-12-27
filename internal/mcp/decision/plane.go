package decision

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/shaoyanji/bountystash/internal/decision/workflow"
)

// Environment variables shared by the standalone command and the main web
// server, so both are configured the same way.
const (
	EnvTokens      = "BOUNTYSTASH_DECISION_TOKENS"       // "tenant:token,..." (>= 16 bytes each)
	EnvOrigins     = "BOUNTYSTASH_DECISION_ORIGINS"      // comma-separated Origin allowlist
	EnvDefaultTier = "BOUNTYSTASH_DECISION_DEFAULT_TIER" // sandbox | desk | enterprise
	EnvTiers       = "BOUNTYSTASH_DECISION_TIERS"        // "tenant=tier,..."
)

// ParseTierSpec parses "tenant=tier,tenant2=tier".
func ParseTierSpec(spec string) (map[string]Tier, error) {
	out := map[string]Tier{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok || !workflow.ValidID(k) {
			return nil, fmt.Errorf("%q must be tenant=tier", part)
		}
		t, err := ParseTier(v)
		if err != nil {
			return nil, err
		}
		out[k] = t
	}
	return out, nil
}

// SplitList splits a comma-separated list and drops blanks.
func SplitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// PlaneConfig assembles the decision plane.
type PlaneConfig struct {
	// Tokens is the "tenant:token,..." bearer-token list. Empty means the HTTP
	// surface is not built (stdio use) unless RequireTokens is set.
	Tokens        string
	RequireTokens bool

	AllowedOrigins []string
	DefaultTier    string // "" means sandbox
	TierSpec       string // "tenant=tier,..."

	// DB selects PostgreSQL for the ledger and usage store. It cannot be
	// combined with DataFile or UsageFile.
	DB *sql.DB
	// DataFile is a JSON-lines ledger file. When set without UsageFile, usage
	// is stored in DataFile + ".usage".
	DataFile  string
	UsageFile string

	Version string
	Now     func() time.Time
}

// Plane is the assembled decision plane.
type Plane struct {
	Server *Server
	// HTTP is nil when no tokens were configured.
	HTTP   *HTTP
	Store  workflow.Store
	Meter  MeterStore
	closer []io.Closer
}

// Handler returns the HTTP handler (/mcp/decision and /api/v1/decision/*), or
// nil when no tokens were configured.
func (p *Plane) Handler() http.Handler {
	if p.HTTP == nil {
		return nil
	}
	return p.HTTP.Handler()
}

// Close releases files opened by NewPlane. It does not close a caller's DB.
func (p *Plane) Close() error {
	var errs []error
	for _, c := range p.closer {
		errs = append(errs, c.Close())
	}
	p.closer = nil
	return errors.Join(errs...)
}

// NewPlane validates cfg and builds the stores, engine, limiter and handler.
// Nothing is opened until all configuration has been validated.
func NewPlane(cfg PlaneConfig) (*Plane, error) {
	var auth Authenticator
	if strings.TrimSpace(cfg.Tokens) != "" || cfg.RequireTokens {
		a, err := ParseTokens(cfg.Tokens)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvTokens, err)
		}
		auth = a
	}
	tierName := cfg.DefaultTier
	if tierName == "" {
		tierName = string(TierSandbox)
	}
	tier, err := ParseTier(tierName)
	if err != nil {
		return nil, fmt.Errorf("default tier: %w", err)
	}
	static, err := ParseTierSpec(cfg.TierSpec)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", EnvTiers, err)
	}
	if cfg.DB != nil && (cfg.DataFile != "" || cfg.UsageFile != "") {
		return nil, errors.New("PostgreSQL cannot be combined with a data file or usage file")
	}

	p := &Plane{Store: workflow.NewMemStore(), Meter: NewMemMeter()}
	fail := func(err error) (*Plane, error) { _ = p.Close(); return nil, err }
	switch {
	case cfg.DB != nil:
		p.Store, p.Meter = workflow.NewPGStore(cfg.DB), NewPGMeter(cfg.DB)
	case cfg.DataFile != "":
		fs, err := workflow.OpenFileStore(cfg.DataFile)
		if err != nil {
			return fail(err)
		}
		p.closer = append(p.closer, fs)
		p.Store = fs
		usage := cfg.UsageFile
		if usage == "" {
			usage = cfg.DataFile + ".usage"
		}
		fm, err := OpenFileMeter(usage)
		if err != nil {
			return fail(err)
		}
		p.closer = append(p.closer, fm)
		p.Meter = fm
	case cfg.UsageFile != "":
		fm, err := OpenFileMeter(cfg.UsageFile)
		if err != nil {
			return fail(err)
		}
		p.closer = append(p.closer, fm)
		p.Meter = fm
	}

	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	ledger := workflow.NewLedger(p.Store, func() string { return now().UTC().Format(time.RFC3339) })
	p.Server = &Server{Engine: &Engine{L: ledger}, Version: cfg.Version}
	if auth != nil {
		lim := NewLimiter(p.Meter, tier, static)
		lim.Now = now
		p.HTTP = &HTTP{Server: p.Server, Auth: auth, AllowedOrigins: cfg.AllowedOrigins,
			Limiter: lim, Meter: p.Meter, Now: now}
	}
	return p, nil
}
