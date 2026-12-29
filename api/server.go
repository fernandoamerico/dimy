package api

import (
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/fernandoamerico/dimy/handlers"
)

// maxJSONBytes caps every request body except uploads, which have their own limit.
const maxJSONBytes = 5 << 20

// StartServer initializes the HTTP router and starts listening.
func StartServer(port string, frontendFS fs.FS) error {
	handler, err := NewHandler(frontendFS)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	log.Printf("Starting Dimy Server on port %s...", port)
	return server.ListenAndServe()
}

// NewHandler builds the whole router, so tests can drive it without a socket.
func NewHandler(frontendFS fs.FS) (http.Handler, error) {
	mux := http.NewServeMux()

	// API Routes (using Go 1.22 enhanced routing)
	mux.HandleFunc("POST /api/auth/login", handlers.LoginHandler)
	mux.HandleFunc("POST /api/auth/logout", handlers.LogoutHandler)
	mux.HandleFunc("POST /api/auth/setup", handlers.SetupHandler)
	mux.HandleFunc("GET /api/auth/me", handlers.RequireAuth(handlers.MeHandler))
	mux.HandleFunc("PUT /api/auth/me", handlers.RequireAuth(handlers.UpdateMeHandler))

	mux.HandleFunc("GET /api/config", handlers.GetConfigHandler)
	mux.HandleFunc("GET /api/system/config", handlers.RequireAuth(handlers.RequireRole("manager", "it_manager", "auditor")(handlers.GetSystemConfigHandler)))
	mux.HandleFunc("POST /api/system/config", handlers.RequireAuth(handlers.RequireRole("manager", "it_manager")(handlers.SetSystemConfigHandler)))
	mux.HandleFunc("POST /api/system/test-supabase", handlers.RequireAuth(handlers.RequireRole()(handlers.TestSupabaseConnectionHandler)))
	mux.HandleFunc("POST /api/system/test-r2", handlers.RequireAuth(handlers.RequireRole()(handlers.TestR2ConnectionHandler)))
	mux.HandleFunc("GET /api/system/test-database", handlers.RequireAuth(handlers.RequireRole()(handlers.TestDatabaseConnectionHandler)))
	mux.HandleFunc("GET /api/business", handlers.GetBusinessInfoHandler)
	mux.HandleFunc("GET /api/system/update", handlers.RequireAuth(handlers.CheckUpdateHandler))
	mux.HandleFunc("GET /api/system/version", handlers.RequireAuth(handlers.GetSystemVersionHandler))
	mux.HandleFunc("GET /api/system/status", handlers.RequireAuth(handlers.GetSystemStatusHandler))

	// API Keys
	mux.HandleFunc("GET /api/system/api-keys", handlers.RequireAuth(handlers.RequireRole("it_manager", "auditor")(handlers.GetApiKeysHandler)))
	mux.HandleFunc("POST /api/system/api-keys", handlers.RequireAuth(handlers.RequireRole()(handlers.CreateApiKeyHandler)))
	mux.HandleFunc("DELETE /api/system/api-keys/{id}", handlers.RequireAuth(handlers.RequireRole()(handlers.DeleteApiKeyHandler)))

	// Users API
	mux.HandleFunc("GET /api/users", handlers.RequireAuth(handlers.RequireRole("it_manager", "auditor")(handlers.ListUsersHandler)))
	mux.HandleFunc("POST /api/users", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.CreateUserHandler)))
	mux.HandleFunc("PUT /api/users/{id}", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.UpdateUserHandler)))
	mux.HandleFunc("DELETE /api/users/{id}", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.DeleteUserHandler)))

	// Extensions API
	mux.HandleFunc("GET /api/extensions", handlers.RequireAuth(handlers.RequireRole("manager", "it_manager", "auditor")(handlers.GetExtensionsHandler)))
	mux.HandleFunc("POST /api/extensions/install", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.InstallExtensionHandler)))
	mux.HandleFunc("POST /api/extensions/toggle/{id}", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.ToggleExtensionHandler)))
	mux.HandleFunc("POST /api/extensions/uninstall/{id}", handlers.RequireAuth(handlers.RequireRole("it_manager")(handlers.UninstallExtensionHandler)))

	// Schema API
	mux.HandleFunc("GET /api/schema/collections", handlers.GetCollectionsHandler)
	mux.HandleFunc("GET /api/schema/collections/{id}", handlers.RequireAuth(handlers.RequireRole("manager", "auditor")(handlers.GetCollectionByIdHandler)))
	mux.HandleFunc("POST /api/schema/collections", handlers.RequireAuth(handlers.RequireRole("manager")(handlers.CreateCollectionHandler)))
	mux.HandleFunc("PUT /api/schema/collections/{id}", handlers.RequireAuth(handlers.RequireRole("manager")(handlers.UpdateCollectionHandler)))
	mux.HandleFunc("DELETE /api/schema/collections/{id}", handlers.RequireAuth(handlers.RequireRole("manager")(handlers.DeleteCollectionHandler)))

	// Content API
	mux.HandleFunc("GET /api/content/collections/{slug}", handlers.GetCollectionBySlugHandler)
	mux.HandleFunc("GET /api/content/documents", handlers.GetDocumentsHandler)
	mux.HandleFunc("GET /api/content/documents/{id}", handlers.GetDocumentHandler)
	mux.HandleFunc("POST /api/content/documents", handlers.RequireAuth(handlers.RequireRole("manager", "write")(handlers.CreateDocumentHandler)))
	mux.HandleFunc("PUT /api/content/documents/{id}", handlers.RequireAuth(handlers.RequireRole("manager", "write")(handlers.UpdateDocumentHandler)))
	mux.HandleFunc("DELETE /api/content/documents/{id}", handlers.RequireAuth(handlers.RequireRole("manager", "write")(handlers.DeleteDocumentHandler)))

	// Upload API
	mux.HandleFunc("POST /api/upload", handlers.RequireAuth(handlers.RequireRole("manager", "write")(handlers.UploadHandler)))

	// Media API
	mux.HandleFunc("GET /api/media", handlers.RequireAuth(handlers.RequireRole("manager", "auditor")(handlers.ListMediaHandler)))
	mux.HandleFunc("GET /api/media/stats", handlers.RequireAuth(handlers.RequireRole("manager", "auditor")(handlers.GetMediaStatsHandler)))
	mux.HandleFunc("PUT /api/media/{id}", handlers.RequireAuth(handlers.RequireRole("manager")(handlers.UpdateMediaHandler)))
	mux.HandleFunc("DELETE /api/media/{id}", handlers.RequireAuth(handlers.RequireRole("manager")(handlers.DeleteMediaHandler)))

	mux.Handle("GET /uploads/", uploadsHandler())

	// Embed Static Frontend SPA
	staticDir, err := fs.Sub(frontendFS, "frontend/out")
	if err != nil {
		return nil, err
	}

	fileServer := http.FileServer(http.FS(staticDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}

		// Clean the path
		path := r.URL.Path
		if path == "/" {
			path = "/index.html"
		} else {
			// If it's a directory request or has a trailing slash, strip it for the .html check
			cleanPath := strings.TrimSuffix(path, "/")

			// Check if the exact path exists
			_, err := fs.Stat(staticDir, strings.TrimPrefix(path, "/"))
			if err != nil {
				// Try with .html extension
				htmlPath := strings.TrimPrefix(cleanPath, "/") + ".html"
				if _, err := fs.Stat(staticDir, htmlPath); err == nil {
					r.URL.Path = cleanPath + ".html"
				}
			}
		}

		fileServer.ServeHTTP(w, r)
	})

	// Wrap with Secure CORS and Logging middleware
	return loggingMiddleware(corsMiddleware(limitBody(mux))), nil
}

func limitBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/upload" {
			r.Body = http.MaxBytesReader(w, r.Body, maxJSONBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// uploadsHandler serves local uploads. No directory listing, and nothing an
// uploaded file contains (an SVG script, say) runs on the panel's origin.
func uploadsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/uploads/")
		if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
			http.NotFound(w, r)
			return
		}
		path := filepath.Join(handlers.UploadDir(), name)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !strings.HasSuffix(strings.ToLower(name), ".pdf") {
			w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
		}
		http.ServeFile(w, r, path)
	})
}

// corsMiddleware lets ALLOWED_ORIGINS send cookies. Any other origin can read
// the API only without credentials (public content, or with an API key).
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			w.Header().Add("Vary", "Origin")
			if isAllowedOrigin(origin) {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Expose-Headers", "X-Total-Count")

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isAllowedOrigin(origin string) bool {
	for _, o := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" && o == origin {
			return true
		}
	}
	return false
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
