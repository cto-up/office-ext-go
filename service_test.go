package officeext

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testInstallation = "5d1f0c7e-3a42-4b8e-9c55-1e2d3f4a5b6c"
	testDelivery     = "0199b7c2-6f5a-7c3b-9a10-2f4e8d7c6b5a"
	testKey          = "key-that-must-not-leak"
)

var (
	testSecret   = strings.Repeat("6f", 32)
	testManifest = []byte(`{"id":"com.acme.mail","prefix":"acme_mail","for":"team","service":{}}`)
	testNow      = time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC)
)

// bare has the three methods every service has, and counts their calls.
type bare struct{ checked, configured, erased atomic.Int32 }

func (b *bare) Check(context.Context, Installation, json.RawMessage) (CheckResult, error) {
	b.checked.Add(1)
	return CheckResult{}, nil
}
func (b *bare) Configure(context.Context, Installation, json.RawMessage) error {
	b.configured.Add(1)
	return nil
}
func (b *bare) Erase(context.Context, Installation) error { b.erased.Add(1); return nil }

func (b *bare) calls() int32 { return b.checked.Load() + b.configured.Load() + b.erased.Load() }

type listener struct {
	bare
	event func(context.Context, Event) error
	heard atomic.Int32
}

func (l *listener) Event(ctx context.Context, _ Installation, e Event) error {
	l.heard.Add(1)
	if l.event == nil {
		return nil
	}
	return l.event(ctx, e)
}

type rig struct {
	*service
	log *bytes.Buffer
}

func newRig(t *testing.T, ext Extension) rig {
	t.Helper()
	log := &bytes.Buffer{}
	s, err := newService(t.Context(), Config{
		Manifest: testManifest, Offices: []string{"https://*.office.example"}, Store: NewMemoryStore(), Development: true,
		Logger: slog.New(slog.NewJSONHandler(log, nil)),
	}, ext)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return testNow }
	r := Record{ID: testInstallation, Version: "1.0.0", OfficeURL: "https://acme.office.example", Key: testKey, SigningSecret: testSecret}
	if err := s.store.Save(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	return rig{s, log}
}

type sent struct {
	call, body, signature  string
	installation, delivery string
}

func callOf(call string, change ...string) sent {
	body := fmt.Sprintf(`{"call":%q,"delivery":%q,"sentAt":%q,"installation":%q,"version":"1.0.0","settings":{}}`, call, testDelivery, testNow.Format(time.RFC3339), testInstallation)
	if call == "events" {
		body = fmt.Sprintf(`{"delivery":%q,"installation":%q,"version":"1.2.0","event":"item.done","occurredAt":"2020-01-01T00:00:00Z","tenant":"acme","data":{"id":"7","url":"https://x"}}`, testDelivery, testInstallation)
	}
	body = strings.NewReplacer(change...).Replace(body)
	return sent{call: call, body: body, signature: Sign(testSecret, []byte(body)), installation: testInstallation, delivery: testDelivery}
}

func (r rig) send(c sent) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/"+c.call, strings.NewReader(c.body))
	req.Header.Set("Office-Installation", c.installation)
	req.Header.Set("Office-Delivery", c.delivery)
	req.Header.Set("Office-Signature", c.signature)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func expect(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var e struct{ Code string }
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if w.Code != status || e.Code != code {
		t.Errorf("answered %d %s, want %d %s", w.Code, w.Body, status, code)
	}
}

func TestACallThatIsNotOfficesIsRefusedAndNothingRuns(t *testing.T) {
	other := "00000000-0000-4000-8000-000000000000"
	at := func(d time.Duration) []string {
		return []string{testNow.Format(time.RFC3339), testNow.Add(d).Format(time.RFC3339)}
	}
	with := func(c sent, change func(*sent)) sent { change(&c); return c }
	for name, c := range map[string]struct {
		sent   sent
		status int
		code   string
	}{
		"another secret":         {with(callOf("check"), func(c *sent) { c.signature = Sign(strings.Repeat("00", 32), []byte(c.body)) }), 401, "bad_signature"},
		"no signature":           {with(callOf("check"), func(c *sent) { c.signature = "" }), 401, "bad_signature"},
		"a changed body":         {with(callOf("check"), func(c *sent) { c.body += " " }), 401, "bad_signature"},
		"not JSON, not signed":   {with(callOf("check"), func(c *sent) { c.body = "{" }), 401, "bad_signature"},
		"sent too long ago":      {callOf("check", at(-5*time.Minute-time.Second)...), 401, "bad_signature"},
		"sent in the future":     {callOf("check", at(5*time.Minute+time.Second)...), 401, "bad_signature"},
		"no sentAt":              {callOf("check", `"sentAt"`, `"sent"`), 401, "bad_signature"},
		"signed for another":     {with(callOf("check"), func(c *sent) { c.call = "erase" }), 401, "bad_signature"},
		"another delivery":       {with(callOf("settings"), func(c *sent) { c.delivery = other }), 401, "bad_signature"},
		"update, wrong secret":   {with(callOf("updated"), func(c *sent) { c.signature = Sign("x", []byte(c.body)) }), 401, "bad_signature"},
		"update, for settings":   {with(callOf("settings"), func(c *sent) { c.call = "updated" }), 401, "bad_signature"},
		"update, no version":     {callOf("updated", `"1.0.0"`, `""`), 400, "invalid_body"},
		"another installation":   {callOf("check", testInstallation, other), 401, "bad_signature"},
		"event, wrong signature": {with(callOf("events"), func(c *sent) { c.signature = Sign("x", []byte(c.body)) }), 401, "bad_signature"},
		"event, other delivery":  {with(callOf("events"), func(c *sent) { c.delivery = other }), 401, "bad_signature"},
		"event, other header":    {callOf("events", testInstallation, other), 401, "bad_signature"},
		"unknown installation":   {with(callOf("check"), func(c *sent) { c.installation = other }), 404, "unknown_installation"},
		"no installation":        {with(callOf("erase"), func(c *sent) { c.installation = "" }), 404, "unknown_installation"},
		"signed, not JSON":       {with(callOf("check"), func(c *sent) { c.body = "{"; c.signature = Sign(testSecret, []byte("{")) }), 400, "invalid_body"},
		"no version":             {callOf("check", `"1.0.0"`, `""`), 400, "invalid_body"},
		"settings not an object": {callOf("settings", `"settings":{}`, `"settings":[]`), 400, "invalid_body"},
	} {
		t.Run(name, func(t *testing.T) {
			ext := &listener{}
			expect(t, newRig(t, ext).send(c.sent), c.status, c.code)
			if ext.calls()+ext.heard.Load() != 0 {
				t.Error("the extension was called")
			}
		})
	}
}

func TestACallAtFiveMinutesRuns(t *testing.T) {
	for _, gap := range []time.Duration{-maxClockGap, maxClockGap} {
		w := newRig(t, &bare{}).send(callOf("check", testNow.Format(time.RFC3339), testNow.Add(gap).Format(time.RFC3339)))
		if w.Code != http.StatusOK {
			t.Errorf("%s from the clock: %d %s", gap, w.Code, w.Body)
		}
	}
}

func TestABodyIsRefusedOverItsLimit(t *testing.T) {
	r := newRig(t, &bare{})
	padded := func(size int) sent {
		c := callOf("check")
		c.body += strings.Repeat(" ", size-len(c.body))
		c.signature = Sign(testSecret, []byte(c.body))
		return c
	}
	if w := r.send(padded(maxBody)); w.Code != http.StatusOK {
		t.Errorf("at the limit: %d %s", w.Code, w.Body)
	}
	expect(t, r.send(padded(maxBody+1)), 413, "body_too_large")
	expect(t, r.send(padded(1<<20+1)), 413, "body_too_large")
	setup := padded(maxBody + 1)
	setup.call = "setup"
	expect(t, r.send(setup), 413, "body_too_large")
}

func TestSettingsAreRefusedOverTheirLimit(t *testing.T) {
	r := newRig(t, &bare{})
	of := func(size int) sent {
		return callOf("check", `"settings":{}`, `"settings":{"a":"`+strings.Repeat("x", size-len(`{"a":""}`))+`"}`)
	}
	if w := r.send(of(maxSettings)); w.Code != http.StatusOK {
		t.Errorf("at the limit: %d %s", w.Code, w.Body)
	}
	expect(t, r.send(of(maxSettings+1)), 413, "body_too_large")
}

func TestAnEventTwiceAtTheSameMomentRunsOnce(t *testing.T) {
	entered, leave := make(chan struct{}), make(chan struct{})
	ext := &listener{event: func(context.Context, Event) error { close(entered); <-leave; return nil }}
	r := newRig(t, ext)
	first := make(chan int)
	go func() { first <- r.send(callOf("events")).Code }()
	<-entered
	var all sync.WaitGroup
	for range 5 {
		all.Go(func() { expect(t, r.send(callOf("events")), 503, "acme_mail_at_work") })
	}
	all.Wait()
	close(leave)
	if got := <-first; got != 204 {
		t.Errorf("the first answered %d", got)
	}
	if w := r.send(callOf("events")); w.Code != 204 || ext.heard.Load() != 1 {
		t.Errorf("later: %d, and the handler ran %d times", w.Code, ext.heard.Load())
	}
}

func TestAnEventThatFailsRunsAgain(t *testing.T) {
	for name, fail := range map[string]func() error{
		"error": func() error { return errors.New("no") },
		"panic": func() error { panic("secret text of a panic") },
	} {
		t.Run(name, func(t *testing.T) {
			ext := &listener{}
			ext.event = func(context.Context, Event) error {
				if ext.heard.Load() == 1 {
					return fail()
				}
				return nil
			}
			r := newRig(t, ext)
			expect(t, r.send(callOf("events")), 500, "acme_mail_failed")
			if w := r.send(callOf("events")); w.Code != 204 || ext.heard.Load() != 2 {
				t.Errorf("the second try: %d, ran %d times", w.Code, ext.heard.Load())
			}
			if strings.Contains(r.log.String(), "secret text") {
				t.Error("the panic's text is in the log")
			}
		})
	}
}

func TestASlowEventGoesOnAndIsNotRunAgain(t *testing.T) {
	leave := make(chan struct{})
	ext := &listener{event: func(ctx context.Context, _ Event) error { <-leave; return ctx.Err() }}
	r := newRig(t, ext)
	r.limits.answer = time.Millisecond
	expect(t, r.send(callOf("events")), 503, "acme_mail_at_work")
	close(leave)
	r.running.Wait()
	if w := r.send(callOf("events")); w.Code != 204 || ext.heard.Load() != 1 {
		t.Errorf("answered %d, ran %d times", w.Code, ext.heard.Load())
	}
}

func TestAnEventReachesTheHandlerWhole(t *testing.T) {
	var got Event
	r := newRig(t, &listener{event: func(_ context.Context, e Event) error { got = e; return nil }})
	if w := r.send(callOf("events")); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	if got.Name != "item.done" || got.Delivery != testDelivery || got.Tenant != "acme" || got.Data.ID != "7" || got.OccurredAt.Year() != 2020 || len(got.Raw) == 0 {
		t.Errorf("got %+v", got)
	}
}

func TestATestEventAndOneNobodyHandlesAreAcceptedAndDoNothing(t *testing.T) {
	ext := &listener{}
	if w := newRig(t, ext).send(callOf("events", `"item.done"`, `"test"`)); w.Code != 204 || ext.heard.Load() != 0 {
		t.Errorf("test: %d, ran %d times", w.Code, ext.heard.Load())
	}
	if w := newRig(t, &bare{}).send(callOf("events")); w.Code != 204 {
		t.Errorf("no handler: %d", w.Code)
	}
}

type failing struct {
	bare
	err error
}

func (f *failing) Check(context.Context, Installation, json.RawMessage) (CheckResult, error) {
	return CheckResult{Choices: map[string][]Choice{"folder": {{Value: "INBOX"}}}}, f.err
}
func (f *failing) Erase(context.Context, Installation) error { return f.err }

func TestAProblemIsAnAnswerAndAnyOtherErrorIsNot(t *testing.T) {
	p := Problem{Field: "password", Message: Text{"en": "Wrong password"}}
	want := `{"ok":false,"problem":{"field":"password","message":{"en":"Wrong password"}},"choices":{"folder":[{"value":"INBOX"}]}}`
	for _, err := range []error{p, &p, fmt.Errorf("sign in: %w", p)} {
		if w := newRig(t, &failing{err: err}).send(callOf("check")); w.Code != 200 || w.Body.String() != want {
			t.Errorf("%T: %d %s", err, w.Code, w.Body)
		}
	}
	for _, err := range []error{errors.New("inside"), Problem{}, Problem{Message: Text{"en": strings.Repeat("x", 301)}}} {
		w := newRig(t, &failing{err: err}).send(callOf("check"))
		expect(t, w, 500, "acme_mail_failed")
		if strings.Contains(w.Body.String(), "inside") {
			t.Error("the error is in the answer")
		}
	}
	if w := newRig(t, &failing{err: Problem{Message: Text{"en": strings.Repeat("é", 300)}}}).send(callOf("check")); w.Code != 200 {
		t.Errorf("a problem of 300 characters: %d", w.Code)
	}
}

// configurer fails its Configure the way a test asks for.
type configurer struct {
	bare
	fail     func() error
	in       Installation
	settings string
}

func (c *configurer) Configure(_ context.Context, in Installation, settings json.RawMessage) error {
	c.in, c.settings = in, string(settings)
	if c.fail != nil {
		return c.fail()
	}
	return nil
}

func TestAnUpdateKeepsTheVersionWithTheSettingsOrNeither(t *testing.T) {
	const before, after = `{"password":"hunter2"}`, `{"password":"hunter2","smtp":"mail"}`
	for name, c := range map[string]struct {
		fail   func() error
		status int
		code   string
	}{
		"it works":  {nil, 200, ""},
		"a problem": {func() error { return Problem{Field: "smtp", Message: Text{"en": "No answer"}} }, 200, ""},
		"an error":  {func() error { return errors.New("no") }, 500, "acme_mail_failed"},
		"a panic":   {func() error { panic("no") }, 500, "acme_mail_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			ext := &configurer{fail: c.fail}
			r := newRig(t, ext)
			if err := r.store.SaveSettings(t.Context(), testInstallation, "1.0.0", []byte(before)); err != nil {
				t.Fatal(err)
			}
			w := r.send(callOf("updated", `"1.0.0"`, `"1.1.0"`, `"settings":{}`, `"settings":{"password":{"keep":true},"smtp":"mail"}`))
			expect(t, w, c.status, c.code)
			if ext.in.Version != "1.1.0" || string(ext.in.Settings) != before || ext.settings != after {
				t.Errorf("Configure got version %s and %s, over %s", ext.in.Version, ext.settings, ext.in.Settings)
			}
			version, settings := "1.0.0", before
			if name == "it works" {
				version, settings = "1.1.0", after
			}
			kept, err := r.store.Load(t.Context(), testInstallation)
			if err != nil || kept.Version != version || string(kept.Settings) != settings {
				t.Errorf("kept version %s and %s, %v", kept.Version, kept.Settings, err)
			}
			if ok := strings.Contains(w.Body.String(), `"ok":true`); ok != (name == "it works") {
				t.Errorf("answered %s", w.Body)
			}
		})
	}
}

func TestAnEraseThatFailsKeepsTheInstallationForTheNextTry(t *testing.T) {
	ext := &failing{err: errors.New("later")}
	r := newRig(t, ext)
	expect(t, r.send(callOf("erase")), 500, "acme_mail_failed")
	ext.err = nil
	if w := r.send(callOf("erase")); w.Code != 204 {
		t.Errorf("the second try: %d", w.Code)
	}
	expect(t, r.send(callOf("erase")), 404, "unknown_installation")
}

func TestNothingSecretIsLoggedOrPrinted(t *testing.T) {
	ext := &failing{err: errors.New("no")}
	r := newRig(t, ext)
	r.send(callOf("settings", `"settings":{}`, `"settings":{"password":"hunter2"}`))
	r.send(callOf("check"))
	rec, err := r.store.Load(t.Context(), testInstallation)
	if err != nil {
		t.Fatal(err)
	}
	in := r.open(rec, "1.0.0")
	r.service.log.Info("mine", "installation", in, "pointer", &in, "record", rec)
	marshaled, _ := json.Marshal([]any{in, rec})
	all := r.log.String() + string(marshaled) + fmt.Sprintf("%v %+v %#v %s %+v %#v %+v %+v", in, in, in, in, rec, rec, in.Office, *in.Office) + fmt.Sprint(rec.Settings == nil)
	for _, secret := range []string{testKey, testSecret, "hunter2", "104 117 110"} {
		if strings.Contains(all, secret) {
			t.Errorf("%q leaked", secret)
		}
	}
	if !strings.Contains(string(rec.Settings), "hunter2") {
		t.Error("the settings were not kept")
	}
}

func TestAMissingMethodStopsTheServiceAtOnce(t *testing.T) {
	for manifest, want := range map[string]string{
		`"for":"team","service":{"events":["item.done"]}`:                 "the manifest has events, and Event is missing",
		`"for":"team","service":{},"provides":{"commands":[{"key":"a"}]}`: "the manifest has commands, and Commands is missing",
		`"for":"person","service":{}`:                                     "the manifest has accounts, and Connect is missing",
	} {
		err := Serve(t.Context(), Config{
			Manifest: []byte(`{"id":"com.acme.mail","prefix":"acme_mail",` + manifest + `}`), Offices: []string{"https://a.example"}, Store: NewMemoryStore(), Development: true,
		}, &bare{})
		if err == nil || !strings.HasSuffix(err.Error(), want) {
			t.Errorf("Serve said %v, want %s", err, want)
		}
	}
}

func TestProductionRefusesWhatIsForDevelopment(t *testing.T) {
	try := func(cfg Config) string {
		cfg.Manifest = testManifest
		return fmt.Sprint(Serve(t.Context(), cfg, &bare{}))
	}
	if got := try(Config{Offices: []string{"https://a.example"}, Store: NewMemoryStore()}); !strings.Contains(got, "MemoryStore") {
		t.Errorf("a MemoryStore in production: %s", got)
	}
	if got := try(Config{Offices: []string{"http://localhost:7001"}, Store: &custom{}}); !strings.Contains(got, "must be https") {
		t.Errorf("http in production: %s", got)
	}
	if got := try(Config{Offices: []string{"http://localhost:7001"}, Store: NewMemoryStore(), Development: true, Address: "0.0.0.0:0"}); !strings.Contains(got, "this machine only") {
		t.Errorf("development open to the network: %s", got)
	}
}

type custom struct{ Store }

func TestConfigFromEnv(t *testing.T) {
	for _, k := range []string{"OFFICE_URL", "DATABASE_URL", "ENCRYPTION_KEY", "OFFICE_SETUP_CODE", "PORT", "OFFICE_EXT_DEV"} {
		t.Setenv(k, "")
	}
	if _, err := ConfigFromEnv(t.Context(), testManifest); err == nil || !strings.Contains(err.Error(), "DATABASE_URL is missing") {
		t.Errorf("no database: %v", err)
	}
	t.Setenv("OFFICE_EXT_DEV", "true")
	if _, err := ConfigFromEnv(t.Context(), testManifest); err == nil {
		t.Error("OFFICE_EXT_DEV=true was taken")
	}
	t.Setenv("OFFICE_EXT_DEV", "1")
	t.Setenv("OFFICE_URL", "https://a.example, https://*.office.example")
	t.Setenv("PORT", "9000")
	cfg, err := ConfigFromEnv(t.Context(), testManifest)
	if err != nil || len(cfg.Offices) != 2 || cfg.Offices[1] != "https://*.office.example" || cfg.Address != "127.0.0.1:9000" {
		t.Errorf("%+v %v", cfg.Offices, err)
	}
	t.Setenv("DATABASE_URL", "postgres://u:hunter2@h:bad/db")
	t.Setenv("ENCRYPTION_KEY", strings.Repeat("ab", 32))
	if _, err := ConfigFromEnv(t.Context(), testManifest); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a bad address: %v", err)
	}
}

func TestOnlyTheOfficesOfTheConfigurationAreAllowed(t *testing.T) {
	list, err := parseOffices([]string{"https://acme.example.com", "https://*.office.example", "https://*.other.example:8443/"}, false)
	if err != nil {
		t.Fatal(err)
	}
	for address, want := range map[string]bool{
		"https://acme.example.com":                               true,
		"https://ACME.example.com:443":                           true,
		"https://a.office.example":                               true,
		"https://a.other.example:8443":                           true,
		"https://a.other.example":                                false,
		"http://acme.example.com":                                false,
		"https://office.example":                                 false,
		"https://a.b.office.example":                             false,
		"https://eviloffice.example":                             false,
		"https://evil-office.example":                            false,
		"https://a.office.example.evil.test":                     false,
		"https://a.office.example@evil.test":                     false,
		"https://evil.test#.office.example":                      false,
		"https://evil.test/.office.example":                      false,
		"https://evil.test?.office.example":                      false,
		"https://evil.test\\.office.example":                     false,
		"https://evil.test%2f.office.example":                    false,
		"https://.office.example":                                false,
		"https://*.office.example":                               false,
		"https://a.office.example.":                              false,
		"https://a.office.example/":                              false,
		"https://a.office.example\n":                             false,
		"https://a.office.example:444":                           false,
		"":                                                       false,
		"https://" + strings.Repeat("a", 64) + ".office.example": false,
	} {
		if got := list.allow(address); got != want {
			t.Errorf("%q allowed: %v", address, got)
		}
	}
	for _, bad := range []string{"https://*.com", "https://*", "office.example", "https://user@office.example", "https://office.example/path", "ftp://a.example", "http://a.example", "http://localhost"} {
		if _, err := parseOffices([]string{bad}, false); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	if _, err := parseOffices([]string{"http://a.example"}, true); err == nil {
		t.Error("http outside this machine was taken in development")
	}
	if _, err := parseOffices([]string{"http://localhost:7001", "http://acme.office.localhost:7001"}, true); err != nil {
		t.Error(err)
	}
	if _, err := parseOffices(nil, false); err == nil {
		t.Error("no address was taken")
	}
}

func TestAnInstallationStaysWithItsOffice(t *testing.T) {
	list, _ := parseOffices([]string{"https://*.one.example", "https://*.two.example"}, false)
	for _, c := range []struct {
		old, next string
		want      bool
	}{
		{"https://a.one.example", "https://b.one.example", true},
		{"https://a.one.example", "https://b.two.example", false},
		{"https://gone.example", "https://b.two.example", true},
	} {
		if got := list.mayFollow(c.old, c.next); got != c.want {
			t.Errorf("%s to %s: %v", c.old, c.next, got)
		}
	}
}

// whoami is an Office that answers office_whoami, and counts its calls.
func whoami(t *testing.T, installation, extension string) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"extension":{"installation":%q,"id":%q}}}}`, installation, extension)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func setupRig(t *testing.T, office string) rig {
	r := newRig(t, &bare{})
	r.store = NewMemoryStore()
	list, err := parseOffices([]string{office}, true)
	if err != nil {
		t.Fatal(err)
	}
	r.offices = list
	return r
}

func setupOf(office, key string) sent {
	return callOf("setup", `"settings":{}`, fmt.Sprintf(`"extension":"com.acme.mail","officeUrl":%q,"key":%q,"signingSecret":%q`, office, key, testSecret))
}

func TestSetupKeepsAKeyOnlyOnceOfficeConfirmsIt(t *testing.T) {
	good, _ := whoami(t, testInstallation, "com.acme.mail")
	r := setupRig(t, good.URL)
	kept := func() bool { _, err := r.store.Load(t.Context(), testInstallation); return err == nil }

	elsewhere, called := whoami(t, testInstallation, "com.acme.mail")
	expect(t, r.send(setupOf(elsewhere.URL, testKey)), 403, "office_not_allowed")
	if called.Load() != 0 {
		t.Error("an Office that is not allowed was called")
	}
	bad := setupOf(good.URL, testKey)
	bad.signature = Sign(strings.Repeat("00", 32), []byte(bad.body))
	expect(t, r.send(bad), 401, "bad_signature")
	expect(t, r.send(setupOf(good.URL, "dead")), 422, "key_refused")
	other, _ := whoami(t, "00000000-0000-4000-8000-000000000000", "com.acme.mail")
	r.offices, _ = parseOffices([]string{good.URL, other.URL}, true)
	expect(t, r.send(setupOf(other.URL, testKey)), 422, "key_refused")
	wrong, _ := whoami(t, testInstallation, "com.other.mail")
	r.offices, _ = parseOffices([]string{good.URL, wrong.URL}, true)
	expect(t, r.send(setupOf(wrong.URL, testKey)), 422, "key_refused")
	if kept() {
		t.Error("a refused setup was kept")
	}
	if w := r.send(setupOf(good.URL, testKey)); w.Code != 204 || !kept() {
		t.Errorf("a good setup: %d %s", w.Code, w.Body)
	}
	expect(t, r.send(setupOf(wrong.URL, testKey)), 403, "office_not_allowed")
	if strings.Contains(r.log.String(), testKey) || strings.Contains(r.log.String(), testSecret) {
		t.Error("the log holds a key or a secret")
	}
}

func TestSetupFollowsNoRedirect(t *testing.T) {
	good, calls := whoami(t, testInstallation, "com.acme.mail")
	moved := httptest.NewServer(http.RedirectHandler(good.URL+mcpPath, http.StatusTemporaryRedirect))
	defer moved.Close()
	expect(t, setupRig(t, moved.URL).send(setupOf(moved.URL, testKey)), 422, "key_refused")
	if calls.Load() != 0 {
		t.Error("the redirect was followed")
	}
}

func TestASetupCodeTakesTheSamePath(t *testing.T) {
	good, calls := whoami(t, testInstallation, "com.acme.mail")
	code := func(office, key string) string {
		raw, _ := json.Marshal(setupCode{testInstallation, "1.0.0", "com.acme.mail", office, key, testSecret})
		return setupCodePrefix + base64.RawURLEncoding.EncodeToString(raw)
	}
	r := setupRig(t, good.URL)
	for name, bad := range map[string]string{
		"another Office": code("https://evil.example", testKey), "a dead key": code(good.URL, "dead"),
		"cut": code(good.URL, testKey)[:60], "no prefix": strings.TrimPrefix(code(good.URL, testKey), setupCodePrefix),
	} {
		err := r.acceptCode(t.Context(), bad)
		if err == nil || strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), testSecret) {
			t.Errorf("%s: %v", name, err)
		}
	}
	calls.Store(0)
	for range 2 {
		if err := r.acceptCode(t.Context(), code(good.URL, testKey)); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("Office was called %d times, want once", calls.Load())
	}
}

func TestTheClientReadsBothFormsOfAnswerAndOfficesRefusals(t *testing.T) {
	answer := func(kind string, status int, body string) *Office {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return newOffice(srv.Client(), srv.URL, testKey)
	}
	const result = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"{\"id\":\"7\"}"}]}}`
	for name, o := range map[string]*Office{
		"json":   answer("application/json", 200, result),
		"stream": answer("text/event-stream; charset=utf-8", 200, "event: message\ndata: {\"method\":\"notifications/x\"}\n\nevent: message\ndata: "+result+"\n\n"),
	} {
		if id, err := o.CreateCard(t.Context(), Card{Title: "a"}); err != nil || id != "7" {
			t.Errorf("%s: %q %v", name, id, err)
		}
	}
	for name, c := range map[string]struct {
		o    *Office
		code string
	}{
		"tool":     {answer("application/json", 200, `{"result":{"isError":true,"content":[{"text":"rate_limited: try again in 12 seconds"}]}}`), "rate_limited"},
		"key":      {answer("text/plain", 401, "no"), "key_refused"},
		"down":     {answer("text/html", 503, "<html>"), ""},
		"protocol": {answer("application/json", 200, `{"error":{"code":-32602,"message":"no such tool"}}`), ""},
	} {
		var refused *OfficeError
		if err := c.o.UpdateCard(t.Context(), "7", Card{}); !errors.As(err, &refused) || refused.Code != c.code || strings.Contains(err.Error(), testKey) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := answer("text/html", 200, "<html>").Call(t.Context(), "x", nil, nil); err == nil {
		t.Error("a page was taken for an answer")
	}
}

func TestAFileAddressStaysOutOfErrors(t *testing.T) {
	var srv *httptest.Server
	to := func() string { return srv.URL + "/up/one-time-token" }
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			if r.Header.Get("Authorization") != "" {
				t.Error("the key was sent with the file")
			}
			panic(http.ErrAbortHandler)
		}
		_, _ = fmt.Fprintf(w, `{"result":{"structuredContent":{"uploadUrl":%q}}}`, to())
	}))
	defer srv.Close()
	o := newOffice(srv.Client(), srv.URL, testKey)
	big := make([]byte, maxSentFileBytes+1)
	if err := o.AttachFile(t.Context(), "7", "a.pdf", big); err == nil || strings.Contains(err.Error(), "one-time-token") {
		t.Errorf("a lost connection: %v", err)
	}
	to = func() string { return srv.URL + ".evil.test/up" }
	if err := o.AttachFile(t.Context(), "7", "a.pdf", big); err == nil || !strings.Contains(err.Error(), "not Office's own") {
		t.Errorf("another host: %v", err)
	}
	for _, size := range []int{0, MaxFileBytes + 1} {
		if err := o.AttachFile(t.Context(), "7", "a.pdf", make([]byte, size)); err == nil || !strings.Contains(err.Error(), "Nothing was sent") {
			t.Errorf("%d bytes: %v", size, err)
		}
	}
}

func TestHealthSaysTheVersionAndNothingElse(t *testing.T) {
	r := newRig(t, &bare{})
	r.manifest.Version = "1.4.0"
	for method, status := range map[string]int{http.MethodGet: 200, http.MethodPost: 404} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/healthz", nil))
		if w.Code != status || status == 200 && w.Body.String() != `{"version":"1.4.0"}` {
			t.Errorf("%s: %d %s", method, w.Code, w.Body)
		}
	}
}

// onlyStore hides that a store keeps connections.
type onlyStore struct{ Store }

type connecting struct{ bare }

func (*connecting) CheckConnection(context.Context, Installation, json.RawMessage) (CheckResult, error) {
	return CheckResult{}, nil
}
func (*connecting) Connect(context.Context, Installation, Connection) error { return nil }
func (*connecting) Disconnect(context.Context, Installation, string) error  { return nil }

func TestAnAccountNeedsAStoreThatKeepsIt(t *testing.T) {
	err := Serve(t.Context(), Config{
		Manifest: []byte(`{"id":"com.acme.mail","prefix":"acme_mail","for":"person","service":{}}`), Offices: []string{"https://a.example"}, Store: onlyStore{NewMemoryStore()}, Development: true,
	}, &connecting{})
	if err == nil || !strings.Contains(err.Error(), "keeps no connections") {
		t.Errorf("Serve said %v", err)
	}
}

func TestAnAccountNeverTakesASettingOfTheInstallation(t *testing.T) {
	r := newRig(t, &connecting{})
	if err := r.store.SaveSettings(t.Context(), testInstallation, "1.0.0", json.RawMessage(`{"password":"hunter2"}`)); err != nil {
		t.Fatal(err)
	}
	w := r.send(callOf("connect", `"settings":{}`, `"connection":"`+testDelivery+`","settings":{"password":{"keep":true}}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"ok":false`) {
		t.Errorf("answered %d %s", w.Code, w.Body)
	}
}
