package handlers

import (
	"context"
	"database/sql"
	"fmt"
	"html/template"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/shaoyanji/bountystash/internal/views"
	"github.com/shaoyanji/bountystash/internal/vulnerability"
)

var (
	vulnerabilityIndexTemplate = template.Must(views.Parse("vulnerabilities_index.tmpl"))
	vulnerabilityShowTemplate  = template.Must(views.Parse("vulnerabilities_show.tmpl"))
)

type VulnerabilityReader interface {
	List(context.Context, vulnerability.Query) ([]vulnerability.Record, error)
	Get(context.Context, string) (vulnerability.Record, error)
}

type VulnerabilityHandler struct {
	store VulnerabilityReader
}

func NewVulnerabilityHandler(store VulnerabilityReader) *VulnerabilityHandler {
	return &VulnerabilityHandler{store: store}
}

func (h *VulnerabilityHandler) HandleIndex(w http.ResponseWriter, r *http.Request) {
	query, err := vulnerabilityQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	items, err := h.store.List(r.Context(), query)
	if err != nil {
		http.Error(w, "vulnerability query failed", http.StatusInternalServerError)
		return
	}
	rows := make([]vulnerabilityRow, 0, len(items))
	for _, item := range items {
		if !matchesRiskFilters(item, query) {
			continue
		}
		rows = append(rows, newVulnerabilityRow(item))
	}
	data := vulnerabilityIndexData{
		NavActive:       "vulnerabilities",
		Rows:            rows,
		Search:          query.Search,
		KEVOnly:         query.KnownExploitedOnly,
		MinCVSS:         query.MinimumCVSS,
		MinPriority:     query.MinimumPriority,
		MinEdge:         query.MinimumEdge,
		HasMinEdge:      query.HasMinimumEdge,
		FreshWithinDays: query.FreshWithinDays,
		ChainOnly:       query.ChainCandidatesOnly,
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := vulnerabilityIndexTemplate.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *VulnerabilityHandler) HandleShow(w http.ResponseWriter, r *http.Request) {
	record, err := h.store.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if err == sql.ErrNoRows {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "vulnerability query failed", http.StatusInternalServerError)
		return
	}
	scenario, err := parseScenario(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	valuation := vulnerability.Value(record, scenario)
	data := vulnerabilityShowData{
		NavActive: "vulnerabilities",
		Record:    record,
		Row:       newVulnerabilityRow(record),
		Scenario:  scenario,
		Valuation: valuation,
		Money: valuationMoney{
			ExpectedLoss:      formatMoney(valuation.ExpectedLoss),
			ResearchCost:      formatMoney(valuation.ResearchCost),
			ResearcherFloor:   formatMoney(valuation.ResearcherFloor),
			PosterCeiling:     formatMoney(valuation.PosterCeiling),
			SuggestedLow:      formatMoney(valuation.SuggestedLow),
			SuggestedMidpoint: formatMoney(valuation.SuggestedMidpoint),
			SuggestedHigh:     formatMoney(valuation.SuggestedHigh),
			NegotiationGap:    formatMoney(valuation.NegotiationGap),
		},
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := vulnerabilityShowTemplate.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *VulnerabilityHandler) HandleAPIList(w http.ResponseWriter, r *http.Request) {
	query, err := vulnerabilityQuery(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	items, err := h.store.List(r.Context(), query)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "vulnerability query failed"})
		return
	}
	filtered := make([]vulnerability.Record, 0, len(items))
	for _, item := range items {
		if matchesRiskFilters(item, query) {
			filtered = append(filtered, item)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"vulnerabilities": filtered, "count": len(filtered)})
}

func (h *VulnerabilityHandler) HandleAPIShow(w http.ResponseWriter, r *http.Request) {
	record, err := h.store.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, apiError{Error: "vulnerability not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "vulnerability query failed"})
		return
	}
	writeJSON(w, http.StatusOK, record)
}

func (h *VulnerabilityHandler) HandleAPIValuation(w http.ResponseWriter, r *http.Request) {
	record, err := h.store.Get(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, apiError{Error: "vulnerability not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "vulnerability query failed"})
		return
	}
	scenario, err := parseScenario(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"vulnerability": record,
		"scenario":      scenario,
		"valuation":     vulnerability.Value(record, scenario),
		"method":        "EPSS/KEV probability × CVSS impact × exposed users × loss per user × residual controls × confidence",
	})
}

type vulnerabilityIndexData struct {
	NavActive       string
	Rows            []vulnerabilityRow
	Search          string
	KEVOnly         bool
	MinCVSS         float64
	MinPriority     float64
	MinEdge         float64
	HasMinEdge      bool
	FreshWithinDays int
	ChainOnly       bool
}

type vulnerabilityShowData struct {
	NavActive string
	Record    vulnerability.Record
	Row       vulnerabilityRow
	Scenario  vulnerability.Scenario
	Valuation vulnerability.Valuation
	Money     valuationMoney
}

type vulnerabilityRow struct {
	CVEID          string
	Description    string
	VendorProduct  string
	CVSS           string
	EPSS           string
	Priority       string
	PriorityClass  string
	KnownExploited bool
	RansomwareUse  bool
	CWEID          string
	Cluster        string
	ChainCandidate bool
	RiskEdge       string
}

type valuationMoney struct {
	ExpectedLoss      string
	ResearchCost      string
	ResearcherFloor   string
	PosterCeiling     string
	SuggestedLow      string
	SuggestedMidpoint string
	SuggestedHigh     string
	NegotiationGap    string
}

func newVulnerabilityRow(item vulnerability.Record) vulnerabilityRow {
	profile := vulnerability.Analyze(item)
	priority := profile.Priority
	priorityClass := "priority-low"
	if priority >= 75 {
		priorityClass = "priority-critical"
	} else if priority >= 50 {
		priorityClass = "priority-high"
	} else if priority >= 25 {
		priorityClass = "priority-medium"
	}
	vendorProduct := strings.TrimSpace(strings.Join([]string{item.Vendor, item.Product}, " / "))
	if vendorProduct == "/" || vendorProduct == "" {
		vendorProduct = "unclassified product"
	}
	return vulnerabilityRow{
		CVEID:          item.CVEID,
		Description:    item.Description,
		VendorProduct:  vendorProduct,
		CVSS:           formatOptionalScore(item.CVSSScore, 1, "—"),
		EPSS:           formatOptionalPercent(item.EPSSScore),
		Priority:       fmt.Sprintf("%.0f", priority),
		PriorityClass:  priorityClass,
		KnownExploited: item.KnownExploited,
		RansomwareUse:  item.RansomwareUse,
		CWEID:          item.CWEID,
		Cluster:        profile.WeaknessCluster,
		ChainCandidate: profile.ChainCandidate,
		RiskEdge:       fmt.Sprintf("%.2f", profile.Edge),
	}
}

func vulnerabilityQuery(r *http.Request) (vulnerability.Query, error) {
	query := vulnerability.Query{
		Search:              strings.TrimSpace(r.URL.Query().Get("q")),
		Vendor:              strings.TrimSpace(r.URL.Query().Get("vendor")),
		KnownExploitedOnly:  r.URL.Query().Get("kev") == "1",
		Limit:               50,
		ChainCandidatesOnly: r.URL.Query().Get("chain") == "1",
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("min_cvss")); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < 0 || value > 10 {
			return vulnerability.Query{}, fmt.Errorf("min_cvss must be between 0 and 10")
		}
		query.MinimumCVSS = value
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("min_priority")); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < 0 || value > 100 {
			return vulnerability.Query{}, fmt.Errorf("min_priority must be between 0 and 100")
		}
		query.MinimumPriority = value
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("min_edge")); raw != "" {
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || value < -1 || value > 2 {
			return vulnerability.Query{}, fmt.Errorf("min_edge must be between -1 and 2")
		}
		query.MinimumEdge = value
		query.HasMinimumEdge = true
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("fresh_days")); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 0 || value > 36500 {
			return vulnerability.Query{}, fmt.Errorf("fresh_days must be between 0 and 36500")
		}
		query.FreshWithinDays = value
	}
	if query.MinimumPriority > 0 || query.HasMinimumEdge || query.ChainCandidatesOnly {
		query.Limit = 200
	}
	return query, nil
}

func matchesRiskFilters(item vulnerability.Record, query vulnerability.Query) bool {
	profile := vulnerability.Analyze(item)
	meetsEdge := !query.HasMinimumEdge || profile.Edge >= query.MinimumEdge
	return profile.Priority >= query.MinimumPriority && meetsEdge && (!query.ChainCandidatesOnly || profile.ChainCandidate)
}

func parseScenario(r *http.Request) (vulnerability.Scenario, error) {
	scenario := vulnerability.DefaultScenario()
	values := r.URL.Query()
	parsers := []struct {
		name   string
		target *float64
		min    float64
		max    float64
	}{
		{"loss_per_user", &scenario.LossPerUser, 0, 1e9},
		{"exposure", &scenario.ExposureFraction, 0, 1},
		{"chain", &scenario.ExploitChainProbability, 0, 1},
		{"controls", &scenario.ControlReduction, 0, 1},
		{"confidence", &scenario.Confidence, 0, 1},
		{"research_hours", &scenario.ResearchHours, 0, 100000},
		{"hourly_rate", &scenario.HourlyRate, 0, 100000},
		{"fix_success", &scenario.FixSuccessProbability, 0, 1},
		{"security_budget", &scenario.SecurityBudget, 0, 1e12},
	}
	for _, parser := range parsers {
		raw := strings.TrimSpace(values.Get(parser.name))
		if raw == "" {
			continue
		}
		value, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(value) || value < parser.min || value > parser.max {
			return vulnerability.Scenario{}, fmt.Errorf("%s must be between %g and %g", parser.name, parser.min, parser.max)
		}
		*parser.target = value
	}
	if raw := strings.TrimSpace(values.Get("users")); raw != "" {
		users, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || users < 0 {
			return vulnerability.Scenario{}, fmt.Errorf("users must be a non-negative integer")
		}
		scenario.AffectedUsers = users
	}
	return scenario, nil
}

func formatOptionalScore(value *float64, precision int, fallback string) string {
	if value == nil {
		return fallback
	}
	return strconv.FormatFloat(*value, 'f', precision, 64)
}

func formatOptionalPercent(value *float64) string {
	if value == nil {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", *value*100)
}

func formatMoney(value float64) string {
	return fmt.Sprintf("$%s", commaInteger(int64(math.Round(value))))
}

func commaInteger(value int64) string {
	raw := strconv.FormatInt(value, 10)
	for i := len(raw) - 3; i > 0; i -= 3 {
		raw = raw[:i] + "," + raw[i:]
	}
	return raw
}
