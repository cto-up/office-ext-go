package officeexttest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
)

func withPages(t *testing.T, manifest string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "extension.json")
	raw := strings.Replace(manifest, `"service":{}`, `"service":{},"pages":[{"key":"inbox"}]`, 1)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAFileGoesFromAPageToTheServiceAndBack(t *testing.T) {
	ext := &commander{}
	o := New(t, ext, withPages(t, askManifest))
	in := o.Install(nil)
	big := bytes.Repeat([]byte("a"), officeext.MaxFileBytes)
	mine, hers := in.PickFile(Person("ana"), "réponse.pdf", big), in.PickFile(Person("lea"), "b.txt", []byte("b"))
	var notMine, over, eleventh, late error
	var ended officeext.Run
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		var input struct{ Files []string }
		if err := json.Unmarshal(run.Input, &input); err != nil {
			return "", err
		}
		f, err := run.File(ctx, input.Files[0])
		if err != nil {
			return "", err
		}
		_, notMine = run.File(ctx, hers)
		_, over = run.GiveFile(ctx, "big.pdf", append(big, 'b'))
		given, err := run.GiveFile(ctx, f.Name, f.Data)
		if err != nil {
			return "", err
		}
		for range 9 {
			if _, err := run.GiveFile(ctx, "a.txt", []byte("a")); err != nil {
				return "", err
			}
		}
		_, eleventh = run.GiveFile(ctx, "a.txt", []byte("a"))
		ended = run
		return "Here.", run.SetData(given)
	}
	r := in.RunOnPage(Person("ana"), team, "acme_mail_ask", map[string]any{"files": []string{mine}})
	expectRun(t, r, Done, "Here.")
	var given officeext.GivenFile
	if err := json.Unmarshal(r.Data(), &given); err != nil || given.ID == "" || given.Size != officeext.MaxFileBytes {
		t.Errorf("the page got %+v, %v", given, err)
	}
	if all := r.Given(); len(all) != 10 || all[0].Name != "réponse.pdf" || !bytes.Equal(all[0].Data, big) {
		t.Errorf("%d files were given", len(all))
	}
	if !errors.Is(notMine, officeext.ErrFileNotFound) || over == nil || refusedAs(eleventh) != "run_files_given" {
		t.Errorf("another's %v, too large %v, the 11th %v", notMine, over, eleventh)
	}
	if _, late = ended.File(t.Context(), mine); refusedAs(late) != "key_refused" {
		t.Errorf("after the run: %v", late)
	}

	var elsewhere error
	ext.do = func(ctx context.Context, _ officeext.Installation, run officeext.Run) (string, error) {
		_, elsewhere = run.GiveFile(ctx, "a.txt", []byte("a"))
		return "Done.", nil
	}
	in.Run(Person("ana"), nil, "acme_mail_ask", nil)
	if refusedAs(elsewhere) != "run_takes_no_file" {
		t.Errorf("a run of no page: %v", elsewhere)
	}
}

func TestAServiceSaysThatItsPageChanged(t *testing.T) {
	ext := &mailbox{here: make(chan officeext.Installation, 1)}
	in := New(t, ext, withPages(t, mineManifest)).Install(nil)
	ben := in.Connect(Person("ben"), nil)
	office, three, tooMany := (<-ext.here).Office, 3, 1_000_001
	if err := office.PageChanged(t.Context(), officeext.PageChange{Page: "inbox", Connection: ben.ID, Count: &three}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []officeext.PageChange{
		{Page: "sent", Connection: ben.ID}, {Page: "inbox"}, {Page: "inbox", TeamID: team}, {Page: "inbox", Connection: ben.ID, Count: &tooMany},
	} {
		if err := office.PageChanged(t.Context(), c); refusedAs(err) != "field_invalid" {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if got := in.PageChanges(); len(got) != 1 || *got[0].Count != 3 {
		t.Errorf("Office was told %+v", got)
	}
	ben.Disconnect()
	if err := office.PageChanged(t.Context(), officeext.PageChange{Page: "inbox", Connection: ben.ID}); !errors.Is(err, officeext.ErrConnectionOver) {
		t.Errorf("after they left: %v", err)
	}
}
