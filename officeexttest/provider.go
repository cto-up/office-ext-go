package officeexttest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
)

// Provider is a fake Microsoft or Google: somebody signs in at once, as the
// account it was told. Each refresh token works once.
type Provider struct {
	t   testing.TB
	srv *httptest.Server
	key string

	mu       sync.Mutex
	account  string
	refuses  string
	grants   string
	lasts    time.Duration
	down     bool
	codes    map[string]code
	access   map[string]string // the account, by access token
	refresh  map[string]string
	renewals int
}

type code struct{ account, challenge, back, scope string }

const clientSecret = "fake-client-secret"

// NewProvider starts one, where account signs in, until the test ends.
func NewProvider(t testing.TB, key, account string) *Provider {
	p := &Provider{t: t, key: key, account: account, lasts: time.Hour, codes: map[string]code{}, access: map[string]string{}, refresh: map[string]string{}}
	p.srv = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.srv.Close)
	return p
}

// Config is what WithProviders takes, with the scopes to ask for.
func (p *Provider) Config(scopes ...string) officeext.Provider {
	return officeext.Provider{
		Key: p.key, AuthorizeURL: p.srv.URL + "/authorize", TokenURL: p.srv.URL + "/token",
		ClientID: "fake-client", ClientSecret: clientSecret, Scopes: scopes, Extra: []string{"openid", "email"},
	}
}

func (p *Provider) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// SignsInAs changes who signs in next.
func (p *Provider) SignsInAs(account string) { p.set(func() { p.account = account }) }

// Refuse has the next sign-ins end with an error, such as access_denied; ""
// ends it.
func (p *Provider) Refuse(code string) { p.set(func() { p.refuses = code }) }

// Grant has the next sign-ins give these scopes, whatever was asked.
func (p *Provider) Grant(scopes string) { p.set(func() { p.grants = scopes }) }

// TokensLast changes how long the next access tokens work: one hour until
// then.
func (p *Provider) TokensLast(d time.Duration) { p.set(func() { p.lasts = d }) }

// Down has it answer no token, until Up.
func (p *Provider) Down() { p.set(func() { p.down = true }) }

// Up ends Down.
func (p *Provider) Up() { p.set(func() { p.down = false }) }

// Revoke takes every access back, as its owner or an administrator does.
func (p *Provider) Revoke() {
	p.set(func() { p.access, p.refresh = map[string]string{}, map[string]string{} })
}

// AccountOf is whose access token it is, "" when it does not work.
func (p *Provider) AccountOf(token string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.access[token]
}

// Renewals is how many times an access token was renewed.
func (p *Provider) Renewals() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.renewals
}

func (p *Provider) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/authorize":
		p.authorize(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/token":
		p.token(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != "fake-client" || q.Get("response_type") != "code" || q.Get("state") == "" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		p.t.Errorf("the sign-in page was opened without a client, a state or a PKCE challenge")
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	back := url.Values{"state": {q.Get("state")}}
	if p.refuses != "" {
		back.Set("error", p.refuses)
	} else {
		scope := q.Get("scope")
		if p.grants != "" {
			scope = p.grants
		}
		given := newSecret()
		p.codes[given] = code{p.account, q.Get("code_challenge"), q.Get("redirect_uri"), scope}
		back.Set("code", given)
	}
	http.Redirect(w, r, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
}

func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	no := func(status int, code string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code, "error_description": "about " + p.account})
	}
	if p.down {
		no(http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	if r.PostFormValue("client_id") != "fake-client" || r.PostFormValue("client_secret") != clientSecret {
		no(http.StatusUnauthorized, "invalid_client")
		return
	}
	var account, scope string
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		c, ok := p.codes[r.PostFormValue("code")]
		delete(p.codes, r.PostFormValue("code"))
		proof := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if !ok || c.back != r.PostFormValue("redirect_uri") || c.challenge != base64.RawURLEncoding.EncodeToString(proof[:]) {
			no(http.StatusBadRequest, "invalid_grant")
			return
		}
		account, scope = c.account, c.scope
	case "refresh_token":
		old := r.PostFormValue("refresh_token")
		if account = p.refresh[old]; account == "" {
			no(http.StatusBadRequest, "invalid_grant")
			return
		}
		delete(p.refresh, old)
		p.renewals++
	default:
		no(http.StatusBadRequest, "unsupported_grant_type")
		return
	}
	access, refresh := "access-"+newSecret(), "refresh-"+newSecret()
	p.access[access], p.refresh[refresh] = account, account
	claims, _ := json.Marshal(map[string]string{"aud": "fake-client", "email": account})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": access, "refresh_token": refresh, "expires_in": int(p.lasts.Seconds()), "scope": strings.TrimSpace(scope), "token_type": "Bearer",
		"id_token": "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln",
	})
}
