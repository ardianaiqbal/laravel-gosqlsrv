package laravel_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/auth"
	"go.laravel.com/broadcast"
	"go.laravel.com/broadcasttest"
	"go.laravel.com/config"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/event"
	"go.laravel.com/eventtest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// reverbConfig is a test configuration that broadcasts through Reverb, with
// a secret the tests sign with.
func reverbConfig() *config.Config {
	cfg := laraveltest.Config()
	cfg.Broadcasting.Connection = "reverb"
	reverb := cfg.Broadcasting.Connections["reverb"]
	reverb.AppID, reverb.Key, reverb.Secret = "app", "key", "secret"
	cfg.Broadcasting.Connections["reverb"] = reverb

	return cfg
}

type channelUser struct {
	ID            int64
	Name          string
	Email         string
	Password      string
	RememberToken string
}

func channelsApp(t *testing.T, cfg *config.Config, channels func(channel *routing.Channels)) *laraveltest.Client {
	t.Helper()

	return laraveltest.New(t, laravel.Options{
		Config: cfg,
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[channelUser]{})
		},
		Routes: laravel.Routes{Channels: channels},
	})
}

func signed(message string) string {
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(message))

	return "key:" + hex.EncodeToString(mac.Sum(nil))
}

func subscribe(client *laraveltest.Client, channel string) *webtest.Response {
	return client.Post("/broadcasting/auth", url.Values{"socket_id": {"123.456"}, "channel_name": {channel}})
}

func TestAPrivateChannelsCallbackDecidesWhoSubscribes(t *testing.T) {
	var orders []string
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, user *channelUser) (bool, error) {
			orders = append(orders, r.PathValue("order"))

			return user.ID == 1 && r.PathValue("order") == "42", nil
		})
	})

	// Guests are refused automatically without invoking the callback.
	subscribe(client, "private-orders.42").AssertForbidden().AssertHeader("Cache-Control", "no-store, private")

	user := channelUser{ID: 1, Name: "Taylor"}
	authed := client.ActingAs(&user)
	subscribe(authed, "private-orders.42").AssertOK().
		AssertHeader("Cache-Control", "no-store, private").
		AssertJSON(map[string]string{"auth": signed("123.456:private-orders.42")})
	subscribe(authed, "private-orders.7").AssertForbidden().AssertHeader("Cache-Control", "no-store, private")

	if want := []string{"42", "7"}; !slices.Equal(orders, want) {
		t.Errorf("the callback saw the orders %v, want %v", orders, want)
	}
}

func TestAPresenceChannelsGrantCarriesItsMember(t *testing.T) {
	called := false
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Presence("teams.{team}", func(r *web.Request, user *channelUser) (*broadcast.Member, error) {
			called = true
			if r.PathValue("team") != "7" {
				return nil, nil
			}

			return &broadcast.Member{ID: "1", Info: map[string]string{"name": user.Name}}, nil
		})
	})

	// Guests are refused automatically without invoking the callback.
	subscribe(client, "presence-teams.7").AssertForbidden()
	if called {
		t.Fatal("the presence callback ran for a guest")
	}

	user := channelUser{ID: 1, Name: "Taylor"}
	authed := client.ActingAs(&user)
	data := `{"user_id":"1","user_info":{"name":"Taylor"}}`
	authed.PostJSON("/broadcasting/auth", map[string]string{"socket_id": "123.456", "channel_name": "presence-teams.7"}).
		AssertOK().
		AssertJSON(map[string]string{"auth": signed("123.456:presence-teams.7:" + data), "channel_data": data})
	subscribe(authed, "presence-teams.8").AssertForbidden()
}

func TestSubscriptionsThatNoCallbackAuthorizesAreRefused(t *testing.T) {
	called := false
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) {
			called = true

			return true, nil
		})
		channel.Private("users.{user}", func(r *web.Request, _ *channelUser) (bool, error) {
			_, err := r.PathInt("user")

			return true, err
		})
		channel.Private("missing.{id}", func(r *web.Request, _ *channelUser) (bool, error) {
			return true, &db.NotFoundError{Table: "orders"}
		})
	})

	user := channelUser{ID: 1, Name: "Taylor"}
	authed := client.ActingAs(&user)
	for _, channel := range []string{
		"orders.42",                  // public channels need no authorization
		"presence-orders.42",         // registered as private, not presence
		"private-orders.42.items",    // more segments than the pattern
		"private-orders.",            // an empty parameter
		"private-encrypted-orders.4", // encrypted channels aren't supported
		"private-invoices.42",        // no pattern
		"private-users.taylor",       // a parameter that doesn't parse
		"private-missing.1",          // a parameter with no row
	} {
		subscribe(authed, channel).AssertForbidden()
	}
	if called {
		t.Error("the orders callback ran")
	}
}

func TestMalformedAuthorizationRequestsAreBadRequests(t *testing.T) {
	called := false
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) {
			called = true

			return true, nil
		})
	})

	user := channelUser{ID: 1}
	authed := client.ActingAs(&user)
	authed.Post("/broadcasting/auth", url.Values{"channel_name": {"private-orders.42"}}).AssertStatus(http.StatusBadRequest)
	authed.Post("/broadcasting/auth", url.Values{"socket_id": {"123.456"}}).AssertStatus(http.StatusBadRequest)
	authed.Post("/broadcasting/auth", url.Values{"socket_id": {"123"}, "channel_name": {"private-orders.42"}}).AssertStatus(http.StatusBadRequest)
	subscribe(authed, "private-orders 42").AssertStatus(http.StatusBadRequest)

	if called {
		t.Error("the callback ran for a malformed request")
	}
}

func TestACallbacksErrorFailsTheSubscription(t *testing.T) {
	failure := errors.New("the users table is gone")
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) {
			return false, failure
		})
	})

	user := channelUser{ID: 1}
	subscribe(client.ActingAs(&user), "private-orders.42").AssertStatus(http.StatusInternalServerError).AssertReported(failure)
}

func TestUnauthenticatedChannelCallbacksReturnForbiddenEvenWithALoginRoute(t *testing.T) {
	called := false
	client := laraveltest.New(t, laravel.Options{
		Config: reverbConfig(),
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[channelUser]{})
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/login", func(*web.Request) *web.Response { return web.Text("login") }).Name("login")
			},
			Channels: func(channel *routing.Channels) {
				channel.Private("orders.{order}", func(_ *web.Request, _ *channelUser) (bool, error) {
					called = true

					return true, nil
				})
			},
		},
	})

	// Form-encoded guest request (as Echo sends) gets 403, not a 302 redirect to /login.
	subscribe(client, "private-orders.42").AssertForbidden()
	client.PostJSON("/broadcasting/auth", map[string]string{"socket_id": "123.456", "channel_name": "private-orders.42"}).
		AssertForbidden()
	if called {
		t.Error("the callback ran for an unauthenticated visitor")
	}
}

func TestRefusedSubscriptionsLogWhy(t *testing.T) {
	refusals := func(t *testing.T, cfg *config.Config) (*laraveltest.Client, *bytes.Buffer) {
		var logs bytes.Buffer
		client := laraveltest.New(t, laravel.Options{
			Config: cfg,
			Logger: slog.New(slog.NewTextHandler(&logs, nil)),
			Middleware: func(m *laravel.Middleware, _ *config.Config) {
				m.Web.Append(auth.Session[channelUser]{})
			},
			Routes: laravel.Routes{Channels: func(channel *routing.Channels) {
				channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) {
					return r.PathValue("order") == "42", nil
				})
			}},
		})

		return client, &logs
	}
	logged := func(t *testing.T, logs *bytes.Buffer, channel, want string) {
		t.Helper()
		for line := range strings.Lines(logs.String()) {
			if strings.Contains(line, "broadcast subscription refused") && strings.Contains(line, "channel="+channel+" ") {
				if !strings.Contains(line, want) {
					t.Errorf("the refusal of %s logs\n%s\nwant it to contain %s", channel, line, want)
				}
				return
			}
		}
		t.Errorf("nothing logged why %s was refused:\n%s", channel, logs)
	}

	client, logs := refusals(t, reverbConfig())
	user := channelUser{ID: 1}
	authed := client.ActingAs(&user)
	subscribe(client, "private-orders.42").AssertForbidden()
	subscribe(authed, "private-orders.7").AssertForbidden()
	subscribe(authed, "private-invoices.42").AssertForbidden()
	subscribe(authed, "presence-orders.42").AssertForbidden()

	logged(t, logs, "private-orders.42", `level=INFO msg="broadcast subscription refused" channel=private-orders.42 reason="the visitor isn't signed in"`)
	logged(t, logs, "private-orders.7", `level=INFO msg="broadcast subscription refused" channel=private-orders.7 reason="the channel's callback refused the user"`)
	logged(t, logs, "private-invoices.42", `level=WARN msg="broadcast subscription refused" channel=private-invoices.42 reason="no private channel in Routes.Channels matches it"`)
	logged(t, logs, "presence-orders.42", `reason="no presence channel in Routes.Channels matches it"`)

	cfg := reverbConfig()
	cfg.Broadcasting.Connection = "log"
	client, logs = refusals(t, cfg)
	subscribe(client.ActingAs(&user), "private-orders.42").AssertForbidden()

	logged(t, logs, "private-orders.42", `level=WARN msg="broadcast subscription refused" channel=private-orders.42 reason="broadcast: the connection \"log\" can't authorize subscriptions: only a Reverb connection can"`)
}

func TestChannelsSignWithTheConnectionTheyAreVia(t *testing.T) {
	cfg := reverbConfig()
	cfg.Broadcasting.Connection = "log"
	client := channelsApp(t, cfg, func(channel *routing.Channels) {
		channel.Via("reverb")
		channel.Private("orders.{order}", func(_ *web.Request, _ *channelUser) (bool, error) { return true, nil })
	})

	user := channelUser{ID: 1}
	subscribe(client.ActingAs(&user), "private-orders.42").AssertOK().AssertJSON(map[string]string{"auth": signed("123.456:private-orders.42")})
}

func TestAuthorizationRunsTheWebMiddleware(t *testing.T) {
	client := channelsApp(t, reverbConfig(), func(channel *routing.Channels) {
		channel.Private("orders.{order}", func(r *web.Request, _ *channelUser) (bool, error) { return r.HasSession(), nil })
	})

	user := channelUser{ID: 1}
	authed := client.ActingAs(&user)
	subscribe(authed, "private-orders.42").AssertOK()
	subscribe(authed.WithHeader("Sec-Fetch-Site", "cross-site"), "private-orders.42").AssertForbidden()
}

func TestARegisteredChannelPatternMustBeValid(t *testing.T) {
	for _, pattern := range []string{"orders.{order", "orders.{}", "orders.{a}.{a}", "orders 42"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("the pattern %q was registered", pattern)
				}
			}()
			(&routing.Channels{}).Private(pattern, func(*web.Request, *channelUser) (bool, error) { return true, nil })
		}()
	}
}

type OrderShipped struct {
	OrderID int64  `json:"order_id"`
	Note    string `json:"-"`
}

func (e OrderShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private("orders.42")}
}

func TestAFakeRecordsTheBroadcastsOfARequest(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Routes: laravel.Routes{API: func(route *routing.Router, cfg *config.Config) {
			route.Post("/ship", func(r *web.Request) *web.Response {
				ctx := broadcast.ToOthers(r)
				if err := broadcast.From(r).Event(ctx, OrderShipped{OrderID: 42, Note: "fragile"}); err != nil {
					return web.Fail(err)
				}
				if err := broadcast.Send(ctx, broadcast.Private("exports.1"), "export.progress", map[string]int{"percent": 75}); err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
		}},
	})
	broadcasts := broadcasttest.New(client)

	client.WithHeader("X-Socket-ID", "111.222").PostJSON("/api/ship", nil).AssertNoContent()

	broadcasts.AssertBroadcastedTimes[OrderShipped](1)
	broadcasts.AssertBroadcasted(func(_ OrderShipped, m broadcasttest.Broadcast) bool {
		return m.Socket == "111.222" && m.Connection == "discard" && string(m.Data) == `{"order_id":42}`
	})
	progress := broadcasts.Named("export.progress")
	if len(progress) != 1 || progress[0].Event != nil || progress[0].Payload()["percent"] != 75.0 || progress[0].Channels[0] != broadcast.Private("exports.1") {
		t.Errorf("the export's progress was recorded as %+v", progress)
	}

	client.WithHeader("X-Socket-ID", "not-a-socket").PostJSON("/api/ship", nil).AssertStatus(http.StatusBadRequest)
}

func TestTheDefaultBroadcastConnectionMustWork(t *testing.T) {
	for name, change := range map[string]func(cfg *config.Config){
		"an unknown connection":   func(cfg *config.Config) { cfg.Broadcasting.Connection = "pusher" },
		"Reverb without a secret": func(cfg *config.Config) { cfg.Broadcasting.Connection = "reverb" },
		"a driver that isn't one": func(cfg *config.Config) {
			cfg.Broadcasting.Connections["ably"] = config.BroadcastConnection{Driver: "ably"}
		},
		"an unknown queue connection": func(cfg *config.Config) { cfg.Broadcasting.QueueConnection = "nowhere" },
	} {
		cfg := laraveltest.Config()
		change(cfg)
		if _, err := laravel.New(laravel.Options{Config: cfg}); err == nil || !strings.Contains(err.Error(), "broadcast") {
			t.Errorf("an application with %s starts, or fails with %v", name, err)
		}
	}
}

func TestBroadcastingRefusesAnUnknownScheme(t *testing.T) {
	env := config.NewEnv(map[string]string{"REVERB_SCHEME": "ws"})
	config.FromEnv(env)
	if env.Err() == nil {
		t.Error("REVERB_SCHEME=ws is valid")
	}
}

// failing is a broadcast connection whose server is down.
type failing struct{}

var errReverbDown = errors.New("reverb is down")

func (failing) Publish(context.Context, broadcast.Message) error { return errReverbDown }

func TestADispatchedEventBroadcastsBeforeItsListenersRun(t *testing.T) {
	var seen []int
	var broadcasts *broadcasttest.Fake
	client := laraveltest.New(t, laravel.Options{
		Listeners: []laravel.Listener{
			laravel.Listen(func(_ context.Context, e OrderShipped) error {
				seen = append(seen, len(broadcasts.Broadcasts()))
				return nil
			}),
		},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/ship", func(r *web.Request) *web.Response {
				if err := event.Dispatch(broadcast.ToOthers(r), OrderShipped{OrderID: 42}); err != nil {
					return web.Fail(err)
				}
				return web.NoContent()
			})
		}},
	})
	broadcasts = broadcasttest.New(client)

	client.WithHeader("X-Socket-ID", "111.222").PostJSON("/api/ship", nil).AssertNoContent()

	broadcasts.AssertBroadcasted(func(_ OrderShipped, m broadcasttest.Broadcast) bool { return m.Socket == "111.222" })
	if len(seen) != 1 || seen[0] != 1 {
		t.Errorf("the listener saw %v broadcasts, want it to run once, after the broadcast", seen)
	}
}

func TestAFailedBroadcastDoesntStopTheListeners(t *testing.T) {
	errWarehouse := errors.New("the warehouse is closed")
	ran := 0
	options := laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Listeners: []laravel.Listener{
			laravel.Listen(func(_ context.Context, e OrderShipped) error {
				ran++
				if e.Note == "fail" {
					return errWarehouse
				}
				return nil
			}),
		},
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/ship", func(r *web.Request) *web.Response {
				err := event.Dispatch(r, OrderShipped{OrderID: 42, Note: "fail"})
				txErr := db.Transaction(r, func(ctx context.Context) error {
					return event.Dispatch(ctx, OrderShipped{OrderID: 42})
				})

				return web.JSON(map[string]bool{
					"broadcast":        errors.Is(err, errReverbDown),
					"listener":         errors.Is(err, errWarehouse),
					"after the commit": txErr == nil,
				})
			})
		}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options)
	broadcast.From(client.Context()).Fake(failing{})

	client.PostJSON("/api/ship", nil).AssertOK().AssertJSON(map[string]bool{"broadcast": true, "listener": true, "after the commit": true}).
		AssertReported(errReverbDown)
	if ran != 2 {
		t.Errorf("the listener ran %d times, want once for each dispatch, despite the failed broadcasts", ran)
	}
}

func TestAnEventDispatchedInATransactionBroadcastsAtTheCommit(t *testing.T) {
	var broadcasts *broadcasttest.Fake
	var during []int
	options := laravel.Options{
		Drivers: []db.Driver{sqlite.Driver},
		Config:  laraveltest.Config(),
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/ship", func(r *web.Request) *web.Response {
				var body struct {
					ID       int64 `json:"id"`
					RollBack bool  `json:"roll_back"`
				}
				if err := r.BindInto(&body); err != nil {
					return web.Fail(err)
				}
				before := len(broadcasts.Broadcasts())
				err := db.Transaction(r, func(ctx context.Context) error {
					if err := event.Dispatch(ctx, OrderShipped{OrderID: body.ID}); err != nil {
						return err
					}
					during = append(during, len(broadcasts.Broadcasts())-before)
					if body.RollBack {
						return errors.New("the warehouse is closed")
					}
					return nil
				})
				if err != nil {
					return web.Abort(http.StatusConflict)
				}
				return web.NoContent()
			})
		}},
	}
	options.Config.Database.URL = "sqlite::memory:"
	client := laraveltest.New(t, options)
	broadcasts = broadcasttest.New(client)

	client.PostJSON("/api/ship", map[string]any{"id": 42}).AssertNoContent()
	client.PostJSON("/api/ship", map[string]any{"id": 7, "roll_back": true}).AssertStatus(http.StatusConflict)

	broadcasts.AssertBroadcastedTimes[OrderShipped](1)
	broadcasts.AssertBroadcasted(func(_ OrderShipped, m broadcasttest.Broadcast) bool {
		return m.Queued && string(m.Data) == `{"order_id":42}`
	})
	if len(during) != 2 || during[0] != 0 || during[1] != 0 {
		t.Errorf("inside the transactions, %v broadcasts had been published, want none", during)
	}
}

func TestAFakedEventDoesntBroadcast(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{})
	broadcasts := broadcasttest.New(client)
	events := eventtest.New(client)

	if err := event.Dispatch(client.Context(), OrderShipped{OrderID: 42}); err != nil {
		t.Fatal(err)
	}

	events.AssertDispatched[OrderShipped]()
	broadcasts.AssertNothingBroadcasted()
}

func TestBroadcastFunctionsReachTheApplicationOfTheirContext(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Commands: []laravel.Command{dispatchCommand(func(ctx context.Context) error {
			return broadcast.SendNow(ctx, broadcast.Private("exports.1"), "export.done", map[string]int{"percent": 100})
		})},
	})
	broadcasts := broadcasttest.New(client)
	ctx := client.Context()

	client.Command("dispatch:check").AssertSuccessful()
	if err := broadcast.OnQueue("exports").Send(ctx, broadcast.Private("exports.1"), "export.progress", map[string]int{"percent": 75}); err != nil {
		t.Fatal(err)
	}
	if err := broadcast.From(ctx).Event(ctx, OrderShipped{OrderID: 42}); err != nil {
		t.Fatal(err)
	}

	if done := broadcasts.Named("export.done"); len(done) != 1 || done[0].Queued {
		t.Errorf("the command's broadcast was recorded as %+v, want it published at once", done)
	}
	if progress := broadcasts.Named("export.progress"); len(progress) != 1 || !progress[0].Queued || progress[0].Queue != "exports" {
		t.Errorf("the test's broadcast was recorded as %+v, want it queued on exports", progress)
	}
	broadcasts.AssertBroadcastedTimes[OrderShipped](1)
}

type OrderShippedNow struct {
	OrderID int64 `json:"order_id"`
}

func (OrderShippedNow) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private("orders.42")}
}

func (OrderShippedNow) BroadcastNow() bool { return true }

type InvoicePaid struct{}

func (InvoicePaid) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Public("invoices")}
}

func (InvoicePaid) BroadcastQueue() (string, string) { return "", "invoices" }

func TestABroadcastQueuesUnlessItPublishesNow(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Broadcasting.QueueConnection, cfg.Broadcasting.Queue = "sync", "broadcasts"
	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Routes: laravel.Routes{API: func(route *routing.Router, _ *config.Config) {
			route.Post("/ship", func(r *web.Request) *web.Response {
				progress := map[string]int{"percent": 75}
				err := errors.Join(
					event.Dispatch(r, OrderShipped{OrderID: 42}),
					event.Dispatch(r, OrderShippedNow{OrderID: 42}),
					event.Dispatch(r, InvoicePaid{}),
					broadcast.OnQueue("exports").Send(r, broadcast.Private("exports.1"), "export.progress", progress),
					broadcast.SendNow(r, broadcast.Private("exports.1"), "export.done", progress),
				)
				if err != nil {
					return web.Fail(err)
				}

				return web.NoContent()
			})
		}},
	})
	broadcasts := broadcasttest.New(client)

	client.PostJSON("/api/ship", nil).AssertNoContent()

	queuedOn := func(queue string) func(b broadcasttest.Broadcast) bool {
		return func(b broadcasttest.Broadcast) bool {
			return b.Queued && b.QueueConnection == "sync" && b.Queue == queue
		}
	}
	broadcasts.AssertBroadcasted(func(_ OrderShipped, b broadcasttest.Broadcast) bool { return queuedOn("broadcasts")(b) })
	broadcasts.AssertBroadcasted(func(_ InvoicePaid, b broadcasttest.Broadcast) bool { return queuedOn("invoices")(b) })
	broadcasts.AssertBroadcasted(func(_ OrderShippedNow, b broadcasttest.Broadcast) bool { return !b.Queued })
	if progress := broadcasts.Named("export.progress"); len(progress) != 1 || !queuedOn("exports")(progress[0]) {
		t.Errorf("the export's progress was recorded as %+v, want it queued on exports", progress)
	}
	if done := broadcasts.Named("export.done"); len(done) != 1 || done[0].Queued {
		t.Errorf("the export's end was recorded as %+v, want it published at once", done)
	}
}

// flaky is a broadcast connection whose server fails its first publishes.
type flaky struct {
	mu        sync.Mutex
	failures  int
	published []broadcast.Message
}

func (f *flaky) Publish(_ context.Context, message broadcast.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failures > 0 {
		f.failures--
		return errReverbDown
	}
	f.published = append(f.published, message)

	return nil
}

func (f *flaky) messages() []broadcast.Message {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.published)
}

func TestAWorkerPublishesAQueuedBroadcastAndRetriesIt(t *testing.T) {
	eachQueueDatabase(t, func(t *testing.T, client *laraveltest.Client, conn *db.DB) {
		reverb := &flaky{failures: 1}
		broadcast.From(client.Context()).Fake(reverb)

		ctx := broadcast.ExceptSocket(client.Context(), "111.222")
		if err := event.Dispatch(ctx, OrderShipped{OrderID: 42, Note: "fragile"}); err != nil {
			t.Fatal(err)
		}
		client.AssertDatabaseCount("apptest_jobs", 1)
		if got := reverb.messages(); len(got) > 0 {
			t.Fatalf("the broadcast published before a worker ran: %+v", got)
		}

		client.Command("queue:work --stop-when-empty").AssertSuccessful().AssertErrorOutputContains("reverb is down")
		client.AssertDatabaseCount("apptest_jobs", 1)
		if _, err := db.Table("apptest_jobs").On(conn).Update(t.Context(), db.Values{"available_at": time.Now()}); err != nil {
			t.Fatal(err)
		}
		client.Command("queue:work --stop-when-empty").AssertSuccessful()

		client.AssertDatabaseCount("apptest_jobs", 0)
		got := reverb.messages()
		if len(got) != 1 {
			t.Fatalf("the worker published %d messages, want one after the retry", len(got))
		}
		m := got[0]
		if m.Name != "OrderShipped" || len(m.Channels) != 1 || m.Channels[0] != broadcast.Private("orders.42") ||
			string(m.Data) != `{"order_id":42}` || m.Socket != "111.222" || m.Connection != "discard" {
			t.Errorf("the worker published %+v, want the message the dispatch prepared", m)
		}
	})
}

type billingChannels struct{}

func (billingChannels) Register(app *laravel.Registrar) error {
	app.Channels(func(channel *routing.Channels) {
		channel.PrivateRequest("billing.invoices.{invoice}", func(r *web.Request) (bool, error) {
			return r.PathValue("invoice") == "9", nil
		})
	})

	return nil
}

func TestAPackagesChannelsAuthorizeAlongsideTheApplications(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Config:   reverbConfig(),
		Packages: []laravel.Package{billingChannels{}},
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(auth.Session[channelUser]{})
		},
		Routes: laravel.Routes{Channels: func(channel *routing.Channels) {
			channel.Private("orders.{order}", func(*web.Request, *channelUser) (bool, error) { return true, nil })
		}},
	})

	user := channelUser{ID: 1}
	authed := client.ActingAs(&user)
	subscribe(authed, "private-billing.invoices.9").AssertOK()
	subscribe(authed, "private-billing.invoices.10").AssertForbidden()
	subscribe(authed, "private-orders.42").AssertOK()

	alone := laraveltest.New(t, laravel.Options{Config: reverbConfig(), Packages: []laravel.Package{billingChannels{}}})
	subscribe(alone, "private-billing.invoices.9").AssertOK()
}

func TestAQueuedBroadcastFailsForGoodOnlyWhenReverbRefusesItForGood(t *testing.T) {
	eachDatabase(t, func(t *testing.T, cfg *config.Config, conn *db.DB) {
		for _, refusal := range []struct {
			status    int
			permanent bool
		}{
			{http.StatusUnauthorized, true},
			{http.StatusTooManyRequests, false},
			{http.StatusServiceUnavailable, false},
		} {
			useQueueTables(t, cfg, conn)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(refusal.status)
			}))
			t.Cleanup(server.Close)
			client := laraveltest.New(t, queueOptions(cfg))
			broadcast.From(client.Context()).Fake(&broadcast.Reverb{AppID: "app", Key: "key", Secret: "secret", URL: server.URL})

			if err := event.Dispatch(client.Context(), OrderShipped{OrderID: 42}); err != nil {
				t.Fatal(err)
			}
			client.Command("queue:work --stop-when-empty").AssertSuccessful()

			failed, waiting := 0, 1
			if refusal.permanent {
				failed, waiting = 1, 0
			}
			client.AssertDatabaseCount("apptest_failed_jobs", failed)
			client.AssertDatabaseCount("apptest_jobs", waiting)
		}
	})
}
