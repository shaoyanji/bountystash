package handlers

import (
	"bytes"
	"html/template"
	"log"
	"net/http"
)

// renderHTML executes the "layout" template into a buffer before touching the
// ResponseWriter, so a template failure becomes a clean 500 instead of a
// truncated 200 whose status line was already sent.
func renderHTML(w http.ResponseWriter, tmpl *template.Template, data any) {
	var buf bytes.Buffer
	if err := tmpl.ExecuteTemplate(&buf, "layout", data); err != nil {
		log.Printf("render %s: %v", tmpl.Name(), err)
		http.Error(w, "template render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
