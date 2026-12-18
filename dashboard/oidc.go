package dashboard

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/hook"
)

const (
	// oidcClaimsKey is the RequestEvent store key holding the *oidcClaims of
	// an authorized request.
	oidcClaimsKey = "oidc_claims"
	// oidcSuperuserEmail is the synthetic superuser every authorized request
	// acts as.
	oidcSuperuserEmail = "oidc@turbine.local"

	middlewareID = "turbineDashboardOIDC"
)

// discoveryRetryWait throttles discovery attempts while the IdP is down.
var discoveryRetryWait = 3 * time.Second

// oidcClaims are the token claims the dashboard cares about.
type oidcClaims struct {
	Subject           string
	PreferredUsername string
	Roles             []string
}

// oidcAuth validates tokens and authorizes requests.
type oidcAuth struct {
	cfg OIDC
	app core.App

	mu          sync.Mutex
	verifier    *oidc.IDTokenVerifier
	lastAttempt time.Time
	lastErr     error

	superuser *core.Record
}

func newOIDCAuth(app core.App, cfg OIDC) *oidcAuth {
	return &oidcAuth{cfg: cfg, app: app}
}

// getVerifier lazily runs discovery. A failure (IdP briefly down) does not
// fail the app: requests get 503 until discovery succeeds, retried at most
// every discoveryRetryWait. The JWKS is cached and refreshed by go-oidc when
// an unknown key id shows up (rotation).
func (a *oidcAuth) getVerifier() (*oidc.IDTokenVerifier, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.verifier != nil {
		return a.verifier, nil
	}
	if a.lastErr != nil && time.Since(a.lastAttempt) < discoveryRetryWait {
		return nil, a.lastErr
	}
	a.lastAttempt = time.Now()
	// The client carried by this context is also used by the key set for
	// later JWKS fetches, so it must not be request scoped.
	ctx := oidc.ClientContext(context.Background(), a.cfg.HTTPClient)
	provider, err := oidc.NewProvider(ctx, a.cfg.IssuerURL)
	if err != nil {
		a.lastErr = fmt.Errorf("oidc discovery: %w", err)
		return nil, a.lastErr
	}
	a.lastErr = nil
	a.verifier = provider.Verifier(&oidc.Config{
		SkipClientIDCheck: true, // aud/azp checked below
		SkipExpiryCheck:   true, // exp/nbf checked below, with ClockSkew
		SupportedSigningAlgs: []string{
			oidc.RS256, oidc.RS384, oidc.RS512, oidc.PS256, oidc.PS384, oidc.PS512,
			oidc.ES256, oidc.ES384, oidc.ES512,
		},
	})
	return a.verifier, nil
}

var errUnauthorized = errors.New("invalid token")

// validate checks the token and returns its claims.
func (a *oidcAuth) validate(ctx context.Context, raw string) (*oidcClaims, error) {
	v, err := a.getVerifier()
	if err != nil {
		return nil, err
	}
	// Bound the JWKS refresh a verification may trigger.
	ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, a.cfg.HTTPClient), 10*time.Second)
	defer cancel()
	tok, err := v.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUnauthorized, err)
	}
	var all map[string]any
	if err := tok.Claims(&all); err != nil {
		return nil, fmt.Errorf("%w: %v", errUnauthorized, err)
	}

	now := time.Now()
	if tok.Expiry.IsZero() || now.After(tok.Expiry.Add(a.cfg.ClockSkew)) {
		return nil, fmt.Errorf("%w: token expired", errUnauthorized)
	}
	if nbf, ok := all["nbf"].(float64); ok && now.Add(a.cfg.ClockSkew).Before(time.Unix(int64(nbf), 0)) {
		return nil, fmt.Errorf("%w: token not yet valid", errUnauthorized)
	}
	azp, _ := all["azp"].(string)
	if azp != a.cfg.ClientID && !slices.Contains(tok.Audience, a.cfg.ClientID) {
		return nil, fmt.Errorf("%w: audience", errUnauthorized)
	}

	c := &oidcClaims{Subject: tok.Subject, Roles: a.extractRoles(all)}
	c.PreferredUsername, _ = all["preferred_username"].(string)
	return c, nil
}

// extractRoles unions the roles at RoleClaim, realm_access.roles and
// resource_access.<ClientID>.roles.
func (a *oidcAuth) extractRoles(all map[string]any) []string {
	var roles []string
	add := func(v any) {
		list, _ := v.([]any)
		for _, r := range list {
			if s, ok := r.(string); ok && !slices.Contains(roles, s) {
				roles = append(roles, s)
			}
		}
	}
	add(lookupPath(all, a.cfg.RoleClaim))
	add(lookupPath(all, "realm_access.roles"))
	add(lookupPath(all, "resource_access."+a.cfg.ClientID+".roles"))
	return roles
}

// lookupPath resolves a dotted path in a decoded JSON object. A literal
// top-level key wins over the dotted walk, as claim names may contain dots.
func lookupPath(m map[string]any, path string) any {
	if v, ok := m[path]; ok {
		return v
	}
	var cur any = m
	for _, part := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[part]
	}
	return cur
}

func (a *oidcAuth) hasAny(roles, wanted []string) bool {
	for _, r := range wanted {
		if slices.Contains(roles, r) {
			return true
		}
	}
	return false
}

// ensureSuperuser upserts the synthetic superuser. The password is random and
// never shown; password login of _superusers is disabled anyway.
func (a *oidcAuth) ensureSuperuser() error {
	rec, err := a.app.FindAuthRecordByEmail(core.CollectionNameSuperusers, oidcSuperuserEmail)
	if err != nil {
		col, err := a.app.FindCachedCollectionByNameOrId(core.CollectionNameSuperusers)
		if err != nil {
			return err
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return err
		}
		rec = core.NewRecord(col)
		rec.SetEmail(oidcSuperuserEmail)
		rec.SetPassword(hex.EncodeToString(buf))
		if err := a.app.Save(rec); err != nil {
			return fmt.Errorf("create oidc superuser: %w", err)
		}
	}
	a.superuser = rec
	return nil
}

// isDataRoute reports whether the path is protected: everything under /api/
// except the health check.
func isDataRoute(r *http.Request) bool {
	p := r.URL.Path
	if p == "/api/health" {
		return false
	}
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

// dashboardRoute reports the /api routes the dashboard SPA uses: the turbine
// API, records of the pt_* collections, file downloads and realtime.
// Everything else under /api is refused while OIDC is on, because authorized
// requests run as a superuser.
func dashboardRoute(r *http.Request) bool {
	p := r.URL.Path
	switch {
	case p == "/api/pt" || strings.HasPrefix(p, "/api/pt/"):
		return true
	case p == "/api/realtime":
		return true
	case strings.HasPrefix(p, "/api/files/"):
		// The SDK addresses files by collection id, so the collection cannot
		// be checked by name here; file access still follows the record.
		return true
	}
	rest, ok := strings.CutPrefix(p, "/api/collections/")
	if !ok {
		return false
	}
	col, sub, _ := strings.Cut(rest, "/")
	return strings.HasPrefix(col, "pt_") && (sub == "records" || strings.HasPrefix(sub, "records/"))
}

func isReadMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// blockedSuperuserAuth reports the _superusers credential endpoints, which
// are disabled while OIDC is on.
func blockedSuperuserAuth(r *http.Request) bool {
	const prefix = "/api/collections/"
	rest, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok {
		return false
	}
	col, action, ok := strings.Cut(rest, "/")
	if !ok || (col != core.CollectionNameSuperusers && col != "pbc_3142635823") {
		return false
	}
	switch strings.TrimSuffix(action, "/") {
	case "auth-with-password", "auth-with-otp", "request-otp", "auth-refresh",
		"auth-with-oauth2", "request-password-reset", "confirm-password-reset",
		"impersonate":
		return true
	}
	return strings.HasPrefix(action, "impersonate/")
}

func (a *oidcAuth) handler() *hook.Handler[*core.RequestEvent] {
	return &hook.Handler[*core.RequestEvent]{
		Id: middlewareID,
		// Handlers run in ascending priority: this one runs after PocketBase's
		// own auth token loader, so it has the last word on e.Auth.
		Priority: apis.DefaultLoadAuthTokenMiddlewarePriority + 1,
		Func:     a.middleware,
	}
}

func (a *oidcAuth) middleware(e *core.RequestEvent) error {
	r := e.Request
	if !isDataRoute(r) {
		return e.Next()
	}
	if blockedSuperuserAuth(r) {
		return apis.NewForbiddenError("Password and OTP login of superusers is disabled: the dashboard uses OIDC.", nil)
	}
	// CORS preflight never carries credentials and returns no data. The
	// realtime SSE connect is opened by EventSource, which cannot send
	// headers; it carries no data until the (authorized) POST /api/realtime
	// sets subscriptions.
	if r.Method == http.MethodOptions || (r.Method == http.MethodGet && r.URL.Path == "/api/realtime") {
		return e.Next()
	}

	// Whatever PocketBase loaded from the header is not an OIDC identity.
	e.Auth = nil

	// The synthetic superuser must not reach PocketBase admin APIs (settings,
	// backups, logs, collection schema, batch...): only what the dashboard uses.
	if !dashboardRoute(r) {
		return apis.NewForbiddenError("This route is not available through the dashboard login.", nil)
	}

	raw := bearerToken(r.Header.Get("Authorization"))
	if raw == "" {
		return apis.NewApiError(http.StatusUnauthorized, "Missing access token.", nil)
	}
	claims, err := a.validate(r.Context(), raw)
	if err != nil {
		if errors.Is(err, errUnauthorized) {
			e.App.Logger().Debug("dashboard oidc: token rejected", "error", err)
			return apis.NewApiError(http.StatusUnauthorized, "Invalid or expired access token.", nil)
		}
		e.App.Logger().Error("dashboard oidc: unavailable", "error", err)
		return apis.NewApiError(http.StatusServiceUnavailable, "Identity provider unavailable.", nil)
	}

	// POST /api/realtime only sets subscriptions: a read for authorization.
	isRead := isReadMethod(r.Method) || (r.Method == http.MethodPost && r.URL.Path == "/api/realtime")
	switch {
	case a.hasAny(claims.Roles, a.cfg.OperatorRoles):
	case isRead && a.hasAny(claims.Roles, a.cfg.ViewerRoles):
	default:
		return apis.NewForbiddenError("Your roles do not allow this operation.", nil)
	}

	e.Set(oidcClaimsKey, claims)
	e.Auth = a.superuser.Fresh()

	if !isRead {
		attrs := []any{
			"sub", claims.Subject,
			"preferred_username", claims.PreferredUsername,
			"method", r.Method,
			"route", routeOf(r),
			"path", r.URL.Path,
		}
		if id := r.PathValue("id"); id != "" && strings.HasPrefix(r.URL.Path, "/api/pt/workflows/") {
			attrs = append(attrs, "workflow_id", id)
		}
		e.App.Logger().Info("dashboard audit", attrs...)
	}
	return e.Next()
}

func routeOf(r *http.Request) string {
	if r.Pattern != "" {
		return r.Pattern
	}
	return r.URL.Path
}

// bearerToken accepts "Bearer <jwt>" and the raw format sent by the
// PocketBase JS SDK.
func bearerToken(h string) string {
	h = strings.TrimSpace(h)
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return h
}
