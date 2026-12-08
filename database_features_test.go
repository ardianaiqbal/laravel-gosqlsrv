package laravel_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/laraveltest"
	"go.laravel.com/lottery"
	"go.laravel.com/middleware"
	"go.laravel.com/model"
	"go.laravel.com/numeric"
	"go.laravel.com/rate"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// eachDatabase runs test with a configuration for a SQLite file, and for
// PostgreSQL and MySQL when LARAVEL_TEST_POSTGRES_URL and LARAVEL_TEST_MYSQL_URL
// are set, and a connection on which the tables already exist.
func eachDatabase(t *testing.T, test func(t *testing.T, cfg *config.Config, conn *db.DB)) {
	t.Helper()

	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite://" + filepath.Join(t.TempDir(), "database.sqlite")},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, databaseDrivers...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			createFeatureTables(t, conn)

			cfg := laraveltest.Config()
			cfg.Database.URL = u.url
			cfg.Session.Table = "apptest_sessions"
			cfg.Cache.Table, cfg.Cache.LockTable = "apptest_cache", "apptest_cache_locks"
			test(t, cfg, conn)
		})
	}
}

var databaseDrivers = []db.Driver{sqlite.Driver, postgres.Driver, mysql.Driver, sqlserver.Driver}

func createFeatureTables(t *testing.T, conn *db.DB) {
	t.Helper()

	id, text, datetime := "integer primary key autoincrement", "text", "datetime"
	switch conn.Dialect() {
	case db.Postgres:
		id, datetime = "bigserial primary key", "timestamp(6)"
	case db.MySQL, db.MariaDB:
		id, text, datetime = "bigint unsigned auto_increment primary key", "mediumtext", "datetime(6)"
	case db.SQLServer:
		id, text, datetime = "bigint identity(1,1) primary key", "nvarchar(max)", "datetime2(6)"
	}
	key := conn.Dialect().Quote("key")

	for _, statement := range []string{
		"drop table if exists apptest_users",
		"drop table if exists apptest_teams",
		"drop table if exists apptest_sessions",
		"drop table if exists apptest_cache",
		"drop table if exists apptest_cache_locks",
		"create table apptest_teams (id " + id + ", name varchar(255) not null, archived_at varchar(255) null)",
		"create table apptest_users (id " + id + ", email varchar(255) not null unique)",
		"create table apptest_sessions (id varchar(255) primary key, user_id bigint null, ip_address varchar(45) null, user_agent " + text + " null, payload " + text + " not null, last_activity " + datetime + " not null)",
		"create table apptest_cache (" + key + " varchar(255) primary key, value " + text + " not null, expiration " + datetime + " not null)",
		"create table apptest_cache_locks (" + key + " varchar(255) primary key, owner varchar(255) not null, expiration " + datetime + " not null)",
		"insert into apptest_teams (name) values ('Laravel')",
		"insert into apptest_teams (name, archived_at) values ('Forge', '2026-01-01')",
		"insert into apptest_users (email) values ('taylor@laravel.com')",
		"insert into apptest_users (email) values ('abigail@laravel.com')",
	} {
		if _, err := conn.Exec(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

type joinTeam struct {
	Email  string `json:"email"`
	TeamID int64  `json:"team_id"`
}

func (f *joinTeam) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Unique("apptest_users", "email")),
		rule.Field(&f.TeamID, rule.Required, rule.Exists("apptest_teams", "id")),
	)
}

// joinActiveTeam is joinTeam for a team that isn't archived, by an email
// address that no user with the ID 2 or 3 has.
type joinActiveTeam joinTeam

func (f *joinActiveTeam) Rules() validation.Rules {
	return validation.For(f,
		// The filter's or stays in parentheses, or it would match user 2
		// whatever the email.
		rule.Field(&f.Email, rule.Required, rule.Email, rule.Unique("apptest_users", "email").WhereGroup(func(q *db.Query) *db.Query {
			return q.Where("id", "=", 3).OrWhere("id", "=", 2)
		})),
		rule.Field(&f.TeamID, rule.Required, rule.Exists("apptest_teams", "id").Where("archived_at", nil)),
	)
}

// joinTeamByName names an active team, by an email address that user 2
// doesn't have.
type joinTeamByName struct {
	Email string `json:"email"`
	Team  string `json:"team"`
}

func (f *joinTeamByName) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Unique("apptest_users", "email").Where("id", 2)),
		rule.Field(&f.Team, rule.Required, rule.Exists("apptest_teams", "name").Where("archived_at", nil)),
	)
}

type updateEmail struct {
	Email string `json:"email"`
}

func (f *updateEmail) Rules(r *web.Request) (validation.Rules, error) {
	id, err := r.PathInt("user")
	if err != nil {
		return validation.Rules{}, err
	}

	return validation.For(f, rule.Field(&f.Email, rule.Required, rule.Unique("apptest_users", "email").Ignore(id))), nil
}

type tagTeams struct {
	TeamIDs []int64 `json:"team_ids"`
}

func (f *tagTeams) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.TeamIDs, rule.Each(rule.Distinct, rule.Exists("apptest_teams", "id"))))
}

func membershipRoutes(route *routing.Router, _ *config.Config) {
	route.Post("/tagged-teams", func(r *web.Request) *web.Response {
		form, err := r.Validate[tagTeams]()
		if err != nil {
			return web.Fail(err)
		}
		return web.JSON(form.TeamIDs)
	})
	route.Post("/members", func(r *web.Request) *web.Response {
		if _, err := r.Validate[joinTeam](); err != nil {
			return web.Fail(err)
		}
		return web.NoContent()
	})
	route.Post("/active-members", func(r *web.Request) *web.Response {
		if _, err := r.Validate[joinActiveTeam](); err != nil {
			return web.Fail(err)
		}
		return web.NoContent()
	})
	route.Post("/members-by-name", func(r *web.Request) *web.Response {
		if _, err := r.Validate[joinTeamByName](); err != nil {
			return web.Fail(err)
		}
		return web.NoContent()
	})
	route.Put("/users/{user}/email", func(r *web.Request) *web.Response {
		if _, err := r.Validate[updateEmail](); err != nil {
			return web.Fail(err)
		}
		return web.NoContent()
	})
}

func TestUniqueAndExistsQueryTheRequestsDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := laraveltest.New(t, laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Routes:  laravel.Routes{API: membershipRoutes},
		})

		client.PostJSON("/api/members", map[string]any{"email": "taylor@laravel.com", "team_id": 99}).
			AssertStatus(422).
			AssertInvalidMessage("email", "The email has already been taken.").
			AssertInvalidMessage("team_id", "The selected team id is invalid.")

		client.PostJSON("/api/members", map[string]any{"email": "jess@laravel.com", "team_id": 1}).AssertNoContent()

		// A form sends the team as text.
		client.Post("/api/members", url.Values{"email": {"jess@laravel.com"}, "team_id": {"1"}}).AssertNoContent()
		client.Post("/api/members", url.Values{"email": {"jess@laravel.com"}, "team_id": {"99"}}).
			AssertInvalidMessage("team_id", "The selected team id is invalid.")

		// Where narrows the rows each rule looks at.
		client.PostJSON("/api/active-members", map[string]any{"email": "jess@laravel.com", "team_id": 2}).
			AssertStatus(422).
			AssertValid("email").
			AssertInvalidMessage("team_id", "The selected team id is invalid.")
		client.PostJSON("/api/active-members", map[string]any{"email": "abigail@laravel.com", "team_id": 1}).
			AssertInvalidMessage("email", "The email has already been taken.")

		// Where compares a column with a value, or with null.
		client.PostJSON("/api/members-by-name", map[string]any{"email": "abigail@laravel.com", "team": "Laravel"}).
			AssertStatus(422).
			AssertInvalidMessage("email", "The email has already been taken.").
			AssertValid("team")
		client.PostJSON("/api/members-by-name", map[string]any{"email": "taylor@laravel.com", "team": "Forge"}).
			AssertStatus(422).
			AssertValid("email").
			AssertInvalidMessage("team", "The selected team is invalid.")

		// An item a list leaves empty has no ID that Exists could check, so
		// it fails rather than reach the handler as team 0.
		client.PostJSON("/api/tagged-teams", map[string]any{"team_ids": []any{1, nil}}).
			AssertStatus(422).
			AssertJSONPath("errors", map[string][]string{"team_ids.1": {"The team_ids.1 field is required."}})
		client.Post("/api/tagged-teams", url.Values{"team_ids[]": {"1", ""}}).
			AssertStatus(422).
			AssertJSONPath("errors", map[string][]string{"team_ids.1": {"The team_ids.1 field is required."}})
		client.PostJSON("/api/tagged-teams", map[string]any{"team_ids": []any{1, 0}}).
			AssertJSONPath("errors", map[string][]string{"team_ids.1": {"The selected team_ids.1 is invalid."}})
		client.PostJSON("/api/tagged-teams", map[string]any{"team_ids": []any{1}}).AssertJSON([]int64{1})

		// Each user's own address is ignored, but not another user's.
		client.PutJSON("/api/users/1/email", map[string]any{"email": "taylor@laravel.com"}).AssertNoContent()
		client.PutJSON("/api/users/2/email", map[string]any{"email": "taylor@laravel.com"}).
			AssertInvalidMessage("email", "The email has already been taken.")
	})
}

type appTestUser struct {
	ID    int64
	Email string
}

func (appTestUser) TableName() string { return "apptest_users" }

type appTestTeam struct {
	ID         int64
	Name       string
	ArchivedAt *string
}

func (appTestTeam) TableName() string { return "apptest_teams" }

type joinModelTeam struct {
	Email   string  `json:"email"`
	TeamID  int64   `json:"team_id"`
	TeamIDs []int64 `json:"team_ids"`
}

func (f *joinModelTeam) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, model.Unique[appTestUser]()),
		rule.Field(&f.TeamID, rule.Required, model.Exists[appTestTeam]().Where("archived_at", nil)),
		rule.Field(&f.TeamIDs, rule.Each(rule.Distinct, model.Exists[appTestTeam]())),
	)
}

type updateModelEmail struct {
	Email string `json:"email"`
}

func (f *updateModelEmail) Rules(r *web.Request) (validation.Rules, error) {
	user, err := model.Find[appTestUser](r, r.PathValue("user"))
	if err != nil {
		return validation.Rules{}, err
	}

	return validation.For(f,
		rule.Field(&f.Email, rule.Required, rule.Email, model.Unique[appTestUser]().Ignore(user)),
	), nil
}

func TestModelUniqueAndExistsQueryTheRequestsDatabase(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		client := laraveltest.New(t, laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
				route.Post("/model-members", func(r *web.Request) *web.Response {
					if _, err := r.Validate[joinModelTeam](); err != nil {
						return web.Fail(err)
					}
					return web.NoContent()
				})
				route.Put("/model-users/{user}/email", func(r *web.Request) *web.Response {
					if _, err := r.Validate[updateModelEmail](); err != nil {
						return web.Fail(err)
					}
					return web.NoContent()
				})
			}},
		})

		client.PostJSON("/api/model-members", map[string]any{
			"email":    "taylor@laravel.com",
			"team_id":  2, // archived
			"team_ids": []any{1, 99},
		}).
			AssertStatus(422).
			AssertInvalidMessage("email", "The email has already been taken.").
			AssertInvalidMessage("team_id", "The selected team id is invalid.").
			AssertInvalidMessage("team_ids.1", "The selected team_ids.1 is invalid.")

		client.PostJSON("/api/model-members", map[string]any{
			"email":    "jess@laravel.com",
			"team_id":  1,
			"team_ids": []any{1, 2},
		}).AssertNoContent()

		// Ignore(user) skips the loaded user's own row using the model's ID.
		client.PutJSON("/api/model-users/1/email", map[string]any{"email": "taylor@laravel.com"}).AssertNoContent()
		client.PutJSON("/api/model-users/2/email", map[string]any{"email": "taylor@laravel.com"}).
			AssertInvalidMessage("email", "The email has already been taken.")
	})
}

type coercedRecord struct {
	ID       int64
	Code     int64
	Active   bool
	StartsAt time.Time
	Amount   numeric.Decimal
}

func (coercedRecord) TableName() string { return "apptest_coerced_records" }

type coercedDBRuleForm struct {
	Code     int64           `json:"code"`
	Active   bool            `json:"active"`
	StartsAt time.Time       `json:"starts_at"`
	Amount   numeric.Decimal `json:"amount"`
}

func (f *coercedDBRuleForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.Code, rule.Unique("apptest_coerced_records", "code"), model.Unique[coercedRecord]("code")),
		rule.Field(&f.Active, rule.Exists("apptest_coerced_records", "active"), model.Exists[coercedRecord]("active")),
		rule.Field(&f.StartsAt, rule.Unique("apptest_coerced_records", "starts_at"), model.Unique[coercedRecord]("starts_at")),
		rule.Field(&f.Amount, rule.Unique("apptest_coerced_records", "amount"), model.Unique[coercedRecord]("amount")),
	)
}

func TestDatabaseRulesUseBoundTypedValues(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if _, err := conn.Exec(ctx, "drop table if exists apptest_coerced_records"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(ctx, "apptest_coerced_records", func(table *db.Blueprint) {
			table.ID()
			table.BigInteger("code")
			table.Boolean("active")
			table.Timestamp("starts_at")
			table.Decimal("amount", 10, 2)
		}); err != nil {
			t.Fatal(err)
		}
		if err := model.Create(ctx, &coercedRecord{
			Code:     42,
			Active:   true,
			StartsAt: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
			Amount:   numeric.MustParse("10.00"),
		}); err != nil {
			t.Fatal(err)
		}

		client := validating[coercedDBRuleForm](t, cfg, "/coerced")

		// Non-canonical spellings ("+42", "yes", +01:00 offset, "+10.00") bind to
		// the exact stored values, so Unique must reject code/starts_at/amount
		// while Exists must accept active="yes".
		client.PostJSON("/api/coerced", map[string]any{
			"code":      "+42",
			"active":    "yes",
			"starts_at": "2026-01-01T13:00:00+01:00",
			"amount":    "+10.00",
		}).AssertStatus(422).
			AssertJSONPath("errors", map[string][]string{
				"code":      {"The code has already been taken."},
				"starts_at": {"The starts at has already been taken."},
				"amount":    {"The amount has already been taken."},
			})

		// Active="no" binds to false, which does not exist in the table.
		client.PostJSON("/api/coerced", map[string]any{
			"code":      "042",
			"active":    "no",
			"starts_at": "2026-01-02T12:00:00Z",
			"amount":    "20.00",
		}).AssertStatus(422).
			AssertJSONPath("errors", map[string][]string{
				"code":   {"The code has already been taken."},
				"active": {"The selected active is invalid."},
			})

		// Distinct values with active="on" pass all Unique and Exists checks.
		client.PostJSON("/api/coerced", map[string]any{
			"code":      "99",
			"active":    "on",
			"starts_at": "2026-01-02T12:00:00Z",
			"amount":    "20.00",
		}).AssertNoContent()
	})
}

// validating returns a client whose POST /api{path} validates its JSON body
// as F and responds 204 when it passes.
func validating[F any](t *testing.T, cfg *config.Config, path string) *laraveltest.Client {
	return laraveltest.New(t, laravel.Options{
		Config:  cfg,
		Drivers: databaseDrivers,
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post(path, func(r *web.Request) *web.Response {
				if _, err := r.Validate[F](); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	})
}

type highBitUintForm struct {
	ExistsID uint64 `json:"exists_id"`
	UniqueID uint64 `json:"unique_id"`
}

func (f *highBitUintForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.ExistsID, rule.Exists("apptest_hosts", "id")),
		rule.Field(&f.UniqueID, rule.Unique("apptest_hosts", "id")),
	)
}

func TestDatabaseRulesStandaloneTextUnmarshalerAndHighBitUint64(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if _, err := conn.Exec(ctx, "drop table if exists apptest_hosts"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(ctx, "apptest_hosts", func(table *db.Blueprint) {
			table.ID()
			table.String("ip")
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Table("apptest_hosts").Insert(ctx, db.Values{
			"ip": netip.MustParseAddr("2001:db8::1"),
		}); err != nil {
			t.Fatal(err)
		}

		// A form validated directly binds netip.Addr values in their canonical
		// form, so Unique and Exists match the stored address.
		type standaloneForm struct {
			UniqueIP netip.Addr `json:"unique_ip"`
			ExistsIP netip.Addr `json:"exists_ip"`
		}
		sf := standaloneForm{
			UniqueIP: netip.MustParseAddr("2001:0db8::0001"),
			ExistsIP: netip.MustParseAddr("2001:0db8:0000:0000::1"),
		}
		rules := validation.For(&sf,
			rule.Field(&sf.UniqueIP, rule.Unique("apptest_hosts", "ip")),
			rule.Field(&sf.ExistsIP, rule.Exists("apptest_hosts", "ip")),
		)
		errs, err := validation.Validator{Rules: rules}.Validate(ctx, validation.Input{
			Target: &sf,
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := errs.Messages("unique_ip"); len(got) == 0 {
			t.Fatalf("expected canonical IPv6 to fail Unique, got %v", errs)
		}
		if got := errs.Messages("exists_ip"); len(got) != 0 {
			t.Fatalf("expected canonical IPv6 to pass Exists, got %v", errs)
		}

		// A uint64 above math.MaxInt64 fails validation with 422 instead of 500.
		client := validating[highBitUintForm](t, cfg, "/uint-check")

		client.PostBody("/api/uint-check", "application/json",
			[]byte(`{"exists_id": 18446744073709551615, "unique_id": 18446744073709551615}`)).
			AssertStatus(422).
			AssertInvalid("exists_id", "unique_id")
	})
}

type textMarshalerOnlyStruct struct {
	Raw string `json:"raw"`
}

func (s textMarshalerOnlyStruct) MarshalText() ([]byte, error) {
	return []byte(s.Raw), nil
}

type textMarshalerAndScannerStruct struct {
	Raw string
}

func (s textMarshalerAndScannerStruct) MarshalText() ([]byte, error) {
	return []byte(s.Raw), nil
}

func (s *textMarshalerAndScannerStruct) UnmarshalText(b []byte) error {
	s.Raw = string(b)
	return nil
}

func (s *textMarshalerAndScannerStruct) Scan(src any) error {
	return nil
}

type textMarshalerOnlyDBRuleForm struct {
	UniqueObj     textMarshalerOnlyStruct       `json:"unique_obj"`
	ExistsObj     textMarshalerOnlyStruct       `json:"exists_obj"`
	UniqueScanner textMarshalerAndScannerStruct `json:"unique_scanner"`
	ExistsScanner textMarshalerAndScannerStruct `json:"exists_scanner"`
}

func (f *textMarshalerOnlyDBRuleForm) Rules() validation.Rules {
	return validation.For(f,
		rule.Field(&f.UniqueObj, rule.Unique("apptest_hosts", "ip")),
		rule.Field(&f.ExistsObj, rule.Exists("apptest_hosts", "ip")),
		rule.Field(&f.UniqueScanner, rule.Unique("apptest_hosts", "ip")),
		rule.Field(&f.ExistsScanner, rule.Exists("apptest_hosts", "ip")),
	)
}

func TestDatabaseValidationRulesRejectNonBindableTextMarshalerStructs(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		ctx := conn.Context(t.Context())
		if _, err := conn.Exec(ctx, "drop table if exists apptest_hosts"); err != nil {
			t.Fatal(err)
		}
		if err := conn.Schema().Create(ctx, "apptest_hosts", func(table *db.Blueprint) {
			table.ID()
			table.String("ip")
		}); err != nil {
			t.Fatal(err)
		}

		client := validating[textMarshalerOnlyDBRuleForm](t, cfg, "/tm-check")

		// A JSON-object struct implementing only MarshalText (no UnmarshalText) or a
		// struct implementing sql.Scanner without driver.Valuer cannot bind as a SQL
		// scalar and must fail validation with 422 rather than crashing with 500.
		client.PostBody("/api/tm-check", "application/json", []byte(`{
			"unique_obj": {"raw": "abc"},
			"exists_obj": {"raw": "abc"},
			"unique_scanner": "abc",
			"exists_scanner": "abc"
		}`)).
			AssertStatus(422).
			AssertInvalid("unique_obj", "exists_obj", "unique_scanner", "exists_scanner")
	})
}

func TestTheDatabaseSessionDriverKeepsSessionsInTheTable(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Session.Driver = "database"
		client := laraveltest.New(t, laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/remember", func(r *web.Request) *web.Response {
					r.Session().Put("locale", r.URL.Query().Get("locale"))
					return web.Text("remembered")
				})
				route.Get("/recall", func(r *web.Request) *web.Response {
					locale, _ := r.Session().Value[string]("locale")
					return web.Text("locale: " + locale)
				})
			}},
		})

		client.Get("/remember?locale=fr").AssertOK()
		client.Get("/recall").AssertSee("locale: fr")

		if count, err := conn.SelectOne[int64](t.Context(), "select count(*) from apptest_sessions where payload like ?", `%"locale":"fr"%`); err != nil || count != 1 {
			t.Fatalf("the sessions table has %d rows holding the locale (%v), want 1", count, err)
		}

		// A session idle past its lifetime is gone.
		stale := time.Now().Add(-cfg.Session.Lifetime - time.Minute)
		if _, err := conn.Exec(t.Context(), "update apptest_sessions set last_activity = ?", stale); err != nil {
			t.Fatal(err)
		}
		client.Get("/recall").AssertSee("locale: ").AssertDontSee("fr")
	})
}

func TestPreventStaleDatabaseReadsAcrossRequests(t *testing.T) {
	raw := os.Getenv("LARAVEL_TEST_POSTGRES_URL")
	if raw == "" {
		t.Skip("LARAVEL_TEST_POSTGRES_URL is not set")
	}
	conn, err := db.Open(db.Config{URL: raw}, postgres.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	endpoints := map[string]string{}
	for _, name := range []string{"primary", "replica"} {
		// Separate schemas let the replica keep the old row while the primary changes.
		schema := "apptest_stale_" + name
		if _, err := conn.Exec(t.Context(), "create schema "+schema); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = conn.Exec(context.Background(), "drop schema "+schema+" cascade") })
		for _, sql := range []string{
			"create table " + schema + ".posts (title text not null)",
			"insert into " + schema + ".posts values ('Original')",
			"create table " + schema + ".sessions (id varchar(255) primary key, user_id bigint, ip_address varchar(45), user_agent text, payload text not null, last_activity timestamp(6) not null)",
		} {
			if _, err := conn.Exec(t.Context(), sql); err != nil {
				t.Fatal(err)
			}
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		endpoints[name] = u.String()
	}
	cfg := laraveltest.Config()
	cfg.Session.Driver = "database"
	cfg.Database.URL = endpoints["primary"]
	cfg.Database.ReadHosts = []string{endpoints["replica"]}
	cfg.Database.Connections = map[string]config.Connection{
		"reporting": {URL: cfg.Database.URL, ReadHosts: cfg.Database.ReadHosts},
	}
	posts := db.Table("posts")
	rolledBack := errors.New("roll back the edit")
	edit := func(ctx context.Context, title string) error {
		_, err := posts.Update(ctx, db.Values{"title": title})
		return err
	}
	client := laraveltest.New(t, laravel.Options{
		Config: cfg, Drivers: []db.Driver{postgres.Driver},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(middleware.PreventStaleDatabaseReads{})
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(r *web.Request) *web.Response {
				titles, err := posts.Pluck[string](r, "title")
				if err != nil {
					return web.Fail(err)
				}
				reporting, err := posts.Pluck[string](db.Connection(r, "reporting"), "title")
				if err != nil {
					return web.Fail(err)
				}
				return web.JSON(map[string][]string{"default": titles, "reporting": reporting})
			})
			route.Post("/posts", func(r *web.Request) *web.Response {
				var err error
				switch r.URL.Query().Get("edit") {
				case "direct":
					err = edit(r, "Edited")
				case "savepoint":
					err = db.Transaction(r, func(ctx context.Context) error {
						return db.Transaction(ctx, func(ctx context.Context) error {
							_, err := db.SelectOne[string](ctx, "update posts set title = ? returning title", "Committed")
							return err
						})
					})
				case "rolled-back-savepoint":
					err = db.Transaction(r, func(ctx context.Context) error {
						err := db.Transaction(ctx, func(ctx context.Context) error {
							if err := edit(ctx, "Discarded"); err != nil {
								return err
							}
							return rolledBack
						})
						if errors.Is(err, rolledBack) {
							return nil
						}
						return err
					})
				case "read-only":
					err = db.Transaction(r, func(ctx context.Context) error {
						_, err := posts.LockForUpdate().Pluck[string](ctx, "title")
						return err
					})
				case "failed":
					if _, err := posts.Update(r, db.Values{"title": nil}); err == nil {
						return web.Text("the write unexpectedly succeeded")
					}
				case "reporting":
					err = edit(db.Connection(r, "reporting"), "Reporting edit")
				}
				if err != nil {
					return web.Fail(err)
				}
				return web.Redirect("/posts")
			})
		}},
	}, laraveltest.Lottery(lottery.AlwaysWin)).Freeze()
	want := func(title string) map[string][]string {
		return map[string][]string{"default": {title}, "reporting": {"Original"}}
	}

	client.Get("/posts").AssertOK().AssertExactJSON(want("Original"))
	client.Post("/posts?edit=direct", nil).AssertOK().AssertExactJSON(want("Edited"))
	client.NewBrowser().Get("/posts").AssertOK().AssertExactJSON(want("Original"))
	client.Travel(1999 * time.Millisecond).Get("/posts").AssertOK().AssertExactJSON(want("Edited"))
	client.Travel(time.Millisecond).Get("/posts").AssertOK().AssertExactJSON(want("Original"))

	for _, edit := range []string{"read-only", "failed", "rolled-back-savepoint", "reporting"} {
		client.Post("/posts?edit="+edit, nil).AssertOK().AssertExactJSON(want("Original"))
	}
	client.Post("/posts?edit=savepoint", nil).AssertOK().AssertExactJSON(want("Committed"))
}

func TestTheSessionLotteryDecidesWhenExpiredSessionsAreRemoved(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Session.Driver = "database"
		stale := time.Now().Add(-cfg.Session.Lifetime - time.Minute)
		insert := "insert into apptest_sessions (id, payload, last_activity) values ('" + strings.Repeat("s", 40) + "', '{}', ?)"
		if _, err := conn.Exec(t.Context(), insert, stale); err != nil {
			t.Fatal(err)
		}
		visit := func(results lottery.Results) {
			options := laravel.Options{Config: cfg, Drivers: databaseDrivers, Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/", func(r *web.Request) *web.Response { return web.Text("ok") })
			}}}
			// The first visit starts a session, and the second, which has
			// one, draws for the cleanup.
			client := laraveltest.New(t, options, laraveltest.Lottery(results))
			client.Get("/").AssertOK()
			client.Get("/").AssertOK()
		}

		visit(lottery.AlwaysLose)
		if count, err := conn.SelectOne[int64](t.Context(), "select count(*) from apptest_sessions where last_activity = ?", stale); err != nil || count != 1 {
			t.Fatalf("after a lost draw, %d expired sessions remain (%v), want 1", count, err)
		}

		visit(lottery.AlwaysWin)
		if count, err := conn.SelectOne[int64](t.Context(), "select count(*) from apptest_sessions where last_activity = ?", stale); err != nil || count != 0 {
			t.Errorf("after a won draw, %d expired sessions remain (%v), want 0", count, err)
		}
	})
}

func TestTheDatabaseCacheStoreIsSharedByApplications(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Cache.Store = "database"
		visits := func(route *routing.Router, _ *config.Config) {
			route.Get("/visits", func(r *web.Request) *web.Response {
				total, err := cache.IncrementOrAdd(r, "visits", 1, time.Hour)
				if err != nil {
					return web.Fail(err)
				}
				return web.Text(strconv.FormatInt(total, 10))
			})
		}
		options := laravel.Options{Config: cfg, Drivers: databaseDrivers, Routes: laravel.Routes{API: visits}}

		first, second := laraveltest.New(t, options), laraveltest.New(t, options)
		first.Get("/api/visits").AssertSee("1")
		second.Get("/api/visits").AssertSee("2")

		if value, err := conn.SelectOne[string](t.Context(), "select value from apptest_cache where "+conn.Dialect().Quote("key")+" = ?", "laravel_cache_visits"); err != nil || value != "2" {
			t.Errorf("the cache table holds %q (%v) under the prefixed key, want 2", value, err)
		}
	})
}

func TestNamedReachesAnotherCacheStoreBesideTheDefault(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Cache.Store = "memory"
		ctx := laraveltest.New(t, laravel.Options{Config: cfg, Drivers: databaseDrivers}).Context()

		if err := cache.Use("database").Put(ctx, "report", "ready", time.Hour); err != nil {
			t.Fatal(err)
		}
		if value, err := conn.SelectOne[string](t.Context(), "select value from apptest_cache where "+conn.Dialect().Quote("key")+" = ?", "laravel_cache_report"); err != nil || value != `"ready"` {
			t.Errorf("the cache table holds %q (%v) under the prefixed key, want \"ready\"", value, err)
		}
		if has, _ := cache.Has(ctx, "report"); has {
			t.Error("the default memory store has the value written to the database store")
		}

		if err := cache.Put(ctx, "theme", "dark", time.Hour); err != nil {
			t.Fatal(err)
		}
		if got, ok, _ := cache.Use("memory").Get[string](ctx, "theme"); got != "dark" || !ok {
			t.Errorf("Use(memory) read %q, %t, want the default store's dark", got, ok)
		}
		if got, ok, _ := cache.Use("database").Get[string](ctx, "report"); got != "ready" || !ok {
			t.Errorf("a second Use(database) read %q, %t, want ready", got, ok)
		}
		if got, ok, _ := cache.Use("failover").Get[string](ctx, "report"); got != "ready" || !ok {
			t.Errorf("Use(failover) read %q, %t, want the database store's ready, the first that CACHE_FAILOVER_STORES lists", got, ok)
		}

		defer func() {
			want := `laravel: cache.Use is given "memcached", which isn't a cache store: use memory, database, redis, failover, or discard`
			if message, _ := recover().(string); !strings.HasPrefix(message, want) {
				t.Errorf("Use(memcached) panicked with %q, want %q", message, want)
			}
		}()
		_, _ = cache.Use("memcached").Has(ctx, "report")
	})
}

func throttledRoutes(route *routing.Router, _ *config.Config) {
	ok := func(*web.Request) *web.Response { return web.Text("ok") }
	minute := rate.PerMinute(3)

	route.Middleware(middleware.Throttle{Limit: minute}).Group(func(route *routing.Router) {
		route.Get("/messages", ok)
		route.Get("/comments", ok)
	})
	route.Middleware(middleware.Throttle{Limit: minute, Bucket: "uploads"}).Get("/uploads", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(10), Bucket: "signups", Global: true}).Get("/signups", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(10), And: []rate.Limit{rate.PerHour(2)}}).Get("/exports", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(3), Bucket: "reports"}).Get("/reports/free", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(30), Bucket: "reports"}).Get("/reports/pro", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(5), By: "team:42"}).Get("/team", ok)
	route.Middleware(middleware.Throttle{Limit: rate.PerMinute(10)}).Get("/invites", func(r *web.Request) *web.Response {
		if _, err := rate.Attempt(r, "invites", rate.PerHour(1)); err != nil {
			return web.Fail(err)
		}
		return web.Text("sent")
	})
}

// from sends a GET request from another client's address.
func from(client *webtest.Client, ip, path string) *webtest.Response {
	request := httptest.NewRequest("GET", path, nil)
	request.RemoteAddr = ip + ":1234"
	request.Header.Set("Accept", "application/json")

	return client.Do(request)
}

func TestThrottleLimitsEachClientsRequests(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	for remaining := 2; remaining >= 0; remaining-- {
		client.GetJSON("/api/messages").AssertOK().
			AssertHeader("X-RateLimit-Limit", "3").
			AssertHeader("X-RateLimit-Remaining", strconv.Itoa(remaining))
	}

	// Three a minute gives one back every 20 seconds.
	client.GetJSON("/api/messages").
		AssertStatus(429).
		AssertJSONPath("message", "Too Many Attempts.").
		AssertHeader("Retry-After", "20").
		AssertHeader("X-RateLimit-Remaining", "0")

	// Routes with the same limit share the count, unless a bucket keeps
	// them apart, and another client has a count of its own.
	client.GetJSON("/api/comments").AssertStatus(429)
	client.GetJSON("/api/uploads").AssertOK().AssertHeader("X-RateLimit-Remaining", "2")
	from(client.Client, "203.0.113.7", "/api/messages").AssertOK().AssertHeader("X-RateLimit-Remaining", "2")
}

func TestAGlobalThrottleCountsEveryClientTogether(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	client.GetJSON("/api/signups").AssertHeader("X-RateLimit-Remaining", "9")
	from(client.Client, "203.0.113.7", "/api/signups").AssertHeader("X-RateLimit-Remaining", "8")
}

func TestABucketKeepsItsCountWhenItsLimitChanges(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	client.GetJSON("/api/reports/free").AssertOK()
	client.GetJSON("/api/reports/free").AssertOK().AssertHeader("X-RateLimit-Remaining", "1")

	// The client's plan grew tenfold, and the client had used two thirds
	// of its limit, so it carries over as two thirds of the new limit
	// rather than a count that starts again from zero.
	res := client.GetJSON("/api/reports/pro").AssertOK()
	if remaining := res.Header.Get("X-RateLimit-Remaining"); remaining == "29" {
		t.Errorf("%s requests remain, as if the bucket started a new count when its limit changed", remaining)
	}
}

func TestAThrottleByAKeyCountsEveryoneWithTheKeyTogether(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	client.GetJSON("/api/team").AssertHeader("X-RateLimit-Remaining", "4")
	from(client.Client, "203.0.113.7", "/api/team").AssertHeader("X-RateLimit-Remaining", "3")
}

func TestARequestMustBeWithinEveryLimitOfAThrottle(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	client.GetJSON("/api/exports").AssertOK().AssertHeader("X-RateLimit-Limit", "2").AssertHeader("X-RateLimit-Remaining", "1")
	client.GetJSON("/api/exports").AssertOK()
	client.GetJSON("/api/exports").AssertStatus(429).AssertHeader("Retry-After", "1800")
}

func TestAHandlersOwnRateLimitRespondsWithItsHeaders(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: laravel.Routes{API: throttledRoutes}})

	client.GetJSON("/api/invites").AssertOK().AssertHeader("X-RateLimit-Remaining", "9")
	client.GetJSON("/api/invites").
		AssertStatus(429).
		AssertHeader("Retry-After", "3600").
		AssertHeader("X-RateLimit-Limit", "1").
		AssertHeader("X-RateLimit-Remaining", "0")
}

func TestThrottleCountsInTheDatabaseStore(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		cfg.Cache.Store = "database"
		options := laravel.Options{Config: cfg, Drivers: databaseDrivers, Routes: laravel.Routes{API: throttledRoutes}}

		// Two applications on one database share the counts, as two
		// servers would.
		first, second := laraveltest.New(t, options), laraveltest.New(t, options)
		first.GetJSON("/api/messages").AssertOK()
		second.GetJSON("/api/messages").AssertOK()
		first.GetJSON("/api/messages").AssertOK().AssertHeader("X-RateLimit-Remaining", "0")
		second.GetJSON("/api/messages").AssertStatus(429)
	})
}

func TestAStoreOfTheApplicationsOwnReplacesCacheStore(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Cache.Store = "memcached"
	own := cache.NewMemoryStore()

	client := laraveltest.New(t, laravel.Options{Config: cfg, Cache: own, Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
		route.Get("/remember", func(r *web.Request) *web.Response {
			if err := cache.Put(r, "theme", "dark", time.Minute); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		})
	}}})
	client.Get("/api/remember").AssertNoContent()

	if value, _ := own.Get(t.Context(), "laravel_cache_theme"); string(value) != `"dark"` {
		t.Errorf("the application's store holds %q under the prefixed key, want \"dark\"", value)
	}
}

func TestAnUnknownCacheStoreStopsTheApplication(t *testing.T) {
	for _, test := range []struct {
		store    string
		failover []string
		want     string
	}{
		{"memcached", nil, `laravel: CACHE_STORE is set to "memcached", which isn't a cache store: use memory, database, redis, failover, or discard, or set Options.Cache to a store of your own`},
		{"failover", []string{"memory", "memcached"}, `laravel: CACHE_FAILOVER_STORES lists "memcached", which isn't a cache store`},
		{"failover", []string{"failover"}, `laravel: CACHE_FAILOVER_STORES lists "failover", which isn't a cache store`},
		{"failover", []string{"database", "memory"}, `laravel: CACHE_FAILOVER_STORES lists database, but the application has no database`},
	} {
		cfg := laraveltest.Config()
		cfg.Cache.Store, cfg.Cache.FailoverStores = test.store, test.failover

		_, err := laravel.New(laravel.Options{Config: cfg})
		if err == nil || !strings.HasPrefix(err.Error(), test.want) {
			t.Errorf("with %s over %v, New returned %v, want %s", test.store, test.failover, err, test.want)
		}
	}
}

func TestTheFailoverStoreKeepsValuesInItsFirstStoreThatWorks(t *testing.T) {
	for _, test := range []struct {
		stores []string
		kept   bool
	}{
		{[]string{"discard", "memory"}, false},
		{[]string{"memory", "discard"}, true},
	} {
		cfg := laraveltest.Config()
		cfg.Cache.Store, cfg.Cache.FailoverStores = "failover", test.stores
		ctx := laraveltest.New(t, laravel.Options{Config: cfg}).Context()

		if err := cache.Put(ctx, "theme", "dark", time.Minute); err != nil {
			t.Fatal(err)
		}
		if has, err := cache.Has(ctx, "theme"); has != test.kept || err != nil {
			t.Errorf("over %v, the value was kept: %t (%v), want %t: it must reach only the first store", test.stores, has, err, test.kept)
		}
	}
}
