package officeext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// aged is a store whose deliveries can be made older.
type aged struct {
	Store
	age func(t *testing.T, d time.Duration)
}

func memoryForTest(*testing.T) aged {
	m := NewMemoryStore()
	return aged{m, func(_ *testing.T, d time.Duration) {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, x := range m.deliveries {
			x.begun = x.begun.Add(-d)
		}
	}}
}

const testCipherKey = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

// postgresForTest opens a store in a schema emptied first. The DSN is that of
// a role made as an extension's is, whose search path is a schema of its own.
func postgresForTest(t *testing.T, migrations ...string) *PostgresStore {
	t.Helper()
	dsn := os.Getenv("OFFICE_EXT_TEST_DSN")
	if dsn == "" {
		t.Skip("OFFICE_EXT_TEST_DSN is not set")
	}
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(t.Context(), `DO $$ DECLARE r record; BEGIN
		FOR r IN SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND tablename LIKE 'acme\_%' LOOP
			EXECUTE format('DROP TABLE %I CASCADE', r.tablename); END LOOP; END $$`); err != nil {
		t.Fatal(err)
	}
	return openForTest(t, testCipherKey, migrations...)
}

func openForTest(t *testing.T, key string, migrations ...string) *PostgresStore {
	t.Helper()
	s, err := OpenPostgres(t.Context(), PostgresConfig{URL: os.Getenv("OFFICE_EXT_TEST_DSN"), Key: key, Manifest: testManifest, Migrations: migrations})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestMemoryStore(t *testing.T) { testStore(t, memoryForTest) }

func TestPostgresStore_Integration(t *testing.T) {
	testStore(t, func(t *testing.T) aged {
		s := postgresForTest(t)
		return aged{s, func(t *testing.T, d time.Duration) {
			if _, err := s.pool.Exec(t.Context(), s.sql(`UPDATE {prefix}_deliveries SET begun_at = begun_at - make_interval(secs => $1)`), d.Seconds()); err != nil {
				t.Fatal(err)
			}
		}}
	})
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func testStore(t *testing.T, open func(*testing.T) aged) {
	ctx := t.Context()
	other := "00000000-0000-4000-8000-000000000000"
	rec := Record{ID: testInstallation, Version: "1.0.0", OfficeURL: "https://a.example", Key: testKey, SigningSecret: testSecret}
	fresh := func(t *testing.T) aged {
		s := open(t)
		for _, r := range []Record{rec, {ID: other, Version: "1.0.0", OfficeURL: "https://b.example", Key: "k2", SigningSecret: "s2"}} {
			if err := s.Save(ctx, r); err != nil {
				t.Fatal(err)
			}
		}
		return s
	}
	t.Run("a new key keeps the settings", func(t *testing.T) {
		s := fresh(t)
		if err := s.SaveSettings(ctx, rec.ID, "1.1.0", json.RawMessage(`{"a":1}`)); err != nil {
			t.Fatal(err)
		}
		next := rec
		next.Key, next.Version = "new", "1.2.0"
		if err := s.Save(ctx, next); err != nil {
			t.Fatal(err)
		}
		got := must(s.Load(ctx, rec.ID))(t)
		if got.Key != "new" || got.Version != "1.2.0" || got.SigningSecret != testSecret || got.OfficeURL != rec.OfficeURL || string(got.Settings) != `{"a":1}` {
			t.Errorf("got key %s version %s settings %s", got.Key, got.Version, got.Settings)
		}
		if n := len(must(s.List(ctx))(t)); n != 2 {
			t.Errorf("%d installations", n)
		}
	})
	t.Run("one of many begins", func(t *testing.T) {
		s := fresh(t)
		var began atomic.Int32
		var all sync.WaitGroup
		for range 12 {
			all.Go(func() {
				a, err := s.Begin(ctx, rec.ID, testDelivery)
				if err != nil || a.Done {
					t.Errorf("%+v %v", a, err)
				}
				if a.Token != "" {
					began.Add(1)
				}
			})
		}
		all.Wait()
		if began.Load() != 1 {
			t.Errorf("%d began", began.Load())
		}
		if a := must(s.Begin(ctx, other, testDelivery))(t); a.Token == "" {
			t.Error("another installation's delivery was taken for this one")
		}
	})
	t.Run("done is kept 30 days with its answer", func(t *testing.T) {
		s := fresh(t)
		a := must(s.Begin(ctx, rec.ID, testDelivery))(t)
		if err := s.Finish(ctx, a, []byte("yes")); err != nil {
			t.Fatal(err)
		}
		s.age(t, deliveryKept-time.Hour)
		if b := must(s.Begin(ctx, rec.ID, testDelivery))(t); !b.Done || string(b.Answer) != "yes" || b.Token != "" {
			t.Errorf("before 30 days: %+v", b)
		}
		s.age(t, 2*time.Hour)
		if b := must(s.Begin(ctx, rec.ID, testDelivery))(t); b.Token == "" {
			t.Errorf("after 30 days: %+v", b)
		}
	})
	t.Run("released begins again", func(t *testing.T) {
		s := fresh(t)
		a := must(s.Begin(ctx, rec.ID, testDelivery))(t)
		if err := s.Release(ctx, a); err != nil {
			t.Fatal(err)
		}
		if b := must(s.Begin(ctx, rec.ID, testDelivery))(t); b.Token == "" {
			t.Error("still taken")
		}
	})
	t.Run("a process that died frees it after 5 minutes", func(t *testing.T) {
		s := fresh(t)
		dead := must(s.Begin(ctx, rec.ID, testDelivery))(t)
		s.age(t, attemptLease-10*time.Second)
		if b := must(s.Begin(ctx, rec.ID, testDelivery))(t); b.Token != "" || b.Done {
			t.Errorf("too early: %+v", b)
		}
		s.age(t, 11*time.Second)
		next := must(s.Begin(ctx, rec.ID, testDelivery))(t)
		if next.Token == "" {
			t.Fatal("still taken")
		}
		if err := errors.Join(s.Finish(ctx, dead, nil), s.Release(ctx, dead)); err != nil {
			t.Fatal(err)
		}
		if b := must(s.Begin(ctx, rec.ID, testDelivery))(t); b.Done || b.Token != "" {
			t.Errorf("the dead attempt changed the next one: %+v", b)
		}
	})
	t.Run("a connection is one of its installation", func(t *testing.T) {
		s := fresh(t)
		c, ok := s.Store.(ConnectionStore)
		if !ok {
			t.Fatal("it keeps none")
		}
		for _, id := range []string{rec.ID, other} {
			for _, settings := range []string{`{"password":"old"}`, `{"password":"hunter2"}`} {
				if err := c.SaveConnection(ctx, id, Connection{ID: testDelivery, Settings: json.RawMessage(settings)}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := must(c.LoadConnection(ctx, rec.ID, testDelivery))(t); got.Setting("password") != "hunter2" || strings.Contains(fmt.Sprintf("%v %+v %#v", got, got, got), "hunter2") {
			t.Errorf("got %s", got.Settings)
		}
		if err := c.EraseConnection(ctx, other, testDelivery); err != nil {
			t.Fatal(err)
		}
		if _, err := c.LoadConnection(ctx, other, testDelivery); !errors.Is(err, ErrUnknownConnection) {
			t.Errorf("erased, and still there: %v", err)
		}
		if n := len(must(c.ListConnections(ctx, rec.ID))(t)); n != 1 {
			t.Errorf("%d connections", n)
		}
		if err := s.Erase(ctx, rec.ID); err != nil {
			t.Fatal(err)
		}
		if n := len(must(c.ListConnections(ctx, rec.ID))(t)); n != 0 {
			t.Errorf("%d connections outlived their installation", n)
		}
		if err := c.SaveConnection(ctx, rec.ID, Connection{ID: testDelivery, Settings: json.RawMessage(`{}`)}); !errors.Is(err, ErrUnknownInstallation) {
			t.Errorf("of no installation: %v", err)
		}
	})
	t.Run("erase leaves nothing of it", func(t *testing.T) {
		s := fresh(t)
		a := must(s.Begin(ctx, rec.ID, testDelivery))(t)
		must(s.Begin(ctx, other, testDelivery))(t)
		if err := s.Erase(ctx, rec.ID); err != nil {
			t.Fatal(err)
		}
		_, load := s.Load(ctx, rec.ID)
		_, begin := s.Begin(ctx, rec.ID, testDelivery)
		for _, err := range []error{load, begin, s.SaveSettings(ctx, rec.ID, "1.0.0", json.RawMessage(`{}`))} {
			if !errors.Is(err, ErrUnknownInstallation) {
				t.Errorf("got %v", err)
			}
		}
		if err := errors.Join(s.Finish(ctx, a, nil), s.Erase(ctx, rec.ID)); err != nil {
			t.Error(err)
		}
		if b := must(s.Begin(ctx, other, testDelivery))(t); b.Token != "" {
			t.Error("the other installation's delivery was erased too")
		}
	})
}

func TestPostgresKeepsSecretsEncryptedAndBound_Integration(t *testing.T) {
	s := postgresForTest(t)
	ctx := t.Context()
	other := "00000000-0000-4000-8000-000000000000"
	for _, id := range []string{testInstallation, other} {
		if err := errors.Join(s.Save(ctx, Record{ID: id, Version: "1.0.0", OfficeURL: "https://a.example", Key: testKey, SigningSecret: testSecret}),
			s.SaveSettings(ctx, id, "1.0.0", json.RawMessage(`{"password":"hunter2"}`))); err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := s.pool.Query(ctx, s.sql(`SELECT office_key || signing_secret || settings FROM {prefix}_installations`))
	for _, raw := range must(pgx.CollectRows(rows, pgx.RowTo[[]byte]))(t) {
		for _, secret := range []string{testKey, testSecret, "hunter2"} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("%s is readable in the table", secret)
			}
		}
	}
	if _, err := s.pool.Exec(ctx, s.sql(`UPDATE {prefix}_installations SET office_key = (SELECT office_key FROM {prefix}_installations WHERE id = $1) WHERE id = $2`), other, testInstallation); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(ctx, testInstallation); err == nil {
		t.Error("a key moved from another installation was read")
	}
	_, err := OpenPostgres(ctx, PostgresConfig{URL: os.Getenv("OFFICE_EXT_TEST_DSN"), Key: strings.Repeat("ff", 32), Manifest: testManifest})
	if err == nil || !strings.Contains(err.Error(), "not written with this encryption key") {
		t.Errorf("another encryption key: %v", err)
	}
}

func TestPostgresMigratesOnceWithTwoInstancesAtOnce_Integration(t *testing.T) {
	own := []string{
		`CREATE TABLE acme_mail_threads (installation_id uuid NOT NULL REFERENCES acme_mail_installations (id) ON DELETE CASCADE, card text); CREATE INDEX ON acme_mail_threads (card)`,
		`ALTER TABLE acme_mail_threads ADD COLUMN subject text`,
	}
	first := postgresForTest(t)
	if _, err := first.pool.Exec(t.Context(), `DROP TABLE acme_mail_sign_ins, acme_mail_connections, acme_mail_deliveries, acme_mail_installations, acme_mail_migrations`); err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for range 2 {
		all.Go(func() {
			s, err := OpenPostgres(t.Context(), PostgresConfig{URL: os.Getenv("OFFICE_EXT_TEST_DSN"), Key: testCipherKey, Manifest: testManifest, Migrations: own})
			if err != nil {
				t.Error(err)
				return
			}
			s.Close()
		})
	}
	all.Wait()
	s := openForTest(t, testCipherKey, own...)
	ctx := t.Context()
	var outside, ran int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE tablename NOT LIKE 'acme\_mail\_%') FROM pg_tables WHERE schemaname = current_schema()`).Scan(&outside); err != nil || outside != 0 {
		t.Errorf("%d tables without the prefix, %v", outside, err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM acme_mail_migrations`).Scan(&ran); err != nil || ran != len(kitMigrations)+2 {
		t.Errorf("%d migrations ran, %v", ran, err)
	}
	if got := s.pool.Config().MaxConns; got != poolConnections {
		t.Errorf("%d connections", got)
	}

	if err := s.Save(ctx, Record{ID: testInstallation, Version: "1.0.0", OfficeURL: "https://a.example", Key: "k", SigningSecret: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO acme_mail_threads VALUES ($1, 'c', 's')`, testInstallation); err != nil {
		t.Fatal(err)
	}
	if err := s.Erase(ctx, testInstallation); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM acme_mail_threads`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows of the service's own table left, %v", left, err)
	}
	if err := Serve(ctx, Config{Manifest: bytes.Replace(testManifest, []byte("acme_mail"), []byte("acme_post"), 1), Offices: []string{"https://a.example"}, Store: s}, &bare{}); err == nil {
		t.Error("a store of another prefix was taken")
	}
}

func TestAMigrationThatFailsLeavesNothing_Integration(t *testing.T) {
	first := postgresForTest(t)
	_, err := OpenPostgres(t.Context(), PostgresConfig{URL: os.Getenv("OFFICE_EXT_TEST_DSN"), Key: testCipherKey, Manifest: testManifest, Migrations: []string{`CREATE TABLE acme_mail_half (a int)`, `not SQL`}})
	if err == nil || !strings.Contains(err.Error(), "migration own 2") {
		t.Errorf("got %v", err)
	}
	var there bool
	if err := first.pool.QueryRow(t.Context(), `SELECT to_regclass('acme_mail_half') IS NOT NULL`).Scan(&there); err != nil || there {
		t.Errorf("half a migration stayed: %v %v", there, err)
	}
}

func TestAnEncryptionKeyIsWhole(t *testing.T) {
	for _, key := range []string{"", "ab", strings.Repeat("a", 63), strings.Repeat("zz", 32), strings.Repeat("ab", 33)} {
		if _, err := OpenPostgres(t.Context(), PostgresConfig{Key: key, Manifest: testManifest}); err == nil || !strings.Contains(fmt.Sprint(err), "64 hexadecimal") {
			t.Errorf("%d characters: %v", len(key), err)
		}
	}
}

func TestAStoppedInstallationKeepsItsSecretOnly(t *testing.T) {
	stores := map[string]Store{"memory": NewMemoryStore()}
	if os.Getenv("OFFICE_EXT_TEST_DSN") != "" {
		stores["postgres"] = postgresForTest(t)
	}
	for name, s := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			rec := Record{ID: testInstallation, Version: "1.0.0", OfficeURL: "https://acme.office.example", Key: testKey, SigningSecret: testSecret}
			if err := errors.Join(s.Erase(ctx, rec.ID), s.Save(ctx, rec), s.SaveSettings(ctx, rec.ID, "1.0.0", json.RawMessage(`{"password":"hunter2"}`)),
				s.(ConnectionStore).SaveConnection(ctx, rec.ID, Connection{ID: testDelivery, Settings: json.RawMessage(`{}`)}), s.(KeepingStore).Stop(ctx, rec.ID)); err != nil {
				t.Fatal(err)
			}
			got, err := s.Load(ctx, rec.ID)
			if err != nil || got.Key != "" || got.Settings != nil || got.SigningSecret != testSecret {
				t.Errorf("key %t, settings %t: %v", got.Key != "", got.Settings != nil, err)
			}
			if all, err := s.(ConnectionStore).ListConnections(ctx, rec.ID); err != nil || len(all) != 0 {
				t.Errorf("%d accounts are left: %v", len(all), err)
			}
			if err := s.(KeepingStore).Stop(ctx, testDelivery); !errors.Is(err, ErrUnknownInstallation) {
				t.Errorf("of no installation: %v", err)
			}
		})
	}
}

func TestAServiceUpToDateNeedsNoRightOnItsTables_Integration(t *testing.T) {
	own := []string{`CREATE TABLE acme_mail_threads (card text)`}
	s := postgresForTest(t, own...)
	ctx := t.Context()
	if _, err := s.pool.Exec(ctx, `DROP ROLE IF EXISTS acme_mail_service; CREATE ROLE acme_mail_service LOGIN;
		GRANT USAGE ON SCHEMA public TO acme_mail_service; REVOKE CREATE ON SCHEMA public FROM PUBLIC;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO acme_mail_service`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn, err := pgx.Connect(context.Background(), os.Getenv("OFFICE_EXT_TEST_DSN"))
		if err == nil {
			_, err = conn.Exec(context.Background(), `DROP OWNED BY acme_mail_service; DROP ROLE acme_mail_service`)
			_ = conn.Close(context.Background())
		}
		if err != nil {
			t.Error(err)
		}
	})
	u, err := url.Parse(os.Getenv("OFFICE_EXT_TEST_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.User("acme_mail_service")
	open := func(own []string) (*PostgresStore, error) {
		return OpenPostgres(ctx, PostgresConfig{URL: u.String(), Key: testCipherKey, Manifest: testManifest, Migrations: own})
	}
	low, err := open(own)
	if err != nil {
		t.Fatal(err)
	}
	defer low.Close()
	if err := low.Save(ctx, Record{ID: testInstallation, Version: "1.0.0", OfficeURL: "https://a.example", Key: "k", SigningSecret: "s"}); err != nil {
		t.Error(err)
	}
	if _, err := low.pool.Exec(ctx, `TRUNCATE acme_mail_threads`); err == nil {
		t.Error("it emptied a table")
	}
	if _, err := open(append(own, `CREATE TABLE acme_mail_more (card text)`)); err == nil {
		t.Error("it made a table")
	}
}

func TestTablesOnlyEndsWithoutServing(t *testing.T) {
	if err := Serve(t.Context(), Config{tablesOnly: true}, &bare{}); err != nil {
		t.Error(err)
	}
}
