package decision

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Authenticator resolves the tenant for a request. ok=false means 401.
type Authenticator interface {
	Tenant(r *http.Request) (tenant string, ok bool)
}

type tokenEntry struct {
	hash   [32]byte
	tenant string
}

// TokenAuth maps bearer tokens to tenants. Tokens are stored only as SHA-256
// digests and compared in constant time.
type TokenAuth struct{ entries []tokenEntry }

// ParseTokens parses "tenant:token,tenant2:token2". Tokens must be >= 16 bytes.
func ParseTokens(spec string) (*TokenAuth, error) {
	a := &TokenAuth{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.Index(part, ":")
		if i <= 0 {
			return nil, errors.New("token spec must be tenant:token")
		}
		tenant, tok := part[:i], part[i+1:]
		if !validTenant(tenant) {
			return nil, errors.New("invalid tenant id in token spec")
		}
		if len(tok) < 16 {
			return nil, errors.New("token shorter than 16 bytes")
		}
		a.entries = append(a.entries, tokenEntry{sha256.Sum256([]byte(tok)), tenant})
	}
	if len(a.entries) == 0 {
		return nil, errors.New("no tokens configured")
	}
	return a, nil
}

// Tenant implements Authenticator.
func (a *TokenAuth) Tenant(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return "", false
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(h[7:])))
	found, tenant := 0, ""
	for _, e := range a.entries { // no early exit: constant work per request
		if subtle.ConstantTimeCompare(sum[:], e.hash[:]) == 1 {
			found, tenant = 1, e.tenant
		}
	}
	return tenant, found == 1
}

// StaticAuth authenticates every request as one tenant (tests, stdio-like use).
type StaticAuth string

// Tenant implements Authenticator.
func (s StaticAuth) Tenant(*http.Request) (string, bool) { return string(s), s != "" }

// HTTP serves /mcp/decision and /api/v1/decision/*.
type HTTP struct {
	Server         *Server
	Auth           Authenticator
	AllowedOrigins []string // exact Origin values; requests with other Origins are rejected
}

const maxBody = 1 << 20

// Handler returns the routed handler.
func (h *HTTP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /mcp/decision", h.auth(h.mcp))
	mux.HandleFunc("GET /mcp/decision", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		http.Error(w, "SSE stream not offered; use POST", http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("DELETE /mcp/decision", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST")
		http.Error(w, "stateless server: no sessions", http.StatusMethodNotAllowed)
	})
	tool := func(name string) http.HandlerFunc { return h.auth(h.tool(name)) }
	const v1 = "/api/v1/decision"
	mux.HandleFunc("POST "+v1+"/contexts", tool("workflow_context_sculpt"))
	mux.HandleFunc("GET "+v1+"/contexts/{id}", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.Context(t, r.PathValue("id")) })
	}))
	mux.HandleFunc("POST "+v1+"/models/build", tool("decision_model_build"))
	mux.HandleFunc("GET "+v1+"/models/{id}/latest", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.LatestModel(t, r.PathValue("id")) })
	}))
	mux.HandleFunc("POST "+v1+"/kelly/evaluate", tool("kelly_evaluate_decision"))
	mux.HandleFunc("POST "+v1+"/agents/bandwidth", tool("subagent_bandwidth_estimate"))
	mux.HandleFunc("POST "+v1+"/agents/delegate-plan", tool("subagent_delegate_plan"))
	mux.HandleFunc("GET "+v1+"/agents/capacity", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.Capacity(t) })
	}))
	mux.HandleFunc("POST "+v1+"/outcomes", tool("outcome_record_feedback"))
	mux.HandleFunc("GET "+v1+"/ledger", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		h.write(w, func() (any, error) {
			evs, err := h.Server.Engine.LedgerPage(t, r.URL.Query().Get("context_id"), after, limit)
			return map[string]any{"events": evs}, err
		})
	}))
	mux.HandleFunc("GET "+v1+"/ui/risk-frontier", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.RiskFrontier(t, r.URL.Query().Get("context_id")) })
	}))
	mux.HandleFunc("GET "+v1+"/ui/reliability-curve", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.ReliabilityCurve(t, r.URL.Query().Get("context_id")) })
	}))
	mux.HandleFunc("GET "+v1+"/ui/capacity-heatmap", h.auth(func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) {
			rows, err := h.Server.Engine.Capacity(t)
			return map[string]any{"cells": rows}, err
		})
	}))
	return mux
}

func (h *HTTP) originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	for _, a := range h.AllowedOrigins {
		if a == o {
			return true
		}
	}
	return false
}

func (h *HTTP) auth(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.originOK(r) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		tenant, ok := h.Auth.Tenant(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="bountystash-decision"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r, tenant)
	}
}

func (h *HTTP) mcp(w http.ResponseWriter, r *http.Request, tenant string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		http.Error(w, "request too large or unreadable", http.StatusRequestEntityTooLarge)
		return
	}
	resp, ok := h.Server.Handle(tenant, body)
	if !ok {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

func (h *HTTP) tool(name string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, tenant string) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeErr(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		h.write(w, func() (any, error) { return h.Server.Engine.CallTool(tenant, name, body) })
	}
}

func (h *HTTP) write(w http.ResponseWriter, f func() (any, error)) {
	v, err := f()
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	case errors.Is(err, ErrBadParams):
		if strings.Contains(err.Error(), "version conflict") {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		writeErr(w, http.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, ErrNotFound):
		writeErr(w, http.StatusNotFound, "not found")
	case errors.Is(err, ErrUnknown):
		writeErr(w, http.StatusNotFound, "unknown tool")
	default:
		writeErr(w, http.StatusInternalServerError, "internal error")
	}
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":%q}`+"\n", msg)
}
