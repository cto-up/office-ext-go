package officeext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// What Office takes of the things a service answers. Over one, it shows a plain
// link, so Things refuses it first, in your log.
const (
	MaxThingIDs    = 50
	MaxThingsFound = 20
	MaxThingTitle  = 200
	MaxThingState  = 40
	MaxThingPerson = 100
)

var thingID = regexp.MustCompile(`^[A-Za-z0-9_.~@=+-]{1,64}$`)

// Thing is one you hold, such as a form, as its links and the search show it.
type Thing struct {
	// ID is what stands for {id} in the path of extension.json.
	ID    string `json:"id"`
	Title string `json:"title"`
	// State and Person are a word or two each, such as "Open" and who made it.
	State   string    `json:"state,omitempty"`
	Person  string    `json:"person,omitempty"`
	Updated time.Time `json:"updated,omitzero"`
	// TeamID is one of the query's Teams. A search needs it, except with "for": "person".
	TeamID string `json:"team,omitempty"`
}

// ThingQuery is what Office asks: what IDs are, or what has Text in its title.
type ThingQuery struct {
	IDs  []string `json:"ids"`
	Text string   `json:"text"`
	// Teams are the person's teams that have the extension. Answer nothing of
	// another.
	Teams []string `json:"teams"`
}

// Things is the function of both commands of a kind of provides.things. answer
// has 2 seconds: Office then does without it. Leave out what the person may not
// open.
func Things(answer func(ctx context.Context, in Installation, run Run, q ThingQuery) ([]Thing, error)) Command {
	return func(ctx context.Context, in Installation, run Run) (string, error) {
		var q ThingQuery
		if err := json.Unmarshal(run.Input, &q); err != nil {
			return "", fmt.Errorf("the input of a command about things: %w", err)
		}
		found, err := answer(ctx, in, run, q)
		if err != nil {
			return "", err
		}
		if err := q.Check(found, run.Connection.ID != ""); err != nil {
			return "", err
		}
		if found == nil {
			found = []Thing{}
		}
		return saidDone.In(run.Locale), run.SetData(map[string][]Thing{"things": found})
	}
}

// Check says why Office would refuse found; personal is for an extension with
// "for": "person".
func (q ThingQuery) Check(found []Thing, personal bool) error {
	most := MaxThingsFound
	if len(q.IDs) > 0 {
		most = MaxThingIDs
	}
	if len(found) > most {
		return fmt.Errorf("%d things; the limit is %d", len(found), most)
	}
	for i, t := range found {
		if err := t.check(); err != nil {
			return fmt.Errorf("things[%d]: %w", i, err)
		}
		if len(q.IDs) > 0 {
			if !slices.Contains(q.IDs, t.ID) {
				return fmt.Errorf("things[%d]: its id was not asked", i)
			}
		} else if !personal && !slices.Contains(q.Teams, t.TeamID) {
			return fmt.Errorf("things[%d]: its team is not one of the query's", i)
		}
	}
	return nil
}

func (t Thing) check() error {
	if !thingID.MatchString(t.ID) {
		return errors.New("its id is 1 to 64 letters without accents, digits and - _ . ~ @ = +")
	}
	if strings.TrimSpace(t.Title) == "" {
		return errors.New("it has no title")
	}
	for _, of := range []struct {
		what, text string
		limit      int
	}{{"title", t.Title, MaxThingTitle}, {"state", t.State, MaxThingState}, {"person", t.Person, MaxThingPerson}} {
		if n := utf8.RuneCountInString(of.text); n > of.limit {
			return fmt.Errorf("its %s is %d characters; the limit is %d. Shorten it", of.what, n, of.limit)
		}
	}
	return nil
}
