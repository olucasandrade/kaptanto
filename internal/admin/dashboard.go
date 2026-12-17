package admin

import (
	"embed"
	"net/http"
	"strings"
)

//go:embed dashboard/*.woff2 dashboard/*.css dashboard/*.js
var consoleAssets embed.FS

//go:embed dashboard.html
var dashboardHTML []byte

//go:embed dashboard-logo.png
var dashboardLogo []byte

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if r.URL.Path == "/dashboard/logo.png" {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(dashboardLogo)
		}
		return
	}
	if name := strings.TrimPrefix(r.URL.Path, "/"); strings.HasPrefix(name, "dashboard/") && name != "dashboard/" {
		data, err := consoleAssets.ReadFile(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		typ := "font/woff2"
		if strings.HasSuffix(name, ".css") {
			typ = "text/css; charset=utf-8"
		}
		if strings.HasSuffix(name, ".js") {
			typ = "text/javascript; charset=utf-8"
		}
		w.Header().Set("Content-Type", typ)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
		return
	}
	if r.URL.Path != "/dashboard" && r.URL.Path != "/dashboard/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(dashboardHTML)
	}
}
