package laravel_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/urls"
	"go.laravel.com/web"
)

func text(body string) web.Handler {
	return func(*web.Request) *web.Response {
		return web.Text(body)
	}
}

func remember(r *web.Request) *web.Response {
	var body struct {
		Name string `json:"name"`
	}
	if err := r.BindInto(&body); err != nil {
		return web.Fail(err)
	}
	r.Session().Put("name", body.Name)

	return web.NoContent()
}

func recall(r *web.Request) *web.Response {
	if !r.HasSession() {
		return web.Text("no session")
	}

	name, _ := r.Session().Get("name").(string)

	return web.Text("name: " + name)
}

func forbid(*web.Request) *web.Response {
	return web.Abort(http.StatusForbidden)
}

func routes() laravel.Routes {
	return laravel.Routes{
		Web: func(route *routing.Router, _ *config.Config) {
			route.Post("/name", remember)
			route.Get("/name", recall)
			route.Get("/secret", forbid)
		},
		API: func(route *routing.Router, _ *config.Config) {
			route.Post("/name", text("stored"))
			route.Get("/name", recall)
			route.Get("/secret", forbid)
		},
		Health: "/up",
	}
}

func TestWebRoutesKeepASessionAndAPIRoutesDoNot(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: routes()})

	client.Post("/name", url.Values{"name": {"  Taylor  "}}).AssertNoContent()

	client.Get("/name").AssertOK().AssertSee("name: Taylor")
	client.Get("/api/name").AssertOK().AssertSee("no session").AssertHeaderMissing("Set-Cookie")
}

func TestWebRoutesRejectCrossSiteWritesAndAPIRoutesDoNot(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: routes()}).WithHeader("Sec-Fetch-Site", "cross-site")

	client.Post("/name", url.Values{"name": {"Taylor"}}).AssertForbidden()
	client.Post("/api/name", nil).AssertOK().AssertSee("stored")
}

func TestAPIRoutesAnswerErrorsAsJSON(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: routes()})

	client.Get("/api/secret").AssertForbidden().AssertJSON(map[string]any{"message": "Forbidden"})
	client.Delete("/api/name").AssertStatus(http.StatusMethodNotAllowed).AssertJSON(map[string]any{"message": "Method Not Allowed"})
	client.Get("/secret").AssertForbidden().AssertHeader("Content-Type", "text/html; charset=utf-8")
}

func TestUnmatchedAPIPathsAnswerWithJSON(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{Routes: routes()})

	client.Get("/api/missing").AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})
	client.Get("/missing").AssertNotFound().AssertHeader("Content-Type", "text/html; charset=utf-8")
	client.Get("/apiary").AssertNotFound().AssertHeader("Content-Type", "text/html; charset=utf-8")
}

func TestOnlyGetAndHeadRequestsReachFallbacks(t *testing.T) {
	r := routes()
	register := r.Web
	r.Web = func(route *routing.Router, cfg *config.Config) {
		register(route, cfg)
		route.Fallback(text("web fallback"))
	}
	client := laraveltest.New(t, laravel.Options{Routes: r}).WithHeader("Sec-Fetch-Site", "cross-site")

	client.Get("/missing").AssertOK().AssertSee("web fallback")
	client.Head("/missing").AssertOK()
	client.Post("/missing", url.Values{}).AssertNotFound().AssertHeader("Content-Type", "text/html; charset=utf-8").AssertHeaderMissing("Set-Cookie")
	client.Post("/api/missing", nil).AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})
	client.Delete("/api").AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})
}

func TestAPIRoutesMayHaveAPrefixOfTheirOwn(t *testing.T) {
	r := routes()
	r.APIPrefix = "api/v1/"
	client := laraveltest.New(t, laravel.Options{Routes: r})

	client.Post("/api/v1/name", nil).AssertOK().AssertSee("stored")
	client.Get("/api/v1/missing").AssertNotFound().AssertJSON(map[string]any{"message": "Not Found"})
	client.Get("/api/name").AssertNotFound().AssertHeader("Content-Type", "text/html; charset=utf-8")
}

func TestAPIFallbackOfTheAppComesFirst(t *testing.T) {
	r := routes()
	register := r.API
	r.API = func(route *routing.Router, cfg *config.Config) {
		register(route, cfg)
		route.Fallback(text("api fallback"))
	}

	laraveltest.New(t, laravel.Options{Routes: r}).Get("/api/missing").AssertOK().AssertSee("api fallback")
}

func TestRoutesMayDependOnTheConfiguration(t *testing.T) {
	debugOnly := laravel.Routes{
		Web: func(route *routing.Router, cfg *config.Config) {
			if cfg.App.Debug {
				route.Get("/debug", text("web debug"))
			}
		},
		API: func(route *routing.Router, cfg *config.Config) {
			if cfg.App.Debug {
				route.Get("/debug", text("api debug"))
			}
		},
	}

	debugging := laraveltest.New(t, laravel.Options{Routes: debugOnly})
	debugging.Get("/debug").AssertOK().AssertSee("web debug")
	debugging.Get("/api/debug").AssertOK().AssertSee("api debug")

	cfg := laraveltest.Config()
	cfg.App.Debug = false
	production := laraveltest.New(t, laravel.Options{Config: cfg, Routes: debugOnly})
	production.Get("/debug").AssertNotFound()
	production.Get("/api/debug").AssertNotFound()
}

func TestTheAppsEncrypterUsesTheApplicationKeys(t *testing.T) {
	cfg := config.Default()
	previous := crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.Key = crypt.GenerateKey(cfg.App.Cipher)
	cfg.App.PreviousKeys = []string{previous}

	app, err := laravel.New(laravel.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	old, err := crypt.New(previous, cfg.App.Cipher)
	if err != nil {
		t.Fatal(err)
	}
	payload := old.EncryptString("secret")
	if value, err := crypt.DecryptString(app.Context(t.Context()), payload); err != nil || value != "secret" {
		t.Errorf("a value encrypted with a previous key decrypts to %q, %v", value, err)
	}

	cfg.App.Key = ""
	cfg.App.PreviousKeys = nil
	keyless, err := laravel.New(laravel.Options{Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := crypt.EncryptString(keyless.Context(t.Context()), "secret"); !errors.Is(err, crypt.ErrMissingKey) {
		t.Errorf("EncryptString without APP_KEY returned %v, want crypt.ErrMissingKey", err)
	}
}

// userLink prints the URL to user 7.
type userLink struct{}

func (userLink) Name() string        { return "users:link" }
func (userLink) Description() string { return "Print the URL to user 7" }

func (userLink) Run(ctx context.Context, c *console.Console) error {
	link, err := urls.Route(ctx, "users.show", "user", 7)
	c.Line(link)

	return err
}

func TestURLsStartAtTheRequestsHostOrElseTheApplicationURL(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.App.URL = "https://acme.test"
	client := laraveltest.New(t, laravel.Options{
		Config:   cfg,
		Commands: []laravel.Command{userLink{}},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/users/{user}", text("user")).Name("users.show")
			route.Get("/link", func(r *web.Request) *web.Response {
				link, err := urls.Route(r, "users.show", "user", 7)
				if err != nil {
					return web.Fail(err)
				}

				return web.Text(link)
			})
		}},
	})
	ctx := client.Context()

	client.Get("http://example.com:8080/link").AssertOK().AssertSee("http://example.com:8080/users/7")
	client.Command("users:link").AssertSuccessful().AssertOutputContains("https://acme.test/users/7")
	if link, err := urls.Route(ctx, "users.show", "user", 7); err != nil || link != "https://acme.test/users/7" {
		t.Errorf("Route in a test returned %q and %v, want https://acme.test/users/7", link, err)
	}

	signed, err := urls.SignedRoute(ctx, "users.show", "user", 7)
	if err != nil {
		t.Fatal(err)
	}
	request, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	if err := urls.Verify(ctx, request); err != nil {
		t.Errorf("the signed URL %s doesn't verify: %v", signed, err)
	}
	if !urls.Has(ctx, "users.show") || urls.Has(ctx, "users.edit") {
		t.Error("Has doesn't report the routes the application has")
	}
}

func TestTheHealthRouteSkipsMiddleware(t *testing.T) {
	refuse := web.MiddlewareFunc(func(*web.Request, web.Next) *web.Response {
		return web.Abort(http.StatusServiceUnavailable)
	})

	client := laraveltest.New(t, laravel.Options{
		Routes: routes(),
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Global.Prepend(refuse)
		},
	})

	client.Get("/name").AssertStatus(http.StatusServiceUnavailable)
	client.Get("/up").AssertOK()

	unslashed := routes()
	unslashed.Health = "up/"
	laraveltest.New(t, laravel.Options{Routes: unslashed}).Get("/up").AssertOK()
}

func TestMiddlewareOptionChangesTheDefaults(t *testing.T) {
	tag := func(name string) web.Middleware {
		return web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
			res := next(r)
			res.Header.Add("X-Ran", name)

			return res
		})
	}

	client := laraveltest.New(t, laravel.Options{
		Routes: routes(),
		Middleware: func(m *laravel.Middleware, cfg *config.Config) {
			m.Global.Append(tag("global"))
			m.Web.Append(tag("web"))
			m.API.Append(tag("api"))
			m.Remove(middleware.ValidateCSRFToken{})
			m.Replace(middleware.TrimStrings{Except: []string{"name"}})
		},
	}).WithHeader("Sec-Fetch-Site", "cross-site")

	client.Post("/name", url.Values{"name": {" Taylor "}}).AssertNoContent()

	res := client.Get("/name").AssertOK().AssertSee("name:  Taylor ")
	if got, want := strings.Join(res.Header.Values("X-Ran"), ","), "web,global"; got != want {
		t.Errorf("web route ran %q, want %q", got, want)
	}

	res = client.Get("/api/name").AssertOK()
	if got, want := strings.Join(res.Header.Values("X-Ran"), ","), "api,global"; got != want {
		t.Errorf("API route ran %q, want %q", got, want)
	}
}

func TestProxiesAreTrustedOnlyWhenListed(t *testing.T) {
	scheme := laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
		route.Get("/scheme", func(r *web.Request) *web.Response {
			return web.Text(r.Root())
		})
	}}

	untrusted := laraveltest.New(t, laravel.Options{Routes: scheme}).WithHeader("X-Forwarded-Proto", "https")
	untrusted.Get("/scheme").AssertSee("http://")

	trusted := laraveltest.New(t, laravel.Options{
		Routes: scheme,
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Proxies = []string{"*"}
		},
	}).WithHeader("X-Forwarded-Proto", "https")
	trusted.Get("/scheme").AssertSee("https://")

	cloud := laraveltest.Config()
	cloud.App.Cloud = true
	onCloud := laraveltest.New(t, laravel.Options{Routes: scheme, Config: cloud}).WithHeader("X-Forwarded-Proto", "https")
	onCloud.Get("/scheme").AssertSee("https://")
}

func TestPublicFilesAreServedWhenNoRouteMatches(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "public", "robots.txt"), "User-agent: *")
	write(t, filepath.Join(dir, "public", "name"), "a file")
	write(t, filepath.Join(dir, ".env"), "APP_NAME=Ignored")
	t.Chdir(dir)

	client := laraveltest.New(t, laravel.Options{Routes: routes()})

	client.Get("/robots.txt").AssertOK().AssertSee("User-agent: *")
	client.Get("/name").AssertOK().AssertSee("name: ")
	client.Get("/.env").AssertNotFound()
}

func TestConfigurationComesFromTheRootDirectory(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".env"), "APP_NAME=Bookings\nSESSION_DRIVER=file\n")
	t.Chdir(dir)

	app, err := laravel.New(laravel.Options{})
	if err != nil {
		t.Fatal(err)
	}

	if got := app.Config().App.Name; got != "Bookings" {
		t.Errorf("App.Name = %q, want Bookings", got)
	}
	if got := app.Config().App.BasePath; got != dir {
		t.Errorf("App.BasePath = %q, want %q", got, dir)
	}
}

func TestTheFileSessionDriverKeepsSessionsInStorage(t *testing.T) {
	dir := t.TempDir()
	cfg := laraveltest.Config()
	cfg.Session.Driver = "file"
	t.Chdir(dir)

	client := laraveltest.New(t, laravel.Options{Config: cfg, Routes: routes()})
	client.Travel(24 * time.Hour)
	client.Post("/name", url.Values{"name": {"Taylor"}}).AssertNoContent()
	client.Get("/name").AssertSee("name: Taylor")

	sessions, err := os.ReadDir(filepath.Join(dir, "storage", "framework", "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Errorf("found %d session files, want 1", len(sessions))
	}
	client.Travel(cfg.Session.Lifetime + time.Second).Get("/name").AssertOK().AssertDontSee("Taylor")
}

func TestASessionStoreOfYourOwnTakesAnyDriverName(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Session.Driver = "dynamodb"

	client := laraveltest.New(t, laravel.Options{
		Config: cfg,
		Routes: routes(),
		Middleware: func(m *laravel.Middleware, cfg *config.Config) {
			m.Replace(middleware.StartSession{Store: session.NewMemoryStore(cfg.Session.Lifetime)})
		},
	})

	client.Post("/name", url.Values{"name": {"Taylor"}}).AssertNoContent()
	client.Get("/name").AssertSee("name: Taylor")
}

func TestNewReportsWhatIsWrong(t *testing.T) {
	unknownDriver := laraveltest.Config()
	unknownDriver.Session.Driver = "memcached"

	tests := []struct {
		name    string
		env     string
		options laravel.Options
		want    []string
	}{
		{
			name: "every invalid variable",
			env:  "APP_DEBUG=maybe\nSERVER_PORT=web\n",
			want: []string{"APP_DEBUG", "SERVER_PORT"},
		},
		{
			name: "an invalid variable and a route that conflicts",
			env:  "APP_DEBUG=maybe\n",
			options: laravel.Options{Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/posts/{post}", text("post"))
				route.Get("/posts/{slug}", text("slug"))
			}}},
			want: []string{"APP_DEBUG", "/posts/{post}"},
		},
		{
			name:    "an unknown session driver",
			options: laravel.Options{Config: unknownDriver},
			want:    []string{`SESSION_DRIVER is set to "memcached"`},
		},
		{
			name: "an unknown session driver under a StartSession pointer",
			options: laravel.Options{Config: unknownDriver, Middleware: func(m *laravel.Middleware, _ *config.Config) {
				m.Replace(&middleware.StartSession{})
			}},
			want: []string{`SESSION_DRIVER is set to "memcached"`},
		},
		{
			name: "a proxy that isn't an address",
			options: laravel.Options{Config: laraveltest.Config(), Middleware: func(m *laravel.Middleware, _ *config.Config) {
				m.Proxies = []string{"load-balancer"}
			}},
			want: []string{"load-balancer"},
		},
		{
			name: "routes that conflict",
			options: laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/posts/{post}", text("post"))
				route.Get("/posts/{slug}", text("slug"))
			}}},
			want: []string{"/posts/{post}", "/posts/{slug}"},
		},
		{
			name: "a route the health check hides",
			options: laravel.Options{Config: laraveltest.Config(), Routes: laravel.Routes{Health: "/up", Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/up", text("up"))
				route.Post("/up", text("reachable"))
			}}},
			want: []string{"GET|HEAD /up can't be reached, since the health check answers /up"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, ".env"), test.env)
			t.Chdir(dir)

			_, err := laravel.New(test.options)
			if err == nil {
				t.Fatal("New succeeded, want an error")
			}

			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q doesn't mention %q", err, want)
				}
			}
		})
	}
}

func write(t *testing.T, path, contents string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestOptionsSessionStoresAndEmptyBroadcastConnection(t *testing.T) {
	cfg := config.Default()
	cfg.Session.Driver = "custom"
	cfg.Broadcasting.Connection = ""

	store := session.NewMemoryStore(time.Hour)
	app, err := laravel.New(laravel.Options{
		Config:        cfg,
		SessionStores: map[string]session.Store{"custom": store},
	})
	if err != nil {
		t.Fatalf("New returned %v, want custom session store and empty broadcast connection to work", err)
	}
	_ = app.Close()
}

func TestRedisSessionDriverUsesNamedRedisConnection(t *testing.T) {
	cfg := laraveltest.Config()
	cfg.Session.Driver = "redis"
	cfg.Session.Connection = "cache"

	app, err := laravel.New(laravel.Options{Config: cfg})
	if err != nil {
		t.Fatalf("New returned %v, want SESSION_DRIVER=redis with SESSION_CONNECTION=cache to start", err)
	}
	_ = app.Close()
}
