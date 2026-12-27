package quota

import (
	"net/url"
	"strings"

	"github.com/abcdlsj/ak/internal/config"
)

// Target describes a balance request without resolving credentials, running
// scripts or putting query strings or substituted secrets on screen.
func Target(p config.Provider) (source, target string) {
	if p.QuotaCmd != "" {
		return "script", ""
	}
	src, err := resolve(p)
	if err != nil {
		return p.Quota, ""
	}
	var raw string
	switch s := src.(type) {
	case *plugin:
		raw = expand(s.spec.Request.URL, func(k string) string {
			if k == "base" || k == "root" {
				return requestVar(k, p, "")
			}
			return "…"
		})
	case remote:
		raw = strings.TrimSuffix(strings.TrimRight(p.BaseURL, "/"), "/v1") + "/ak/v1/quota"
	case openrouter:
		raw = apiRoot(p.BaseURL) + "/api/v1/key"
	case moonshot:
		raw = apiRoot(p.BaseURL) + "/v1/users/me/balance"
	case opendesign:
		raw = opendesignControl
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return src.ID(), ""
	}
	return src.ID(), u.Scheme + "://" + u.Host + u.Path
}
