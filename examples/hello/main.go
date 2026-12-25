// Command hello is the smallest extension's service that does something.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"os/signal"
	"syscall"

	officeext "github.com/cto-up/office-ext-go"
)

//go:embed extension.json
var manifest []byte

type hello struct{}

func (hello) Check(_ context.Context, _ officeext.Installation, settings json.RawMessage) (officeext.CheckResult, error) {
	var form struct{ Team string }
	if err := json.Unmarshal(settings, &form); err != nil {
		return officeext.CheckResult{}, err
	}
	if form.Team == "" {
		return officeext.CheckResult{}, officeext.Problem{Field: "team", Message: officeext.Text{"en": "Give the id of a team."}}
	}
	return officeext.CheckResult{}, nil
}

func (hello) Configure(context.Context, officeext.Installation, json.RawMessage) error { return nil }

func (hello) Erase(context.Context, officeext.Installation) error { return nil }

func (hello) Test(ctx context.Context, in officeext.Installation) (officeext.TestResult, error) {
	id, err := in.Office.CreateCard(ctx, officeext.Card{Title: "Hello", Board: in.Setting("team")})
	return officeext.TestResult{CardID: id}, err
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := officeext.ConfigFromEnv(ctx, manifest)
	if err != nil {
		log.Fatal(err)
	}
	if err := officeext.Serve(ctx, cfg, hello{}); err != nil {
		log.Fatal(err)
	}
}
