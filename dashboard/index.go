package dashboard

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"regexp"
	"strings"
)

const spaPath = "/_/turbine/"

// spaConfig is the runtime config the SPA reads from
// <meta name="turbine-config" content="...">.
type spaConfig struct {
	BasePath      string   `json:"basePath"`
	Auth          string   `json:"auth"` // "pocketbase" or "oidc"
	Issuer        string   `json:"issuer,omitempty"`
	ClientID      string   `json:"clientId,omitempty"`
	ViewerRoles   []string `json:"viewerRoles,omitempty"`
	OperatorRoles []string `json:"operatorRoles,omitempty"`
	RoleClaim     string   `json:"roleClaim,omitempty"`
}

var headTmpl = template.Must(template.New("head").Parse(
	`<base href="{{.Base}}"><meta name="turbine-config" content="{{.Config}}">`))

var (
	baseTagRe = regexp.MustCompile(`(?i)<base\b[^>]*>`)
	headOpen  = regexp.MustCompile(`(?i)<head\b[^>]*>`)
)

func (o *options) spaConfig() spaConfig {
	cfg := spaConfig{BasePath: o.publicBase(), Auth: "pocketbase"}
	if c := o.oidc; c != nil {
		cfg.Auth = "oidc"
		cfg.Issuer = c.IssuerURL
		cfg.ClientID = c.ClientID
		cfg.ViewerRoles = c.ViewerRoles
		cfg.OperatorRoles = c.OperatorRoles
		cfg.RoleClaim = c.RoleClaim
	}
	return cfg
}

// renderIndex injects <base href> and the turbine-config meta right after the
// opening <head> tag, dropping any <base> already present. Values go through
// html/template, which escapes them for HTML attribute context.
func renderIndex(src []byte, o *options) ([]byte, error) {
	cfg := o.spaConfig()
	cfgJSON, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	var snippet bytes.Buffer
	err = headTmpl.Execute(&snippet, map[string]string{
		"Base":   cfg.BasePath + spaPath,
		"Config": string(cfgJSON),
	})
	if err != nil {
		return nil, err
	}

	out := baseTagRe.ReplaceAll(src, nil)
	loc := headOpen.FindIndex(out)
	if loc == nil {
		return nil, fmt.Errorf("dashboard: index.html has no <head> tag")
	}
	if cfg.BasePath != "" {
		// Root-relative asset URLs of the build must live under the prefix too.
		out = []byte(prefixAssetURLs(string(out), cfg.BasePath))
		loc = headOpen.FindIndex(out)
	}
	var res bytes.Buffer
	res.Grow(len(out) + snippet.Len())
	res.Write(out[:loc[1]])
	res.Write(snippet.Bytes())
	res.Write(out[loc[1]:])
	return res.Bytes(), nil
}

func prefixAssetURLs(html, base string) string {
	for _, q := range []string{`"`, `'`} {
		html = strings.ReplaceAll(html, "="+q+spaPath, "="+q+base+spaPath)
	}
	return html
}
