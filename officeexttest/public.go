package officeexttest

import (
	"io"
	"net/http"
	"net/url"
	"strings"

	officeext "github.com/cto-up/office-ext-go"
)

// Visit opens a public page as somebody without an account, and sends form
// when there is one. path is the token, then what the page adds to it.
func (in *Installation) Visit(method, path string, form url.Values) (status int, page string) {
	in.o.t.Helper()
	req, err := http.NewRequest(method, in.o.service+"/public/"+in.ID+"/"+path, strings.NewReader(form.Encode()))
	if err != nil {
		in.o.t.Fatalf("officeexttest: %v", err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		in.o.t.Fatalf("a public page: the service did not answer: %v", err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		in.o.t.Fatalf("a public page: %v", err)
	}
	return res.StatusCode, string(body)
}

func (o *Office) organization() officeext.Organization {
	out := officeext.Organization{Name: "Test", Address: o.srv.URL, Logo: o.srv.URL + "/public-api/v1/tenant/pictures/logo"}
	if o.manifest.Service.Public.Name != "" {
		out.PublicAddress = o.srv.URL + "/go/" + o.manifest.Service.Public.Name + "/"
	}
	return out
}
