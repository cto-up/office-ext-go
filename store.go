package officeext

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	// deliveryKept is how long a delivery is recognised.
	deliveryKept = 30 * 24 * time.Hour
	// attemptLease is when a delivery begun and never finished may begin
	// again: its process died. It is longer than any handler may run.
	attemptLease = 5 * time.Minute
)

// ErrUnknownInstallation is a store's answer for an installation it does not hold.
var ErrUnknownInstallation = errors.New("unknown installation")

// Store keeps installations and the deliveries already seen. PostgresStore is
// the one to run with. Its methods may be called at the same time, by several
// instances of the service.
type Store interface {
	// Save keeps an installation, or replaces all but its settings.
	Save(ctx context.Context, r Record) error
	SaveSettings(ctx context.Context, installation, version string, settings json.RawMessage) error
	// Load, SaveSettings and Begin answer ErrUnknownInstallation when there
	// is none.
	Load(ctx context.Context, installation string) (Record, error)
	List(ctx context.Context) ([]Record, error)
	// Begin says whether the caller is the one to act on the delivery. One
	// that began 5 minutes ago and never ended may begin again.
	Begin(ctx context.Context, installation, delivery string) (Attempt, error)
	// Finish keeps the answer; Release lets the delivery begin again. Neither
	// changes a delivery another attempt has taken over.
	Finish(ctx context.Context, a Attempt, answer []byte) error
	Release(ctx context.Context, a Attempt) error
	// Erase deletes the installation and its deliveries.
	Erase(ctx context.Context, installation string) error
}

// KeepingStore is a Store for a Keeper. MemoryStore and PostgresStore are.
type KeepingStore interface {
	// Stop deletes the key, the settings, the connections and the sign-ins of
	// an installation, and keeps its signing secret: Office signs with it until
	// the erase.
	Stop(ctx context.Context, installation string) error
}

// Record is an installation as it is kept. Key, SigningSecret and Settings are
// secret: a Store encrypts them.
type Record struct {
	ID, Version, OfficeURL string
	Key, SigningSecret     string          `json:"-"`
	Settings               json.RawMessage `json:"-"`
}

// Format keeps the secrets out of a print.
func (r Record) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "installation "+r.ID) }

// LogValue keeps the secrets out of a log.
func (r Record) LogValue() slog.Value { return slog.StringValue(r.ID) }

// Attempt is one try at a delivery.
type Attempt struct {
	Installation, Delivery string
	// Token is set when the caller is the one to act.
	Token string
	// Done is set when it was acted on already, with Answer. With neither
	// Token nor Done, another attempt is at work.
	Done   bool
	Answer []byte
}

// MemoryStore keeps everything in memory: for tests and development. Serve
// refuses it in production.
type MemoryStore struct {
	mu         sync.Mutex
	records    map[string]Record
	deliveries map[[2]string]*memoryDelivery
	// connections are by installation and id.
	connections map[[2]string]Connection
	signIns     map[string]SignInRecord
	// changing is held while a sign-in is: its provider may take seconds.
	changing sync.Mutex
	now      func() time.Time
}

type memoryDelivery struct {
	token  string
	begun  time.Time
	done   bool
	answer []byte
}

// NewMemoryStore is an empty one.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{records: map[string]Record{}, deliveries: map[[2]string]*memoryDelivery{}, connections: map[[2]string]Connection{}, signIns: map[string]SignInRecord{}, now: time.Now}
}

func (m *MemoryStore) Save(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r.Settings = m.records[r.ID].Settings
	m.records[r.ID] = r
	return nil
}

func (m *MemoryStore) SaveSettings(_ context.Context, installation, version string, settings json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[installation]
	if !ok {
		return ErrUnknownInstallation
	}
	r.Version, r.Settings = version, settings
	m.records[installation] = r
	return nil
}

func (m *MemoryStore) Load(_ context.Context, installation string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[installation]
	if !ok {
		return Record{}, ErrUnknownInstallation
	}
	return r, nil
}

func (m *MemoryStore) List(context.Context) ([]Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Values(m.records)), nil
}

func (m *MemoryStore) Begin(_ context.Context, installation, delivery string) (Attempt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[installation]; !ok {
		return Attempt{}, ErrUnknownInstallation
	}
	now := m.now()
	maps.DeleteFunc(m.deliveries, func(_ [2]string, d *memoryDelivery) bool { return now.Sub(d.begun) > deliveryKept })
	a, key := Attempt{Installation: installation, Delivery: delivery}, [2]string{installation, delivery}
	if d := m.deliveries[key]; d != nil && (d.done || now.Sub(d.begun) <= attemptLease) {
		a.Done, a.Answer = d.done, d.answer
		return a, nil
	}
	a.Token = rand.Text()
	m.deliveries[key] = &memoryDelivery{token: a.Token, begun: now}
	return a, nil
}

func (m *MemoryStore) Finish(_ context.Context, a Attempt, answer []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deliveries[[2]string{a.Installation, a.Delivery}]; d != nil && d.token == a.Token {
		d.done, d.answer = true, answer
	}
	return nil
}

func (m *MemoryStore) Release(_ context.Context, a Attempt) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := [2]string{a.Installation, a.Delivery}
	if d := m.deliveries[key]; d != nil && d.token == a.Token && !d.done {
		delete(m.deliveries, key)
	}
	return nil
}

func (m *MemoryStore) Erase(_ context.Context, installation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.records, installation)
	maps.DeleteFunc(m.deliveries, func(k [2]string, _ *memoryDelivery) bool { return k[0] == installation })
	maps.DeleteFunc(m.connections, func(k [2]string, _ Connection) bool { return k[0] == installation })
	maps.DeleteFunc(m.signIns, func(_ string, r SignInRecord) bool { return r.Installation == installation })
	return nil
}

func (m *MemoryStore) Stop(_ context.Context, installation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.records[installation]
	if !ok {
		return ErrUnknownInstallation
	}
	r.Key, r.Settings = "", nil
	m.records[installation] = r
	maps.DeleteFunc(m.connections, func(k [2]string, _ Connection) bool { return k[0] == installation })
	maps.DeleteFunc(m.signIns, func(_ string, r SignInRecord) bool { return r.Installation == installation })
	return nil
}

func (m *MemoryStore) SaveConnection(_ context.Context, installation string, c Connection) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[installation]; !ok {
		return ErrUnknownInstallation
	}
	m.connections[[2]string{installation, c.ID}] = c
	return nil
}

func (m *MemoryStore) LoadConnection(_ context.Context, installation, connection string) (Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.connections[[2]string{installation, connection}]
	if !ok {
		return Connection{}, ErrUnknownConnection
	}
	return c, nil
}

func (m *MemoryStore) ListConnections(_ context.Context, installation string) ([]Connection, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Connection
	for k, c := range m.connections {
		if k[0] == installation {
			out = append(out, c)
		}
	}
	return out, nil
}

func (m *MemoryStore) EraseConnection(_ context.Context, installation, connection string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.connections, [2]string{installation, connection})
	return nil
}

func (m *MemoryStore) AddSignIn(_ context.Context, r SignInRecord, most int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.records[r.Installation]; !ok {
		return ErrUnknownInstallation
	}
	m.dropOldSignIns()
	open := 0
	for _, o := range m.signIns {
		if o.Installation == r.Installation && !o.Until.IsZero() {
			open++
		}
	}
	if open >= most {
		return ErrTooManySignIns
	}
	m.signIns[r.ID] = r
	return nil
}

func (m *MemoryStore) ChangeSignIn(_ context.Context, by SignInKey, change func(*SignInRecord) error) error {
	m.changing.Lock()
	defer m.changing.Unlock()
	r, ok := m.signIn(by)
	if !ok {
		return ErrUnknownSignIn
	}
	if err := change(&r); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, still := m.signIns[r.ID]; !still {
		return ErrUnknownSignIn
	}
	m.signIns[r.ID] = r
	return nil
}

func (m *MemoryStore) signIn(by SignInKey) (SignInRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if by.Lookup == "" {
		r, ok := m.signIns[by.ID]
		return r, ok && r.Installation == by.Installation
	}
	for _, r := range m.signIns {
		if r.Lookup == by.Lookup {
			return r, true
		}
	}
	return SignInRecord{}, false
}

func (m *MemoryStore) DeleteSignIns(_ context.Context, installation string, ids []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.DeleteFunc(m.signIns, func(id string, r SignInRecord) bool {
		return r.Installation == installation && slices.Contains(ids, id)
	})
	return nil
}

func (m *MemoryStore) DeleteOldSignIns(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropOldSignIns()
	return nil
}

func (m *MemoryStore) dropOldSignIns() {
	now := m.now()
	maps.DeleteFunc(m.signIns, func(_ string, r SignInRecord) bool { return !r.Until.IsZero() && !now.Before(r.Until) })
}
