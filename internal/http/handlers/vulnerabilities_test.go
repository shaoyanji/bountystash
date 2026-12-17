package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/shaoyanji/bountystash/internal/vulnerability"
)

type vulnerabilityReaderStub struct {
	items []vulnerability.Record
}

func (s vulnerabilityReaderStub) List(context.Context, vulnerability.Query) ([]vulnerability.Record, error) {
	return s.items, nil
}

func (s vulnerabilityReaderStub) Get(_ context.Context, id string) (vulnerability.Record, error) {
	for _, item := range s.items {
		if item.CVEID == id {
			return item, nil
		}
	}
	return vulnerability.Record{}, sql.ErrNoRows
}

func TestVulnerabilityIndexRendersSignals(t *testing.T) {
	handler := NewVulnerabilityHandler(vulnerabilityReaderStub{items: []vulnerability.Record{testVulnerability()}})
	req := httptest.NewRequest(http.MethodGet, "/vulnerabilities", nil)
	rec := httptest.NewRecorder()

	handler.HandleIndex(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	for _, needle := range []string{"CVE terminal", "CVE-2026-12345", "known exploited", "Acme / portal"} {
		if !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("body missing %q", needle)
		}
	}
}

func TestVulnerabilityShowRepricesScenario(t *testing.T) {
	handler := NewVulnerabilityHandler(vulnerabilityReaderStub{items: []vulnerability.Record{testVulnerability()}})
	req := httptest.NewRequest(http.MethodGet, "/vulnerabilities/CVE-2026-12345?users=50000&loss_per_user=200", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("id", "CVE-2026-12345")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeContext))
	rec := httptest.NewRecorder()

	handler.HandleShow(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	for _, needle := range []string{"Exposure scenario", "Negotiation range", "Expected loss", "value=\"50000\""} {
		if !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("body missing %q", needle)
		}
	}
}

func TestVulnerabilityAPIValuationReturnsJSON(t *testing.T) {
	handler := NewVulnerabilityHandler(vulnerabilityReaderStub{items: []vulnerability.Record{testVulnerability()}})
	req := httptest.NewRequest(http.MethodGet, "/api/vulnerabilities/CVE-2026-12345/valuation", nil)
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("id", "CVE-2026-12345")
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeContext))
	rec := httptest.NewRecorder()

	handler.HandleAPIValuation(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q", got)
	}
	for _, needle := range []string{"\"valuation\"", "\"expected_loss\"", "\"scenario\""} {
		if !strings.Contains(rec.Body.String(), needle) {
			t.Fatalf("body missing %q", needle)
		}
	}
}

func TestVulnerabilityIndexFiltersChainCandidates(t *testing.T) {
	chain := testVulnerability()
	chain.Description = "Authentication bypass in the portal."
	chain.CWEID = "CWE-287"
	nonChain := testVulnerability()
	nonChain.CVEID = "CVE-2026-54321"
	nonChain.Description = "Cross-site scripting in the portal."
	nonChain.CWEID = "CWE-79"
	handler := NewVulnerabilityHandler(vulnerabilityReaderStub{items: []vulnerability.Record{chain, nonChain}})
	req := httptest.NewRequest(http.MethodGet, "/vulnerabilities?chain=1", nil)
	rec := httptest.NewRecorder()

	handler.HandleIndex(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), chain.CVEID) || strings.Contains(rec.Body.String(), nonChain.CVEID) {
		t.Fatalf("chain filter rendered unexpected rows: %s", rec.Body.String())
	}
}

func testVulnerability() vulnerability.Record {
	epss := 0.72
	cvss := 9.8
	return vulnerability.Record{
		CVEID:          "CVE-2026-12345",
		Description:    "A test vulnerability in the portal.",
		Vendor:         "Acme",
		Product:        "portal",
		CWEID:          "CWE-79",
		EPSSScore:      &epss,
		CVSSScore:      &cvss,
		KnownExploited: true,
	}
}
