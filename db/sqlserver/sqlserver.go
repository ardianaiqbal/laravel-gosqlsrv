// Package sqlserver provides Laravel's Microsoft SQL Server driver, built on
// github.com/microsoft/go-mssqldb. Register [Driver] in your application
// options to connect to sqlserver:// and mssql:// URLs:
//
//	laravel.Options{
//		Drivers: []db.Driver{sqlserver.Driver},
//	}
//
// Connections accept both standard database-path URLs
// (sqlserver://sa:secret@host:1433/app) and go-mssqldb query-parameter URLs
// (sqlserver://sa:secret@host:1433/INSTANCE?database=app). Bound timestamps are
// written in UTC to datetime2 columns so SYSUTCDATETIME() defaults match Go
// timestamps.
package sqlserver

import (
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"syscall"

	mssql "github.com/microsoft/go-mssqldb"

	"go.laravel.com/db"
)

// Driver is the [db.Driver] implementation for Microsoft SQL Server databases.
var Driver db.Driver = driver{}

type driver struct{}

func (driver) Schemes() []string {
	return []string{"sqlserver", "mssql"}
}

// Open configures and returns a SQL Server connection pool for cfg.URL. Both
// sqlserver:// and mssql:// URLs are supported, with the database specified
// either as the URL path (/app) or as the database query parameter
// (?database=app, preserving an optional instance name in the path).
func (driver) Open(cfg db.Config) (*sql.DB, db.Dialect, error) {
	dsn, err := normalizeURL(cfg.URL)
	if err != nil {
		return nil, 0, fmt.Errorf("db: the SQL Server URL isn't valid: %w", err)
	}

	connector, err := mssql.NewConnector(dsn)
	if err != nil {
		return nil, 0, fmt.Errorf("db: the SQL Server URL's options aren't valid: %w", err)
	}
	pool := sql.OpenDB(cfg.WrapConnector(connector))
	cfg.Apply(pool)

	return pool, db.SQLServer, nil
}

func normalizeURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", errors.Unwrap(err)
	}
	u.Scheme = "sqlserver"

	q := u.Query()
	if !hasQueryParam(q, "database") {
		if dbName := strings.TrimPrefix(u.Path, "/"); dbName != "" {
			q.Set("database", dbName)
			u.Path = ""
		}
	}
	if !hasQueryParam(q, "dial timeout") && !hasQueryParam(q, "connection timeout") {
		q.Set("dial timeout", "10")
	}
	u.RawQuery = q.Encode()

	return u.String(), nil
}

func hasQueryParam(q url.Values, name string) bool {
	for k := range q {
		if strings.EqualFold(k, name) {
			return true
		}
	}

	return false
}

func (driver) Code(err error) string {
	if mssqlErr, ok := mssqlError(err); ok {
		return strconv.Itoa(int(mssqlErr.Number))
	}

	return ""
}

func (driver) Failure(err error) db.Failure {
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return db.ConnectionFailure
	}
	mssqlErr, ok := mssqlError(err)
	if !ok {
		if strings.Contains(err.Error(), "Cannot open database") {
			return db.MissingDatabase
		}
		if errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
			return db.LostConnection
		}
		return db.OtherFailure
	}

	switch mssqlErr.Number {
	case 2601, 2627:
		return db.UniqueViolation
	case 547:
		if strings.Contains(strings.ToUpper(mssqlErr.Message), "CHECK CONSTRAINT") {
			return db.CheckViolation
		}
		return db.ForeignKeyViolation
	case 1205:
		return db.Deadlock
	case 1222:
		return db.LockTimeout
	case 4060, 4062, 4063, 4064, 911:
		return db.MissingDatabase
	case 18456, 18452, 40532:
		return db.ConnectionFailure
	case 241, 242, 245, 248, 295, 8114, 8115, 8169:
		return db.InvalidValue
	case 64, 233, 3906, 10053, 10054, 10060, 40197, 40501, 40613, 49918, 49919, 49920:
		return db.LostConnection
	}
	if strings.Contains(err.Error(), "Cannot open database") {
		return db.MissingDatabase
	}

	return db.OtherFailure
}

func mssqlError(err error) (mssql.Error, bool) {
	if e, ok := errors.AsType[mssql.Error](err); ok {
		return e, true
	}
	if e, ok := errors.AsType[*mssql.Error](err); ok && e != nil {
		return *e, true
	}

	return mssql.Error{}, false
}
