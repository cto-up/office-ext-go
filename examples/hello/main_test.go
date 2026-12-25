package main

import (
	"testing"

	"github.com/cto-up/office-ext-go/officeexttest"
)

func TestSendATestMakesOneCard(t *testing.T) {
	office := officeexttest.New(t, hello{}, "extension.json")
	in := office.Install(map[string]any{"team": "7c0e1f52-0f5c-4c39-9a53-3f2f8a4d1c11"})

	in.Test()

	if cards := office.Cards(); len(cards) != 1 || cards[0].Title() != "Hello" {
		t.Fatalf("%d cards, want one Hello", len(cards))
	}
}

func TestATeamIsNeeded(t *testing.T) {
	office := officeexttest.New(t, hello{}, "extension.json")
	if a := office.Draft().Check(nil); a.OK || a.Problem.Field != "team" {
		t.Fatalf("Check answered %+v, want a problem with the team", a)
	}
}
