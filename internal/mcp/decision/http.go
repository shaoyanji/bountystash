package decision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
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

	// Limiter enforces per-tenant rate limits and daily quotas. Nil disables
	// enforcement.
	Limiter *Limiter
	// Meter records one UsageEvent per tool call or REST request and backs
	// GET /api/v1/decision/usage. Nil disables metering.
	Meter MeterStore
	// Now supplies timestamps and latency; nil means time.Now.
	Now func() time.Time
	// Logf reports metering failures; nil means log.Printf.
	Logf func(format string, args ...any)
}

func (h *HTTP) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *HTTP) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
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
	const v1 = "/api/v1/decision"
	tool := func(name string) http.HandlerFunc {
		return h.metered("rest:"+name, CostOfTool(name), h.tool(name))
	}
	read := func(op string, fn func(w http.ResponseWriter, r *http.Request, t string)) http.HandlerFunc {
		return h.metered("rest:"+op, 1, fn)
	}
	mux.HandleFunc("POST "+v1+"/contexts", tool("workflow_context_sculpt"))
	mux.HandleFunc("GET "+v1+"/contexts", read("contexts.list", func(w http.ResponseWriter, r *http.Request, t string) {
		vertical := r.URL.Query().Get("vertical")
		infoOf(r).vertical = vertical
		h.write(w, func() (any, error) {
			list, err := h.Server.Engine.Contexts(t, vertical)
			return map[string]any{"contexts": list}, err
		})
	}))
	mux.HandleFunc("GET "+v1+"/contexts/{id}", read("contexts.get", func(w http.ResponseWriter, r *http.Request, t string) {
		setContext(r, r.PathValue("id"))
		h.write(w, func() (any, error) { return h.Server.Engine.Context(t, r.PathValue("id")) })
	}))
	mux.HandleFunc("POST "+v1+"/models/build", tool("decision_model_build"))
	mux.HandleFunc("GET "+v1+"/models/{id}/latest", read("models.latest", func(w http.ResponseWriter, r *http.Request, t string) {
		setContext(r, r.PathValue("id"))
		h.write(w, func() (any, error) { return h.Server.Engine.LatestModel(t, r.PathValue("id")) })
	}))
	mux.HandleFunc("POST "+v1+"/kelly/evaluate", tool("kelly_evaluate_decision"))
	mux.HandleFunc("POST "+v1+"/agents/bandwidth", tool("subagent_bandwidth_estimate"))
	mux.HandleFunc("POST "+v1+"/agents/delegate-plan", tool("subagent_delegate_plan"))
	mux.HandleFunc("GET "+v1+"/agents/capacity", read("agents.capacity", func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.Capacity(t) })
	}))
	mux.HandleFunc("POST "+v1+"/outcomes", tool("outcome_record_feedback"))
	mux.HandleFunc("GET "+v1+"/ledger", read("ledger", func(w http.ResponseWriter, r *http.Request, t string) {
		after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		setContext(r, r.URL.Query().Get("context_id"))
		h.write(w, func() (any, error) {
			evs, err := h.Server.Engine.LedgerPageFiltered(t, r.URL.Query().Get("context_id"), r.URL.Query().Get("vertical"), after, limit)
			return map[string]any{"events": evs}, err
		})
	}))
	mux.HandleFunc("GET "+v1+"/ui/risk-frontier", read("ui.risk-frontier", func(w http.ResponseWriter, r *http.Request, t string) {
		setContext(r, r.URL.Query().Get("context_id"))
		h.write(w, func() (any, error) { return h.Server.Engine.RiskFrontier(t, r.URL.Query().Get("context_id")) })
	}))
	mux.HandleFunc("GET "+v1+"/ui/reliability-curve", read("ui.reliability-curve", func(w http.ResponseWriter, r *http.Request, t string) {
		setContext(r, r.URL.Query().Get("context_id"))
		h.write(w, func() (any, error) { return h.Server.Engine.ReliabilityCurve(t, r.URL.Query().Get("context_id")) })
	}))
	mux.HandleFunc("GET "+v1+"/ui/capacity-heatmap", read("ui.capacity-heatmap", func(w http.ResponseWriter, r *http.Request, t string) {
		h.write(w, func() (any, error) { return h.Server.Engine.CapacityHeatmap(t) })
	}))
	// Usage is free (cost 0) so a throttled tenant can always see why.
	mux.HandleFunc("GET "+v1+"/usage", h.metered("rest:usage", 0, h.usage))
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
	calls := classifyMCP(body)
	var tokens int
	var cost int64
	for _, c := range calls {
		tokens++
		cost += c.cost
	}
	if tokens == 0 {
		tokens = 1
	}
	var d Decision
	if h.Limiter != nil {
		d = h.Limiter.Admit(tenant, tokens, cost)
		setRateHeaders(w, d)
		if !d.Allowed {
			var id json.RawMessage
			if len(calls) == 1 && !calls[0].notification {
				id = calls[0].id
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write(mustJSON(rpcResponse{JSONRPC: "2.0", ID: orNull(id), Error: &rpcError{
				Code: CodeRateLimited, Message: limitMessage(d),
				Data: map[string]any{"reason": d.Reason, "retry_after_seconds": int64(d.RetryAfter.Seconds())}}}))
			return
		}
	}
	start := h.now()
	resp, ok := h.Server.Handle(tenant, body)
	if !ok {
		w.WriteHeader(http.StatusAccepted)
	} else {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	}
	if h.Meter != nil {
		h.meterMCP(tenant, d, calls, resp, h.now().Sub(start))
	}
}

func orNull(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return nullID
	}
	return id
}

func limitMessage(d Decision) string {
	if d.Reason == "quota" {
		return "daily quota exceeded"
	}
	return "rate limit exceeded"
}

// mcpCall describes one JSON-RPC item for admission and metering.
type mcpCall struct {
	id           json.RawMessage
	notification bool
	method       string
	tool         string
	contextID    string
	vertical     string
	cost         int64
	metered      bool
}

// classifyMCP parses a payload leniently. Malformed payloads yield no calls;
// they are still charged one bucket token and no quota cost.
func classifyMCP(body []byte) []mcpCall {
	body = bytes.TrimSpace(body)
	var items []json.RawMessage
	if len(body) > 0 && body[0] == '[' {
		if json.Unmarshal(body, &items) != nil {
			return nil
		}
		if len(items) > 50 {
			items = items[:50]
		}
	} else if len(body) > 0 {
		items = []json.RawMessage{body}
	}
	calls := make([]mcpCall, 0, len(items))
	for _, it := range items {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string `json:"name"`
				Arguments struct {
					ContextID string `json:"context_id"`
					Vertical  string `json:"product_vertical"`
				} `json:"arguments"`
				URI string `json:"uri"`
			} `json:"params"`
		}
		_ = json.Unmarshal(it, &req)
		c := mcpCall{id: req.ID, notification: len(req.ID) == 0, method: req.Method}
		switch req.Method {
		case "tools/call":
			c.tool, c.contextID, c.vertical = req.Params.Name, req.Params.Arguments.ContextID, req.Params.Arguments.Vertical
			c.cost, c.metered = CostOfTool(req.Params.Name), true
		case "resources/read":
			c.tool, c.cost, c.metered = req.Params.URI, 1, true
		}
		calls = append(calls, c)
	}
	return calls
}

// rpcStatus maps a JSON-RPC response item to the HTTP-equivalent status.
func rpcStatus(item json.RawMessage) int {
	var r struct {
		Error  *rpcError `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(item, &r) != nil {
		return http.StatusInternalServerError
	}
	switch {
	case r.Error != nil:
		switch r.Error.Code {
		case CodeInvalidParams:
			return http.StatusUnprocessableEntity
		case CodeMethodNotFound, CodeNotFound:
			return http.StatusNotFound
		case CodeParse, CodeInvalidRequest:
			return http.StatusBadRequest
		}
		return http.StatusInternalServerError
	case r.Result.IsError:
		return http.StatusNotFound
	}
	return http.StatusOK
}

func (h *HTTP) meterMCP(tenant string, d Decision, calls []mcpCall, resp []byte, elapsed time.Duration) {
	var responses []json.RawMessage
	resp = bytes.TrimSpace(resp)
	if len(resp) > 0 && resp[0] == '[' {
		_ = json.Unmarshal(resp, &responses)
	} else if len(resp) > 0 {
		responses = []json.RawMessage{resp}
	}
	tier := d.Plan.Tier
	if tier == "" {
		tier = h.tierOf(tenant)
	}
	ri := 0
	for _, c := range calls {
		if c.notification {
			continue
		}
		status := http.StatusInternalServerError
		if ri < len(responses) {
			status = rpcStatus(responses[ri])
		}
		ri++
		if !c.metered {
			continue
		}
		vertical := c.vertical
		if vertical == "" && c.contextID != "" {
			vertical = h.verticalOf(tenant, c.contextID)
		}
		h.record(UsageEvent{TenantID: tenant, Tier: tier, Operation: "mcp:" + c.method, ToolName: c.tool, Vertical: vertical,
			StatusCode: status, CostUnits: c.cost, LatencyMS: elapsed.Milliseconds(), RecordedAt: h.now().UTC()})
	}
}

func (h *HTTP) record(e UsageEvent) {
	if err := h.Meter.Record(e); err != nil {
		h.logf("decision usage: record failed for tenant %s: %v", e.TenantID, err)
	}
}

func (h *HTTP) verticalOf(tenant, contextID string) string {
	c, err := h.Server.Engine.Context(tenant, contextID)
	if err != nil {
		return ""
	}
	return string(c.Vertical)
}

func (h *HTTP) tierOf(tenant string) Tier {
	if h.Limiter != nil {
		return h.Limiter.Snapshot(tenant).Plan.Tier
	}
	if h.Meter != nil {
		if q, ok, err := h.Meter.Quota(tenant); err == nil && ok {
			return q.Tier
		}
	}
	return TierSandbox
}

func setRateHeaders(w http.ResponseWriter, d Decision) {
	hd := w.Header()
	hd.Set("X-RateLimit-Limit", strconv.FormatInt(d.Limit, 10))
	hd.Set("X-RateLimit-Remaining", strconv.FormatInt(d.Remaining, 10))
	hd.Set("X-RateLimit-Reset", strconv.FormatInt(d.Reset.Unix(), 10))
	if !d.Allowed {
		hd.Set("Retry-After", strconv.FormatInt(int64(d.RetryAfter/time.Second), 10))
	}
}

// callInfo lets a handler describe the call for the metering event.
type callInfo struct {
	tool      string
	contextID string
	vertical  string
}

type infoKey struct{}

func infoOf(r *http.Request) *callInfo {
	if ci, ok := r.Context().Value(infoKey{}).(*callInfo); ok {
		return ci
	}
	return &callInfo{} // handler running outside metered(); writes are discarded
}

func setContext(r *http.Request, id string) { infoOf(r).contextID = id }

type statusRec struct {
	http.ResponseWriter
	code int
}

func (s *statusRec) WriteHeader(code int) {
	if s.code == 0 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRec) Write(b []byte) (int, error) {
	if s.code == 0 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// metered wraps a REST handler with authentication, admission control and a
// usage event. Rejected (429) requests are not stored, so a flood cannot grow
// the usage table.
func (h *HTTP) metered(op string, cost int64, next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return h.auth(func(w http.ResponseWriter, r *http.Request, tenant string) {
		var d Decision
		if h.Limiter != nil {
			d = h.Limiter.Admit(tenant, 1, cost)
			setRateHeaders(w, d)
			if !d.Allowed {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprintf(w, `{"error":%q,"reason":%q,"retry_after_seconds":%d}`+"\n", limitMessage(d), d.Reason, int64(d.RetryAfter/time.Second))
				return
			}
		}
		info := &callInfo{}
		r = r.WithContext(context.WithValue(r.Context(), infoKey{}, info))
		rec := &statusRec{ResponseWriter: w}
		start := h.now()
		next(rec, r, tenant)
		if h.Meter == nil {
			return
		}
		if rec.code == 0 {
			rec.code = http.StatusOK
		}
		tier := d.Plan.Tier
		if tier == "" {
			tier = h.tierOf(tenant)
		}
		vertical := info.vertical
		if vertical == "" && info.contextID != "" {
			vertical = h.verticalOf(tenant, info.contextID)
		}
		h.record(UsageEvent{TenantID: tenant, Tier: tier, Operation: op, ToolName: info.tool, Vertical: vertical,
			StatusCode: rec.code, CostUnits: cost, LatencyMS: h.now().Sub(start).Milliseconds(), RecordedAt: h.now().UTC()})
	})
}

// usageResponse is the body of GET /api/v1/decision/usage.
type usageResponse struct {
	TenantID string `json:"tenant_id"`
	Tier     Tier   `json:"tier"`
	Limits   Limits `json:"limits"`
	Period   struct {
		From time.Time `json:"from"`
		To   time.Time `json:"to"`
	} `json:"period"`
	Totals struct {
		Calls     int64 `json:"calls"`
		CostUnits int64 `json:"cost_units"`
	} `json:"totals"`
	ByOperation []OpTotal `json:"by_operation"`
	Daily       struct {
		Limit     int64     `json:"limit"`
		Used      int64     `json:"used"`
		Remaining int64     `json:"remaining"`
		ResetsAt  time.Time `json:"resets_at"`
	} `json:"daily_quota"`
	Recent []UsageEvent `json:"recent"`
}

func (h *HTTP) usage(w http.ResponseWriter, r *http.Request, tenant string) {
	if h.Meter == nil {
		writeErr(w, http.StatusNotFound, "metering is not enabled")
		return
	}
	recent := 20
	if v := r.URL.Query().Get("recent"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 200 {
			writeErr(w, http.StatusUnprocessableEntity, "recent must be an integer in [0,200]")
			return
		}
		recent = n
	}
	now := h.now()
	from, to := dayOf(now)
	u, err := h.Meter.Usage(tenant, from, to, recent)
	if err != nil {
		h.logf("decision usage: read failed for tenant %s: %v", tenant, err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	var plan Plan
	if h.Limiter != nil {
		plan = h.Limiter.Snapshot(tenant).Plan
	} else {
		plan = QuotaRow{TenantID: tenant, Tier: h.tierOf(tenant)}.Plan()
		if q, ok, err := h.Meter.Quota(tenant); err == nil && ok {
			plan = q.Plan()
		}
	}
	var out usageResponse
	out.TenantID, out.Tier, out.Limits = tenant, plan.Tier, plan.Limits
	out.Period.From, out.Period.To = u.From, u.To
	out.Totals.Calls, out.Totals.CostUnits = u.Calls, u.Units
	out.ByOperation, out.Recent = u.ByOperation, u.Recent
	out.Daily.Limit, out.Daily.Used = plan.Limits.DailyUnits, u.Units
	out.Daily.Remaining = max(0, plan.Limits.DailyUnits-u.Units)
	out.Daily.ResetsAt = to
	h.write(w, func() (any, error) { return out, nil })
}

func (h *HTTP) tool(name string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, tenant string) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			writeErr(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		info := infoOf(r)
		info.tool = name
		var peek struct {
			ContextID string `json:"context_id"`
			Vertical  string `json:"product_vertical"`
		}
		_ = json.Unmarshal(body, &peek)
		info.contextID, info.vertical = peek.ContextID, peek.Vertical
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
