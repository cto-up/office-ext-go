package officeexttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
)

const askManifest = `{"id":"com.acme.mail","prefix":"acme_mail","version":"1.0.0","for":"team","service":{},"apps":["acme_mail_thread"],
	"provides":{"fields":[{"key":"acme_mail_amount"},{"key":"acme_mail_status","writer":"extension"}],
	"commands":[{"key":"acme_mail_ask","effect":"change"},{"key":"acme_mail_look","effect":"read"},
		{"key":"acme_mail_answer","effect":"change","for":["people","guests"],"who":true}]}}`

// commander runs do for either command.
type commander struct {
	basic
	do officeext.Command
}

func (c *commander) Commands() map[string]officeext.Command {
	do := func(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
		return c.do(ctx, in, run)
	}
	return map[string]officeext.Command{"acme_mail_ask": do, "acme_mail_look": do, "acme_mail_answer": do}
}

func commandRig(t *testing.T) (*commander, *Office, *Installation, *Card) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(path, []byte(askManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := &commander{}
	o := New(t, ext, path)
	followTheContract(t, o)
	in := o.Install(nil)
	return ext, o, in, in.Card(officeext.Fields{"acme_mail_amount": 900})
}

func expectRun(t *testing.T, r *Run, status, sentence string) {
	t.Helper()
	if r.Status() != status || r.Sentence() != sentence {
		t.Errorf("the run is %q %q, want %q %q", r.Status(), r.Sentence(), status, sentence)
	}
}

func TestACommandActsAsWhoAskedAndSaysHowItWent(t *testing.T) {
	ext, _, in, card := commandRig(t)
	times := 0
	ext.do = func(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
		times++
		var filled struct{ Why string }
		if err := json.Unmarshal(run.Input, &filled); err != nil {
			return "", err
		}
		held := officeext.Fields{"acme_mail_amount": 900}
		err := run.AsPerson.UpdateCardIf(ctx, run.CardID, held, officeext.Card{Title: filled.Why, Fields: officeext.Fields{"acme_mail_status": "asked"}})
		return "Asked for " + run.By.ID + ".", err
	}
	r := in.Run(Person("ana"), card, "acme_mail_ask", map[string]any{"why": "Late"})
	expectRun(t, r, Done, "Asked for ana.")
	if times != 1 || card.Title() != "Late" || card.Field("acme_mail_status") != "asked" || card.ChangedBy() != Person("ana") {
		t.Errorf("ran %d times, title %q, status %v, by %v", times, card.Title(), card.Field("acme_mail_status"), card.ChangedBy())
	}
	if d := r.Tell(); d.Status != 204 || times != 1 {
		t.Errorf("told after its end: %d, ran %d times", d.Status, times)
	}

	if _, err := card.Write(Person("ana"), officeext.Fields{"acme_mail_amount": 2000}); err != nil {
		t.Fatal(err)
	}
	r = in.Run(Person("ana"), card, "acme_mail_ask", map[string]any{"why": "Again"})
	expectRun(t, r, Failed, "The card changed in the meantime. Look at it, then ask again.")
	if card.Title() != "Late" {
		t.Error("the card was changed on an amount it no longer has")
	}
}

func TestACommandOnNoCardAnswersInTheLanguageOfWhoAsked(t *testing.T) {
	ext, o, in, _ := commandRig(t)
	ext.do = func(_ context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		return officeext.Text{"en": "Read.", "fr": "Lu."}.In(run.Locale) + run.CardID, run.SetData(map[string]int{"n": 2})
	}
	o.Speaks("lea", "fr")
	for person, want := range map[string]string{"ana": "Read.", "lea": "Lu."} {
		r := in.Run(Person(person), nil, "acme_mail_look", nil)
		expectRun(t, r, Done, want)
		if string(r.Data()) != `{"n":2}` {
			t.Errorf("data is %s", r.Data())
		}
	}
}

func TestWhatAPassOpens(t *testing.T) {
	ext, o, in, card := commandRig(t)
	elsewhere := o.Install(nil).Card(nil)
	try := func(key string, call func(ctx context.Context, own, pass *officeext.Office) error) string {
		var err error
		ext.do = func(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
			err = call(ctx, in.Office, run.AsPerson)
			return "Tried.", nil
		}
		expectRun(t, in.Run(Person("ana"), card, key, nil), Done, "Tried.")
		return refusedAs(err)
	}
	get := func(id string) func(context.Context, *officeext.Office, *officeext.Office) error {
		return func(ctx context.Context, _, pass *officeext.Office) error {
			return pass.Call(ctx, "office_get_item", map[string]string{"id": id}, nil)
		}
	}
	rename := func(ctx context.Context, _, pass *officeext.Office) error {
		return pass.UpdateCard(ctx, card.ID, officeext.Card{Title: "New"})
	}
	create := func(board string) func(context.Context, *officeext.Office, *officeext.Office) error {
		return func(ctx context.Context, _, pass *officeext.Office) error {
			_, err := pass.CreateCard(ctx, officeext.Card{Title: "Made", Board: board})
			return err
		}
	}
	for name, c := range map[string]struct {
		key  string
		call func(context.Context, *officeext.Office, *officeext.Office) error
		want string
	}{
		"its card":            {"acme_mail_look", get(card.ID), ""},
		"another team's card": {"acme_mail_look", get(elsewhere.ID), "not_team_member"},
		"a change, to look":   {"acme_mail_look", rename, "pass_not_allowed"},
		"a change":            {"acme_mail_ask", rename, ""},
		"a card":              {"acme_mail_ask", create(team), ""},
		"a private card":      {"acme_mail_ask", create("private"), "pass_not_allowed"},
		"what is no card": {"acme_mail_ask", func(ctx context.Context, _, pass *officeext.Office) error {
			return pass.Call(ctx, "office_whoami", nil, nil)
		}, "pass_not_allowed"},
		"a large file": {"acme_mail_ask", func(ctx context.Context, _, pass *officeext.Office) error {
			return pass.AttachFile(ctx, card.ID, "a", make([]byte, maxInlineFile+1))
		}, "pass_not_allowed"},
		"a large file, its own": {"acme_mail_ask", func(ctx context.Context, own, _ *officeext.Office) error {
			return own.AttachFile(ctx, card.ID, "a", make([]byte, maxInlineFile+1))
		}, ""},
	} {
		if got := try(c.key, c.call); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	cards := o.Cards()
	if made := cards[len(cards)-1]; made.Title() != "Made" || made.Owner() != "ana" {
		t.Errorf("made %q of %q", made.Title(), made.Owner())
	}
	o.Refuse("cards")
	if got := try("acme_mail_look", get(card.ID)); got != "pass_not_allowed" {
		t.Errorf("without a level: %q", got)
	}
}

func TestARunEndsWithItsTimeOrItsExtension(t *testing.T) {
	ext, o, in, card := commandRig(t)
	var late error
	stopped := make(chan struct{}, 1)
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		<-ctx.Done()
		late = run.AsPerson.UpdateCard(context.WithoutCancel(ctx), card.ID, officeext.Card{Title: "Late"})
		stopped <- struct{}{}
		return "", late
	}
	o.RunsLast(50 * time.Millisecond)
	expectRun(t, in.Run(Person("ana"), card, "acme_mail_ask", nil), NoAnswer, "")
	<-stopped
	if refusedAs(late) != "key_refused" || card.Title() != "A card" {
		t.Errorf("after its time: %v, %q", late, card.Title())
	}

	o.RunsLast(time.Minute)
	entered, leave := make(chan struct{}), make(chan struct{})
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		close(entered)
		<-leave
		late = run.AsPerson.UpdateCard(ctx, card.ID, officeext.Card{Title: "Off"})
		stopped <- struct{}{}
		return "Sent.", errors.Join(late)
	}
	r := in.Start(Person("ana"), card, "acme_mail_ask", nil)
	<-entered
	in.Off()
	close(leave)
	r.Wait()
	<-stopped
	expectRun(t, r, Failed, "")
	if !strings.Contains(late.Error(), "no longer works") || card.Title() != "A card" {
		t.Errorf("once off: %v, %q", late, card.Title())
	}
}

func refusedAs(err error) string {
	var e *officeext.OfficeError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestACommandFromAPageHasItsTeamAndMoreData(t *testing.T) {
	ext, _, in, card := commandRig(t)
	big := map[string]string{"rows": strings.Repeat("x", officeext.MaxData)}
	var made, elsewhere, onCard error
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		if run.CardID != "" {
			onCard = run.SetData(big)
			return "Read.", nil
		}
		_, made = run.AsPerson.CreateCard(ctx, officeext.Card{Title: "Made", Board: run.TeamID})
		_, elsewhere = run.AsPerson.CreateCard(ctx, officeext.Card{Title: "Made", Board: "another"})
		return "Read for " + run.By.ID + ".", run.SetData(big)
	}
	r := in.RunOnPage(Person("ana"), team, "acme_mail_ask", nil)
	expectRun(t, r, Done, "Read for ana.")
	if len(r.Data()) < officeext.MaxData || made != nil || refusedAs(elsewhere) != "pass_not_allowed" {
		t.Errorf("%d bytes of data, the card %v, elsewhere %v", len(r.Data()), made, elsewhere)
	}
	if in.Run(Person("ana"), card, "acme_mail_ask", nil); !errors.Is(onCard, officeext.ErrDataTooLarge) {
		t.Errorf("as much from a card: %v", onCard)
	}
}

func TestAPanelInAMeetingAsksForAPersonOrAGuest(t *testing.T) {
	ext, office, in, card := commandRig(t)
	office.Knows("ana", "Ana Lopez", "ana@acme.example")
	office.Knows("dan", "Dan", "")
	var got officeext.Run
	var made error
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		got = run
		_, made = run.AsPerson.CreateCard(ctx, officeext.Card{Title: "Made", Board: team})
		return "Done.", nil
	}
	expect := func(r *Run, by Writer, who officeext.Person, meeting, inTeam string, pass error) {
		t.Helper()
		expectRun(t, r, Done, "Done.")
		if got.By.ID != by.ID || got.By.Kind != by.Kind || got.Person != who || got.MeetingID != meeting || got.TeamID != inTeam || !errors.Is(made, pass) {
			t.Errorf("by %v %q %q, meeting %q, team %q, a card: %v", got.By, got.Person.Name, got.Person.Email, got.MeetingID, got.TeamID, made)
		}
	}
	ana := officeext.Person{Name: "Ana Lopez", Email: "ana@acme.example"}
	expect(in.RunInMeeting(Person("ana"), "m1", team, "acme_mail_answer", nil), Person("ana"), ana, "m1", team, nil)
	expect(in.RunInMeeting(Person("ana"), "m1", "", "acme_mail_answer", nil), Person("ana"), ana, "m1", "", officeext.ErrNoPass)
	expect(in.RunInMeeting(Guest("dan"), "m1", team, "acme_mail_answer", nil), Guest("dan"), officeext.Person{Name: "Dan"}, "m1", "", officeext.ErrNoPass)
	if said := fmt.Sprintf("%v %+v", got, got.Person); strings.Contains(said, "Dan") {
		t.Errorf("a print names them: %s", said)
	}
	expect(in.Run(Person("ana"), card, "acme_mail_ask", nil), Person("ana"), officeext.Person{}, "", "", nil)
}
