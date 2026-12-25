package officeexttest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

func TestAServiceSaysWhatItsLinksLeadTo(t *testing.T) {
	path := filepath.Join(t.TempDir(), "extension.json")
	raw := strings.Replace(askManifest, `"commands"`, `"things":[{"key":"message","describe":"acme_mail_look","find":"acme_mail_look"}],"commands"`, 1)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := &commander{}
	o := New(t, ext, path)
	followTheContract(t, o)
	in := o.Install(nil)
	all := []officeext.Thing{{ID: "m1", Title: "Offer", State: "Open", TeamID: "sales"}, {ID: "m2", Title: "Offer 2", TeamID: "support"}}
	ext.do = officeext.Things(func(_ context.Context, _ officeext.Installation, run officeext.Run, q officeext.ThingQuery) (found []officeext.Thing, err error) {
		if run.By.ID != "ana" || run.TeamID != "" || run.CardID != "" {
			t.Errorf("asked by %v, team %q, card %q", run.By, run.TeamID, run.CardID)
		}
		for _, one := range all {
			if slices.Contains(q.Teams, one.TeamID) && (slices.Contains(q.IDs, one.ID) || q.Text != "" && strings.Contains(one.Title, q.Text)) {
				found = append(found, one)
			}
		}
		return found, nil
	})
	if got := in.DescribeThings(Person("ana"), []string{"sales"}, "message", "m1", "m2"); len(got) != 1 || got[0] != all[0] {
		t.Errorf("described %+v", got)
	}
	if got := in.FindThings(Person("ana"), []string{"sales", "support"}, "message", "Offer"); len(got) != 2 {
		t.Errorf("found %+v", got)
	}
	if got := in.FindThings(Person("ana"), []string{"sales"}, "message", "nothing"); got == nil || len(got) != 0 {
		t.Errorf("found %+v, want an empty list", got)
	}
}
