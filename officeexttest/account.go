package officeexttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	openPass  = "office_open_pass"
	agentKind = "agent"

	// AgentName is the name of each AI agent that asks for a person.
	AgentName = "Vera"
)

// Account is a person's own account, connected to an extension whose manifest
// has "for": "person".
type Account struct {
	in     *Installation
	ID     string
	person string
	over   bool
	passes map[string]time.Time
}

func (o *Office) personal() bool { return o.manifest.For == "person" }

// CheckConnection is "Test connection", by a person about their own account.
func (in *Installation) CheckConnection(settings map[string]any) Answer {
	in.o.t.Helper()
	return in.answer("connect-check", map[string]any{"settings": orEmpty(settings)})
}

// Connect has a person connect their own account. The test fails if the
// service refuses.
func (in *Installation) Connect(by Writer, settings map[string]any) *Account {
	in.o.t.Helper()
	a, said := in.TryConnect(by, settings)
	if a == nil {
		in.o.t.Fatalf("Connect refused the account: %+v", said.Problem)
	}
	return a
}

// TryConnect is Connect with what the service says; without an account when it
// refuses. It is sent twice.
func (in *Installation) TryConnect(by Writer, settings map[string]any) (*Account, Answer) {
	in.o.t.Helper()
	if !in.o.personal() {
		in.o.t.Fatalf(`officeexttest: extension.json has no "for": "person"`)
	}
	a := &Account{in: in, ID: newID(), person: by.ID, passes: map[string]time.Time{}}
	said := in.answer("connect", map[string]any{"connection": a.ID, "settings": orEmpty(settings)})
	if !said.OK {
		return nil, said
	}
	in.o.set(func() { in.accounts = append(in.accounts, a) })
	return a, said
}

// Disconnect is the person's, or their leaving the organization: each pass is
// dead, and the service is told, twice.
func (a *Account) Disconnect() {
	a.in.o.t.Helper()
	a.in.o.set(func() {
		a.over = true
		for _, r := range a.in.o.runs {
			if r.account == a && r.status == "" {
				r.end(Failed, "")
			}
		}
	})
	a.in.expect(http.StatusNoContent, "disconnect", map[string]any{"connection": a.ID})
}

// Card is a card on the person's private board.
func (a *Account) Card(fields officeext.Fields) *Card {
	c := a.in.Card(fields)
	a.in.o.set(func() { c.account, c.card.Board, c.card.OwnerID = a, officeext.PrivateBoard, a.person })
	return c
}

func (in *Installation) connected() []*Account {
	in.o.mu.Lock()
	defer in.o.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(in.accounts), func(a *Account) bool { return a.over })
}

// accountFor is whose account a run works with, nil for an extension of teams.
func (in *Installation) accountFor(by Writer, c *Card) *Account {
	in.o.t.Helper()
	if !in.o.personal() {
		return nil
	}
	if c != nil {
		in.o.t.Fatal("officeexttest: a command of an extension for each person is on no card")
	}
	all := in.connected()
	i := slices.IndexFunc(all, func(a *Account) bool { return a.person == by.ID })
	if i < 0 {
		in.o.t.Fatalf("officeexttest: %q has not connected an account: Office does not ask for them", by.ID)
	}
	return all[i]
}

func (o *Office) onPass(in *Installation, args json.RawMessage) (any, error) {
	var a struct {
		Connection string `json:"connection"`
	}
	if err := strict(args, &a); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(in.accounts, func(x *Account) bool { return x.ID == a.Connection && !x.over })
	if i < 0 {
		return nil, errors.New("connection_over: no connection of this extension: the person disconnected or left, or the extension is off")
	}
	pass, ends := "offp_"+newSecret(), time.Now().Add(15*time.Minute).UTC()
	in.accounts[i].passes[pass] = ends
	return map[string]any{"pass": pass, "expiresAt": ends}, nil
}

func (o *Office) passOf(key string) caller {
	for _, in := range o.installations {
		for _, a := range in.accounts {
			if ends, ok := a.passes[key]; ok && !a.over && in.state == stateOn && time.Now().Before(ends) {
				return caller{in: in, account: a}
			}
		}
	}
	return caller{}
}

// allows holds a pass opened while the person is away: it deletes nothing.
func (a *Account) allows(name string) error {
	if !slices.Contains(passTools, name) || strings.HasPrefix(name, "office_delete_") || a.in.o.refused["cards"] {
		return fmt.Errorf("pass_not_allowed: %s: the pass of a connection opens cards of the person's private board, and deletes none", name)
	}
	return nil
}
