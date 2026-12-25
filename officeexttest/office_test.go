package officeexttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/internal/contracttest"
)

const team = "7c0e1f52-0f5c-4c39-9a53-3f2f8a4d1c11"

func write(t *testing.T, service string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	raw := `{"id":"com.acme.mail","prefix":"acme_mail","version":"1.0.0","for":"team","service":` + service + `}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// followTheContract checks each message of the test, both ways.
func followTheContract(t *testing.T, o *Office) {
	c := contracttest.Load(t)
	o.wire = func(call string, header http.Header, body []byte, status int, answer []byte) {
		op := []string{"paths", "/" + call, "post"}
		at := "#/paths/~1" + call + "/post"
		if err := c.Check(at+"/requestBody/content/application~1json/schema", body); err != nil {
			t.Errorf("%s: %v", call, err)
		}
		for i, p := range c.At(append(op, "parameters")...).([]any) {
			name, schema := "", fmt.Sprintf("%s/parameters/%d/schema", at, i)
			if ref, ok := p.(map[string]any)["$ref"].(string); ok {
				key := strings.TrimPrefix(ref, "#/components/parameters/")
				name, schema = c.At("components", "parameters", key, "name").(string), ref+"/schema"
			} else {
				name = p.(map[string]any)["name"].(string)
			}
			value, _ := json.Marshal(header.Get(name))
			if err := c.Check(schema, value); err != nil {
				t.Errorf("%s: %s: %v", call, name, err)
			}
		}
		if status >= 500 {
			return
		}
		response, _ := c.At(append(op, "responses", fmt.Sprint(status))...).(map[string]any)
		schema := fmt.Sprintf("%s/responses/%d/content/application~1json/schema", at, status)
		switch {
		case response == nil:
			t.Errorf("%s answered %d, which the contract does not have", call, status)
			return
		case response["$ref"] != nil:
			schema = "#/components/schemas/Error"
		case response["content"] == nil:
			if len(answer) != 0 {
				t.Errorf("%s answered %d with a body", call, status)
			}
			return
		}
		if err := c.Check(schema, answer); err != nil {
			t.Errorf("%s answered %s: %v", call, answer, err)
		}
	}
}

type basic struct {
	mu       sync.Mutex
	settings []string
	versions []string
	erased   int
}

func (b *basic) Check(_ context.Context, _ officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	var form struct{ Password string }
	_ = json.Unmarshal(settings, &form)
	if form.Password == "wrong" {
		return officeext.CheckResult{}, officeext.Problem{Field: "password", Message: officeext.Text{"en": "Wrong password"}}
	}
	return officeext.CheckResult{Choices: map[string][]officeext.Choice{"folder": {{Value: "INBOX", Label: "Inbox"}}}}, nil
}

func (b *basic) Configure(_ context.Context, in officeext.Installation, settings json.RawMessage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if strings.Contains(string(settings), "refused") {
		return officeext.Problem{Message: officeext.Text{"en": "Refused"}}
	}
	b.settings, b.versions = append(b.settings, string(settings)), append(b.versions, in.Version)
	return nil
}

func (b *basic) Erase(context.Context, officeext.Installation) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.erased++
	return nil
}

func TestAServiceWithExtensionAloneRuns(t *testing.T) {
	ext := &basic{}
	o := New(t, ext, write(t, `{}`))
	followTheContract(t, o)
	in := o.Install(map[string]any{"password": "hunter2", "folder": "INBOX"})
	if a := in.Check(map[string]any{"password": "wrong"}); a.OK || a.Problem.Field != "password" || len(a.Choices) != 0 {
		t.Errorf("a wrong password: %+v", a)
	}
	if a := in.Check(nil); !a.OK || a.Choices["folder"][0].Label != "Inbox" {
		t.Errorf("the choices: %+v", a)
	}
	if a := in.Configure(map[string]any{"password": Keep, "folder": "Sales"}); !a.OK {
		t.Errorf("a kept password: %+v", a.Problem)
	}
	if a := in.Configure(map[string]any{"folder": "refused"}); a.OK || a.Problem.Message["en"] != "Refused" {
		t.Errorf("a refusal: %+v", a)
	}
	in.Configure(map[string]any{"password": Keep})
	want := []string{`{"folder":"INBOX","password":"hunter2"}`, `{"folder":"Sales","password":"hunter2"}`, `{"password":"hunter2"}`}
	if fmt.Sprint(ext.settings) != fmt.Sprint(want) {
		t.Errorf("Configure got %v, want %v", ext.settings, want)
	}
	if a := in.Test(); a.OK || a.Problem.Message["en"] == "" {
		t.Errorf("no example to make: %+v", a)
	}
	if d := in.Event("item.done", nil); d.Status != 204 {
		t.Errorf("an event nobody handles: %d", d.Status)
	}
	if a := o.Draft().Configure(map[string]any{"password": Keep}); a.OK || a.Problem.Field != "password" {
		t.Errorf("a secret kept that was never given: %+v", a)
	}
	in.Erase()
	if ext.erased != 1 {
		t.Errorf("Erase ran %d times", ext.erased)
	}
}

func TestAnInstallationChangesVersionOnceTheServiceAgrees(t *testing.T) {
	ext := &basic{}
	o := New(t, ext, write(t, `{}`))
	followTheContract(t, o)
	in, other := o.InstallVersion("0.9.0", map[string]any{"password": "hunter2"}), o.Install(nil)
	if a := in.Update("1.0.0", map[string]any{"password": Keep, "folder": "refused"}); a.OK || in.Version() != "0.9.0" {
		t.Errorf("a refusal: %+v, on %s", a, in.Version())
	}
	if a := in.Update("1.0.0", map[string]any{"password": Keep, "folder": "Sales"}); !a.OK || in.Version() != "1.0.0" {
		t.Errorf("the update: %+v, on %s", a.Problem, in.Version())
	}
	if a := in.Update("0.9.0", map[string]any{"password": Keep}); !a.OK || in.Version() != "0.9.0" {
		t.Errorf("back to the version before: %+v, on %s", a.Problem, in.Version())
	}
	if other.Version() != "1.0.0" {
		t.Errorf("the other installation is on %s", other.Version())
	}
	// Each call is sent twice, and runs once.
	if got, want := fmt.Sprint(ext.versions), "[0.9.0 1.0.0 1.0.0 0.9.0]"; got != want {
		t.Errorf("Configure ran on %s, want %s", got, want)
	}
	if got := ext.settings[2]; got != `{"folder":"Sales","password":"hunter2"}` {
		t.Errorf("Configure got %s", got)
	}
}

type tester struct{ basic }

func (*tester) Test(ctx context.Context, in officeext.Installation) (officeext.TestResult, error) {
	id, err := in.Office.CreateCard(ctx, officeext.Card{Title: "An example", Board: in.Setting("team")})
	var refused *officeext.OfficeError
	if errors.As(err, &refused) {
		return officeext.TestResult{}, officeext.Problem{Message: officeext.Text{"en": "Office refused: " + refused.Code}}
	}
	return officeext.TestResult{CardID: id}, err
}

func TestTesterAloneMakesOneExample(t *testing.T) {
	o := New(t, &tester{}, write(t, `{}`))
	followTheContract(t, o)
	in := o.Install(map[string]any{"team": team})
	a := in.Test()
	if cards := o.Cards(); !a.OK || len(cards) != 1 || cards[0].ID != a.CardID || cards[0].Board() != team {
		t.Fatalf("%+v made %d cards", a, len(cards))
	}
	o.Refuse("cards")
	if a := in.Test(); a.OK || !strings.Contains(a.Problem.Message["en"], "action_not_allowed") {
		t.Errorf("refused: %+v", a)
	}
	o.Allow("cards")
	in.Off()
	if a := in.Test(); a.OK || !strings.Contains(a.Problem.Message["en"], "extension_not_allowed") {
		t.Errorf("off: %+v", a)
	}
	in.On()
	in.NewKey()
	if a := in.Test(); !a.OK || len(o.Cards()) != 2 {
		t.Errorf("after a new key, the settings are kept: %+v", a.Problem)
	}
}

type follower struct{ basic }

func (*follower) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	if e.Name != "item.done" {
		return nil
	}
	if err := in.Office.UpdateCard(ctx, e.Data.ID, officeext.Card{OwnerID: "ana", Fields: officeext.Fields{"acme_mail_status": "answered"}}); err != nil {
		return err
	}
	if err := in.Office.AttachFile(ctx, e.Data.ID, "small.txt", []byte("small")); err != nil {
		return err
	}
	return in.Office.AttachFile(ctx, e.Data.ID, "large.bin", bytes.Repeat([]byte("x"), maxInlineFile+1))
}

func TestEventHandlerAloneRunsOncePerDelivery(t *testing.T) {
	o := New(t, &follower{}, write(t, `{"events":["item.done"]}`))
	followTheContract(t, o)
	in := o.Install(nil)
	card := in.Card(officeext.Fields{"acme_mail_amount": 1200})

	o.Down()
	d := in.Event("item.done", map[string]any{"id": card.ID, "teamId": team})
	if d.Status != 500 || card.Owner() != "" {
		t.Fatalf("Office is down: %d, and the owner is %q", d.Status, card.Owner())
	}
	o.Up()
	if d.Again() != 204 || d.Again() != 204 {
		t.Fatalf("Office is back: %d", d.Status)
	}
	if card.Owner() != "ana" || card.Field("acme_mail_status") != "answered" || card.Title() != "A card" || card.Field("acme_mail_amount") == nil {
		t.Errorf("owner %q, status %v, title %q", card.Owner(), card.Field("acme_mail_status"), card.Title())
	}
	if f := card.Files(); len(f) != 2 || f[0].Name != "small.txt" || len(f[1].Data) != maxInlineFile+1 {
		t.Errorf("%d files", len(f))
	}
	for _, name := range []string{"test", "something.new"} {
		if d := in.Event(name, nil); d.Status != 204 {
			t.Errorf("%s: %d", name, d.Status)
		}
	}
	in.Erase()
	if d.Again() != 404 {
		t.Errorf("an event after erase: %d", d.Status)
	}
}

type watcher struct {
	basic
	seen chan []officeext.Installation
}

func (w *watcher) Work(ctx context.Context, all *officeext.Installations) error {
	for {
		list, err := all.List(ctx)
		if err != nil {
			return err
		}
		if len(list) > 0 {
			_, err := list[0].Office.CreateCard(ctx, officeext.Card{Title: "At night", Board: team})
			if err == nil {
				w.seen <- list
				<-ctx.Done()
				return ctx.Err()
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestWorkerAloneActsWithoutBeingAsked(t *testing.T) {
	w := &watcher{seen: make(chan []officeext.Installation, 1)}
	o := New(t, w, write(t, `{}`))
	in := o.Install(map[string]any{"folder": "INBOX"})
	list := <-w.seen
	if len(list) != 1 || list[0].ID != in.ID || list[0].Setting("folder") != "INBOX" || len(o.Cards()) != 1 {
		t.Errorf("%d installations, %d cards", len(list), len(o.Cards()))
	}
}

func TestALateOfficeIsWaitedForAndAnotherToolCanBeAnswered(t *testing.T) {
	var got struct{ Title string }
	ext := &reader{into: &got}
	o := New(t, ext, write(t, `{"events":["item.created"]}`))
	in := o.Install(nil)
	o.Answer("office_get_item", func(args json.RawMessage) (any, error) {
		return map[string]string{"title": "Of " + string(args)}, nil
	})
	o.Late(30 * time.Millisecond)
	if d := in.Event("item.created", map[string]any{"id": "7"}); d.Status != 204 || got.Title != `Of {"id":"7"}` {
		t.Errorf("%d %q", d.Status, got.Title)
	}
}

type reader struct {
	basic
	into any
}

func (r *reader) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	return in.Office.Call(ctx, "office_get_item", map[string]string{"id": e.Data.ID}, r.into)
}

func TestWhatIsAtWorkEndsBeforeTheServiceStops(t *testing.T) {
	entered, ended := make(chan struct{}), make(chan struct{})
	ext := &slow{entered: entered, ended: ended}
	t.Run("service", func(t *testing.T) {
		o := New(t, ext, write(t, `{"events":["item.done"]}`))
		d := o.Install(nil).event("item.done", nil)
		go func() {
			req, _ := http.NewRequest(http.MethodPost, o.service+"/events", bytes.NewReader(d.body))
			for k, v := range map[string]string{"Office-Installation": d.in.ID, "Office-Delivery": d.id, "Office-Signature": officeext.Sign(d.in.secret, d.body)} {
				req.Header.Set(k, v)
			}
			if res, err := http.DefaultClient.Do(req); err == nil {
				_ = res.Body.Close()
			}
		}()
		<-entered
	})
	select {
	case <-ended:
	default:
		t.Error("the service stopped before its handler ended")
	}
}

type slow struct {
	basic
	entered, ended chan struct{}
}

func (s *slow) Event(ctx context.Context, _ officeext.Installation, _ officeext.Event) error {
	close(s.entered)
	time.Sleep(50 * time.Millisecond)
	close(s.ended)
	return ctx.Err()
}

func TestAWorkerThatFailsStopsTheService(t *testing.T) {
	err := officeext.Serve(t.Context(), officeext.Config{
		Manifest: []byte(`{"id":"com.acme.mail","prefix":"acme_mail","service":{}}`), Offices: []string{"https://a.example"},
		Store: officeext.NewMemoryStore(), Development: true, Address: "127.0.0.1:0",
	}, broken{&basic{}})
	if err == nil || !strings.Contains(err.Error(), "no mailbox") {
		t.Errorf("Serve said %v", err)
	}
}

type broken struct{ *basic }

func (broken) Work(context.Context, *officeext.Installations) error { return errors.New("no mailbox") }

func TestTheWholeLifeOnPostgres_Integration(t *testing.T) {
	dsn := os.Getenv("OFFICE_EXT_TEST_DSN")
	if dsn == "" {
		t.Skip("OFFICE_EXT_TEST_DSN is not set")
	}
	manifest := []byte(`{"id":"com.acme.mail","prefix":"acme_life","service":{}}`)
	s, err := officeext.OpenPostgres(t.Context(), officeext.PostgresConfig{URL: dsn, Key: strings.Repeat("ab", 32), Manifest: manifest})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	o := New(t, &tester{}, writeAs(t, "acme_life"), WithStore(s))
	in := o.Install(map[string]any{"team": team, "password": "hunter2"})
	if a := in.Test(); !a.OK || len(o.Cards()) != 1 {
		t.Errorf("%+v made %d cards", a, len(o.Cards()))
	}
	if a := in.Update("1.1.0", map[string]any{"team": team, "password": Keep}); !a.OK {
		t.Errorf("the update: %+v", a.Problem)
	}
	if kept, err := s.Load(t.Context(), in.ID); err != nil || kept.Version != "1.1.0" || !strings.Contains(string(kept.Settings), "hunter2") {
		t.Errorf("the store has version %s, %v", kept.Version, err)
	}
	in.Erase()
	for _, table := range []string{"installations", "deliveries"} {
		var left int
		if err := s.Pool().QueryRow(t.Context(), `SELECT count(*) FROM acme_life_`+table).Scan(&left); err != nil || left != 0 {
			t.Errorf("%s: %d rows left, %v", table, left, err)
		}
	}
}

func writeAs(t *testing.T, prefix string) string {
	path := write(t, `{}`)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(raw, []byte("acme_mail"), []byte(prefix), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTheOwnerOfACardAndTheOutagesOfIt(t *testing.T) {
	ext := &answering{}
	o := New(t, ext, write(t, `{"events":["item.done"]}`))
	in := o.Install(nil)
	run := func(do func(ctx context.Context, office *officeext.Office) error) (err error) {
		ext.do = func(ctx context.Context, office *officeext.Office, _ string) error { err = do(ctx, office); return nil }
		in.Event("item.done", nil)
		return err
	}
	create := func(owner string) error {
		return run(func(ctx context.Context, office *officeext.Office) error {
			_, err := office.CreateCard(ctx, officeext.Card{Title: "A", Board: team, OwnerID: owner})
			return err
		})
	}
	for i, c := range [][2]string{{"", Service.Kind}, {officeext.Nobody, ""}, {"ana", "ana"}} {
		if err := create(c[0]); err != nil || o.Cards()[i].Owner() != c[1] {
			t.Errorf("created for %q: %v", c[0], err)
		}
	}
	card := o.Cards()[2]
	update := func(owner string) error {
		return run(func(ctx context.Context, office *officeext.Office) error {
			return office.UpdateCard(ctx, card.ID, officeext.Card{OwnerID: owner, Status: "DONE"})
		})
	}
	if err := update(""); err != nil || card.Owner() != "ana" || card.Status() != "DONE" {
		t.Errorf("no owner given: %q %v", card.Owner(), err)
	}
	if err := update(officeext.Nobody); err != nil || card.Owner() != "" {
		t.Errorf("nobody: %q %v", card.Owner(), err)
	}

	var refused *officeext.OfficeError
	o.LoseAnswer("office_create_item")
	if err := create("ana"); err == nil || errors.As(err, &refused) || len(o.Cards()) != 4 {
		t.Errorf("a lost answer: %v, %d cards", err, len(o.Cards()))
	}
	if err := create("ana"); err != nil || len(o.Cards()) != 5 {
		t.Errorf("the call after it: %v, %d cards", err, len(o.Cards()))
	}
	card.Delete()
	if err := update("ana"); !errors.As(err, &refused) || refused.Code != "not_found" || len(o.Cards()) != 4 {
		t.Errorf("a deleted card: %v", err)
	}
}
