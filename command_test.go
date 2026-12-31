package officeext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testRun  = "0199b7c2-aaaa-7c3b-9a10-2f4e8d7c6b5a"
	testPass = "offp_pass-that-must-not-leak"
)

type doer struct {
	bare
	do  Command
	ran atomic.Int32
}

func (d *doer) Commands() map[string]Command {
	return map[string]Command{"acme_mail_ask": func(ctx context.Context, in Installation, run Run) (string, error) {
		d.ran.Add(1)
		return d.do(ctx, in, run)
	}}
}

// runsOffice is an Office with one run. answer may take a call over.
type runsOffice struct {
	mu      sync.Mutex
	expires time.Time
	command string
	locale  string
	noCard  bool
	answer  func(n int, tool, bearer string, w http.ResponseWriter) bool
	calls   []string
	said    []string
	data    []string
}

func (o *runsOffice) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var call struct {
		Params struct {
			Name      string
			Arguments struct {
				RunID, Message string
				OK             bool
				Data           json.RawMessage
			}
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&call)
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	o.mu.Lock()
	defer o.mu.Unlock()
	tool, a := call.Params.Name, call.Params.Arguments
	o.calls = append(o.calls, tool+" "+bearer)
	if tool == "office_finish_command_run" {
		o.said = append(o.said, fmt.Sprintf("%s %v %s", a.RunID, a.OK, a.Message))
		o.data = append(o.data, string(a.Data))
	}
	if o.answer != nil && o.answer(len(o.calls), tool, bearer, w) {
		return
	}
	card, locale := `"itemId":"card-1",`, ""
	if o.noCard {
		card = ""
	}
	if o.locale != "" {
		locale = fmt.Sprintf(`,"locale":%q`, o.locale)
	}
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"structuredContent":{"command":%q,"input":{"why":"typed-in"},`+card+`"by":{"id":"ana","kind":"person"`+locale+`},"pass":%q,"expiresAt":%q}}}`,
		o.command, testPass, o.expires.Format(time.RFC3339Nano))
}

func refusing(w http.ResponseWriter, text string) bool {
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"isError":true,"content":[{"type":"text","text":%q}]}}`, text)
	return true
}

func down(w http.ResponseWriter) bool {
	w.WriteHeader(http.StatusServiceUnavailable)
	return true
}

func (o *runsOffice) heard() (calls int, said []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.calls), append([]string(nil), o.said...)
}

func runRig(t *testing.T, do Command) (rig, *doer, *runsOffice) {
	t.Helper()
	office := &runsOffice{expires: time.Now().Add(15 * time.Minute), command: "acme_mail_ask"}
	srv := httptest.NewServer(office)
	t.Cleanup(srv.Close)
	ext := &doer{do: do}
	r := newRig(t, ext)
	r.limits.sayAgain = []time.Duration{time.Millisecond, time.Millisecond}
	if err := r.store.Save(t.Context(), Record{ID: testInstallation, Version: "1.0.0", OfficeURL: srv.URL, Key: testKey, SigningSecret: testSecret}); err != nil {
		t.Fatal(err)
	}
	return r, ext, office
}

func runEvent(change ...string) sent {
	return callOf("events", append([]string{`"item.done"`, `"command.run"`, `"id":"7"`, fmt.Sprintf(`"id":%q,"runId":%q`, testRun, testRun)}, change...)...)
}

// another is the same run, told by another delivery.
func another() sent {
	other := strings.TrimSuffix(testDelivery, "a") + "b"
	c := runEvent(testDelivery, other)
	c.delivery = other
	return c
}

func saidOnce(t *testing.T, o *runsOffice, want string) {
	t.Helper()
	if _, said := o.heard(); len(said) != 1 || said[0] != testRun+" "+want {
		t.Errorf("Office heard %q, want %q once", said, want)
	}
}

func TestACommandIsDoneOnceAndSaidOnce(t *testing.T) {
	entered, leave := make(chan Run, 1), make(chan struct{})
	r, ext, office := runRig(t, func(ctx context.Context, in Installation, run Run) (string, error) {
		entered <- run
		<-leave
		return " Sent to Ana. ", errors.Join(in.Office.Call(ctx, "as_itself", nil, nil), run.AsPerson.Call(ctx, "as_person", nil, nil))
	})
	if w := r.send(runEvent()); w.Code != 204 {
		t.Fatal(w.Code, w.Body)
	}
	run := <-entered
	if run.ID != testRun || run.Command != "acme_mail_ask" || run.By != (Writer{ID: "ana", Kind: WriterPerson}) || run.Locale != "en" || run.CardID != "card-1" || string(run.Input) != `{"why":"typed-in"}` {
		t.Errorf("got %#v %s", run.By, run.Input)
	}
	for _, c := range []sent{runEvent(), another()} {
		if w := r.send(c); w.Code != 204 {
			t.Errorf("told again while at work: %d", w.Code)
		}
	}
	close(leave)
	r.running.Wait()
	if w := r.send(another()); w.Code != 204 || ext.ran.Load() != 1 {
		t.Errorf("later: %d, ran %d times", w.Code, ext.ran.Load())
	}
	saidOnce(t, office, "true  Sent to Ana. ")
	want := []string{"office_get_command_run " + testKey, "as_itself " + testKey, "as_person " + testPass, "office_finish_command_run " + testKey}
	if strings.Join(office.calls, ",") != strings.Join(want, ",") {
		t.Errorf("the calls were %q, want %q", office.calls, want)
	}
}

func TestARunIsKeptForThirtyDays(t *testing.T) {
	r, ext, office := runRig(t, func(context.Context, Installation, Run) (string, error) { return "Sent.", nil })
	office.expires = time.Now().Add(60 * 24 * time.Hour)
	store := r.store.(*MemoryStore)
	began := time.Now()
	for i, want := range []int32{1, 1, 2} {
		at := began.Add([]time.Duration{0, 30 * 24 * time.Hour, 30*24*time.Hour + 1}[i])
		store.now = func() time.Time { return at }
		r.send(runEvent())
		r.running.Wait()
		if got := ext.ran.Load(); got != want {
			t.Errorf("%s later: ran %d times, want %d", at.Sub(began), got, want)
		}
	}
}

func TestWhatAPersonReadsOfARunThatWentWrong(t *testing.T) {
	long := strings.Repeat("é", 301)
	for name, c := range map[string]struct {
		do     Command
		want   string
		logged string
	}{
		"a Problem": {func(context.Context, Installation, Run) (string, error) {
			return "", Problem{Message: Text{"en": "Choose a folder."}}
		}, "false Choose a folder.", ""},
		"an error": {func(context.Context, Installation, Run) (string, error) { return "half", errors.New("imap: detail") }, "false " + saidFailed["en"], "imap: detail"},
		"a panic":  {func(context.Context, Installation, Run) (string, error) { panic("text of a panic") }, "false " + saidFailed["en"], "panic: string"},
		"the card changed": {func(context.Context, Installation, Run) (string, error) {
			return "", fmt.Errorf("a: %w", ErrFieldsChanged)
		}, "false " + saidChanged["en"], "wrong"},
		"another's card": {func(context.Context, Installation, Run) (string, error) {
			return "", &OfficeError{Code: "not_found", Message: "not_found: x"}
		}, "false " + saidFailed["en"], "not_found: x"},
		"a Problem too long": {func(context.Context, Installation, Run) (string, error) {
			return "", Problem{Message: Text{"en": long}}
		}, "false " + saidFailed["en"], "1 to 300"},
		"no sentence": {func(context.Context, Installation, Run) (string, error) { return " ", nil }, "true " + saidDone["en"], "0 characters"},
		"one of 300":  {func(context.Context, Installation, Run) (string, error) { return long[2:], nil }, "true " + long[2:], ""},
		"one of 301":  {func(context.Context, Installation, Run) (string, error) { return long, nil }, "true " + saidDone["en"], "301 characters"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, office := runRig(t, c.do)
			if w := r.send(runEvent()); w.Code != 204 {
				t.Fatal(w.Code)
			}
			r.running.Wait()
			saidOnce(t, office, c.want)
			if log := r.log.String(); !strings.Contains(log, c.logged) || c.logged == "" && strings.Contains(log, "ERROR") || strings.Contains(log, "text of a panic") {
				t.Errorf("logged %s", log)
			}
		})
	}
}

func TestWhoAskedReadsItInTheirLanguage(t *testing.T) {
	returns := func(sentence string, err error) Command {
		return func(context.Context, Installation, Run) (string, error) { return sentence, err }
	}
	both := Problem{Message: Text{"en": "Choose.", "fr": "Choisissez."}}
	for name, c := range map[string]struct {
		do     Command
		locale string
		noCard bool
		want   string
	}{
		"its own sentence": {func(_ context.Context, _ Installation, run Run) (string, error) {
			return Text{"en": "Sent.", "fr": "Envoyé."}.In(run.Locale), nil
		}, "fr", false, "true Envoyé."},
		"a Problem":                     {returns("", both), "fr", false, "false Choisissez."},
		"a Problem, in English":         {returns("", both), "en", false, "false Choose."},
		"a Problem in English only":     {returns("", Problem{Message: Text{"en": "Choose."}}), "fr", false, "false Choose."},
		"an error":                      {returns("", errors.New("x")), "fr", false, "false Cela n'a pas marché. Regardez la carte avant de redemander."},
		"the card changed":              {returns("", ErrFieldsChanged), "fr", false, "false La carte a changé entre-temps. Regardez-la, puis redemandez."},
		"no sentence":                   {returns("", nil), "fr", false, "true C'est fait."},
		"a language the kit has not":    {returns("", nil), "de", false, "true Done."},
		"an error, on no card":          {returns("", errors.New("x")), "fr", true, "false Cela n'a pas marché. Vérifiez ce qui a été fait avant de redemander."},
		"an error, on no card, English": {returns("", errors.New("x")), "", true, "false It did not work. Check what was done before you ask again."},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, office := runRig(t, c.do)
			office.locale, office.noCard = c.locale, c.noCard
			r.send(runEvent())
			r.running.Wait()
			saidOnce(t, office, c.want)
		})
	}
	for _, said := range []Text{saidDone, saidFailed, saidStopped, saidChanged, saidNoCommand, saidFailedAnywhere, saidStoppedAnywhere} {
		if said["fr"] == "" || said["en"] == "" {
			t.Errorf("%v is not in both languages", said)
		}
	}
}

func TestTheDataOfARun(t *testing.T) {
	object := func(size int) map[string]string {
		return map[string]string{"a": strings.Repeat("x", size-len(`{"a":""}`))}
	}
	var refused error
	for name, c := range map[string]struct {
		do   Command
		want int
	}{
		"none": {func(context.Context, Installation, Run) (string, error) { return "Read.", nil }, 0},
		"at the limit": {func(_ context.Context, _ Installation, run Run) (string, error) {
			return "Read.", errors.Join(run.SetData(object(9)), run.SetData(object(MaxData)))
		}, MaxData},
		"over it": {func(_ context.Context, _ Installation, run Run) (string, error) {
			refused = run.SetData(object(MaxData + 1))
			return "Read.", nil
		}, 0},
		"of a command that failed": {func(_ context.Context, _ Installation, run Run) (string, error) {
			return "", errors.Join(run.SetData(object(9)), errors.New("x"))
		}, 0},
	} {
		r, _, office := runRig(t, c.do)
		r.send(runEvent())
		r.running.Wait()
		if len(office.data) != 1 || len(office.data[0]) != c.want {
			t.Errorf("%s: Office got %d answers with data %.40q, want one of %d bytes", name, len(office.data), office.data, c.want)
		}
	}
	if !errors.Is(refused, ErrDataTooLarge) {
		t.Errorf("over the limit: %v", refused)
	}
	for _, v := range []any{nil, []int{1}, "text"} {
		if (Run{}).SetData(v) == nil {
			t.Errorf("%v is no object", v)
		}
	}
	if err := (Run{}).SetData(object(9)); err != nil {
		t.Error("a Run that a test made: ", err)
	}
}

func TestACommandAnOlderInstallationStillHasIsAnswered(t *testing.T) {
	r, ext, office := runRig(t, nil)
	office.command = "acme_mail_gone"
	r.send(runEvent())
	r.running.Wait()
	saidOnce(t, office, "false "+saidNoCommand["en"])
	if ext.ran.Load() != 0 {
		t.Error("another command ran")
	}
}

func TestARunThatIsOverIsLeftAlone(t *testing.T) {
	for name, over := range map[string]func(w http.ResponseWriter) bool{
		"run_over":  func(w http.ResponseWriter) bool { return refusing(w, "run_over: this run is over") },
		"not_found": func(w http.ResponseWriter) bool { return refusing(w, "not_found: run not found") },
		"401":       func(w http.ResponseWriter) bool { w.WriteHeader(http.StatusUnauthorized); return true },
	} {
		for at, wantCalls := range map[string]int{"office_get_command_run": 1, "as_person": 2, "office_finish_command_run": 3} {
			if name == "not_found" && at == "as_person" {
				continue // of a card, not of the run
			}
			t.Run(name+" at "+at, func(t *testing.T) {
				r, _, office := runRig(t, func(ctx context.Context, _ Installation, run Run) (string, error) {
					return "Sent.", run.AsPerson.Call(ctx, "as_person", nil, nil)
				})
				office.answer = func(_ int, tool, _ string, w http.ResponseWriter) bool { return tool == at && over(w) }
				for _, c := range []sent{runEvent(), another()} {
					if w := r.send(c); w.Code != 204 {
						t.Errorf("answered %d", w.Code)
					}
					r.running.Wait()
				}
				if calls, _ := office.heard(); calls != wantCalls {
					t.Errorf("%d calls to Office: %q", calls, office.calls)
				}
				if strings.Contains(r.log.String(), `"ERROR"`) {
					t.Errorf("logged %s", r.log)
				}
			})
		}
	}
}

func TestARunOfficeDidNotGiveIsToldAgain(t *testing.T) {
	r, ext, office := runRig(t, func(context.Context, Installation, Run) (string, error) { return "Sent.", nil })
	office.answer = func(n int, _, _ string, w http.ResponseWriter) bool {
		return n == 1 && down(w) || n == 2 && refusing(w, "rate_limited: later")
	}
	expect(t, r.send(runEvent()), 500, "acme_mail_failed")
	expect(t, r.send(runEvent()), 500, "acme_mail_failed")
	if ext.ran.Load() != 0 {
		t.Error("it ran without its run")
	}
	r.send(runEvent())
	r.running.Wait()
	saidOnce(t, office, "true Sent.")
}

func TestHowItWentIsSaidAgainWhenOfficeDidNotAnswer(t *testing.T) {
	sent := func(context.Context, Installation, Run) (string, error) { return "Sent.", nil }
	for name, c := range map[string]struct {
		answer func(n int, w http.ResponseWriter) bool
		tries  int
		told   bool
	}{
		"down, then up":  {func(n int, w http.ResponseWriter) bool { return n == 1 && down(w) }, 2, true},
		"too many calls": {func(n int, w http.ResponseWriter) bool { return n == 1 && refusing(w, "rate_limited: wait") }, 2, true},
		"it worked, answer lost": {func(n int, w http.ResponseWriter) bool {
			if n == 1 {
				panic(http.ErrAbortHandler)
			}
			return refusing(w, "run_over: finished")
		}, 2, true},
		"down for good":            {func(_ int, w http.ResponseWriter) bool { return down(w) }, 3, false},
		"what was sent is refused": {func(_ int, w http.ResponseWriter) bool { return refusing(w, "text_too_long: 301") }, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, ext, office := runRig(t, sent)
			tries := 0
			office.answer = func(_ int, tool, _ string, w http.ResponseWriter) bool {
				if tool != "office_finish_command_run" {
					return false
				}
				tries++
				return c.answer(tries, w)
			}
			r.send(runEvent())
			r.running.Wait()
			if _, said := office.heard(); len(said) != c.tries || ext.ran.Load() != 1 {
				t.Errorf("said %d times, ran %d", len(said), ext.ran.Load())
			}
			if told := !strings.Contains(r.log.String(), "was not told"); told != c.told {
				t.Errorf("logged %s", r.log)
			}
		})
	}
}

func TestACommandStopsWithItsRun(t *testing.T) {
	r, _, office := runRig(t, func(ctx context.Context, _ Installation, _ Run) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	office.expires = time.Now().Add(20 * time.Millisecond)
	r.send(runEvent())
	r.running.Wait()
	if time.Now().Before(office.expires) {
		t.Error("it stopped before the run did")
	}
}

func TestAServiceThatStopsSaysSoAndOneThatDiesDoesNotBeginAgain(t *testing.T) {
	entered := make(chan struct{}, 1)
	r, ext, office := runRig(t, func(ctx context.Context, _ Installation, _ Run) (string, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	})
	work, stopWork := context.WithCancel(t.Context())
	r.work = work
	r.send(runEvent())
	<-entered

	// Another process, on the same store, told of the same run: as after a kill.
	other := newRig(t, ext)
	other.store = r.store
	if w := other.send(another()); w.Code != 204 {
		t.Errorf("the other answered %d", w.Code)
	}
	other.running.Wait()
	if _, said := office.heard(); len(said) != 0 || ext.ran.Load() != 1 {
		t.Errorf("ran %d times, said %q", ext.ran.Load(), said)
	}

	stopWork()
	r.running.Wait()
	saidOnce(t, office, "false "+saidStopped["en"])
}

func TestThePassAndTheInputLeakNowhere(t *testing.T) {
	var printed string
	r, _, office := runRig(t, func(ctx context.Context, in Installation, run Run) (string, error) {
		in.Office.client.CloseIdleConnections()
		marshaled, _ := json.Marshal(run)
		printed = fmt.Sprintf("%v %+v %#v %s %v %+v %s", run, run, run, run, &run, *run.AsPerson, marshaled)
		refused := run.AsPerson.Call(ctx, "refused", nil, nil)
		gone := newOffice(in.Office.client, "http://127.0.0.1:1", testPass).Call(ctx, "gone", nil, nil)
		err := errors.Join(refused, gone)
		printed += fmt.Sprintf("%v %+v %#v", err, err, refused)
		return "", fmt.Errorf("%v: %w", run, err)
	})
	office.answer = func(_ int, tool, _ string, w http.ResponseWriter) bool {
		return tool == "refused" && refusing(w, "pass_not_allowed: refused")
	}
	r.service.log.Info("mine")
	r.send(runEvent())
	r.running.Wait()
	store := r.store.(*MemoryStore)
	kept := ""
	for key, d := range store.deliveries {
		kept += fmt.Sprintf("%v %v %s", key, *d, d.answer)
	}
	if !strings.Contains(kept, testRun) || !strings.Contains(printed, "pass_not_allowed") || !strings.Contains(r.log.String(), "pass_not_allowed") {
		t.Fatalf("nothing to look in: %s %s %s", kept, printed, r.log)
	}
	_, said := office.heard()
	for name, text := range map[string]string{"print": printed, "log": r.log.String(), "store": kept, "sentence": fmt.Sprint(said)} {
		for _, secret := range []string{testPass, "offp_", testKey, "typed-in"} {
			if strings.Contains(text, secret) {
				t.Errorf("%q is in the %s: %s", secret, name, text)
			}
		}
	}
}

func TestACommandNobodyHandlesStopsTheServiceAtOnce(t *testing.T) {
	serve := func(ext Extension, keys ...string) error {
		_, err := newService(t.Context(), Config{
			Manifest: []byte(`{"id":"com.acme.mail","prefix":"acme_mail","service":{},"provides":{"commands":[{"key":"` + strings.Join(keys, `"},{"key":"`) + `"}]}}`),
			Offices:  []string{"https://a.example"}, Store: NewMemoryStore(), Development: true,
		}, ext)
		return err
	}
	if err := serve(&doer{}, "acme_mail_ask"); err != nil {
		t.Error(err)
	}
	if err := serve(&doer{}, "acme_mail_ask", "acme_mail_more"); err == nil || err.Error() != `the manifest has the command "acme_mail_more", and Commands has no function for it` {
		t.Errorf("said %v", err)
	}
}

func TestACommandThatOpensAPageNeedsNoFunction(t *testing.T) {
	_, err := newService(t.Context(), Config{
		Manifest: []byte(`{"id":"com.acme.mail","prefix":"acme_mail","service":{},"provides":{"commands":[{"key":"acme_mail_write","on":"chat","opens":{"page":"mail"}}]}}`),
		Offices:  []string{"https://a.example"}, Store: NewMemoryStore(), Development: true,
	}, &bare{})
	if err != nil {
		t.Error(err)
	}
}

func TestAnEventOfARunWithoutItsIdIsRefused(t *testing.T) {
	r, _, _ := runRig(t, nil)
	expect(t, r.send(callOf("events", `"item.done"`, `"command.run"`)), 400, "invalid_body")
}
