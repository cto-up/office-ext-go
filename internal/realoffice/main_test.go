package main

import (
	"encoding/json"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

// The service on the fake Office does what Office's own test expects of it on
// the real one.
func TestTheSameOnTheFakeOffice(t *testing.T) {
	office := officeexttest.New(t, check{}, "extension.json")
	office.Answer("office_list_boards", boards)
	in := office.InstallVersion("1.0.0", map[string]any{"limit": "1000", "token": "secret"})
	if a := in.Test(); !a.OK || a.CardID == "" {
		t.Fatalf("no example: %+v", a.Problem)
	}
	made := office.Cards()[0]
	if files := made.Files(); len(files) != 2 || len(files[1].Data) < largeFile || made.Owner() != "" || line(made, "made") != "by 1.0.0" {
		t.Errorf("%d files, owner %q, line %q", len(files), made.Owner(), line(made, "made"))
	}

	card := in.Card(nil)
	in.Event("item.created", map[string]any{"id": card.ID})
	for n, want := range map[any]any{900: "within_limit", 1200: "over_limit", nil: nil} {
		changed, err := card.Write(officeexttest.Person("ana"), officeext.Fields{amount: n})
		if err != nil {
			t.Fatal(err)
		}
		if len(changed) > 0 {
			in.FieldsChanged(card, changed...)
		}
		if got := card.Field(verdict); got != want {
			t.Errorf("%v is %v, want %v", n, got, want)
		}
	}
	for by, who := range map[string]officeexttest.Writer{"person": officeexttest.Person("ana"), "agent": officeexttest.Agent("vera")} {
		card.Panel(app).Write(who, officeext.Put("q-"+by, map[string]string{"type": "question"}))
		in.Event("app.changed", map[string]any{"id": card.ID, "itemId": card.ID, "app": app, "elements": []string{"q-" + by}})
		if got := line(card, "to-q-"+by); got != "asked by "+by {
			t.Errorf("the %s: %q", by, got)
		}
	}
	for how, want := range map[string]string{
		"approve": "done Approved.", "refuse": "failed Ask Ana first.",
		"crash": "failed It did not work. Look at the card before you ask again.", "elsewhere": "failed It did not work. Look at the card before you ask again.",
	} {
		run := in.Run(officeexttest.Person("ana"), card, "x_check_approve", map[string]any{"how": how, "card": "another"})
		if got := run.Status() + " " + run.Sentence(); got != want {
			t.Errorf("%s: %q, want %q", how, got, want)
		}
	}
	if ids := card.Panel(app).WrittenBy(officeexttest.Writer{Kind: officeext.WriterExtension, ID: "ana"}); len(ids) != 1 {
		t.Errorf("written for ana: %v", ids)
	}
	if card.Title() != "Approved" || card.ChangedBy() != officeexttest.Person("ana") {
		t.Errorf("the card is %q, by %v", card.Title(), card.ChangedBy())
	}
	if !strings.HasPrefix(line(card, "seen"), "by ") {
		t.Error("the new card was not seen")
	}
}

func boards(json.RawMessage) (any, error) {
	return map[string]any{"boards": []any{map[string]string{"kind": "PRIVATE"}, map[string]string{"kind": "TEAM", "teamId": "7c0e1f52-0f5c-4c39-9a53-3f2f8a4d1c11"}}}, nil
}

func line(c *officeexttest.Card, id string) string {
	text, _ := c.Panel(app).Element(id)["text"].(string)
	return text
}
