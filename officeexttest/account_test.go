package officeexttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

const mineManifest = `{"id":"com.acme.mine","prefix":"acme_mine","version":"1.0.0","for":"person","service":{},
	"provides":{"commands":[{"key":"acme_mine_list","effect":"read"},{"key":"acme_mine_send","effect":"change"}]}}`

// mailbox is a service of accounts: it keeps who sent what.
type mailbox struct {
	basic
	gone []string
	do   officeext.Command
	here chan officeext.Installation
}

func (m *mailbox) Work(ctx context.Context, all *officeext.Installations) error {
	<-ctx.Done()
	return nil
}

func (m *mailbox) CheckConnection(ctx context.Context, in officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	return m.Check(ctx, in, settings)
}

func (m *mailbox) Connect(_ context.Context, in officeext.Installation, c officeext.Connection) error {
	if c.Setting("password") == "wrong" {
		return officeext.Problem{Field: "password", Message: officeext.Text{"en": "Wrong password"}}
	}
	select {
	case m.here <- in:
	default:
	}
	return nil
}

func (m *mailbox) Disconnect(_ context.Context, _ officeext.Installation, connection string) error {
	m.gone = append(m.gone, connection)
	return nil
}

func (m *mailbox) Commands() map[string]officeext.Command {
	do := func(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
		return m.do(ctx, in, run)
	}
	return map[string]officeext.Command{"acme_mine_list": do, "acme_mine_send": do}
}

func mineRig(t *testing.T) (*mailbox, *Installation, *officeext.MemoryStore, *bytes.Buffer) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(path, []byte(mineManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ext, store, log := &mailbox{here: make(chan officeext.Installation, 1)}, officeext.NewMemoryStore(), &bytes.Buffer{}
	o := New(t, ext, path, WithStore(store), WithLogger(slog.New(slog.NewTextHandler(log, nil))))
	followTheContract(t, o)
	return ext, o.Install(nil), store, log
}

func TestAPersonsAccountWorksForThemUntilTheyDisconnect(t *testing.T) {
	ext, in, store, log := mineRig(t)
	if a := in.CheckConnection(map[string]any{"password": "wrong"}); a.OK || a.Problem.Field != "password" {
		t.Errorf("a wrong password was taken: %+v", a)
	}
	if a, said := in.TryConnect(Person("ben"), map[string]any{"password": "wrong"}); a != nil || said.Problem == nil {
		t.Error("a wrong password was connected")
	}
	ben := in.Connect(Person("ben"), map[string]any{"password": "hunter2"})
	ana := in.Connect(Person("ana"), map[string]any{"password": "swordfish"})

	ext.do = func(_ context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		return strings.Join([]string{run.By.ID, run.AgentName, run.Connection.Setting("password")}, " "), nil
	}
	expectRun(t, in.Run(Person("ben"), nil, "acme_mine_list", nil), Done, "ben  hunter2")
	expectRun(t, in.RunOnPage(Person("ben"), "", "acme_mine_list", nil), Done, "ben  hunter2")
	expectRun(t, in.Run(Agent("ana"), nil, "acme_mine_list", nil), Done, "vera Vera swordfish")

	ben.Disconnect()
	if !slices.Equal(ext.gone, []string{ben.ID, ben.ID}) {
		t.Errorf("the service was told of %v", ext.gone)
	}
	left, err := store.ListConnections(t.Context(), in.ID)
	if err != nil || len(left) != 1 || left[0].ID != ana.ID {
		t.Errorf("%d accounts are left, %v", len(left), err)
	}
	in.Erase()
	if left, _ := store.ListConnections(t.Context(), in.ID); len(left) != 0 || ext.gone[len(ext.gone)-1] != ana.ID {
		t.Error("an account outlived its installation")
	}
	for _, secret := range []string{"hunter2", "swordfish", ben.ID, ana.ID} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("%q is in the log", secret)
		}
	}
}

func TestAPassOfAnAccountOpensThePrivateBoardOnly(t *testing.T) {
	ext, in, _, _ := mineRig(t)
	ben := in.Connect(Person("ben"), nil)
	at := <-ext.here
	ana := in.Connect(Person("ana"), nil)
	pass, _, err := at.OpenPass(t.Context(), ben.ID)
	if err != nil {
		t.Fatal(err)
	}
	id, err := pass.CreateCard(t.Context(), officeext.Card{Title: "Call Lea", Board: officeext.PrivateBoard})
	if err != nil {
		t.Fatal(err)
	}
	card := in.o.Cards()[0]
	if card.ID != id || card.Owner() != "ben" || card.ChangedBy() != Person("ben") {
		t.Errorf("the card is %s's, by %v", card.Owner(), card.ChangedBy())
	}
	get := func(o *officeext.Office, id string) error {
		return o.Call(t.Context(), "office_get_item", map[string]string{"id": id}, nil)
	}
	_, onTeam := pass.CreateCard(t.Context(), officeext.Card{Title: "x", Board: team})
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"their card":      {get(pass, id), ""},
		"a team's card":   {get(pass, in.Card(nil).ID), "not_found"},
		"Ana's":           {get(pass, ana.Card(nil).ID), "not_found"},
		"a team's board":  {onTeam, "pass_not_allowed"},
		"a deletion":      {pass.Call(t.Context(), "office_delete_item", map[string]string{"id": id}, nil), "pass_not_allowed"},
		"the service key": {get(at.Office, id), "extension_not_allowed"},
	} {
		if got := refusedAs(c.err); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	ben.Disconnect()
	if got := refusedAs(get(pass, id)); got != "key_refused" {
		t.Errorf("after the end: %q", got)
	}
	if _, _, err := at.OpenPass(t.Context(), ben.ID); !errors.Is(err, officeext.ErrConnectionOver) {
		t.Errorf("another pass: %v", err)
	}
	in.Off()
	if !slices.Contains(ext.gone, ana.ID) {
		t.Error("turned off, and the service was not told to forget Ana")
	}
}
