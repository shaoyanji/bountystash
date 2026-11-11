// Package console is the delivery half of the console backend: one message, one
// request to Resend. It is deliberately not part of the intake engine, which
// knows nothing about visitors.
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultEndpoint is Resend's send API. The console used it from the Pages
// worker because bountystash.com already signs with the domain's DKIM key.
const DefaultEndpoint = "https://api.resend.com/emails"

// Mailer sends one contact message. A zero APIKey means delivery is off and the
// message stays in Postgres, which is the intended degraded mode.
type Mailer struct {
	APIKey   string
	From     string
	To       string
	Endpoint string
	Client   *http.Client
}

func NewMailer(apiKey, from, to string) *Mailer {
	return &Mailer{
		APIKey:   strings.TrimSpace(apiKey),
		From:     from,
		To:       to,
		Endpoint: DefaultEndpoint,
		Client:   &http.Client{Timeout: 10 * time.Second},
	}
}

func (m *Mailer) Configured() bool { return m.APIKey != "" }

// Send delivers the message and returns why it failed, or nil. The caller keeps
// the stored row either way.
func (m *Mailer) Send(ctx context.Context, name, replyTo, body string) error {
	if !m.Configured() {
		return fmt.Errorf("no API key configured")
	}

	payload := map[string]any{
		"from":     m.From,
		"to":       []string{m.To},
		"reply_to": replyTo,
		"subject":  "bountystash.com contact — " + name,
		"text":     "Name: " + name + "\nEmail: " + replyTo + "\n\n" + body + "\n",
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode message: %w", err)
	}

	endpoint := m.Endpoint
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("authorization", "Bearer "+m.APIKey)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("user-agent", "bountystash-console-api/1.0")

	client := m.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("post to resend: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}

	detail, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
	return fmt.Errorf("resend answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
}
