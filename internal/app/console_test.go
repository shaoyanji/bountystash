package app

import (
	"net/http"
	"net/http/httptest"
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

func TestSplitListDropsBlanks(t *testing.T) {
	got := splitList(" https://a.example , ,https://b.example ")

	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Errorf("splitList = %v", got)
	}
}
