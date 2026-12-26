package officeexttest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

const thread = "acme_mail_thread"

// answering writes what it is told when an event comes.
type answering struct {
	basic
	do func(ctx context.Context, office *officeext.Office, card string) error
}

func (a *answering) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	return a.do(ctx, in.Office, e.Data.ID)
}

func panelRig(t *testing.T) (*answering, *Office, *Installation, *Card) {
	path := filepath.Join(t.TempDir(), "extension.json")
	raw := `{"id":"com.acme.mail","prefix":"acme_mail","version":"1.0.0","service":{"events":["item.done"]},"apps":[{"key":"` + thread + `","elements":{"message":{"type":"object"}}}]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := &answering{}
	o := New(t, ext, path)
	in := o.Install(nil)
	return ext, o, in, in.Card(nil)
}

func TestAServiceAPersonAndAnAgentWriteInAPanel(t *testing.T) {
	ext, _, in, card := panelRig(t)
	ext.do = func(ctx context.Context, office *officeext.Office, id string) error {
		before, err := office.State(ctx, id, thread)
		if err != nil || before.Version != 0 || before.StateID != "" || before.App != thread || !before.CanEdit {
			t.Errorf("before anything is written: %+v %v", before, err)
		}
		version, err := office.Apply(ctx, id, thread,
			officeext.Put("m1", map[string]any{"type": "message", "text": "Hello", "n": 1}),
			officeext.Put("m2", map[string]any{"type": "message", "text": "Gone"}),
			officeext.Patch("m1", map[string]any{"text": "Hello Ana"}),
			officeext.Patch("nothing", map[string]any{"text": "x"}),
			officeext.Del("m2"))
		if version != 1 {
			t.Errorf("version %d after the first write", version)
		}
		return err
	}
	if d := in.Event("item.done", map[string]any{"id": card.ID}); d.Status != 204 {
		t.Fatalf("answered %d", d.Status)
	}
	p := card.Panel(thread)
	if el := p.Element("m1"); el["text"] != "Hello Ana" || el["n"] != 1.0 || p.Element("m2") != nil || p.Element("nothing") != nil || p.Version() != 1 {
		t.Errorf("m1 is %v, at version %d", el, p.Version())
	}

	p.Write(Agent("vera"), officeext.Put("a1", map[string]any{"type": "answer", "status": "draft"}), officeext.Put("a2", map[string]any{"type": "answer"}))
	p.Write(Person("ana"), officeext.Patch("a1", map[string]any{"status": "send"}))
	ext.do = func(ctx context.Context, office *officeext.Office, id string) error {
		s, err := office.State(ctx, id, thread)
		if err != nil {
			return err
		}
		var answer struct{ Status string }
		if err := json.Unmarshal(s.Elements["a1"], &answer); err != nil || answer.Status != "send" || s.StateID == "" || s.Version != 3 || len(s.Elements) != 3 {
			t.Errorf("read %+v at version %d, %v", answer, s.Version, err)
		}
		for id, want := range map[string]officeext.Writer{
			"a1": {ID: "ana", Kind: officeext.WriterPerson}, "a2": {ID: "vera", Kind: officeext.WriterAgent}, "m1": {Kind: officeext.WriterExtension}, "nothing": {},
		} {
			if got := s.Writers[id]; got != want {
				t.Errorf("%s was written by %+v, not %+v", id, got, want)
			}
		}
		return nil
	}
	in.Event("item.done", map[string]any{"id": card.ID})
	if p.Writer("a1") != Person("ana") || p.Writer("a2") != Agent("vera") || !slices.Equal(p.WrittenBy(Service), []string{"m1"}) {
		t.Errorf("a1 by %v, a2 by %v, the service wrote %v", p.Writer("a1"), p.Writer("a2"), p.WrittenBy(Service))
	}
}

func TestAPanelRefusesWhatOfficeRefusesAndKeepsNothingOfIt(t *testing.T) {
	ext, o, in, card := panelRig(t)
	put := officeext.Put("a", map[string]any{"type": "message"})
	many := func(n int) []officeext.Op { return slices.Repeat([]officeext.Op{put}, n) }
	type write struct {
		card, app string
		ops       []officeext.Op
		code      string
	}
	try := func(w write) {
		t.Helper()
		ext.do = func(ctx context.Context, office *officeext.Office, _ string) error {
			_, err := office.Apply(ctx, w.card, w.app, w.ops...)
			var refused *officeext.OfficeError
			if w.code == "" && err != nil || w.code != "" && (!errors.As(err, &refused) || refused.Code != w.code) {
				t.Errorf("%d ops on %s: %v, want %q", len(w.ops), w.app, err, w.code)
			}
			return nil
		}
		in.Event("item.done", map[string]any{"id": card.ID})
	}
	for _, w := range []write{
		{card.ID, thread, nil, "invalid_argument"},
		{card.ID, thread, many(21), "invalid_argument"},
		{card.ID, thread, []officeext.Op{put, officeext.Put("b", map[string]any{"text": "no type"})}, "invalid_argument"},
		{card.ID, thread, []officeext.Op{put, officeext.Put("not an id", map[string]any{"type": "message"})}, "invalid_argument"},
		{card.ID, thread, []officeext.Op{put, officeext.Patch("a", map[string]any{"type": "other"})}, "invalid_argument"},
		{card.ID, "acme_mail_typo", many(1), "app_not_enabled"},
		{team, thread, many(1), "not_found"},
	} {
		try(w)
	}
	o.Refuse("cards")
	try(write{card.ID, thread, many(1), "action_not_allowed"})
	o.Allow("cards")
	if p := card.Panel(thread); p.Version() != 0 || p.Element("a") != nil {
		t.Errorf("a refused write was kept, at version %d", p.Version())
	}
	try(write{card.ID, thread, many(20), ""})
}
