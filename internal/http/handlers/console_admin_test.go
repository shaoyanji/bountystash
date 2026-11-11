package handlers

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shaoyanji/bountystash/internal/service"
)

func adminProbe(store *stubConsoleStore, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	NewConsoleHandler(store, nil).HandleAdminMessages(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func storedMessage() service.ConsoleMessage {
	return service.ConsoleMessage{
		CreatedAt: time.Date(2026, 11, 11, 9, 30, 0, 0, time.UTC),
		Name:      "Ada Lovelace",
		Email:     "ada@example.com",
		Body:      "The cache stampede in the billing worker needs a lock.",
		Lang:      "en",
		Delivery:  "stored",
	}
}

func TestAdminMessagesRendersStoredRows(t *testing.T) {
	rec := adminProbe(&stubConsoleStore{messages: []service.ConsoleMessage{storedMessage()}}, "/admin/messages")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		"Ada Lovelace",
		"ada@example.com",
		"cache stampede in the billing worker",
		"2026-11-11 09:30 UTC",
		"1 shown",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("page is missing %q", want)
		}
	}

	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("cache-control = %q, want no-store", got)
	}
}

// The body is a stranger's text. If it reaches the document as markup, the page
// is a stored-XSS sink pointed at the operator.
func TestAdminMessagesEscapesTheBody(t *testing.T) {
	message := storedMessage()
	message.Body = `<script>fetch("/admin/messages")</script>`

	body := adminProbe(&stubConsoleStore{messages: []service.ConsoleMessage{message}}, "/admin/messages").Body.String()

	if strings.Contains(body, "<script>") {
		t.Error("the message body rendered as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Error("the escaped body is missing from the page")
	}
}

func TestAdminMessagesShowsDeliveryFailure(t *testing.T) {
	message := storedMessage()
	message.Delivery = "failed"
	reason := "resend: 422 invalid from"
	message.DeliveryError = &reason

	body := adminProbe(&stubConsoleStore{messages: []service.ConsoleMessage{message}}, "/admin/messages").Body.String()

	if !strings.Contains(body, "failed") || !strings.Contains(body, reason) {
		t.Error("a failed delivery is not shown with its reason")
	}
}

func TestAdminMessagesSaysWhenEmpty(t *testing.T) {
	body := adminProbe(&stubConsoleStore{}, "/admin/messages").Body.String()

	if !strings.Contains(body, "No messages yet.") {
		t.Error("an empty table is not stated")
	}
}

func TestAdminMessagesStoreErrorIs500(t *testing.T) {
	rec := adminProbe(&stubConsoleStore{messageErr: errors.New("database is down")}, "/admin/messages")

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
}

func TestAdminMessagesRejectsBadLimit(t *testing.T) {
	rec := adminProbe(&stubConsoleStore{}, "/admin/messages?limit=ten")

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}
