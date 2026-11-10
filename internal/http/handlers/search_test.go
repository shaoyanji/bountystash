package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/service"
)

func searchStub(t *testing.T, gotLimit *int) stubService {
	t.Helper()
	return stubService{
		searchWork: func(_ context.Context, query string, limit int) ([]service.WorkSummary, error) {
			if gotLimit != nil {
				*gotLimit = limit
			}
			return []service.WorkSummary{
				{
					ID:         "9d6f4a3e-1f2b-4c5d-8e9f-0a1b2c3d4e5f",
					Title:      "Fix " + query,
					Kind:       "bounty",
					Visibility: "public",
					Status:     "open",
					CreatedAt:  time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
				},
			}, nil
		},
	}
}

func TestHandleSearchBrowserRendersHTML(t *testing.T) {
	h := NewSearchHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/search?q=auth", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("content-type = %q, want html", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Results for &#34;auth&#34;") && !strings.Contains(body, `Results for "auth"`) {
		t.Fatalf("body missing search heading:\n%s", body)
	}
	if !strings.Contains(body, "/work/9d6f4a3e-1f2b-4c5d-8e9f-0a1b2c3d4e5f") {
		t.Fatalf("body missing result link:\n%s", body)
	}
}

func TestHandleSearchNonBrowserReturnsJSON(t *testing.T) {
	h := NewSearchHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/search?q=auth", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("content-type = %q, want json", got)
	}

	var payload struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
		Count int    `json:"count"`
		Items []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Query != "auth" || payload.Count != 1 || payload.Limit != defaultListLimit {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if payload.Items[0].Title != "Fix auth" {
		t.Fatalf("title = %q, want %q", payload.Items[0].Title, "Fix auth")
	}
}

func TestHandleSearchMissingQueryBrowserRedirectsHome(t *testing.T) {
	h := NewSearchHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusSeeOther)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("location = %q, want /", loc)
	}
}

func TestHandleSearchMissingQueryNonBrowserIsReadable(t *testing.T) {
	h := NewSearchHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/search", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !strings.Contains(payload.Error, "q") {
		t.Fatalf("error = %q, want it to name the missing parameter", payload.Error)
	}
}

func TestHandleSearchInvalidLimitRejected(t *testing.T) {
	h := NewSearchHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/search?q=auth&limit=abc", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleSearchLimitAboveMaximumFallsBack(t *testing.T) {
	gotLimit := 0
	h := NewSearchHandler(searchStub(t, &gotLimit))

	req := httptest.NewRequest(http.MethodGet, "/search?q=auth&limit=500", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotLimit != defaultListLimit {
		t.Fatalf("service limit = %d, want %d", gotLimit, defaultListLimit)
	}
}

func TestHandleSearchServiceError(t *testing.T) {
	h := NewSearchHandler(stubService{
		searchWork: func(context.Context, string, int) ([]service.WorkSummary, error) {
			return nil, context.DeadlineExceeded
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/search?q=auth", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestHandleExamplesIndexBrowserRendersHTML(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/examples", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	HandleExamplesIndex(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Fatalf("content-type = %q, want html", got)
	}
	body := rec.Body.String()
	for _, needle := range []string{"/examples/auth-loop", "/examples/webhook-rfq", "/examples/pipeline-rfp"} {
		if !strings.Contains(body, needle) {
			t.Fatalf("body missing %q:\n%s", needle, body)
		}
	}
}

func TestHandleExamplesIndexNonBrowserReturnsJSON(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/examples", nil)
	req.Header.Set("User-Agent", "curl/8.0.1")
	rec := httptest.NewRecorder()

	HandleExamplesIndex(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var payload struct {
		Examples []struct {
			Slug string `json:"slug"`
		} `json:"examples"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload.Count != 3 || len(payload.Examples) != 3 {
		t.Fatalf("count = %d, examples = %d, want 3", payload.Count, len(payload.Examples))
	}
}

func TestAPISearchStaysJSONForBrowserRequests(t *testing.T) {
	h := NewAPIHandler(searchStub(t, nil))

	req := httptest.NewRequest(http.MethodGet, "/api/search?q=auth&format=html", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("content-type = %q, want json", got)
	}
}

func TestAPISearchMissingQuery(t *testing.T) {
	h := NewAPIHandler(searchStub(t, nil))
	req := httptest.NewRequest(http.MethodGet, "/api/search", nil)
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestAPISearchInvalidLimit(t *testing.T) {
	h := NewAPIHandler(searchStub(t, nil))
	req := httptest.NewRequest(http.MethodGet, "/api/search?q=auth&limit=many", nil)
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestAPISearchServiceError(t *testing.T) {
	h := NewAPIHandler(stubService{
		searchWork: func(context.Context, string, int) ([]service.WorkSummary, error) {
			return nil, context.Canceled
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/search?q=auth", nil)
	rec := httptest.NewRecorder()

	h.HandleSearch(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}
