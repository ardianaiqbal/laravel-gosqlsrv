package feature_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
	"go.laravel.com/feature"
)

// eachStore runs test on a memory store, and on a database store on SQLite,
// and on PostgreSQL and MySQL when LARAVEL_TEST_POSTGRES_URL and
// LARAVEL_TEST_MYSQL_URL are set. The table is the one the guide's migration
// creates.
func eachStore(t *testing.T, test func(t *testing.T, store feature.Store)) {
	t.Helper()

	t.Run("memory", func(t *testing.T) { test(t, feature.NewMemoryStore()) })

	for _, u := range databases(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			_, store := databaseStore(t, u.url)
			test(t, store)
		})
	}
}

func databases(t *testing.T) []struct{ name, url string } {
	return []struct{ name, url string }{
		{"sqlite", "sqlite://" + t.TempDir() + "/features.sqlite"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	}
}

// databaseStore returns a database store in a fresh copy of the table the
// guide's migration creates, with its connection.
func databaseStore(t *testing.T, url string) (*db.DB, *feature.DatabaseStore) {
	t.Helper()

	conn, err := db.Open(db.Config{URL: url}, postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.Schema().DropIfExists(t.Context(), "featuretest_features"); err != nil {
		t.Fatal(err)
	}
	err = conn.Schema().Create(t.Context(), "featuretest_features", func(table *db.Blueprint) {
		table.ID()
		table.String("name")
		table.String("scope")
		table.Text("value")
		table.Timestamps()
		table.Unique("name", "scope")
	})
	if err != nil {
		t.Fatal(err)
	}

	return conn, feature.NewDatabaseStore(conn, "featuretest_features")
}

func TestTheFirstAddWinsAndLaterAddsReturnIt(t *testing.T) {
	eachStore(t, func(t *testing.T, store feature.Store) {
		ctx := t.Context()

		var wg sync.WaitGroup
		earlier := make([][]byte, 8)
		for i := range earlier {
			wg.Go(func() {
				var err error
				earlier[i], err = store.Add(ctx, "new_api", "User|1", []byte(`"color-`+string(rune('a'+i))+`"`))
				if err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()

		stored := get(t, store, []string{"new_api"}, []string{"User|1"})[feature.Pair{Feature: "new_api", Scope: "User|1"}]
		added := 0
		for _, value := range earlier {
			switch {
			case value == nil:
				added++
			case string(value) != stored:
				t.Errorf("Add returned %s, but the store kept %s", value, stored)
			}
		}
		if added != 1 {
			t.Errorf("%d adds stored their value, want 1", added)
		}
	})
}

func TestStoresReadWriteAndDeleteByFeatureAndScope(t *testing.T) {
	eachStore(t, func(t *testing.T, store feature.Store) {
		ctx := t.Context()
		must(t, store.Set(ctx, "new_api", "User|1", []byte("true")))
		must(t, store.Set(ctx, "new_api", "User|2", []byte("false")))
		must(t, store.Set(ctx, "new_api", "User|1", []byte(`"replaced"`)))
		must(t, store.Set(ctx, "purchase-button", "User|1", []byte(`"tart-orange"`)))
		must(t, store.Set(ctx, "billing_v2", "Team|1", []byte("true")))

		want := map[feature.Pair]string{
			{Feature: "new_api", Scope: "User|1"}:         `"replaced"`,
			{Feature: "new_api", Scope: "User|2"}:         "false",
			{Feature: "purchase-button", Scope: "User|1"}: `"tart-orange"`,
		}
		got := get(t, store, []string{"new_api", "purchase-button"}, []string{"User|1", "User|2", "User|3"})
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("Get (-want +got):\n%s", diff)
		}

		must(t, store.UpdateAll(ctx, "new_api", []byte("true")))
		must(t, store.Forget(ctx, "purchase-button", "User|1"))
		want = map[feature.Pair]string{
			{Feature: "new_api", Scope: "User|1"}: "true",
			{Feature: "new_api", Scope: "User|2"}: "true",
		}
		got = get(t, store, []string{"new_api", "purchase-button"}, []string{"User|1", "User|2", "User|3"})
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("after UpdateAll and Forget (-want +got):\n%s", diff)
		}

		names, err := store.Names(ctx)
		must(t, err)
		slices.Sort(names)
		if diff := cmp.Diff([]string{"billing_v2", "new_api"}, slices.Compact(names)); diff != "" {
			t.Errorf("Names (-want +got):\n%s", diff)
		}

		must(t, store.Purge(ctx))
		must(t, store.Purge(ctx, "new_api"))
		names, err = store.Names(ctx)
		must(t, err)
		if diff := cmp.Diff([]string{"billing_v2"}, slices.Compact(names)); diff != "" {
			t.Errorf("Names after Purge (-want +got):\n%s", diff)
		}
	})
}

func get(t *testing.T, store feature.Store, features, scopes []string) map[feature.Pair]string {
	t.Helper()

	values, err := store.Get(context.Background(), features, scopes)
	must(t, err)
	got := map[feature.Pair]string{}
	for pair, value := range values {
		got[pair] = string(value)
	}

	return got
}

func must(t *testing.T, err error) {
	t.Helper()

	if err != nil {
		t.Fatal(err)
	}
}

func TestDatabaseStoreWritesJoinTheCallersTransaction(t *testing.T) {
	for _, u := range databases(t) {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, store := databaseStore(t, u.url)
			rolledBack := errors.New("rolled back")

			err := db.Transaction(conn.Context(t.Context()), func(ctx context.Context) error {
				if err := db.Table("featuretest_features").Insert(ctx, db.Values{"name": "billing_v2", "scope": "Team|1", "value": "true"}); err != nil {
					return err
				}
				if _, err := store.Add(ctx, "new_api", "User|1", []byte("true")); err != nil {
					return err
				}

				return rolledBack
			})
			if !errors.Is(err, rolledBack) {
				t.Fatal(err)
			}

			if stored := get(t, store, []string{"new_api"}, []string{"User|1"}); len(stored) != 0 {
				t.Errorf("the value outlived the rolled back transaction: %s", stored)
			}
		})
	}
}
