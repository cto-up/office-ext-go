// Package officeext is the half every Office extension's service would write
// again: it receives the key, checks signatures, runs each event once, calls
// Office and forgets an installation. The calls are those of
// contract/v1/openapi.yaml.
package officeext

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// Extension is what every service has: Office needs it to install and remove
// it. The other interfaces of this package are found by type.
type Extension interface {
	// Check tries the settings and keeps nothing. in.Settings are those kept
	// until now, none before the first Configure.
	Check(ctx context.Context, in Installation, settings json.RawMessage) (CheckResult, error)
	// Configure starts working with the settings. The kit keeps them once it
	// returns nil, and gives them back as in.Settings. It is also called when
	// the installation is about to run another version of the manifest, newer or
	// older: in.Version is that one, and settings are those it has. After a
	// Problem the installation goes on with its version and its settings.
	Configure(ctx context.Context, in Installation, settings json.RawMessage) error
	// Erase deletes all the service holds of the installation. It is called
	// again after a failure, and must not call Office: the key is dead.
	Erase(ctx context.Context, in Installation) error
}

// EventHandler is needed when the manifest names events.
type EventHandler interface {
	// Event returns nil for an event it does not know. An error has Office
	// send the event again, later.
	Event(ctx context.Context, in Installation, e Event) error
}

// Keeper is needed when the manifest has keeps: the service holds people's
// work, which a removal leaves there.
type Keeper interface {
	// Removed stops working for the installation: close its public pages, and
	// delete nothing people made. The kit deletes the key, the settings, the
	// sign-ins and the accounts after it. Installed again, the installation has
	// the same ID, and Configure is called. It must not call Office.
	Removed(ctx context.Context, in Installation) error
	// Usage counts what people made in the installation, also once removed: 3
	// counts at most, within 5 seconds.
	Usage(ctx context.Context, in Installation) ([]Count, error)
}

// Count is how many of one thing there are. Label is read after the number,
// such as "forms", 60 characters at most.
type Count struct {
	Label Text  `json:"label"`
	N     int64 `json:"count"`
}

// Tester answers "Send a test".
type Tester interface {
	Test(ctx context.Context, in Installation) (TestResult, error)
}

// Worker has work nobody asks for, such as watching a mailbox. Work starts
// with the service and ends when ctx does; an error stops the service.
type Worker interface {
	Work(ctx context.Context, all *Installations) error
}

// Installation is one organization's copy of the extension.
type Installation struct {
	ID string
	// Version is that of the manifest this installation runs: organizations
	// update at different times.
	Version   string
	OfficeURL string
	// Settings hold passwords: they are left out when an Installation is
	// printed, logged or marshaled.
	Settings json.RawMessage `json:"-"`
	// Office is called as the extension.
	Office *Office `json:"-"`

	signIns *signIns
}

// Setting is a text setting, or "" when it is not set or not a text.
func (in Installation) Setting(key string) string { return textIn(in.Settings, key) }

func textIn(settings json.RawMessage, key string) string {
	var all map[string]json.RawMessage
	var text string
	if json.Unmarshal(settings, &all) != nil || json.Unmarshal(all[key], &text) != nil {
		return ""
	}
	return text
}

// Format keeps the settings out of a print.
func (in Installation) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "installation "+in.ID) }

// LogValue keeps the settings out of a log.
func (in Installation) LogValue() slog.Value { return slog.StringValue(in.ID) }

// CheckResult may offer choices, by setting: the folders of a mailbox. They
// are sent with a Problem too.
type CheckResult struct {
	Choices map[string][]Choice
}

// Choice is a value for a setting, 200 characters at most. Label is what the
// administrator reads, the value when empty.
type Choice struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// TestResult names the card the example made, for Office to link to.
type TestResult struct {
	CardID string
}

// Text is a text by language, two letters. "en" is always there.
type Text map[string]string

// In is the text in a language, else in English.
func (t Text) In(locale string) string { return cmp.Or(t[locale], t["en"]) }

// Problem is the error Check, Configure, Test and a Command return for something
// who asked can correct. Any other error is logged, and Office only says
// that the service failed.
type Problem struct {
	// Field is the setting to correct, if one is.
	Field   string `json:"field,omitempty"`
	Message Text   `json:"message"`
}

func (p Problem) Error() string { return p.Message["en"] }

// Event says that something happened, with ids only: read the rest from Office.
type Event struct {
	// Delivery is the same each time Office sends this event.
	Delivery   string
	Name       string
	OccurredAt time.Time
	// Tenant is the organization.
	Tenant string
	Data   EventData
	// Raw is all of data, with what this version of the kit does not know.
	Raw json.RawMessage
}

// EventData holds the ids the event has; the others are empty.
type EventData struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	TeamID     string `json:"teamId"`
	OwnerID    string `json:"ownerId"`
	NotebookID string `json:"notebookId"`
	KindID     string `json:"kindId"`
	PageID     string `json:"pageId"`
	// ItemID is the card of app.changed and item.fields_changed, as ID.
	ItemID string `json:"itemId"`
	// App, StateID and Elements are of app.changed. Without Elements, more
	// changed than the event names: read them all.
	App      string   `json:"app"`
	StateID  string   `json:"stateId"`
	Elements []string `json:"elements"`
	// Fields are the keys of your fields that changed, of item.fields_changed.
	Fields []string `json:"fields"`
	// Changed is what of the card changed, of item.changed: due_on, owner, tags,
	// title or type.
	Changed []string `json:"changed"`
}
