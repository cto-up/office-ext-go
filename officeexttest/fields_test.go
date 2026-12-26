package officeexttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

// The verdict is the extension's, on an amount that anyone may write.
const fieldsManifest = `{"id":"com.acme.check","prefix":"acme_check","version":"1.0.0","for":"team","name":{"en":"Check"},
	"service":{"events":["item.fields_changed"]},
	"provides":{"fields":[
		{"key":"acme_check_amount","on":"card","kind":"number","label":{"en":"Amount"}},
		{"key":"acme_check_verdict","on":"card","kind":"text","writer":"extension","resets_with":["acme_check_amount"],"label":{"en":"Verdict"}},
		{"key":"acme_check_note","on":"card","kind":"text","resets_with":["acme_check_amount"],"label":{"en":"Note"}}]}}`

func withFields(t *testing.T, ext officeext.Extension) (*Office, *Installation) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(path, []byte(fieldsManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	o := New(t, ext, path)
	followTheContract(t, o)
	return o, o.Install(nil)
}

// judge gives a verdict on the amount it read. between runs after it read.
type judge struct {
	basic
	between func()
	got     []officeext.EventData
	refused error
}

func (j *judge) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	j.got = append(j.got, e.Data)
	var card struct{ Fields officeext.Fields }
	if err := in.Office.Call(ctx, "office_get_item", map[string]string{"id": e.Data.ItemID}, &card); err != nil {
		return err
	}
	if j.between != nil {
		j.between()
	}
	amount := card.Fields["acme_check_amount"]
	verdict := officeext.Fields{"acme_check_verdict": fmt.Sprintf("%v is fine", amount)}
	err := in.Office.UpdateCardIf(ctx, e.Data.ItemID, officeext.Fields{"acme_check_amount": amount}, officeext.Card{Fields: verdict})
	if errors.Is(err, officeext.ErrFieldsChanged) {
		j.refused = err
		return nil
	}
	return err
}

func TestAVerdictNeverLandsOnAnAmountItDidNotJudge(t *testing.T) {
	j := &judge{}
	_, in := withFields(t, j)
	card := in.Card(nil)
	ana := Person("ana")
	change := func(amount any) []string {
		t.Helper()
		changed, err := card.Write(ana, officeext.Fields{"acme_check_amount": amount})
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	changed := change(100)
	if d := in.FieldsChanged(card, changed...); d.Status != 204 || card.Field("acme_check_verdict") != "100 is fine" {
		t.Fatalf("%d, and the verdict is %v", d.Status, card.Field("acme_check_verdict"))
	}
	if d := j.got[0]; len(j.got) != 1 || d.ID != card.ID || d.ItemID != card.ID || fmt.Sprint(d.Fields) != "[acme_check_amount]" || d.TeamID != card.Board() {
		t.Errorf("the event had %+v", j.got)
	}

	changed = change(200)
	if fmt.Sprint(changed) != "[acme_check_amount acme_check_verdict]" || card.Field("acme_check_verdict") != nil {
		t.Errorf("changed %v, and the verdict is %v", changed, card.Field("acme_check_verdict"))
	}
	j.between = func() { change(900) }
	in.FieldsChanged(card, changed...)
	if j.refused == nil || card.Field("acme_check_verdict") != nil {
		t.Errorf("judged 200 on a card of 900: %v, and the verdict is %v", j.refused, card.Field("acme_check_verdict"))
	}

	// Nothing at all is a value too.
	j.between, j.refused = nil, nil
	in.FieldsChanged(card, change(nil)...)
	if j.refused != nil || card.Field("acme_check_verdict") != "<nil> is fine" {
		t.Errorf("%v, and the verdict is %v", j.refused, card.Field("acme_check_verdict"))
	}
}

func TestWhoWritesAFieldAndWhatEmptiesIt(t *testing.T) {
	const amount, verdict, note = "acme_check_amount", "acme_check_verdict", "acme_check_note"
	for _, c := range []struct {
		name    string
		by      Writer
		give    officeext.Fields
		changed string
		card    string
		code    string
	}{
		{"a person writes the extension's", Person("ana"), officeext.Fields{verdict: "no"}, "", "", "field_read_only"},
		{"an agent does", Agent("bot"), officeext.Fields{verdict: nil}, "", "", "field_read_only"},
		{"refused with one that may be written", Person("ana"), officeext.Fields{amount: 2, verdict: "no"}, "", "", "field_read_only"},
		{"the value it has", Person("ana"), officeext.Fields{verdict: "ok", amount: 1.0}, "[]", "", ""},
		{"the extension writes it", Service, officeext.Fields{verdict: "no"}, "[" + verdict + "]", `{"acme_check_amount":1,"acme_check_note":"n","acme_check_verdict":"no"}`, ""},
		{"a new amount empties both", Person("ana"), officeext.Fields{amount: 2}, "[acme_check_amount acme_check_verdict acme_check_note]", `{"acme_check_amount":2}`, ""},
		{"with a note decided on it", Person("ana"), officeext.Fields{amount: 2, note: "new"}, "[acme_check_amount acme_check_verdict acme_check_note]", `{"acme_check_amount":2,"acme_check_note":"new"}`, ""},
		{"with the same note", Person("ana"), officeext.Fields{amount: 2, note: "n"}, "[acme_check_amount acme_check_verdict]", `{"acme_check_amount":2,"acme_check_note":"n"}`, ""},
		{"an empty amount", Person("ana"), officeext.Fields{amount: nil}, "[acme_check_amount acme_check_verdict acme_check_note]", `{}`, ""},
		{"a field of the team", Person("ana"), officeext.Fields{"client": "Lea"}, "[]", `{"acme_check_amount":1,"acme_check_note":"n","acme_check_verdict":"ok","client":"Lea"}`, ""},
		{"a key that extension.json lacks", Service, officeext.Fields{"acme_check_verdit": "ok"}, "", "", "field_not_on_board"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, in := withFields(t, &judge{})
			before := officeext.Fields{amount: 1, verdict: "ok", note: "n"}
			card := in.Card(before)
			changed, err := card.Write(c.by, c.give)
			if code := codeOf(err); code != c.code {
				t.Fatalf("answered %v", err)
			}
			if err == nil && fmt.Sprint(changed) != c.changed {
				t.Errorf("changed %v, want %s", changed, c.changed)
			}
			if c.card == "" {
				raw, _ := json.Marshal(before)
				c.card = string(raw)
			}
			if raw, _ := json.Marshal(card.read().Fields); string(raw) != c.card {
				t.Errorf("the card has %s, want %s", raw, c.card)
			}
		})
	}
}

func codeOf(err error) string {
	if err == nil {
		return ""
	}
	var code string
	_, _ = fmt.Sscanf(err.Error(), "%s", &code)
	return code[:len(code)-1]
}

func TestNobodyWritesTheFieldsOfAnExtensionThatIsOff(t *testing.T) {
	_, in := withFields(t, &judge{})
	card := in.Card(nil)
	in.Off()
	if _, err := card.Write(Person("ana"), officeext.Fields{"acme_check_amount": 1}); codeOf(err) != "field_read_only" {
		t.Errorf("off: %v", err)
	}
	in.On()
	if _, err := card.Write(Person("ana"), officeext.Fields{"acme_check_amount": 1}); err != nil {
		t.Errorf("on again: %v", err)
	}
}

func TestAChangeMadeOnOtherValuesSavesNothing(t *testing.T) {
	ext := &answering{}
	o, in := withFields(t, ext)
	card := in.Card(officeext.Fields{"acme_check_amount": 1})
	update := func(held officeext.Fields) (err error) {
		ext.do = func(ctx context.Context, office *officeext.Office, _ string) error {
			err = office.UpdateCardIf(ctx, card.ID, held, officeext.Card{Title: "Judged", Fields: officeext.Fields{"acme_check_verdict": "ok"}})
			return nil
		}
		in.Event("item.fields_changed", map[string]any{"id": card.ID})
		return err
	}
	many := func(n int) officeext.Fields {
		held := officeext.Fields{"acme_check_amount": 1}
		for i := range n - 1 {
			held[fmt.Sprintf("team_%d", i)] = nil
		}
		return held
	}
	if err := update(nil); err == nil || errors.Is(err, officeext.ErrFieldsChanged) {
		t.Errorf("no value to hold: %v", err)
	}
	for name, held := range map[string]officeext.Fields{"another": {"acme_check_amount": 2}, "empty": {"acme_check_amount": nil}, "one of two": {"acme_check_amount": 1, "acme_check_note": "n"}} {
		if err := update(held); !errors.Is(err, officeext.ErrFieldsChanged) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := update(many(maxIfFields + 1)); err == nil || errors.Is(err, officeext.ErrFieldsChanged) {
		t.Errorf("over the limit: %v", err)
	}
	if card.Title() != "A card" || card.Field("acme_check_verdict") != nil {
		t.Errorf("a refused change was saved: %q", card.Title())
	}
	if err := update(many(maxIfFields)); err != nil || card.Title() != "Judged" || card.Field("acme_check_verdict") != "ok" {
		t.Errorf("at the limit: %v, %q", err, card.Title())
	}
	o.Answer("office_update_item", func(json.RawMessage) (any, error) {
		return nil, errors.New("field_read_only: Verdict is read only: Check no longer works on this board. Nothing was saved.")
	})
	if err := update(many(1)); !errors.Is(err, officeext.ErrFieldReadOnly) || errors.Is(err, officeext.ErrFieldsChanged) {
		t.Errorf("a board it left: %v", err)
	}
}

type listener struct {
	basic
	got []officeext.Event
}

func (l *listener) Event(_ context.Context, _ officeext.Installation, e officeext.Event) error {
	l.got = append(l.got, e)
	return nil
}

func TestAServiceHearsWhatChangedOnACard(t *testing.T) {
	l := &listener{}
	_, in := withFields(t, l)
	card := in.Card(nil)
	if d := in.Changed(card, "title", "due_on"); d.Status != 204 {
		t.Fatalf("answered %d", d.Status)
	}
	if e := l.got[0]; e.Name != "item.changed" || e.Data.ID != card.ID || e.Data.TeamID != card.Board() || fmt.Sprint(e.Data.Changed) != "[due_on title]" {
		t.Errorf("the event was %+v", e)
	}
}
