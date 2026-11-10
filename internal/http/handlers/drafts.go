package handlers

import (
	"context"
	"database/sql"
	"errors"
	"html/template"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/shaoyanji/bountystash/internal/http/represent"
	"github.com/shaoyanji/bountystash/internal/middleware"
	"github.com/shaoyanji/bountystash/internal/packets"
	"github.com/shaoyanji/bountystash/internal/service"
	"github.com/shaoyanji/bountystash/internal/views"
)

type DraftHandler struct {
	svc              service.WorkService
	homeTemplate     *template.Template
	workShowTemplate *template.Template
	historyTemplate  *template.Template
}

type DraftCreateResult struct {
	ID           string                   `json:"id"`
	Status       string                   `json:"status"`
	Version      int                      `json:"version"`
	ExactHash    string                   `json:"exact_hash"`
	QuotientHash string                   `json:"quotient_hash"`
	Packet       packets.NormalizedPacket `json:"packet"`
}

type WorkDetail = service.WorkDetail

type workShowData struct {
	NavActive string
	WorkDetail
}

type WorkListRow struct {
	ID         string             `json:"id"`
	Title      string             `json:"title"`
	Kind       packets.Kind       `json:"kind"`
	Visibility packets.Visibility `json:"visibility"`
	Status     string             `json:"status"`
	CreatedAt  time.Time          `json:"created_at"`
}

type homeData struct {
	NavActive        string
	Input            packets.DraftInput
	Errors           map[string]string
	FeaturedExamples []Example
	RecentEntries    []historyEntry
	RecentError      string
}

func NewDraftHandler(svc service.WorkService) (*DraftHandler, error) {
	if svc == nil {
		return nil, errors.New("service is required")
	}

	homeTemplate, err := views.Parse("home.tmpl")
	if err != nil {
		return nil, err
	}

	workShowTemplate, err := views.Parse("work_show.tmpl", "work_packet.tmpl")
	if err != nil {
		return nil, err
	}

	historyTemplate, err := views.Parse("history.tmpl")
	if err != nil {
		return nil, err
	}

	return &DraftHandler{
		svc:              svc,
		homeTemplate:     homeTemplate,
		workShowTemplate: workShowTemplate,
		historyTemplate:  historyTemplate,
	}, nil
}

func (h *DraftHandler) HandleHome(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)
	if det.Representation != represent.RepresentationHTML {
		writeHumanDocument(w, http.StatusOK, det.Representation, landingDocument())
		return
	}

	h.renderHome(w, r, homeData{}, http.StatusOK)
}

func (h *DraftHandler) renderHome(w http.ResponseWriter, r *http.Request, data homeData, status int) {
	data.NavActive = "home"
	data = h.withHomeContext(r.Context(), data)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := h.homeTemplate.ExecuteTemplate(w, "layout", data); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *DraftHandler) withHomeContext(ctx context.Context, data homeData) homeData {
	data.FeaturedExamples = SeededExamples()

	events, err := h.svc.RecentEvents(ctx, 6)
	if err != nil {
		data.RecentError = "Recent activity is temporarily unavailable."
		return data
	}

	data.RecentEntries = summarizeSystemHistoryEvents(events)
	return data
}

func (h *DraftHandler) HandleDraftPost(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)
	if err := r.ParseForm(); err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "parse form", http.StatusBadRequest)
			return
		}
		writeHumanDocument(w, http.StatusBadRequest, det.Representation, errorDocument("Validation failed", r.URL.Path, http.StatusBadRequest, []string{"parse form"}))
		return
	}

	input := packets.DraftInput{
		Title:              r.FormValue("title"),
		Kind:               r.FormValue("kind"),
		Scope:              r.FormValue("scope"),
		Deliverables:       r.FormValue("deliverables"),
		AcceptanceCriteria: r.FormValue("acceptance_criteria"),
		RewardModel:        r.FormValue("reward_model"),
		Visibility:         r.FormValue("visibility"),
	}

	result, validationErrors, err := h.CreateDraft(r.Context(), input)
	if !validationErrors.Empty() {
		if det.Representation != represent.RepresentationHTML {
			writeHumanDocument(w, http.StatusBadRequest, det.Representation, validationErrorsDocument(r.URL.Path, http.StatusBadRequest, validationErrors))
			return
		}
		h.renderHome(w, r, homeData{
			Input:  input,
			Errors: validationErrors,
		}, http.StatusBadRequest)
		return
	}
	if err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "failed to persist draft", http.StatusInternalServerError)
			return
		}
		writeHumanDocument(w, http.StatusInternalServerError, det.Representation, errorDocument("Draft creation failed", r.URL.Path, http.StatusInternalServerError, []string{"failed to persist draft"}))
		return
	}

	http.Redirect(w, r, "/work/"+result.ID, http.StatusSeeOther)
}

func (h *DraftHandler) HandleWorkShow(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if !isUUID(id) {
		if det.Representation == represent.RepresentationHTML {
			http.NotFound(w, r)
			return
		}
		writeHumanDocument(w, http.StatusNotFound, det.Representation, errorDocument("Not found", r.URL.Path, http.StatusNotFound, []string{"work item not found"}))
		return
	}

	data, err := h.FetchCurrentPacket(r.Context(), id)
	if err != nil {
		if err == sql.ErrNoRows {
			if det.Representation == represent.RepresentationHTML {
				http.NotFound(w, r)
				return
			}
			writeHumanDocument(w, http.StatusNotFound, det.Representation, errorDocument("Not found", r.URL.Path, http.StatusNotFound, []string{"work item not found"}))
			return
		}
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "load work item", http.StatusInternalServerError)
			return
		}
		writeHumanDocument(w, http.StatusInternalServerError, det.Representation, errorDocument("Backend error", r.URL.Path, http.StatusInternalServerError, []string{"load work item"}))
		return
	}

	if det.Representation != represent.RepresentationHTML {
		writeHumanDocument(w, http.StatusOK, det.Representation, workDetailDocument(data))
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.workShowTemplate.ExecuteTemplate(w, "layout", workShowData{
		NavActive:  "work",
		WorkDetail: data,
	}); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *DraftHandler) HandleWorkHistory(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if !isUUID(id) {
		if det.Representation == represent.RepresentationHTML {
			http.NotFound(w, r)
			return
		}
		writeHumanDocument(w, http.StatusNotFound, det.Representation, errorDocument("Not found", r.URL.Path, http.StatusNotFound, []string{"work item not found"}))
		return
	}

	work, err := h.FetchCurrentPacket(r.Context(), id)
	if err != nil {
		if err == sql.ErrNoRows {
			if det.Representation == represent.RepresentationHTML {
				http.NotFound(w, r)
				return
			}
			writeHumanDocument(w, http.StatusNotFound, det.Representation, errorDocument("Not found", r.URL.Path, http.StatusNotFound, []string{"work item not found"}))
			return
		}
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "load work history", http.StatusInternalServerError)
			return
		}
		writeHumanDocument(w, http.StatusInternalServerError, det.Representation, errorDocument("Backend error", r.URL.Path, http.StatusInternalServerError, []string{"load work history"}))
		return
	}

	events, err := h.svc.WorkHistory(r.Context(), id)
	if err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "load work history", http.StatusInternalServerError)
			return
		}
		writeHumanDocument(w, http.StatusInternalServerError, det.Representation, errorDocument("Backend error", r.URL.Path, http.StatusInternalServerError, []string{"load work history"}))
		return
	}

	historyEntries := summarizeHistoryEvents(events)

	if det.Representation != represent.RepresentationHTML {
		writeHumanDocument(w, http.StatusOK, det.Representation, historyDocument(work.ID, historyEntries))
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.historyTemplate.ExecuteTemplate(w, "layout", historyPageData{
		NavActive: "history",
		WorkID:    work.ID,
		WorkTitle: work.Packet.Title,
		Entries:   historyEntries,
	}); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *DraftHandler) HandleSystemHistory(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)

	limit := defaultListLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			if det.Representation == represent.RepresentationHTML {
				http.Error(w, "invalid limit", http.StatusBadRequest)
				return
			}
			writeHumanDocument(w, http.StatusBadRequest, det.Representation, errorDocument("Invalid request", r.URL.Path, http.StatusBadRequest, []string{"invalid limit parameter"}))
			return
		}
		if parsed <= 0 || parsed > maxListLimit {
			parsed = defaultListLimit
		}
		limit = parsed
	}

	events, err := h.svc.RecentEvents(r.Context(), limit)
	if err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "load recent events", http.StatusInternalServerError)
			return
		}
		writeHumanDocument(w, http.StatusInternalServerError, det.Representation, errorDocument("Backend error", r.URL.Path, http.StatusInternalServerError, []string{"load recent events"}))
		return
	}

	entries := summarizeSystemHistoryEvents(events)

	if det.Representation != represent.RepresentationHTML {
		writeHumanDocument(w, http.StatusOK, det.Representation, systemHistoryDocument(entries))
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// historyPageData, not a system-only struct: the template evaluates .WorkID,
	// and a struct without that field fails during execution — after the status
	// line is already written, which turned every visit into a truncated 200
	// instead of an error.
	if err := h.historyTemplate.ExecuteTemplate(w, "layout", historyPageData{
		NavActive: "history",
		Entries:   entries,
	}); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
	}
}

func (h *DraftHandler) CreateDraft(ctx context.Context, input packets.DraftInput) (DraftCreateResult, packets.ValidationErrors, error) {
	if h.svc == nil {
		return DraftCreateResult{}, packets.ValidationErrors{}, errors.New("service is not initialized")
	}

	detail, validation, err := h.svc.CreateWork(ctx, input)
	if !validation.Empty() {
		return DraftCreateResult{}, validation, nil
	}
	if err != nil {
		return DraftCreateResult{}, packets.ValidationErrors{}, err
	}

	return DraftCreateResult{
		ID:           detail.ID,
		Status:       detail.Status,
		Version:      detail.Version,
		ExactHash:    detail.ExactHash,
		QuotientHash: detail.QuotientHash,
		Packet:       detail.Packet,
	}, packets.ValidationErrors{}, nil
}

func (h *DraftHandler) FetchCurrentPacket(ctx context.Context, workID string) (WorkDetail, error) {
	if h.svc == nil {
		return WorkDetail{}, errors.New("service is not initialized")
	}
	return h.svc.GetWork(ctx, workID)
}

// HandleWorkVersionCreate creates a new version of an existing work item.
func (h *DraftHandler) HandleWorkVersionCreate(w http.ResponseWriter, r *http.Request) {
	det := humanRouteRepresentation(r)
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if !isUUID(id) {
		if det.Representation == represent.RepresentationHTML {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusNotFound, apiError{Error: "work item not found"})
		return
	}

	// Check authorization - only allow authenticated users to create versions
	user := middleware.GetUser(r)
	if user == nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "authentication required"})
		return
	}

	if err := r.ParseForm(); err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "parse form", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusBadRequest, apiError{Error: "parse form"})
		return
	}

	input := packets.DraftInput{
		Title:              r.FormValue("title"),
		Kind:               r.FormValue("kind"),
		Scope:              r.FormValue("scope"),
		Deliverables:       r.FormValue("deliverables"),
		AcceptanceCriteria: r.FormValue("acceptance_criteria"),
		RewardModel:        r.FormValue("reward_model"),
		Visibility:         r.FormValue("visibility"),
	}

	result, validationErrors, err := h.svc.CreateWorkVersion(r.Context(), id, input)
	if !validationErrors.Empty() {
		if det.Representation != represent.RepresentationHTML {
			writeJSON(w, http.StatusBadRequest, apiError{
				Error:            "validation failed",
				ValidationErrors: validationErrors,
			})
			return
		}
		http.Redirect(w, r, "/work/"+id, http.StatusSeeOther)
		return
	}
	if err != nil {
		if det.Representation == represent.RepresentationHTML {
			http.Error(w, "failed to create version", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusInternalServerError, apiError{Error: "failed to create version"})
		return
	}

	if det.Representation == represent.RepresentationHTML {
		http.Redirect(w, r, "/work/"+result.ID+"/history", http.StatusSeeOther)
		return
	}

	writeJSON(w, http.StatusCreated, DraftCreateResult{
		ID:           result.ID,
		Status:       result.Status,
		Version:      result.Version,
		ExactHash:    result.ExactHash,
		QuotientHash: result.QuotientHash,
		Packet:       result.Packet,
	})
}

func (h *DraftHandler) FetchRecentWork(ctx context.Context, limit int) ([]WorkListRow, error) {
	if h.svc == nil {
		return nil, errors.New("service is not initialized")
	}

	summaries, err := h.svc.ListRecentWork(ctx, limit)
	if err != nil {
		return nil, err
	}

	out := make([]WorkListRow, 0, len(summaries))
	for _, summary := range summaries {
		out = append(out, WorkListRow{
			ID:         summary.ID,
			Title:      summary.Title,
			Kind:       summary.Kind,
			Visibility: summary.Visibility,
			Status:     summary.Status,
			CreatedAt:  summary.CreatedAt,
		})
	}
	return out, nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func isUUID(v string) bool {
	return uuidPattern.MatchString(strings.ToLower(v))
}
