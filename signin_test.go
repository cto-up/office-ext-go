package officeext

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAServiceDoesNotStartWithAProviderItCannotUse(t *testing.T) {
	good := Microsoft("", "id", "secret", "mail")
	with := func(change func(*Config)) Config {
		cfg := Config{Manifest: testManifest, Offices: []string{"https://a.example"}, Store: NewMemoryStore(), Development: true, Providers: []Provider{good}, PublicURL: "https://mail.acme.example"}
		change(&cfg)
		return cfg
	}
	provider := func(change func(*Provider)) Config {
		return with(func(c *Config) { change(&c.Providers[0]) })
	}
	for name, c := range map[string]struct {
		cfg  Config
		says string
	}{
		"right":                 {with(func(*Config) {}), ""},
		"no provider, no place": {with(func(c *Config) { c.Providers, c.PublicURL = nil, "" }), ""},
		"in development":        {with(func(c *Config) { c.PublicURL = "" }), ""},
		"a path":                {with(func(c *Config) { c.PublicURL += "/mail" }), "PUBLIC_URL"},
		"http":                  {with(func(c *Config) { c.PublicURL = "http://mail.acme.example" }), "PUBLIC_URL"},
		"twice":                 {with(func(c *Config) { c.Providers = append(c.Providers, good) }), "twice"},
		"eleven":                {with(func(c *Config) { c.Providers = make([]Provider, 11) }), "the limit is 10"},
		"no scope":              {provider(func(p *Provider) { p.Scopes = nil }), "scopes"},
		"no client secret":      {provider(func(p *Provider) { p.ClientSecret = "" }), "client secret"},
		"a key of 21":           {provider(func(p *Provider) { p.Key = strings.Repeat("a", 21) }), "20 characters"},
		"a token over http":     {provider(func(p *Provider) { p.TokenURL = "http://login.example/token" }), "not https"},
	} {
		_, err := newService(t.Context(), c.cfg, &bare{})
		if c.says == "" && err != nil || c.says != "" && (err == nil || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestProvidersComeFromTheEnvironment(t *testing.T) {
	scopes := map[string][]string{"microsoft": {"mail"}, "google": {"mail"}}
	for _, name := range []string{"MICROSOFT_CLIENT_ID", "MICROSOFT_CLIENT_SECRET", "MICROSOFT_TENANT", "GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET"} {
		t.Setenv(name, "")
	}
	if got, err := ProvidersFromEnv(scopes); err != nil || len(got) != 0 {
		t.Errorf("without any: %v, %v", got, err)
	}
	t.Setenv("GOOGLE_CLIENT_ID", "id")
	if _, err := ProvidersFromEnv(scopes); err == nil || !strings.Contains(err.Error(), "GOOGLE_CLIENT_SECRET") {
		t.Errorf("half of one: %v", err)
	}
	t.Setenv("GOOGLE_CLIENT_SECRET", "secret")
	t.Setenv("MICROSOFT_CLIENT_ID", "id")
	t.Setenv("MICROSOFT_CLIENT_SECRET", "secret")
	t.Setenv("MICROSOFT_TENANT", "acme.example")
	got, err := ProvidersFromEnv(scopes)
	if err != nil || len(got) != 2 || !strings.Contains(got[0].AuthorizeURL, "/acme.example/") || got[1].Key != "google" {
		t.Errorf("both: %v, %v", got, err)
	}
	if err := checkProviders(got, false); err != nil {
		t.Error(err)
	}
}

func TestWhatAProviderAnswersIsReadWithinItsLimits(t *testing.T) {
	size, status := maxToken, http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"error":""}`, strings.Repeat("a", size))
	}))
	defer srv.Close()
	p := Google("id", "secret", "mail")
	p.TokenURL = srv.URL
	if _, err := p.ask(t.Context(), srv.Client(), url.Values{}); err != nil {
		t.Errorf("a token at the limit: %v", err)
	}
	size++
	if _, err := p.ask(t.Context(), srv.Client(), url.Values{}); err == nil {
		t.Error("a token over the limit was taken")
	}
	size, status = 1, http.StatusBadGateway
	if _, err := p.ask(t.Context(), srv.Client(), url.Values{}); err == nil {
		t.Error("an error of the provider was taken for a token")
	}
	if p.lacks("openid MAIL") || p.lacks("") || !p.lacks("openid") {
		t.Error("the scopes granted are not read")
	}
	for _, bad := range []string{"", "a.b", "a.!.c", "e30.e30.x"} {
		if _, err := p.accounts(bad); err == nil {
			t.Errorf("%q named somebody", bad)
		}
	}
}
