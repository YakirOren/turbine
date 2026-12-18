package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// BasePath serves the dashboard under a public prefix (e.g. "/turbine").
//
// PocketBase's native "/api" prefix is fixed, so BasePath does not rename
// routes: it is a public prefix that the SPA uses in every URL. With Path
// "/turbine" the public URLs are "/turbine/_/turbine/" (SPA),
// "/turbine/api/pt/*", "/turbine/api/collections/*", "/turbine/api/realtime"
// and "/turbine/api/files/*".
type BasePath struct {
	// Path starts with "/" and has no trailing "/". Empty means the root
	// (default behavior).
	Path string
	// ProxyStripsPrefix is true when a reverse proxy already strips the
	// prefix before the request reaches the server. The server then only uses
	// Path to build URLs (SPA, <base href>, OIDC redirect). When false (the
	// default) the server strips the prefix itself, rejecting requests
	// outside it with 404. That wrapping is installed on the http.Server that
	// PocketBase's apis.Serve builds; any other host must apply
	// http.StripPrefix itself.
	ProxyStripsPrefix bool
}

// OIDC enables RH-SSO / Keycloak login. The SPA runs the Authorization Code +
// PKCE flow; the server only validates the access token of every request
// (statelessly, by JWKS) and authorizes by token role. Nil keeps the
// PocketBase superuser login.
type OIDC struct {
	// IssuerURL is the realm URL: RH-SSO "https://host/auth/realms/realm",
	// Keycloak 17+ "https://host/realms/realm". Endpoints and JWKS come from
	// its discovery document.
	IssuerURL string
	// ClientID is the public SPA client (PKCE). It must be in the token "aud"
	// or equal to "azp".
	ClientID string
	// ViewerRoles: any of them grants read access (GET/HEAD).
	ViewerRoles []string
	// OperatorRoles: any of them grants write access (POST/PATCH/DELETE) and
	// also read access.
	OperatorRoles []string
	// RoleClaim is the dotted path of the roles claim. Default
	// "realm_access.roles". Roles in "resource_access.<ClientID>.roles" and in
	// "realm_access.roles" are always accepted too.
	RoleClaim string
	// ClockSkew tolerance for exp/nbf. Default 30s.
	ClockSkew time.Duration
	// HTTPClient is used for discovery and JWKS requests. Default: a client
	// with a 10s timeout.
	HTTPClient *http.Client
}

type options struct {
	basePath *BasePath
	oidc     *OIDC
}

// Option configures Mount.
type Option func(*options)

// WithBasePath serves the dashboard under a public prefix. See BasePath.
func WithBasePath(cfg BasePath) Option {
	return func(o *options) { o.basePath = &cfg }
}

// WithOIDC enables RH-SSO / Keycloak login and role based authorization. See
// OIDC.
func WithOIDC(cfg OIDC) Option {
	return func(o *options) { o.oidc = &cfg }
}

// normalize validates the options and fills defaults. Errors surface from the
// OnServe hook, so app.Start fails.
func (o *options) normalize() error {
	if o.basePath != nil {
		p := o.basePath.Path
		if p != "" {
			if !strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, "//") ||
				strings.ContainsAny(p, "?#\\ ") {
				return fmt.Errorf("dashboard: invalid BasePath.Path %q: must start with \"/\" and have no trailing \"/\"", p)
			}
			if p == "/api" || strings.HasPrefix(p, "/api/") || p == "/_" || strings.HasPrefix(p, "/_/") {
				return fmt.Errorf("dashboard: BasePath.Path %q collides with PocketBase routes", p)
			}
		}
	}
	if c := o.oidc; c != nil {
		u, err := url.Parse(c.IssuerURL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("dashboard: invalid OIDC.IssuerURL %q: want an absolute http(s) URL", c.IssuerURL)
		}
		if c.ClientID == "" {
			return errors.New("dashboard: OIDC.ClientID is required")
		}
		c.ViewerRoles = cleanRoles(c.ViewerRoles)
		c.OperatorRoles = cleanRoles(c.OperatorRoles)
		if len(c.ViewerRoles) == 0 && len(c.OperatorRoles) == 0 {
			return errors.New("dashboard: OIDC needs at least one of ViewerRoles or OperatorRoles")
		}
		if c.RoleClaim == "" {
			c.RoleClaim = "realm_access.roles"
		}
		if c.ClockSkew == 0 {
			c.ClockSkew = 30 * time.Second
		}
		if c.HTTPClient == nil {
			c.HTTPClient = &http.Client{Timeout: 10 * time.Second}
		}
	}
	return nil
}

func cleanRoles(in []string) []string {
	var out []string
	for _, r := range in {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

func (o *options) publicBase() string {
	if o.basePath == nil {
		return ""
	}
	return o.basePath.Path
}
