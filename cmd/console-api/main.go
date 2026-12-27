package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/shaoyanji/bountystash/internal/app"
	"github.com/shaoyanji/bountystash/internal/version"
)

// console-api is the backend bountystash.com calls: the contact form and a
// public read surface. It is a separate binary so a console deploy can never
// restart intake.
func main() {
	cfg := app.LoadConsoleConfig()

	router, err := app.NewConsoleRouter(cfg)
	if err != nil {
		log.Fatalf("failed to initialize console api: %v", err)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("console api listening on %s (%s)", cfg.Addr, version.BuildInfo())
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("console api failed: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("console api shutdown: %v", err)
	}
}
