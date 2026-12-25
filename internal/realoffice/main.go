// Command realoffice is the service that Office's own tests run the kit with:
// what it did is read on the cards. See the README, "Change the kit".
package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"

	officeext "github.com/cto-up/office-ext-go"
)

//go:embed extension.json
var manifest []byte

const (
	amount  = "x_check_amount"
	verdict = "x_check_verdict"
	app     = "x_check_log"

	// largeFile is over what a call holds, so that it goes by an address.
	largeFile = 3_000_001
)

type check struct{}

func (check) Check(_ context.Context, in officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	in.Settings = settings
	if in.Setting("token") == "wrong" {
		return officeext.CheckResult{}, officeext.Problem{Field: "token", Message: officeext.Text{"en": "Wrong password."}}
	}
	return officeext.CheckResult{}, valid(in)
}

func (check) Configure(_ context.Context, in officeext.Installation, settings json.RawMessage) error {
	in.Settings = settings
	return valid(in)
}

func valid(in officeext.Installation) error {
	if _, err := strconv.ParseFloat(in.Setting("limit"), 64); err != nil {
		return officeext.Problem{Field: "limit", Message: officeext.Text{"en": "Give a number."}}
	}
	return nil
}

func (check) Erase(context.Context, officeext.Installation) error { return nil }

// Test makes a card with all that a card takes.
func (check) Test(ctx context.Context, in officeext.Installation) (officeext.TestResult, error) {
	var open struct {
		Boards []struct{ Kind, TeamID string }
	}
	if err := in.Office.Call(ctx, "office_list_boards", nil, &open); err != nil {
		return officeext.TestResult{}, err
	}
	for _, b := range open.Boards {
		if b.Kind != "TEAM" {
			continue
		}
		id, err := in.Office.CreateCard(ctx, officeext.Card{
			Title: "Example", Description: "Made by a test.", Board: b.TeamID, Tags: []string{"check"}, DueOn: "2027-03-01",
			Fields: officeext.Fields{amount: 1, verdict: "within_limit"},
		})
		if err != nil {
			return officeext.TestResult{}, err
		}
		err = errors.Join(
			in.Office.UpdateCard(ctx, id, officeext.Card{OwnerID: officeext.Nobody, Status: "IN_PROGRESS"}),
			in.Office.AttachFile(ctx, id, "small.txt", []byte("small")),
			in.Office.AttachFile(ctx, id, "large.txt", bytes.Repeat([]byte("large "), largeFile/6+1)),
			say(ctx, in, id, "made", "by "+in.Version),
		)
		return officeext.TestResult{CardID: id}, err
	}
	return officeext.TestResult{}, officeext.Problem{Message: officeext.Text{"en": "No team."}}
}

func (check) Event(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	switch e.Name {
	case "item.created":
		return say(ctx, in, e.Data.ID, "seen", "by "+in.Version)
	case "item.fields_changed":
		if !slices.Contains(e.Data.Fields, amount) {
			return nil
		}
		return judge(ctx, in, e)
	case "app.changed":
		return answer(ctx, in, e.Data)
	}
	return nil
}

func judge(ctx context.Context, in officeext.Installation, e officeext.Event) error {
	var card struct{ Fields officeext.Fields }
	if err := in.Office.Call(ctx, "office_get_item", map[string]string{"id": e.Data.ItemID}, &card); err != nil {
		return err
	}
	most, err := strconv.ParseFloat(in.Setting("limit"), 64)
	if err != nil {
		return err
	}
	found := officeext.Fields{verdict: nil}
	if n, ok := card.Fields[amount].(float64); ok {
		found[verdict] = "within_limit"
		if n > most {
			found[verdict] = "over_limit"
		}
	}
	err = in.Office.UpdateCardIf(ctx, e.Data.ItemID, officeext.Fields{amount: card.Fields[amount]}, officeext.Card{Fields: found})
	if errors.Is(err, officeext.ErrFieldsChanged) {
		return say(ctx, in, e.Data.ItemID, "late-"+e.Delivery, "the amount changed meanwhile")
	}
	return err
}

// answer says who asked each question that changed.
func answer(ctx context.Context, in officeext.Installation, d officeext.EventData) error {
	st, err := in.Office.State(ctx, d.ItemID, d.App)
	if err != nil {
		return err
	}
	for _, id := range d.Elements {
		var el struct{ Type string }
		if json.Unmarshal(st.Elements[id], &el) != nil || el.Type != "question" {
			continue
		}
		if err := say(ctx, in, d.ItemID, "to-"+id, "asked by "+st.Writers[id].Kind); err != nil {
			return err
		}
	}
	return nil
}

func (check) Commands() map[string]officeext.Command {
	return map[string]officeext.Command{"x_check_approve": approve}
}

// approve ends as the person says it must.
func approve(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
	var input struct{ How, Card string }
	if err := json.Unmarshal(run.Input, &input); err != nil {
		return "", err
	}
	switch input.How {
	case "refuse":
		return "", officeext.Problem{Message: officeext.Text{"en": "Ask Ana first.", "fr": "Demandez d'abord à Ana."}}
	case "crash":
		panic("a detail nobody may read")
	case "elsewhere":
		return "Renamed.", run.AsPerson.UpdateCard(ctx, input.Card, officeext.Card{Title: "Not yours"})
	case "wait":
		if err := say(ctx, in, run.CardID, "wait-"+run.ID, "at work"); err != nil {
			return "", err
		}
		<-ctx.Done()
		return "", ctx.Err()
	}
	var card struct{ Fields officeext.Fields }
	if err := run.AsPerson.Call(ctx, "office_get_item", map[string]string{"id": run.CardID}, &card); err != nil {
		return "", err
	}
	held := officeext.Fields{amount: card.Fields[amount]}
	err := run.AsPerson.UpdateCardIf(ctx, run.CardID, held, officeext.Card{Title: "Approved", Fields: officeext.Fields{verdict: "within_limit"}})
	if err != nil {
		return "", err
	}
	_, err = run.AsPerson.Apply(ctx, run.CardID, app, officeext.Put("ok-"+run.ID, map[string]string{"type": "line", "text": "approved"}))
	return officeext.Text{"en": "Approved.", "fr": "Approuvé."}.In(run.Locale), errors.Join(err, run.SetData(map[string]any{"amount": card.Fields[amount]}))
}

func say(ctx context.Context, in officeext.Installation, card, id, text string) error {
	_, err := in.Office.Apply(ctx, card, app, officeext.Put(id, map[string]string{"type": "line", "text": text}))
	return err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := officeext.ConfigFromEnv(ctx, manifest)
	if err != nil {
		log.Fatal(err)
	}
	cfg.Logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := officeext.Serve(ctx, cfg, check{}); err != nil {
		log.Fatal(err)
	}
}
