package officeext

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	// signInLife is what somebody has to sign in, from the ticket to the
	// provider's answer, and signedInKept what they then have to save the form.
	signInLife   = 10 * time.Minute
	signedInKept = time.Hour
	// maxOpenSignIns are those of an installation that no form has saved.
	maxOpenSignIns = 50
	// tokenMargin is what a token has left, at least, when it is given.
	tokenMargin = 2 * time.Minute

	signInWaiting = "waiting"
	signInDone    = "done"
	signInRefused = "refused"
)

// ErrSignInAgain is Token's once the provider took the access back: somebody
// has to sign in again. Office's page of the extension says so.
var ErrSignInAgain = errors.New("the provider took the access back: somebody has to sign in again")

// SignedIn is the value of a field of type oauth in your settings.
type SignedIn struct {
	ID       string `json:"signIn"`
	Provider string `json:"provider"`
	// Account is the address they signed in as, by the provider.
	Account string `json:"account"`
}

// SignedIn is that of a field of type oauth, the zero one when nobody signed
// in.
func (in Installation) SignedIn(key string) SignedIn { return signedInIn(in.Settings, key) }

// SignedIn is that of a field of type oauth, for Installation.Token.
func (c Connection) SignedIn(key string) SignedIn { return signedInIn(c.Settings, key) }

func signedInIn(settings json.RawMessage, key string) SignedIn {
	return signInsOf(settings)[key]
}

// signInsOf are those of settings, by field.
func signInsOf(settings json.RawMessage) map[string]SignedIn {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(settings, &all)
	out := map[string]SignedIn{}
	for key, v := range all {
		var s SignedIn
		if json.Unmarshal(v, &s) == nil && s.ID != "" && s.Provider != "" {
			out[key] = s
		}
	}
	return out
}

// Token is an access token that works now, renewed when it must be. Ask for it
// each time, and keep it nowhere. The error is ErrSignInAgain, or one that may
// pass.
func (in Installation) Token(ctx context.Context, s SignedIn) (string, error) {
	return in.RenewToken(ctx, s, "")
}

// RenewToken is Token once refused, which the provider or its server did not
// take, was thrown away.
func (in Installation) RenewToken(ctx context.Context, s SignedIn, refused string) (string, error) {
	if in.signIns == nil {
		return "", ErrSignInAgain
	}
	return in.signIns.token(ctx, in.ID, s.ID, refused)
}

// ErrUnknownSignIn is a store's answer for a sign-in it does not hold.
var ErrUnknownSignIn = errors.New("unknown sign-in")

// ErrTooManySignIns is a store's answer when an installation has as many as
// asked that no form has saved.
var ErrTooManySignIns = errors.New("too many sign-ins at once")

// SignInStore is a Store that keeps sign-ins too: Config.Providers needs one.
// MemoryStore and PostgresStore are. Erase deletes them as well.
type SignInStore interface {
	// AddSignIn keeps a new one, unless the installation has most that have an
	// Until.
	AddSignIn(ctx context.Context, r SignInRecord, most int) error
	// ChangeSignIn gives the one found to change, which nobody else reads or
	// changes meanwhile, on any instance, and keeps it unless change fails.
	// change does not call the store.
	ChangeSignIn(ctx context.Context, by SignInKey, change func(*SignInRecord) error) error
	DeleteSignIns(ctx context.Context, installation string, ids []string) error
	// DeleteOldSignIns deletes those whose Until is past.
	DeleteOldSignIns(ctx context.Context) error
}

// SignInKey finds a sign-in by its Lookup, or by its installation and ID.
type SignInKey struct{ Lookup, Installation, ID string }

// SignInRecord is a sign-in as it is kept. Secret holds tokens: a Store
// encrypts it.
type SignInRecord struct {
	ID, Installation string
	// Lookup is a hash, or empty.
	Lookup string
	// Until is when it is forgotten, zero once a form has saved it.
	Until  time.Time
	Secret json.RawMessage `json:"-"`
}

// Format keeps the secret out of a print.
func (r SignInRecord) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "sign-in") }

// LogValue keeps the secret, and which one it is, out of a log.
func (r SignInRecord) LogValue() slog.Value { return slog.StringValue("sign-in") }

// signIn is the Secret of a record.
type signIn struct {
	Field    string `json:"field"`
	Provider string `json:"provider"`
	// Asked is the account they must sign in as, Account the one they did.
	Asked   string   `json:"asked,omitempty"`
	Account string   `json:"account,omitempty"`
	State   string   `json:"state"`
	Problem *Problem `json:"problem,omitempty"`
	// Verifier is PKCE's, and Browser the hash of the cookie of the browser
	// that took the ticket.
	Verifier   string    `json:"verifier,omitempty"`
	Browser    string    `json:"browser,omitempty"`
	Refresh    string    `json:"refresh,omitempty"`
	Access     string    `json:"access,omitempty"`
	AccessEnds time.Time `json:"accessEnds,omitzero"`
	// Over is when the provider refused to renew the access.
	Over bool `json:"over,omitempty"`
}

// signIns are the sign-ins of a service, nil without a provider.
type signIns struct {
	service   *service
	store     SignInStore
	providers []Provider
	// public is this service's own address as browsers reach it.
	public string
}

func (s *service) withProviders(cfg Config) error {
	if len(cfg.Providers) == 0 {
		return nil
	}
	if err := checkProviders(cfg.Providers, cfg.Development); err != nil {
		return err
	}
	store, ok := cfg.Store.(SignInStore)
	if !ok {
		return errors.New("the store keeps no sign-ins: use OpenPostgres, or give yours the methods of SignInStore")
	}
	if cfg.PublicURL == "" && !cfg.Development {
		return errors.New("PUBLIC_URL is missing: the https address of this service, where a provider sends the browser back")
	}
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || u.Host == "" || u.Scheme+"://"+u.Host != cfg.PublicURL || u.Scheme != "https" && !(cfg.Development && isLoopback(u)) {
			return errors.New("PUBLIC_URL is not an https address with nothing after the host, such as https://mail.acme.example")
		}
	}
	s.signIns = &signIns{service: s, store: store, providers: cfg.Providers, public: strings.ToLower(cfg.PublicURL)}
	return nil
}

func (i *signIns) provider(key string) (Provider, bool) {
	n := slices.IndexFunc(i.providers, func(p Provider) bool { return p.Key == key })
	if n < 0 {
		return Provider{}, false
	}
	return i.providers[n], true
}

func hashOf(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func newSignInID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// newSecret is of 256 bits, and fits a PKCE verifier (43 to 128 characters).
func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// change reads and writes the Secret of a record.
func (i *signIns) change(ctx context.Context, by SignInKey, act func(*SignInRecord, *signIn) error) error {
	return i.store.ChangeSignIn(ctx, by, func(r *SignInRecord) error {
		var one signIn
		if err := json.Unmarshal(r.Secret, &one); err != nil {
			return errors.New("the sign-in kept is not JSON")
		}
		if !r.Until.IsZero() && !i.service.now().Before(r.Until) {
			return ErrUnknownSignIn
		}
		if err := act(r, &one); err != nil {
			return err
		}
		var err error
		r.Secret, err = json.Marshal(one)
		return err
	})
}

var errOnlyRead = errors.New("only read")

func (i *signIns) read(ctx context.Context, installation, id string) (signIn, bool, error) {
	var out signIn
	var kept bool
	err := i.change(ctx, SignInKey{Installation: installation, ID: id}, func(r *SignInRecord, one *signIn) error {
		out, kept = *one, r.Until.IsZero()
		return errOnlyRead
	})
	if errors.Is(err, errOnlyRead) {
		err = nil
	}
	return out, kept, err
}

// token holds the sign-in while it is renewed: two readers of one mailbox ask
// at once, and a provider that gives a new refresh token each time may take
// the second use of the old one for a theft. The new one is kept before the
// access token is given.
func (i *signIns) token(ctx context.Context, installation, id, refused string) (string, error) {
	var token string
	var failed error
	err := i.change(ctx, SignInKey{Installation: installation, ID: id}, func(_ *SignInRecord, one *signIn) error {
		if one.Over || one.State != signInDone {
			return ErrSignInAgain
		}
		if one.Access != refused && i.service.now().Add(tokenMargin).Before(one.AccessEnds) {
			token = one.Access
			return errOnlyRead
		}
		p, ok := i.provider(one.Provider)
		if !ok {
			return fmt.Errorf("this service has no client id for %s any more", one.Provider)
		}
		t, err := p.ask(ctx, i.service.client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {one.Refresh}})
		if no := (*providerError)(nil); errors.As(err, &no) && no.over() {
			one.Over, one.Refresh, one.Access, failed = true, "", "", ErrSignInAgain
			return nil
		}
		if err != nil {
			return err
		}
		one.took(t, i.service.now())
		token = one.Access
		return nil
	})
	switch {
	case errors.Is(err, errOnlyRead):
		return token, nil
	case errors.Is(err, ErrUnknownSignIn):
		return "", ErrSignInAgain
	case err != nil:
		return "", err
	}
	return token, failed
}

func (s *signIn) took(t tokens, now time.Time) {
	s.Access, s.AccessEnds = t.Access, now.Add(time.Duration(t.Seconds)*time.Second)
	if t.Refresh != "" {
		s.Refresh = t.Refresh
	}
}

type signInBody struct {
	Field      string `json:"field"`
	Provider   string `json:"provider"`
	Account    string `json:"account"`
	Connection string `json:"connection"`
	SignIn     string `json:"signIn"`
}

type signInReply struct {
	OK      bool     `json:"ok"`
	Problem *Problem `json:"problem,omitempty"`
	URL     string   `json:"url,omitempty"`
	Ticket  string   `json:"ticket,omitempty"`
	SignIn  string   `json:"signIn,omitempty"`
}

// begin answers /sign-in.
func (s *service) beginSignIn(ctx context.Context, m message) (any, error) {
	var b signInBody
	if json.Unmarshal(m.body, &b) != nil || b.Field == "" || len(b.Field) > maxProblemField || len(b.Account) > maxAccount {
		return nil, invalid("the body names no field, or an account that is too long")
	}
	no := func(en, fr string) (any, error) {
		return signInReply{Problem: &Problem{Field: b.Field, Message: Text{"en": en, "fr": fr}}}, nil
	}
	i := s.signIns
	if i == nil {
		return no("Nobody can sign in here yet: who runs this service has registered it with no provider.", "Personne ne peut encore se connecter ici : ce service n’est enregistré auprès d’aucun fournisseur.")
	}
	if _, ok := i.provider(b.Provider); !ok {
		return no("This service is not registered with that provider.", "Ce service n’est pas enregistré auprès de ce fournisseur.")
	}
	ticket := newSecret()
	secret, err := json.Marshal(signIn{Field: b.Field, Provider: b.Provider, Asked: b.Account, State: signInWaiting, Verifier: newSecret()})
	if err != nil {
		return nil, err
	}
	r := SignInRecord{ID: newSignInID(), Installation: m.installation, Lookup: hashOf(ticket), Until: s.now().Add(signInLife), Secret: secret}
	err = i.store.AddSignIn(ctx, r, maxOpenSignIns)
	if errors.Is(err, ErrTooManySignIns) {
		return no("Too many sign-ins were begun and not finished. Try again in an hour.", "Trop de connexions ont été commencées sans être terminées. Réessayez dans une heure.")
	}
	if err != nil {
		return nil, err
	}
	return signInReply{OK: true, URL: i.public + startPath, Ticket: ticket, SignIn: r.ID}, nil
}

type signInEnd struct {
	State   string   `json:"state"`
	Account string   `json:"account,omitempty"`
	Problem *Problem `json:"problem,omitempty"`
}

type signInState struct {
	Providers []string   `json:"providers"`
	Again     []string   `json:"again,omitempty"`
	SignIn    *signInEnd `json:"signIn,omitempty"`
}

// signInState answers /sign-in-state.
func (s *service) signInState(ctx context.Context, m message) (any, error) {
	out := signInState{Providers: []string{}}
	var b signInBody
	if json.Unmarshal(m.body, &b) != nil {
		return nil, invalid("the body is not the call's JSON")
	}
	i := s.signIns
	if i == nil {
		return out, nil
	}
	for _, p := range i.providers {
		out.Providers = append(out.Providers, p.Key)
	}
	settings := m.record.Settings
	if b.Connection != "" && s.connections != nil {
		c, err := s.connections.LoadConnection(ctx, m.installation, strings.ToLower(b.Connection))
		if err != nil && !errors.Is(err, ErrUnknownConnection) {
			return nil, err
		}
		settings = c.Settings
	}
	all := signInsOf(settings)
	for _, field := range slices.Sorted(maps.Keys(all)) {
		one, _, err := i.read(ctx, m.installation, all[field].ID)
		if err != nil && !errors.Is(err, ErrUnknownSignIn) {
			return nil, err
		}
		if err != nil || one.Over {
			out.Again = append(out.Again, field)
		}
	}
	if id := strings.ToLower(b.SignIn); uuidRe.MatchString(id) {
		one, _, err := i.read(ctx, m.installation, id)
		if err == nil {
			out.SignIn = &signInEnd{State: one.State, Account: one.Account, Problem: one.Problem}
		} else if !errors.Is(err, ErrUnknownSignIn) {
			return nil, err
		}
	}
	return out, nil
}

// signInRef is the id in {"signIn": "…"}, as Office sends it.
func signInRef(v json.RawMessage) string {
	var m map[string]any
	if json.Unmarshal(v, &m) != nil || len(m) != 1 {
		return ""
	}
	id, _ := m["signIn"].(string)
	if id = strings.ToLower(id); !uuidRe.MatchString(id) {
		return ""
	}
	return id
}

// take has a finished sign-in stand for the value of its field: once, unless
// kept has it already.
func (s *service) take(ctx context.Context, installation, field, id string, kept json.RawMessage) (json.RawMessage, error) {
	again := Problem{Field: field, Message: Text{"en": "Sign in again: that sign-in is over.", "fr": "Reconnectez-vous : cette connexion n’est plus valable."}}
	if s.signIns == nil {
		return nil, again
	}
	one, saved, err := s.signIns.read(ctx, installation, id)
	if errors.Is(err, ErrUnknownSignIn) {
		return nil, again
	}
	if err != nil {
		return nil, err
	}
	var had SignedIn
	_ = json.Unmarshal(kept, &had)
	if one.Problem != nil {
		return nil, *one.Problem
	}
	if one.State != signInDone || one.Field != field || saved && had.ID != id {
		return nil, again
	}
	return json.Marshal(SignedIn{ID: id, Provider: one.Provider, Account: one.Account})
}

// keepSignIns keeps those of settings for good.
func (s *service) keepSignIns(ctx context.Context, installation string, settings json.RawMessage) error {
	for _, one := range signInsOf(settings) {
		if s.signIns == nil {
			return nil
		}
		err := s.signIns.change(ctx, SignInKey{Installation: installation, ID: one.ID}, func(r *SignInRecord, _ *signIn) error {
			r.Until = time.Time{}
			return nil
		})
		// One the provider's end or an old database lost is told as such later.
		if err != nil && !errors.Is(err, ErrUnknownSignIn) {
			return err
		}
	}
	return nil
}

// dropSignIns deletes those of old that settings no longer have.
func (s *service) dropSignIns(ctx context.Context, installation string, old, settings json.RawMessage) error {
	if s.signIns == nil {
		return nil
	}
	now, ids := signInsOf(settings), []string{}
	for _, one := range signInsOf(old) {
		if !slices.ContainsFunc(slices.Collect(maps.Values(now)), func(n SignedIn) bool { return n.ID == one.ID }) {
			ids = append(ids, one.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return s.signIns.store.DeleteSignIns(ctx, installation, ids)
}

// sweep forgets, every few minutes, the tokens of forms nobody saved.
func (i *signIns) sweep(ctx context.Context) {
	tick := time.NewTicker(signInLife)
	defer tick.Stop()
	for {
		if err := i.store.DeleteOldSignIns(ctx); err != nil && ctx.Err() == nil {
			i.service.log.ErrorContext(ctx, "old sign-ins are not deleted", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
