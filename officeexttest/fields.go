package officeexttest

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
)

const maxIfFields = 10

// field is one of the manifest's provides.fields.
type field struct {
	Key        string
	Writer     string
	ResetsWith []string `json:"resets_with"`
	Label      officeext.Text
}

func (f field) label() string {
	if l := f.Label["en"]; l != "" {
		return l
	}
	return f.Key
}

func (f field) writableBy(by Writer) bool { return f.Writer != Service.Kind || by == Service }

// Write changes the card's fields as a person or an agent does: null empties
// one. It answers the keys of yours that changed, those Office emptied
// because of resets_with included. The service is not told: see FieldsChanged.
// The kind of a value is not checked.
func (c *Card) Write(by Writer, fields officeext.Fields) ([]string, error) {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	after, changed, err := c.give(by, fields)
	if err == nil {
		c.card.Fields = after
	}
	return changed, err
}

// FieldsChanged sends item.fields_changed, with the keys that Write answered.
func (in *Installation) FieldsChanged(c *Card, keys ...string) *Delivery {
	in.o.t.Helper()
	if len(keys) == 0 {
		in.o.t.Fatal("officeexttest: Office sends nothing when no field of yours changed")
	}
	card := c.read()
	return in.Event("item.fields_changed", map[string]any{
		"id": c.ID, "itemId": c.ID, "teamId": card.Board, "ownerId": card.OwnerID, "fields": keys,
	})
}

// cardParts are what item.changed can name.
var cardParts = []string{"due_on", "owner", "tags", "title", "type"}

// Changed sends item.changed: somebody else changed the card's title, owner,
// due_on, tags or type. Office sends one for all those of a moment.
func (in *Installation) Changed(c *Card, parts ...string) *Delivery {
	in.o.t.Helper()
	if len(parts) == 0 {
		in.o.t.Fatal("officeexttest: Office sends nothing when nothing changed")
	}
	for _, p := range parts {
		if !slices.Contains(cardParts, p) {
			in.o.t.Fatalf("officeexttest: item.changed never names %q, only %s", p, strings.Join(cardParts, ", "))
		}
	}
	card := c.read()
	return in.Event("item.changed", map[string]any{
		"id": c.ID, "teamId": card.Board, "ownerId": card.OwnerID, "changed": slices.Sorted(slices.Values(parts)),
	})
}

// give is what the card's fields are once by has given them patch, and the
// keys of the extension's that differ.
func (c *Card) give(by Writer, patch officeext.Fields) (officeext.Fields, []string, error) {
	after := officeext.Fields{}
	maps.Copy(after, c.card.Fields)
	differs := map[string]bool{}
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		f, err := c.o.field(key)
		if err != nil {
			return nil, nil, err
		}
		v := stored(patch[key])
		if same(v, after[key]) {
			continue
		}
		if err := c.refusal(f, by); err != nil {
			return nil, nil, err
		}
		differs[key] = true
		if after[key] = v; v == nil {
			delete(after, key)
		}
	}
	var changed []string
	for _, f := range c.o.manifest.Provides.Fields {
		_, sent := patch[f.Key]
		reset := slices.ContainsFunc(f.ResetsWith, func(key string) bool { return differs[key] })
		if reset && !(sent && f.writableBy(by)) && stored(after[f.Key]) != nil {
			delete(after, f.Key)
			changed = append(changed, f.Key)
		} else if differs[f.Key] {
			changed = append(changed, f.Key)
		}
	}
	return after, changed, nil
}

// refusal is that of a field of the extension, which has a name of its own.
func (c *Card) refusal(f field, by Writer) error {
	name := c.o.manifest.Name["en"]
	if name == "" {
		name = c.o.manifest.ID
	}
	switch {
	case !c.o.provided(f.Key):
		return nil
	case c.owner.state == stateOff:
		return fmt.Errorf("field_read_only: %s is read only: %s is turned off. Nothing was saved.", f.label(), name)
	case !f.writableBy(by):
		return fmt.Errorf("field_read_only: %s is written by %s only. Nothing was saved.", f.label(), name)
	}
	return nil
}

// holds refuses a change decided on values the card no longer has.
func (c *Card) holds(want officeext.Fields) error {
	if len(want) > maxIfFields {
		return fmt.Errorf("field_invalid: ifFields: you sent %d fields; it is %d fields at most", len(want), maxIfFields)
	}
	var differ []string
	for _, key := range slices.Sorted(maps.Keys(want)) {
		f, err := c.o.field(key)
		if err != nil {
			return err
		}
		if !same(stored(want[key]), c.card.Fields[key]) {
			differ = append(differ, f.label())
		}
	}
	if len(differ) > 0 {
		return fmt.Errorf("fields_changed: %s changed since you read the card. Nothing was saved: read it again, then decide.", strings.Join(differ, ", "))
	}
	return nil
}

func (o *Office) provided(key string) bool {
	return slices.ContainsFunc(o.manifest.Provides.Fields, func(f field) bool { return f.Key == key })
}

// field is the one of the key. One that extension.json does not have is a
// person's, unless it has the extension's prefix: no board can have that one.
func (o *Office) field(key string) (field, error) {
	all := o.manifest.Provides.Fields
	if i := slices.IndexFunc(all, func(f field) bool { return f.Key == key }); i >= 0 {
		return all[i], nil
	}
	if len(all) > 0 && strings.HasPrefix(key, o.manifest.Prefix+"_") {
		return field{}, fmt.Errorf("field_not_on_board: %s is not in provides.fields of extension.json", key)
	}
	return field{Key: key}, nil
}

// stored is a value as Office keeps it: nothing for one that is empty.
func stored(v any) any {
	raw, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(raw, &out)
	if list, ok := out.([]any); ok && len(list) == 0 || out == "" || out == false {
		return nil
	}
	return out
}

func same(a, b any) bool {
	x, _ := json.Marshal(stored(a))
	y, _ := json.Marshal(stored(b))
	return string(x) == string(y)
}
