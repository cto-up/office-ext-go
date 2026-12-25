package officeexttest

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	officeext "github.com/cto-up/office-ext-go"
)

// Keep is the value of a secret setting that was not typed again.
var Keep = map[string]any{"keep": true}

// Installation is the extension in the fake Office.
type Installation struct {
	o           *Office
	ID          string
	key, secret string
	state       string
	version     string
	accounts    []*Account
	picked      []pickedFile
	changes     []officeext.PageChange
}

// Answer is what the service says of settings or of a test.
type Answer struct {
	OK      bool                          `json:"ok"`
	Problem *officeext.Problem            `json:"problem"`
	Choices map[string][]officeext.Choice `json:"choices"`
	CardID  string                        `json:"itemId"`
}

// Install sets the service up, checks the settings and keeps them, as an
// administrator does. The test fails if the service refuses.
func (o *Office) Install(settings map[string]any) *Installation {
	o.t.Helper()
	return o.InstallVersion(o.manifest.Version, settings)
}

// InstallVersion is Install on an older version than that of extension.json,
// for Update to change.
func (o *Office) InstallVersion(version string, settings map[string]any) *Installation {
	o.t.Helper()
	in := o.draft(version)
	if a := in.Check(settings); !a.OK {
		o.t.Fatalf("Check refused the settings: %+v", a.Problem)
	}
	if a := in.Configure(settings); !a.OK {
		o.t.Fatalf("Configure refused the settings: %+v", a.Problem)
	}
	return in
}

// Draft is an installation set up and without settings: Check and Configure
// can then be tried with settings that are wrong.
func (o *Office) Draft() *Installation {
	o.t.Helper()
	return o.draft(o.manifest.Version)
}

func (o *Office) draft(version string) *Installation {
	o.t.Helper()
	in := &Installation{o: o, ID: newID(), state: stateDraft, version: version}
	o.set(func() { o.installations[in.ID] = in })
	in.NewKey()
	return in
}

// NewKey gives the service a new key and a new secret; the old ones are dead.
func (in *Installation) NewKey() {
	in.o.t.Helper()
	in.o.set(func() { in.key, in.secret = "key-"+newSecret(), newSecret() })
	in.expect(http.StatusNoContent, "setup", map[string]any{
		"extension": in.o.manifest.ID, "officeUrl": in.o.srv.URL, "key": in.key, "signingSecret": in.secret,
	})
}

// Check is "Test connection".
func (in *Installation) Check(settings map[string]any) Answer {
	in.o.t.Helper()
	return in.answer("check", map[string]any{"settings": orEmpty(settings)})
}

// Configure is "Install", or a setting saved. It is sent twice.
func (in *Installation) Configure(settings map[string]any) Answer {
	in.o.t.Helper()
	a := in.answer("settings", map[string]any{"settings": orEmpty(settings)})
	if a.OK {
		in.o.set(func() {
			if in.state == stateDraft {
				in.state = stateOn
			}
		})
	}
	return a
}

// Update has the installation run another version: Office sends all its
// settings, as that version has them, with Keep for a secret. It is sent
// twice. Unless the service agrees, the installation keeps its version.
func (in *Installation) Update(version string, settings map[string]any) Answer {
	in.o.t.Helper()
	a := in.answer("updated", map[string]any{"version": version, "settings": orEmpty(settings)})
	if a.OK {
		in.o.set(func() { in.version = version })
	}
	return a
}

// Version is the one the installation runs.
func (in *Installation) Version() string {
	in.o.mu.Lock()
	defer in.o.mu.Unlock()
	return in.version
}

func orEmpty(settings map[string]any) map[string]any {
	if settings == nil {
		return map[string]any{}
	}
	return settings
}

// Test is "Send a test". It is sent twice, and makes one example.
func (in *Installation) Test() Answer {
	in.o.t.Helper()
	return in.answer("test", nil)
}

// Off has an administrator turn the extension off: its key does nothing. On
// turns it on again.
func (in *Installation) Off() {
	in.o.set(func() {
		for _, r := range in.o.runs {
			if r.in == in && r.open() {
				r.end(Failed, "")
			}
		}
		in.state = stateOff
	})
	for _, a := range in.connected() {
		a.Disconnect()
	}
}
func (in *Installation) On() { in.o.set(func() { in.state = stateOn }) }

// Card is a card of a team's board, with these fields.
func (in *Installation) Card(fields officeext.Fields) *Card {
	c := &Card{o: in.o, ID: newID(), owner: in, card: officeext.Card{Title: "A card", Board: newID(), Fields: maps.Clone(fields)}}
	in.o.set(func() { in.o.cards = append(in.o.cards, c) })
	return c
}

// Remove removes an extension with keeps: its key is dead, and the service is
// told twice. What people made must still be there: see Usage.
func (in *Installation) Remove() {
	in.o.t.Helper()
	in.o.set(func() {
		delete(in.o.installations, in.ID)
		for _, a := range in.accounts {
			a.over = true
		}
	})
	in.expect(http.StatusNoContent, "removed", nil)
}

// InstallAgain installs a removed one again, with the same ID.
func (in *Installation) InstallAgain(settings map[string]any) {
	in.o.t.Helper()
	in.o.set(func() { in.state, in.accounts = stateDraft, nil; in.o.installations[in.ID] = in })
	in.NewKey()
	if a := in.Configure(settings); !a.OK {
		in.o.t.Fatalf("Configure refused the settings: %+v", a.Problem)
	}
}

// Usage is what the service counts, by its English label; empty once it erased.
func (in *Installation) Usage() map[string]int64 {
	in.o.t.Helper()
	body := in.body("usage", nil)
	status, raw := in.post("usage", deliveryOf(body), body, nil)
	out := map[string]int64{}
	if status == http.StatusNotFound && strings.Contains(string(raw), "unknown_installation") {
		return out
	}
	var a struct {
		Lines []officeext.Count `json:"lines"`
	}
	if err := json.Unmarshal(raw, &a); err != nil || status != http.StatusOK {
		in.o.t.Fatalf("usage answered %d %s", status, raw)
	}
	for _, c := range a.Lines {
		out[c.Label["en"]] = c.N
	}
	return out
}

// Erase removes the installation: its key is dead, and the service is told
// twice. The test fails unless it holds nothing after the first.
func (in *Installation) Erase() {
	in.o.t.Helper()
	in.o.set(func() {
		delete(in.o.installations, in.ID)
		for _, a := range in.accounts {
			a.over = true
		}
	})
	body := in.body("erase", nil)
	if status, raw := in.post("erase", deliveryOf(body), body, nil); status != http.StatusNoContent {
		in.o.t.Fatalf("erase answered %d %s, not 204", status, raw)
	}
	if status, raw := in.post("erase", deliveryOf(body), body, nil); status != http.StatusNotFound || !strings.Contains(string(raw), "unknown_installation") {
		in.o.t.Errorf("a second erase answered %d %s, not 404 unknown_installation", status, raw)
	}
}

// Delivery is an event sent to the service.
type Delivery struct {
	in     *Installation
	name   string
	body   []byte
	id     string
	Status int
}

// Accepted says whether Office would not send it again.
func (d *Delivery) Accepted() bool { return d.Status/100 == 2 }

// Event sends an event, and sends it a second time when the service accepted
// it. A handler that failed answers 500: Again is Office's next try.
func (in *Installation) Event(name string, data map[string]any) *Delivery {
	in.o.t.Helper()
	d := in.event(name, data)
	d.Again()
	if d.Accepted() {
		if d.Again(); !d.Accepted() {
			in.o.t.Errorf("the event was accepted, then answered %d the second time", d.Status)
		}
	}
	return d
}

func (in *Installation) event(name string, data map[string]any) *Delivery {
	body := maps.Clone(data)
	if body == nil {
		body = map[string]any{}
	}
	if _, ok := body["url"]; !ok {
		body["url"] = in.o.srv.URL
	}
	id := newID()
	raw, err := json.Marshal(map[string]any{
		"delivery": id, "installation": in.ID, "version": in.Version(),
		"event": name, "occurredAt": time.Now().UTC(), "tenant": "test", "data": body,
	})
	if err != nil {
		in.o.t.Fatalf("officeexttest: %v", err)
	}
	return &Delivery{in: in, name: name, body: raw, id: id}
}

// Again sends the same delivery once more, and answers its status.
func (d *Delivery) Again() int {
	d.in.o.t.Helper()
	d.Status, _ = d.in.post("events", d.id, d.body, http.Header{"Office-Event": {d.name}})
	return d.Status
}

func (in *Installation) answer(call string, more map[string]any) Answer {
	in.o.t.Helper()
	raw := in.expect(http.StatusOK, call, more)
	var a Answer
	if err := json.Unmarshal(raw, &a); err != nil {
		in.o.t.Fatalf("%s answered %s", call, raw)
	}
	return a
}

// expect sends a call, and all but a check a second time.
func (in *Installation) expect(status int, call string, more map[string]any) []byte {
	in.o.t.Helper()
	body := in.body(call, more)
	got, raw := in.post(call, deliveryOf(body), body, nil)
	if got != status {
		in.o.t.Fatalf("%s answered %d %s, not %d", call, got, raw, status)
	}
	if slices.Contains([]string{"check", "connect-check", "sign-in", "sign-in-state"}, call) {
		return raw
	}
	if again, second := in.post(call, deliveryOf(body), body, nil); again != got || !bytes.Equal(raw, second) {
		in.o.t.Errorf("%s answered %d %s the first time and %d %s the second", call, got, raw, again, second)
	}
	return raw
}

func (in *Installation) body(call string, more map[string]any) []byte {
	in.o.t.Helper()
	all := map[string]any{"call": call, "delivery": newID(), "sentAt": time.Now().UTC(), "installation": in.ID, "version": in.Version()}
	maps.Copy(all, more)
	raw, err := json.Marshal(all)
	if err != nil {
		in.o.t.Fatalf("officeexttest: %v", err)
	}
	return raw
}

func deliveryOf(body []byte) string {
	var b struct{ Delivery string }
	_ = json.Unmarshal(body, &b)
	return b.Delivery
}

func (in *Installation) post(call, delivery string, body []byte, more http.Header) (int, []byte) {
	in.o.t.Helper()
	req, err := http.NewRequest(http.MethodPost, in.o.service+"/"+call, bytes.NewReader(body))
	if err != nil {
		in.o.t.Fatalf("officeexttest: %v", err)
	}
	maps.Copy(req.Header, more)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Office-Installation", in.ID)
	req.Header.Set("Office-Delivery", delivery)
	req.Header.Set("Idempotency-Key", delivery)
	req.Header.Set("Office-Signature", officeext.Sign(in.secret, body))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		in.o.t.Fatalf("%s: the service did not answer: %v", call, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		in.o.t.Fatalf("%s: %v", call, err)
	}
	if in.o.wire != nil {
		in.o.wire(call, req.Header, body, res.StatusCode, raw)
	}
	return res.StatusCode, raw
}

// EraseOne is the test of every service that keeps data: two installations hold
// some, one is erased, and nothing of the other is missing. held counts what the
// service has of an installation, in its own tables.
func EraseOne(t testing.TB, first, second *Installation, held func(*Installation) int) {
	t.Helper()
	mine, theirs := held(first), held(second)
	if mine == 0 || theirs == 0 {
		t.Fatalf("give both something to hold: the first has %d, the second %d", mine, theirs)
	}
	first.Erase()
	if left := held(first); left != 0 {
		t.Errorf("%d of %d are left of the one erased", left, mine)
	}
	if left := held(second); left != theirs {
		t.Errorf("the other installation had %d and has %d: is the installation in every WHERE?", theirs, left)
	}
}
