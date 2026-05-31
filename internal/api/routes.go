// Package api provides HTTP API routing and handlers.
package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"go.uber.org/zap"

	"github.com/pako-tts/server/internal/api/handlers"
	apimiddleware "github.com/pako-tts/server/internal/api/middleware"
	"github.com/pako-tts/server/internal/domain"
	"github.com/pako-tts/server/internal/ui"
)

// RouterDeps contains dependencies for the router.
type RouterDeps struct {
	Logger           *zap.Logger
	ProviderRegistry domain.ProviderRegistry
	Queue            domain.JobQueue
	Storage          domain.AudioStorage
	SyncTimeout      time.Duration
	MaxSyncTextLen   int
	DefaultVoiceID   string
	RetentionHours   int
	OpenAPISpec      []byte
}

// NewRouter creates a new Chi router with all routes and middleware.
func NewRouter(deps *RouterDeps) *chi.Mux {
	r := chi.NewRouter()

	// Global middleware
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(apimiddleware.NewLogging(deps.Logger))
	r.Use(middleware.Recoverer)
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Request-ID"},
		ExposedHeaders:   []string{"X-Request-ID"},
		AllowCredentials: false,
		MaxAge:           300,
	}))

	// Create handlers
	healthHandler := handlers.NewHealthHandler(deps.ProviderRegistry, deps.Logger)
	providersHandler := handlers.NewProvidersHandler(deps.ProviderRegistry, deps.Logger)

	// OpenAPI handler (if spec provided)
	var openAPIHandler *handlers.OpenAPIHandler
	if len(deps.OpenAPISpec) > 0 {
		var err error
		openAPIHandler, err = handlers.NewOpenAPIHandler(deps.OpenAPISpec)
		if err != nil {
			deps.Logger.Warn("Failed to parse OpenAPI spec", zap.Error(err))
		}
	}
	ttsHandler := handlers.NewTTSHandler(
		deps.ProviderRegistry,
		deps.Logger,
		deps.SyncTimeout,
		deps.MaxSyncTextLen,
		deps.DefaultVoiceID,
	)
	jobsHandler := handlers.NewJobsHandler(
		deps.ProviderRegistry,
		deps.Queue,
		deps.Storage,
		deps.Logger,
		deps.DefaultVoiceID,
		deps.RetentionHours,
	)

	// OpenAPI spec at root
	if openAPIHandler != nil {
		r.Get("/openapi.json", openAPIHandler.ServeSpecJSON)
		r.Get("/openapi.yaml", openAPIHandler.ServeSpecYAML)
	}

	// Browser UI
	uiHandler := ui.NewHandler()
	r.Get("/ui", func(w http.ResponseWriter, req *http.Request) {
		// Relative redirect so the UI works behind a reverse proxy that mounts it
		// under a context path (e.g. /tts/ui -> /tts/ui/). http.Redirect would
		// normalize a relative target back to an absolute "/ui/" and drop the
		// prefix, so set the Location header manually.
		w.Header().Set("Location", "ui/")
		w.WriteHeader(http.StatusMovedPermanently)
	})
	r.Get("/ui/", uiHandler.ServeHTTP)

	// API routes
	r.Route("/api/v1", func(r chi.Router) {
		// OpenAPI spec
		if openAPIHandler != nil {
			r.Get("/openapi.json", openAPIHandler.ServeSpecJSON)
			r.Get("/openapi.yaml", openAPIHandler.ServeSpecYAML)
		}

		// Health check
		r.Get("/health", healthHandler.HealthCheck)

		// Providers
		r.Get("/providers", providersHandler.ListProviders)
		r.Get("/providers/{name}/voices", providersHandler.ListVoices)
		r.Get("/providers/{name}/models", providersHandler.ListModels)

		// Synchronous TTS
		r.With(middleware.Timeout(deps.SyncTimeout)).Post("/tts", ttsHandler.SynthesizeTTS)

		// Async Jobs
		r.Post("/jobs", jobsHandler.SubmitJob)
		r.Get("/jobs/{jobID}", jobsHandler.GetJobStatus)
		r.Get("/jobs/{jobID}/result", jobsHandler.GetJobResult)
	})

	return r
}
