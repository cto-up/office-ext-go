package officeext

import (
	"context"
	"encoding/json"
)

// AppState is what an app shows on a card.
type AppState struct {
	// StateID is empty, and Version 0, until something is written.
	StateID string `json:"stateId"`
	App     string `json:"app"`
	Name    string `json:"name"`
	Version int64  `json:"version"`
	// CanEdit is false while the app may only be read.
	CanEdit bool `json:"canEdit"`
	// Schemas are the JSON schemas of the elements, by type.
	Schemas map[string]json.RawMessage `json:"schemas"`
	// Elements are by id; each has its "type".
	Elements map[string]json.RawMessage `json:"elements"`
	// Writers are who wrote each element last, by its id. One that is not in
	// it is nobody's word.
	Writers map[string]Writer `json:"writers"`
}

// The kinds of a Writer. Office says WriterPerson only of somebody's own
// session: anything done with a key is an agent's.
const (
	WriterPerson    = "person"
	WriterAgent     = "agent"
	WriterExtension = "extension"
	WriterGuest     = "guest"
)

// Writer is who wrote an element last, whole or in part.
type Writer struct {
	// ID is empty once they are erased. For an agent, and for an extension that
	// ran a command, it is the person it acted for.
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Op is one change of an app's elements: Put, Patch or Del.
type Op struct {
	Op      string         `json:"op"`
	ID      string         `json:"id"`
	Element any            `json:"element,omitempty"`
	Fields  map[string]any `json:"fields,omitempty"`
}

// Put writes a whole element, with its "type". id is 1 to 80 letters, digits,
// ':', '_' or '-'. The same Put twice leaves one element.
func Put(id string, element any) Op { return Op{Op: "put", ID: id, Element: element} }

// Patch sets some fields of an element, never its type. It does nothing when
// the element is gone.
func Patch(id string, fields map[string]any) Op { return Op{Op: "patch", ID: id, Fields: fields} }

// Del removes an element, if it is there.
func Del(id string) Op { return Op{Op: "del", ID: id} }

// State reads the extension's app on a card.
func (o *Office) State(ctx context.Context, cardID, app string) (AppState, error) {
	var s AppState
	err := o.Call(ctx, "office_app_get_state", map[string]any{"itemId": cardID, "app": app}, &s)
	return s, err
}

// Apply changes the extension's app on a card, and answers its new version.
// The first change puts the app on the card. Office takes 1 to 20 ops, all or
// none, 30 times in 10 seconds.
func (o *Office) Apply(ctx context.Context, cardID, app string, ops ...Op) (int64, error) {
	var out struct {
		Version int64 `json:"version"`
	}
	err := o.Call(ctx, "office_app_apply_ops", map[string]any{"itemId": cardID, "app": app, "ops": ops}, &out)
	return out.Version, err
}
