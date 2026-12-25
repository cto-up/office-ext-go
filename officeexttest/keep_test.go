package officeexttest_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

const keeping = `{"id":"com.acme.forms","prefix":"acme_forms","version":"1.0.0","for":"team","service":{"keeps":true,"public":{"name":"forms"}}}`

// forms keeps a form per installation, closed while it is removed.
type forms struct {
	mu     sync.Mutex
	made   map[string]int64
	closed map[string]bool
}

func (f *forms) Check(context.Context, officeext.Installation, json.RawMessage) (officeext.CheckResult, error) {
	return officeext.CheckResult{}, nil
}

func (f *forms) Configure(_ context.Context, in officeext.Installation, _ json.RawMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.closed, in.ID)
	if f.made[in.ID] == 0 {
		f.made[in.ID] = 1
	}
	return nil
}

func (f *forms) Erase(_ context.Context, in officeext.Installation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.made, in.ID)
	return nil
}

func (f *forms) Removed(_ context.Context, in officeext.Installation) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed[in.ID] = true
	return nil
}

func (f *forms) Usage(_ context.Context, in officeext.Installation) ([]officeext.Count, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return []officeext.Count{{Label: officeext.Text{"en": "forms"}, N: f.made[in.ID]}}, nil
}

// ServePublic opens the one form each installation has.
func (f *forms) ServePublic(w http.ResponseWriter, r *http.Request, in officeext.Installation) {
	if r.URL.Path != "/form-of-"+in.ID {
		http.Error(w, "this form is over", http.StatusNotFound)
		return
	}
	org, err := in.Office.Organization(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_, _ = fmt.Fprintf(w, "%s asks, %s answers. %sform-of-%s", org.Name, r.FormValue("name"), org.PublicAddress, in.ID)
}

func TestAVisitorOpensThePageOfOneInstallation(t *testing.T) {
	manifest := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(manifest, []byte(keeping), 0o600); err != nil {
		t.Fatal(err)
	}
	office := officeexttest.New(t, &forms{made: map[string]int64{}, closed: map[string]bool{}}, manifest)
	in, other := office.Install(nil), office.Install(nil)
	path := "form-of-" + in.ID
	status, page := in.Visit(http.MethodPost, path, url.Values{"name": {"Ana"}})
	if status != http.StatusOK || !strings.HasPrefix(page, "Test asks, Ana answers. http") || !strings.HasSuffix(page, "/go/forms/"+path) {
		t.Errorf("%d %s", status, page)
	}
	if status, page := other.Visit(http.MethodGet, path, nil); status != http.StatusNotFound {
		t.Errorf("another organization's address opened it: %d %s", status, page)
	}
	in.Remove()
	if status, _ := in.Visit(http.MethodGet, path, nil); status != http.StatusNotFound {
		t.Errorf("removed, it answered %d", status)
	}
	in.InstallAgain(nil)
	if status, _ := in.Visit(http.MethodGet, path, nil); status != http.StatusOK {
		t.Errorf("installed again, it answered %d", status)
	}
}

func TestARemovalKeepsWhatPeopleMadeUntilTheErase(t *testing.T) {
	f, store := &forms{made: map[string]int64{}, closed: map[string]bool{}}, officeext.NewMemoryStore()
	manifest := filepath.Join(t.TempDir(), "extension.json")
	if err := os.WriteFile(manifest, []byte(keeping), 0o600); err != nil {
		t.Fatal(err)
	}
	office := officeexttest.New(t, f, manifest, officeexttest.WithStore(store))
	in, other := office.Install(map[string]any{"password": "hunter2"}), office.Install(nil)
	in.Remove()
	rec, err := store.Load(t.Context(), in.ID)
	if err != nil || rec.Key != "" || rec.Settings != nil || rec.SigningSecret == "" {
		t.Errorf("kept a key or settings, or lost the secret: %v", err)
	}
	if !f.closed[in.ID] || !maps.Equal(in.Usage(), map[string]int64{"forms": 1}) {
		t.Errorf("closed %v, holds %v", f.closed[in.ID], in.Usage())
	}
	in.InstallAgain(nil)
	if f.closed[in.ID] || in.Usage()["forms"] != 1 {
		t.Error("the forms are not back")
	}
	in.Remove()
	officeexttest.EraseOne(t, in, other, func(i *officeexttest.Installation) int { return int(i.Usage()["forms"]) })
}
