package officeext

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

var (
	prefixRe  = regexp.MustCompile(`^([a-z][a-z0-9]{1,7}|x)_[a-z][a-z0-9]{1,9}$`)
	versionRe = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$`)
)

const maxExtensionID = 100

// manifest is what the kit reads of extension.json. Office checks the rest.
type manifest struct {
	ID      string `json:"id"`
	Prefix  string `json:"prefix"`
	Version string `json:"version"`
	For     string `json:"for"`
	Service *struct {
		Events []string `json:"events"`
		Keeps  bool     `json:"keeps"`
		Public *struct {
			Name string `json:"name"`
		} `json:"public"`
	} `json:"service"`
	Provides struct {
		Commands []struct {
			Key string `json:"key"`
			// Opens is set on one that opens a page: Office never sends it.
			Opens *struct{} `json:"opens"`
		} `json:"commands"`
	} `json:"provides"`
}

// commands are the keys of those that need a function.
func (m manifest) commands() (keys []string) {
	for _, c := range m.Provides.Commands {
		if c.Opens == nil {
			keys = append(keys, c.Key)
		}
	}
	return keys
}

func parseManifest(raw []byte) (manifest, error) {
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("the manifest is not valid JSON: %w", err)
	}
	switch {
	case m.ID == "" || len(m.ID) > maxExtensionID:
		return m, errors.New("the manifest's id is missing or too long")
	case !prefixRe.MatchString(m.Prefix):
		return m, errors.New("the manifest's prefix is not <provider>_<name>, such as acme_mail")
	case m.Service == nil:
		return m, errors.New("the manifest has no service")
	}
	return m, nil
}

// ability is a part of the manifest that needs a method of the service. A new
// optional interface is one more line here.
type ability struct {
	what, method string
	asked        func(manifest) bool
	has          func(Extension) bool
}

var abilities = []ability{
	{"events", "Event", func(m manifest) bool { return len(m.Service.Events) > 0 }, is[EventHandler]},
	{"commands", "Commands", func(m manifest) bool { return len(m.commands()) > 0 }, is[Commander]},
	{"accounts", "Connect", func(m manifest) bool { return m.For == "person" }, is[Connector]},
	{"keeps", "Removed", func(m manifest) bool { return m.Service.Keeps }, is[Keeper]},
	{"public pages", "ServePublic", func(m manifest) bool { return m.Service.Public != nil }, is[Publisher]},
}

func is[T any](ext Extension) bool { _, ok := ext.(T); return ok }

func (m manifest) check(ext Extension) error {
	for _, a := range abilities {
		if a.asked(m) && !a.has(ext) {
			return fmt.Errorf("the manifest has %s, and %s is missing", a.what, a.method)
		}
	}
	for _, key := range m.commands() {
		if commandsOf(ext)[key] == nil {
			return fmt.Errorf("the manifest has the command %q, and Commands has no function for it", key)
		}
	}
	return nil
}
