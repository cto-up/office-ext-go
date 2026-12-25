package officeexttest

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
)

// SignInState is what the service says of its providers, and of a sign-in.
type SignInState struct {
	Providers []string `json:"providers"`
	// Again are the fields somebody has to sign in again for.
	Again  []string `json:"again"`
	SignIn *struct {
		State   string             `json:"state"`
		Account string             `json:"account"`
		Problem *officeext.Problem `json:"problem"`
	} `json:"signIn"`
}

// SignIn is the value of a field of type oauth once somebody signed in at the
// provider, for Check, Configure and Connect. account is the address the form
// has, "" for a field without one. The test fails if it is refused.
func (in *Installation) SignIn(field, provider, account string) map[string]any {
	in.o.t.Helper()
	value, problem := in.TrySignIn(field, provider, account)
	if problem != nil {
		in.o.t.Fatalf("the sign-in was refused: %+v", problem)
	}
	return value
}

// TrySignIn is SignIn with what the service says when it refuses. It does what
// Office's page and the browser do.
func (in *Installation) TrySignIn(field, provider, account string) (map[string]any, *officeext.Problem) {
	in.o.t.Helper()
	t := in.o.t
	more := map[string]any{"field": field, "provider": provider}
	if account != "" {
		more["account"] = account
	}
	var began struct {
		OK      bool               `json:"ok"`
		Problem *officeext.Problem `json:"problem"`
		URL     string             `json:"url"`
		Ticket  string             `json:"ticket"`
		SignIn  string             `json:"signIn"`
	}
	in.read("sign-in", more, &began)
	if !began.OK {
		return nil, began.Problem
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("officeexttest: %v", err)
	}
	browser := &http.Client{Jar: jar, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(r.URL.String(), in.o.srv.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	at := strings.TrimSuffix(began.URL, "/oauth/start")
	body, err := json.Marshal(map[string]string{"ticket": began.Ticket, "office": in.o.srv.URL})
	if err != nil {
		t.Fatalf("officeexttest: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, began.URL, strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("officeexttest: %v", err)
	}
	req.Header.Set("Origin", at)
	req.Header.Set("Content-Type", "application/json")
	res, err := browser.Do(req)
	if err != nil {
		t.Fatalf("the sign-in page did not answer: %v", err)
	}
	raw, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	var to struct{ URL string }
	if json.Unmarshal(raw, &to) != nil || to.URL == "" {
		t.Fatalf("the sign-in page answered %d %s", res.StatusCode, raw)
	}
	back, err := browser.Get(to.URL)
	if err != nil {
		t.Fatalf("the provider did not answer: %v", err)
	}
	_ = back.Body.Close()
	if got := back.Header.Get("Location"); got != in.o.srv.URL+"/extensions/signed-in" {
		t.Fatalf("the window went to %q, answered %d: not back to Office", got, back.StatusCode)
	}
	end := in.SignInState(began.SignIn).SignIn
	if end == nil {
		t.Fatalf("the service does not know the sign-in it began")
	}
	if end.State != "done" {
		return nil, end.Problem
	}
	return map[string]any{"signIn": began.SignIn}, nil
}

// SignInState asks what the service offers, and how signIn ended when it is
// not "".
func (in *Installation) SignInState(signIn string) SignInState {
	in.o.t.Helper()
	return in.signInState(nil, signIn)
}

// SignInState is that of the person's own account.
func (a *Account) SignInState() SignInState {
	a.in.o.t.Helper()
	return a.in.signInState(a, "")
}

func (in *Installation) signInState(a *Account, signIn string) (s SignInState) {
	in.o.t.Helper()
	more := map[string]any{}
	if a != nil {
		more["connection"] = a.ID
	}
	if signIn != "" {
		more["signIn"] = signIn
	}
	in.read("sign-in-state", more, &s)
	return s
}

func (in *Installation) read(call string, more map[string]any, into any) {
	in.o.t.Helper()
	raw := in.expect(http.StatusOK, call, more)
	if err := json.Unmarshal(raw, into); err != nil {
		in.o.t.Fatalf("%s answered %s", call, raw)
	}
}
