// Package officeexttest is a fake Office to test an extension's service with:
// a real HTTP server that installs it, calls it as Office does, and answers
// its calls. It does what the kit's client uses of Office: cards, their
// fields, files and panels; Answer adds the other tools.
package officeexttest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	stateDraft = "draft"
	stateOn    = "on"
	stateOff   = "off"

	maxInlineFile = 3_000_000
	uploads       = "/uploads/"
)

// Office is the fake one, for one test.
type Office struct {
	t        testing.TB
	srv      *httptest.Server
	service  string
	manifest struct {
		ID, Version, Prefix string
		For                 string
		Name                officeext.Text
		Apps                []appKey
		Pages               []page
		Service             struct{ Public struct{ Name string } }
		Provides            struct {
			Fields   []field
			Commands []command
			Things   []thing
		}
	}
	// wire sees each call to the service, for the tests of the kit.
	wire func(call string, header http.Header, body []byte, status int, answer []byte)

	mu            sync.Mutex
	down          bool
	late          time.Duration
	refused       map[string]bool
	lost          map[string]bool
	installations map[string]*Installation
	cards         []*Card
	uploads       map[string]upload
	tools         map[string]func(json.RawMessage) (any, error)
	runs          []*Run
	runsLast      time.Duration
	locales       map[string]string
	known         map[string]officeext.Person
}

// appKey is what extension.json says of an app: its key alone, or all of it.
type appKey string

func (k *appKey) UnmarshalJSON(raw []byte) error {
	if raw[0] == '"' {
		return json.Unmarshal(raw, (*string)(k))
	}
	var app struct{ Key string }
	err := json.Unmarshal(raw, &app)
	*k = appKey(app.Key)
	return err
}

type upload struct {
	card *Card
	name string
}

type options struct {
	store     officeext.Store
	logger    *slog.Logger
	providers []officeext.Provider
}

// Option changes how New runs the service.
type Option func(*options)

// WithStore runs the service on this store, such as a PostgresStore, instead
// of an empty MemoryStore.
func WithStore(s officeext.Store) Option { return func(o *options) { o.store = s } }

// WithLogger gives the service this logger. Without one its log is dropped.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// WithProviders has the service offer them for a field of type oauth, such as
// that of a fake Provider.
func WithProviders(p ...officeext.Provider) Option { return func(o *options) { o.providers = p } }

// New starts the fake Office and the service, until the test ends. manifest
// is the path of extension.json.
func New(t testing.TB, ext officeext.Extension, manifest string, opts ...Option) *Office {
	t.Helper()
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatalf("officeexttest: %v", err)
	}
	o := &Office{t: t, refused: map[string]bool{}, lost: map[string]bool{}, installations: map[string]*Installation{}, uploads: map[string]upload{}, tools: map[string]func(json.RawMessage) (any, error){}, runsLast: 15 * time.Minute, locales: map[string]string{}, known: map[string]officeext.Person{}}
	if err := json.Unmarshal(raw, &o.manifest); err != nil {
		t.Fatalf("officeexttest: %s: %v", manifest, err)
	}
	with := options{store: officeext.NewMemoryStore(), logger: slog.New(slog.DiscardHandler)}
	for _, opt := range opts {
		opt(&with)
	}
	o.srv = httptest.NewServer(http.HandlerFunc(o.serve))
	t.Cleanup(o.srv.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("officeexttest: %v", err)
	}
	o.service = "http://" + ln.Addr().String()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() {
		err := officeext.Serve(ctx, officeext.Config{
			Manifest: raw, Offices: []string{o.srv.URL}, Store: with.store, Listener: ln, Logger: with.logger, Development: true, Providers: with.providers,
		}, ext)
		_ = ln.Close()
		ended <- err
	}()
	t.Cleanup(func() {
		stop()
		if err := <-ended; err != nil {
			t.Errorf("the service: %v", err)
		}
	})
	if res, err := http.Get(o.service); err == nil {
		_ = res.Body.Close()
	} else {
		err := <-ended
		ended <- nil
		t.Fatalf("the service did not start: %v", err)
	}
	return o
}

// URL is the fake Office's address.
func (o *Office) URL() string { return o.srv.URL }

// Down has Office answer every call of the service with an error, until Up.
func (o *Office) Down() { o.set(func() { o.down = true }) }

// Up ends Down.
func (o *Office) Up() { o.set(func() { o.down = false }) }

// Late has Office wait before each answer; 0 ends it.
func (o *Office) Late(d time.Duration) { o.set(func() { o.late = d }) }

// Refuse has Office refuse what needs a level for the object, such as
// "cards", as when an administrator gave none.
func (o *Office) Refuse(object string) { o.set(func() { o.refused[object] = true }) }

// Allow ends Refuse.
func (o *Office) Allow(object string) { o.set(func() { delete(o.refused, object) }) }

// LoseAnswer has the next call of the tool do its work, and cuts the
// connection before the answer: the service cannot know that it worked.
func (o *Office) LoseAnswer(tool string) { o.set(func() { o.lost[tool] = true }) }

// Answer adds a tool, or replaces one: what fn returns is what the service's
// Call reads. An error's text is Office's refusal, such as "not_found: …".
func (o *Office) Answer(tool string, fn func(args json.RawMessage) (any, error)) {
	o.set(func() { o.tools[tool] = fn })
}

func (o *Office) set(change func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	change()
}

// Cards are those of every installation, the oldest first.
func (o *Office) Cards() []*Card {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.cards)
}

// Card is one of the fake Office's.
type Card struct {
	o     *Office
	ID    string
	owner *Installation
	card  officeext.Card
	// account is whose private board it is on, nil for a team's.
	account *Account
	files   []File
	panels  map[string]*Panel
	by      Writer
}

// File is one attached to a card.
type File struct {
	Name string
	Data []byte
}

func (c *Card) read() officeext.Card {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	return c.card
}

func (c *Card) Title() string       { return c.read().Title }
func (c *Card) Description() string { return c.read().Description }
func (c *Card) Board() string       { return c.read().Board }
func (c *Card) Status() string      { return c.read().Status }

// Owner is the id of the person the card belongs to, Service.Kind for the
// extension itself, or "" for nobody.
func (c *Card) Owner() string { return c.read().OwnerID }

// Field is a field's value as JSON gives it: a number is a float64.
func (c *Card) Field(key string) any {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	return c.card.Fields[key]
}

// ChangedBy is who the service last made or changed the card as: Service, or
// who asked, when a command did it as them.
func (c *Card) ChangedBy() Writer {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	return c.by
}

// Delete removes the card, as a person does: the service's calls about it are
// then refused with not_found.
func (c *Card) Delete() {
	c.o.set(func() { c.o.cards = slices.DeleteFunc(c.o.cards, func(x *Card) bool { return x == c }) })
}

// Files are those attached, in order.
func (c *Card) Files() []File {
	c.o.mu.Lock()
	defer c.o.mu.Unlock()
	return slices.Clone(c.files)
}

func (o *Office) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	down, late := o.down, o.late
	o.mu.Unlock()
	select {
	case <-time.After(late):
	case <-r.Context().Done():
		return
	}
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, officeext.MaxFileBytes+1))
	if err != nil {
		return
	}
	switch {
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, uploads):
		o.receive(w, strings.TrimPrefix(r.URL.Path, uploads), body)
	case r.Method == http.MethodPost && r.URL.Path == "/mcp/v1/office":
		o.mcp(w, r, body)
	case r.Method == http.MethodPost && r.URL.Path == runFiles, r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, runFiles+"/"):
		o.runFile(w, r, body)
	default:
		http.NotFound(w, r)
	}
}

func (o *Office) receive(w http.ResponseWriter, token string, body []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	u, ok := o.uploads[token]
	delete(o.uploads, token)
	if !ok {
		http.Error(w, `{"code":"not_found","message":"no such address"}`, http.StatusNotFound)
		return
	}
	u.card.files = append(u.card.files, File{u.name, body})
	w.WriteHeader(http.StatusCreated)
}

func (o *Office) mcp(w http.ResponseWriter, r *http.Request, body []byte) {
	as := o.holder(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if as.in == nil {
		http.Error(w, "invalid bearer", http.StatusUnauthorized)
		return
	}
	var call struct {
		ID     json.RawMessage `json:"id"`
		Params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &call) != nil {
		http.Error(w, "not JSON-RPC", http.StatusBadRequest)
		return
	}
	answer, err := o.tool(as, call.Params.Name, call.Params.Arguments)
	o.mu.Lock()
	lost := o.lost[call.Params.Name]
	delete(o.lost, call.Params.Name)
	o.mu.Unlock()
	if lost {
		panic(http.ErrAbortHandler)
	}
	result := map[string]any{}
	if err != nil {
		result["isError"], result["content"] = true, []any{map[string]string{"type": "text", "text": err.Error()}}
	} else {
		text, _ := json.Marshal(answer)
		result["structuredContent"], result["content"] = answer, []any{map[string]string{"type": "text", "text": string(text)}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
}

func (o *Office) holder(key string) caller {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, in := range o.installations {
		if key != "" && in.key == key {
			return caller{in: in}
		}
	}
	for _, r := range o.runs {
		if key != "" && r.pass == key && r.open() {
			return caller{in: r.in, run: r, account: r.account}
		}
	}
	return o.passOf(key)
}

var cardTools = []string{"office_get_item", "office_create_item", "office_update_item", "office_add_item_file", "office_start_item_file", "office_app_get_state", "office_app_apply_ops"}

func (o *Office) tool(as caller, name string, args json.RawMessage) (any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	in := as.in
	if as.run == nil && as.account != nil {
		if err := as.account.allows(name); err != nil {
			return nil, err
		}
	}
	if as.run != nil {
		if err := as.run.allows(name); err != nil {
			return nil, err
		}
	}
	if name == "office_whoami" {
		return map[string]any{"tenantId": "test", "tenant": "test", "extension": map[string]string{
			"installation": in.ID, "id": o.manifest.ID, "version": in.version, "state": in.state,
		}, "organization": o.organization()}, nil
	}
	if in.state != stateOn {
		return nil, fmt.Errorf("extension_not_allowed: %s: the installation is %s", name, in.state)
	}
	if name == getRun || name == finishRun {
		return o.onRun(in, name, args)
	}
	if name == pageChanged {
		return o.onPageChanged(in, args)
	}
	if name == openPass {
		return o.onPass(in, args)
	}
	if o.personal() && as.account == nil {
		return nil, fmt.Errorf("extension_not_allowed: %s: an extension for each person works with a pass only", name)
	}
	if fn := o.tools[name]; fn != nil {
		return fn(args)
	}
	if !slices.Contains(cardTools, name) {
		return nil, fmt.Errorf("the fake Office has no tool %s: add it with Answer", name)
	}
	if o.refused["cards"] {
		return nil, fmt.Errorf("action_not_allowed: cards — %s", name)
	}
	switch name {
	case "office_create_item":
		return o.create(as, args)
	case "office_app_get_state", "office_app_apply_ops":
		return o.onPanel(as, name, args)
	}
	return o.change(as, name, args)
}

func strict(args json.RawMessage, into any) error {
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return fmt.Errorf("invalid_argument: %w", err)
	}
	return nil
}

// sent tells an absent argument, which keeps a value, from a null.
func sent(args json.RawMessage, key string) bool {
	var all map[string]json.RawMessage
	_ = json.Unmarshal(args, &all)
	_, ok := all[key]
	return ok
}

func (o *Office) create(as caller, args json.RawMessage) (any, error) {
	c := &Card{o: o, ID: newID(), owner: as.in, by: as.writer()}
	if err := strict(args, &c.card); err != nil {
		return nil, err
	}
	if n := len([]rune(c.card.Title)); n == 0 || n > 200 {
		return nil, errors.New("text_too_long: title is 1 to 200 characters")
	}
	if c.card.Board == "" {
		return nil, errors.New(`invalid_argument: board must be "private" or a team id`)
	}
	if as.account != nil {
		if c.card.Board != officeext.PrivateBoard {
			return nil, errors.New("pass_not_allowed: a pass of a connection opens the person's private board only")
		}
		c.account = as.account
	}
	if as.run != nil && as.run.team != "" && c.card.Board != as.run.team {
		return nil, errors.New("pass_not_allowed: the pass of a page opens the board of its team only")
	}
	if as.account == nil && as.run != nil && c.card.Board == "private" {
		return nil, errors.New("pass_not_allowed: a run opens the boards of the extension's teams only, never a private one")
	}
	if !sent(args, "ownerId") {
		c.card.OwnerID = Service.Kind
		if as.run != nil {
			c.card.OwnerID = as.run.by.ID
		} else if as.account != nil {
			c.card.OwnerID = as.account.person
		}
	}
	fields := c.card.Fields
	c.card.Fields = nil
	var err error
	if c.card.Fields, _, err = c.give(Service, fields); err != nil {
		return nil, err
	}
	o.cards = append(o.cards, c)
	return map[string]string{"id": c.ID, "title": c.card.Title}, nil
}

func (o *Office) change(as caller, name string, args json.RawMessage) (any, error) {
	var a struct {
		ID       string           `json:"id"`
		FileName string           `json:"fileName"`
		Data     []byte           `json:"data"`
		Size     int              `json:"size"`
		IfFields officeext.Fields `json:"ifFields"`
		officeext.Card
	}
	if err := strict(args, &a); err != nil {
		return nil, err
	}
	c, err := o.cardOf(as, a.ID)
	if err != nil {
		return nil, err
	}
	switch name {
	case "office_get_item":
		fields := officeext.Fields{}
		maps.Copy(fields, c.card.Fields)
		return map[string]any{
			"id": c.ID, "title": c.card.Title, "description": c.card.Description, "status": c.card.Status, "tags": c.card.Tags,
			"dueOn": c.card.DueOn, "teamId": c.card.Board, "ownerId": c.card.OwnerID, "fields": fields,
		}, nil
	case "office_update_item":
		fields, _, err := c.give(Service, a.Fields)
		if err != nil {
			return nil, err
		}
		if err := c.holds(a.IfFields); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(args, &c.card); err != nil {
			return nil, err
		}
		if a.OwnerID == "" && sent(args, "ownerId") {
			c.card.OwnerID = ""
		}
		c.card.Fields = fields
	case "office_add_item_file":
		if len(a.Data) > maxInlineFile {
			return nil, errors.New("too_large: over 3 MB")
		}
		c.files = append(c.files, File{a.FileName, a.Data})
	case "office_start_item_file":
		if a.Size > officeext.MaxFileBytes {
			return nil, errors.New("too_large: over 25 MB")
		}
		token := newSecret()
		o.uploads[token] = upload{c, a.FileName}
		return map[string]string{"uploadUrl": o.srv.URL + uploads + token}, nil
	}
	c.by = as.writer()
	return map[string]string{"id": c.ID}, nil
}

func (o *Office) cardOf(as caller, id string) (*Card, error) {
	i := slices.IndexFunc(o.cards, func(c *Card) bool { return c.ID == id })
	if i < 0 {
		return nil, errors.New("not_found: no such card")
	}
	if c := o.cards[i]; as.account != nil || c.account != nil {
		if c.account != as.account {
			return nil, errors.New("not_found: no such card")
		}
		return c, nil
	}
	if o.cards[i].owner != as.in {
		return nil, errors.New("not_team_member: only active members of this team can open its board")
	}
	return o.cards[i], nil
}

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newID() string {
	s := newSecret()
	return s[:8] + "-" + s[8:12] + "-4" + s[13:16] + "-a" + s[17:20] + "-" + s[20:32]
}
