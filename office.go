package officeext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const (
	// MaxFileBytes is the largest file a card takes.
	MaxFileBytes = 25 << 20
	// maxSentFileBytes is the largest one that goes in the call itself.
	maxSentFileBytes = 3_000_000

	maxAnswerBytes = 8 << 20
	callLimit      = 30 * time.Second
	uploadLimit    = 2 * time.Minute
	mcpPath        = "/mcp/v1/office"
)

var codeRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Office is an organization's Office, as the extension may use it. A call is
// tried once: whether to try again is the service's choice.
type Office struct {
	url    string
	client *http.Client
	// authorize holds the key, so that printing an Office cannot show it.
	authorize func(http.Header)
}

func newOffice(client *http.Client, address, key string) *Office {
	return &Office{url: address, client: client, authorize: func(h http.Header) { h.Set("Authorization", "Bearer "+key) }}
}

// OfficeError is a refusal by Office.
type OfficeError struct {
	Tool string
	// Code is Office's own, such as rate_limited or not_found; key_refused
	// when the key is dead; empty when Office gave none.
	Code    string
	Message string
	// Status is that of HTTP, when the call did not reach the tool.
	Status int
}

func (e *OfficeError) Error() string {
	msg := "office " + e.Tool + ": " + e.Message
	if e.Status != 0 {
		msg += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	return msg
}

// Is finds a refusal by its code: errors.Is(err, ErrFieldsChanged).
func (e *OfficeError) Is(target error) bool {
	t, ok := target.(*OfficeError)
	return ok && t.Code != "" && *t == OfficeError{Code: t.Code} && t.Code == e.Code
}

// Refusals of a card's fields, for errors.Is. Nothing of the change was saved.
var (
	// ErrFieldsChanged: the card no longer holds the values UpdateCardIf was
	// given. Read it and decide again.
	ErrFieldsChanged error = &OfficeError{Code: "fields_changed"}
	// ErrFieldReadOnly: another extension writes this field, or yours no longer
	// works on the card's board. Trying again changes nothing.
	ErrFieldReadOnly error = &OfficeError{Code: "field_read_only"}
)

// Fields are the values of a card's fields, by key; nil empties a field.
type Fields map[string]any

// Nobody is the OwnerID of a card that belongs to no one.
const Nobody = "nobody"

// Card is a card to create, or what to change of one: an empty field is left
// as it is.
type Card struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	// Board is a team's id.
	Board string `json:"board,omitempty"`
	// OwnerID is a member of the team, or Nobody. A new card without one
	// belongs to the extension itself.
	OwnerID string   `json:"ownerId,omitempty"`
	Tags    []string `json:"tags,omitempty"`
	// Status is TODO, IN_PROGRESS, REVIEW or DONE.
	Status string `json:"status,omitempty"`
	// DueOn is a day, such as 2027-03-01.
	DueOn  string `json:"dueOn,omitempty"`
	Fields Fields `json:"fields,omitempty"`
}

// args are what Office's tools take: there, no owner is a null.
func (c Card) args(more map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("office: the card is not JSON: %w", err)
	}
	args := map[string]any{}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, err
	}
	if c.OwnerID == Nobody {
		args["ownerId"] = nil
	}
	maps.Copy(args, more)
	return args, nil
}

// CreateCard makes a card and answers its id. After an error that is no
// OfficeError, such as a lost connection, the card may exist.
func (o *Office) CreateCard(ctx context.Context, c Card) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	args, err := c.args(nil)
	if err != nil {
		return "", err
	}
	if err := o.Call(ctx, "office_create_item", args, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("office office_create_item: no id in the answer")
	}
	return out.ID, nil
}

// UpdateCard changes what c holds. To empty anything but Fields, use Call
// with office_update_item and a null.
func (o *Office) UpdateCard(ctx context.Context, id string, c Card) error {
	return o.updateCard(ctx, c, map[string]any{"id": id})
}

// UpdateCardIf is UpdateCard on a card that still holds these values when it
// is written, nil for an empty field, 10 at most: else ErrFieldsChanged. Give
// the values c was decided on.
func (o *Office) UpdateCardIf(ctx context.Context, id string, held Fields, c Card) error {
	if len(held) == 0 {
		return errors.New("office office_update_item: no value for the card to hold. Nothing was sent")
	}
	return o.updateCard(ctx, c, map[string]any{"id": id, "ifFields": held})
}

func (o *Office) updateCard(ctx context.Context, c Card, more map[string]any) error {
	args, err := c.args(more)
	if err != nil {
		return err
	}
	return o.Call(ctx, "office_update_item", args, nil)
}

// AttachFile adds a file to a card, 25 MB at most.
func (o *Office) AttachFile(ctx context.Context, cardID, name string, data []byte) error {
	if len(data) == 0 || len(data) > MaxFileBytes {
		return fmt.Errorf("the file is %d bytes; a card takes 1 to %d. Nothing was sent", len(data), MaxFileBytes)
	}
	if len(data) <= maxSentFileBytes {
		return o.Call(ctx, "office_add_item_file", map[string]any{"id": cardID, "fileName": name, "data": data}, nil)
	}
	const tool = "office_start_item_file"
	var to struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := o.Call(ctx, tool, map[string]any{"id": cardID, "fileName": name, "size": len(data)}, &to); err != nil {
		return err
	}
	if !strings.HasPrefix(to.UploadURL, o.url+"/") {
		return errors.New("office " + tool + ": the address for the file is not Office's own")
	}
	ctx, cancel := context.WithTimeout(ctx, uploadLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, to.UploadURL, bytes.NewReader(data))
	if err != nil {
		return errors.New("office " + tool + ": the address for the file is not valid")
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	_, _, err = o.do(req, tool)
	return err
}

// Call runs any tool of Office, and reads its answer into out unless that is
// nil. args are marshaled to JSON.
func (o *Office) Call(ctx context.Context, tool string, args, out any) error {
	if args == nil {
		args = struct{}{}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args},
	})
	if err != nil {
		return fmt.Errorf("office %s: %w", tool, err)
	}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.url+mcpPath, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("office %s: %w", tool, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	o.authorize(req.Header)
	raw, header, err := o.do(req, tool)
	if err != nil {
		return err
	}
	if kind, _, _ := mime.ParseMediaType(header.Get("Content-Type")); kind == "text/event-stream" {
		raw = answerIn(raw)
	}
	return readAnswer(raw, tool, out)
}

func (o *Office) do(req *http.Request, tool string) ([]byte, http.Header, error) {
	return o.doUpTo(req, tool, maxAnswerBytes)
}

func (o *Office) doUpTo(req *http.Request, tool string, most int) ([]byte, http.Header, error) {
	res, err := o.client.Do(req)
	if err != nil {
		// url.Error holds the address, which for a file is a secret.
		var at *url.Error
		if errors.As(err, &at) {
			err = at.Err
		}
		return nil, nil, fmt.Errorf("office %s: no answer: %w", tool, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, int64(most)+1))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, nil, refusal(tool, res.StatusCode, raw)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("office %s: the answer was cut: %w", tool, err)
	}
	if len(raw) > most {
		return nil, nil, fmt.Errorf("office %s: the answer is over %d bytes", tool, most)
	}
	return raw, res.Header, nil
}

func refusal(tool string, status int, raw []byte) *OfficeError {
	e := &OfficeError{Tool: tool, Status: status, Message: "refused"}
	var said struct{ Code, Message string }
	if json.Unmarshal(raw, &said) == nil && codeRe.MatchString(said.Code) {
		e.Code, e.Message = said.Code, said.Message
	}
	if status == http.StatusUnauthorized {
		e.Code, e.Message = "key_refused", "the key no longer works"
	}
	return e
}

// answerIn is the JSON-RPC answer among the events of a stream.
func answerIn(stream []byte) []byte {
	for block := range strings.SplitSeq(strings.ReplaceAll(string(stream), "\r\n", "\n"), "\n\n") {
		var data []string
		for line := range strings.SplitSeq(block, "\n") {
			if v, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(v, " "))
			}
		}
		raw := []byte(strings.Join(data, "\n"))
		var m struct{ Result, Error json.RawMessage }
		if json.Unmarshal(raw, &m) == nil && (m.Result != nil || m.Error != nil) {
			return raw
		}
	}
	return nil
}

func readAnswer(raw []byte, tool string, out any) error {
	var m struct {
		Result *struct {
			IsError           bool            `json:"isError"`
			StructuredContent json.RawMessage `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Result == nil && m.Error == nil {
		return fmt.Errorf("office %s: the answer is not one of MCP", tool)
	}
	if m.Error != nil {
		return &OfficeError{Tool: tool, Message: m.Error.Message}
	}
	text := ""
	if len(m.Result.Content) > 0 {
		text = m.Result.Content[0].Text
	}
	if m.Result.IsError {
		e := &OfficeError{Tool: tool, Message: text}
		if code, _, ok := strings.Cut(text, ": "); ok && codeRe.MatchString(code) {
			e.Code = code
		}
		return e
	}
	if out == nil {
		return nil
	}
	answer := m.Result.StructuredContent
	if answer == nil {
		answer = json.RawMessage(text)
	}
	if err := json.Unmarshal(answer, out); err != nil {
		return fmt.Errorf("office %s: read the answer: %w", tool, err)
	}
	return nil
}
