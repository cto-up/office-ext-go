package officeexttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	pageChanged = "office_page_changed"
	runFiles    = "/public-api/v1/office/run-files"
	maxGiven    = 10
	maxCount    = 1_000_000
)

type page struct{ Key string }

type pickedFile struct {
	id, person string
	file       File
}

// PickFile has a person pick a file in a page. Put its id in the input of
// RunOnPage, in a list.
func (in *Installation) PickFile(by Writer, name string, data []byte) (id string) {
	id = newID()
	in.o.set(func() {
		in.picked = append(in.picked, pickedFile{id: id, person: by.ID, file: File{Name: name, Data: data}})
	})
	return id
}

// Given are the files the command left for the person, in order.
func (r *Run) Given() []File {
	r.in.o.mu.Lock()
	defer r.in.o.mu.Unlock()
	return slices.Clone(r.given)
}

// PageChanges are those the service told, in order.
func (in *Installation) PageChanges() []officeext.PageChange {
	in.o.mu.Lock()
	defer in.o.mu.Unlock()
	return slices.Clone(in.changes)
}

func (o *Office) onPageChanged(in *Installation, args json.RawMessage) (any, error) {
	var c officeext.PageChange
	if err := strict(args, &c); err != nil {
		return nil, err
	}
	switch {
	case !slices.ContainsFunc(o.manifest.Pages, func(p page) bool { return p.Key == c.Page }):
		return nil, fmt.Errorf("field_invalid: page %q is not one of extension.json", c.Page)
	case o.personal() && (c.Connection == "" || c.TeamID != ""), !o.personal() && (c.TeamID == "" || c.Connection != ""):
		return nil, errors.New(`field_invalid: give connection with "for": "person", else teamId, and not both`)
	case c.Count != nil && (*c.Count < 0 || *c.Count > maxCount):
		return nil, fmt.Errorf("field_invalid: count is 0 to %d", maxCount)
	case o.personal() && !slices.ContainsFunc(in.accounts, func(a *Account) bool { return a.ID == c.Connection && !a.over }):
		return nil, errors.New("connection_over: no connection of this extension: the person disconnected or left, or the extension is off")
	}
	in.changes = append(in.changes, c)
	return map[string]any{"page": c.Page, "told": true}, nil
}

func (o *Office) runFile(w http.ResponseWriter, r *http.Request, body []byte) {
	as := o.holder(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	refuse := func(status int, code string) {
		http.Error(w, fmt.Sprintf(`{"code":%q,"message":%q}`, code, code), status)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case as.in == nil || as.run == nil && as.account == nil:
		refuse(http.StatusUnauthorized, "pass_ended")
	case as.run == nil || !as.run.onPage:
		refuse(http.StatusConflict, "run_takes_no_file")
	case r.Method == http.MethodPost:
		name, err := url.PathUnescape(r.Header.Get("Office-File-Name"))
		if err != nil || strings.TrimSpace(name) == "" || len(body) == 0 {
			refuse(http.StatusBadRequest, "field_invalid")
			return
		}
		if len(as.run.given) == maxGiven {
			refuse(http.StatusConflict, "run_files_given")
			return
		}
		as.run.given = append(as.run.given, File{Name: name, Data: body})
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(officeext.GivenFile{ID: newID(), Name: name, Size: int64(len(body)), Type: "application/octet-stream"})
	default:
		id := strings.TrimPrefix(r.URL.Path, runFiles+"/")
		i := slices.IndexFunc(as.in.picked, func(f pickedFile) bool {
			return f.id == id && f.person == as.run.by.ID && strings.Contains(string(as.run.input), `"`+id+`"`)
		})
		if i < 0 {
			refuse(http.StatusNotFound, "file_not_found")
			return
		}
		f := as.in.picked[i].file
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
		_, _ = w.Write(f.Data)
	}
}
