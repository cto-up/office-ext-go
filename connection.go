package officeext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
)

// Connector is needed when the manifest has "for": "person": each person
// connects an account of their own, and the extension works for them alone.
type Connector interface {
	// CheckConnection tries a person's account and keeps nothing.
	CheckConnection(ctx context.Context, in Installation, settings json.RawMessage) (CheckResult, error)
	// Connect starts working for a person with c.Settings. The kit keeps them,
	// encrypted, once it returns nil. After a Problem nothing is kept.
	Connect(ctx context.Context, in Installation, c Connection) error
	// Disconnect deletes what the service holds of a connection, and stops its
	// work. The kit forgets the settings after. It is called again after a
	// failure, for a connection it may not know, and once for each connection
	// before Erase. It must not call Office: the passes are dead.
	Disconnect(ctx context.Context, in Installation, connection string) error
}

// Connection is a person's own account. Office does not say whose it is until
// they ask for something.
type Connection struct {
	ID string
	// Settings are what they filled in, with their password: they are left out
	// of prints, logs and JSON.
	Settings json.RawMessage `json:"-"`
}

// Setting is a text setting, or "" when it is not set or not a text.
func (c Connection) Setting(key string) string { return textIn(c.Settings, key) }

// Format keeps the settings out of a print.
func (c Connection) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "connection") }

// LogValue keeps the settings, and which connection it is, out of a log:
// nobody may learn who connected.
func (c Connection) LogValue() slog.Value { return slog.StringValue("connection") }

// PrivateBoard is the Board of a card made with a pass of a connection.
const PrivateBoard = "private"

// ErrConnectionOver is OpenPass's once the person disconnected or left, or the
// extension was turned off: stop working for that connection.
var ErrConnectionOver error = &OfficeError{Code: "connection_over"}

// OpenPass acts as the person of a connection while they are away, on their
// private board only, for 15 minutes: an email arrived. It reads and changes,
// and never deletes. Open one when there is something to do, and keep it in
// memory only: 60 an hour for a connection. For what they ask, use Run.AsPerson.
func (in Installation) OpenPass(ctx context.Context, connection string) (asPerson *Office, until time.Time, err error) {
	var p struct {
		Pass      string    `json:"pass"`
		ExpiresAt time.Time `json:"expiresAt"`
	}
	if err := in.Office.Call(ctx, "office_open_pass", map[string]string{"connection": connection}, &p); err != nil {
		return nil, time.Time{}, err
	}
	if p.Pass == "" {
		return nil, time.Time{}, errors.New("office office_open_pass: no pass in the answer")
	}
	return newOffice(in.Office.client, in.OfficeURL, p.Pass), p.ExpiresAt, nil
}

// ErrUnknownConnection is a store's answer for a connection it does not hold.
var ErrUnknownConnection = errors.New("unknown connection")

// ConnectionStore is a Store that keeps connections too: a Connector needs
// one. MemoryStore and PostgresStore are. Erase deletes them as well.
type ConnectionStore interface {
	SaveConnection(ctx context.Context, installation string, c Connection) error
	// LoadConnection answers ErrUnknownConnection when there is none.
	LoadConnection(ctx context.Context, installation, connection string) (Connection, error)
	ListConnections(ctx context.Context, installation string) ([]Connection, error)
	EraseConnection(ctx context.Context, installation, connection string) error
}

// Connections are those of an installation, for a Worker.
func (l *Installations) Connections(ctx context.Context, in Installation) ([]Connection, error) {
	if l.s.connections == nil {
		return nil, nil
	}
	return l.s.connections.ListConnections(ctx, in.ID)
}

type connectionBody struct {
	Connection string          `json:"connection"`
	Settings   json.RawMessage `json:"settings"`
}

func (s *service) connectionOf(m message) (Connection, error) {
	var b connectionBody
	if json.Unmarshal(m.body, &b) != nil || !uuidRe.MatchString(strings.ToLower(b.Connection)) {
		return Connection{}, invalid("the body has no connection")
	}
	return Connection{ID: strings.ToLower(b.Connection)}, nil
}

// typed are the settings of a person's account: nothing is kept of them, and
// the installation's own are not theirs.
func (s *service) typed(ctx context.Context, m message) (json.RawMessage, error) {
	m.record.Settings = nil
	return s.sent(ctx, m)
}

func (s *service) connector() (Connector, error) {
	c, ok := s.ext.(Connector)
	if !ok || s.connections == nil {
		return nil, invalid("this extension works for teams")
	}
	return c, nil
}

func (s *service) connectCheck(ctx context.Context, m message) (any, error) {
	c, err := s.connector()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	settings, err := s.typed(ctx, m)
	var found CheckResult
	if err == nil {
		found, err = c.CheckConnection(ctx, s.installation(m), settings)
	}
	return replyTo(err, reply{Choices: found.Choices})
}

func (s *service) connect(ctx context.Context, m message) (any, error) {
	c, err := s.connector()
	if err != nil {
		return nil, err
	}
	one, err := s.connectionOf(m)
	if err != nil {
		return nil, err
	}
	return s.once(ctx, m, func(ctx context.Context) (reply, error) {
		var err error
		if one.Settings, err = s.typed(ctx, m); err == nil {
			err = c.Connect(ctx, s.installation(m), one)
		}
		if err == nil {
			err = s.keepSignIns(ctx, m.installation, one.Settings)
		}
		if err == nil {
			err = s.connections.SaveConnection(ctx, m.installation, one)
		}
		return replyTo(err, reply{})
	})
}

func (s *service) disconnect(ctx context.Context, m message) (any, error) {
	c, err := s.connector()
	if err != nil {
		return nil, err
	}
	one, err := s.connectionOf(m)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.limits.call)
	defer cancel()
	return nil, s.forget(ctx, c, s.installation(m), one.ID)
}

func (s *service) forget(ctx context.Context, c Connector, in Installation, connection string) error {
	if err := c.Disconnect(ctx, in, connection); err != nil {
		return fmt.Errorf("disconnect: %w", err)
	}
	one, err := s.connections.LoadConnection(ctx, in.ID, connection)
	if err != nil && !errors.Is(err, ErrUnknownConnection) {
		return err
	}
	if err := s.dropSignIns(ctx, in.ID, one.Settings, nil); err != nil {
		return err
	}
	return s.connections.EraseConnection(ctx, in.ID, connection)
}

// forgetAll goes before an erase: a connection has work of its own to stop.
func (s *service) forgetAll(ctx context.Context, in Installation) error {
	c, err := s.connector()
	if err != nil {
		return nil // it has none
	}
	all, err := s.connections.ListConnections(ctx, in.ID)
	if err != nil {
		return err
	}
	for _, one := range all {
		if err := s.forget(ctx, c, in, one.ID); err != nil {
			return err
		}
	}
	return nil
}
