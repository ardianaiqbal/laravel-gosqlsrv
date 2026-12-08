package cache_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	goredis "github.com/redis/go-redis/v9"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/internal/scope"
	"go.laravel.com/laraveltest"
	"go.laravel.com/redis"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

// each runs test on a memory store, and on a database store on SQLite, and
// on PostgreSQL and MySQL when LARAVEL_TEST_POSTGRES_URL and
// LARAVEL_TEST_MYSQL_URL are set, and on a Redis store when
// LARAVEL_TEST_REDIS_URL is set. expire makes every value and lock expire,
// as time passing would.
func each(t *testing.T, test func(t *testing.T, c *cache.Cache, expire func())) {
	t.Helper()

	t.Run("memory", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			test(t, cache.New(cache.NewMemoryStore(), "app_"), func() { time.Sleep(time.Hour) })
		})
	})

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
			conn := open(t, u.url)
			expire := func() {
				for _, table := range []string{"cachetest_cache", "cachetest_locks"} {
					if _, err := conn.Exec(t.Context(), "update "+table+" set expiration = ?", time.Now().Add(-time.Second)); err != nil {
						t.Fatal(err)
					}
				}
			}

			test(t, cache.New(cache.NewDatabaseStore(conn, "cachetest_cache", conn, "cachetest_locks"), "app_"), expire)
		})
	}

	t.Run("redis", func(t *testing.T) {
		url := os.Getenv("LARAVEL_TEST_REDIS_URL")
		if url == "" {
			t.Skip("LARAVEL_TEST_REDIS_URL isn't set")
		}
		// Databases 12 and 13 are this package's alone, since other
		// packages' tests run at the same time.
		values, locks := redisClient(t, url, 12), redisClient(t, url, 13)
		expire := func() {
			for _, client := range []*goredis.Client{values, locks} {
				if err := client.FlushDB(t.Context()).Err(); err != nil {
					t.Fatal(err)
				}
			}
		}
		expire()

		test(t, cache.New(redis.NewCacheStore(values, locks), "app_"), expire)
	})
}

func redisClient(t *testing.T, url string, db int) *goredis.Client {
	t.Helper()

	options, err := goredis.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	options.DB = db
	client := goredis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })

	return client
}

func open(t *testing.T, url string) *db.DB {
	t.Helper()

	conn, err := db.Open(db.Config{URL: url}, postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	value, datetime := "text", "datetime"
	switch conn.Dialect() {
	case db.Postgres:
		datetime = "timestamp(6)"
	case db.MySQL, db.MariaDB:
		value, datetime = "mediumtext", "datetime(6)"
	case db.SQLServer:
		value, datetime = "nvarchar(max)", "datetime2(6)"
	}
	for _, statement := range []string{
		"drop table if exists cachetest_cache",
		"drop table if exists cachetest_locks",
		"create table cachetest_cache (" + conn.Dialect().Quote("key") + " varchar(255) primary key, value " + value + " not null, expiration " + datetime + " not null)",
		"create table cachetest_locks (" + conn.Dialect().Quote("key") + " varchar(255) primary key, owner varchar(255) not null, expiration " + datetime + " not null)",
	} {
		if _, err := conn.Exec(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	return conn
}

type profile struct {
	Name  string `json:"name"`
	Posts int    `json:"posts"`
}

func TestValuesReadBackAsTheTypeAskedFor(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		if err := c.Put(ctx, "user:1", profile{"Taylor", 12}, time.Minute); err != nil {
			t.Fatal(err)
		}

		got, ok, err := c.Get[profile](ctx, "user:1")
		if err != nil || !ok || got != (profile{"Taylor", 12}) {
			t.Errorf("Get returned %+v, %v, %v, want Taylor's profile", got, ok, err)
		}
		if _, _, err := c.Get[int](ctx, "user:1"); err == nil {
			t.Error("a profile read as an int, want an error")
		}
		if _, ok, err := c.Get[string](ctx, "user:2"); ok || err != nil {
			t.Errorf("a missing key returned %v, %v, want false, nil", ok, err)
		}

		if err := c.Forget(ctx, "user:1"); err != nil {
			t.Fatal(err)
		}
		if has, err := c.Has(ctx, "user:1"); has || err != nil {
			t.Errorf("a forgotten key has a value (%v)", err)
		}

		if err := c.Put(ctx, "user:1", "Taylor", time.Minute); err != nil {
			t.Fatal(err)
		}
		expire()
		if has, err := c.Has(ctx, "user:1"); has || err != nil {
			t.Errorf("an expired key has a value (%v)", err)
		}
	})
}

func TestTheFirstAddWinsAndAnExpiredValueCanBeAddedAgain(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()

		var wins atomic.Int64
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				added, err := c.Add(ctx, "report:started", i, time.Minute)
				if err != nil {
					t.Error(err)
				}
				if added {
					wins.Add(1)
				}
			})
		}
		wg.Wait()
		if n := wins.Load(); n != 1 {
			t.Errorf("%d adds won, want 1", n)
		}

		expire()
		if added, err := c.Add(ctx, "report:started", 99, time.Minute); !added || err != nil {
			t.Errorf("adding over an expired value returned %v, %v, want true", added, err)
		}
		if got, _, _ := c.Get[int](ctx, "report:started"); got != 99 {
			t.Errorf("the key holds %d, want 99", got)
		}
	})
}

func TestCompareAndSwapWritesOnlyOverTheExpectedValue(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		if err := c.Put(ctx, "version", 1, time.Minute); err != nil {
			t.Fatal(err)
		}

		if swapped, err := c.CompareAndSwap(ctx, "version", 2, 3, time.Minute); swapped || err != nil {
			t.Errorf("a swap over the wrong value returned %v, %v, want false", swapped, err)
		}
		if swapped, err := c.CompareAndSwap(ctx, "version", 1, 2, time.Minute); !swapped || err != nil {
			t.Errorf("a swap over the right value returned %v, %v, want true", swapped, err)
		}
		if swapped, err := c.CompareAndSwap(ctx, "version", 2, 2, time.Minute); !swapped || err != nil {
			t.Errorf("a swap that writes the same value returned %v, %v, want true", swapped, err)
		}
		if got, _, _ := c.Get[int](ctx, "version"); got != 2 {
			t.Errorf("the key holds %d, want 2", got)
		}

		if err := c.Put(ctx, "status", "Pending", time.Minute); err != nil {
			t.Fatal(err)
		}
		if swapped, err := c.CompareAndSwap(ctx, "status", "pending", "shipped", time.Minute); swapped || err != nil {
			t.Errorf("a swap over a value that differs only in case returned %v, %v, want false", swapped, err)
		}

		expire()
		if swapped, err := c.CompareAndSwap(ctx, "version", 2, 3, time.Minute); swapped || err != nil {
			t.Errorf("a swap over an expired value returned %v, %v, want false", swapped, err)
		}
	})
}

func TestIncrementsThatRaceAddUp(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		if _, ok, err := c.Increment(ctx, "hits", 1); ok || err != nil {
			t.Errorf("incrementing a missing key returned %v, %v, want false", ok, err)
		}

		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if _, err := c.IncrementOrAdd(ctx, "hits", 2, time.Minute); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()

		total, ok, err := c.Increment(ctx, "hits", -5)
		if total != 35 || !ok || err != nil {
			t.Errorf("the counter is %d (%v, %v), want 20 × 2 - 5 = 35", total, ok, err)
		}

		if err := c.Put(ctx, "name", "Taylor", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Increment(ctx, "name", 1); !errors.Is(err, cache.ErrNotInteger) {
			t.Errorf("incrementing text returned %v, want ErrNotInteger", err)
		}

		expire()
		if total, err := c.IncrementOrAdd(ctx, "hits", 1, time.Minute); total != 1 || err != nil {
			t.Errorf("an expired counter started again at %d (%v), want 1", total, err)
		}

		if total, err := c.IncrementOrAdd(ctx, "gone", 4, 0); total != 4 || err != nil {
			t.Errorf("a counter added for no time returned %d (%v), want 4", total, err)
		}
		if has, err := c.Has(ctx, "gone"); has || err != nil {
			t.Errorf("a counter added for no time was stored (%v)", err)
		}
	})
}

func TestRememberCallsTheFunctionOnlyOnAMiss(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		calls := 0
		count := func(context.Context) (int, error) {
			calls++
			return 42, nil
		}

		for range 2 {
			if got, err := c.Remember(ctx, "users:count", time.Minute, count); got != 42 || err != nil {
				t.Fatalf("Remember returned %d, %v, want 42", got, err)
			}
		}
		if calls != 1 {
			t.Errorf("the function ran %d times, want 1", calls)
		}

		failing := func(context.Context) (string, error) { return "", errors.New("the API is down") }
		if _, err := c.Remember(ctx, "weather", time.Minute, failing); err == nil {
			t.Error("Remember hid the function's error")
		}
		if has, _ := c.Has(ctx, "weather"); has {
			t.Error("Remember stored the result of a function that failed")
		}

		// A value of another type, such as one cached before a deploy,
		// counts as missing.
		got, err := c.Remember(ctx, "users:count", time.Minute, func(context.Context) (string, error) { return "many", nil })
		if got != "many" || err != nil {
			t.Errorf("Remember over a value of another type returned %q, %v, want many", got, err)
		}
	})
}

func TestPullReturnsAValueAndRemovesIt(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		if err := c.Put(ctx, "coupon", "WELCOME10", time.Minute); err != nil {
			t.Fatal(err)
		}

		if got, ok, err := c.Pull[string](ctx, "coupon"); got != "WELCOME10" || !ok || err != nil {
			t.Errorf("Pull returned %q, %v, %v, want WELCOME10", got, ok, err)
		}
		if got, ok, err := c.Pull[string](ctx, "coupon"); ok || err != nil {
			t.Errorf("a second Pull returned %q, %v, %v, want nothing", got, ok, err)
		}
	})
}

func TestManyReadsAndPutManyWritesSeveralKeys(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		err := c.PutMany(ctx, map[string]any{"user:1": profile{"Taylor", 3}, "user:2": profile{"Abigail", 0}}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Put(ctx, "user:3:name", "Nuno", time.Minute); err != nil {
			t.Fatal(err)
		}

		got, err := c.Many[profile](ctx, "user:2", "missing", "user:1")
		want := map[string]profile{"user:1": {"Taylor", 3}, "user:2": {"Abigail", 0}}
		if err != nil || len(got) != len(want) || got["user:1"] != want["user:1"] || got["user:2"] != want["user:2"] {
			t.Errorf("Many returned %v, %v, want %v", got, err, want)
		}
		if got, ok, _ := c.Get[profile](ctx, "user:1"); !ok || got.Name != "Taylor" {
			t.Errorf("Get read %v, %t after PutMany, want Taylor under the same prefixed key", got, ok)
		}
		if _, err := c.Many[profile](ctx, "user:1", "user:3:name"); err == nil || !strings.Contains(err.Error(), "user:3:name") {
			t.Errorf("Many of a string as a profile returned %v, want an error that names user:3:name", err)
		}

		expire()
		if got, err := c.Many[profile](ctx, "user:1", "user:2"); len(got) != 0 || err != nil {
			t.Errorf("Many after expiry returned %v, %v, want nothing", got, err)
		}
	})
}

func TestTouchKeepsTheValueAndOnlyAnExistingOne(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		if err := c.Put(ctx, "report", "monthly", time.Minute); err != nil {
			t.Fatal(err)
		}

		if touched, err := c.Touch(ctx, "report", time.Hour); !touched || err != nil {
			t.Errorf("touching a value returned %v, %v, want true", touched, err)
		}
		if got, _, _ := c.Get[string](ctx, "report"); got != "monthly" {
			t.Errorf("the touched key holds %q, want monthly", got)
		}
		if touched, err := c.Touch(ctx, "missing", time.Hour); touched || err != nil {
			t.Errorf("touching a missing key returned %v, %v, want false", touched, err)
		}

		if touched, err := c.Touch(ctx, "report", 0); !touched || err != nil {
			t.Errorf("touching with no lifetime returned %v, %v, want true", touched, err)
		}
		if has, _ := c.Has(ctx, "report"); has {
			t.Error("touching with no lifetime kept the value")
		}

		if err := c.Put(ctx, "report", "monthly", time.Minute); err != nil {
			t.Fatal(err)
		}
		expire()
		if touched, err := c.Touch(ctx, "report", time.Hour); touched || err != nil {
			t.Errorf("touching an expired value returned %v, %v, want false", touched, err)
		}
	})
}

func TestTouchGivesTheValueANewLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := cache.New(cache.NewMemoryStore(), "app_")
		if err := c.Put(ctx, "report", "monthly", time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Touch(ctx, "report", time.Hour); err != nil {
			t.Fatal(err)
		}

		time.Sleep(30 * time.Minute)
		if got, _, _ := c.Get[string](ctx, "report"); got != "monthly" {
			t.Errorf("after 30 minutes, the touched key holds %q, want monthly", got)
		}
	})
}

func TestFlexibleServesAStaleValueWhileOneCallerRefreshesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemoryStore(), "app_")
		var calls atomic.Int64
		release := make(chan struct{})
		count := func(ctx context.Context) (int64, error) {
			n := calls.Add(1)
			if n == 2 {
				// Hold the refresh until every stale caller has asked.
				<-release
			}
			if ctx.Err() != nil {
				t.Errorf("the function ran with a done context: %v", ctx.Err())
			}
			return n, nil
		}
		flexible := func(ctx context.Context) int64 {
			got, err := c.Flexible(ctx, "posts:count", 5*time.Minute, 10*time.Minute, count)
			if err != nil {
				t.Fatal(err)
			}
			return got
		}

		if got := flexible(t.Context()); got != 1 {
			t.Fatalf("the first call returned %d, want 1", got)
		}
		time.Sleep(4 * time.Minute)
		if got := flexible(t.Context()); got != 1 || calls.Load() != 1 {
			t.Fatalf("a fresh value returned %d after %d calls, want 1 after 1", got, calls.Load())
		}

		// Stale: every caller gets the old value at once, even one whose
		// request ends right away, and one refresh replaces it.
		time.Sleep(2 * time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		for range 4 {
			if got := flexible(ctx); got != 1 {
				t.Errorf("a stale value returned %d, want 1", got)
			}
			synctest.Wait()
		}
		cancel()
		close(release)
		synctest.Wait()
		if calls.Load() != 2 {
			t.Errorf("the function ran %d times, want 2", calls.Load())
		}
		if got := flexible(t.Context()); got != 2 {
			t.Errorf("after the refresh, Flexible returned %d, want 2", got)
		}

		// Past stale, the value is gone, and the caller waits for a new one.
		time.Sleep(11 * time.Minute)
		if got := flexible(t.Context()); got != 3 {
			t.Errorf("an expired value returned %d, want 3", got)
		}
	})
}

func TestFlexibleRefreshesOutsideTheCallersTransaction(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "sqlite:database.sqlite", BasePath: t.TempDir()}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	c := cache.New(cache.NewMemoryStore(), "app_")
	refreshed := make(chan bool)
	compute := func(ctx context.Context) (int64, error) {
		if db.InTransaction(ctx) {
			refreshed <- true
		}
		return 1, nil
	}

	if _, err := c.Flexible(t.Context(), "posts:count", time.Nanosecond, time.Minute, compute); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	err = db.Transaction(conn.Context(t.Context()), func(ctx context.Context) error {
		_, err := c.Flexible(ctx, "posts:count", time.Nanosecond, time.Minute, func(ctx context.Context) (int64, error) {
			defer close(refreshed)
			return compute(ctx)
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if <-refreshed {
		t.Error("the refresh ran in the caller's transaction, which ends before it")
	}
}

func TestADatabaseValueLivesAtLeastItsLifetimeOnAConnectionOfWholeSeconds(t *testing.T) {
	conn, err := db.Open(db.Config{URL: "sqlite::memory:", TimePrecision: time.Second}, sqlite.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := cache.CreateTables(conn.Context(t.Context())); err != nil {
		t.Fatal(err)
	}
	c := cache.New(cache.NewDatabaseStore(conn, "cache", conn, "cache_locks"), "")

	before := time.Now()
	if err := c.Put(t.Context(), "invoice", "paid", 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	expirations, err := db.Table("cache").On(conn).Pluck[time.Time](t.Context(), "expiration")
	if err != nil || len(expirations) != 1 {
		t.Fatalf("the cache holds the expirations %v (%v), want one", expirations, err)
	}
	if at := expirations[0]; at.Before(before.Add(1500*time.Millisecond)) || at.Nanosecond() != 0 {
		t.Errorf("the value expires at %v, want the first whole second 1.5s after %v or later", at, before)
	}
}

func TestDatabaseCacheWritesJoinTheCallersTransaction(t *testing.T) {
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite:" + t.TempDir() + "/database.sqlite"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn := open(t, u.url)
			c := cache.New(cache.NewDatabaseStore(conn, "cachetest_cache", conn, "cachetest_locks"), "app_")
			rolledBack := errors.New("rolled back")

			err := db.Transaction(conn.Context(t.Context()), func(ctx context.Context) error {
				if _, err := db.Exec(ctx, "insert into cachetest_locks values ('held', 'someone', '2000-01-01 00:00:00')"); err != nil {
					return err
				}
				if err := c.Put(ctx, "user:1", "Taylor", time.Minute); err != nil {
					return err
				}
				if hits, err := c.IncrementOrAdd(ctx, "hits", 1, time.Minute); err != nil || hits != 1 {
					return fmt.Errorf("hits = %d, %v; want 1", hits, err)
				}
				if has, err := c.Has(ctx, "user:1"); err != nil || !has {
					return fmt.Errorf("the transaction doesn't see its own write (%v)", err)
				}

				return rolledBack
			})
			if !errors.Is(err, rolledBack) {
				t.Fatal(err)
			}

			if has, err := c.Has(t.Context(), "user:1"); err != nil || has {
				t.Errorf("the value outlived the rolled back transaction (%v)", err)
			}
		})
	}
}

func TestDatabaseLocksStayOutsideTheCallersTransaction(t *testing.T) {
	for _, u := range []struct{ name, url string }{
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn := open(t, u.url)
			c := cache.New(cache.NewDatabaseStore(conn, "cachetest_cache", conn, "cachetest_locks"), "app_")
			lock := c.Lock("invoices", time.Minute)
			rolledBack := errors.New("rolled back")

			err := db.Transaction(conn.Context(t.Context()), func(ctx context.Context) error {
				if acquired, err := lock.Acquire(ctx); err != nil || !acquired {
					return fmt.Errorf("acquired = %v, %v; want true", acquired, err)
				}
				if locked, err := c.Lock("invoices", time.Minute).IsLocked(t.Context()); err != nil || !locked {
					return fmt.Errorf("another context sees the lock as held: %v (%v), want true", locked, err)
				}

				return rolledBack
			})
			if !errors.Is(err, rolledBack) {
				t.Fatal(err)
			}
			if owned, err := lock.IsOwned(t.Context()); err != nil || !owned {
				t.Errorf("after the rollback, the lock is owned: %v (%v), want true", owned, err)
			}

			err = db.Transaction(conn.Context(t.Context()), func(ctx context.Context) error {
				if released, err := lock.Release(ctx); err != nil || !released {
					return fmt.Errorf("released = %v, %v; want true", released, err)
				}
				if locked, err := c.Lock("invoices", time.Minute).IsLocked(t.Context()); err != nil || locked {
					return fmt.Errorf("another context sees the lock as held: %v (%v), want false", locked, err)
				}

				return rolledBack
			})
			if !errors.Is(err, rolledBack) {
				t.Fatal(err)
			}
			if locked, err := lock.IsLocked(t.Context()); err != nil || locked {
				t.Errorf("after the rollback, the lock is held: %v (%v), want false", locked, err)
			}
		})
	}
}

func TestAFailedRefreshKeepsTheStaleValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		c := cache.New(cache.NewMemoryStore(), "app_")
		fail := false
		weather := func(context.Context) (string, error) {
			if fail {
				return "", errors.New("the API is down")
			}
			return "sunny", nil
		}

		if _, err := c.Flexible(ctx, "weather", time.Minute, time.Hour, weather); err != nil {
			t.Fatal(err)
		}
		fail = true
		time.Sleep(2 * time.Minute)
		var logged bytes.Buffer
		defer slog.SetDefault(slog.Default())
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		for range 2 {
			got, err := c.Flexible(ctx, "weather", time.Minute, time.Hour, weather)
			if got != "sunny" || err != nil {
				t.Errorf("Flexible returned %q, %v, want the stale sunny", got, err)
			}
			synctest.Wait()
		}
		if n := strings.Count(logged.String(), "refreshing the cache key weather failed: the API is down"); n != 2 {
			t.Errorf("the failed refreshes logged %d errors, want 2:\n%s", n, logged.String())
		}

		if _, err := c.Flexible(ctx, "forecast", time.Minute, time.Hour, weather); err == nil {
			t.Error("Flexible hid the error of a value it had to wait for")
		}
	})
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestFlexibleRefreshRunsAsApplicationBackgroundWork(t *testing.T) {
	logs := &lockedBuffer{}
	client := laraveltest.New(t, laravel.Options{
		Config: laraveltest.Config(),
		Logger: slog.New(slog.NewTextHandler(logs, nil)),
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Get("/weather", func(r *web.Request) *web.Response {
				mode := r.URL.Query().Get("mode")
				got, err := cache.Flexible(r, "weather", time.Minute, time.Hour, func(context.Context) (string, error) {
					switch mode {
					case "fail":
						return "", errors.New("the API is down")
					case "panic":
						panic("boom")
					case "ok":
						return "cloudy", nil
					default:
						return "sunny", nil
					}
				})
				if err != nil {
					return web.Fail(err)
				}
				return web.Text(got)
			})
		}},
	})

	client.Get("/api/weather").AssertOK().AssertSee("sunny")
	client.Travel(2 * time.Minute)

	client.Get("/api/weather?mode=fail").AssertOK().AssertSee("sunny")
	if !strings.Contains(logs.String(), "refreshing the cache key weather failed: the API is down") {
		t.Errorf("the failed refresh wasn't logged to the application's logger:\n%s", logs.String())
	}

	client.Get("/api/weather?mode=panic").AssertOK().AssertSee("sunny")
	if !strings.Contains(logs.String(), "refreshing the cache key weather panicked: boom") {
		t.Errorf("the panicked refresh wasn't logged to the application's logger:\n%s", logs.String())
	}

	client.Get("/api/weather?mode=ok").AssertOK().AssertSee("sunny")
	if got, ok, err := cache.Get[string](client.Context(), "weather"); got != "cloudy" || !ok || err != nil {
		t.Errorf("after the request completed, the cache holds %q, %t (%v), want cloudy", got, ok, err)
	}
}

type cacheScope struct {
	cache  *cache.Cache
	memos  *cache.Memos
	logger *slog.Logger
}

func (s cacheScope) Cache() *cache.Cache      { return s.cache }
func (s cacheScope) CacheMemos() *cache.Memos { return s.memos }
func (s cacheScope) Logger() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}

	return slog.Default()
}

func TestAMemoizedStaleValueIsRefreshedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := cache.New(cache.NewMemoryStore(), "app_")
		requestContext := func() context.Context {
			return scope.With(t.Context(), cacheScope{cache: c, memos: &cache.Memos{}})
		}
		var calls atomic.Int64
		release := make(chan struct{})
		count := func(context.Context) (int64, error) {
			n := calls.Add(1)
			if n == 2 {
				<-release
			}
			return n, nil
		}
		flexible := func(ctx context.Context) {
			if _, err := c.Memo().Flexible(ctx, "posts:count", 5*time.Minute, 10*time.Minute, count); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}

		flexible(requestContext())
		time.Sleep(6 * time.Minute)

		// The first request's refresh holds the lock while the second
		// request finds the value stale too, and remembers it.
		first, second := requestContext(), requestContext()
		flexible(first)
		flexible(second)
		close(release)
		synctest.Wait()

		// The second request still reads the stale value from its memo,
		// but the value was refreshed meanwhile, so nothing refreshes it
		// again.
		flexible(second)
		if calls.Load() != 2 {
			t.Errorf("the function ran %d times, want 2", calls.Load())
		}
	})
}

func TestPrefixesKeepApplicationsApart(t *testing.T) {
	each(t, func(t *testing.T, c *cache.Cache, expire func()) {
		ctx := t.Context()
		other := cache.New(c.Store(), "other_")
		if err := c.Put(ctx, "name", "Taylor", time.Minute); err != nil {
			t.Fatal(err)
		}
		if has, _ := other.Has(ctx, "name"); has {
			t.Error("a cache with another prefix read the value")
		}

		if err := other.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		if has, _ := c.Has(ctx, "name"); has {
			t.Error("flushing left a value in the store")
		}
	})
}

type warmCache struct{}

func (warmCache) Name() string        { return "cache:warm" }
func (warmCache) Description() string { return "Cache a greeting" }

func (warmCache) Run(ctx context.Context, _ *console.Console) error {
	return cache.Put(ctx, "greeting", "hello", time.Hour)
}

func TestTheApplicationsCacheIsReachedFromACommandAndATestsContext(t *testing.T) {
	cfg := laraveltest.Config()
	own := cache.NewMemoryStore()
	client := laraveltest.New(t, laravel.Options{Config: cfg, Cache: own, Commands: []laravel.Command{warmCache{}}})

	client.Command("cache:warm").AssertSuccessful()

	ctx := client.Context()
	if greeting, ok, err := cache.Get[string](ctx, "greeting"); greeting != "hello" || !ok || err != nil {
		t.Errorf("the test read %q, %t (%v), want the command's hello", greeting, ok, err)
	}
	if raw, _ := own.Get(t.Context(), cfg.Cache.Prefix+"greeting"); string(raw) != `"hello"` {
		t.Errorf("the application's store holds %s, want the command's \"hello\"", raw)
	}
	if ok, err := cache.Lock("reports", time.Minute).Acquire(ctx); !ok || err != nil {
		t.Fatalf("acquiring the lock returned %t, %v", ok, err)
	}
	if ok, _ := own.AcquireLock(t.Context(), cfg.Cache.Prefix+"reports", "another owner", time.Minute); ok {
		t.Error("the lock wasn't held in the application's store")
	}
	if err := cache.ForceReleaseLock(ctx, "reports"); err != nil {
		t.Fatalf("ForceReleaseLock returned %v", err)
	}
	if ok, err := cache.Lock("reports", time.Minute).Acquire(ctx); !ok || err != nil {
		t.Fatalf("acquiring after ForceReleaseLock returned %t, %v", ok, err)
	}

	defer func() {
		if message, _ := recover().(string); !strings.HasPrefix(message, "cache.Get needs the application's context") {
			t.Errorf("reading with t.Context() panicked with %q, want a panic that names cache.Get", message)
		}
	}()
	_, _, _ = cache.Get[string](t.Context(), "greeting")
}

func TestTheCacheLogsEachKeyWithoutItsPrefixOrValue(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
		Level: slog.LevelDebug,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	ctx := scope.With(t.Context(), cacheScope{
		cache:  cache.New(cache.NewMemoryStore(), "app_"),
		logger: logger,
	})

	if _, err := cache.Remember(ctx, "users:count", time.Minute, func(context.Context) (int, error) { return 42, nil }); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cache.Get[int](ctx, "users:count"); err != nil {
		t.Fatal(err)
	}
	if err := cache.Forget(ctx, "users:count"); err != nil {
		t.Fatal(err)
	}

	want := `level=DEBUG msg="cache missed" store=memory key=users:count
level=DEBUG msg="cache written" store=memory key=users:count
level=DEBUG msg="cache hit" store=memory key=users:count
level=DEBUG msg="cache forgotten" store=memory key=users:count
`
	if logs.String() != want {
		t.Errorf("the cache logged\n%s\nwant\n%s", logs.String(), want)
	}
}

func TestCacheStoreAndNamedReachTheApplicationsOwnStores(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Cache.Store = "memcached"
	memcached, reports := cache.NewMemoryStore(), cache.NewMemoryStore()
	ctx := laraveltest.New(t, laravel.Options{Config: cfg, CacheStores: map[string]cache.Store{"memcached": memcached, "reports": reports}}).Context()

	if err := cache.Put(ctx, "theme", "dark", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := cache.Use("reports").Put(ctx, "monthly", "ready", time.Minute); err != nil {
		t.Fatal(err)
	}

	if raw, _ := memcached.Get(t.Context(), cfg.Cache.Prefix+"theme"); string(raw) != `"dark"` {
		t.Errorf("the store CACHE_STORE names holds %s, want \"dark\"", raw)
	}
	if raw, _ := reports.Get(t.Context(), cfg.Cache.Prefix+"monthly"); string(raw) != `"ready"` {
		t.Errorf("the store Use(reports) reached holds %s, want \"ready\"", raw)
	}
}

func TestPruneDeletesExpiredRowsAtOnce(t *testing.T) {
	conn := open(t, "sqlite::memory:")
	ctx := t.Context()
	c := cache.New(cache.NewDatabaseStore(conn, "cachetest_cache", conn, "cachetest_locks"), "app_")
	if err := c.Put(ctx, "stale", "old", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := c.Put(ctx, "fresh", "new", time.Hour); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.Lock("stale", time.Minute).Acquire(ctx); !ok {
		t.Fatal("the lock wasn't acquired")
	}
	for _, statement := range []string{
		"update cachetest_cache set expiration = '2000-01-01 00:00:00' where " + conn.Dialect().Quote("key") + " = 'app_stale'",
		"update cachetest_locks set expiration = '2000-01-01 00:00:00'",
	} {
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}

	if prunes, err := c.Prune(ctx); err != nil || !prunes {
		t.Fatalf("pruning the database store reported %t, %v, want true, nil", prunes, err)
	}

	keys, err := db.Table("cachetest_cache").On(conn).Pluck[string](ctx, "key")
	if err != nil || len(keys) != 1 || keys[0] != "app_fresh" {
		t.Errorf("the cache table holds %v (%v), want only app_fresh", keys, err)
	}
	locks, err := db.Table("cachetest_locks").On(conn).Pluck[string](ctx, "key")
	if err != nil || len(locks) != 0 {
		t.Errorf("the locks table holds %v (%v), want no rows", locks, err)
	}
	if prunes, err := cache.New(cache.NewMemoryStore(), "").Prune(ctx); err != nil || prunes {
		t.Errorf("pruning a store that isn't a PruningStore reported %t, %v, want false, nil", prunes, err)
	}
}
