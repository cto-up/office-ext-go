package officeexttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

const box = "support@acme.example"

// letters is a service whose field "mailbox" is of type oauth.
type letters struct {
	basic
	mu sync.Mutex
	in officeext.Installation
}

func (l *letters) Configure(_ context.Context, in officeext.Installation, settings json.RawMessage) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	in.Settings = settings
	l.in = in
	return nil
}

func (l *letters) Check(ctx context.Context, in officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	in.Settings = settings
	_, err := in.Token(ctx, in.SignedIn("mailbox"))
	return officeext.CheckResult{}, err
}

func (l *letters) token(t *testing.T) (string, error) {
	l.mu.Lock()
	in := l.in
	l.mu.Unlock()
	return in.Token(t.Context(), in.SignedIn("mailbox"))
}

type signInRig struct {
	*Office
	ext      *letters
	provider *Provider
	log      *lockedBuffer
	store    officeext.Store
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func newSignInRig(t *testing.T, store officeext.Store) signInRig {
	t.Helper()
	r := signInRig{ext: &letters{}, provider: NewProvider(t, "microsoft", box), log: &lockedBuffer{}, store: store}
	manifest := `{"id":"com.acme.letters","prefix":"acme_lett","version":"1.0.0","for":"team","service":{}}`
	r.Office = New(t, r.ext, writeWhole(t, manifest), WithStore(store), WithProviders(r.provider.Config("mail.read")), WithLogger(slog.New(slog.NewJSONHandler(r.log, nil))))
	followTheContract(t, r.Office)
	t.Cleanup(func() {
		for _, secret := range []string{"access-", "refresh-", box, "code=", "state=", clientSecret} {
			if strings.Contains(r.log.String(), secret) {
				t.Errorf("the log has %q", secret)
			}
		}
	})
	return r
}

func writeWhole(t *testing.T, manifest string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(path, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func onBoth(t *testing.T, test func(*testing.T, signInRig)) {
	t.Run("memory", func(t *testing.T) { test(t, newSignInRig(t, officeext.NewMemoryStore())) })
	t.Run("postgres", func(t *testing.T) {
		dsn := os.Getenv("OFFICE_EXT_TEST_DSN")
		if dsn == "" {
			t.Skip("OFFICE_EXT_TEST_DSN is not set")
		}
		store, err := officeext.OpenPostgres(t.Context(), officeext.PostgresConfig{URL: dsn, Key: strings.Repeat("0f", 32), Manifest: []byte(`{"id":"com.acme.letters","prefix":"acme_lett","service":{}}`)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(store.Close)
		if _, err := store.Pool().Exec(t.Context(), `DELETE FROM acme_lett_installations`); err != nil {
			t.Fatal(err)
		}
		test(t, newSignInRig(t, store))
	})
}

func TestASignInIsKeptRenewedAndAskedAgainOnceRevoked_Integration(t *testing.T) {
	onBoth(t, func(t *testing.T, r signInRig) {
		in := r.Draft()
		if s := in.SignInState(""); !slices.Equal(s.Providers, []string{"microsoft"}) || len(s.Again) > 0 {
			t.Fatalf("the state is %+v", s)
		}
		settings := map[string]any{"mailbox": in.SignIn("mailbox", "microsoft", strings.ToUpper(box))}
		if a := in.Check(settings); !a.OK {
			t.Fatalf("the check refused: %+v", a.Problem)
		}
		if a := in.Configure(settings); !a.OK {
			t.Fatalf("the settings were refused: %+v", a.Problem)
		}
		first, err := r.ext.token(t)
		if err != nil || r.provider.AccountOf(first) != box || r.provider.Renewals() != 0 {
			t.Fatalf("token: %v, renewed %d", err, r.provider.Renewals())
		}
		if got := r.ext.in.SignedIn("mailbox"); got.Provider != "microsoft" || got.Account != box {
			t.Errorf("signed in as %+v", got)
		}

		// Two readers, one renewal: the refresh token works once.
		var both sync.WaitGroup
		for range 2 {
			both.Go(func() {
				token, err := r.ext.in.RenewToken(t.Context(), r.ext.in.SignedIn("mailbox"), first)
				if err != nil || token == first || r.provider.AccountOf(token) != box {
					t.Errorf("renewed: %v", err)
				}
			})
		}
		both.Wait()
		if n := r.provider.Renewals(); n != 1 {
			t.Errorf("renewed %d times", n)
		}

		if store, ok := r.store.(*officeext.PostgresStore); ok {
			var plain bool
			if err := store.Pool().QueryRow(t.Context(), `SELECT bool_or(encode(secret, 'escape') LIKE '%refresh%' OR encode(secret, 'escape') LIKE '%acme.example%') FROM acme_lett_sign_ins`).Scan(&plain); err != nil || plain {
				t.Errorf("a token or an address is readable in the table, %v", err)
			}
		}

		// A setting saved without signing in again keeps it.
		if a := in.Configure(map[string]any{"mailbox": Keep, "folder": "INBOX"}); !a.OK {
			t.Fatalf("kept: %+v", a.Problem)
		}
		second, _ := r.ext.token(t)

		r.provider.Down()
		if _, err := r.ext.in.RenewToken(t.Context(), r.ext.in.SignedIn("mailbox"), second); err == nil || errors.Is(err, officeext.ErrSignInAgain) {
			t.Errorf("an outage of the provider is not the end of the access: %v", err)
		}
		r.provider.Up()
		if s := in.SignInState(""); len(s.Again) > 0 {
			t.Errorf("asked again after an outage: %+v", s)
		}

		r.provider.Revoke()
		if _, err := r.ext.in.RenewToken(t.Context(), r.ext.in.SignedIn("mailbox"), second); !errors.Is(err, officeext.ErrSignInAgain) {
			t.Errorf("revoked: %v", err)
		}
		if _, err := r.ext.token(t); !errors.Is(err, officeext.ErrSignInAgain) {
			t.Errorf("revoked, then: %v", err)
		}
		if s := in.SignInState(""); !slices.Equal(s.Again, []string{"mailbox"}) {
			t.Errorf("the state is %+v", s)
		}
		if a := in.Configure(map[string]any{"mailbox": in.SignIn("mailbox", "microsoft", box)}); !a.OK {
			t.Fatalf("signed in again: %+v", a.Problem)
		}
		if _, err := r.ext.token(t); err != nil {
			t.Errorf("signed in again: %v", err)
		}
		if s := in.SignInState(""); len(s.Again) > 0 {
			t.Errorf("still asked: %+v", s)
		}
		in.Erase()
		if store, ok := r.store.(*officeext.PostgresStore); ok {
			var left int
			if err := store.Pool().QueryRow(t.Context(), `SELECT count(*) FROM acme_lett_sign_ins`).Scan(&left); err != nil || left != 0 {
				t.Errorf("%d sign-ins left, %v", left, err)
			}
		}
	})
}

func TestWhatTheProviderRefusesIsSaidAndConnectsNothing(t *testing.T) {
	r := newSignInRig(t, officeext.NewMemoryStore())
	in := r.Draft()
	refused := func(change, back func(), words ...string) {
		t.Helper()
		change()
		value, p := in.TrySignIn("mailbox", "microsoft", box)
		back()
		if value != nil || p == nil || p.Field != "mailbox" || p.Message["fr"] == "" {
			t.Fatalf("answered %v, %+v", value, p)
		}
		for _, w := range words {
			if !strings.Contains(p.Message["en"], w) {
				t.Errorf("%q does not say %q", p.Message["en"], w)
			}
		}
	}
	refused(func() { r.provider.SignsInAs("ben@acme.example") }, func() { r.provider.SignsInAs(box) }, "ben@acme.example", box)
	refused(func() { r.provider.Refuse("access_denied") }, func() { r.provider.Refuse("") }, "did not accept")
	refused(func() { r.provider.Refuse("admin_policy_enforced") }, func() { r.provider.Refuse("") }, "administrator")
	refused(func() { r.provider.Grant("openid email") }, func() { r.provider.Grant("") }, "every box")
	refused(r.provider.Down, r.provider.Up, "Try again")
	if _, p := in.TrySignIn("mailbox", "google", box); p == nil {
		t.Error("a provider without a client id was taken")
	}
}

func TestASignInIsForItsInstallationItsFieldAndOnce(t *testing.T) {
	r := newSignInRig(t, officeext.NewMemoryStore())
	in, other := r.Draft(), r.Draft()
	value := in.SignIn("mailbox", "microsoft", box)
	for name, a := range map[string]Answer{
		"another installation": other.Check(map[string]any{"mailbox": value}),
		"another field":        in.Check(map[string]any{"archive": value}),
		"one that never was":   in.Check(map[string]any{"mailbox": map[string]any{"signIn": newID()}}),
	} {
		if a.OK || a.Problem == nil {
			t.Errorf("%s was taken", name)
		}
	}
	if a := in.Configure(map[string]any{"mailbox": value}); !a.OK {
		t.Fatalf("refused: %+v", a.Problem)
	}
	if a := in.Configure(map[string]any{"mailbox": value}); !a.OK {
		t.Errorf("the same settings sent again were refused: %+v", a.Problem)
	}
	if a := in.Configure(map[string]any{}); !a.OK {
		t.Fatalf("refused: %+v", a.Problem)
	}
	if a := in.Configure(map[string]any{"mailbox": value}); a.OK {
		t.Error("one that was given up was taken again")
	}
}

// window plays a browser that does only what it is told.
type window struct {
	t      *testing.T
	client *http.Client
}

func newWindow(t *testing.T) window {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return window{t, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (w window) start(at, ticket, office, origin string) (int, string) {
	w.t.Helper()
	body, _ := json.Marshal(map[string]string{"ticket": ticket, "office": office})
	req, err := http.NewRequest(http.MethodPost, at, bytes.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Origin", origin)
	res, err := w.client.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var to struct{ URL string }
	_ = json.NewDecoder(res.Body).Decode(&to)
	return res.StatusCode, to.URL
}

func (w window) open(at string) (int, string) {
	w.t.Helper()
	res, err := w.client.Get(at)
	if err != nil {
		w.t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("Location")
}

type begun struct{ URL, Ticket, SignIn string }

func (in *Installation) begin() (b begun) {
	in.read("sign-in", map[string]any{"field": "mailbox", "provider": "microsoft", "account": box}, &b)
	return b
}

func TestALinkSentToSomebodyElseSignsNobodyIn(t *testing.T) {
	r := newSignInRig(t, officeext.NewMemoryStore())
	in := r.Draft()
	mine, theirs := newWindow(t), newWindow(t)
	b := in.begin()
	self := strings.TrimSuffix(b.URL, "/oauth/start")

	if u, err := url.Parse(b.URL); err != nil || u.RawQuery != "" || u.Fragment != "" {
		t.Errorf("the address holds something: %s", b.URL)
	}
	for name, c := range map[string][3]string{
		"given by a page of another Office": {b.Ticket, "https://evil.example", self},
		"posted by another site":            {b.Ticket, r.URL(), "https://evil.example"},
		"another ticket":                    {b.Ticket + "x", r.URL(), self},
		"a ticket over the limit":           {strings.Repeat("a", 201), r.URL(), self},
	} {
		if status, to := mine.start(b.URL, c[0], c[1], c[2]); status != http.StatusForbidden || to != "" {
			t.Errorf("%s: %d", name, status)
		}
	}
	status, page := mine.start(b.URL, b.Ticket, r.URL(), self)
	if status != http.StatusOK {
		t.Fatalf("the ticket was refused: %d", status)
	}
	if status, _ := mine.start(b.URL, b.Ticket, r.URL(), self); status != http.StatusForbidden {
		t.Errorf("a ticket worked twice: %d", status)
	}
	if u, _ := url.Parse(page); u.Query().Get("redirect_uri") != self+"/oauth/callback" || u.Query().Get("login_hint") != box {
		t.Errorf("the provider's page is %s", page)
	}

	// The provider's page, or its answer, opened in another browser.
	_, back := theirs.open(page)
	if status, to := theirs.open(back); status != http.StatusForbidden || to != "" {
		t.Errorf("another browser: %d to %q", status, to)
	}
	if s := in.SignInState(b.SignIn); s.SignIn == nil || s.SignIn.State != "waiting" {
		t.Errorf("another browser changed it: %+v", s.SignIn)
	}
	for _, bad := range []string{self + "/oauth/callback", self + "/oauth/callback?code=x&state=y", self + "/oauth/callback?state=" + strings.Repeat("s", 201), strings.Replace(back, "state=", "state=x", 1)} {
		if status, to := mine.open(bad); status != http.StatusForbidden || to != "" {
			t.Errorf("%s: %d to %q", bad, status, to)
		}
	}
	if status, to := mine.open(back); status != http.StatusSeeOther || to != r.URL()+"/extensions/signed-in" {
		t.Errorf("back: %d to %q", status, to)
	}
	if status, _ := mine.open(back); status != http.StatusForbidden {
		t.Errorf("the answer worked twice: %d", status)
	}
	if s := in.SignInState(b.SignIn); s.SignIn == nil || s.SignIn.State != "done" {
		t.Errorf("it ended %+v", s.SignIn)
	}
}

func TestTheWindowsPageRunsItsOwnScriptOnly(t *testing.T) {
	r := newSignInRig(t, officeext.NewMemoryStore())
	res, err := http.Get(r.Draft().begin().URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(res.Body)
	policy := res.Header.Get("Content-Security-Policy")
	if res.StatusCode != http.StatusOK || !bytes.Contains(raw, []byte("office-ext:sign-in")) || !strings.Contains(policy, "script-src 'sha256-") || !strings.Contains(policy, "frame-ancestors 'none'") {
		t.Errorf("%d, policy %q", res.StatusCode, policy)
	}
	if res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers: %v", res.Header)
	}
}

func TestAtMostFiftySignInsWaitForAnInstallation(t *testing.T) {
	r := newSignInRig(t, officeext.NewMemoryStore())
	in := r.Draft()
	for n := range 50 {
		if in.begin().Ticket == "" {
			t.Fatalf("number %d was refused", n+1)
		}
	}
	if in.begin().Ticket != "" {
		t.Error("the 51st was taken")
	}
	if r.Draft().begin().Ticket == "" {
		t.Error("another installation waits too")
	}
}

func TestAPersonSignsInForTheirOwnAccount(t *testing.T) {
	p := NewProvider(t, "google", "ben@acme.example")
	m := &mailbox{}
	o := New(t, m, writeWhole(t, mineManifest), WithProviders(p.Config("mail")))
	in := o.Install(nil)
	ben := in.Connect(Person("ben"), map[string]any{"account": in.SignIn("account", "google", "")})
	if s := ben.SignInState(); len(s.Again) > 0 || !slices.Equal(s.Providers, []string{"google"}) {
		t.Errorf("the state is %+v", s)
	}
	ben.Disconnect()
	if _, a := in.TryConnect(Person("ben"), map[string]any{"account": Keep}); a.OK {
		t.Error("something of the account was left")
	}
}
