package officeext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
)

const (
	runFilesPath = "/public-api/v1/office/run-files"
	readRunFile  = "run file"
	giveRunFile  = "give file"
)

// File is one a person picked in a page.
type File struct {
	Name string
	Data []byte
}

// GivenFile is one GiveFile left for the person. Put it in the run's data: your
// page saves it with app.saveFile(id).
type GivenFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Type string `json:"type"`
}

// ErrFileNotFound is File's for an id that is not of this run.
var ErrFileNotFound error = &OfficeError{Code: "file_not_found"}

// File reads a file whose id is in the run's input, in a field with "format":
// "file". It is there until the run ends: copy what you must keep.
func (r Run) File(ctx context.Context, id string) (File, error) {
	req, cancel, err := r.fileRequest(ctx, http.MethodGet, "/"+url.PathEscape(id), nil)
	if err != nil {
		return File{}, err
	}
	defer cancel()
	raw, header, err := r.AsPerson.doUpTo(req, readRunFile, MaxFileBytes)
	if err != nil {
		return File{}, err
	}
	_, params, _ := mime.ParseMediaType(header.Get("Content-Disposition"))
	return File{Name: params["filename"], Data: raw}, nil
}

// GiveFile leaves a file for the person, for a run asked from one of your
// pages: 25 MB at most, 10 for a run. They have 15 minutes to save it.
func (r Run) GiveFile(ctx context.Context, name string, data []byte) (GivenFile, error) {
	if len(data) == 0 || len(data) > MaxFileBytes {
		return GivenFile{}, fmt.Errorf("the file is %d bytes; a run gives 1 to %d. Nothing was sent", len(data), MaxFileBytes)
	}
	req, cancel, err := r.fileRequest(ctx, http.MethodPost, "", bytes.NewReader(data))
	if err != nil {
		return GivenFile{}, err
	}
	defer cancel()
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Office-File-Name", url.PathEscape(name))
	raw, _, err := r.AsPerson.do(req, giveRunFile)
	if err != nil {
		return GivenFile{}, err
	}
	var f GivenFile
	if json.Unmarshal(raw, &f) != nil || f.ID == "" {
		return GivenFile{}, errors.New("office " + giveRunFile + ": no id in the answer")
	}
	return f, nil
}

func (r Run) fileRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(ctx, uploadLimit)
	req, err := http.NewRequestWithContext(ctx, method, r.AsPerson.url+runFilesPath+path, body)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("office run files: %w", err)
	}
	r.AsPerson.authorize(req.Header)
	return req, cancel, nil
}

// PageChange says that a page has something new, for one team, or for one
// connection with "for": "person".
type PageChange struct {
	// Page is its key in extension.json.
	Page       string `json:"page"`
	TeamID     string `json:"teamId,omitempty"`
	Connection string `json:"connection,omitempty"`
	// Count is how many wait, shown in the menu; 0 clears it, nil leaves it.
	Count *int `json:"count,omitempty"`
}

// PageChanged has the page ask again where it is open. Nobody is notified. 30 a
// minute for one page of one team or connection.
func (o *Office) PageChanged(ctx context.Context, c PageChange) error {
	return o.Call(ctx, "office_page_changed", c, nil)
}
