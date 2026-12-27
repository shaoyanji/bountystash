package app

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/shaoyanji/bountystash/internal/events"
	"github.com/shaoyanji/bountystash/internal/http/handlers"
	"github.com/shaoyanji/bountystash/internal/service"
	"github.com/shaoyanji/bountystash/internal/static"
	"github.com/shaoyanji/bountystash/internal/vulnerability"
)

// NewRouter wires the thin 0.1 HTTP surface.
func NewRouter(cfg Config) (http.Handler, error) {
	db, err := openPostgres(cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}

	dispatcher := events.NewDispatcher(cfg.WebhookURL, 100, 3)
	svc := service.NewService(db, dispatcher)

	draftHandler, err := handlers.NewDraftHandler(svc)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize draft handler: %w", err)
	}

	reviewHandler, err := handlers.NewReviewHandler(svc)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("initialize review handler: %w", err)
	}
	apiHandler := handlers.NewAPIHandler(svc)
	searchHandler := handlers.NewSearchHandler(svc)
	vulnerabilityHandler := handlers.NewVulnerabilityHandler(vulnerability.NewStore(db))

	r := chi.NewRouter()

	r.Get("/", draftHandler.HandleHome)
	r.Get("/.well-known/bountystash-manifest", handlers.HandleManifest)
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	r.Get("/history", draftHandler.HandleSystemHistory)
	r.Get("/search", searchHandler.HandleSearch)
	r.Post("/draft", draftHandler.HandleDraftPost)
	r.Get("/work/{id}", draftHandler.HandleWorkShow)
	r.Get("/work/{id}/history", draftHandler.HandleWorkHistory)
	r.Get("/examples", handlers.HandleExamplesIndex)
	r.Get("/examples/{slug}", handlers.HandleExampleShow)
	r.Get("/review", reviewHandler.HandleQueue)
	r.Get("/vulnerabilities", vulnerabilityHandler.HandleIndex)
	r.Get("/vulnerabilities/{id}", vulnerabilityHandler.HandleShow)

	r.Get("/static/*", func(w http.ResponseWriter, r *http.Request) {
		fs := http.FS(static.FS)
		http.StripPrefix("/static/", http.FileServer(fs)).ServeHTTP(w, r)
	})

	r.Route("/api", func(api chi.Router) {
		api.Get("/healthz", apiHandler.HandleHealthz)
		api.Get("/examples", apiHandler.HandleExamplesList)
		api.Get("/examples/{slug}", apiHandler.HandleExampleShow)
		api.Get("/review", apiHandler.HandleReview)
		api.Get("/search", apiHandler.HandleSearch)
		api.Get("/work", apiHandler.HandleWorkList)
		api.Get("/work/{id}", apiHandler.HandleWorkShow)
		api.Get("/work/{id}/history", apiHandler.HandleWorkHistory)
		api.Get("/events/recent", apiHandler.HandleRecentEvents)
		api.Get("/vulnerabilities", vulnerabilityHandler.HandleAPIList)
		api.Get("/vulnerabilities/{id}", vulnerabilityHandler.HandleAPIShow)
		api.Get("/vulnerabilities/{id}/valuation", vulnerabilityHandler.HandleAPIValuation)
		api.Post("/draft", apiHandler.HandleDraftCreate)
	})

	return r, nil
}
