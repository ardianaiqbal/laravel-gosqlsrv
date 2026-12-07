package config

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// Database holds the application's database connection settings. Its
// embedded [Connection] is the default database, read from DATABASE_URL,
// DB_MAX_CONNECTIONS, DB_WRITE_URL, DB_READ_HOSTS, DB_STICKY, and
// DB_TIME_PRECISION.
type Database struct {
	Connection
	// Default names the entry in [Database.Connections] to use as the default
	// database instead of the embedded connection, read from DB_CONNECTION.
	// When empty, Laravel uses the embedded connection.
	Default string
	// Connections holds additional named database connections that
	// db.Connection(ctx, name) resolves. [FromEnv] leaves this map empty so
	// your application can populate it from its own environment variables:
	//
	//	cfg.Database.Connections = map[string]config.Connection{
	//		"reporting": {URL: env.String("REPORTING_DATABASE_URL", "")},
	//	}
	Connections map[string]Connection
}

// Connection holds the settings for one database connection: the default
// database embedded in [Database], or a named entry in [Database.Connections].
type Connection struct {
	// URL is the connection string, such as
	// postgres://postgres@127.0.0.1/laravel. Its scheme selects the driver.
	// When the default database's URL is empty, the application runs without
	// a default database. When a named connection's URL is empty, every query
	// on it returns an error.
	URL string
	// MaxConnections limits how many open connections the pool maintains.
	// Zero defaults to 10.
	MaxConnections int
	// WriteURL is the writer's connection string, such as
	// postgres://app:secret@primary/app. When set, writes and transactions
	// use WriteURL, and URL remains the base that host-only ReadHosts entries
	// reuse. When empty, URL is the writer.
	WriteURL string
	// ReadHosts lists read replicas, such as
	// replica-1:5432,postgres://reader:secret@replica-2/app. Laravel routes
	// SELECT statements outside a transaction to a replica and sends all other
	// statements to the writer. A full URL entry is used as written, and a host
	// entry reuses URL's credentials, database name, and options with only the
	// host changed, and URL's port when the entry names none. When empty,
	// every query uses the writer.
	ReadHosts []string
	// Sticky controls where a request's or command's reads go after it writes
	// to the connection. The zero value, [StickyAfterWrites], sends them to the
	// writer so code reads its own writes while replicas catch up.
	// [NeverSticky] keeps them on the replicas. DB_STICKY sets it for the
	// default connection.
	Sticky Sticky
	// TimePrecision controls how finely the database stores timestamps, such
	// as [time.Second]. DB_TIME_PRECISION sets it as fractional digits of a
	// second from 0 to 6. Queries truncate written times to this precision,
	// and schema builder time columns keep the same number of digits. Zero
	// defaults to [time.Microsecond].
	TimePrecision time.Duration
	// MaxLifetime sets how long a pooled connection stays open before the pool
	// replaces it. Zero keeps connections open indefinitely.
	MaxLifetime time.Duration
	// Init lists SQL statements executed on each new connection opened by the
	// pool (such as "set search_path to app, public" or SQLite PRAGMAs).
	Init []string
}

// Sticky controls whether a request's or command's reads use the writer
// after it writes to a connection with read replicas. The zero value,
// [StickyAfterWrites], is the default.
type Sticky int

const (
	// StickyAfterWrites sends reads to the writer for the rest of the
	// request, command, or job once it writes to the connection.
	StickyAfterWrites Sticky = iota
	// NeverSticky keeps reads on the read replicas even after a write.
	NeverSticky
)

func parseSticky(value string) (Sticky, error) {
	sticky, err := parseBool(value)
	if err != nil || sticky {
		return StickyAfterWrites, err
	}

	return NeverSticky, nil
}

func databaseFromEnv(env *Env, cloud bool) Database {
	url := env.String("DATABASE_URL", "")
	if cloud {
		url = cloudDatabaseURL(url)
	}

	return Database{
		Default: env.String("DB_CONNECTION", ""),
		Connection: Connection{
			URL:            url,
			MaxConnections: env.Value("DB_MAX_CONNECTIONS", 10, parseCount),
			WriteURL:       env.String("DB_WRITE_URL", ""),
			ReadHosts:      env.List("DB_READ_HOSTS"),
			Sticky:         env.Value("DB_STICKY", StickyAfterWrites, parseSticky),
			TimePrecision:  env.Value("DB_TIME_PRECISION", time.Microsecond, parseTimePrecision),
		},
	}
}

func cloudDatabaseURL(url string) string {
	scheme, rest, ok := strings.Cut(url, "://")
	if !ok {
		return url
	}
	switch strings.ToLower(scheme) {
	case "postgres", "postgresql", "mysql", "mariadb", "sqlserver", "mssql":
	default:
		return url
	}

	authorityEnd := strings.IndexAny(rest, "/?#")
	if authorityEnd < 0 {
		authorityEnd = len(rest)
	}
	at := strings.LastIndexByte(rest[:authorityEnd], '@')
	if at < 0 || !strings.Contains(rest[:at], "+") {
		return url
	}

	return scheme + "://" + strings.ReplaceAll(rest[:at], "+", "%20") + rest[at:]
}

// parseTimePrecision reads fractional digits of seconds, such as 3 for
// time.Millisecond.
func parseTimePrecision(value string) (time.Duration, error) {
	digits, err := strconv.Atoi(value)
	if err != nil || digits < 0 || digits > 6 {
		return 0, errors.New("isn't a number of fractional digits from 0 to 6")
	}
	precision := time.Second
	for range digits {
		precision /= 10
	}

	return precision, nil
}
