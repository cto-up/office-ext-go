package officeext

import (
	"fmt"
	"strings"
	"testing"
)

func TestTheLimitsOfThings(t *testing.T) {
	many := func(n int) (ids []string, found []Thing) {
		for i := range n {
			ids = append(ids, fmt.Sprintf("f%d", i))
			found = append(found, Thing{ID: ids[i], Title: "Form", TeamID: "sales"})
		}
		return ids, found
	}
	fifty, those := many(MaxThingIDs)
	_, twenty := many(MaxThingsFound)
	one := func(change func(*Thing)) []Thing {
		f := Thing{ID: "f1", Title: "Form", TeamID: "sales"}
		change(&f)
		return []Thing{f}
	}
	describe, find := ThingQuery{IDs: fifty}, ThingQuery{Text: "form", Teams: []string{"sales"}}
	for name, c := range map[string]struct {
		q        ThingQuery
		found    []Thing
		personal bool
		says     string
	}{
		"50 described":       {q: describe, found: those},
		"51 described":       {q: describe, found: append(those, those[0]), says: "51 things; the limit is 50"},
		"20 found":           {q: find, found: twenty},
		"21 found":           {q: find, found: append(twenty, twenty[0]), says: "the limit is 20"},
		"none":               {q: find},
		"a title at 200":     {q: describe, found: one(func(f *Thing) { f.Title = strings.Repeat("é", 200) })},
		"a title at 201":     {q: describe, found: one(func(f *Thing) { f.Title = strings.Repeat("é", 201) }), says: "its title is 201 characters; the limit is 200"},
		"a state at 41":      {q: describe, found: one(func(f *Thing) { f.State = strings.Repeat("é", 41) }), says: "its state is 41"},
		"a person at 101":    {q: describe, found: one(func(f *Thing) { f.Person = strings.Repeat("é", 101) }), says: "its person is 101"},
		"no title":           {q: describe, found: one(func(f *Thing) { f.Title = " " }), says: "no title"},
		"an id at 65":        {q: describe, found: one(func(f *Thing) { f.ID = strings.Repeat("a", 65) }), says: "its id is 1 to 64"},
		"an id with a slash": {q: describe, found: one(func(f *Thing) { f.ID = "a/b" }), says: "its id is"},
		"not asked":          {q: ThingQuery{IDs: []string{"f2"}}, found: one(func(*Thing) {}), says: "was not asked"},
		"another team":       {q: find, found: one(func(f *Thing) { f.TeamID = "support" }), says: "its team is not one"},
		"a person's own":     {q: find, found: one(func(f *Thing) { f.TeamID = "" }), personal: true},
	} {
		err := c.q.Check(c.found, c.personal)
		if (err == nil) != (c.says == "") || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
		}
	}
}
