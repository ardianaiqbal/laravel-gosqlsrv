package date_test

import (
	"encoding/json/v2"
	"os"
	"testing"
	"time"

	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/db/mysql"
	"go.laravel.com/db/postgres"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/db/sqlserver"
)

func TestDateArithmeticFollowsTheCalendar(t *testing.T) {
	jan31 := date.Date{Year: 2024, Month: time.January, Day: 31}
	tests := []struct {
		got  date.Date
		want string
	}{
		{jan31.AddDays(1), "2024-02-01"},
		{jan31.AddDays(-31), "2023-12-31"},
		{jan31.AddMonths(1), "2024-02-29"},
		{jan31.AddMonths(13), "2025-02-28"},
		{date.Date{Year: 2024, Month: time.February, Day: 29}.AddYears(1), "2025-02-28"},
	}
	for _, test := range tests {
		if got := test.got.String(); got != test.want {
			t.Errorf("got %s, want %s", got, test.want)
		}
	}

	if days := jan31.DaysUntil(date.Date{Year: 2024, Month: time.March, Day: 1}); days != 30 {
		t.Errorf("January 31 to March 1, 2024 is %d days, want 30", days)
	}
	if days := jan31.DaysUntil(date.Date{Year: 2024, Month: time.January, Day: 1}); days != -30 {
		t.Errorf("January 31 back to January 1 is %d days, want -30", days)
	}
	if !jan31.Before(jan31.AddDays(1)) || jan31.Before(jan31) || !jan31.AddDays(1).After(jan31) {
		t.Error("Before and After disagree with the calendar")
	}
	if jan31.Weekday() != time.Wednesday || jan31.Format("Monday, January 2") != "Wednesday, January 31" {
		t.Errorf("January 31, 2024 is a %s, formatted %q", jan31.Weekday(), jan31.Format("Monday, January 2"))
	}
}

func TestDatesAreTextAndJSON(t *testing.T) {
	type invoice struct {
		DueOn  date.Date  `json:"due_on"`
		PaidOn *date.Date `json:"paid_on"`
	}

	var got invoice
	if err := json.Unmarshal([]byte(`{"due_on": "2026-11-20", "paid_on": null}`), &got); err != nil {
		t.Fatal(err)
	}
	if got.DueOn != (date.Date{Year: 2026, Month: time.November, Day: 20}) || got.PaidOn != nil {
		t.Errorf("decoded %+v", got)
	}
	encoded, err := json.Marshal(got)
	if err != nil || string(encoded) != `{"due_on":"2026-11-20","paid_on":null}` {
		t.Errorf("encoded %s, %v", encoded, err)
	}

	for _, bad := range []string{"2026-02-30", "11/20/2026", "2026-11-20T00:00:00Z"} {
		if _, err := date.Parse(bad); err == nil {
			t.Errorf("Parse(%q) accepted it", bad)
		}
	}
}

func TestDatesReadAndWriteDateColumns(t *testing.T) {
	for _, u := range []struct{ name, url string }{
		{"sqlite", "sqlite://" + t.TempDir() + "/dates.sqlite"},
		{"postgres", os.Getenv("LARAVEL_TEST_POSTGRES_URL")},
		{"mysql", os.Getenv("LARAVEL_TEST_MYSQL_URL")},
		{"sqlserver", os.Getenv("LARAVEL_TEST_SQLSERVER_URL")},
	} {
		t.Run(u.name, func(t *testing.T) {
			if u.url == "" {
				t.Skip("no database URL is set")
			}
			conn, err := db.Open(db.Config{URL: u.url}, postgres.Driver, mysql.Driver, sqlite.Driver, sqlserver.Driver)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			ctx := conn.Context(t.Context())
			if err := conn.Schema().DropIfExists(ctx, "datetest_invoices"); err != nil {
				t.Fatal(err)
			}
			err = conn.Schema().Create(ctx, "datetest_invoices", func(table *db.Blueprint) {
				table.ID()
				table.Date("due_on")
				table.Date("paid_on").Nullable()
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Schema().DropIfExists(t.Context(), "datetest_invoices") })

			due := date.Date{Year: 2026, Month: time.November, Day: 20}
			if err := db.Table("datetest_invoices").Insert(ctx, db.Values{"due_on": due, "paid_on": nil}); err != nil {
				t.Fatal(err)
			}

			type invoiceRow struct {
				ID     int64
				DueOn  date.Date
				PaidOn *date.Date
			}
			invoices, err := db.Table("datetest_invoices").Where("due_on", "=", due).Get[invoiceRow](ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(invoices) != 1 || invoices[0].DueOn != due || invoices[0].PaidOn != nil {
				t.Errorf("read back %+v, want one invoice due %s and unpaid", invoices, due)
			}
		})
	}
}

func TestDateForHumansCountsWholeDays(t *testing.T) {
	ctx := at(t, time.Date(2026, time.November, 18, 23, 0, 0, 0, time.UTC))
	today := date.Today(ctx)
	tests := map[date.Date]string{
		today:               "today",
		today.AddDays(1):    "in 1 day",
		today.AddDays(-3):   "3 days ago",
		today.AddDays(15):   "in 2 weeks",
		today.AddMonths(-2): "2 months ago",
		today.AddYears(1):   "in 1 year",
	}
	for d, want := range tests {
		if got := d.ForHumans(ctx); got != want {
			t.Errorf("%s.ForHumans() = %q, want %q", d, got, want)
		}
	}
}
