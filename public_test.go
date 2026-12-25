package officeext

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type publisher struct{ bare }

func (*publisher) ServePublic(w http.ResponseWriter, r *http.Request, in Installation) {
	if r.URL.Path == "/panics" {
		panic("a visitor's token")
	}
	_, _ = io.WriteString(w, in.ID+" "+r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
}

func TestAPublicPageIsOfAnInstallationThatIsThere(t *testing.T) {
	r := newRig(t, &publisher{})
	open := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	at := "/public/" + testInstallation
	if w := open(at + "/token"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "GET") {
		t.Errorf("a manifest without public pages opened one: %d %s", w.Code, w.Body)
	}
	r.manifest.Service.Public = &struct {
		Name string `json:"name"`
	}{"mails"}

	w := open(at + "/token/part%201?a=b")
	if want := testInstallation + " GET /token/part 1?a=b"; w.Code != http.StatusOK || w.Body.String() != want {
		t.Errorf("answered %d %s, want %s", w.Code, w.Body, want)
	}
	if got := w.Header().Get("Content-Security-Policy"); !strings.HasPrefix(got, "sandbox ") || strings.Contains(got, "same-origin") {
		t.Errorf("the page has an origin: %q", got)
	}
	for _, path := range []string{at, at + "/", "/public/", "/public/x/token", "/public/00000000-0000-4000-8000-000000000000/token"} {
		if w := open(path); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "This page is over") {
			t.Errorf("%s: answered %d %s", path, w.Code, w.Body)
		}
	}
	if w := open(at + "/panics"); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "token") {
		t.Errorf("a panic answered %d %s", w.Code, w.Body)
	}
	if err := r.store.(KeepingStore).Stop(t.Context(), testInstallation); err != nil {
		t.Fatal(err)
	}
	if w := open(at + "/token"); w.Code != http.StatusNotFound {
		t.Errorf("a removed installation answered %d", w.Code)
	}
	if strings.Contains(r.log.String(), "token") {
		t.Errorf("a link is in the log: %s", r.log)
	}
}

func TestAManifestWithPublicPagesNeedsThemServed(t *testing.T) {
	m, err := parseManifest([]byte(`{"id":"com.acme.mail","prefix":"acme_mail","service":{"public":{"name":"mails"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.check(&bare{}); err == nil || !strings.Contains(err.Error(), "ServePublic is missing") {
		t.Errorf("got %v", err)
	}
	if err := m.check(&publisher{}); err != nil {
		t.Error(err)
	}
}
