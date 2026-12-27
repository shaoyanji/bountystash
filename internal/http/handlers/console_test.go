package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/shaoyanji/bountystash/internal/service"
)

type stubConsoleStore struct {
	recorded   []service.ContactInput
	recordErr  error
	markedID   string
	markedAs   string
	markErr    error
	stats      service.ConsoleStats
	statsErr   error
	work       []service.WorkSummary
	workErr    error
	messages   []service.ConsoleMessage
	messageErr error
}

func (s *stubConsoleStore) RecordContact(_ context.Context, in service.ContactInput) (string, error) {
	if s.recordErr != nil {
		return "", s.recordErr
	}
	s.recorded = append(s.recorded, in)
	return "5b1c0f6e-0000-4000-8000-000000000001", nil
}

func (s *stubConsoleStore) MarkContactDelivery(_ context.Context, id, delivery, _ string) error {
	s.markedID, s.markedAs = id, delivery
	return s.markErr
}

func (s *stubConsoleStore) ConsoleStats(context.Context) (service.ConsoleStats, error) {
	return s.stats, s.statsErr
}

func (s *stubConsoleStore) ListPublicWork(context.Context, int) ([]service.WorkSummary, error) {
	return s.work, s.workErr
}

func (s *stubConsoleStore) ListConsoleMessages(context.Context, int) ([]service.ConsoleMessage, error) {
	return s.messages, s.messageErr
}

type stubMailer struct {
	configured bool
	err        error
	sent       int
}

func (m *stubMailer) Configured() bool { return m.configured }

func (m *stubMailer) Send(context.Context, string, string, string) error {
	if m.err != nil {
		return m.err
	}
	m.sent++
	return nil
}

func contactForm(values map[string]string) *http.Request {
	form := url.Values{}
	for key, value := range values {
		form.Set(key, value)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/contact", strings.NewReader(form.Encode()))
	req.Header.Set("content-type", "application/x-www-form-urlencoded")
	return req
}

func validContact() map[string]string {
	return map[string]string{
		"name":    "Ada Lovelace",
		"email":   "ada@example.com",
		"message": "I would like to talk about deterministic intake for our ledger.",
		"lang":    "en",
	}
}

func TestConsoleStatusReportsStats(t *testing.T) {
	store := &stubConsoleStore{stats: service.ConsoleStats{WorkItems: 3, Messages: 2}}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`"database":"ok"`, `"work_items":3`, `"messages":2`, `"service":"bountystash-console-api"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %s: %s", want, body)
		}
	}
}

func TestConsoleStatusDatabaseErrorIs503(t *testing.T) {
	store := &stubConsoleStore{statsErr: errors.New("connection refused")}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"database":"error"`) {
		t.Errorf("body does not name the failure: %s", rec.Body.String())
	}
}

func TestConsoleWorkListIsJSON(t *testing.T) {
	store := &stubConsoleStore{work: []service.WorkSummary{
		{ID: "a", Title: "Deterministic intake", Status: "open"},
		{ID: "b", Title: "Telemetry platform", Status: "review"},
	}}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleWorkList(rec, httptest.NewRequest(http.MethodGet, "/api/work", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"count":2`) || !strings.Contains(body, "Deterministic intake") {
		t.Errorf("unexpected body: %s", body)
	}
	if got := rec.Header().Get("Cache-Control"); got == "" {
		t.Error("expected a cache header on the public list")
	}
}

func TestConsoleWorkListRejectsBadLimit(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/work?limit=lots", nil)

	NewConsoleHandler(&stubConsoleStore{}, nil).HandleWorkList(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestConsoleContactStoresAndRedirects(t *testing.T) {
	store := &stubConsoleStore{}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleContact(rec, contactForm(validContact()))

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/contact/thanks/" {
		t.Errorf("location = %q, want /contact/thanks/", got)
	}
	if len(store.recorded) != 1 {
		t.Fatalf("stored %d messages, want 1", len(store.recorded))
	}
	got := store.recorded[0]
	if got.Name != "Ada Lovelace" || got.Email != "ada@example.com" || got.Lang != "en" {
		t.Errorf("unexpected input: %+v", got)
	}
	if got.RemoteAddr != "192.0.2.1" {
		t.Errorf("remote addr = %q, want the address without a port", got.RemoteAddr)
	}
}

func TestConsoleContactGermanRedirect(t *testing.T) {
	form := validContact()
	form["lang"] = "de"
	rec := httptest.NewRecorder()

	NewConsoleHandler(&stubConsoleStore{}, nil).HandleContact(rec, contactForm(form))

	if got := rec.Header().Get("Location"); got != "/de/kontakt/danke/" {
		t.Errorf("location = %q, want the German thanks page", got)
	}
}

func TestConsoleContactDefaultsLanguage(t *testing.T) {
	tests := []struct {
		name string
		form func(map[string]string)
		want string
	}{
		{"missing", func(f map[string]string) { delete(f, "lang") }, "en"},
		{"unknown", func(f map[string]string) { f["lang"] = "fr" }, "en"},
		{"german", func(f map[string]string) { f["lang"] = "de" }, "de"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			form := validContact()
			test.form(form)
			store := &stubConsoleStore{}

			NewConsoleHandler(store, nil).HandleContact(httptest.NewRecorder(), contactForm(form))

			if len(store.recorded) != 1 {
				t.Fatalf("stored %d messages, want 1", len(store.recorded))
			}
			if got := store.recorded[0].Lang; got != test.want {
				t.Errorf("lang = %q, want %q", got, test.want)
			}
		})
	}
}

func TestConsoleContactHoneypotStoresNothing(t *testing.T) {
	form := validContact()
	form["website"] = "https://spam.example"
	store := &stubConsoleStore{}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleContact(rec, contactForm(form))

	if rec.Code != http.StatusSeeOther {
		t.Errorf("status = %d, want 303 for a bot", rec.Code)
	}
	if len(store.recorded) != 0 {
		t.Errorf("a filled honeypot stored %d messages", len(store.recorded))
	}
}

func TestConsoleContactValidation(t *testing.T) {
	longMessage := strings.Repeat("a", contactMaxMessage+1)

	tests := []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"empty name", func(f map[string]string) { f["name"] = "   " }},
		{"long name", func(f map[string]string) { f["name"] = strings.Repeat("a", contactMaxName+1) }},
		{"bad email", func(f map[string]string) { f["email"] = "not-an-address" }},
		{"short message", func(f map[string]string) { f["message"] = "too short" }},
		{"long message", func(f map[string]string) { f["message"] = longMessage }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			form := validContact()
			test.mutate(form)
			store := &stubConsoleStore{}
			rec := httptest.NewRecorder()

			NewConsoleHandler(store, nil).HandleContact(rec, contactForm(form))

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			if len(store.recorded) != 0 {
				t.Errorf("an invalid form was stored")
			}
		})
	}
}

func TestConsoleContactCollapsesHeaderInjection(t *testing.T) {
	form := validContact()
	form["name"] = "Ada\r\nBcc: someone@example.com"
	store := &stubConsoleStore{}

	NewConsoleHandler(store, nil).HandleContact(httptest.NewRecorder(), contactForm(form))

	if len(store.recorded) != 1 {
		t.Fatalf("stored %d messages, want 1", len(store.recorded))
	}
	if got := store.recorded[0].Name; strings.ContainsAny(got, "\r\n") {
		t.Errorf("name still carries a newline: %q", got)
	}
}

func TestConsoleContactStoreFailureIs502(t *testing.T) {
	store := &stubConsoleStore{recordErr: errors.New("database is down")}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, nil).HandleContact(rec, contactForm(validContact()))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "mailto:matt@bountystash.com") {
		t.Errorf("no fallback address in: %s", rec.Body.String())
	}
}

func TestConsoleContactMarksDelivered(t *testing.T) {
	store := &stubConsoleStore{}
	mailer := &stubMailer{configured: true}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, mailer).HandleContact(rec, contactForm(validContact()))

	if mailer.sent != 1 {
		t.Errorf("sent %d messages, want 1", mailer.sent)
	}
	if store.markedAs != "sent" {
		t.Errorf("delivery = %q, want sent", store.markedAs)
	}
	if rec.Code != http.StatusSeeOther {
		t.Errorf("status = %d, want 303", rec.Code)
	}
}

// A stored message is never thrown away because the mail provider failed: the
// row stays, the delivery column names the failure, and the visitor is thanked.
func TestConsoleContactMailFailureKeepsMessage(t *testing.T) {
	store := &stubConsoleStore{}
	mailer := &stubMailer{configured: true, err: errors.New("resend answered 500")}
	rec := httptest.NewRecorder()

	NewConsoleHandler(store, mailer).HandleContact(rec, contactForm(validContact()))

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 so the visitor is not told to resend", rec.Code)
	}
	if len(store.recorded) != 1 {
		t.Errorf("message was not kept")
	}
	if store.markedAs != "failed" {
		t.Errorf("delivery = %q, want failed", store.markedAs)
	}
}

func TestConsoleContactUnconfiguredMailerStillStores(t *testing.T) {
	store := &stubConsoleStore{}
	mailer := &stubMailer{configured: false}

	NewConsoleHandler(store, mailer).HandleContact(httptest.NewRecorder(), contactForm(validContact()))

	if len(store.recorded) != 1 {
		t.Errorf("message was not stored")
	}
	if mailer.sent != 0 {
		t.Errorf("sent without a key")
	}
}

func TestConsoleClientIPForwardedForIsOptIn(t *testing.T) {
	cases := []struct {
		name   string
		trust  bool
		header string
		wantIP string
	}{
		{"ignored by default", false, "203.0.113.9", "192.0.2.1"},
		{"trusted first entry", true, "203.0.113.9, 10.0.0.1", "203.0.113.9"},
		{"trusted ipv6", true, "2001:db8::1", "2001:db8::1"},
		{"invalid falls back", true, "not-an-ip", "192.0.2.1"},
		{"empty falls back", true, "", "192.0.2.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubConsoleStore{}
			handler := NewConsoleHandler(store, nil)
			handler.TrustForwardedFor = tc.trust
			req := contactForm(validContact())
			if tc.header != "" {
				req.Header.Set("X-Forwarded-For", tc.header)
			}

			handler.HandleContact(httptest.NewRecorder(), req)

			if len(store.recorded) != 1 || store.recorded[0].RemoteAddr != tc.wantIP {
				t.Fatalf("recorded = %+v, want remote addr %s", store.recorded, tc.wantIP)
			}
		})
	}
}
