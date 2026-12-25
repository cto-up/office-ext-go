package officeext

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxBody         = 64 << 10
	maxSettings     = 16 << 10
	maxServiceReply = 256 << 10
	maxClockGap     = 5 * time.Minute
	maxProblem      = 300
	maxProblemField = 40
	maxChoice       = 200
	maxKey          = 200
	maxSetupCode    = 8 << 10
	maxCounts       = 3
	maxCountLabel   = 60
	setupCodePrefix = "office-ext:v1:"
)

// The codes of the contract.
const (
	codeBadSignature = "bad_signature"
	codeUnknown      = "unknown_installation"
	codeNotAllowed   = "office_not_allowed"
	codeKeyRefused   = "key_refused"
	codeInvalid      = "invalid_body"
	codeTooLarge     = "body_too_large"
)

var (
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	secretRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	langRe   = regexp.MustCompile(`^[a-z]{2}$`)
)

// limits are the times given to a handler, within those of Office.
type limits struct {
	// call is for one an administrator waits for: Office waits 20 seconds.
	call time.Duration
	// usage is for a count: Office waits 5 seconds.
	usage time.Duration
	// answer is when an event still at work is answered "try again": Office
	// waits 15 seconds.
	answer time.Duration
	// event ends the work of an event, before attemptLease.
	event time.Duration
	// say is one try at telling how a command went, within cutLimit; sayAgain
	// are the pauses before the next ones.
	say      time.Duration
	sayAgain []time.Duration
}

var defaultLimits = limits{
	call: 18 * time.Second, usage: 4 * time.Second, answer: 12 * time.Second, event: 4 * time.Minute,
	say: 4 * time.Second, sayAgain: []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, time.Minute},
}

// service answers the calls of the contract.
type service struct {
	manifest manifest
	ext      Extension
	store    Store
	// connections is the store of a Connector, nil without one.
	connections ConnectionStore
	offices     offices
	client      *http.Client
	signIns     *signIns
	log         *slog.Logger
	now         func() time.Time
	limits      limits
	// work is the context of what outlives a request; running counts it.
	work    context.Context
	running sync.WaitGroup
}

func newService(work context.Context, cfg Config, ext Extension) (*service, error) {
	m, err := parseManifest(cfg.Manifest)
	if err != nil {
		return nil, err
	}
	if ext == nil {
		return nil, errors.New("the extension is missing")
	}
	if err := m.check(ext); err != nil {
		return nil, err
	}
	allowed, err := parseOffices(cfg.Offices, cfg.Development)
	if err != nil {
		return nil, err
	}
	switch s := cfg.Store.(type) {
	case nil:
		return nil, errors.New("the store is missing")
	case *MemoryStore:
		if !cfg.Development {
			return nil, errors.New("a MemoryStore loses every key when the service stops: use OpenPostgres")
		}
	case *PostgresStore:
		if s.prefix != m.Prefix {
			return nil, fmt.Errorf("the store was opened for %s, and the manifest is %s", s.prefix, m.Prefix)
		}
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	var connections ConnectionStore
	if is[Connector](ext) {
		var ok bool
		if connections, ok = cfg.Store.(ConnectionStore); !ok {
			return nil, errors.New("the store keeps no connections: use OpenPostgres, or give yours the methods of ConnectionStore")
		}
	}
	if m.Service.Keeps && !isStore[KeepingStore](cfg.Store) {
		return nil, errors.New("the store cannot keep a removed installation: use OpenPostgres, or give yours the method of KeepingStore")
	}
	s := &service{
		connections: connections,
		manifest:    m, ext: ext, store: cfg.Store, offices: allowed, log: log, now: time.Now, limits: defaultLimits, work: work,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	if err := s.withProviders(cfg); err != nil {
		return nil, err
	}
	return s, nil
}

// answerError is an error status of the contract.
type answerError struct {
	status  int
	code    string
	message string
}

func (e *answerError) Error() string { return e.code + ": " + e.message }

func refuse(status int, code, message string) error { return &answerError{status, code, message} }

var errUnknown = refuse(http.StatusNotFound, codeUnknown, "this service holds nothing of the installation")

func badSignature(why string) error { return refuse(http.StatusUnauthorized, codeBadSignature, why) }

func invalid(why string) error { return refuse(http.StatusBadRequest, codeInvalid, why) }

// message is a call whose signature is checked.
type message struct {
	installation, delivery string
	version                string
	record                 Record
	body                   []byte
}

// envelope is what every signed body has; an event has no call and no sentAt.
type envelope struct {
	Call         string    `json:"call"`
	Delivery     string    `json:"delivery"`
	SentAt       time.Time `json:"sentAt"`
	Installation string    `json:"installation"`
	Version      string    `json:"version"`
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	began := s.now()
	call := strings.TrimPrefix(r.URL.Path, "/")
	calls := map[string]func(context.Context, message) (any, error){
		"check": s.check, "settings": s.settings, "updated": s.settings, "events": s.event, "test": s.test, "erase": s.erase,
		"removed": s.removed, "usage": s.usage,
		"connect-check": s.connectCheck, "connect": s.connect, "disconnect": s.disconnect,
		"sign-in": s.beginSignIn, "sign-in-state": s.signInState,
	}
	if r.Method == http.MethodGet && call == "healthz" {
		s.write(w, map[string]string{"version": s.manifest.Version}, nil)
		return
	}
	if s.signIns != nil && strings.HasPrefix(r.URL.Path, oauthPaths) {
		s.signIns.ServeHTTP(w, r)
		return
	}
	if p, ok := s.ext.(Publisher); ok && s.manifest.Service.Public != nil && strings.HasPrefix(r.URL.Path, publicPaths) {
		s.servePublic(w, r, p)
		return
	}
	handle, known := calls[call]
	if r.Method != http.MethodPost || !known && call != "setup" {
		s.write(w, nil, refuse(http.StatusNotFound, s.manifest.Prefix+"_no_such_call", "this is the service of an Office extension"))
		return
	}
	var answer any
	err := s.guard(func() (err error) {
		if call == "setup" {
			return s.setup(r)
		}
		m, err := s.read(r, call)
		if err != nil {
			return err
		}
		answer, err = handle(r.Context(), m)
		return err
	})
	status := s.write(w, answer, err)
	level := slog.LevelInfo
	attrs := []any{"call", call, "installation", id(r, "Office-Installation"), "delivery", id(r, "Office-Delivery"), "status", status, "took", s.now().Sub(began)}
	if err != nil {
		level, attrs = slog.LevelWarn, append(attrs, "error", err)
	}
	s.log.Log(r.Context(), level, "call from Office", attrs...)
}

// id is a header that holds a UUID, or empty: nothing else is logged or looked up.
func id(r *http.Request, header string) string {
	v := strings.ToLower(r.Header.Get(header))
	if !uuidRe.MatchString(v) {
		return ""
	}
	return v
}

func readBody(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if len(body) > maxBody {
		return nil, refuse(http.StatusRequestEntityTooLarge, codeTooLarge, fmt.Sprintf("the body is over %d bytes", maxBody))
	}
	if err != nil {
		return nil, invalid("the body did not arrive whole")
	}
	return body, nil
}

// read checks the signature before anything of the body is parsed.
func (s *service) read(r *http.Request, call string) (message, error) {
	m := message{installation: id(r, "Office-Installation"), delivery: id(r, "Office-Delivery")}
	if m.installation == "" {
		return m, errUnknown
	}
	var err error
	if m.record, err = s.store.Load(r.Context(), m.installation); errors.Is(err, ErrUnknownInstallation) {
		return m, errUnknown
	} else if err != nil {
		return m, err
	}
	if m.body, err = readBody(r); err != nil {
		return m, err
	}
	if !signed(m.record.SigningSecret, m.body, r.Header.Get("Office-Signature")) {
		return m, badSignature("the signature is not that of the body")
	}
	env, err := s.envelope(m.body, call, m.installation, m.delivery)
	m.version = env.Version
	return m, err
}

func (s *service) envelope(body []byte, call, installation, delivery string) (envelope, error) {
	var env envelope
	if json.Unmarshal(body, &env) != nil {
		return env, invalid("the body is not the call's JSON")
	}
	if installation == "" || delivery == "" || strings.ToLower(env.Installation) != installation || strings.ToLower(env.Delivery) != delivery {
		return env, badSignature("the installation or the delivery of the body is not that of the headers")
	}
	if call != "events" {
		if env.Call != call {
			return env, badSignature("the body is for another call")
		}
		if s.now().Sub(env.SentAt).Abs() > maxClockGap {
			return env, badSignature("the call was not sent within 5 minutes of this machine's clock")
		}
	}
	if !versionRe.MatchString(env.Version) {
		return env, invalid("the version is not major.minor.patch")
	}
	return env, nil
}

func (s *service) installation(m message) Installation { return s.open(m.record, m.version) }

func (s *service) open(r Record, version string) Installation {
	return Installation{ID: r.ID, Version: version, OfficeURL: r.OfficeURL, Settings: r.Settings, Office: newOffice(s.client, r.OfficeURL, r.Key), signIns: s.signIns}
}

type setupCode struct {
	Installation  string `json:"installation"`
	Version       string `json:"version"`
	Extension     string `json:"extension"`
	OfficeURL     string `json:"officeUrl"`
	Key           string `json:"key"`
	SigningSecret string `json:"signingSecret"`
}

// setup parses the body first: the secret it is signed with is inside. What
// proves the sender is the call back to an Office of the configuration.
func (s *service) setup(r *http.Request) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	var c setupCode
	if json.Unmarshal(body, &c) != nil {
		return invalid("the body is not a setup")
	}
	if !s.offices.allow(c.OfficeURL) {
		return s.notAllowed()
	}
	if !signed(c.SigningSecret, body, r.Header.Get("Office-Signature")) {
		return badSignature("the signature is not that of the body")
	}
	if _, err := s.envelope(body, "setup", id(r, "Office-Installation"), id(r, "Office-Delivery")); err != nil {
		return err
	}
	return s.accept(r.Context(), c)
}

func (s *service) notAllowed() error {
	return refuse(http.StatusForbidden, codeNotAllowed, "this service was not started for this Office: add its address to those it works for")
}

// accept keeps an installation once Office confirms its key.
func (s *service) accept(ctx context.Context, c setupCode) error {
	c.Installation = strings.ToLower(c.Installation)
	if !uuidRe.MatchString(c.Installation) || !versionRe.MatchString(c.Version) || !secretRe.MatchString(c.SigningSecret) || c.Key == "" || len(c.Key) > maxKey {
		return invalid("the setup lacks an installation, a version, a key or a secret")
	}
	if !s.offices.allow(c.OfficeURL) {
		return s.notAllowed()
	}
	if c.Extension != s.manifest.ID {
		return refuse(http.StatusUnprocessableEntity, codeKeyRefused, "the setup is for another extension")
	}
	old, err := s.store.Load(ctx, c.Installation)
	if err != nil && !errors.Is(err, ErrUnknownInstallation) {
		return err
	}
	if err == nil && !s.offices.mayFollow(old.OfficeURL, c.OfficeURL) {
		return refuse(http.StatusForbidden, codeNotAllowed, "this installation belongs to another Office")
	}
	address := strings.ToLower(c.OfficeURL)
	if err := s.confirm(ctx, c, address); err != nil {
		return err
	}
	return s.store.Save(ctx, Record{ID: c.Installation, Version: c.Version, OfficeURL: address, Key: c.Key, SigningSecret: c.SigningSecret})
}

func (s *service) confirm(ctx context.Context, c setupCode, address string) error {
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	var who struct {
		Extension struct {
			Installation string `json:"installation"`
			ID           string `json:"id"`
		} `json:"extension"`
	}
	if err := newOffice(s.client, address, c.Key).Call(ctx, "office_whoami", nil, &who); err != nil {
		return refuse(http.StatusUnprocessableEntity, codeKeyRefused, "Office did not confirm the key: "+err.Error())
	}
	if strings.ToLower(who.Extension.Installation) != c.Installation || who.Extension.ID != s.manifest.ID {
		return refuse(http.StatusUnprocessableEntity, codeKeyRefused, "the key is that of another installation")
	}
	return nil
}

// acceptCode does the setup of a code an administrator pasted. One accepted
// already changes nothing, so it may stay in the configuration.
func (s *service) acceptCode(ctx context.Context, text string) error {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(text), setupCodePrefix)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var c setupCode
	if !ok || len(text) > maxSetupCode || err != nil || json.Unmarshal(raw, &c) != nil {
		return errors.New("the setup code is not whole: copy it again from Office")
	}
	kept, err := s.store.Load(ctx, strings.ToLower(c.Installation))
	if err == nil && kept.Key == c.Key {
		return nil
	}
	if err := s.accept(ctx, c); err != nil {
		return fmt.Errorf("the setup code was refused: %w. Copy a new one from Office, or remove it", err)
	}
	return nil
}

// reply is the answer to check, settings, updated and test.
type reply struct {
	OK      bool                `json:"ok"`
	Problem *Problem            `json:"problem,omitempty"`
	Choices map[string][]Choice `json:"choices,omitempty"`
	ItemID  string              `json:"itemId,omitempty"`
}

// replyTo makes a Problem an answer, and leaves any other error one.
func replyTo(err error, r reply) (reply, error) {
	var p Problem
	var pp *Problem
	switch {
	case err == nil:
		r.OK = true
	case errors.As(err, &p):
		r.Problem = &p
	case errors.As(err, &pp) && pp != nil:
		r.Problem = pp
	default:
		return r, err
	}
	return r, r.valid()
}

// valid refuses what Office would refuse, with a reason the author can read.
func (r reply) valid() error {
	if p := r.Problem; p != nil {
		if p.Message["en"] == "" || utf8.RuneCountInString(p.Field) > maxProblemField {
			return fmt.Errorf("a Problem needs a message in English, and a field of %d characters at most", maxProblemField)
		}
		for lang, text := range p.Message {
			if n := utf8.RuneCountInString(text); !langRe.MatchString(lang) || n == 0 || n > maxProblem {
				return fmt.Errorf("a Problem's message is by language of two letters, 1 to %d characters: %q has %d", maxProblem, lang, n)
			}
		}
	}
	for field, list := range r.Choices {
		for _, c := range list {
			if n := utf8.RuneCountInString(c.Value); n == 0 || n > maxChoice || utf8.RuneCountInString(c.Label) > maxChoice {
				return fmt.Errorf("a choice of %s is not 1 to %d characters", field, maxChoice)
			}
		}
	}
	return nil
}

// sent are the settings of a call, each secret that was not typed again
// replaced by the one kept, and each sign-in by whom it is of.
func (s *service) sent(ctx context.Context, m message) (json.RawMessage, error) {
	var b struct {
		Settings json.RawMessage `json:"settings"`
	}
	var sent, kept map[string]json.RawMessage
	if json.Unmarshal(m.body, &b) != nil || json.Unmarshal(b.Settings, &sent) != nil || sent == nil {
		return nil, invalid("the settings are not an object")
	}
	if len(b.Settings) > maxSettings {
		return nil, refuse(http.StatusRequestEntityTooLarge, codeTooLarge, fmt.Sprintf("the settings are %d bytes; the limit is %d", len(b.Settings), maxSettings))
	}
	_ = json.Unmarshal(m.record.Settings, &kept)
	for key, v := range sent {
		if id := signInRef(v); id != "" {
			took, err := s.take(ctx, m.installation, key, id, kept[key])
			if err != nil {
				return nil, err
			}
			sent[key] = took
			continue
		}
		if !isKeep(v) {
			continue
		}
		if kept[key] == nil {
			return nil, Problem{Field: key, Message: Text{"en": "Type it again: the service does not have it.", "fr": "Saisissez-le à nouveau : le service ne l'a pas."}}
		}
		sent[key] = kept[key]
	}
	return json.Marshal(sent)
}

func isKeep(v json.RawMessage) bool {
	var m map[string]any
	return json.Unmarshal(v, &m) == nil && len(m) == 1 && m["keep"] == true
}

func (s *service) check(ctx context.Context, m message) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	settings, err := s.sent(ctx, m)
	var found CheckResult
	if err == nil {
		found, err = s.ext.Check(ctx, s.installation(m), settings)
	}
	return replyTo(err, reply{Choices: found.Choices})
}

// settings also answers updated: the version is kept with the settings, or
// neither is.
func (s *service) settings(ctx context.Context, m message) (any, error) {
	return s.once(ctx, m, func(ctx context.Context) (reply, error) {
		settings, err := s.sent(ctx, m)
		if err == nil {
			err = s.ext.Configure(ctx, s.installation(m), settings)
		}
		if err == nil {
			err = s.keepSignIns(ctx, m.installation, settings)
		}
		if err == nil {
			if err = s.store.SaveSettings(ctx, m.installation, m.version, settings); errors.Is(err, ErrUnknownInstallation) {
				err = errUnknown
			}
		}
		if err == nil {
			err = s.dropSignIns(ctx, m.installation, m.record.Settings, settings)
		}
		return replyTo(err, reply{})
	})
}

func (s *service) test(ctx context.Context, m message) (any, error) {
	return s.once(ctx, m, func(ctx context.Context) (reply, error) {
		t, ok := s.ext.(Tester)
		if !ok {
			return replyTo(Problem{Message: Text{"en": "This extension has no example to make.", "fr": "Cette extension n'a pas d'exemple à créer."}}, reply{})
		}
		made, err := t.Test(ctx, s.installation(m))
		if err != nil {
			made.CardID = ""
		}
		return replyTo(err, reply{ItemID: made.CardID})
	})
}

func (s *service) erase(ctx context.Context, m message) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	if err := s.forgetAll(ctx, s.installation(m)); err != nil {
		return nil, fmt.Errorf("erase: %w", err)
	}
	if err := s.ext.Erase(ctx, s.installation(m)); err != nil {
		return nil, fmt.Errorf("erase: %w", err)
	}
	return nil, s.store.Erase(ctx, m.installation)
}

func isStore[T any](s Store) bool { _, ok := s.(T); return ok }

var errKeepsNothing = invalid("the manifest of this service has no keeps")

func (s *service) removed(ctx context.Context, m message) (any, error) {
	k, ok := s.ext.(Keeper)
	if !ok || !s.manifest.Service.Keeps {
		return nil, errKeepsNothing
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	in := s.installation(m)
	if err := s.forgetAll(ctx, in); err != nil {
		return nil, fmt.Errorf("removed: %w", err)
	}
	if err := k.Removed(ctx, in); err != nil {
		return nil, fmt.Errorf("removed: %w", err)
	}
	return nil, s.store.(KeepingStore).Stop(ctx, m.installation)
}

func (s *service) usage(ctx context.Context, m message) (any, error) {
	k, ok := s.ext.(Keeper)
	if !ok || !s.manifest.Service.Keeps {
		return nil, errKeepsNothing
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.usage)
	defer cancel()
	counts, err := k.Usage(ctx, s.installation(m))
	if err != nil {
		return nil, fmt.Errorf("usage: %w", err)
	}
	if len(counts) > maxCounts {
		return nil, fmt.Errorf("usage: %d counts; the limit is %d", len(counts), maxCounts)
	}
	for _, c := range counts {
		if c.N < 0 || c.Label["en"] == "" {
			return nil, errors.New("usage: a count is not below 0, and its label has English")
		}
		for lang, text := range c.Label {
			if n := utf8.RuneCountInString(text); !langRe.MatchString(lang) || n == 0 || n > maxCountLabel {
				return nil, fmt.Errorf("usage: a label is by language of two letters, 1 to %d characters: %q has %d", maxCountLabel, lang, n)
			}
		}
	}
	return map[string]any{"lines": append([]Count{}, counts...)}, nil
}

func (s *service) begin(ctx context.Context, m message) (Attempt, error) {
	a, err := s.store.Begin(ctx, m.installation, m.delivery)
	if errors.Is(err, ErrUnknownInstallation) {
		return a, errUnknown
	}
	if err == nil && !a.Done && a.Token == "" {
		return a, s.atWork()
	}
	return a, err
}

// atWork has Office try again: the first try may still fail.
func (s *service) atWork() error {
	return refuse(http.StatusServiceUnavailable, s.manifest.Prefix+"_at_work", "this delivery is still at work")
}

// end finishes an attempt that went well, and releases one that did not.
func (s *service) end(ctx context.Context, a Attempt, err error, answer []byte) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err == nil {
		return s.store.Finish(ctx, a, answer)
	}
	if e := s.store.Release(ctx, a); e != nil {
		s.log.ErrorContext(ctx, "a failed delivery stays taken for 5 minutes", "installation", a.Installation, "delivery", a.Delivery, "error", e)
	}
	return err
}

// once answers a delivery it had as the first time.
func (s *service) once(ctx context.Context, m message, act func(context.Context) (reply, error)) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	a, err := s.begin(ctx, m)
	if err != nil {
		return nil, err
	}
	if a.Done {
		return json.RawMessage(a.Answer), nil
	}
	var answer []byte
	err = s.guard(func() error {
		r, err := act(ctx)
		if err == nil {
			answer, err = json.Marshal(r)
		}
		return err
	})
	return json.RawMessage(answer), s.end(ctx, a, err, answer)
}

// event runs apart from the request: a slow handler goes on after Office has
// stopped waiting, and the next try finds it done.
func (s *service) event(ctx context.Context, m message) (any, error) {
	var b struct {
		Event      string          `json:"event"`
		OccurredAt time.Time       `json:"occurredAt"`
		Tenant     string          `json:"tenant"`
		Data       json.RawMessage `json:"data"`
	}
	e := Event{Delivery: m.delivery}
	if json.Unmarshal(m.body, &b) != nil || json.Unmarshal(b.Data, &e.Data) != nil {
		return nil, invalid("the body is not an event")
	}
	e.Name, e.OccurredAt, e.Tenant, e.Raw = b.Event, b.OccurredAt, b.Tenant, b.Data
	if e.Name == commandRun {
		return nil, s.command(ctx, m, b.Data)
	}
	h, ok := s.ext.(EventHandler)
	if !ok || e.Name == "test" {
		return nil, nil
	}
	a, err := s.begin(ctx, m)
	if err != nil || a.Done {
		return nil, err
	}
	ended := make(chan error, 1)
	s.running.Go(func() {
		ctx, cancel := context.WithTimeout(s.work, s.limits.event)
		defer cancel()
		err := s.guard(func() error { return h.Event(ctx, s.installation(m), e) })
		if err = s.end(ctx, a, err, nil); err != nil {
			s.log.ErrorContext(ctx, "an event failed: Office sends it again", "event", e.Name, "installation", m.installation, "delivery", m.delivery, "error", err)
		}
		ended <- err
	})
	select {
	case err := <-ended:
		return nil, err
	case <-time.After(s.limits.answer):
		return nil, s.atWork()
	}
}

// guard makes a panic an error. The panic's text is left out of it, for it
// may hold a setting; where it happened is logged.
func (s *service) guard(act func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			what := fmt.Sprintf("%T", v)
			if e, ok := v.(runtime.Error); ok {
				what = e.Error()
			}
			s.log.Error("panic", "what", what, "stack", string(debug.Stack()))
			err = errors.New("panic: " + what)
		}
	}()
	return act()
}

// write answers 204 for nil. What failed inside is in the log only.
func (s *service) write(w http.ResponseWriter, answer any, err error) int {
	status := http.StatusOK
	var refused *answerError
	switch {
	case errors.As(err, &refused):
		status, answer = refused.status, map[string]string{"code": refused.code, "message": refused.message}
	case err != nil:
		status, answer = http.StatusInternalServerError, s.failed()
	case answer == nil:
		w.WriteHeader(http.StatusNoContent)
		return http.StatusNoContent
	}
	raw, err := json.Marshal(answer)
	if err != nil || len(raw) > maxServiceReply {
		s.log.Error("the answer is over what Office reads", "bytes", len(raw), "limit", maxServiceReply)
		status = http.StatusInternalServerError
		raw, _ = json.Marshal(s.failed())
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
	return status
}

func (s *service) failed() map[string]string {
	return map[string]string{"code": s.manifest.Prefix + "_failed", "message": "the service failed: its log says why"}
}

// Installations are those the service works for.
type Installations struct{ s *service }

// List is every installation whose settings are kept. Office may have turned
// one off: its calls are then refused.
func (l *Installations) List(ctx context.Context) ([]Installation, error) {
	records, err := l.s.store.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []Installation
	for _, r := range records {
		if r.Settings != nil {
			out = append(out, l.s.open(r, r.Version))
		}
	}
	return out, nil
}
