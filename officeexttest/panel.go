package officeexttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	officeext "github.com/cto-up/office-ext-go"
)

const maxOps = 20

var elementIDRe = regexp.MustCompile(`^[A-Za-z0-9:_-]{1,80}$`)

// Writer is who writes in a panel.
type Writer struct{ Kind, ID string }

// Service is the extension itself.
var Service = Writer{Kind: "extension"}

// Person is someone who opened the card.
func Person(id string) Writer { return Writer{"person", id} }

// Guest is somebody without an account, in a meeting.
func Guest(id string) Writer { return Writer{officeext.WriterGuest, id} }

// Agent is an AI agent.
func Agent(id string) Writer { return Writer{"agent", id} }

// Panel is an app on a card. The app's schemas are not checked: only Office
// has them.
type Panel struct {
	c        *Card
	app      string
	id       string
	version  int64
	elements map[string]map[string]any
	writers  map[string]Writer
}

// Panel is the card's app, one that extension.json names. It is empty until
// somebody writes in it.
func (c *Card) Panel(app string) *Panel {
	c.o.t.Helper()
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	p, err := c.panel(app)
	if err != nil {
		c.o.t.Fatalf("officeexttest: %v", err)
	}
	return p
}

func (c *Card) panel(app string) (*Panel, error) {
	if !slices.Contains(c.o.manifest.Apps, appKey(app)) {
		return nil, fmt.Errorf("app_not_enabled: %q is not an app of extension.json", app)
	}
	if c.panels[app] == nil {
		if c.panels == nil {
			c.panels = map[string]*Panel{}
		}
		c.panels[app] = &Panel{c: c, app: app, elements: map[string]map[string]any{}, writers: map[string]Writer{}}
	}
	return c.panels[app], nil
}

// Write changes the panel as a person or an agent does. The service is not
// told: send it the event it waits for.
func (p *Panel) Write(by Writer, ops ...officeext.Op) {
	p.c.o.t.Helper()
	p.c.o.mu.Lock()
	defer p.c.o.mu.Unlock()
	if err := p.apply(by, ops); err != nil {
		p.c.o.t.Fatalf("officeexttest: %v", err)
	}
}

// Version counts the writes.
func (p *Panel) Version() int64 {
	p.c.o.mu.Lock()
	defer p.c.o.mu.Unlock()
	return p.version
}

// Element is one of the panel's, nil when there is none.
func (p *Panel) Element(id string) map[string]any {
	p.c.o.mu.Lock()
	defer p.c.o.mu.Unlock()
	return maps.Clone(p.elements[id])
}

// Writer is who wrote the element last.
func (p *Panel) Writer(id string) Writer {
	p.c.o.mu.Lock()
	defer p.c.o.mu.Unlock()
	return p.writers[id]
}

// WrittenBy are the ids of the elements by wrote last, in order: by Service,
// for what the service wrote itself; with the ID of a person, for what it wrote
// as them in a command.
func (p *Panel) WrittenBy(by Writer) []string {
	p.c.o.mu.Lock()
	defer p.c.o.mu.Unlock()
	var ids []string
	for id, w := range p.writers {
		if w == by {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// apply is all or none.
func (p *Panel) apply(by Writer, ops []officeext.Op) error {
	if len(ops) == 0 || len(ops) > maxOps {
		return fmt.Errorf("invalid_argument: a post has 1 to %d ops", maxOps)
	}
	elements, writers := maps.Clone(p.elements), maps.Clone(p.writers)
	for i, op := range ops {
		if err := applyOne(elements, op); err != nil {
			return fmt.Errorf("invalid_argument: op %d: %w", i+1, err)
		}
		if elements[op.ID] == nil {
			delete(writers, op.ID)
		} else {
			writers[op.ID] = by
		}
	}
	if p.id == "" {
		p.id = newID()
	}
	p.elements, p.writers = elements, writers
	p.version++
	return nil
}

func applyOne(elements map[string]map[string]any, op officeext.Op) error {
	switch op.Op {
	case "put":
		// Through JSON: a test may put a struct, and a number is a float64.
		raw, err := json.Marshal(op.Element)
		if err != nil {
			return err
		}
		var el map[string]any
		if err := json.Unmarshal(raw, &el); err != nil {
			return errors.New("the element is not a JSON object")
		}
		if kind, _ := el["type"].(string); kind == "" {
			return errors.New("the element has no type")
		}
		if !elementIDRe.MatchString(op.ID) {
			return errors.New("an element id is 1 to 80 letters, digits, ':', '_' or '-'")
		}
		elements[op.ID] = el
	case "patch":
		if elements[op.ID] == nil {
			return nil
		}
		raw, err := json.Marshal(op.Fields)
		if err != nil {
			return err
		}
		el := maps.Clone(elements[op.ID])
		if err := json.Unmarshal(raw, &el); err != nil {
			return err
		}
		for _, key := range []string{"type", "author"} {
			if _, ok := op.Fields[key]; ok {
				return fmt.Errorf("a patch does not change %s", key)
			}
		}
		elements[op.ID] = el
	case "del":
		delete(elements, op.ID)
	default:
		return fmt.Errorf("%q is not an op: put, patch or del", op.Op)
	}
	return nil
}

func (o *Office) onPanel(as caller, name string, args json.RawMessage) (any, error) {
	var a struct {
		ItemID string         `json:"itemId"`
		App    string         `json:"app"`
		Ops    []officeext.Op `json:"ops"`
	}
	if err := strict(args, &a); err != nil {
		return nil, err
	}
	c, err := o.cardOf(as, a.ItemID)
	if err != nil {
		return nil, err
	}
	p, err := c.panel(a.App)
	if err != nil {
		return nil, err
	}
	if name == "office_app_apply_ops" {
		by := Service
		if as.run != nil {
			by.ID = as.run.by.ID
		}
		if err := p.apply(by, a.Ops); err != nil {
			return nil, err
		}
		return map[string]any{"id": c.ID, "version": p.version}, nil
	}
	writers := make(map[string]officeext.Writer, len(p.writers))
	for id, w := range p.writers {
		writers[id] = officeext.Writer{ID: w.ID, Kind: w.Kind}
	}
	state := map[string]any{
		"app": p.app, "name": p.app, "version": p.version, "canEdit": true,
		"schemas": map[string]any{}, "elements": p.elements, "writers": writers,
	}
	if p.id != "" {
		state["stateId"] = p.id
	}
	return state, nil
}
