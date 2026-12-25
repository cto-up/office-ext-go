package officeexttest

import (
	"encoding/json"
	"slices"

	officeext "github.com/cto-up/office-ext-go"
)

// thing is one of the manifest's provides.things.
type thing struct{ Key, Describe, Find string }

// DescribeThings has a person look at links to things of a kind, by its key in
// provides.things. teams are the person's that have the extension. One that is
// not in the answer is shown locked.
func (in *Installation) DescribeThings(by Writer, teams []string, kind string, ids ...string) []officeext.Thing {
	in.o.t.Helper()
	if len(ids) == 0 || len(ids) > officeext.MaxThingIDs {
		in.o.t.Fatalf("officeexttest: %d ids: Office asks for 1 to %d at once", len(ids), officeext.MaxThingIDs)
	}
	return in.askThings(by, in.thing(kind).Describe, officeext.ThingQuery{IDs: ids, Teams: teams})
}

// FindThings has a person search things of a kind by a text of their title.
func (in *Installation) FindThings(by Writer, teams []string, kind, text string) []officeext.Thing {
	in.o.t.Helper()
	return in.askThings(by, in.thing(kind).Find, officeext.ThingQuery{Text: text, Teams: teams})
}

func (in *Installation) thing(key string) thing {
	in.o.t.Helper()
	all := in.o.manifest.Provides.Things
	i := slices.IndexFunc(all, func(t thing) bool { return t.Key == key })
	if i < 0 {
		in.o.t.Fatalf("officeexttest: %q is not in provides.things of extension.json", key)
	}
	return all[i]
}

func (in *Installation) askThings(by Writer, command string, q officeext.ThingQuery) []officeext.Thing {
	in.o.t.Helper()
	input := map[string]any{"teams": q.Teams}
	if len(q.IDs) > 0 {
		input["ids"] = q.IDs
	} else {
		input["text"] = q.Text
	}
	r := in.start(&Run{by: by, onPage: true}, command, input)
	r.Wait()
	if r.Status() != Done {
		in.o.t.Errorf("officeexttest: %s ended %s: Office shows a plain link", command, r.Status())
		return nil
	}
	var data struct{ Things []officeext.Thing }
	if err := json.Unmarshal(r.Data(), &data); err != nil || data.Things == nil {
		in.o.t.Errorf(`officeexttest: %s gave no {"things": […]}: %s`, command, r.Data())
		return nil
	}
	if err := q.Check(data.Things, in.o.personal()); err != nil {
		in.o.t.Errorf("officeexttest: Office refuses what %s gave: %v", command, err)
		return nil
	}
	return data.Things
}
