package app

import (
	"os"
	"strings"

	mcpdecision "github.com/shaoyanji/bountystash/internal/mcp/decision"
)

// DecisionConfig configures the decision plane mounted at /mcp/decision and
// /api/v1/decision/*. The plane is disabled unless Tokens is set, so a deploy
// that never opted in exposes nothing.
type DecisionConfig struct {
	Tokens      string   // BOUNTYSTASH_DECISION_TOKENS, "tenant:token,..."
	Origins     []string // BOUNTYSTASH_DECISION_ORIGINS, Origin allowlist
	DefaultTier string   // BOUNTYSTASH_DECISION_DEFAULT_TIER, default sandbox
	Tiers       string   // BOUNTYSTASH_DECISION_TIERS, "tenant=tier,..."
	// Store is memory, file or postgres (BOUNTYSTASH_DECISION_STORE). Empty
	// means file when DataFile is set, otherwise memory. postgres reuses the
	// DATABASE_URL pool and needs migrations 0008 and 0009.
	Store     string
	DataFile  string // BOUNTYSTASH_DECISION_DATA, JSON-lines ledger
	UsageFile string // BOUNTYSTASH_DECISION_USAGE_DATA, JSON-lines usage log
}

// Enabled reports whether the decision plane should be mounted.
func (d DecisionConfig) Enabled() bool { return strings.TrimSpace(d.Tokens) != "" }

// partlyConfigured reports settings that have no effect without tokens.
func (d DecisionConfig) partlyConfigured() bool {
	return d.Store != "" || d.DataFile != "" || d.UsageFile != "" || d.Tiers != "" || d.DefaultTier != "" || len(d.Origins) > 0
}

// Config holds runtime settings for the web server.
type Config struct {
	Addr        string
	DatabaseURL string
	WebhookURL  string
	SupabaseURL string
	SupabaseKey string
	Decision    DecisionConfig
}

// LoadConfig reads configuration from environment with safe defaults.
func LoadConfig() Config {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	return Config{
		Addr:        ":" + port,
		DatabaseURL: os.Getenv("DATABASE_URL"),
		WebhookURL:  os.Getenv("WEBHOOK_URL"),
		SupabaseURL: os.Getenv("SUPABASE_URL"),
		SupabaseKey: os.Getenv("SUPABASE_KEY"),
		Decision: DecisionConfig{
			Tokens:      os.Getenv(mcpdecision.EnvTokens),
			Origins:     mcpdecision.SplitList(os.Getenv(mcpdecision.EnvOrigins)),
			DefaultTier: os.Getenv(mcpdecision.EnvDefaultTier),
			Tiers:       os.Getenv(mcpdecision.EnvTiers),
			Store:       strings.ToLower(strings.TrimSpace(os.Getenv("BOUNTYSTASH_DECISION_STORE"))),
			DataFile:    os.Getenv("BOUNTYSTASH_DECISION_DATA"),
			UsageFile:   os.Getenv("BOUNTYSTASH_DECISION_USAGE_DATA"),
		},
	}
}
