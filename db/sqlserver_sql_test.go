package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

type sqlServerTestDriver struct{}

func (sqlServerTestDriver) Schemes() []string { return []string{"sqlserver"} }
func (sqlServerTestDriver) Open(Config) (*sql.DB, Dialect, error) {
	return sql.OpenDB(sqlServerTestConnector{}), SQLServer, nil
}
func (sqlServerTestDriver) Failure(error) Failure { return OtherFailure }
func (sqlServerTestDriver) Code(error) string     { return "" }

type sqlServerTestConnector struct{}

func (sqlServerTestConnector) Connect(context.Context) (driver.Conn, error) { return nil, nil }
func (sqlServerTestConnector) Driver() driver.Driver                        { return nil }

func openSQLServerTestDB(t *testing.T) *DB {
	t.Helper()
	conn, err := Open(Config{URL: "sqlserver://sa:pass@127.0.0.1/laravel"}, sqlServerTestDriver{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func TestSQLServerDialectBasics(t *testing.T) {
	if SQLServer.String() != "sqlserver" {
		t.Errorf("SQLServer.String() = %q, want sqlserver", SQLServer.String())
	}
	if SQLServer.system() != "microsoft.sql_server" {
		t.Errorf("SQLServer.system() = %q, want microsoft.sql_server", SQLServer.system())
	}
	if databaseName(SQLServer) != "SQL Server" {
		t.Errorf("databaseName(SQLServer) = %q, want SQL Server", databaseName(SQLServer))
	}

	if got := SQLServer.Quote("users.id"); got != "[users].[id]" {
		t.Errorf("Quote(users.id) = %q, want [users].[id]", got)
	}
	if got := SQLServer.Quote("a]b as c]d"); got != "[a]]b] as [c]]d]" {
		t.Errorf("Quote(a]b as c]d) = %q, want [a]]b] as [c]]d]", got)
	}

	conn := openSQLServerTestDB(t)
	got := conn.rebind("select [what?], '?' from [t] where a = ? and b = ? and c ?? d")
	want := "select [what?], '?' from [t] where a = @p1 and b = @p2 and c ? d"
	if got != want {
		t.Errorf("rebind() = %q, want %q", got, want)
	}

	loc := time.FixedZone("UTC+7", 7*3600)
	ts := time.Date(2026, 12, 7, 15, 30, 45, 123456789, loc)
	bound := conn.bindTime(ts).(time.Time)
	if bound.Location() != time.UTC || bound.Nanosecond() != 123456000 {
		t.Errorf("bindTime() = %v (%v), want UTC truncated to microseconds", bound, bound.Location())
	}
}

func TestSQLServerReplicasLockingDetection(t *testing.T) {
	cases := []struct {
		query string
		want  bool
	}{
		{"select * from [users] where [id] = @p1", true},
		{"select * from [users] with (nolock)", true},
		{"select * from [users] with (rowlock, updlock, holdlock) where [id] = @p1", false},
		{"select * from [users] with (rowlock, updlock, readpast)", false},
		{"select * from [users] with (rowlock, holdlock, nowait)", false},
	}
	for _, c := range cases {
		if got := isSelect(c.query); got != c.want {
			t.Errorf("isSelect(%q) = %t, want %t", c.query, got, c.want)
		}
	}
}

func TestSQLServerSelectCompilation(t *testing.T) {
	conn := openSQLServerTestDB(t)
	ctx := conn.Context(t.Context())

	cases := []struct {
		name     string
		query    *Query
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "limit only uses top",
			query:    Table("posts").Limit(5),
			wantSQL:  "select top (5) * from [posts]",
			wantArgs: nil,
		},
		{
			name:     "distinct with limit",
			query:    Table("posts").Distinct().Select("title").Limit(3),
			wantSQL:  "select distinct top (3) [title] from [posts]",
			wantArgs: nil,
		},
		{
			name:     "offset without order injects select 0",
			query:    Table("posts").Offset(10),
			wantSQL:  "select * from [posts] order by (select 0) offset 10 rows",
			wantArgs: nil,
		},
		{
			name:     "limit and offset with order",
			query:    Table("posts").OrderBy("id").Offset(10).Limit(5),
			wantSQL:  "select * from [posts] order by [id] asc offset 10 rows fetch next 5 rows only",
			wantArgs: nil,
		},
		{
			name:     "lock for update",
			query:    Table("posts").WhereEq("id", 1).LockForUpdate(),
			wantSQL:  "select * from [posts] with (rowlock, updlock, holdlock) where [id] = @p1",
			wantArgs: []any{1},
		},
		{
			name:     "shared lock with nowait",
			query:    Table("posts").SharedLock().NoWait(),
			wantSQL:  "select * from [posts] with (rowlock, holdlock, nowait)",
			wantArgs: nil,
		},
		{
			name:     "skip locked",
			query:    Table("jobs").SkipLocked().Limit(1),
			wantSQL:  "select top (1) * from [jobs] with (rowlock, updlock, readpast)",
			wantArgs: nil,
		},
		{
			name:     "random order",
			query:    Table("posts").InRandomOrder().Limit(2),
			wantSQL:  "select top (2) * from [posts] order by newid()",
			wantArgs: nil,
		},
		{
			name:     "date and time parts",
			query:    Table("posts").WhereDate("created_at", "=", "2026-12-07").WhereTime("created_at", ">=", "10:00:00").WhereYear("created_at", "=", 2026).WhereMonth("created_at", "=", 12).WhereDay("created_at", "=", 7),
			wantSQL:  "select * from [posts] where cast([created_at] as date) = @p1 and cast([created_at] as time) >= @p2 and year([created_at]) = @p3 and month([created_at]) = @p4 and day([created_at]) = @p5",
			wantArgs: []any{"2026-12-07", "10:00:00", 2026, 12, 7},
		},
		{
			name:     "like case sensitive and insensitive",
			query:    Table("users").WhereLike("code", "A%", true).OrWhereLike("name", "%bob%", false),
			wantSQL:  "select * from [users] where [code] like @p1 collate Latin1_General_BIN2 or lower([name]) like lower(@p2)",
			wantArgs: []any{"A%", "%bob%"},
		},
		{
			name:     "distinct from and nil",
			query:    Table("users").WhereDistinctFrom("team_id", 5).WhereNotDistinctFrom("deleted_at", nil),
			wantSQL:  "select * from [users] where not exists (select [team_id] intersect select @p1) and [deleted_at] is null",
			wantArgs: []any{5},
		},
		{
			name:     "select exists",
			query:    Table("users").Select("id").SelectExists(Table("posts").SelectRaw("1").WhereColumn("posts.user_id", "=", "users.id"), "has_posts"),
			wantSQL:  `select [id], case when exists (select 1 from [posts] where [posts].[user_id] = [users].[id]) then cast(1 as bit) else cast(0 as bit) end as [has_posts] from [users]`,
			wantArgs: nil,
		},
		{
			name:     "limit per without order",
			query:    Table("comments").Limit(3).LimitPer("post_id"),
			wantSQL:  "select * from (select [comments].*, row_number() over (partition by [post_id] order by (select 0)) as laravel_row from [comments]) as laravel_table where laravel_row <= 3 order by laravel_row",
			wantArgs: nil,
		},
		{
			name:     "union with limit",
			query:    Table("users").Select("id").Union(Table("admins").Select("id")).Limit(5),
			wantSQL:  "select * from (select * from (select [id] from [users]) as [laravel_union_0] union select * from (select [id] from [admins]) as [laravel_union_1]) as [laravel_union] order by (select 0) offset 0 rows fetch next 5 rows only",
			wantArgs: nil,
		},
		{
			name:     "json queries",
			query:    Table("users").Select("options->theme as theme").Where("options->size", ">", 2).Where("options->active", "=", true).WhereJSONContains("options->langs", "en").WhereJSONContainsKey("options->theme").WhereJSONLength("options->langs", ">=", 1),
			wantSQL:  `select json_value([options], '$."theme"') as [theme] from [users] where try_cast(json_value([options], '$."size"') as float) > @p1 and json_value([options], '$."active"') = @p2 and (exists (select 1 from openjson([options], '$."langs"') where [type] = 1 and [value] = @p3)) and exists (select 1 from openjson([options]) where [key] = @p4 and left(ltrim([options]), 1) = '{') and (case when json_query([options], '$."langs"') is not null then (select count(*) from openjson([options], '$."langs"')) end) >= @p5`,
			wantArgs: []any{2, "true", "en", "theme", 1},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotSQL, gotArgs, err := c.query.ToSQL(ctx)
			if err != nil {
				t.Fatalf("ToSQL() error = %v", err)
			}
			if gotSQL != c.wantSQL {
				t.Errorf("SQL =\n  %s\nwant\n  %s", gotSQL, c.wantSQL)
			}
			if diff := cmp.Diff(c.wantArgs, gotArgs); diff != "" {
				t.Errorf("args differ (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSQLServerWriteSQLCompilation(t *testing.T) {
	conn := openSQLServerTestDB(t)

	sql, args, err := Table("posts").Select("id", "title").sqlServerOutput(conn, "inserted")
	if err != nil {
		t.Fatal(err)
	}
	if sql != "output inserted.[id], inserted.[title]" || len(args) != 0 {
		t.Errorf("sqlServerOutput() = %q, %v", sql, args)
	}

	insSQL, insArgs, err := Table("posts").insertSQLWithOutput(conn, "insert into", "output inserted.[id]", nil, []Values{{"title": "Hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := conn.rebind(insSQL); got != "insert into [posts] ([title]) output inserted.[id] values (@p1)" {
		t.Errorf("insertSQLWithOutput() = %q", got)
	}
	if diff := cmp.Diff([]any{"Hi"}, insArgs); diff != "" {
		t.Errorf("args differ: %s", diff)
	}

	updSQL, updArgs, err := Table("posts as p").Where("p.id", "=", 7).updateSQL(conn, Values{"p.votes": 2, "p.opts->a": []string{"x"}}, "output inserted.*", nil)
	if err != nil {
		t.Fatal(err)
	}
	wantUpd := `update [p] set [opts] = json_modify([opts], '$."a"', json_query(@p1)), [votes] = @p2 output inserted.* from [posts] as [p] where [p].[id] = @p3`
	if got := conn.rebind(updSQL); got != wantUpd {
		t.Errorf("updateSQL() =\n  %s\nwant\n  %s", got, wantUpd)
	}
	if diff := cmp.Diff([]any{`["x"]`, 2, 7}, updArgs); diff != "" {
		t.Errorf("updArgs differ: %s", diff)
	}

	delPrefix, delFrom := Table("posts as p").deleteParts(conn)
	if delPrefix != "delete [p]" || delFrom != " from [posts] as [p]" {
		t.Errorf("deleteParts() = %q, %q", delPrefix, delFrom)
	}

	ex, err := conn.resolveExcluded(Raw("page_views.views + ?", Excluded("views")))
	if err != nil {
		t.Fatal(err)
	}
	if ex.SQL != "page_views.views + [laravel_upsert].[views]" {
		t.Errorf("resolveExcluded() = %q", ex.SQL)
	}
}

func TestSQLServerSchemaDDLCompilation(t *testing.T) {
	conn := openSQLServerTestDB(t)
	s := conn.Schema()

	b, err := s.blueprint("members", true, func(table *Blueprint) {
		table.ID().StartingValue(100)
		table.UUID("uid")
		table.String("email").Nullable().Unique().Comment("Invite email")
		table.Enum("role", "admin", "member").Default("member")
		table.Timestamp("created_at").UseCurrent()
		table.Integer("qty").Default(1)
		table.Integer("total").StoredAs("qty * 2")
		table.ForeignID("team_id").Constrained().RestrictOnDelete()
		table.Check("members_qty_check", "qty > 0")
	})
	if err != nil {
		t.Fatal(err)
	}
	stmts, err := b.createSQL()
	if err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(stmts, "\n")
	checks := []string{
		"create table [members] (",
		"[id] bigint identity(100, 1) constraint [members_pkey] primary key not null",
		"[uid] char(36) not null",
		"[email] nvarchar(255) null",
		"[role] nvarchar(255) not null default N'member' constraint [members_role_check] check ([role] in (N'admin', N'member'))",
		"[created_at] datetime2(6) not null default sysutcdatetime()",
		"[total] as (qty * 2) persisted",
		"constraint [members_qty_check] check (qty > 0)",
		"create unique index [members_email_unique] on [members] ([email]) where [email] is not null",
		"constraint [members_team_id_foreign] foreign key ([team_id]) references [teams] ([id]) on delete no action",
		"sp_addextendedproperty",
	}
	for _, want := range checks {
		if !strings.Contains(joined, want) {
			t.Errorf("createSQL missing %q in:\n%s", want, joined)
		}
	}

	alt, err := s.blueprint("members", false, func(table *Blueprint) {
		table.String("email").Length(320).Comment("Updated").Change()
		table.RenameColumn("role", "user_role")
		table.DropColumn("qty")
		table.DropPrimary()
		table.RenameIndex("members_email_unique", "members_email_idx")
		table.DropIndex("members_email_idx")
	})
	if err != nil {
		t.Fatal(err)
	}
	var altStmts []string
	for _, cmd := range alt.commands {
		more, err := alt.alterSQL(cmd)
		if err != nil {
			t.Fatal(err)
		}
		altStmts = append(altStmts, more...)
	}
	altJoined := strings.Join(altStmts, "\n")
	altChecks := []string{
		"alter table [members] alter column [email] nvarchar(320) not null",
		"exec sp_rename N'[members].[role]', N'user_role', N'COLUMN'",
		"sys.default_constraints",
		"alter table [members] drop column [qty]",
		"sys.key_constraints",
		"exec sp_rename N'[members].[members_email_unique]', N'members_email_idx', N'INDEX'",
		"drop index [members_email_idx] on [members]",
	}
	for _, want := range altChecks {
		if !strings.Contains(altJoined, want) {
			t.Errorf("alterSQL missing %q in:\n%s", want, altJoined)
		}
	}
}

func TestSplitSQLServerBatches(t *testing.T) {
	script := `
create table [a] ([id] int);
GO
-- comment with GO
create view [v] as select '
GO
' as [txt];
/* block comment
GO
*/
go
insert into [a] values (1);
`
	batches := splitSQLServerBatches(script)
	if len(batches) != 3 {
		t.Fatalf("got %d batches, want 3: %#v", len(batches), batches)
	}
	if !strings.Contains(batches[0], "create table [a]") ||
		!strings.Contains(batches[1], "create view [v]") ||
		!strings.Contains(batches[2], "insert into [a]") {
		t.Errorf("unexpected batches: %#v", batches)
	}
}
