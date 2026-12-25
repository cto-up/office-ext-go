package officeexttest_test

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"testing"

	officeext "github.com/cto-up/office-ext-go"
	"github.com/cto-up/office-ext-go/officeexttest"
)

const keeping = `{"id":"com.acme.forms","prefix":"acme_forms","version":"1.0.0","for":"team","service":{"keeps":true}}`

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
	in.Erase()
	if len(in.Usage()) != 0 || other.Usage()["forms"] != 1 {
		t.Errorf("after the erase %v, and the other %v", in.Usage(), other.Usage())
	}
}
