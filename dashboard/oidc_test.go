package dashboard

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/YakirOren/turbine"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
)

const testClient = "turbine-painel"

// fakeIdP is an OIDC issuer: discovery + JWKS served by httptest.
type fakeIdP struct {
	srv    *httptest.Server
	path   string // realm path, e.g. /auth/realms/x
	mu     sync.Mutex
	key    *rsa.PrivateKey
	kid    string
	issuer string
	down   atomic.Bool
}

func newFakeIdP(t *testing.T, realmPath string) *fakeIdP {
	t.Helper()
	p := &fakeIdP{path: realmPath}
	p.rotate(t, "k1")
	mux := http.NewServeMux()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if p.down.Load() {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc(realmPath+"/.well-known/openid-configuration", guard(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.issuer,
			"jwks_uri":                              p.issuer + "/protocol/openid-connect/certs",
			"authorization_endpoint":                p.issuer + "/protocol/openid-connect/auth",
			"token_endpoint":                        p.issuer + "/protocol/openid-connect/token",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	}))
	mux.HandleFunc(realmPath+"/protocol/openid-connect/certs", guard(func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA", "alg": "RS256", "use": "sig", "kid": p.kid,
			"n": b64(p.key.N.Bytes()),
			"e": b64(big.NewInt(int64(p.key.E)).Bytes()),
		}}})
	}))
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	p.issuer = p.srv.URL + realmPath
	return p
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (p *fakeIdP) rotate(t *testing.T, kid string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	p.key, p.kid = k, kid
	p.mu.Unlock()
}

// sign issues a token signed with key (default: the IdP's current key).
func (p *fakeIdP) sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	p.mu.Lock()
	kid := p.kid
	if key == nil {
		key = p.key
	}
	p.mu.Unlock()
	hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	body, _ := json.Marshal(claims)
	signing := b64(hdr) + "." + b64(body)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64(sig)
}

func (p *fakeIdP) claims(over map[string]any) map[string]any {
	c := map[string]any{
		"iss": p.issuer, "sub": "user-1", "preferred_username": "alice",
		"aud": testClient, "azp": testClient,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
		"realm_access": map[string]any{"roles": []string{"turbine-viewer"}},
	}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

type env struct {
	t   *testing.T
	app *tests.TestApp
	h   http.Handler
}

// newEnv mounts the dashboard on a real PocketBase app and builds the handler
// the same way apis.Serve does: OnServe is triggered with a ServeEvent whose
// final step builds the mux and assigns it to Server.Handler, which is then
// read back after the trigger returns.
func newEnv(t *testing.T, opts ...Option) *env {
	t.Helper()
	e, err := tryEnv(t, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func tryEnv(t *testing.T, opts ...Option) (*env, error) {
	t.Helper()
	app, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	extApp, err := tests.NewTestApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(extApp.Cleanup)
	rt := turbine.NewRuntime(app, turbine.Config{SystemDatabase: turbine.NewSQLiteSystemDatabase(extApp)})
	Mount(app, rt, opts...)

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	se := &core.ServeEvent{App: app, Router: router, Server: &http.Server{}}
	err = app.OnServe().Trigger(se, func(e *core.ServeEvent) error {
		h, err := e.Router.BuildMux()
		if err != nil {
			return err
		}
		e.Server.Handler = h
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &env{t: t, app: app, h: se.Server.Handler}, nil
}

func (e *env) do(method, url, token string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest(method, url, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) want(method, url, token string, status int) *httptest.ResponseRecorder {
	e.t.Helper()
	rec := e.do(method, url, token)
	if rec.Code != status {
		e.t.Fatalf("%s %s = %d, want %d: %s", method, url, rec.Code, status, rec.Body.String())
	}
	return rec
}

func oidcOpts(p *fakeIdP, over func(*OIDC)) Option {
	c := OIDC{
		IssuerURL: p.issuer, ClientID: testClient,
		ViewerRoles: []string{"turbine-viewer"}, OperatorRoles: []string{"turbine-operator"},
	}
	if over != nil {
		over(&c)
	}
	return WithOIDC(c)
}

func realm(roles ...string) map[string]any {
	return map[string]any{"realm_access": map[string]any{"roles": roles}}
}

func TestWithoutOIDCKeepsSuperuserAuth(t *testing.T) {
	e := newEnv(t)
	e.want(http.MethodGet, "/api/pt/workflows", "", http.StatusUnauthorized)
	e.want(http.MethodGet, "/_/turbine/", "", http.StatusOK)
	e.want(http.MethodGet, "/api/pt/workflows", "garbage", http.StatusUnauthorized)
}

func TestOIDCRoles(t *testing.T) {
	idp := newFakeIdP(t, "/auth/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	viewer := idp.sign(t, nil, idp.claims(nil))
	operator := idp.sign(t, nil, idp.claims(realm("turbine-operator")))
	none := idp.sign(t, nil, idp.claims(realm("other")))

	e.want(http.MethodGet, "/api/pt/workflows", viewer, http.StatusOK)
	e.want(http.MethodGet, "/api/pt/workflows", "Bearer "+viewer, http.StatusOK)
	e.want(http.MethodGet, "/api/collections/pt_schedules/records", viewer, http.StatusOK)
	e.want(http.MethodPost, "/api/pt/workflows/abc/cancel", viewer, http.StatusForbidden)
	e.want(http.MethodDelete, "/api/pt/workflows/abc", viewer, http.StatusForbidden)
	e.want(http.MethodPost, "/api/batch", viewer, http.StatusForbidden)

	// operator: reads and writes pass auth (the workflow does not exist).
	e.want(http.MethodGet, "/api/pt/workflows", operator, http.StatusOK)
	rec := e.do(http.MethodPost, "/api/pt/workflows/abc/cancel", operator)
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("operator cancel = %d: %s", rec.Code, rec.Body)
	}

	e.want(http.MethodGet, "/api/pt/workflows", none, http.StatusForbidden)
	e.want(http.MethodGet, "/api/pt/workflows", "", http.StatusUnauthorized)
	// Open routes.
	e.want(http.MethodGet, "/api/health", "", http.StatusOK)
	e.want(http.MethodGet, "/_/turbine/", "", http.StatusOK)
}

func TestOIDCOnlyDashboardRoutes(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	operator := idp.sign(t, nil, idp.claims(realm("turbine-operator")))

	e.want(http.MethodGet, "/api/collections/pt_webhooks/records", operator, http.StatusOK)
	for _, r := range []struct{ method, url string }{
		{http.MethodGet, "/api/settings"},
		{http.MethodPatch, "/api/settings"},
		{http.MethodGet, "/api/backups"},
		{http.MethodGet, "/api/logs"},
		{http.MethodGet, "/api/collections"},
		{http.MethodGet, "/api/collections/pt_webhooks"},
		{http.MethodGet, "/api/collections/_superusers/records"},
		{http.MethodPost, "/api/batch"},
	} {
		e.want(r.method, r.url, operator, http.StatusForbidden)
	}
}

func TestOIDCRealtimeFlow(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	viewer := idp.sign(t, nil, idp.claims(nil))
	// The SSE connect has no token (EventSource); it must not be rejected by
	// the middleware. Use a cancelled context so the stream returns at once.
	req := httptest.NewRequest(http.MethodGet, "/api/realtime", nil)
	ctx, cancel := contextCancelled()
	defer cancel()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req.WithContext(ctx))
	if rec.Code == http.StatusUnauthorized || rec.Code == http.StatusForbidden {
		t.Fatalf("SSE connect = %d", rec.Code)
	}
	// POST subscriptions: token required, viewer allowed. Unknown client id
	// gives 404 from PocketBase, which proves auth passed.
	e.want(http.MethodPost, "/api/realtime", "", http.StatusUnauthorized)
	if rec := e.do(http.MethodPost, "/api/realtime", viewer); rec.Code == 401 || rec.Code == 403 {
		t.Fatalf("viewer realtime POST = %d", rec.Code)
	}
}

func TestOIDCInvalidTokens(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	past := time.Now().Add(-time.Hour).Unix()
	cases := map[string]string{
		"expired":   idp.sign(t, nil, idp.claims(map[string]any{"exp": past})),
		"wrong iss": idp.sign(t, nil, idp.claims(map[string]any{"iss": "https://evil.example/realms/x"})),
		"wrong aud": idp.sign(t, nil, idp.claims(map[string]any{"aud": "other", "azp": "other"})),
		"bad sig":   idp.sign(t, other, idp.claims(nil)),
		"not yet":   idp.sign(t, nil, idp.claims(map[string]any{"nbf": time.Now().Add(time.Hour).Unix()})),
		"garbage":   "not.a.jwt",
	}
	for name, tok := range cases {
		t.Run(name, func(t *testing.T) {
			e.want(http.MethodGet, "/api/pt/workflows", tok, http.StatusUnauthorized)
		})
	}
	// Within the clock skew an expired token still passes; aud or azp suffices.
	e.want(http.MethodGet, "/api/pt/workflows",
		idp.sign(t, nil, idp.claims(map[string]any{"exp": time.Now().Add(-5 * time.Second).Unix()})), http.StatusOK)
	e.want(http.MethodGet, "/api/pt/workflows",
		idp.sign(t, nil, idp.claims(map[string]any{"aud": "account"})), http.StatusOK)
	e.want(http.MethodGet, "/api/pt/workflows",
		idp.sign(t, nil, idp.claims(map[string]any{"azp": nil, "aud": []string{"account", testClient}})), http.StatusOK)
}

func TestOIDCRoleSources(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	res := idp.sign(t, nil, idp.claims(map[string]any{
		"realm_access":    nil,
		"resource_access": map[string]any{testClient: map[string]any{"roles": []string{"turbine-operator"}}},
	}))
	e.want(http.MethodGet, "/api/pt/workflows", res, http.StatusOK)
	if rec := e.do(http.MethodPost, "/api/pt/workflows/abc/cancel", res); rec.Code == 403 || rec.Code == 401 {
		t.Fatalf("resource_access operator = %d", rec.Code)
	}
	// Roles of another client do not count.
	other := idp.sign(t, nil, idp.claims(map[string]any{
		"realm_access":    nil,
		"resource_access": map[string]any{"another": map[string]any{"roles": []string{"turbine-viewer"}}},
	}))
	e.want(http.MethodGet, "/api/pt/workflows", other, http.StatusForbidden)

	// Custom RoleClaim.
	e2 := newEnv(t, oidcOpts(idp, func(c *OIDC) { c.RoleClaim = "groups" }))
	g := idp.sign(t, nil, idp.claims(map[string]any{"realm_access": nil, "groups": []string{"turbine-viewer"}}))
	e2.want(http.MethodGet, "/api/pt/workflows", g, http.StatusOK)
}

func TestOIDCIssuerFlavors(t *testing.T) {
	for _, path := range []string{"/auth/realms/x", "/realms/x"} {
		t.Run(path, func(t *testing.T) {
			idp := newFakeIdP(t, path)
			e := newEnv(t, oidcOpts(idp, nil))
			e.want(http.MethodGet, "/api/pt/workflows", idp.sign(t, nil, idp.claims(nil)), http.StatusOK)
		})
	}
}

func TestOIDCSuperuserPasswordLoginDisabled(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	for _, ep := range []string{"auth-with-password", "auth-with-otp", "request-otp", "auth-refresh"} {
		e.want(http.MethodPost, "/api/collections/_superusers/"+ep, "", http.StatusForbidden)
	}
}

func TestOIDCKeyRotation(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil))
	e.want(http.MethodGet, "/api/pt/workflows", idp.sign(t, nil, idp.claims(nil)), http.StatusOK)
	idp.rotate(t, "k2")
	e.want(http.MethodGet, "/api/pt/workflows", idp.sign(t, nil, idp.claims(nil)), http.StatusOK)
}

func TestOIDCDiscoveryRetried(t *testing.T) {
	old := discoveryRetryWait
	discoveryRetryWait = 10 * time.Millisecond
	t.Cleanup(func() { discoveryRetryWait = old })

	idp := newFakeIdP(t, "/realms/x")
	idp.down.Store(true)
	// IdP down at startup: the app boots and requests get 503 ...
	e := newEnv(t, oidcOpts(idp, nil))
	tok := idp.sign(t, nil, idp.claims(nil))
	e.want(http.MethodGet, "/api/pt/workflows", tok, http.StatusServiceUnavailable)
	// ... until discovery succeeds.
	idp.down.Store(false)
	time.Sleep(20 * time.Millisecond)
	e.want(http.MethodGet, "/api/pt/workflows", tok, http.StatusOK)
}

func TestInvalidConfigFailsServe(t *testing.T) {
	bad := []Option{
		WithBasePath(BasePath{Path: "turbine"}),
		WithBasePath(BasePath{Path: "/turbine/"}),
		WithBasePath(BasePath{Path: "/api"}),
		WithOIDC(OIDC{ClientID: "c", ViewerRoles: []string{"r"}}),
		WithOIDC(OIDC{IssuerURL: "https://h/realms/x", ViewerRoles: []string{"r"}}),
		WithOIDC(OIDC{IssuerURL: "https://h/realms/x", ClientID: "c"}),
	}
	for i, o := range bad {
		if _, err := tryEnv(t, o); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
}

var metaRe = regexp.MustCompile(`<meta name="turbine-config" content="([^"]*)">`)

func spaConfigOf(t *testing.T, body string) (cfg map[string]any, base string) {
	t.Helper()
	m := metaRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no turbine-config meta in %s", body)
	}
	if err := json.Unmarshal([]byte(html.UnescapeString(m[1])), &cfg); err != nil {
		t.Fatal(err)
	}
	b := regexp.MustCompile(`<base href="([^"]*)">`).FindAllStringSubmatch(body, -1)
	if len(b) != 1 {
		t.Fatalf("want exactly one <base>, got %d", len(b))
	}
	return cfg, b[0][1]
}

func TestIndexInjection(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	t.Run("pocketbase root", func(t *testing.T) {
		rec := newEnv(t).want(http.MethodGet, "/_/turbine/", "", 200)
		cfg, base := spaConfigOf(t, rec.Body.String())
		if base != "/_/turbine/" || cfg["basePath"] != "" || cfg["auth"] != "pocketbase" {
			t.Fatalf("%v %s", cfg, base)
		}
		if _, ok := cfg["issuer"]; ok {
			t.Fatal("issuer leaked")
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q", cc)
		}
	})
	t.Run("oidc with basePath", func(t *testing.T) {
		e := newEnv(t, oidcOpts(idp, nil), WithBasePath(BasePath{Path: "/turbine"}))
		rec := e.want(http.MethodGet, "/turbine/_/turbine/", "", 200)
		cfg, base := spaConfigOf(t, rec.Body.String())
		if base != "/turbine/_/turbine/" || cfg["basePath"] != "/turbine" || cfg["auth"] != "oidc" ||
			cfg["issuer"] != idp.issuer || cfg["clientId"] != testClient || cfg["roleClaim"] != "realm_access.roles" {
			t.Fatalf("%v %s", cfg, base)
		}
		if v, _ := cfg["viewerRoles"].([]any); len(v) != 1 || v[0] != "turbine-viewer" {
			t.Fatalf("viewerRoles %v", cfg["viewerRoles"])
		}
		if o, _ := cfg["operatorRoles"].([]any); len(o) != 1 || o[0] != "turbine-operator" {
			t.Fatalf("operatorRoles %v", cfg["operatorRoles"])
		}
		if !strings.Contains(rec.Body.String(), `src="/turbine/_/turbine/assets/`) {
			t.Fatal("asset URLs not prefixed")
		}
	})
	t.Run("escaping", func(t *testing.T) {
		evil := `https://h.example/realms/x"><script>alert(1)</script>`
		e := newEnv(t, WithOIDC(OIDC{IssuerURL: evil, ClientID: `c"'<`, ViewerRoles: []string{"r"}}))
		rec := e.want(http.MethodGet, "/_/turbine/", "", 200)
		body := rec.Body.String()
		if strings.Contains(body, "<script>alert") {
			t.Fatal("unescaped issuer")
		}
		cfg, _ := spaConfigOf(t, body)
		if cfg["issuer"] != evil || cfg["clientId"] != `c"'<` {
			t.Fatalf("round trip %v", cfg)
		}
	})
	t.Run("existing base replaced", func(t *testing.T) {
		out, err := renderIndex([]byte(`<html><head ><base href="/x/"><title>t</title></head></html>`), &options{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(out), "<base") != 1 || strings.Contains(string(out), "/x/") {
			t.Fatalf("%s", out)
		}
	})
}

func TestBasePathForkStrips(t *testing.T) {
	idp := newFakeIdP(t, "/realms/x")
	e := newEnv(t, oidcOpts(idp, nil), WithBasePath(BasePath{Path: "/turbine"}))
	tok := idp.sign(t, nil, idp.claims(nil))
	e.want(http.MethodGet, "/turbine/api/pt/workflows", tok, 200)
	e.want(http.MethodGet, "/turbine/api/collections/pt_schedules/records", tok, 200)
	e.want(http.MethodGet, "/turbine/api/pt/workflows", "", 401)
	e.want(http.MethodGet, "/turbine/_/turbine/workflows/abc", "", 200)
	e.want(http.MethodGet, "/api/pt/workflows", tok, 404)
	e.want(http.MethodGet, "/_/turbine/", "", 404)
	e.want(http.MethodGet, "/turbine-evil/api/pt/workflows", tok, 404)
	rec := e.want(http.MethodGet, "/turbine", "", http.StatusPermanentRedirect)
	if loc := rec.Header().Get("Location"); loc != "/turbine/_/turbine/" {
		t.Fatalf("redirect %q", loc)
	}
}

func TestBasePathProxyStrips(t *testing.T) {
	e := newEnv(t, WithBasePath(BasePath{Path: "/turbine", ProxyStripsPrefix: true}))
	e.want(http.MethodGet, "/api/pt/workflows", "", 401)
	rec := e.want(http.MethodGet, "/_/turbine/", "", 200)
	cfg, base := spaConfigOf(t, rec.Body.String())
	if base != "/turbine/_/turbine/" || cfg["basePath"] != "/turbine" {
		t.Fatalf("%v %s", cfg, base)
	}
	// The server does not strip: the prefixed path is unknown to it.
	e.want(http.MethodGet, "/turbine/api/pt/workflows", "", 404)
}

func TestNoBasePathRoutesAtRoot(t *testing.T) {
	e := newEnv(t)
	e.want(http.MethodGet, "/_/turbine/workflows/abc", "", 200)
	e.want(http.MethodGet, "/turbine/_/turbine/", "", 404)
}

func contextCancelled() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx, cancel
}
