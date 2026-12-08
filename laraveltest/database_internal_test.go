package laraveltest

import (
	"os"
	"testing"
	"testing/synctest"
	"time"

	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlserver"
)

func TestHoldKeepsTheLockPastTheDefaultIdleTimeout(t *testing.T) {
	drivers := []db.Driver{postgres.Driver, mysql.Driver, sqlserver.Driver}
	for _, server := range []struct{ name, url string }{
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(server.name, func(t *testing.T) {
			if server.url == "" {
				t.Skip("no database URL is set")
			}

			synctest.Test(t, func(t *testing.T) {
				holder, err := hold(t.Context(), server.url, drivers)
				if err != nil || holder == nil {
					t.Fatalf("first hold returned (%v, %v), want a lock holder", holder, err)
				}
				defer func() { _ = holder.Close() }()

				time.Sleep(6 * time.Minute)
				synctest.Wait()

				other, err := hold(t.Context(), server.url, drivers)
				if err != nil {
					t.Fatalf("second hold returned error %v", err)
				}
				if other != nil {
					_ = other.Close()
					t.Fatal("a second caller claimed the database copy while the first holder was still open")
				}
			})
		})
	}
}
