package console

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMailerSendsThroughResend(t *testing.T) {
	var (
		auth    string
		payload map[string]any
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("authorization")
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	mailer := NewMailer("re_test", "contact@bountystash.com", "matt@bountystash.com")
	mailer.Endpoint = server.URL

	if err := mailer.Send(context.Background(), "Ada", "ada@example.com", "hello from the console"); err != nil {
		t.Fatalf("send: %v", err)
	}

	if auth != "Bearer re_test" {
		t.Errorf("authorization = %q", auth)
	}
	if payload["reply_to"] != "ada@example.com" {
		t.Errorf("reply_to = %v", payload["reply_to"])
	}
	subject, _ := payload["subject"].(string)
	if !strings.Contains(subject, "Ada") {
		t.Errorf("subject = %q", subject)
	}
}

func TestMailerReportsProviderFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"message":"domain not verified"}`))
	}))
	defer server.Close()

	mailer := NewMailer("re_test", "contact@bountystash.com", "matt@bountystash.com")
	mailer.Endpoint = server.URL

	err := mailer.Send(context.Background(), "Ada", "ada@example.com", "hello from the console")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), "domain not verified") {
		t.Errorf("error = %v, want the status and the provider's reason", err)
	}
}

func TestMailerWithoutKeyIsNotConfigured(t *testing.T) {
	mailer := NewMailer("  ", "contact@bountystash.com", "matt@bountystash.com")

	if mailer.Configured() {
		t.Error("blank key reported as configured")
	}
	if err := mailer.Send(context.Background(), "Ada", "ada@example.com", "hello"); err == nil {
		t.Error("expected the unconfigured mailer to refuse")
	}
}
