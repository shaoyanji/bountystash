package handlers

import (
	"bytes"
	"context"
	"html/template"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shaoyanji/bountystash/internal/service"
	"github.com/shaoyanji/bountystash/internal/version"
)

// Limits are the Pages worker's, kept identical so the proxy mode and the
// local mode of /api/contact accept and reject the same forms.
const (
	contactMaxBody    = 64 << 10
	contactMaxName    = 80
	contactMaxEmail   = 200
	contactMaxMessage = 4000
	contactMinMessage = 20

	contactThanksEN = "/contact/thanks/"
	contactThanksDE = "/de/kontakt/danke/"
	contactFallback = "matt@bountystash.com"
)

var contactEmailPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// ConsoleStore is the slice of the service the console backend reads and writes.
type ConsoleStore interface {
	RecordContact(context.Context, service.ContactInput) (string, error)
	MarkContactDelivery(context.Context, string, string, string) error
	ConsoleStats(context.Context) (service.ConsoleStats, error)
	ListPublicWork(context.Context, int) ([]service.WorkSummary, error)
	ListConsoleMessages(context.Context, int) ([]service.ConsoleMessage, error)
}

// ContactMailer is the delivery path. Left unconfigured, a message is stored and
// nothing is mailed.
type ContactMailer interface {
	Configured() bool
	Send(ctx context.Context, name, replyTo, body string) error
}

// ConsoleHandler serves the console's backend: a status probe, the public work
// list, and the contact form that used to be a Pages Function.
type ConsoleHandler struct {
	store   ConsoleStore
	mailer  ContactMailer
	started time.Time

	// TrustForwardedFor makes the stored client address come from the first
	// valid X-Forwarded-For entry. Enable it only when every request arrives
	// through a proxy that sets the header (the Pages worker behind a tunnel);
	// otherwise a visitor could write any address into the table.
	TrustForwardedFor bool
}

func NewConsoleHandler(store ConsoleStore, mailer ContactMailer) *ConsoleHandler {
	return &ConsoleHandler{store: store, mailer: mailer, started: time.Now()}
}

// HandleStatus reports the engine behind the console. A database error is a 503
// with the same body shape, so a poller can tell "up but broken" from "down".
func (h *ConsoleHandler) HandleStatus(w http.ResponseWriter, r *http.Request) {
	payload := map[string]any{
		"service":        "bountystash-console-api",
		"version":        version.Short(),
		"commit":         version.Commit,
		"uptime_seconds": int(time.Since(h.started).Seconds()),
		"database":       "ok",
	}

	stats, err := h.store.ConsoleStats(r.Context())
	if err != nil {
		payload["database"] = "error"
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusServiceUnavailable, payload)
		return
	}

	payload["work_items"] = stats.WorkItems
	payload["messages"] = stats.Messages
	payload["latest_event_at"] = stats.LatestEventAt
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, payload)
}

// HandleWorkList is the public read surface: newest public work, short cache.
func (h *ConsoleHandler) HandleWorkList(w http.ResponseWriter, r *http.Request) {
	limit := defaultListLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid limit"})
			return
		}
		limit = parsed
	}

	items, err := h.store.ListPublicWork(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "load work list"})
		return
	}

	rows := make([]WorkListRow, 0, len(items))
	for _, item := range items {
		rows = append(rows, WorkListRow{
			ID:         item.ID,
			Title:      item.Title,
			Kind:       item.Kind,
			Visibility: item.Visibility,
			Status:     item.Status,
			CreatedAt:  item.CreatedAt,
		})
	}

	w.Header().Set("Cache-Control", "public, max-age=60")
	writeJSON(w, http.StatusOK, map[string]any{
		"items": rows,
		"count": len(rows),
	})
}

// HandleContact takes the no-JavaScript form from /contact/ and /de/kontakt/.
//
// The order matters: store, then mail. The worker returned 502 when Resend
// failed, which lost the message and invited a retry that produced duplicates.
// Here a stored message always ends in the thanks page, and a failed send is
// recorded on the row for someone to notice.
func (h *ConsoleHandler) HandleContact(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, contactMaxBody)
	if err := r.ParseForm(); err != nil {
		writeContactPage(w, http.StatusRequestEntityTooLarge, "That message is too large.")
		return
	}

	// A filled honeypot is a bot: answer like success, store nothing.
	if strings.TrimSpace(r.PostFormValue("website")) != "" {
		redirectContact(w, r)
		return
	}

	name := oneLine(r.PostFormValue("name"))
	email := strings.TrimSpace(r.PostFormValue("email"))
	body := strings.TrimSpace(r.PostFormValue("message"))
	lang := contactLang(r.PostFormValue("lang"))

	switch {
	case name == "" || len(name) > contactMaxName:
		writeContactPage(w, http.StatusBadRequest, "A name is required, 80 characters at most.")
		return
	case len(email) > contactMaxEmail || !contactEmailPattern.MatchString(email):
		writeContactPage(w, http.StatusBadRequest, "That email address does not look valid.")
		return
	case len(body) < contactMinMessage || len(body) > contactMaxMessage:
		writeContactPage(w, http.StatusBadRequest, "A message between 20 and 4000 characters is required.")
		return
	}

	id, err := h.store.RecordContact(r.Context(), service.ContactInput{
		Name:       name,
		Email:      email,
		Body:       body,
		Lang:       lang,
		RemoteAddr: h.clientIP(r),
		UserAgent:  r.UserAgent(),
	})
	if err != nil {
		log.Printf("console contact: store: %v", err)
		writeContactPage(w, http.StatusBadGateway,
			"The message could not be stored. Write to <a href=\"mailto:"+contactFallback+"\">"+contactFallback+"</a> instead.")
		return
	}

	if h.mailer != nil && h.mailer.Configured() {
		if err := h.mailer.Send(r.Context(), name, email, body); err != nil {
			log.Printf("console contact %s: send: %v", id, err)
			if markErr := h.store.MarkContactDelivery(r.Context(), id, "failed", err.Error()); markErr != nil {
				log.Printf("console contact %s: record failed delivery: %v", id, markErr)
			}
		} else if markErr := h.store.MarkContactDelivery(r.Context(), id, "sent", ""); markErr != nil {
			log.Printf("console contact %s: record delivery: %v", id, markErr)
		}
	}

	redirectContact(w, r)
}

func redirectContact(w http.ResponseWriter, r *http.Request) {
	next := contactThanksEN
	if contactLang(r.PostFormValue("lang")) == "de" {
		next = contactThanksDE
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// contactLang is the locale a row keeps. The two-language form omits the field
// when the visitor never switched, so a blank has to mean English rather than an
// empty column.
func contactLang(value string) string {
	if strings.TrimSpace(value) == "de" {
		return "de"
	}
	return "en"
}

func writeContactPage(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<!DOCTYPE html><html lang=\"en\"><head><meta charset=\"utf-8\">" +
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">" +
		"<meta name=\"robots\" content=\"noindex\"><title>Contact</title></head>" +
		"<body style=\"font:16px ui-monospace,monospace;padding:3rem;max-width:40rem\">" +
		"<p>" + text + "</p>" +
		"<p><a href=\"/contact/\">Back to the form</a></p></body></html>"))
}

// oneLine collapses the newlines a pasted header could inject into a subject.
func oneLine(value string) string {
	return strings.TrimSpace(strings.Join(strings.Fields(value), " "))
}

// clientIP is the visitor's address: the forwarded one when it is trusted and
// valid, otherwise the connection's.
func (h *ConsoleHandler) clientIP(r *http.Request) string {
	if h.TrustForwardedFor {
		first := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0])
		if ip := net.ParseIP(first); ip != nil {
			return ip.String()
		}
	}
	return remoteIP(r)
}

// remoteIP is the address without the ephemeral port, so a row is groupable.
func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// adminMessagesHTML is the operator page for stored enquiries. It is not part of
// the site: no navigation, no external stylesheet, no control that changes a
// row. Everything it shows is escaped by html/template, including the body,
// which is whatever a stranger typed.
const adminMessagesHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex, nofollow">
<title>Console messages</title>
<style>
  :root { color-scheme: light dark; }
  body { font: 14px/1.55 ui-monospace, SFMono-Regular, Menlo, monospace; margin: 0; padding: 2rem 1.25rem 3rem; }
  h1 { font-size: 1rem; letter-spacing: 0.1em; text-transform: uppercase; margin: 0 0 0.35rem; }
  p.meta { margin: 0 0 1.75rem; opacity: 0.65; }
  article { border: 1px solid #999; border-radius: 4px; padding: 0.85rem 1rem; margin-bottom: 1rem; }
  dl { display: grid; grid-template-columns: max-content 1fr; gap: 0.1rem 1rem; margin: 0 0 0.7rem; }
  dt { opacity: 0.6; }
  dd { margin: 0; overflow-wrap: anywhere; }
  pre { white-space: pre-wrap; overflow-wrap: anywhere; margin: 0; padding: 0.7rem 0.8rem; background: #f0f0f0; border-radius: 3px; }
  .failed { color: #b3261e; }
  .empty { opacity: 0.65; }
  @media (prefers-color-scheme: dark) { pre { background: #1c1c1c; } }
</style>
</head>
<body>
<h1>Console messages</h1>
<p class="meta">{{.Count}} shown · newest first · read-only</p>
{{if .Rows}}{{range .Rows}}
<article>
  <dl>
    <dt>received</dt><dd>{{.CreatedAt}}</dd>
    <dt>name</dt><dd>{{.Name}}</dd>
    <dt>email</dt><dd><a href="mailto:{{.Email}}">{{.Email}}</a></dd>
    <dt>lang</dt><dd>{{.Lang}}</dd>
    <dt>delivery</dt><dd{{if .DeliveryError}} class="failed"{{end}}>{{.Delivery}}{{if .DeliveryError}} — {{.DeliveryError}}{{end}}</dd>
  </dl>
  <pre>{{.Body}}</pre>
</article>
{{end}}{{else}}
<p class="empty">No messages yet.</p>
{{end}}
</body>
</html>
`

var adminMessagesTemplate = template.Must(template.New("admin_messages").Parse(adminMessagesHTML))

// AdminMessageRow is one enquiry, formatted for the template.
type AdminMessageRow struct {
	CreatedAt     string
	Name          string
	Email         string
	Lang          string
	Delivery      string
	DeliveryError string
	Body          string
}

// HandleAdminMessages lists stored enquiries newest first. The router wraps it in
// adminGuard, so an authenticated caller is assumed here; the handler itself
// performs no write of any kind.
func (h *ConsoleHandler) HandleAdminMessages(w http.ResponseWriter, r *http.Request) {
	limit := defaultListLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			http.Error(w, "invalid limit", http.StatusBadRequest)
			return
		}
		limit = parsed
	}

	messages, err := h.store.ListConsoleMessages(r.Context(), limit)
	if err != nil {
		log.Printf("console admin: list messages: %v", err)
		http.Error(w, "could not read messages", http.StatusInternalServerError)
		return
	}

	rows := make([]AdminMessageRow, 0, len(messages))
	for _, message := range messages {
		row := AdminMessageRow{
			CreatedAt: message.CreatedAt.UTC().Format("2006-01-02 15:04 MST"),
			Name:      message.Name,
			Email:     message.Email,
			Lang:      message.Lang,
			Delivery:  message.Delivery,
			Body:      message.Body,
		}
		if message.DeliveryError != nil {
			row.DeliveryError = *message.DeliveryError
		}
		rows = append(rows, row)
	}

	// Rendered into a buffer before the status line: a template error after
	// WriteHeader is a truncated 200 that reads as success.
	var page bytes.Buffer
	if err := adminMessagesTemplate.Execute(&page, struct {
		Count int
		Rows  []AdminMessageRow
	}{Count: len(rows), Rows: rows}); err != nil {
		log.Printf("console admin: render: %v", err)
		http.Error(w, "could not render messages", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(page.Bytes())
}
