package officeext

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// originRe takes no user, path, query or escape, so that nothing can hide
// which host is called.
var originRe = regexp.MustCompile(`^(https?)://(\*\.)?((?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)(?::([0-9]{1,5}))?$`)

type origin struct {
	scheme, host, port string
	// anyOrg stands for one label before host.
	anyOrg bool
}

func parseOrigin(raw string) (origin, bool) {
	m := originRe.FindStringSubmatch(strings.ToLower(raw))
	if m == nil || len(raw) > 300 {
		return origin{}, false
	}
	o := origin{scheme: m[1], anyOrg: m[2] != "", host: m[3], port: m[4]}
	if o.port == "" {
		o.port = map[string]string{"https": "443", "http": "80"}[o.scheme]
	}
	return o, true
}

func (o origin) local() bool {
	return o.host == "localhost" || strings.HasSuffix(o.host, ".localhost") || o.host == "127.0.0.1"
}

func (o origin) takes(other origin) bool {
	if o.scheme != other.scheme || o.port != other.port || other.anyOrg {
		return false
	}
	if !o.anyOrg {
		return o.host == other.host
	}
	_, rest, _ := strings.Cut(other.host, ".")
	return rest == o.host
}

// offices are those the service was started for.
type offices []origin

func parseOffices(list []string, development bool) (offices, error) {
	if len(list) == 0 {
		return nil, errors.New("no Office address: give those this service works for, such as https://acme.office.example")
	}
	var out offices
	for _, raw := range list {
		o, ok := parseOrigin(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
		switch {
		case !ok:
			return nil, fmt.Errorf("%q is not an Office address, such as https://acme.office.example or https://*.office.example", raw)
		case o.anyOrg && !strings.Contains(o.host, "."):
			return nil, fmt.Errorf("%q would trust every site of a top-level domain", raw)
		case o.scheme == "http" && (!development || !o.local()):
			return nil, fmt.Errorf("%q must be https; http is for localhost, in development", raw)
		}
		out = append(out, o)
	}
	return out, nil
}

func (l offices) allow(address string) bool {
	o, ok := parseOrigin(address)
	for _, known := range l {
		if ok && known.takes(o) {
			return true
		}
	}
	return false
}

// mayFollow says whether an installation of the Office at old may move to
// next. When the service works for several Offices, one of them must not take
// over an installation of another.
func (l offices) mayFollow(old, next string) bool {
	if !l.allow(old) {
		return true
	}
	for _, known := range l {
		if (offices{known}).allow(old) && (offices{known}).allow(next) {
			return true
		}
	}
	return false
}
