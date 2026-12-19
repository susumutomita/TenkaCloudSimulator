package cognitoidp

import (
	"bytes"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const hostedLoginPath = "login"

// WithManagedLogin enables the provider picker on an interactive browser
// listener before it starts. The default handler still requires direct SSO.
func WithManagedLogin(browser HostedBrowser) (HostedBrowser, error) {
	b, ok := browser.(*hostedBrowser)
	if !ok || b == nil || b.managedLogin {
		return nil, errInvalid
	}
	configured := *b
	configured.managedLogin = true
	return &configured, nil
}

type hostedChoice struct{ Provider, Path string }

var hostedChoicePage = template.Must(template.New("managed-login").Parse(`<!doctype html>
<html lang="{{.Lang}}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Cognito</title></head>
<body><main><p>TenkaCloud Simulator · Cognito</p><h1>{{.Title}}</h1>
<ul>{{range .Choices}}<li><a href="{{.Path}}">{{.Provider}}</a></li>{{end}}</ul>
</main></body></html>`))

// Validate before exposing a choice and again at authorization. Viewing the
// list never registers an IdP, creates a pending request or sets a cookie.
func (b *hostedBrowser) chooseProvider(w http.ResponseWriter, r *http.Request, scope Scope, id string, q url.Values, login bool) error {
	root := hostedPrefix + id + "/"
	params := q.Encode()
	if len(params) > 8192 {
		return errInvalid
	}
	var choices []hostedChoice
	err := b.transition(r.Context(), scope, id, nil, func(cfg federationConfig, _ federationRevision, _ *hostedState) (bool, error) {
		now := time.Now().UTC()
		client := q.Get("client_id")
		i := cfg.clientIndex(client)
		if i < 0 {
			return false, errInvalid
		}
		scopes := strings.Split(q.Get("scope"), " ")
		for _, name := range cfg.Clients[i].Providers {
			if _, _, _, err := b.binding(cfg, client, name, q.Get("redirect_uri"), scopes, now); err != nil {
				continue
			}
			query := params + "&identity_provider=" + url.QueryEscape(name)
			if len(query) > 8192 {
				return false, errInvalid
			}
			choices = append(choices, hostedChoice{name, root + hostedAuthorize + "?" + query})
		}
		if len(choices) == 0 {
			return false, errInvalid
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	if !login {
		http.Redirect(w, r, root+hostedLoginPath+"?"+params, http.StatusFound)
		return nil
	}
	page := struct {
		Lang, Title string
		Choices     []hostedChoice
	}{"en", "Sign in", choices}
	if q.Get("lang") == "ja" {
		page.Lang, page.Title = "ja", "サインイン"
	}
	var out bytes.Buffer
	if err := hostedChoicePage.Execute(&out, page); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(out.Bytes())
	return nil
}
