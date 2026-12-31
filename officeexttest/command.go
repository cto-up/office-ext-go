package officeexttest

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	officeext "github.com/cto-up/office-ext-go"
)

const (
	getRun    = "office_get_command_run"
	finishRun = "office_finish_command_run"

	maxSentence = 300

	// What a Run came to.
	Done     = "done"
	Failed   = "failed"
	NoAnswer = "no_answer"
)

// passTools are all a pass opens in Office.
var passTools = []string{
	"office_list_boards", "office_list_board_columns", "office_list_items", "office_get_item", "office_list_item_tags",
	"office_create_item", "office_update_item", "office_move_item", "office_delete_item",
	"office_set_item_related_pages", "office_add_item_file",
	"office_app_get_state", "office_app_apply_ops",
}

// command is one of the manifest's provides.commands.
type command struct {
	Key, Effect, On string
	For             []string
	Who             bool
	Opens           *struct{}
}

// Run is a command somebody asked for.
type Run struct {
	in      *Installation
	id      string
	by      Writer
	account *Account
	onPage  bool
	team    string
	meeting string
	card    *Card
	command command
	input   json.RawMessage
	pass    string
	expires time.Time
	over    chan struct{}

	status, sentence string
	data             json.RawMessage
	given            []File
}

// RunsLast is how long a run is waited for from now on: 15 minutes, as in
// Office, unless a test says less.
func (o *Office) RunsLast(d time.Duration) { o.set(func() { o.runsLast = d }) }

// Speaks says which language a person reads, "en" or "fr". Without it Office
// does not know, and says "en".
func (o *Office) Speaks(person, locale string) { o.set(func() { o.locales[person] = locale }) }

// Knows says the name and email address of a person, or the name a guest typed,
// for a command with "who": true. Without it their name is their id.
func (o *Office) Knows(id, name, email string) {
	o.set(func() { o.known[id] = officeext.Person{Name: name, Email: email} })
}

// Run has a person ask for a command on a card, nil for one that is on no card,
// with what they filled in, and waits for what they are told. The service is told of the run twice, by two
// deliveries.
func (in *Installation) Run(by Writer, c *Card, key string, input map[string]any) *Run {
	in.o.t.Helper()
	r := in.Start(by, c, key, input)
	r.Wait()
	return r
}

// Start is Run without the wait, for what happens meanwhile.
func (in *Installation) Start(by Writer, c *Card, key string, input map[string]any) *Run {
	in.o.t.Helper()
	return in.start(&Run{by: by, card: c}, key, input)
}

// RunOnPage is Run from a page of the extension, open for a team; team is
// empty for an extension with "for": "person".
func (in *Installation) RunOnPage(by Writer, team, key string, input map[string]any) *Run {
	in.o.t.Helper()
	if (team == "") != in.o.personal() {
		in.o.t.Fatal(`officeexttest: a page is open for one team, and for none with "for": "person"`)
	}
	r := in.start(&Run{by: by, team: team, onPage: true}, key, input)
	r.Wait()
	return r
}

// RunInMeeting is Run from the extension's panel in a meeting, by a Person or a
// Guest. team is the meeting's, empty when it has none, or when the extension
// or the person is not in it; a guest is in no team.
func (in *Installation) RunInMeeting(by Writer, meeting, team, key string, input map[string]any) *Run {
	in.o.t.Helper()
	if i := slices.IndexFunc(in.o.manifest.Provides.Commands, func(c command) bool { return c.Key == key }); i >= 0 {
		c, guest := in.o.manifest.Provides.Commands[i], by.Kind == officeext.WriterGuest
		if c.Effect == "delete" || by.Kind == agentKind || guest && !slices.Contains(c.For, "guests") || !guest && len(c.For) > 0 && !slices.Contains(c.For, "people") {
			in.o.t.Fatalf("officeexttest: a panel in a meeting does not run %q for %s: see its effect and for in extension.json", key, by.Kind)
		}
		if guest {
			team = ""
		}
	}
	r := in.start(&Run{by: by, team: team, meeting: meeting, onPage: true}, key, input)
	r.Wait()
	return r
}

func (in *Installation) start(r *Run, key string, input map[string]any) *Run {
	in.o.t.Helper()
	i := slices.IndexFunc(in.o.manifest.Provides.Commands, func(c command) bool { return c.Key == key })
	if i < 0 {
		in.o.t.Fatalf("officeexttest: %q is not in provides.commands of extension.json", key)
	}
	if in.o.manifest.Provides.Commands[i].Opens != nil {
		in.o.t.Fatalf("officeexttest: %q opens a page: Office does not send it to the service", key)
	}
	if r.card == nil && in.o.manifest.Provides.Commands[i].On == "card" {
		in.o.t.Fatalf("officeexttest: %q is for a card", key)
	}
	r.account = in.accountFor(r.by, r.card)
	raw, err := json.Marshal(orEmpty(input))
	if err != nil {
		in.o.t.Fatalf("officeexttest: %v", err)
	}
	r.in, r.id, r.command, r.input, r.over = in, newID(), in.o.manifest.Provides.Commands[i], raw, make(chan struct{})
	in.o.set(func() {
		r.expires = time.Now().Add(in.o.runsLast)
		in.o.runs = append(in.o.runs, r)
	})
	r.Tell()
	r.Tell()
	return r
}

// Tell sends command.run once more, as a delivery of its own.
func (r *Run) Tell() *Delivery {
	r.in.o.t.Helper()
	data := map[string]any{"id": r.id, "runId": r.id, "command": r.command.Key}
	if r.account == nil && !r.onPage {
		data["by"] = map[string]string{"id": r.by.ID, "kind": r.by.Kind}
	}
	d := r.in.event("command.run", r.onCard(data))
	d.Again()
	return d
}

func (r *Run) onCard(m map[string]any) map[string]any {
	if r.team != "" {
		m["teamId"] = r.team
	}
	if r.card != nil {
		m["itemId"] = r.card.ID
	}
	return m
}

func (r *Run) maxData() int {
	if r.onPage {
		return officeext.MaxPageData
	}
	return officeext.MaxData
}

// Wait waits until the service has said how it went, or the run's time passed.
func (r *Run) Wait() {
	select {
	case <-r.over:
	case <-time.After(time.Until(r.expires)):
	}
}

// Status is Done, Failed, or NoAnswer once its time passed; empty until then.
func (r *Run) Status() string {
	r.in.o.mu.Lock()
	defer r.in.o.mu.Unlock()
	if r.status == "" && !time.Now().Before(r.expires) {
		return NoAnswer
	}
	return r.status
}

// Sentence is what the person reads.
func (r *Run) Sentence() string {
	r.in.o.mu.Lock()
	defer r.in.o.mu.Unlock()
	return r.sentence
}

// Data is what the command gave with Run.SetData, nil when it gave nothing.
func (r *Run) Data() json.RawMessage {
	r.in.o.mu.Lock()
	defer r.in.o.mu.Unlock()
	return r.data
}

func (r *Run) open() bool {
	return r.status == "" && time.Now().Before(r.expires) && r.in.state == stateOn && (r.account == nil || !r.account.over) && r.in.o.installations[r.in.ID] == r.in
}

func (r *Run) end(status, sentence string) {
	r.status, r.sentence = status, sentence
	close(r.over)
}

// onRun is what the extension's own key does with its runs.
func (o *Office) onRun(in *Installation, name string, args json.RawMessage) (any, error) {
	var a struct {
		RunID   string          `json:"runId"`
		OK      *bool           `json:"ok"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := strict(args, &a); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(o.runs, func(r *Run) bool { return r.id == a.RunID && r.in == in })
	if i < 0 {
		return nil, errors.New("not_found: run not found")
	}
	r := o.runs[i]
	if name == finishRun {
		if n := utf8.RuneCountInString(strings.TrimSpace(a.Message)); n == 0 || n > maxSentence || a.OK == nil {
			return nil, fmt.Errorf("text_too_long: message is %d characters, not 1 to %d, or ok is missing", n, maxSentence)
		}
		if len(a.Data) > r.maxData() || len(a.Data) > 0 && a.Data[0] != '{' {
			return nil, fmt.Errorf("too_large: data is %d bytes, over %d, or no object", len(a.Data), r.maxData())
		}
	}
	if !r.open() {
		return nil, errors.New("run_over: this run is over: it was finished, stopped, or 15 minutes passed; nothing was changed")
	}
	if name == finishRun {
		status := Failed
		if *a.OK {
			status = Done
		}
		r.data = a.Data
		r.end(status, strings.TrimSpace(a.Message))
		return map[string]any{"runId": r.id, "finished": true}, nil
	}
	by := map[string]any{"id": r.by.ID, "kind": r.by.Kind, "locale": cmp.Or(o.locales[r.by.ID], "en")}
	out := map[string]any{"command": r.command.Key, "input": r.input, "by": by, "expiresAt": r.expires.UTC()}
	if r.account != nil {
		out["connection"] = r.account.ID
		if r.by.Kind == agentKind {
			by["id"], by["name"] = "vera", AgentName
		}
	}
	if r.command.Who && r.by.Kind != agentKind {
		p := o.known[r.by.ID]
		by["person"] = map[string]string{"name": cmp.Or(p.Name, r.by.ID), "email": p.Email}
	}
	if r.meeting != "" {
		out["meetingId"] = r.meeting
	}
	if r.meeting == "" || r.team != "" {
		r.pass = "offp_" + newSecret()
		out["pass"] = r.pass
	}
	if r.onPage {
		out["onPage"] = true
	}
	return r.onCard(out), nil
}

// allows holds the pass to cards, and to what the command declares.
func (r *Run) allows(name string) error {
	reads := strings.HasPrefix(name, "office_get_") || strings.HasPrefix(name, "office_list_") || name == "office_app_get_state"
	deletes := name == "office_delete_item"
	switch effect := r.command.Effect; {
	case !slices.Contains(passTools, name), r.in.o.refused["cards"], !reads && effect == "read", deletes && effect != "delete":
		return fmt.Errorf("pass_not_allowed: %s: the pass of a run opens cards only, at most as the command says and as an admin allowed. Use the extension's own key for the rest.", name)
	}
	return nil
}

// caller is who a call of the service acts as: the extension, or, with the
// pass of a run, who asked for it; with that of a connection, its person.
type caller struct {
	in      *Installation
	run     *Run
	account *Account
}

func (c caller) writer() Writer {
	if c.run != nil {
		return c.run.by
	}
	if c.account != nil {
		return Person(c.account.person)
	}
	return Service
}
