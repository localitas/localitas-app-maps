package maps

import (
	"context"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"time"

	"github.com/localitas/localitas-go"
)

var logger = slog.Default().With("component", "maps")

type App struct {
	Store    *Store
	BasePath string
	client   *client.Client
}

func New(c *client.Client, basePath string) *App {
	if basePath == "" {
		basePath = "/"
	}
	return &App{BasePath: basePath, client: c}
}

func (a *App) InitStore(coreURL, dbID, token string) error {
	store, err := OpenStore(coreURL, dbID, token)
	if err != nil {
		return err
	}
	a.Store = store
	return nil
}

func (a *App) Install(ctx context.Context) (string, error) {
	for attempt := 1; ; attempt++ {
		db, err := a.client.CreateSystemDatabase(ctx, DatabaseName)
		if client.IsRefused(err) {
			return "", fmt.Errorf("core refused the app's database %s: %w", DatabaseName, err)
		}
		if err != nil {
			logger.Warn("install attempt failed", "attempt", attempt, "error", err)
			time.Sleep(2 * time.Second)
			continue
		}
		if err := applyEmbeddedMigrations(ctx, a.client, db.ID); err != nil {
			logger.Warn("install migrations attempt failed", "attempt", attempt, "error", err)
			time.Sleep(2 * time.Second)
			continue
		}
		return db.ID, nil
	}
}

func (a *App) handleIndex(w http.ResponseWriter, r *http.Request) {
	tmpl, err := template.ParseFS(TemplatesFS, "templates/index.html")
	if err != nil {
		logger.Error("index template error", "error", err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	tmpl.ExecuteTemplate(w, "index.html", map[string]string{"BasePath": a.BasePath})
}

func (a *App) RegisterRoutes(mux *http.ServeMux) {
	h := &handler{app: a}
	mux.HandleFunc("GET /{$}", a.handleIndex)
	mux.Handle("GET /static/", staticFiles)
	mux.HandleFunc("GET /swagger.json", HandleSwagger)
	mux.HandleFunc("GET /help.md", handleHelpMarkdown)
	// Every route that does work answers a caller core vouches for: lookups
	// a verified person; the import, which fetches from OpenStreetMap and
	// writes the places every person reads, core's nightly job or a person
	// with write scope.
	user := func(pattern string, handler http.HandlerFunc) {
		mux.Handle(pattern, client.AuthMiddleware(handler))
	}
	user("GET /api/geocode", h.handleGeocode)
	user("GET /api/directions", h.handleDirections)
	user("GET /api/poi/search", h.handlePOISearch)
	user("GET /api/poi/autocomplete", h.handlePOIAutocomplete)
	importAsWriter := client.AuthMiddleware(client.RequireScopeFunc(client.ScopeWrite, h.handlePOIImport))
	mux.HandleFunc("POST /api/poi/import", func(w http.ResponseWriter, r *http.Request) {
		if client.IsSystemRequest(r) {
			h.handlePOIImport(w, r)
			return
		}
		importAsWriter.ServeHTTP(w, r)
	})
}
