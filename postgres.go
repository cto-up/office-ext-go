package officeext

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// poolConnections leaves room, under a role's 10 connections, for a second
// instance while a new version starts.
const poolConnections = 4

const foreignKeyViolation = "23503"

var kitMigrations = []string{
	`CREATE TABLE {prefix}_installations (
		id uuid PRIMARY KEY,
		version text NOT NULL,
		office_url text NOT NULL,
		office_key bytea NOT NULL,
		signing_secret bytea NOT NULL,
		settings bytea,
		created_at timestamptz NOT NULL DEFAULT now(),
		updated_at timestamptz NOT NULL DEFAULT now()
	);
	CREATE TABLE {prefix}_deliveries (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		delivery uuid NOT NULL,
		token text NOT NULL,
		begun_at timestamptz NOT NULL DEFAULT now(),
		done_at timestamptz,
		answer bytea,
		PRIMARY KEY (installation_id, delivery)
	);
	CREATE INDEX {prefix}_deliveries_begun ON {prefix}_deliveries (begun_at);`,
	`CREATE TABLE {prefix}_connections (
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		id uuid NOT NULL,
		settings bytea NOT NULL,
		PRIMARY KEY (installation_id, id)
	);`,
	`CREATE TABLE {prefix}_sign_ins (
		id uuid PRIMARY KEY,
		installation_id uuid NOT NULL REFERENCES {prefix}_installations (id) ON DELETE CASCADE,
		lookup text UNIQUE,
		until timestamptz,
		secret bytea NOT NULL
	);
	CREATE INDEX {prefix}_sign_ins_installation ON {prefix}_sign_ins (installation_id);`,
	// From here on a service that is up to date changes no table when it starts:
	// Office's server may then give the tables to another role than its own.
	`COMMENT ON TABLE {prefix}_migrations IS 'What ran, by kind';`,
}

// PostgresConfig opens a PostgresStore.
type PostgresConfig struct {
	// URL is that of the extension's own role, whose tables go in the first
	// schema of its search path.
	URL string
	// Key encrypts keys, secrets and settings: 32 bytes as 64 hexadecimal
	// digits. What was written with a lost key cannot be read again.
	Key string
	// Manifest is extension.json: the tables start with its prefix.
	Manifest []byte
	// Migrations make the service's own tables, each once, in order. Add to
	// the end, never change one that has run.
	Migrations []string
}

// PostgresStore keeps installations in <prefix>_installations, deliveries in
// <prefix>_deliveries, the accounts of people in <prefix>_connections and the
// tokens of providers in <prefix>_sign_ins.
type PostgresStore struct {
	pool   *pgxpool.Pool
	prefix string
	aead   cipher.AEAD
}

// OpenPostgres connects, and brings the tables up to date. Several instances
// may start at the same time.
func OpenPostgres(ctx context.Context, cfg PostgresConfig) (*PostgresStore, error) {
	m, err := parseManifest(cfg.Manifest)
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(cfg.Key)
	if err != nil {
		return nil, err
	}
	pc, err := pgxpool.ParseConfig(cfg.URL)
	if err != nil {
		// err may repeat the address, and its password.
		return nil, errors.New("the database address is not one of Postgres")
	}
	if !strings.Contains(cfg.URL, "pool_max_conns") {
		pc.MaxConns = poolConnections
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("open the database: %w", err)
	}
	s := &PostgresStore{pool: pool, prefix: m.Prefix, aead: aead}
	if err = s.migrate(ctx, cfg.Migrations); err == nil {
		err = s.checkKey(ctx)
	}
	if err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// Pool is for the service's own tables: one pool keeps the service under its
// role's limit of connections.
func (s *PostgresStore) Pool() *pgxpool.Pool { return s.pool }

// Close waits for the connections in use.
func (s *PostgresStore) Close() { s.pool.Close() }

func (s *PostgresStore) sql(q string) string { return strings.ReplaceAll(q, "{prefix}", s.prefix) }

// upToDate reads only: the role of a service may not make a table.
func (s *PostgresStore) upToDate(ctx context.Context, own []string) (bool, error) {
	var there bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, s.prefix+"_migrations").Scan(&there); err != nil || !there {
		return false, err
	}
	var kit, theirs int
	err := s.pool.QueryRow(ctx, s.sql(`SELECT count(*) FILTER (WHERE kind = 'kit'), count(*) FILTER (WHERE kind = 'own') FROM {prefix}_migrations`)).Scan(&kit, &theirs)
	return kit >= len(kitMigrations) && theirs >= len(own), err
}

func (s *PostgresStore) migrate(ctx context.Context, own []string) error {
	if done, err := s.upToDate(ctx, own); err != nil || done {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "office-ext "+s.prefix); err != nil {
			return fmt.Errorf("wait for the migrations of another instance: %w", err)
		}
		if _, err := tx.Exec(ctx, s.sql(`CREATE TABLE IF NOT EXISTS {prefix}_migrations (
			kind text NOT NULL, n integer NOT NULL, ran_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (kind, n))`)); err != nil {
			return fmt.Errorf("make the table of migrations, in the role's own schema: %w", err)
		}
		if err := s.run(ctx, tx, "kit", kitMigrations); err != nil {
			return err
		}
		return s.run(ctx, tx, "own", own)
	})
}

func (s *PostgresStore) run(ctx context.Context, tx pgx.Tx, kind string, migrations []string) error {
	var ran int
	if err := tx.QueryRow(ctx, s.sql(`SELECT count(*) FROM {prefix}_migrations WHERE kind = $1`), kind).Scan(&ran); err != nil {
		return fmt.Errorf("read the migrations that ran: %w", err)
	}
	for n := ran; n < len(migrations); n++ {
		if _, err := tx.Exec(ctx, s.sql(migrations[n])); err != nil {
			return fmt.Errorf("migration %s %d: %w", kind, n+1, err)
		}
		if _, err := tx.Exec(ctx, s.sql(`INSERT INTO {prefix}_migrations (kind, n) VALUES ($1, $2)`), kind, n+1); err != nil {
			return fmt.Errorf("migration %s %d: %w", kind, n+1, err)
		}
	}
	return nil
}

// checkKey has a service with the wrong key stop at once, not at its first call.
func (s *PostgresStore) checkKey(ctx context.Context) error {
	_, err := s.records(ctx, `ORDER BY id LIMIT 1`)
	return err
}

const recordColumns = `SELECT id::text, version, office_url, office_key, signing_secret, settings FROM {prefix}_installations `

func (s *PostgresStore) records(ctx context.Context, where string, args ...any) ([]Record, error) {
	rows, err := s.pool.Query(ctx, s.sql(recordColumns+where), args...)
	if err != nil {
		return nil, fmt.Errorf("read the installations: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Record, error) {
		var r Record
		var key, secret, settings []byte
		if err := row.Scan(&r.ID, &r.Version, &r.OfficeURL, &key, &secret, &settings); err != nil {
			return r, err
		}
		err := s.decrypt(&r, key, secret, settings)
		return r, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the installations: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) decrypt(r *Record, key, secret, settings []byte) error {
	k, err := s.open(r.ID, "key", key)
	if err != nil {
		return err
	}
	sec, err := s.open(r.ID, "secret", secret)
	if err != nil {
		return err
	}
	r.Key, r.SigningSecret = string(k), string(sec)
	if settings != nil {
		r.Settings, err = s.open(r.ID, "settings", settings)
	}
	return err
}

func (s *PostgresStore) Load(ctx context.Context, installation string) (Record, error) {
	found, err := s.records(ctx, `WHERE id = $1`, installation)
	if err != nil {
		return Record{}, err
	}
	if len(found) == 0 {
		return Record{}, ErrUnknownInstallation
	}
	return found[0], nil
}

func (s *PostgresStore) List(ctx context.Context) ([]Record, error) {
	return s.records(ctx, `ORDER BY id`)
}

func (s *PostgresStore) Save(ctx context.Context, r Record) error {
	_, err := s.pool.Exec(ctx, s.sql(`INSERT INTO {prefix}_installations (id, version, office_url, office_key, signing_secret) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO UPDATE SET version = EXCLUDED.version, office_url = EXCLUDED.office_url,
			office_key = EXCLUDED.office_key, signing_secret = EXCLUDED.signing_secret, updated_at = now()`),
		r.ID, r.Version, r.OfficeURL, s.seal(r.ID, "key", []byte(r.Key)), s.seal(r.ID, "secret", []byte(r.SigningSecret)))
	if err != nil {
		return fmt.Errorf("save the installation: %w", err)
	}
	return nil
}

func (s *PostgresStore) SaveSettings(ctx context.Context, installation, version string, settings json.RawMessage) error {
	tag, err := s.pool.Exec(ctx, s.sql(`UPDATE {prefix}_installations SET version = $2, settings = $3, updated_at = now() WHERE id = $1`),
		installation, version, s.seal(installation, "settings", settings))
	if err != nil {
		return fmt.Errorf("save the settings: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrUnknownInstallation
	}
	return nil
}

func (s *PostgresStore) Begin(ctx context.Context, installation, delivery string) (Attempt, error) {
	a := Attempt{Installation: installation, Delivery: delivery}
	if _, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_deliveries WHERE begun_at < $1`), time.Now().Add(-deliveryKept)); err != nil {
		return a, fmt.Errorf("forget old deliveries: %w", err)
	}
	token := rand.Text()
	tag, err := s.pool.Exec(ctx, s.sql(`INSERT INTO {prefix}_deliveries AS d (installation_id, delivery, token) VALUES ($1, $2, $3)
		ON CONFLICT (installation_id, delivery) DO UPDATE SET token = EXCLUDED.token, begun_at = now()
		WHERE d.done_at IS NULL AND d.begun_at < now() - make_interval(secs => $4)`),
		installation, delivery, token, attemptLease.Seconds())
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == foreignKeyViolation {
		return a, ErrUnknownInstallation
	}
	if err != nil {
		return a, fmt.Errorf("begin the delivery: %w", err)
	}
	if tag.RowsAffected() == 1 {
		a.Token = token
		return a, nil
	}
	err = s.pool.QueryRow(ctx, s.sql(`SELECT done_at IS NOT NULL, answer FROM {prefix}_deliveries WHERE installation_id = $1 AND delivery = $2`),
		installation, delivery).Scan(&a.Done, &a.Answer)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return a, fmt.Errorf("read the delivery: %w", err)
	}
	return a, nil
}

func (s *PostgresStore) Finish(ctx context.Context, a Attempt, answer []byte) error {
	_, err := s.pool.Exec(ctx, s.sql(`UPDATE {prefix}_deliveries SET done_at = now(), answer = $4 WHERE installation_id = $1 AND delivery = $2 AND token = $3`),
		a.Installation, a.Delivery, a.Token, answer)
	if err != nil {
		return fmt.Errorf("finish the delivery: %w", err)
	}
	return nil
}

func (s *PostgresStore) Release(ctx context.Context, a Attempt) error {
	_, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_deliveries WHERE installation_id = $1 AND delivery = $2 AND token = $3 AND done_at IS NULL`),
		a.Installation, a.Delivery, a.Token)
	if err != nil {
		return fmt.Errorf("release the delivery: %w", err)
	}
	return nil
}

func (s *PostgresStore) Erase(ctx context.Context, installation string) error {
	if _, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_installations WHERE id = $1`), installation); err != nil {
		return fmt.Errorf("erase the installation: %w", err)
	}
	return nil
}

func (s *PostgresStore) Stop(ctx context.Context, installation string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, s.sql(`UPDATE {prefix}_installations SET office_key = $2, settings = NULL, updated_at = now() WHERE id = $1`),
			installation, s.seal(installation, "key", nil))
		if err != nil {
			return fmt.Errorf("stop the installation: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrUnknownInstallation
		}
		for _, table := range []string{"connections", "sign_ins"} {
			if _, err := tx.Exec(ctx, s.sql(`DELETE FROM {prefix}_`+table+` WHERE installation_id = $1`), installation); err != nil {
				return fmt.Errorf("stop the installation: %w", err)
			}
		}
		return nil
	})
}

func (s *PostgresStore) SaveConnection(ctx context.Context, installation string, c Connection) error {
	_, err := s.pool.Exec(ctx, s.sql(`INSERT INTO {prefix}_connections (installation_id, id, settings) VALUES ($1, $2, $3)
		ON CONFLICT (installation_id, id) DO UPDATE SET settings = EXCLUDED.settings`), installation, c.ID, s.seal(installation, "connection/"+c.ID, c.Settings))
	var refused *pgconn.PgError
	if errors.As(err, &refused) && refused.Code == foreignKeyViolation {
		return ErrUnknownInstallation
	}
	if err != nil {
		return fmt.Errorf("save the connection: %w", err)
	}
	return nil
}

func (s *PostgresStore) LoadConnection(ctx context.Context, installation, connection string) (Connection, error) {
	found, err := s.readConnections(ctx, installation, ` AND id = $2`, installation, connection)
	if err != nil {
		return Connection{}, err
	}
	if len(found) == 0 {
		return Connection{}, ErrUnknownConnection
	}
	return found[0], nil
}

func (s *PostgresStore) ListConnections(ctx context.Context, installation string) ([]Connection, error) {
	return s.readConnections(ctx, installation, ` ORDER BY id`, installation)
}

func (s *PostgresStore) readConnections(ctx context.Context, installation, where string, args ...any) ([]Connection, error) {
	rows, err := s.pool.Query(ctx, s.sql(`SELECT id::text, settings FROM {prefix}_connections WHERE installation_id = $1`+where), args...)
	if err != nil {
		return nil, fmt.Errorf("read the connections: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Connection, error) {
		var c Connection
		var sealed []byte
		if err := row.Scan(&c.ID, &sealed); err != nil {
			return c, err
		}
		var err error
		c.Settings, err = s.open(installation, "connection/"+c.ID, sealed)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the connections: %w", err)
	}
	return out, nil
}

func (s *PostgresStore) EraseConnection(ctx context.Context, installation, connection string) error {
	if _, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_connections WHERE installation_id = $1 AND id = $2`), installation, connection); err != nil {
		return fmt.Errorf("erase the connection: %w", err)
	}
	return nil
}

func newAEAD(key string) (cipher.AEAD, error) {
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("the encryption key is not 64 hexadecimal digits; make one with: openssl rand -hex 32")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// seal binds the value to its installation and column: moved to another row,
// it does not open.
func (s *PostgresStore) seal(installation, column string, plain []byte) []byte {
	return s.aead.Seal(nil, nil, plain, []byte(installation+"/"+column))
}

func (s *PostgresStore) open(installation, column string, sealed []byte) ([]byte, error) {
	plain, err := s.aead.Open(nil, nil, sealed, []byte(installation+"/"+column))
	if err != nil {
		return nil, fmt.Errorf("installation %s: its %s was not written with this encryption key", installation, column)
	}
	return plain, nil
}

func (s *PostgresStore) AddSignIn(ctx context.Context, r SignInRecord, most int) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// The lock has two sign-ins begun at once counted one after the other.
		tag, err := tx.Exec(ctx, s.sql(`SELECT 1 FROM {prefix}_installations WHERE id = $1 FOR UPDATE`), r.Installation)
		if err == nil && tag.RowsAffected() == 0 {
			return ErrUnknownInstallation
		}
		if err == nil {
			tag, err = tx.Exec(ctx, s.sql(`INSERT INTO {prefix}_sign_ins (id, installation_id, lookup, until, secret)
				SELECT $1, $2, NULLIF($3, ''), $4, $5
				WHERE (SELECT count(*) FROM {prefix}_sign_ins WHERE installation_id = $2 AND until > now()) < $6`),
				r.ID, r.Installation, r.Lookup, untilOf(r), s.seal(r.Installation, "sign-in/"+r.ID, r.Secret), most)
		}
		if err != nil {
			return fmt.Errorf("keep the sign-in: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrTooManySignIns
		}
		return nil
	})
}

func untilOf(r SignInRecord) *time.Time {
	if r.Until.IsZero() {
		return nil
	}
	return &r.Until
}

func (s *PostgresStore) ChangeSignIn(ctx context.Context, by SignInKey, change func(*SignInRecord) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		where, args := `lookup = $1`, []any{by.Lookup}
		if by.Lookup == "" {
			where, args = `installation_id = $1 AND id = $2`, []any{by.Installation, by.ID}
		}
		var r SignInRecord
		var until *time.Time
		var sealed []byte
		err := tx.QueryRow(ctx, s.sql(`SELECT id::text, installation_id::text, COALESCE(lookup, ''), until, secret FROM {prefix}_sign_ins WHERE `+where+` FOR UPDATE`), args...).
			Scan(&r.ID, &r.Installation, &r.Lookup, &until, &sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUnknownSignIn
		}
		if err != nil {
			return fmt.Errorf("read the sign-in: %w", err)
		}
		if until != nil {
			r.Until = *until
		}
		if r.Secret, err = s.open(r.Installation, "sign-in/"+r.ID, sealed); err != nil {
			return err
		}
		if err := change(&r); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, s.sql(`UPDATE {prefix}_sign_ins SET lookup = NULLIF($2, ''), until = $3, secret = $4 WHERE id = $1`),
			r.ID, r.Lookup, untilOf(r), s.seal(r.Installation, "sign-in/"+r.ID, r.Secret)); err != nil {
			return fmt.Errorf("keep the sign-in: %w", err)
		}
		return nil
	})
}

func (s *PostgresStore) DeleteSignIns(ctx context.Context, installation string, ids []string) error {
	if _, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_sign_ins WHERE installation_id = $1 AND id = ANY($2::uuid[])`), installation, ids); err != nil {
		return fmt.Errorf("delete the sign-ins: %w", err)
	}
	return nil
}

func (s *PostgresStore) DeleteOldSignIns(ctx context.Context) error {
	if _, err := s.pool.Exec(ctx, s.sql(`DELETE FROM {prefix}_sign_ins WHERE until <= now()`)); err != nil {
		return fmt.Errorf("delete the old sign-ins: %w", err)
	}
	return nil
}
