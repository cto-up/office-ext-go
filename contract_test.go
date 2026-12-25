package officeext

import (
	"bytes"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cto-up/office-ext-go/internal/contracttest"
)

func TestTheContractsSignedExamplesAreAccepted(t *testing.T) {
	examples := contracttest.Load(t).At("x-signature-examples").([]any)
	if len(examples) != 2 {
		t.Fatalf("%d examples", len(examples))
	}
	for i, c := range []sent{{call: "test", delivery: testDelivery}, {call: "events", delivery: strings.TrimSuffix(testDelivery, "a") + "b"}} {
		e := examples[i].(map[string]any)
		c.body, c.signature, c.installation = e["body"].(string), e["signature"].(string), testInstallation
		if got := Sign(e["secret"].(string), []byte(c.body)); got != c.signature {
			t.Errorf("%s: signed %s, want %s", e["of"], got, c.signature)
		}
		ext := &listener{}
		r := newRig(t, ext)
		if err := r.store.Save(t.Context(), Record{ID: testInstallation, SigningSecret: e["secret"].(string)}); err != nil {
			t.Fatal(err)
		}
		if w := r.send(c); w.Code/100 != 2 {
			t.Errorf("%s: %d %s", e["of"], w.Code, w.Body)
		}
	}
}

// The contract is Office's: this copy is never edited by hand.
func TestTheContractIsOffices(t *testing.T) {
	office := os.Getenv("OFFICE_CHECKOUT")
	if office == "" {
		t.Skip("OFFICE_CHECKOUT is not set")
	}
	theirs, err := os.ReadFile(filepath.Join(office, "backend/src/internal/modules/office/service/extensions/contract/v1/openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ours, err := os.ReadFile("contract/v1/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ours, theirs) {
		t.Error("contract/v1/openapi.yaml is not Office's: copy it from the checkout, then make the kit follow it")
	}
}

func TestTheServiceHasTheCallsAndCodesOfTheContract(t *testing.T) {
	c := contracttest.Load(t)
	paths := slices.Sorted(maps.Keys(c.At("paths").(map[string]any)))
	if want := []string{"/check", "/connect", "/connect-check", "/disconnect", "/erase", "/events", "/removed", "/settings", "/setup", "/sign-in", "/sign-in-state", "/test", "/updated", "/usage"}; !slices.Equal(paths, want) {
		t.Errorf("the contract has %v, the kit %v", paths, want)
	}
	r := newRig(t, &bare{})
	for _, p := range paths {
		if w := r.send(sent{call: strings.TrimPrefix(p, "/"), body: "{}"}); strings.Contains(w.Body.String(), "no_such_call") {
			t.Errorf("%s is not answered", p)
		}
	}
	w := r.send(sent{call: "nothing"})
	expect(t, w, http.StatusNotFound, "acme_mail_no_such_call")
	if err := c.Check("#/components/schemas/Error", w.Body.Bytes()); err != nil {
		t.Error(err)
	}
	codes := c.At("components", "schemas", "Error", "properties", "code", "description").(string)
	for _, code := range []string{codeBadSignature, codeUnknown, codeNotAllowed, codeKeyRefused, codeInvalid, codeTooLarge} {
		if !strings.Contains(codes, "`"+code+"`") {
			t.Errorf("%s is not in the contract", code)
		}
	}
	for path, want := range map[string]int{"Problem/properties/field": maxProblemField, "Choice/properties/value": maxChoice, "Key": maxKey} {
		got := c.At(append([]string{"components", "schemas"}, append(strings.Split(path, "/"), "maxLength")...)...)
		if n, ok := got.(interface{ Int64() (int64, error) }); !ok {
			t.Errorf("%s has no maxLength", path)
		} else if n, _ := n.Int64(); int(n) != want {
			t.Errorf("%s is %d in the contract, %d in the kit", path, n, want)
		}
	}
}
