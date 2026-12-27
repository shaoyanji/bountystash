package app

import (
	"crypto/subtle"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/shaoyanji/bountystash/internal/console"
	"github.com/shaoyanji/bountystash/internal/events"
	"github.com/shaoyanji/bountystash/internal/http/handlers"
	"github.com/shaoyanji/bountystash/internal/service"
)

const consoleDefaultOrigins = "https://bountystash.com,https://www.bountystash.com,https://cv-resume-40q.pages.dev"

// ConsoleConfig is the console backend's runtime settings. It is separate from
// Config so the console's deploy cannot read the intake server's secrets.
type ConsoleConfig struct {
	Addr           string
	DatabaseURL    string
	AllowedOrigins []string
	ResendAPIKey   string
	ContactFrom    string
	ContactTo      string
	AdminToken     string
	// TrustForwardedFor is set by CONSOLE_TRUST_FORWARDED_FOR=1 when the API
	// is only reachable through the Pages worker or tunnel.
	TrustForwardedFor bool
}

func LoadConsoleConfig() ConsoleConfig {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8081"
	}

	origins := strings.TrimSpace(os.Getenv("ALLOWED_ORIGINS"))
	if origins == "" {
		origins = consoleDefaultOrigins
	}

	from := strings.TrimSpace(os.Getenv("CONTACT_FROM"))
	if from == "" {
		from = "Bountystash Contact <contact@bountystash.com>"
	}

	to := strings.TrimSpace(os.Getenv("CONTACT_TO"))
	if to == "" {
		to = "matt@bountystash.com"
	}

	return ConsoleConfig{
		Addr:           ":" + port,
		DatabaseURL:    os.Getenv("DATABASE_URL"),
		AllowedOrigins: splitList(origins),
		ResendAPIKey:   os.Getenv("RESEND_API_KEY"),
		ContactFrom:    from,
		ContactTo:      to,
		AdminToken:     strings.TrimSpace(os.Getenv("CONSOLE_ADMIN_TOKEN")),

		TrustForwardedFor: envTrue(os.Getenv("CONSOLE_TRUST_FORWARDED_FOR")),
	}
}

// NewConsoleRouter wires the backend the console calls: the public routes and a
// CORS allowlist, plus one operator page behind a token. There is no session, no
// cookie and no write route other than the contact form.
func NewConsoleRouter(cfg ConsoleConfig) (http.Handler, error) {
	db, err := openPostgres(cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}

	// The console only reads; an empty webhook URL makes the dispatcher a no-op.
	svc := service.NewService(db, events.NewDispatcher("", 16, 1))
	handler := handlers.NewConsoleHandler(svc, console.NewMailer(cfg.ResendAPIKey, cfg.ContactFrom, cfg.ContactTo))
	handler.TrustForwardedFor = cfg.TrustForwardedFor

	if cfg.AdminToken != "" && len(cfg.AdminToken) < minAdminTokenLength {
		log.Printf("console api: CONSOLE_ADMIN_TOKEN is %d characters; use at least %d", len(cfg.AdminToken), minAdminTokenLength)
	}

	r := chi.NewRouter()
	r.Use(corsMiddleware(cfg.AllowedOrigins))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	r.Get("/api/status", handler.HandleStatus)
	r.Get("/api/work", handler.HandleWorkList)
	r.Post("/api/contact", handler.HandleContact)
	r.Get("/admin/messages", adminGuard(cfg.AdminToken, handler.HandleAdminMessages))

	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found"})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
	})

	return r, nil
}

// corsMiddleware echoes an allowed Origin and nothing else. A wildcard is
// honoured as a wildcard rather than as an echo, so a misconfigured "*" cannot
// become a credentialed allowlist.
func corsMiddleware(allowed []string) func(http.Handler) http.Handler {
	set := make(map[string]struct{}, len(allowed))
	wildcard := false
	for _, origin := range allowed {
		origin = strings.ToLower(strings.TrimRight(strings.TrimSpace(origin), "/"))
		if origin == "*" {
			wildcard = true
			continue
		}
		if origin != "" {
			set[origin] = struct{}{}
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := strings.ToLower(strings.TrimRight(r.Header.Get("Origin"), "/"))
			if origin != "" {
				_, ok := set[origin]
				if ok || wildcard {
					if wildcard {
						w.Header().Set("Access-Control-Allow-Origin", "*")
					} else {
						w.Header().Set("Access-Control-Allow-Origin", r.Header.Get("Origin"))
						w.Header().Set("Vary", "Origin")
					}
					w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
					w.Header().Set("Access-Control-Max-Age", "86400")
				}
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// minAdminTokenLength is the point below which a token is not worth calling a
// secret: the admin page shows every enquiry and its sender's address.
const minAdminTokenLength = 24

// adminGuard gates the admin page on HTTP Basic, with the token as the password
// and any username. With no token configured the route answers 404 instead of
// 401, so a deploy that never set one does not advertise a page it would have to
// defend; with one configured, the comparison is constant-time and the realm
// tells a browser to prompt.
func adminGuard(token string, next http.HandlerFunc) http.HandlerFunc {
	if token == "" {
		return func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}
	}

	want := []byte(token)
	challenge := `Basic realm="bountystash console admin", charset="UTF-8"`

	return func(w http.ResponseWriter, r *http.Request) {
		_, password, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(password), want) != 1 {
			w.Header().Set("WWW-Authenticate", challenge)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// splitList turns a comma-separated env value into a list, dropping blanks.
func splitList(value string) []string {
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func envTrue(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
