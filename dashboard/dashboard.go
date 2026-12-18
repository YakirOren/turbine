package dashboard

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/YakirOren/turbine"
	"github.com/pocketbase/pocketbase/core"
)

//go:embed dist/*
var dashboardFS embed.FS

// Mount serves the embedded dashboard SPA at /_/turbine/ and registers
// custom API endpoints at /api/pt/.
//
// Without options every route requires PocketBase superuser auth. WithOIDC
// replaces that with RH-SSO / Keycloak tokens and role based authorization;
// WithBasePath serves everything under a public prefix.
//
// Mount has no error return: invalid options (see BasePath and OIDC) make the
// OnServe hook fail, so app.Start returns the error.
func Mount(app core.App, rt *turbine.Runtime, opts ...Option) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := o.normalize(); err != nil {
			return err
		}

		subFS, err := fs.Sub(dashboardFS, "dist")
		if err != nil {
			return err
		}

		rawIndex, err := fs.ReadFile(subFS, "index.html")
		if err != nil {
			return err
		}
		indexHTML, err := renderIndex(rawIndex, &o)
		if err != nil {
			return err
		}

		if o.oidc != nil {
			auth := newOIDCAuth(app, *o.oidc)
			if err := auth.ensureSuperuser(); err != nil {
				return err
			}
			se.Router.Bind(auth.handler())
		}

		fileServer := http.StripPrefix(spaPath, http.FileServerFS(subFS))

		serveIndex := func(e *core.RequestEvent) error {
			h := e.Response.Header()
			h.Set("Content-Type", "text/html; charset=utf-8")
			// The injected config is per deployment.
			h.Set("Cache-Control", "no-store")
			e.Response.WriteHeader(http.StatusOK)
			_, werr := e.Response.Write(indexHTML)
			return werr
		}

		se.Router.GET("/_/turbine/{path...}", func(e *core.RequestEvent) error {
			path := e.Request.PathValue("path")

			if path != "" && path != "index.html" {
				if _, err := fs.Stat(subFS, path); err == nil {
					if strings.HasPrefix(path, "assets/") {
						e.Response.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					}
					fileServer.ServeHTTP(e.Response, e.Request)
					return nil
				}
			}

			// SPA fallback
			return serveIndex(e)
		})

		registerRoutes(se, rt)

		if err := se.Next(); err != nil {
			return err
		}

		// PocketBase assigns se.Server.Handler in the final step of the
		// OnServe chain and serves after the trigger returns, so wrapping
		// here, after Next, takes effect.
		if o.basePath != nil && o.basePath.Path != "" && !o.basePath.ProxyStripsPrefix && se.Server != nil {
			se.Server.Handler = stripBasePath(o.basePath.Path, se.Server.Handler)
		}
		return nil
	})
}

// stripBasePath serves h under prefix: requests outside it get 404, the bare
// prefix redirects to the SPA.
func stripBasePath(prefix string, h http.Handler) http.Handler {
	strip := http.StripPrefix(prefix, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == prefix:
			http.Redirect(w, r, prefix+spaPath, http.StatusPermanentRedirect)
		case strings.HasPrefix(r.URL.Path, prefix+"/"):
			strip.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}
