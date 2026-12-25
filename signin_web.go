package officeext

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// What a browser opens of a service: nothing here is signed by Office. The
// ticket stands for the signature, and the cookie for the browser it was given
// to, so that a link sent to somebody else signs nobody in.
const (
	oauthPaths   = "/oauth/"
	startPath    = "/oauth/start"
	callbackPath = "/oauth/callback"
	// signedInPath is Office's own page, which closes the window.
	signedInPath = "/extensions/signed-in"
	cookieName   = "office_sign_in_"

	maxStartBody = 2 << 10
	maxTicket    = 200
	maxState     = 200
	// maxAuthCode is over what providers document: 256 bytes at Google.
	// Microsoft gives no length.
	maxAuthCode = 4 << 10
)

//go:embed signin_page.html
var signInPage string

var signInPolicy = "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; connect-src 'self'; style-src 'unsafe-inline'; script-src 'sha256-" + scriptHash(signInPage) + "'"

func scriptHash(page string) string {
	_, script, _ := strings.Cut(page, "<script>")
	script, _, _ = strings.Cut(script, "</script>")
	h := sha256.Sum256([]byte(script))
	return base64.StdEncoding.EncodeToString(h[:])
}

var (
	errSignInOver   = errors.New("this sign-in is over, was used, or began in another browser")
	errNotFromHere  = errors.New("not asked by this service's own page")
	errOtherOffice  = errors.New("the ticket is of another Office than the page that gave it")
	errNoSuchSignIn = refuse(http.StatusNotFound, "no_such_page", "no such page")
)

// ServeHTTP logs neither the address, which holds the provider's code, nor
// whose sign-in it is.
func (i *signIns) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", signInPolicy)
	var err error
	switch r.Method + " " + r.URL.Path {
	case "GET " + startPath:
		h.Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, signInPage)
		return
	case "POST " + startPath:
		var to string
		if to, err = i.start(w, r); err == nil {
			i.service.write(w, map[string]string{"url": to}, nil)
		} else {
			i.service.write(w, nil, refuse(http.StatusForbidden, "sign_in_over", errSignInOver.Error()))
		}
	case "GET " + callbackPath:
		var office string
		if office, err = i.callback(w, r); office != "" {
			http.Redirect(w, r, office+signedInPath, http.StatusSeeOther)
		} else {
			i.sorry(w)
		}
	default:
		i.service.write(w, nil, errNoSuchSignIn)
		return
	}
	level, attrs := slog.LevelInfo, []any{"page", r.URL.Path}
	if err != nil {
		level, attrs = slog.LevelWarn, append(attrs, "error", err)
	}
	i.service.log.Log(r.Context(), level, "sign-in", attrs...)
}

func (i *signIns) sorry(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Sign in</title><p>%s</p><p lang="fr">%s</p></html>`,
		html.EscapeString("This sign-in is over, or it began in another browser. Nothing was connected. Close this window and begin again from Office."),
		html.EscapeString("Cette connexion n’est plus valable, ou elle a commencé dans un autre navigateur. Rien n’a été connecté. Fermez cette fenêtre et recommencez depuis Office."))
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// start uses the ticket up: this browser gets a cookie, and the address of the
// provider's page.
func (i *signIns) start(w http.ResponseWriter, r *http.Request) (string, error) {
	if r.Header.Get("Origin") != i.public {
		return "", errNotFromHere
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxStartBody+1))
	var b struct{ Ticket, Office string }
	if err != nil || len(raw) > maxStartBody || json.Unmarshal(raw, &b) != nil || b.Ticket == "" || len(b.Ticket) > maxTicket {
		return "", errSignInOver
	}
	key := SignInKey{Lookup: hashOf(b.Ticket)}
	if err := i.isOf(r.Context(), key, b.Office); err != nil {
		return "", err
	}
	state, browser := newSecret(), newSecret()
	var to string
	err = i.change(r.Context(), key, func(rec *SignInRecord, one *signIn) error {
		p, ok := i.provider(one.Provider)
		if !ok || one.Browser != "" || one.State != signInWaiting {
			return errSignInOver
		}
		challenge := sha256.Sum256([]byte(one.Verifier))
		to = p.page(i.public+callbackPath, state, base64.RawURLEncoding.EncodeToString(challenge[:]), one.Asked)
		rec.Lookup, one.Browser = hashOf(state), hashOf(browser)
		return nil
	})
	if errors.Is(err, ErrUnknownSignIn) {
		err = errSignInOver
	}
	if err != nil {
		return "", err
	}
	http.SetCookie(w, i.cookie(state, browser, int(signInLife.Seconds())))
	return to, nil
}

// isOf refuses the ticket of an installation of another Office than the page
// that gave it: somebody else's, sent to have this person sign in for them.
func (i *signIns) isOf(ctx context.Context, by SignInKey, office string) error {
	var installation string
	err := i.change(ctx, by, func(r *SignInRecord, _ *signIn) error {
		installation = r.Installation
		return errOnlyRead
	})
	if errors.Is(err, ErrUnknownSignIn) {
		return errSignInOver
	}
	if !errors.Is(err, errOnlyRead) {
		return err
	}
	of, err := i.service.store.Load(ctx, installation)
	if err != nil {
		return err
	}
	if !strings.EqualFold(of.OfficeURL, office) {
		return errOtherOffice
	}
	return nil
}

func (i *signIns) cookie(state, value string, age int) *http.Cookie {
	return &http.Cookie{
		Name: cookieName + hashOf(state)[:16], Value: value, Path: oauthPaths, MaxAge: age,
		HttpOnly: true, Secure: strings.HasPrefix(i.public, "https://"), SameSite: http.SameSiteLaxMode,
	}
}

// callback answers the Office to go back to, once the state and the browser are
// known to be those that began, however it ended.
func (i *signIns) callback(w http.ResponseWriter, r *http.Request) (string, error) {
	q := r.URL.Query()
	state, code := q.Get("state"), q.Get("code")
	if state == "" || len(state) > maxState {
		return "", errSignInOver
	}
	cookie, err := r.Cookie(i.cookie(state, "", 0).Name)
	if err != nil {
		return "", errSignInOver
	}
	var key SignInKey
	var one signIn
	err = i.change(r.Context(), SignInKey{Lookup: hashOf(state)}, func(rec *SignInRecord, kept *signIn) error {
		if kept.State != signInWaiting || kept.Browser == "" || !same(kept.Browser, hashOf(cookie.Value)) {
			return errSignInOver
		}
		// Used up before the code is: it cannot come twice.
		rec.Lookup = ""
		key, one = SignInKey{Installation: rec.Installation, ID: rec.ID}, *kept
		return nil
	})
	if errors.Is(err, ErrUnknownSignIn) {
		err = errSignInOver
	}
	if err != nil {
		return "", err
	}
	http.SetCookie(w, i.cookie(state, "", -1))
	of, err := i.service.store.Load(r.Context(), key.Installation)
	if err != nil {
		return "", err
	}
	// The browser may close: what the provider gave is kept all the same.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*providerTimeout)
	defer cancel()
	failed := i.exchange(ctx, &one, code, q.Get("error"))
	one.Verifier, one.Browser = "", ""
	err = i.change(ctx, key, func(rec *SignInRecord, kept *signIn) error {
		*kept, rec.Until = one, i.service.now().Add(signedInKept)
		return nil
	})
	return of.OfficeURL, errors.Join(failed, err)
}

// exchange has the provider give tokens for the code, and says in one what
// whoever signs in reads. The error is for the log.
func (i *signIns) exchange(ctx context.Context, one *signIn, code, refused string) error {
	no := func(why error, en, fr string) error {
		one.State, one.Refresh, one.Access = signInRefused, "", ""
		one.Problem = &Problem{Field: one.Field, Message: Text{"en": en, "fr": fr}}
		return why
	}
	p, ok := i.provider(one.Provider)
	if !ok {
		return no(errSignInOver, "This service is not registered with that provider any more.", "Ce service n’est plus enregistré auprès de ce fournisseur.")
	}
	if refused != "" || code == "" || len(code) > maxAuthCode {
		if !oauthCodeRe.MatchString(refused) {
			refused = "unknown"
		}
		why := &providerError{provider: p.Key, code: refused}
		if slices.Contains([]string{"consent_required", "interaction_required", "admin_policy_enforced"}, refused) {
			return no(why, "Your organization does not let you accept this by yourself. Ask its administrator to allow it, then sign in again.",
				"Votre organisation ne vous laisse pas accepter seul. Demandez à son administrateur de l’autoriser, puis reconnectez-vous.")
		}
		return no(why, "The provider did not let you in, or you did not accept. Nothing was connected.", "Le fournisseur a refusé, ou vous n’avez pas accepté. Rien n’a été connecté.")
	}
	t, err := p.ask(ctx, i.service.client, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {i.public + callbackPath}, "code_verifier": {one.Verifier},
	})
	if err != nil {
		return no(err, "The provider did not finish the sign-in. Try again.", "Le fournisseur n’a pas terminé la connexion. Réessayez.")
	}
	if p.lacks(t.Scope) {
		return no(errors.New("a scope was not granted"), "You did not accept all that is needed. Sign in again and leave every box ticked.",
			"Vous n’avez pas tout accepté. Reconnectez-vous et laissez toutes les cases cochées.")
	}
	if t.Refresh == "" {
		return no(errors.New("the provider gave no refresh token"), "The provider gave no lasting access. Sign in again.", "Le fournisseur n’a pas donné d’accès durable. Reconnectez-vous.")
	}
	who, err := p.accounts(t.IDToken)
	if err != nil {
		return no(err, "The provider did not say who signed in. Try again.", "Le fournisseur n’a pas dit qui s’est connecté. Réessayez.")
	}
	one.Account = who[0]
	if one.Asked != "" {
		n := slices.IndexFunc(who, func(a string) bool { return strings.EqualFold(a, one.Asked) })
		if n < 0 {
			return no(errors.New("another account signed in"), "You signed in as "+clip(who[0])+", and the address here is "+clip(one.Asked)+". Sign in as that one, or change the address.",
				"Vous êtes connecté en tant que "+clip(who[0])+", et l’adresse indiquée est "+clip(one.Asked)+". Connectez-vous avec celle-ci, ou changez l’adresse.")
		}
		one.Account = who[n]
	}
	one.took(t, i.service.now())
	one.State, one.Problem = signInDone, nil
	return nil
}

// clip has both addresses fit in a Problem.
func clip(address string) string {
	const most = 80
	if r := []rune(address); len(r) > most {
		return string(r[:most-1]) + "…"
	}
	return address
}

// port has the address of a service in development follow where it listens.
func (i *signIns) port(n int) {
	if i.public == "" {
		i.public = fmt.Sprintf("http://localhost:%d", n)
	}
}

var _ http.Handler = (*signIns)(nil)
