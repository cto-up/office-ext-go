package officeext

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Commander is needed when the manifest has commands.
type Commander interface {
	// Commands has a function for each command of the manifest, by its key. One
	// that a newer manifest dropped may stay: installations update later.
	Commands() map[string]Command
}

// Command does what somebody asked, once, and returns the sentence they read:
// 1 to 300 characters, in run.Locale. A Problem is a sentence too, for what they can correct;
// they see any other error as a plain sentence of the kit's, and it is logged.
// ctx ends with the run, 15 minutes after it was asked.
type Command func(ctx context.Context, in Installation, run Run) (string, error)

// Run is one time somebody asked for a command.
type Run struct {
	ID      string
	Command string
	// By is who asked: the person, an AI agent, or the guest of a meeting.
	By Writer
	// Person is their name and email address, for a command with "who": true
	// that a person or a guest asked for; a guest has no address. Like Input,
	// it is left out of prints, logs and JSON.
	Person Person `json:"-"`
	// AgentName is the agent's, when By is one that acts for a person who
	// connected their account: "Prepared by Vera". It is empty otherwise.
	AgentName string
	// Locale is the language they read, "en" or "fr", and "en" when Office does
	// not know. Text.In picks it.
	Locale string
	// CardID is the card it was asked on, if one.
	CardID string
	// TeamID is the team of the page it was asked from, if one.
	TeamID string
	// MeetingID is the meeting whose panel it was asked from, if one. TeamID is
	// then the meeting's, when both they and the extension are in that team.
	MeetingID string
	// Connection is the account of who asked, for an extension with
	// "for": "person", else its ID is empty. An AI agent asks with the account
	// of the person it acts for. Work with this account and no other.
	Connection Connection
	// Input is what they filled in. Like settings, it is left out of prints,
	// logs and JSON.
	Input json.RawMessage `json:"-"`
	// AsPerson acts as who asked, on the cards both they and the extension
	// open, until the run ends. Use it for what they ask, and in.Office for the
	// extension's own work. In a meeting without TeamID, and for a guest, it
	// opens nothing: each call answers ErrNoPass.
	AsPerson *Office `json:"-"`

	data    *json.RawMessage
	maxData int
}

// Person is somebody as Office names them.
type Person struct{ Name, Email string }

// Format keeps them out of a print.
func (Person) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "a person") }

// MaxData is what SetData takes, in bytes of JSON, and MaxPageData what it
// takes for a run asked from one of your pages.
const (
	MaxData     = 16 << 10
	MaxPageData = 256 << 10
)

// ErrDataTooLarge is SetData's, over what the run takes: give less.
var ErrDataTooLarge = errors.New("the data of a run is too large")

// ErrNoPass is what Run.AsPerson answers when the run opens nothing in Office.
var ErrNoPass = errors.New("this run opens nothing in Office as who asked")

type noPass struct{}

func (noPass) RoundTrip(*http.Request) (*http.Response, error) { return nil, ErrNoPass }

func (s *service) asPerson(in Installation, pass string) *Office {
	if pass == "" {
		return newOffice(&http.Client{Transport: noPass{}}, in.OfficeURL, "")
	}
	return newOffice(s.client, in.OfficeURL, pass)
}

// SetData adds an object to the sentence, for an AI agent to read, or for your
// page when the run is asked from it: elsewhere people see the sentence alone, and nobody the data of a command that failed. Put what
// somebody else wrote, such as the title of an email, under a key named quoted,
// so that no agent takes their words for yours. A second call replaces the first.
func (r Run) SetData(object any) error {
	raw, err := json.Marshal(object)
	switch {
	case err != nil:
		return err
	case raw[0] != '{':
		return errors.New("the data of a run is an object")
	case len(raw) > cmp.Or(r.maxData, MaxData):
		return fmt.Errorf("%w: %d bytes, the limit is %d", ErrDataTooLarge, len(raw), cmp.Or(r.maxData, MaxData))
	}
	if r.data != nil {
		*r.data = raw
	}
	return nil
}

// Format keeps the input out of a print.
func (r Run) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "run "+r.ID) }

// LogValue keeps the input out of a log.
func (r Run) LogValue() slog.Value { return slog.StringValue(r.ID) }

const (
	commandRun  = "command.run"
	codeRunOver = "run_over"
	maxSentence = 300
)

var (
	saidDone      = Text{"en": "Done.", "fr": "C'est fait."}
	saidFailed    = Text{"en": "It did not work. Look at the card before you ask again.", "fr": "Cela n'a pas marché. Regardez la carte avant de redemander."}
	saidStopped   = Text{"en": "The extension restarted before the end. Look at the card, then ask again.", "fr": "L'extension a redémarré avant la fin. Regardez la carte, puis redemandez."}
	saidChanged   = Text{"en": "The card changed in the meantime. Look at it, then ask again.", "fr": "La carte a changé entre-temps. Regardez-la, puis redemandez."}
	saidNoAccount = Text{"en": "The extension no longer has your account. Disconnect, then connect it again.", "fr": "L'extension n'a plus votre compte. Déconnectez-le, puis reconnectez-le."}
	saidNoCommand = Text{"en": "This extension no longer does this.", "fr": "Cette extension ne fait plus cela."}

	// Of a command that is on no card.
	saidFailedAnywhere  = Text{"en": "It did not work. Check what was done before you ask again.", "fr": "Cela n'a pas marché. Vérifiez ce qui a été fait avant de redemander."}
	saidStoppedAnywhere = Text{"en": "The extension restarted before the end. Check what was done, then ask again.", "fr": "L'extension a redémarré avant la fin. Vérifiez ce qui a été fait, puis redemandez."}
)

// ended says that nobody waits for the run any more: it was finished or
// stopped, or its time passed. Its pass is then dead, or the key is.
func ended(err error) bool { return refusedWith(err, codeRunOver, codeKeyRefused) }

func refusedWith(err error, codes ...string) bool {
	var e *OfficeError
	return errors.As(err, &e) && slices.Contains(codes, e.Code)
}

// command answers Office as soon as the run is noted, and acts after. It is
// noted by its id, not the delivery's: a run told twice is acted on once.
func (s *service) command(ctx context.Context, m message, data json.RawMessage) error {
	var d struct {
		RunID string `json:"runId"`
	}
	if json.Unmarshal(data, &d) != nil || !uuidRe.MatchString(strings.ToLower(d.RunID)) {
		return invalid("the run has no id")
	}
	m.delivery = strings.ToLower(d.RunID)
	a, err := s.begin(ctx, m)
	if err != nil || a.Done {
		return err
	}
	in := s.installation(m)
	run, until, err := s.order(ctx, in, m.delivery)
	over := ended(err) || refusedWith(err, "not_found")
	if over {
		err = nil
	}
	// Noted before it acts: a service that dies halfway does not begin again.
	if err = s.end(ctx, a, err, nil); err != nil || over {
		return err
	}
	s.running.Go(func() { s.act(in, run, until) })
	return nil
}

func (s *service) order(ctx context.Context, in Installation, id string) (Run, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, s.limits.answer)
	defer cancel()
	var o struct {
		Command   string          `json:"command"`
		Input     json.RawMessage `json:"input"`
		ItemID    string          `json:"itemId"`
		TeamID    string          `json:"teamId"`
		MeetingID string          `json:"meetingId"`
		// OnPage is that it was asked from a page, or a panel in a meeting.
		OnPage bool `json:"onPage"`
		// Connection is empty for an extension of teams.
		Connection string `json:"connection"`
		By         struct {
			Writer
			Locale string `json:"locale"`
			Name   string `json:"name"`
			Person Person `json:"person"`
		} `json:"by"`
		Pass      string    `json:"pass"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := in.Office.Call(ctx, "office_get_command_run", map[string]string{"runId": id}, &o); err != nil {
		return Run{}, time.Time{}, err
	}
	account, err := s.account(ctx, in, o.Connection)
	if err != nil {
		return Run{}, time.Time{}, err
	}
	maxData := MaxData
	if o.OnPage || o.TeamID != "" {
		maxData = MaxPageData
	}
	return Run{maxData: maxData, ID: id, Command: o.Command, By: o.By.Writer, AgentName: o.By.Name, TeamID: o.TeamID, MeetingID: o.MeetingID, Person: o.By.Person, Connection: account, Locale: cmp.Or(o.By.Locale, "en"), CardID: o.ItemID, Input: o.Input, AsPerson: s.asPerson(in, o.Pass), data: new(json.RawMessage)}, o.ExpiresAt, nil
}

// account is the connection of a run. Without its settings, the command says
// that it went wrong: the person connects again.
func (s *service) account(ctx context.Context, in Installation, connection string) (Connection, error) {
	if connection == "" || s.connections == nil {
		return Connection{}, nil
	}
	c, err := s.connections.LoadConnection(ctx, in.ID, connection)
	if errors.Is(err, ErrUnknownConnection) {
		return Connection{ID: connection}, nil
	}
	return c, err
}

func (s *service) act(in Installation, run Run, until time.Time) {
	ctx, cancel := context.WithDeadline(s.work, until)
	defer cancel()
	log := s.log.With("command", run.Command, "run", run.ID, "installation", in.ID)
	sentence, err := s.do(ctx, in, run)
	if ended(err) {
		log.InfoContext(ctx, "the run ended before its command")
		return
	}
	reply, failed := replyTo(err, reply{})
	if n := utf8.RuneCountInString(strings.TrimSpace(sentence)); reply.OK && (n == 0 || n > maxSentence) {
		sentence = saidDone.In(run.Locale)
		failed = fmt.Errorf("its sentence is %d characters, not 1 to %d: %q was said in its place", n, maxSentence, sentence)
	} else if reply.Problem != nil && failed == nil {
		sentence = reply.Problem.Message.In(run.Locale)
	} else if failed != nil {
		sentence = s.plain(err, run.CardID != "").In(run.Locale)
	}
	if failed != nil {
		log.ErrorContext(ctx, "a command went wrong", "error", failed)
	}
	if err := s.say(in.Office, run, reply.OK, sentence); err != nil {
		log.ErrorContext(ctx, "who asked was not told how it went", "error", err)
		return
	}
	log.InfoContext(ctx, "a command ended", "ok", reply.OK)
}

func (s *service) do(ctx context.Context, in Installation, run Run) (sentence string, err error) {
	if run.Connection.ID != "" && run.Connection.Settings == nil {
		return "", Problem{Message: saidNoAccount}
	}
	command := commandsOf(s.ext)[run.Command]
	if command == nil {
		return "", Problem{Message: saidNoCommand}
	}
	err = s.guard(func() (err error) { sentence, err = command(ctx, in, run); return err })
	return sentence, err
}

func commandsOf(ext Extension) map[string]Command {
	if c, ok := ext.(Commander); ok {
		return c.Commands()
	}
	return nil
}

// plain is what a person reads of an error, whose own text is for the log.
func (s *service) plain(err error, onCard bool) Text {
	switch {
	case s.work.Err() != nil && onCard:
		return saidStopped
	case s.work.Err() != nil:
		return saidStoppedAnywhere
	case errors.Is(err, ErrFieldsChanged):
		return saidChanged
	case onCard:
		return saidFailed
	}
	return saidFailedAnywhere
}

// say finishes the run. A try whose answer was lost may have worked: the next
// one then hears that the run is over.
func (s *service) say(office *Office, run Run, ok bool, sentence string) error {
	args := map[string]any{"runId": run.ID, "ok": ok, "message": sentence}
	if ok && len(*run.data) > 0 {
		args["data"] = *run.data
	}
	for try := 0; ; try++ {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.work), s.limits.say)
		err := office.Call(ctx, "office_finish_command_run", args, nil)
		cancel()
		if err == nil || ended(err) || refusedWith(err, "not_found") {
			return nil
		}
		if try == len(s.limits.sayAgain) || !worthAnotherTry(err) {
			return err
		}
		select {
		case <-time.After(s.limits.sayAgain[try]):
		case <-s.work.Done():
			return err
		}
	}
}

// worthAnotherTry is false for a refusal of what was sent.
func worthAnotherTry(err error) bool {
	var e *OfficeError
	return !errors.As(err, &e) || e.Status != 0 || e.Code == "rate_limited"
}
