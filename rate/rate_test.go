package rate_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/cache"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/internal/scope"
	"go.laravel.com/rate"
	"go.laravel.com/validation"
)

type cacheScope struct{ cache *cache.Cache }

func (s cacheScope) Cache() *cache.Cache { return s.cache }

// inBubble runs test with a context whose application has a memory cache,
// on a fake clock, which time.Sleep moves forward at once.
func inBubble(t *testing.T, test func(t *testing.T, ctx context.Context)) {
	synctest.Test(t, func(t *testing.T) {
		test(t, withCache(t, cache.NewMemoryStore()))
	})
}

// withCache returns a context whose application keeps its cache in store.
func withCache(t *testing.T, store cache.Store) context.Context {
	return scope.With(t.Context(), cacheScope{cache.New(store, "")})
}

// burst attempts until the limit refuses, and returns how many attempts it
// allowed and how long the refused one must wait.
func burst(t *testing.T, ctx context.Context, key string, limit rate.Limit) (int, time.Duration) {
	t.Helper()

	for allowed := 0; ; allowed++ {
		_, err := rate.Attempt(ctx, key, limit)
		var tooMany *rate.TooManyAttemptsError
		if errors.As(err, &tooMany) {
			return allowed, tooMany.RetryAfter
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestALimitAllowsABurstThenOneAttemptEachInterval(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		limit := rate.PerMinute(60)

		quota, err := rate.Attempt(ctx, "api", limit)
		if err != nil || quota != (rate.Quota{Limit: 60, Remaining: 59}) {
			t.Errorf("the first attempt left %+v (%v), want 59 of 60", quota, err)
		}
		if allowed, wait := burst(t, ctx, "api", limit); allowed != 59 || wait != time.Second {
			t.Errorf("the burst allowed %d more and waits %s, want 59 and 1s", allowed, wait)
		}

		time.Sleep(time.Second)
		if allowed, wait := burst(t, ctx, "api", limit); allowed != 1 || wait != time.Second {
			t.Errorf("a second later, %d were allowed and the next waits %s, want 1 and 1s", allowed, wait)
		}

		// A quiet minute fills the bucket again.
		time.Sleep(62 * time.Second)
		if quota, err := rate.Check(ctx, "api", limit); quota.Remaining != 60 || err != nil {
			t.Errorf("after a quiet minute %d remain (%v), want 60", quota.Remaining, err)
		}
	})
}

func TestALimitOfOneWaitsExactlyItsSpan(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		limit := rate.PerHour(1)
		if allowed, wait := burst(t, ctx, "report", limit); allowed != 1 || wait != time.Hour {
			t.Fatalf("allowed %d and waits %s, want 1 and 1h", allowed, wait)
		}

		// The refused attempts didn't count, so the wait didn't grow.
		time.Sleep(time.Hour - time.Nanosecond)
		if _, err := rate.Attempt(ctx, "report", limit); err == nil {
			t.Error("an attempt a nanosecond early was allowed")
		}
		time.Sleep(time.Nanosecond)
		if _, err := rate.Attempt(ctx, "report", limit); err != nil {
			t.Errorf("an attempt after exactly an hour was refused: %v", err)
		}
	})
}

func TestLimitsThatDontDivideTheirSpanAllowExactlyTheirMax(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		for _, max := range []int{3, 7, 1000} {
			if allowed, _ := burst(t, ctx, strconv.Itoa(max), rate.PerSecond(max)); allowed != max {
				t.Errorf("PerSecond(%d) allowed %d", max, allowed)
			}
		}
	})
}

func TestKeysCountSeparately(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		burst(t, ctx, "taylor", rate.PerMinute(2))

		if _, err := rate.Attempt(ctx, "abigail", rate.PerMinute(2)); err != nil {
			t.Errorf("another key was refused: %v", err)
		}
		if _, err := rate.Attempt(ctx, "taylor", rate.PerSecond(2)); err != nil {
			t.Errorf("the same key over another span was refused: %v", err)
		}
	})
}

func TestAKeyKeepsTheShareOfItsLimitItUsedWhenTheLimitChanges(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		for range 2 {
			if _, err := rate.Attempt(ctx, "team:42", rate.PerMinute(4)); err != nil {
				t.Fatal(err)
			}
		}

		quota, err := rate.Check(ctx, "team:42", rate.PerMinute(2))
		if err != nil || quota.Remaining != 1 {
			t.Errorf("after using half of 4 a minute, %d of 2 a minute remain (%v), want 1", quota.Remaining, err)
		}
	})
}

func TestCheckHitAndClearCountOnlySomeAttempts(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		limit := rate.PerMinute(2)

		for range 3 {
			if quota, err := rate.Check(ctx, "login", limit); quota.Remaining != 2 || err != nil {
				t.Fatalf("Check left %d (%v), want 2: it mustn't count", quota.Remaining, err)
			}
		}

		// Hit counts even past the limit.
		for range 3 {
			if err := rate.Hit(ctx, "login", limit); err != nil {
				t.Fatal(err)
			}
		}
		_, err := rate.Check(ctx, "login", limit)
		var tooMany *rate.TooManyAttemptsError
		if !errors.As(err, &tooMany) || tooMany.RetryAfter != time.Minute {
			t.Errorf("after three hits Check returned %v, want a wait of 1m: the third hit is one interval past the two the limit allows", err)
		}

		if err := rate.Clear(ctx, "login"); err != nil {
			t.Fatal(err)
		}
		if quota, err := rate.Check(ctx, "login", limit); quota.Remaining != 2 || err != nil {
			t.Errorf("after Clear %d remain (%v), want 2", quota.Remaining, err)
		}
	})
}

func TestAnAttemptOverOneOfSeveralLimitsCountsAgainstNone(t *testing.T) {
	inBubble(t, func(t *testing.T, ctx context.Context) {
		perSecond, perMinute := rate.PerSecond(5), rate.PerMinute(2)

		quota, err := rate.Attempt(ctx, "export", perSecond, perMinute)
		if err != nil || quota != (rate.Quota{Limit: 2, Remaining: 1}) {
			t.Errorf("the first attempt left %+v (%v), want the minute's 1 of 2", quota, err)
		}
		if _, err := rate.Attempt(ctx, "export", perSecond, perMinute); err != nil {
			t.Fatal(err)
		}
		_, err = rate.Attempt(ctx, "export", perSecond, perMinute)
		var tooMany *rate.TooManyAttemptsError
		if !errors.As(err, &tooMany) || tooMany.Limit != 2 {
			t.Fatalf("the third attempt returned %v, want the minute's limit to refuse it", err)
		}

		if quota, _ := rate.Check(ctx, "export", perSecond); quota.Remaining != 3 {
			t.Errorf("the per-second limit has %d left, want 3", quota.Remaining)
		}
	})
}

func TestTooManyAttemptsSaysWhenToRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		err := &rate.TooManyAttemptsError{Limit: 60, RetryAfter: 1500 * time.Millisecond}
		header := err.Header()

		want := map[string]string{
			"Retry-After":           "2",
			"X-RateLimit-Limit":     "60",
			"X-RateLimit-Remaining": "0",
			"X-RateLimit-Reset":     strconv.FormatInt(time.Now().Unix()+2, 10),
		}
		for name, value := range want {
			if got := header.Get(name); got != value {
				t.Errorf("%s is %q, want %q", name, got, value)
			}
		}
		if err.StatusCode() != 429 {
			t.Errorf("the status is %d, want 429", err.StatusCode())
		}
	})
}

// TestAttemptsThatRaceAllowExactlyTheLimit counts on every store, as
// servers that share a database would.
func TestAttemptsThatRaceAllowExactlyTheLimit(t *testing.T) {
	stores := map[string]func(t *testing.T) cache.Store{
		"memory":    func(*testing.T) cache.Store { return cache.NewMemoryStore() },
		"sqlite":    func(t *testing.T) cache.Store { return databaseStore(t, "sqlite::memory:") },
		"postgres":  func(t *testing.T) cache.Store { return databaseStore(t, os.Getenv("LARAVEL_TEST_POSTGRES_URL")) },
		"mysql":     func(t *testing.T) cache.Store { return databaseStore(t, os.Getenv("LARAVEL_TEST_MYSQL_URL")) },
		"sqlserver": func(t *testing.T) cache.Store { return databaseStore(t, os.Getenv("LARAVEL_TEST_SQLSERVER_URL")) },
	}
	for _, name := range []string{"memory", "sqlite", "postgres", "mysql", "sqlserver"} {
		t.Run(name, func(t *testing.T) {
			ctx := withCache(t, stores[name](t))

			var allowed atomic.Int64
			var wg sync.WaitGroup
			for range 40 {
				wg.Go(func() {
					_, err := rate.Attempt(ctx, "signups", rate.PerMinute(15))
					var tooMany *rate.TooManyAttemptsError
					switch {
					case err == nil:
						allowed.Add(1)
					case !errors.As(err, &tooMany):
						t.Error(err)
					}
				})
			}
			wg.Wait()

			if allowed.Load() != 15 {
				t.Errorf("%d attempts were allowed, want 15", allowed.Load())
			}
		})
	}
}

func databaseStore(t *testing.T, url string) cache.Store {
	t.Helper()
	if url == "" {
		t.Skip("no database URL is set")
	}

	conn, err := db.Open(db.Config{URL: url}, postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	key, value, datetime := conn.Dialect().Quote("key"), "text", "datetime"
	switch conn.Dialect() {
	case db.Postgres:
		datetime = "timestamp(6)"
	case db.MySQL, db.MariaDB:
		datetime = "datetime(6)"
	case db.SQLServer:
		value, datetime = "nvarchar(max)", "datetime2(6)"
	}
	for _, statement := range []string{
		"drop table if exists ratetest_cache",
		"drop table if exists ratetest_locks",
		"create table ratetest_cache (" + key + " varchar(255) primary key, value " + value + " not null, expiration " + datetime + " not null)",
		"create table ratetest_locks (" + key + " varchar(255) primary key, owner varchar(255) not null, expiration " + datetime + " not null)",
	} {
		if _, err := conn.Exec(t.Context(), statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	return cache.NewDatabaseStore(conn, "ratetest_cache", conn, "ratetest_locks")
}

func TestOnReportsTheWaitAsAFieldError(t *testing.T) {
	for _, tc := range []struct {
		wait time.Duration
		want string
	}{
		{9200 * time.Millisecond, "Try again in 10 seconds."},
		{10 * time.Second, "Try again in 10 seconds."},
		{300 * time.Millisecond, "Try again in 1 seconds."},
	} {
		tooMany := &rate.TooManyAttemptsError{Limit: 3, RetryAfter: tc.wait}

		got := tooMany.On("body", "Try again in :seconds seconds.")
		want := validation.Errors{{Field: "body", Messages: []string{tc.want}}}
		if diff := cmp.Diff(want, got.Fields); diff != "" || got.Bag != "" {
			t.Errorf("waiting %v: the error differs (-want +got):\n%s, bag %q", tc.wait, diff, got.Bag)
		}
	}
}
