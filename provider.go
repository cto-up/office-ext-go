package officeext

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	providerTimeout   = 10 * time.Second
	maxProviderAnswer = 64 << 10
	// maxToken is over what providers document: 2 KiB at Google. Microsoft
	// gives no length.
	maxToken    = 16 << 10
	maxAccount  = 320
	maxProvider = 20
	// maxProviders is the contract's.
	maxProviders = 10
)

var (
	providerRe  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	oauthCodeRe = regexp.MustCompile(`^[a-z_]{1,60}$`)
)

// Provider is where somebody signs in for a field of type oauth: Microsoft,
// Google, or any other that has the authorization code flow with PKCE.
type Provider struct {
	// Key is the one the field names under providers.
	Key                    string
	AuthorizeURL, TokenURL string
	ClientID               string
	ClientSecret           string `json:"-"`
	// Scopes are what you ask for. Each must be granted. Those that say who
	// signed in, and that give a lasting access, are in Extra.
	Scopes, Extra []string
	// Params are added to the address of the sign-in page.
	Params map[string]string
}

// Format keeps the client secret out of a print.
func (p Provider) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "provider "+p.Key) }

// Microsoft signs in to Microsoft 365. tenant is the directory whose accounts
// may sign in, or "" for a work account of any organization.
func Microsoft(tenant, clientID, clientSecret string, scopes ...string) Provider {
	if tenant == "" {
		tenant = "organizations"
	}
	at := "https://login.microsoftonline.com/" + url.PathEscape(tenant) + "/oauth2/v2.0/"
	return Provider{
		Key: "microsoft", AuthorizeURL: at + "authorize", TokenURL: at + "token", ClientID: clientID, ClientSecret: clientSecret,
		Scopes: scopes, Extra: []string{"openid", "email", "profile", "offline_access"},
		Params: map[string]string{"prompt": "select_account"},
	}
}

// Google signs in to a Google account. It gives a lasting access only when
// consent is asked each time.
func Google(clientID, clientSecret string, scopes ...string) Provider {
	return Provider{
		Key: "google", AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token",
		ClientID: clientID, ClientSecret: clientSecret, Scopes: scopes, Extra: []string{"openid", "email"},
		Params: map[string]string{"access_type": "offline", "prompt": "consent"},
	}
}

// ProvidersFromEnv are Microsoft and Google, each when its MICROSOFT_CLIENT_ID
// and MICROSOFT_CLIENT_SECRET, or GOOGLE_…, are set, with the scopes asked of
// it by its key. MICROSOFT_TENANT keeps it to one directory.
func ProvidersFromEnv(scopes map[string][]string) ([]Provider, error) {
	var out []Provider
	for _, key := range []string{"microsoft", "google"} {
		if len(scopes[key]) == 0 {
			continue
		}
		name := strings.ToUpper(key)
		id, secret := os.Getenv(name+"_CLIENT_ID"), os.Getenv(name+"_CLIENT_SECRET")
		if id == "" && secret == "" {
			continue
		}
		if id == "" || secret == "" {
			return nil, fmt.Errorf("%s_CLIENT_ID and %s_CLIENT_SECRET go together: one is missing", name, name)
		}
		if key == "google" {
			out = append(out, Google(id, secret, scopes[key]...))
		} else {
			out = append(out, Microsoft(os.Getenv("MICROSOFT_TENANT"), id, secret, scopes[key]...))
		}
	}
	return out, nil
}

func checkProviders(all []Provider, development bool) error {
	if len(all) > maxProviders {
		return fmt.Errorf("%d providers; the limit is %d", len(all), maxProviders)
	}
	for i, p := range all {
		switch {
		case !providerRe.MatchString(p.Key) || len(p.Key) > maxProvider:
			return fmt.Errorf("the provider's key %q is not a-z, 0-9 and -, %d characters at most", p.Key, maxProvider)
		case slices.ContainsFunc(all[:i], func(o Provider) bool { return o.Key == p.Key }):
			return fmt.Errorf("the provider %s is there twice", p.Key)
		case p.ClientID == "" || p.ClientSecret == "" || len(p.Scopes) == 0:
			return fmt.Errorf("the provider %s lacks a client id, a client secret or scopes", p.Key)
		}
		for _, at := range []string{p.AuthorizeURL, p.TokenURL} {
			if u, err := url.Parse(at); err != nil || u.Host == "" || u.Scheme != "https" && !(development && isLoopback(u)) {
				return fmt.Errorf("the provider %s has an address that is not https", p.Key)
			}
		}
	}
	return nil
}

func isLoopback(u *url.URL) bool {
	return u.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
}

// page is where the browser goes to sign in.
func (p Provider) page(back, state, challenge, account string) string {
	q := url.Values{
		"client_id": {p.ClientID}, "response_type": {"code"}, "redirect_uri": {back}, "state": {state},
		"scope":          {strings.Join(slices.Concat(p.Scopes, p.Extra), " ")},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}
	if account != "" {
		q.Set("login_hint", account)
	}
	for k, v := range p.Params {
		q.Set(k, v)
	}
	return p.AuthorizeURL + "?" + q.Encode()
}

// providerError is the provider's refusal: its code only, for its words may
// name the account.
type providerError struct {
	provider, code string
	status         int
}

func (e *providerError) Error() string {
	return fmt.Sprintf("%s refused with HTTP %d %s", e.provider, e.status, e.code)
}

// over says whether only the person can give the access again.
func (e *providerError) over() bool {
	return slices.Contains([]string{"invalid_grant", "interaction_required", "consent_required", "login_required"}, e.code)
}

type tokens struct {
	Access  string  `json:"access_token"`
	Refresh string  `json:"refresh_token"`
	IDToken string  `json:"id_token"`
	Scope   string  `json:"scope"`
	Seconds float64 `json:"expires_in"`
	Error   string  `json:"error"`
}

// ask is a call to the token address. No error holds what was sent or
// answered.
func (p Provider) ask(ctx context.Context, client *http.Client, form url.Values) (tokens, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()
	form.Set("client_id", p.ClientID)
	form.Set("client_secret", p.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return tokens{}, fmt.Errorf("%s did not answer: %w", p.Key, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxProviderAnswer+1))
	if err != nil {
		return tokens{}, fmt.Errorf("%s did not answer: %w", p.Key, err)
	}
	var t tokens
	parsed := len(raw) <= maxProviderAnswer && json.Unmarshal(raw, &t) == nil
	if res.StatusCode != http.StatusOK || t.Error != "" {
		code := t.Error
		if !oauthCodeRe.MatchString(code) {
			code = "unknown"
		}
		return tokens{}, &providerError{provider: p.Key, code: code, status: res.StatusCode}
	}
	if !parsed || t.Access == "" || len(t.Access) > maxToken || len(t.Refresh) > maxToken {
		return tokens{}, fmt.Errorf("%s answered no token, or one over %d bytes", p.Key, maxToken)
	}
	return t, nil
}

// lacks says whether a scope asked for was not granted. A provider that says
// nothing granted them all.
func (p Provider) lacks(granted string) bool {
	if granted == "" {
		return false
	}
	has := strings.Fields(strings.ToLower(granted))
	return slices.ContainsFunc(p.Scopes, func(s string) bool { return !slices.Contains(has, strings.ToLower(s)) })
}

var errNoAccount = errors.New("the provider does not say who signed in")

// accounts are the addresses the id token gives. It came from the provider
// itself over TLS, so its signature adds nothing (OpenID Connect 3.1.3.7).
func (p Provider) accounts(idToken string) ([]string, error) {
	part := strings.Split(idToken, ".")
	if len(part) != 3 {
		return nil, errNoAccount
	}
	raw, err := base64.RawURLEncoding.DecodeString(part[1])
	var claims struct {
		Audience any    `json:"aud"`
		Email    string `json:"email"`
		Name     string `json:"preferred_username"`
	}
	if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Audience != p.ClientID {
		return nil, errNoAccount
	}
	var out []string
	for _, a := range []string{claims.Email, claims.Name} {
		if strings.Contains(a, "@") && len(a) <= maxAccount && !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, errNoAccount
	}
	return out, nil
}
