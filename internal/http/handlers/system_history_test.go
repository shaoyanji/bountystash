package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/service"
)

// The system-wide /history page and the per-work history page render the same
// template, but they were handed different structs. The template evaluates
// .WorkID, so the system page failed at execute time — after the status line was
// written — and every visitor got a truncated 200 instead of an error.
func TestHandleSystemHistoryRendersCompletePage(t *testing.T) {
	h, err := NewDraftHandler(stubService{
		recentEvents: func(context.Context, int) ([]service.Event, error) {
			return []service.Event{{
				ID:        "evt-1",
				EventType: "intake_received",
				Payload:   []byte(`{"source":"service"}`),
				CreatedAt: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC),
			}}, nil
		},
	})
	if err != nil {
		t.Fatalf("new draft handler: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/history", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()

	h.HandleSystemHistory(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "template render error") {
		t.Fatalf("template failed during execution:\n%s", body)
	}
	if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Fatalf("page is truncated:\n%s", body)
	}
	if !strings.Contains(body, "Recent activity") {
		t.Fatalf("system history page rendered the wrong heading:\n%s", body)
	}
	if !strings.Contains(body, "Intake accepted") {
		t.Fatalf("event summary missing from page:\n%s", body)
	}
}
