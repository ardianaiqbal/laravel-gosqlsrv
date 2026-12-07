package session_test

import (
	"os"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/session"
)

// eachDatabase runs test with a sessions table on SQLite, and on PostgreSQL
// and MySQL when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL are set.
func eachDatabase(t *testing.T, test func(t *testing.T, conn *db.DB, store *session.DatabaseStore)) {
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite::memory:"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })

			payload, datetime := "text", "datetime"
			switch conn.Dialect() {
			case db.Postgres:
				datetime = "timestamp(6)"
			case db.MySQL, db.MariaDB:
				datetime = "datetime(6)"
			case db.SQLServer:
				payload, datetime = "nvarchar(max)", "datetime2(6)"
			}
			for _, statement := range []string{
				"drop table if exists sessiontest_sessions",
				"create table sessiontest_sessions (id varchar(255) primary key, user_id bigint null, ip_address varchar(45) null, user_agent text null, payload " + payload + " not null, last_activity " + datetime + " not null)",
			} {
				if _, err := conn.Exec(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}

			test(t, conn, session.NewDatabaseStore(conn, "sessiontest_sessions", time.Hour))
		})
	}
}

func TestTheDatabaseStoreCollectsOnlyExpiredSessions(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, store *session.DatabaseStore) {
		ctx := t.Context()
		fresh, stale, gone := session.NewID(), session.NewID(), session.NewID()
		for _, id := range []string{fresh, stale, gone} {
			if err := store.Write(ctx, id, []byte(`{"id":"`+id+`"}`), session.Write{}); err != nil {
				t.Fatal(err)
			}
		}
		// A second write replaces the first.
		if err := store.Write(ctx, fresh, []byte(`{"cart":3}`), session.Write{}); err != nil {
			t.Fatal(err)
		}
		if err := store.Destroy(ctx, gone); err != nil {
			t.Fatal(err)
		}
		idle := time.Now().Add(-time.Hour - time.Minute)
		if _, err := conn.Exec(ctx, "update sessiontest_sessions set last_activity = ? where id = ?", idle, stale); err != nil {
			t.Fatal(err)
		}

		if payload, err := store.Read(ctx, stale); payload != nil || err != nil {
			t.Errorf("an expired session read as %q (%v), want nothing", payload, err)
		}
		if err := store.CollectGarbage(ctx); err != nil {
			t.Fatal(err)
		}

		ids, err := conn.Select[string](ctx, "select id from sessiontest_sessions")
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != fresh {
			t.Errorf("the table holds %v, want only the fresh session", ids)
		}
		if payload, err := store.Read(ctx, fresh); string(payload) != `{"cart":3}` || err != nil {
			t.Errorf("the fresh session read as %q (%v)", payload, err)
		}
	})
}

func TestTheDatabaseStoreKeepsADestroyedSessionDestroyed(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, store *session.DatabaseStore) {
		ctx := t.Context()
		kept, destroyed := session.NewID(), session.NewID()
		client := session.Write{IP: "203.0.113.7", UserAgent: "Mozilla/5.0"}
		for _, id := range []string{kept, destroyed} {
			if err := store.Write(ctx, id, []byte(`{"cart":1}`), client); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Destroy(ctx, destroyed); err != nil {
			t.Fatal(err)
		}

		again := session.Write{Existing: true, IP: "198.51.100.2", UserAgent: "curl/8.0"}
		for _, id := range []string{kept, destroyed} {
			if err := store.Write(ctx, id, []byte(`{"cart":2}`), again); err != nil {
				t.Fatal(err)
			}
		}

		if payload, err := store.Read(ctx, destroyed); payload != nil || err != nil {
			t.Errorf("the destroyed session read as %q (%v), want nothing", payload, err)
		}
		if payload, err := store.Read(ctx, kept); string(payload) != `{"cart":2}` || err != nil {
			t.Errorf("the kept session read as %q (%v), want the second write", payload, err)
		}
		type clientRow struct {
			IPAddress string
			UserAgent string
		}
		rows, err := db.Table("sessiontest_sessions").On(conn).Select("ip_address", "user_agent").Get[clientRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].IPAddress != "198.51.100.2" || rows[0].UserAgent != "curl/8.0" {
			t.Errorf("the table holds %+v, want the kept session with the latest client", rows)
		}
	})
}

func TestTheDatabaseStoreEndsAUsersOtherSessions(t *testing.T) {
	eachDatabase(t, func(t *testing.T, conn *db.DB, store *session.DatabaseStore) {
		ctx := t.Context()
		current, other, someoneElse, guest := session.NewID(), session.NewID(), session.NewID(), session.NewID()
		for id, user := range map[string]string{current: "7", other: "7", someoneElse: "8", guest: ""} {
			if err := store.Write(ctx, id, []byte(`{}`), session.Write{UserID: user}); err != nil {
				t.Fatal(err)
			}
		}

		if err := store.DestroyOthers(ctx, "7", current); err != nil {
			t.Fatal(err)
		}

		type sessionUserRow struct {
			ID     string
			UserID *int64
		}
		rows, err := db.Table("sessiontest_sessions").On(conn).Select("id", "user_id").Get[sessionUserRow](ctx)
		if err != nil {
			t.Fatal(err)
		}
		left := map[string]*int64{}
		for _, row := range rows {
			left[row.ID] = row.UserID
		}
		seven, eight := int64(7), int64(8)
		if diff := cmp.Diff(map[string]*int64{current: &seven, someoneElse: &eight, guest: nil}, left); diff != "" {
			t.Errorf("the sessions left (-want +got):\n%s", diff)
		}
	})
}
