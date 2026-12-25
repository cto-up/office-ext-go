package officeext

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	publicPaths = "/public/"
	// publicPolicy is what Office's own servers send with these pages: they run
	// without the origin of their address.
	publicPolicy = "sandbox allow-forms allow-scripts allow-popups allow-popups-to-escape-sandbox allow-downloads"
)

// Publisher is needed when the manifest has service.public: people without an
// account open pages of the extension.
type Publisher interface {
	// ServePublic answers a visitor. r.URL.Path starts with the token of the
	// link, such as "/k3Jx9", and what your own page adds after it. Open the
	// token for in only: else one organization's address opens another's page.
	// A visitor is nobody: check all they send, and ask little of Office, whose
	// limits are for the whole installation.
	ServePublic(w http.ResponseWriter, r *http.Request, in Installation)
}

// Organization is how an organization shows itself to people outside.
type Organization struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	// Logo is the address of a picture, which answers 404 when there is none.
	Logo string `json:"logo"`
	// PublicAddress is where your public pages start: give people it, then the
	// token. It stays the same when your service moves.
	PublicAddress string `json:"publicAddress"`
}

// Organization asks Office. Keep the answer some minutes: a visitor should not
// cost a call.
func (o *Office) Organization(ctx context.Context) (Organization, error) {
	var who struct {
		Organization *Organization `json:"organization"`
	}
	if err := o.Call(ctx, "office_whoami", nil, &who); err != nil {
		return Organization{}, err
	}
	if who.Organization == nil {
		return Organization{}, errors.New("office_whoami: this Office is older than public pages")
	}
	return *who.Organization, nil
}

func (s *service) servePublic(w http.ResponseWriter, r *http.Request, p Publisher) {
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, publicPaths), "/")
	h := w.Header()
	h.Set("Content-Security-Policy", publicPolicy)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	if !uuidRe.MatchString(id) || rest == "" {
		publicProblem(w, http.StatusNotFound, "This page is over.")
		return
	}
	// The link is not logged: who has it opens the page.
	err := s.guard(func() error {
		record, err := s.store.Load(r.Context(), id)
		if errors.Is(err, ErrUnknownInstallation) || err == nil && record.Key == "" {
			publicProblem(w, http.StatusNotFound, "This page is over.")
			return nil
		}
		if err != nil {
			return err
		}
		http.StripPrefix(publicPaths+id, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.ServePublic(w, r, s.open(record, record.Version))
		})).ServeHTTP(w, r)
		return nil
	})
	if err != nil {
		s.log.Warn("a public page failed", "installation", id, "error", err)
		publicProblem(w, http.StatusInternalServerError, "This page could not be opened. Try again in a minute.")
	}
}

func publicProblem(w http.ResponseWriter, status int, says string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, fmt.Sprintf("<!doctype html><html lang=\"en\"><meta name=\"viewport\" content=\"width=device-width\"><title>%[1]s</title><p>%[1]s</p></html>", says))
}
