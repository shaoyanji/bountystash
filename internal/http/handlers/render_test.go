package handlers

import (
	"html/template"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRenderHTMLWritesBufferedPage(t *testing.T) {
	tmpl := template.Must(template.New("t").Parse(`{{define "layout"}}<p>{{.Name}}</p>{{end}}`))
	rec := httptest.NewRecorder()
	renderHTML(rec, tmpl, struct{ Name string }{"ok"})

	if rec.Code != http.StatusOK || rec.Body.String() != "<p>ok</p>" {
		t.Fatalf("code = %d body = %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("content type = %q", ct)
	}
}

func TestRenderHTMLReturns500WithoutPartialBody(t *testing.T) {
	// The field is missing on the data, so execution fails after "before" has
	// been emitted into the buffer.
	tmpl := template.Must(template.New("t").Parse(`{{define "layout"}}before{{.Missing}}after{{end}}`))
	rec := httptest.NewRecorder()
	renderHTML(rec, tmpl, struct{}{})

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "before") {
		t.Fatalf("partial template output leaked: %q", rec.Body.String())
	}
}
