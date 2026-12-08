package laravel_test

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	laravel "go.laravel.com"
	"go.laravel.com/cache"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/db"
	"go.laravel.com/httpclient"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mail/resend"
	"go.laravel.com/mail/ses"
	"go.laravel.com/notification"
	"go.laravel.com/process"
	"go.laravel.com/processtest"
	"go.laravel.com/queue"
	"go.laravel.com/redis"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/slack"
	"go.laravel.com/sms"
	"go.laravel.com/web"
)

// Markers are values that the leak test plants in each traced path, and
// that no exported span may hold.
const (
	markerEmail    = "leak-recipient@example.com"
	markerPhone    = "+15550007311"
	markerSubject  = "leak-subject-7311"
	markerBody     = "leak-body-7311"
	markerBound    = "leak-bound-7311"
	markerLiteral  = "leak-literal-7311"
	markerRedis    = "leak-redis-7311"
	markerResponse = "leak-response-7311"
	markerQuery    = "leak-query-7311"
	markerJSON     = "leak-json-7311"
)

var markers = []string{markerEmail, markerPhone, markerSubject, markerBody, markerBound, markerLiteral, markerRedis, markerResponse, markerQuery, markerJSON}

type leakMail struct{}

func (leakMail) Build() mail.Message {
	return mail.Message{Subject: markerSubject, HTML: "<p>" + markerBody + "</p>", Text: markerBody}
}

type slackPolicyTarget struct{ webhook string }

func (t slackPolicyTarget) SlackRoute() slack.Route { return slack.Route{Webhook: t.webhook} }

type slackPolicyNotice struct{}

func (slackPolicyNotice) Messages(slackPolicyTarget) (notification.Messages, error) {
	return notification.Messages{Channels: []any{slack.Message{Text: "Hi"}}}, nil
}

// echoingProvider rejects every request to Resend's, SES's, and Telnyx's
// APIs, and repeats the request's body in its error, as providers do with
// the address or number they refuse.
func echoingProvider(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		echo, _ := json.Marshal("rejected " + string(body))
		switch {
		case strings.HasPrefix(r.URL.Path, "/v2/messages"):
			fmt.Fprintf(w, `{"errors":[{"code":"10002","title":"Invalid phone number","detail":%s}]}`, echo)
		default:
			fmt.Fprintf(w, `{"message":%s}`, echo)
		}
	}))
	t.Cleanup(server.Close)

	return server
}

func TestExportedSpansHoldNoPlantedValues(t *testing.T) {
	redisURL := os.Getenv("LARAVEL_TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("LARAVEL_TEST_REDIS_URL isn't set")
	}
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		provider := echoingProvider(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream failed for "+markerResponse)
		}))
		t.Cleanup(upstream.Close)

		cfg.App.Debug = true
		cfg.Log.Level = slog.LevelDebug
		cfg.Redis.Connections = map[string]config.RedisConnection{"default": {URL: redisURL, DB: 9}}
		cfg.Queue.Default = "redis"
		cfg.Queue.Connections = map[string]config.QueueConnection{
			"redis": {Driver: "redis", Connection: "default", Queue: "leaks-" + strings.ToLower(rand.Text())},
		}
		cfg.SMS.From = "+15550000000"
		cfg.SMS.Telnyx = config.Telnyx{Key: "telnyx-key", Endpoint: provider.URL}
		cfg.SMS.Senders = map[string]config.Telnyx{"telnyx": {Key: "telnyx-key", Endpoint: provider.URL}}

		placeholder, cast := "?", "select cast(? as signed) + 0 from apptest_leaks"
		var failing string
		switch conn.Dialect() {
		case db.Postgres:
			placeholder, cast = "$1", "select $1::int"
			failing = cast
		case db.MySQL:
			failing = "insert into apptest_leaks (n) values (?)"
		case db.SQLServer:
			cast = "select cast(? as int)"
			failing = "insert into apptest_leaks (n) values (?)"
		default:
			failing = "insert into apptest_leaks (missing) values (?)"
		}
		for _, statement := range []string{"drop table if exists apptest_leaks", "create table apptest_leaks (n integer)"} {
			if _, err := conn.Exec(conn.Context(t.Context()), statement); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _, _ = conn.Exec(context.Background(), "drop table apptest_leaks") })

		options := laravel.Options{
			Config:  cfg,
			Drivers: databaseDrivers,
			Jobs:    []any{countJob{}},
			Mailers: map[string]mail.Transport{
				"resend": &resend.Transport{Key: "re_key", Endpoint: provider.URL},
				"ses": ses.New(config.SES{
					Region:      "us-east-1",
					Credentials: config.AWSCredentials{AccessKeyID: "ak", SecretAccessKey: "sk"},
					Endpoint:    provider.URL,
				}),
			},
		}
		options.Routes.Web = func(route *routing.Router, _ *config.Config) {
			route.Get("/mail", func(r *web.Request) *web.Response {
				to := mail.Address{Email: markerEmail}
				for _, mailer := range []string{"log", "resend", "ses"} {
					err := mail.Use(mailer).To(to).Send(r, leakMail{})
					if (err == nil) != (mailer == "log") {
						return web.Fail(fmt.Errorf("the %s mailer returned %v", mailer, err))
					}
				}
				if err := sms.Use("log").To(markerPhone).Send(r, markerBody); err != nil {
					return web.Fail(err)
				}
				if err := sms.Use("telnyx").To(markerPhone).Send(r, markerBody); err == nil {
					return web.Fail(errors.New("Telnyx accepted a message it rejected"))
				}
				return web.NoContent()
			})
			route.Get("/sql", func(r *web.Request) *web.Response {
				if _, err := db.Select[struct{ N int }](r, "select 1 as n from apptest_leaks where n <> "+placeholder, markerBound); err != nil && conn.Dialect() != db.Postgres && conn.Dialect() != db.SQLServer {
					return web.Fail(err)
				}
				if _, err := db.Select[struct{ V string }](r, "select '"+markerLiteral+"' as v"); err != nil {
					return web.Fail(err)
				}
				if _, err := db.Exec(r, failing, markerBound); err == nil {
					return web.Fail(errors.New("the failing statement succeeded"))
				}
				_, _ = db.Select[struct{ N int }](r, cast, markerBound)
				return web.NoContent()
			})
			route.Get("/redis", func(r *web.Request) *web.Response {
				client := redis.From(r)
				if err := client.Set(r, "leaks", markerRedis, 0).Err(); err != nil {
					return web.Fail(err)
				}
				if err := client.Do(r, "BREWCOFFEE", markerRedis).Err(); err == nil {
					return web.Fail(errors.New("Redis ran an unknown command"))
				}
				return web.NoContent()
			})
			route.Get("/http", func(r *web.Request) *web.Response {
				if _, err := httpclient.EnsureSuccessful().Get(r, upstream.URL+"/report?token="+markerQuery); err == nil {
					return web.Fail(errors.New("the failing request succeeded"))
				}
				return web.NoContent()
			})
			route.Get("/charge", func(r *web.Request) *web.Response {
				_, err := db.Exec(r, failing, markerBound)
				return web.Fail(fmt.Errorf("charge: %w", err))
			})
			route.Get("/json", func(r *web.Request) *web.Response {
				return web.JSON(map[string]float64{markerJSON: math.Inf(1)})
			})
			route.Get("/count", func(r *web.Request) *web.Response {
				if _, err := queue.Dispatch(r, countJob{Counts: map[string]wordCount{markerJSON: 3}}); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}
		exporter := traced(&options)
		client := laraveltest.New(t, options)

		client.Get("/mail").AssertNoContent()
		client.Get("/sql").AssertNoContent()
		client.Get("/redis").AssertNoContent()
		client.Get("/http").AssertNoContent()
		client.Get("/charge").AssertStatus(http.StatusInternalServerError)
		client.Get("/json").AssertStatus(http.StatusInternalServerError)
		client.Get("/count").AssertNoContent()
		client.Command("queue:work redis --stop-when-empty").AssertSuccessful()

		spans := exporter.GetSpans()
		for _, name := range []string{"GET /mail", "mail.send", "sms.send", "POST", "GET /sql", "SELECT apptest_leaks", "SELECT", "GET /redis", "SET", "BREWCOFFEE", "GET /http", "GET", "GET /charge", "GET /json", "reports.count"} {
			spanNamed(t, spans, name)
		}
		for _, span := range spans {
			exported := exportedText(span)
			for _, marker := range markers {
				if strings.Contains(exported, marker) {
					t.Errorf("the span %q exports %q:\n%s", span.Name, marker, exported)
				}
			}
		}
	})
}

// exportedText returns everything that a span exports as text: its name,
// status, attributes, and events.
func exportedText(span tracetest.SpanStub) string {
	var b strings.Builder
	fmt.Fprintf(&b, "name=%s status=%s\n", span.Name, span.Status.Description)
	for _, kv := range span.Attributes {
		fmt.Fprintf(&b, "  %s=%s\n", kv.Key, kv.Value.String())
	}
	for _, event := range span.Events {
		fmt.Fprintf(&b, "  event %s\n", event.Name)
		for _, kv := range event.Attributes {
			fmt.Fprintf(&b, "    %s=%s\n", kv.Key, kv.Value.String())
		}
	}
	for _, kv := range span.Resource.Attributes() {
		fmt.Fprintf(&b, "  resource %s=%s\n", kv.Key, kv.Value.String())
	}

	return b.String()
}

type conformanceRow struct {
	name                   string
	needs                  string // environment variable required to run the row
	setup                  func(t *testing.T, options *laravel.Options)
	run                    func(t *testing.T, client *laraveltest.Client)
	span                   string
	index                  int // picks one of several spans sharing span's name
	kind                   trace.SpanKind
	attrs                  map[string]string
	failed                 bool
	errorType, description string
}

func onRoute(path string, handler func(r *web.Request) *web.Response) func(*testing.T, *laravel.Options) {
	return func(_ *testing.T, options *laravel.Options) {
		options.Routes.Web = func(route *routing.Router, _ *config.Config) { route.Get(path, handler) }
	}
}

func getting(path string) func(*testing.T, *laraveltest.Client) {
	return func(_ *testing.T, client *laraveltest.Client) { client.Get(path) }
}

func onCommand(name string, run func(ctx context.Context) error) func(*testing.T, *laravel.Options) {
	return func(_ *testing.T, options *laravel.Options) {
		options.Commands = []laravel.Command{&funcCommand{name: name, run: run}}
	}
}

func running(name string) func(*testing.T, *laraveltest.Client) {
	return func(_ *testing.T, client *laraveltest.Client) { client.Command(name) }
}

// onDatabase points the application at url, after expanding the environment
// variables in it, such as $LARAVEL_TEST_POSTGRES_URL.
func onDatabase(url string, handler func(r *web.Request) *web.Response) func(*testing.T, *laravel.Options) {
	return func(t *testing.T, options *laravel.Options) {
		options.Config.Database.URL = os.ExpandEnv(url)
		options.Drivers = databaseDrivers
		onRoute("/query", handler)(t, options)
	}
}

// onProvider sends mail and SMS through a provider that rejects them.
func onProvider(send func(r *web.Request) error) func(*testing.T, *laravel.Options) {
	return func(t *testing.T, options *laravel.Options) {
		provider := echoingProvider(t)
		options.Config.SMS.From = "+15550000000"
		options.Config.SMS.Senders = map[string]config.Telnyx{"telnyx": {Key: "telnyx-key", Endpoint: provider.URL}}
		options.Mailers = map[string]mail.Transport{
			"resend": &resend.Transport{Key: "re_key", Endpoint: provider.URL},
			"ses": ses.New(config.SES{
				Region:      "us-east-1",
				Credentials: config.AWSCredentials{AccessKeyID: "ak", SecretAccessKey: "sk"},
				Endpoint:    provider.URL,
			}),
		}
		onRoute("/send", func(r *web.Request) *web.Response {
			_ = send(r)
			return web.NoContent()
		})(t, options)
	}
}

func failingQuery(r *web.Request) *web.Response {
	_, err := db.Exec(r, "select * from apptest_missing")
	return web.Fail(err)
}

var conformance = []conformanceRow{
	{
		name:  "a server span for a 5xx response without an error",
		setup: onRoute("/unavailable", func(r *web.Request) *web.Response { return web.Abort(http.StatusServiceUnavailable) }),
		run:   getting("/unavailable"),
		span:  "GET /unavailable", kind: trace.SpanKindServer,
		attrs:  map[string]string{"http.request.method": "GET", "http.route": "/unavailable", "http.response.status_code": "503"},
		failed: true, errorType: "503", description: "Service Unavailable",
	},
	{
		name:  "a server span for an app error",
		setup: onRoute("/checkout", func(r *web.Request) *web.Response { return web.Fail(errors.New("the payment gateway timed out")) }),
		run:   getting("/checkout"),
		span:  "GET /checkout", kind: trace.SpanKindServer,
		attrs:  map[string]string{"http.response.status_code": "500"},
		failed: true, errorType: "_OTHER", description: "the payment gateway timed out",
	},
	{
		name: "a server span for an unknown method",
		setup: func(_ *testing.T, options *laravel.Options) {
			options.Routes.Web = func(route *routing.Router, _ *config.Config) {
				route.Any("/coffee", func(r *web.Request) *web.Response { return web.Text(r.Method) })
			}
		},
		run: func(_ *testing.T, client *laraveltest.Client) {
			client.Do(httptest.NewRequest("BREW", "/coffee", nil))
		},
		span: "HTTP /coffee", kind: trace.SpanKindServer,
		attrs: map[string]string{"http.request.method": "_OTHER", "http.request.method_original": "BREW", "http.response.status_code": "200"},
	},
	{
		name: "a client span for a 4xx response",
		setup: onRoute("/lookup", func(r *web.Request) *web.Response {
			_, _ = httpclient.EnsureSuccessful().Get(r, "https://api.example.com/missing?key=value")
			return web.NoContent()
		}),
		run: func(t *testing.T, client *laraveltest.Client) {
			httpclienttest.New(client).Respond("api.example.com/missing*", httpclienttest.Status(http.StatusNotFound))
			client.Get("/lookup")
		},
		span: "GET", kind: trace.SpanKindClient,
		attrs:  map[string]string{"http.request.method": "GET", "http.response.status_code": "404", "url.full": "https://api.example.com/missing?key=REDACTED", "server.address": "api.example.com"},
		failed: true, errorType: "404", description: "HTTP 404",
	},
	{
		name:  "the failed first attempt of a retried request",
		setup: onRoute("/retry", retried),
		run:   retrying,
		span:  "GET", kind: trace.SpanKindClient,
		attrs:  map[string]string{"http.response.status_code": "503"},
		failed: true, errorType: "503", description: "HTTP 503",
	},
	{
		name:  "the successful second attempt of a retried request",
		setup: onRoute("/retry", retried),
		run:   retrying,
		span:  "GET", index: 1, kind: trace.SpanKindClient,
		attrs: map[string]string{"http.response.status_code": "200", "http.request.resend_count": "1"},
	},
	{
		name: "a client span for a refused connection",
		setup: onRoute("/refused", func(r *web.Request) *web.Response {
			_, _ = httpclient.Get(r, "http://127.0.0.1:1/")
			return web.NoContent()
		}),
		run:  getting("/refused"),
		span: "GET", kind: trace.SpanKindClient,
		failed: true, errorType: "connection_refused", description: "connection_refused",
	},
	{
		name: "a client span for a timeout",
		setup: func(t *testing.T, options *laravel.Options) {
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
			t.Cleanup(slow.Close)
			onRoute("/slow", func(r *web.Request) *web.Response {
				_, _ = httpclient.Timeout(20*time.Millisecond).Get(r, slow.URL)
				return web.NoContent()
			})(t, options)
		},
		run:  getting("/slow"),
		span: "GET", kind: trace.SpanKindClient,
		failed: true, errorType: "timeout", description: "timeout",
	},
	{
		name:  "a failed query on SQLite",
		setup: onDatabase("sqlite::memory:", failingQuery),
		run:   getting("/query"),
		span:  "SELECT apptest_missing", kind: trace.SpanKindClient,
		attrs:  map[string]string{"db.system.name": "sqlite", "db.operation.name": "SELECT"},
		failed: true, errorType: "_OTHER", description: "database error",
	},
	{
		name:  "a failed query on PostgreSQL",
		needs: "LARAVEL_TEST_POSTGRES_URL",
		setup: onDatabase("$LARAVEL_TEST_POSTGRES_URL", failingQuery),
		run:   getting("/query"),
		span:  "SELECT apptest_missing", kind: trace.SpanKindClient,
		attrs:  map[string]string{"db.system.name": "postgresql", "db.response.status_code": "42P01"},
		failed: true, errorType: "42P01", description: "database error 42P01",
	},
	{
		name:  "a failed query on MySQL",
		needs: "LARAVEL_TEST_MYSQL_URL",
		setup: onDatabase("$LARAVEL_TEST_MYSQL_URL", failingQuery),
		run:   getting("/query"),
		span:  "SELECT apptest_missing", kind: trace.SpanKindClient,
		attrs:  map[string]string{"db.system.name": "mysql", "db.response.status_code": "1146"},
		failed: true, errorType: "1146", description: "database error 1146",
	},
	{
		name:  "a failed query on SQL Server",
		needs: "LARAVEL_TEST_SQLSERVER_URL",
		setup: onDatabase("$LARAVEL_TEST_SQLSERVER_URL", failingQuery),
		run:   getting("/query"),
		span:  "SELECT apptest_missing", kind: trace.SpanKindClient,
		attrs:  map[string]string{"db.system.name": "microsoft.sql_server", "db.response.status_code": "208"},
		failed: true, errorType: "208", description: "database error 208",
	},
	{
		name:  "a server span for an app error wrapping a failed query",
		needs: "LARAVEL_TEST_POSTGRES_URL",
		setup: onDatabase("$LARAVEL_TEST_POSTGRES_URL", func(r *web.Request) *web.Response {
			_, err := db.Exec(r, "select * from apptest_missing")
			return web.Fail(fmt.Errorf("charge: %w", err))
		}),
		run:  getting("/query"),
		span: "GET /query", kind: trace.SpanKindServer,
		failed: true, errorType: "42P01", description: "database error 42P01",
	},
	{
		name:  "a failed Redis command",
		needs: "LARAVEL_TEST_REDIS_URL",
		setup: func(t *testing.T, options *laravel.Options) {
			options.Config.Redis.Connections = map[string]config.RedisConnection{"default": {URL: os.Getenv("LARAVEL_TEST_REDIS_URL"), DB: 9}}
			onRoute("/redis", func(r *web.Request) *web.Response {
				_ = redis.From(r).Do(r, "BREWCOFFEE").Err()
				return web.NoContent()
			})(t, options)
		},
		run:  getting("/redis"),
		span: "BREWCOFFEE", kind: trace.SpanKindClient,
		attrs:  map[string]string{"db.system.name": "redis", "db.operation.name": "BREWCOFFEE"},
		failed: true, errorType: "ERR", description: "redis error ERR",
	},
	{
		name: "a cache read whose value doesn't decode",
		setup: onRoute("/cache", func(r *web.Request) *web.Response {
			_ = cache.Put(r, "visits", "many", time.Minute)
			_, _, _ = cache.Get[int](r, "visits")
			return web.NoContent()
		}),
		run:  getting("/cache"),
		span: "cache.get", kind: trace.SpanKindClient,
		attrs:  map[string]string{"cache.key": "visits"},
		failed: true, errorType: "decode", description: "cache decode failed",
	},
	{
		name: "an email that Resend rejects",
		setup: onProvider(func(r *web.Request) error {
			return mail.Use("resend").To(mail.Address{Email: "a@example.com"}).Send(r, tracedMail{})
		}),
		run:  getting("/send"),
		span: "mail.send", kind: trace.SpanKindClient,
		attrs:  map[string]string{"mail.transport": "resend"},
		failed: true, errorType: "422", description: "Resend rejected the email with HTTP 422",
	},
	{
		name: "an email that SES rejects",
		setup: onProvider(func(r *web.Request) error {
			return mail.Use("ses").To(mail.Address{Email: "a@example.com"}).Send(r, tracedMail{})
		}),
		run:  getting("/send"),
		span: "mail.send", kind: trace.SpanKindClient,
		attrs:  map[string]string{"mail.transport": "ses"},
		failed: true, errorType: "422", description: "SES rejected the email with HTTP 422",
	},
	{
		name:  "an SMS that Telnyx rejects",
		setup: onProvider(func(r *web.Request) error { return sms.Use("telnyx").To("+15550000001").Send(r, "hi") }),
		run:   getting("/send"),
		span:  "sms.send", kind: trace.SpanKindClient,
		attrs:  map[string]string{"sms.driver": "telnyx"},
		failed: true, errorType: "422", description: "Telnyx rejected the message with HTTP 422",
	},
	{
		name: "a failed job",
		setup: func(t *testing.T, options *laravel.Options) {
			options.Jobs = []any{tracedJob{}}
			onRoute("/job", func(r *web.Request) *web.Response {
				_ = queue.DispatchSync(r, tracedJob{Fail: true})
				return web.NoContent()
			})(t, options)
		},
		run:  getting("/job"),
		span: "reports.build", kind: trace.SpanKindConsumer,
		attrs:  map[string]string{"messaging.system": "sync", "messaging.operation.name": "process", "messaging.operation.type": "process"},
		failed: true, errorType: "_OTHER", description: "the report couldn't be built",
	},
	{
		name:  "a server span for a JSON response that can't encode",
		setup: onRoute("/json", func(r *web.Request) *web.Response { return web.JSON(map[string]float64{markerJSON: math.Inf(1)}) }),
		run:   getting("/json"),
		span:  "GET /json", kind: trace.SpanKindServer,
		failed: true, errorType: "json", description: "JSON error",
	},
	{
		name:  "a job that can't be read back",
		needs: "LARAVEL_TEST_REDIS_URL",
		setup: func(t *testing.T, options *laravel.Options) {
			options.Config.Redis.Connections = map[string]config.RedisConnection{"default": {URL: os.Getenv("LARAVEL_TEST_REDIS_URL"), DB: 9}}
			options.Config.Queue.Default = "redis"
			options.Config.Queue.Connections = map[string]config.QueueConnection{
				"redis": {Driver: "redis", Connection: "default", Queue: "policy-" + strings.ToLower(rand.Text())},
			}
			options.Jobs = []any{countJob{}}
			onRoute("/count", func(r *web.Request) *web.Response {
				_, err := queue.Dispatch(r, countJob{Counts: map[string]wordCount{"words": 3}})
				return web.Fail(err)
			})(t, options)
		},
		run: func(_ *testing.T, client *laraveltest.Client) {
			client.Get("/count")
			client.Command("queue:work redis --stop-when-empty").AssertSuccessful()
		},
		span: "reports.count", kind: trace.SpanKindConsumer,
		failed: true, errorType: "json", description: "JSON error",
	},
	{
		name:   "a command that exits with a status",
		setup:  onCommand("reports:check", func(context.Context) error { return console.Exit(3) }),
		run:    running("reports:check"),
		span:   "reports:check",
		attrs:  map[string]string{"process.exit.code": "3"},
		failed: true, errorType: "3", description: "exited with code 3",
	},
	{
		name: "a scheduled shell task that exits with a status",
		setup: func(_ *testing.T, options *laravel.Options) {
			options.Schedule = func(_ context.Context, s *schedule.Schedule) { s.Shell("exit 3").EveryMinute() }
		},
		run:    running("schedule:run"),
		span:   "exit 3",
		failed: true, errorType: "3", description: "exited with code 3",
	},
	{
		name: "a scheduled shell task that a signal ends",
		setup: func(_ *testing.T, options *laravel.Options) {
			options.Schedule = func(_ context.Context, s *schedule.Schedule) { s.Shell("kill -9 $$").EveryMinute() }
		},
		run:    running("schedule:run"),
		span:   "kill -9 $$",
		failed: true, errorType: "signal", description: "the process exited with a signal",
	},
	{
		name: "a process that times out",
		setup: onRoute("/import", func(r *web.Request) *web.Response {
			_, err := process.Run(r, "bash", "import.sh")
			return web.Fail(err)
		}),
		run: func(_ *testing.T, client *laraveltest.Client) {
			processtest.New(client).Respond("*", processtest.TimedOut(processtest.Result{Output: markerBody}))
			client.Get("/import")
		},
		span: "GET /import", kind: trace.SpanKindServer,
		failed: true, errorType: "timeout", description: "the process timed out",
	},
	{
		name: "a redacted HTTP request",
		setup: onRoute("/webhook", func(r *web.Request) *web.Response {
			if _, err := httpclient.RedactURL().Post(r, "https://discord.com/api/webhooks/1/"+markerQuery); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}),
		run: func(_ *testing.T, client *laraveltest.Client) {
			httpclienttest.New(client).Respond("discord.com/*", httpclienttest.Text("ok"))
			client.Get("/webhook")
		},
		span: "POST", kind: trace.SpanKindClient,
		attrs: map[string]string{"http.request.method": "POST", "url.full": "https://discord.com", "server.address": "discord.com", "server.port": "443", "http.response.status_code": "200"},
	},
	{
		name: "a Slack webhook post",
		setup: onRoute("/slack", func(r *web.Request) *web.Response {
			if err := notification.Send(r, slackPolicyNotice{}, slackPolicyTarget{webhook: "https://hooks.slack.com/services/T0/B0/" + markerQuery}); err != nil {
				return web.Fail(err)
			}
			return web.NoContent()
		}),
		run: func(_ *testing.T, client *laraveltest.Client) {
			httpclienttest.New(client).Respond("hooks.slack.com/*", httpclienttest.Text("ok"))
			client.Get("/slack")
		},
		span: "POST", kind: trace.SpanKindClient,
		attrs: map[string]string{"http.request.method": "POST", "url.full": "https://hooks.slack.com", "server.address": "hooks.slack.com", "server.port": "443", "http.response.status_code": "200"},
	},
	{
		name: "a job that fails without an error",
		setup: func(t *testing.T, options *laravel.Options) {
			options.Jobs = []any{abandonedJob{}}
			onRoute("/job", func(r *web.Request) *web.Response {
				_ = queue.DispatchSync(r, abandonedJob{})
				return web.NoContent()
			})(t, options)
		},
		run:  getting("/job"),
		span: "reports.abandon", kind: trace.SpanKindConsumer,
		failed: true, errorType: "_OTHER", description: "the job failed",
	},
	{
		name: "a request that's never sent",
		setup: onRoute("/invalid", func(r *web.Request) *web.Response {
			_, err := httpclient.Get(r, "ftp://files.example.com/export?token="+markerQuery)
			return web.Fail(err)
		}),
		run:  getting("/invalid"),
		span: "GET /invalid", kind: trace.SpanKindServer,
		failed: true, errorType: "invalid", description: "the HTTP request is invalid",
	},
	{
		name: "a request that no fake answers",
		setup: onRoute("/stray", func(r *web.Request) *web.Response {
			_, _ = httpclient.Get(r, "https://api.example.com/stray")
			return web.NoContent()
		}),
		run: func(_ *testing.T, client *laraveltest.Client) {
			httpclienttest.New(client).PreventStrayRequests()
			client.Get("/stray")
		},
		span: "GET", kind: trace.SpanKindClient,
		failed: true, errorType: "stray", description: "no fake answers the HTTP request",
	},
	{
		name:   "a command that fails",
		setup:  onCommand("reports:import", func(context.Context) error { return errors.New("the import failed") }),
		run:    running("reports:import"),
		span:   "reports:import",
		attrs:  map[string]string{"process.exit.code": "1"},
		failed: true, errorType: "_OTHER", description: "the import failed",
	},
	{
		name: "background work that fails",
		setup: onCommand("reports:mail", func(ctx context.Context) error {
			laravel.Background(ctx, func(context.Context) error { return errors.New("the mail server is down") })
			return nil
		}),
		run:    running("reports:mail"),
		span:   "background",
		failed: true, errorType: "_OTHER", description: "the mail server is down",
	},
}

// A countJob can't be read back from its queue: a wordCount encodes as a
// JSON string but decodes from a number, so the decode error names the
// map key that holds it.
type countJob struct{ Counts map[string]wordCount }

func (countJob) JobName() string { return "reports.count" }

func (countJob) Handle(context.Context) error { return nil }

type wordCount int

func (c wordCount) MarshalJSON() ([]byte, error) { return json.Marshal(fmt.Sprint(int(c))) }

type abandonedJob struct{}

func (abandonedJob) JobName() string { return "reports.abandon" }

func (abandonedJob) Handle(context.Context) error { return queue.Fail(nil) }

// TestLogLinesExportByTheirSource logs a line from the app, from the
// framework, and from a third-party library inside a span: the app's line is
// exported as it is, the framework's exports only allowlisted fields and its
// errors as their summaries under any key, and the library's isn't exported.
func TestLogLinesExportByTheirSource(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
	ctx, span := provider.Tracer("test").Start(context.Background(), "work")
	handler := web.LogHandler(slog.NewTextHandler(io.Discard, nil))
	// A program counter inside a function, as slog records the line's
	// caller.
	pcOf := func(fn any) uintptr { return reflect.ValueOf(fn).Pointer() + 1 }
	queryErr := &db.QueryError{SQL: "select $1::int", Err: errors.New("invalid input syntax for type integer: " + markerBound), Code: "22P02"}
	for _, line := range []struct {
		pc    uintptr
		msg   string
		attrs []slog.Attr
	}{
		{pcOf(TestLogLinesExportByTheirSource), "app line", []slog.Attr{slog.String("to", markerEmail)}},
		{pcOf(db.Open), "framework line", []slog.Attr{slog.String("to", markerEmail), slog.Any("cause", queryErr), slog.Any("error", queryErr), slog.Int("attempt", 2)}},
		{pcOf(goredis.NewClient), "library line " + markerRedis, []slog.Attr{slog.String("args", markerRedis)}},
	} {
		record := slog.NewRecord(time.Now(), slog.LevelInfo, line.msg, line.pc)
		record.AddAttrs(line.attrs...)
		if err := handler.Handle(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	span.End()

	events := map[string]map[string]string{}
	for _, event := range spanNamed(t, exporter.GetSpans(), "work").Events {
		attrs := map[string]string{}
		for _, kv := range event.Attributes {
			attrs[string(kv.Key)] = kv.Value.String()
		}
		events[event.Name] = attrs
	}
	want := map[string]map[string]string{
		"app line":       {"level": "INFO", "to": markerEmail},
		"framework line": {"level": "INFO", "cause": "database error 22P02", "error": "database error 22P02", "attempt": "2"},
	}
	if !maps.EqualFunc(events, want, maps.Equal) {
		t.Errorf("the span's events are %v, want %v", events, want)
	}
}

func retried(r *web.Request) *web.Response {
	_, _ = httpclient.Retry(2, time.Millisecond).Get(r, "https://api.example.com/flaky")
	return web.NoContent()
}

func retrying(_ *testing.T, client *laraveltest.Client) {
	attempts := 0
	httpclienttest.New(client).Respond("api.example.com/flaky", httpclienttest.AnswerFunc(func(*httpclienttest.Request) httpclienttest.Answer {
		attempts++
		if attempts == 1 {
			return httpclienttest.Status(http.StatusServiceUnavailable)
		}
		return httpclienttest.Text("ok")
	}))
	client.Get("/retry")
}

func TestSpansConformToTheExportPolicy(t *testing.T) {
	for _, row := range conformance {
		t.Run(row.name, func(t *testing.T) {
			if row.needs != "" && os.Getenv(row.needs) == "" {
				t.Skip(row.needs + " isn't set")
			}
			options := laravel.Options{Config: laraveltest.Config()}
			row.setup(t, &options)
			exporter := traced(&options)
			row.run(t, laraveltest.New(t, options))

			var named []tracetest.SpanStub
			for _, span := range exporter.GetSpans() {
				if span.Name == row.span {
					named = append(named, span)
				}
			}
			if len(named) <= row.index {
				spanNamed(t, exporter.GetSpans(), fmt.Sprintf("%s (number %d)", row.span, row.index+1))
			}
			span := named[row.index]
			if span.SpanKind != cmp.Or(row.kind, trace.SpanKindInternal) {
				t.Errorf("the span is %s, want %s", span.SpanKind, cmp.Or(row.kind, trace.SpanKindInternal))
			}
			for key, want := range row.attrs {
				if got := attr(span, key); got.String() != want {
					t.Errorf("%s is %q, want %q", key, got.String(), want)
				}
			}
			errorType := attr(span, "error.type").String()
			switch {
			case row.failed && (span.Status.Code != codes.Error || span.Status.Description != row.description || errorType != row.errorType):
				t.Errorf("the span failed with %v %q and error.type %q, want error.type %q and %q", span.Status.Code, span.Status.Description, errorType, row.errorType, row.description)
			case !row.failed && (span.Status.Code == codes.Error || errorType != ""):
				t.Errorf("the span failed with %q and error.type %q, want it to succeed", span.Status.Description, errorType)
			}
		})
	}
}

// TestOnlyTelemetryEndMarksSpansAsFailed keeps every failure on the path that
// chooses what it exports: no framework code but telemetry.End sets a span's
// status or error.type.
func TestOnlyTelemetryEndMarksSpansAsFailed(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" || entry.Name() == "node_modules"):
			return filepath.SkipDir
		case entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || path == filepath.Join("internal", "telemetry", "failure.go"):
			return nil
		}
		source, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, forbidden := range []string{".SetStatus(", `"error.type"`} {
			if strings.Contains(string(source), forbidden) {
				t.Errorf("%s calls %s: end a failed span with telemetry.End, which chooses its error.type and description", path, forbidden)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
