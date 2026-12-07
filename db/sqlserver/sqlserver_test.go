package sqlserver

import (
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"syscall"
	"testing"

	mssql "github.com/microsoft/go-mssqldb"

	"go.laravel.com/db"
)

func TestDriverSchemes(t *testing.T) {
	want := []string{"sqlserver", "mssql"}
	if got := Driver.Schemes(); !slices.Equal(got, want) {
		t.Errorf("Schemes() = %v, want %v", got, want)
	}
}

func TestNormalizeURL(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantHost string
		wantPath string
		wantDB   string
		wantDial string
	}{
		{
			name:     "path database on sqlserver scheme",
			raw:      "sqlserver://sa:Secret!123@127.0.0.1:14330/laravel?encrypt=disable",
			wantHost: "127.0.0.1:14330",
			wantPath: "",
			wantDB:   "laravel",
			wantDial: "10",
		},
		{
			name:     "mssql scheme normalized to sqlserver",
			raw:      "mssql://sa:Secret!123@localhost/app?TrustServerCertificate=true",
			wantHost: "localhost",
			wantPath: "",
			wantDB:   "app",
			wantDial: "10",
		},
		{
			name:     "instance path preserved when database query parameter is set",
			raw:      "sqlserver://sa:pass@localhost/SQLEXPRESS?database=app&dial+timeout=5",
			wantHost: "localhost",
			wantPath: "/SQLEXPRESS",
			wantDB:   "app",
			wantDial: "5",
		},
		{
			name:     "ipv6 host without port",
			raw:      "sqlserver://sa:pass@[::1]/app",
			wantHost: "[::1]",
			wantPath: "",
			wantDB:   "app",
			wantDial: "10",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := normalizeURL(c.raw)
			if err != nil {
				t.Fatalf("normalizeURL(%q) error = %v", c.raw, err)
			}
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("url.Parse(%q) error = %v", got, err)
			}
			if u.Scheme != "sqlserver" {
				t.Errorf("scheme = %q, want sqlserver", u.Scheme)
			}
			if u.Host != c.wantHost {
				t.Errorf("host = %q, want %q", u.Host, c.wantHost)
			}
			if u.Path != c.wantPath {
				t.Errorf("path = %q, want %q", u.Path, c.wantPath)
			}
			if gotDB := u.Query().Get("database"); gotDB != c.wantDB {
				t.Errorf("database = %q, want %q", gotDB, c.wantDB)
			}
			if gotDial := u.Query().Get("dial timeout"); gotDial != c.wantDial {
				t.Errorf("dial timeout = %q, want %q", gotDial, c.wantDial)
			}
		})
	}
}

func TestOpenReturnsSQLServerDialectWithoutDialing(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "mssql://sa:pass@127.0.0.1:14330/laravel?encrypt=disable"}, Driver)
	if err != nil {
		t.Fatalf("db.Open error = %v", err)
	}
	defer conn.Close()

	if conn.Dialect() != db.SQLServer {
		t.Errorf("Dialect() = %v, want %v", conn.Dialect(), db.SQLServer)
	}
}

func TestDriverCodeAndFailure(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode string
		wantFail db.Failure
	}{
		{
			name:     "unique index 2601",
			err:      mssql.Error{Number: 2601, Message: "Cannot insert duplicate key row"},
			wantCode: "2601",
			wantFail: db.UniqueViolation,
		},
		{
			name:     "unique constraint 2627",
			err:      mssql.Error{Number: 2627, Message: "Violation of UNIQUE KEY constraint"},
			wantCode: "2627",
			wantFail: db.UniqueViolation,
		},
		{
			name:     "foreign key violation 547",
			err:      mssql.Error{Number: 547, Message: "The DELETE statement conflicted with the REFERENCE constraint \"fk_posts_user\""},
			wantCode: "547",
			wantFail: db.ForeignKeyViolation,
		},
		{
			name:     "check constraint violation 547",
			err:      mssql.Error{Number: 547, Message: "The INSERT statement conflicted with the CHECK constraint \"products_price_check\""},
			wantCode: "547",
			wantFail: db.CheckViolation,
		},
		{
			name:     "deadlock 1205",
			err:      mssql.Error{Number: 1205, Message: "Transaction was deadlocked"},
			wantCode: "1205",
			wantFail: db.Deadlock,
		},
		{
			name:     "lock timeout 1222",
			err:      mssql.Error{Number: 1222, Message: "Lock request time out period exceeded"},
			wantCode: "1222",
			wantFail: db.LockTimeout,
		},
		{
			name:     "missing database 4060",
			err:      mssql.Error{Number: 4060, Message: "Cannot open database"},
			wantCode: "4060",
			wantFail: db.MissingDatabase,
		},
		{
			name:     "missing database 4063",
			err:      mssql.Error{Number: 4063, Message: "Cannot open database \"missing\" that was requested by the login. Using the user default database \"master\" instead."},
			wantCode: "4063",
			wantFail: db.MissingDatabase,
		},
		{
			name:     "missing database 4064",
			err:      mssql.Error{Number: 4064, Message: "Cannot open user default database"},
			wantCode: "4064",
			wantFail: db.MissingDatabase,
		},
		{
			name:     "plain login error cannot open database",
			err:      errors.New(`mssql: login error: Cannot open database "missing" that was requested by the login`),
			wantCode: "",
			wantFail: db.MissingDatabase,
		},
		{
			name:     "missing database 911",
			err:      mssql.Error{Number: 911, Message: "Database does not exist"},
			wantCode: "911",
			wantFail: db.MissingDatabase,
		},
		{
			name:     "login failed 18456",
			err:      mssql.Error{Number: 18456, Message: "Login failed"},
			wantCode: "18456",
			wantFail: db.ConnectionFailure,
		},
		{
			name:     "invalid value 245",
			err:      mssql.Error{Number: 245, Message: "Conversion failed"},
			wantCode: "245",
			wantFail: db.InvalidValue,
		},
		{
			name:     "lost connection 10054",
			err:      mssql.Error{Number: 10054, Message: "Connection reset"},
			wantCode: "10054",
			wantFail: db.LostConnection,
		},
		{
			name:     "wrapped error",
			err:      fmt.Errorf("wrapped: %w", mssql.Error{Number: 2627}),
			wantCode: "2627",
			wantFail: db.UniqueViolation,
		},
		{
			name:     "net OpError",
			err:      &net.OpError{Op: "dial", Err: errors.New("refused")},
			wantCode: "",
			wantFail: db.ConnectionFailure,
		},
		{
			name:     "driver ErrBadConn",
			err:      sqldriver.ErrBadConn,
			wantCode: "",
			wantFail: db.LostConnection,
		},
		{
			name:     "EOF",
			err:      io.ErrUnexpectedEOF,
			wantCode: "",
			wantFail: db.LostConnection,
		},
		{
			name:     "ECONNRESET",
			err:      syscall.ECONNRESET,
			wantCode: "",
			wantFail: db.LostConnection,
		},
		{
			name:     "unknown error",
			err:      errors.New("something else"),
			wantCode: "",
			wantFail: db.OtherFailure,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Driver.Code(c.err); got != c.wantCode {
				t.Errorf("Code() = %q, want %q", got, c.wantCode)
			}
			if got := Driver.Failure(c.err); got != c.wantFail {
				t.Errorf("Failure() = %v, want %v", got, c.wantFail)
			}
		})
	}
}
