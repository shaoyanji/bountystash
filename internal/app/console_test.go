package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func corsProbe(origin string, method string) *httptest.ResponseRecorder {
	handler := corsMiddleware([]string{"https://bountystash.com", "https://cv-resume-40q.pages.dev"})(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

	req := httptest.NewRequest(method, "/api/status", nil)
	if origin != "" {
		req.Header.Set("origin", origin)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestCORSAllowsListedOrigin(t *testing.T) {
	rec := corsProbe("https://bountystash.com", http.MethodGet)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://bountystash.com" {
		t.Errorf("allow-origin = %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Origin" {
		t.Errorf("vary = %q, want Origin", got)
	}
}

func TestCORSAllowsPagesPreview(t *testing.T) {
	rec := corsProbe("https://cv-resume-40q.pages.dev", http.MethodGet)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got == "" {
		t.Error("preview origin was refused")
	}
}

func TestCORSRefusesUnknownOrigin(t *testing.T) {
	rec := corsProbe("https://evil.example", http.MethodGet)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("allow-origin = %q, want empty", got)
	}
}

func TestCORSPreflightIs204(t *testing.T) {
	rec := corsProbe("https://bountystash.com", http.MethodOptions)

	if rec.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got == "" {
		t.Error("preflight answered without allow-methods")
	}
}

func adminPage(token string, credentials []string) *httptest.ResponseRecorder {
	reached := false
	handler := adminGuard(token, func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/messages", nil)
	if credentials != nil {
		req.SetBasicAuth(credentials[0], credentials[1])
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	rec.Header().Set("X-Reached", map[bool]string{true: "yes", false: "no"}[reached])
	return rec
}

func TestAdminGuardIs404WithoutToken(t *testing.T) {
	rec := adminPage("", nil)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("an unconfigured route challenged with %q", got)
	}
}

func TestAdminGuardChallengesWithoutCredentials(t *testing.T) {
	rec := adminPage("a-token-long-enough-to-count", nil)

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); !strings.Contains(got, "Basic") {
		t.Errorf("www-authenticate = %q, want a Basic challenge", got)
	}
}

func TestAdminGuardRejectsWrongToken(t *testing.T) {
	rec := adminPage("a-token-long-enough-to-count", []string{"operator", "a-token-long-enough-to-counX"})

	if rec.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("X-Reached"); got != "no" {
		t.Error("the page ran for a wrong token")
	}
}

func TestAdminGuardAcceptsTheToken(t *testing.T) {
	rec := adminPage("a-token-long-enough-to-count", []string{"operator", "a-token-long-enough-to-count"})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("X-Reached"); got != "yes" {
		t.Error("the page never ran for the right token")
	}
}

func TestSplitListDropsBlanks(t *testing.T) {
	got := splitList(" https://a.example , ,https://b.example ")

	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Errorf("splitList = %v", got)
	}
}
