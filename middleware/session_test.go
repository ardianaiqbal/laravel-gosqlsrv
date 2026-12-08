package middleware_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/internal/scope"
	"go.laravel.com/lottery"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// carts registers routes that keep a cart in the session, behind the given
// middleware.
func carts(stack ...web.Middleware) func(route *routing.Router) {
	return func(route *routing.Router) {
		route = route.Middleware(stack...)

		route.Post("/cart", func(r *web.Request) *web.Response {
			var body struct {
				Items string `json:"items"`
			}
			if err := r.BindInto(&body); err != nil {
				return web.Fail(err)
			}
			r.Session().Put("cart.items", body.Items)

			return web.Redirect("/cart").With("status", "Saved.")
		})
		route.Get("/cart", func(r *web.Request) *web.Response {
			items, _ := r.Session().Value[string]("cart.items")
			status, _ := r.Session().Value[string]("status")
			if r.URL.Query().Get("keep") != "" {
				r.Session().Reflash()
			}

			return web.Text("items=" + items + " status=" + status)
		})
		route.Post("/login", func(r *web.Request) *web.Response {
			r.Session().Regenerate()

			return web.NoContent()
		})
		route.Get("/previous", func(r *web.Request) *web.Response {
			return web.Text(r.Session().PreviousURL())
		})
	}
}

func TestSessionsLastAcrossRequestsOnEveryDriver(t *testing.T) {
	drivers := map[string]session.Store{
		"cookie": nil,
		"memory": session.NewMemoryStore(time.Hour),
		"file":   session.NewFileStore(t.TempDir(), time.Hour),
	}

	for name, store := range drivers {
		t.Run(name, func(t *testing.T) {
			client := serve(t, settings(), carts(middleware.EncryptCookies{}, middleware.StartSession{Store: store}))
			client = client.WithoutRedirects()

			first := client.Post("/cart", url.Values{"items": {"3"}}).AssertRedirect("/cart")
			client.Get("/cart?keep=1").AssertSee("items=3 status=Saved.")
			client.Get("/cart").AssertSee("items=3 status=Saved.")
			client.Get("/cart").AssertSee("items=3 status=").AssertDontSee("Saved.")
			last := client.Get("/previous").AssertSee("http://example.com/cart")

			if first.Request.Session().Token() != last.Request.Session().Token() {
				t.Error("the session's CSRF token changed between requests")
			}
		})
	}
}

func TestTheSessionCookieFollowsTheSessionConfig(t *testing.T) {
	cfg := settings()
	cfg.Session.Cookie = "shop_session"
	cfg.Session.Lifetime = 30 * time.Minute
	cfg.Session.Domain = "example.com"
	cfg.Session.SameSite = http.SameSiteStrictMode
	client := serve(t, cfg, carts(middleware.EncryptCookies{}, middleware.StartSession{}))

	sent := client.Get("/cart").Cookie("shop_session")
	if sent == nil {
		t.Fatal("the response doesn't set shop_session")
	}
	if sent.MaxAge != 1800 || sent.Path != "/" || sent.Domain != "example.com" || !sent.HttpOnly || sent.SameSite != http.SameSiteStrictMode || sent.Secure {
		t.Errorf("the session cookie is %v", sent)
	}

	cfg.Session.ExpireOnClose = true
	if sent := client.Get("/cart").Cookie("shop_session"); sent.MaxAge != 0 {
		t.Errorf("a session that expires on close has Max-Age %d, want none", sent.MaxAge)
	}
}

func TestACookieSessionNeedsEncryptedCookies(t *testing.T) {
	cfg := settings()
	cfg.App.Debug = true

	serve(t, cfg, carts(middleware.StartSession{})).Get("/cart").
		AssertStatus(http.StatusInternalServerError).
		AssertSee("requires the EncryptCookies middleware")

	excepted := middleware.EncryptCookies{Except: []string{cfg.Session.Cookie}}
	serve(t, cfg, carts(excepted, middleware.StartSession{})).Get("/cart").
		AssertStatus(http.StatusInternalServerError).
		AssertSee("remove it from EncryptCookies.Except")

	serve(t, cfg, carts(middleware.StartSession{Store: session.NewMemoryStore(time.Hour)})).Get("/cart").AssertOK()
}

func TestAStartSessionWithoutAStoreNeedsTheCookieDriver(t *testing.T) {
	cfg := settings()
	cfg.App.Debug = true
	cfg.Session.Driver = "file"

	serve(t, cfg, carts(middleware.EncryptCookies{}, middleware.StartSession{})).Get("/cart").
		AssertStatus(http.StatusInternalServerError).
		AssertSee("SESSION_DRIVER is &#34;file&#34;, but this StartSession has no Store")
}

func TestAnExpiredCookieSessionStartsEmpty(t *testing.T) {
	cfg := settings()
	client := serve(t, cfg, carts(middleware.EncryptCookies{}, middleware.StartSession{}))

	client.Post("/cart", url.Values{"items": {"3"}})
	cfg.Session.Lifetime = 0
	client.Get("/cart").AssertSee("items=3")
	client.Get("/cart").AssertSee("items= ")
}

func TestRegeneratingRemovesTheOldSessionFromTheStore(t *testing.T) {
	store := session.NewMemoryStore(time.Hour)
	client := serve(t, settings(), carts(middleware.StartSession{Store: store}))

	before := client.Post("/cart", url.Values{"items": {"3"}}).Cookie("laravel_session").Value
	after := client.Post("/login", nil).Cookie("laravel_session").Value

	if before == after {
		t.Fatal("the session kept its ID")
	}
	if old, _ := store.Read(t.Context(), before); old != nil {
		t.Errorf("the old session is still stored: %s", old)
	}
	client.Get("/cart").AssertSee("items=3")
}

func TestAStoredSessionCanBeEncrypted(t *testing.T) {
	cfg := settings()
	cfg.Session.Encrypt = true
	store := session.NewMemoryStore(time.Hour)
	client := serve(t, cfg, carts(middleware.StartSession{Store: store}))

	id := client.Post("/cart", url.Values{"items": {"secret"}}).Cookie("laravel_session").Value
	if stored, _ := store.Read(t.Context(), id); stored == nil || strings.Contains(string(stored), "secret") {
		t.Errorf("the stored session is %q, want it encrypted", stored)
	}
	client.Get("/cart").AssertSee("items=secret")
}

func TestAStoredSessionThatDoesNotDecodeStartsEmpty(t *testing.T) {
	cfg := settings()
	cfg.Session.Encrypt = true
	store := session.NewMemoryStore(time.Hour)
	client := serve(t, cfg, carts(middleware.StartSession{Store: store}))

	id := client.Post("/cart", url.Values{"items": {"3"}}).Cookie("laravel_session").Value
	store.Write(t.Context(), id, []byte("encrypted with a key the application no longer has"), session.Write{Existing: true})

	client.Get("/cart").AssertOK().AssertSee("items= ")
}

func TestAVisitorCannotChooseTheirSessionID(t *testing.T) {
	stores := map[string]session.Store{
		"memory": session.NewMemoryStore(time.Hour),
		"file":   session.NewFileStore(t.TempDir(), time.Hour),
	}

	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			client := serve(t, settings(), carts(middleware.StartSession{Store: store}))

			invalid := client.WithCookie("laravel_session", "../../etc/passwd").Get("/cart").Cookie("laravel_session").Value
			if !session.ValidID(invalid) {
				t.Errorf("the session's ID is %q", invalid)
			}

			chosen := strings.Repeat("a", 40)
			res := client.WithCookie("laravel_session", chosen).Get("/cart")
			got := res.Cookie("laravel_session").Value
			if !session.ValidID(got) || got == chosen {
				t.Errorf("the session adopted client-chosen ID %q (got %q)", chosen, got)
			}
			if stored, err := store.Read(t.Context(), chosen); stored != nil || err != nil {
				t.Errorf("the client-chosen ID was persisted in the store: %s (%v)", stored, err)
			}
			if stored, err := store.Read(t.Context(), got); stored == nil || err != nil {
				t.Errorf("the server-generated session %q wasn't stored (%v)", got, err)
			}
		})
	}
}

func TestADestroyedSessionIDIsNotResurrected(t *testing.T) {
	stores := map[string]session.Store{
		"memory": session.NewMemoryStore(time.Hour),
		"file":   session.NewFileStore(t.TempDir(), time.Hour),
	}

	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			router := routing.New()
			carts(middleware.EncryptCookies{}, middleware.StartSession{Store: store})(router)
			handler, err := router.Handler()
			if err != nil {
				t.Fatal(err)
			}
			kernel := newKernel(settings(), handler, router.Lookup)
			browser := func() *webtest.Client { return webtest.New(t, kernel) }

			first := browser().Post("/cart", url.Values{"items": {"3"}})
			oldCookie := first.Cookie("laravel_session").Value
			oldID := first.Request.Session().ID()

			regen := browser().WithCookie("laravel_session", oldCookie).Post("/login", nil)
			if regen.Request.Session().ID() == oldID {
				t.Fatal("Regenerate kept the old session ID")
			}

			replayed := browser().WithCookie("laravel_session", oldCookie).Get("/cart").AssertSee("items= ")
			if replayed.Request.Session().ID() == oldID {
				t.Errorf("replaying a destroyed session cookie reused ID %q", oldID)
			}
			if replayed.Cookie("laravel_session").Value == oldCookie {
				t.Error("replaying a destroyed session cookie returned the same cookie")
			}
			if stored, err := store.Read(t.Context(), oldID); stored != nil || err != nil {
				t.Errorf("the destroyed session %q was resurrected in the store: %s (%v)", oldID, stored, err)
			}
		})
	}
}

func TestAnExpiredStoredSessionGetsAFreshID(t *testing.T) {
	stores := map[string]func(t *testing.T) session.Store{
		"memory": func(t *testing.T) session.Store { return session.NewMemoryStore(time.Hour) },
		"file":   func(t *testing.T) session.Store { return session.NewFileStore(t.TempDir(), time.Hour) },
	}

	for name, makeStore := range stores {
		t.Run(name, func(t *testing.T) {
			store := makeStore(t)
			cfg := settings()
			cfg.Session.Encrypt = true
			// Keep the expired entry in the store.
			cfg.Session.Lottery = lottery.Odds(0, 1)

			client := serve(t, cfg, carts(middleware.EncryptCookies{}, middleware.StartSession{Store: store})).WithoutRedirects()

			first := client.Post("/cart", url.Values{"items": {"3"}}).AssertRedirect("/cart")
			oldID := first.Request.Session().ID()
			oldCookie := first.Cookie("laravel_session").Value

			clock := scope.ClockOf(first.Request, "test")
			clock.StopAt(time.Now().Add(2 * time.Hour))

			expired := client.WithCookie("laravel_session", oldCookie).Get("/cart").AssertSee("items= ")
			newID := expired.Request.Session().ID()
			if !session.ValidID(newID) || newID == oldID {
				t.Errorf("an expired stored session kept ID %q (got %q)", oldID, newID)
			}
			if stored, err := store.Read(expired.Request, oldID); stored != nil || err != nil {
				t.Errorf("the expired session %q was resurrected in the store: %s (%v)", oldID, stored, err)
			}
			if stored, err := store.Read(expired.Request, newID); stored == nil || err != nil {
				t.Errorf("the replacement session %q wasn't stored (%v)", newID, err)
			}
		})
	}

	t.Run("garbage collection still runs on store miss", func(t *testing.T) {
		recorder := &recordingStore{Store: session.NewMemoryStore(time.Hour)}
		cfg := settings()
		cfg.Session.Lottery = lottery.Odds(1, 1)

		client := serve(t, cfg, carts(middleware.StartSession{Store: recorder}))
		chosen := strings.Repeat("b", 40)
		got := client.WithCookie("laravel_session", chosen).Get("/cart").Cookie("laravel_session").Value
		if !session.ValidID(got) || got == chosen {
			t.Errorf("the session adopted unknown ID %q (got %q)", chosen, got)
		}
		if recorder.collected != 1 {
			t.Errorf("CollectGarbage ran %d times, want 1", recorder.collected)
		}
	})
}

func TestThePreviousURLIsTheLastPageLoaded(t *testing.T) {
	client := serve(t, settings(), carts(middleware.EncryptCookies{}, middleware.StartSession{}))

	client.Get("/cart?page=2")
	client.WithHeader("X-Requested-With", "XMLHttpRequest").Get("/cart?page=3")
	client.Post("/login", nil)
	client.Get("/previous").AssertSee("http://example.com/cart?page=2")
}

func TestASessionTooLargeForACookieFails(t *testing.T) {
	cfg := settings()
	client := serve(t, cfg, carts(middleware.EncryptCookies{}, middleware.StartSession{}))
	large := url.Values{"items": {strings.Repeat("x", 4000)}}

	client.Post("/cart", large).AssertStatus(http.StatusInternalServerError)

	cfg.App.Env = config.Production
	client.Post("/cart", large).AssertRedirect("/cart")
}

func TestOldInputNeverKeepsPasswords(t *testing.T) {
	forms := func(route *routing.Router) {
		route = route.Middleware(middleware.EncryptCookies{}, middleware.StartSession{})

		route.Post("/register", func(r *web.Request) *web.Response {
			return web.Redirect("/register").WithInput()
		})
		route.Get("/register", func(r *web.Request) *web.Response {
			old := map[string]any{}
			for _, key := range []string{"email", "password", "password_confirmation", "current_password"} {
				old[key], _ = r.Session().OldInput(key)
			}

			return web.JSON(old)
		})
	}
	client := serve(t, settings(), forms)
	client = client.WithoutRedirects()

	client.Post("/register", url.Values{
		"email":                 {"taylor@example.com"},
		"password":              {"secret"},
		"password_confirmation": {"secret"},
		"current_password":      {"older"},
	}).AssertRedirect("/register")

	client.Get("/register").AssertJSON(map[string]any{
		"email":                 "taylor@example.com",
		"password":              nil,
		"password_confirmation": nil,
		"current_password":      nil,
	})
}

func TestTextThatIsNotUTF8StillSaves(t *testing.T) {
	forms := func(route *routing.Router) {
		route = route.Middleware(middleware.EncryptCookies{}, middleware.StartSession{})

		route.Post("/register", func(r *web.Request) *web.Response {
			return web.Redirect("/register").WithInput()
		})
		route.Get("/register", func(r *web.Request) *web.Response {
			email, _ := r.Session().OldInput("email")

			return web.JSON(map[string]any{"email": email})
		})
	}
	client := serve(t, settings(), forms)
	client = client.WithoutRedirects()

	client.Post("/register", url.Values{"email": {"taylor\xff@example.com"}}).AssertRedirect("/register")
	client.Get("/register").AssertJSON(map[string]any{"email": "taylor\uFFFD@example.com"})

	client.Do(httptest.NewRequest(http.MethodGet, "/register?q=\xff", nil)).AssertOK()
}

// A page's other requests may still be running when one of them signs the
// visitor out, and the one that finishes last must not store the session
// that the sign-out destroyed.
func TestARequestThatOverlapsASignOutDoesntBringTheSessionBack(t *testing.T) {
	stores := map[string]session.Store{
		"memory": session.NewMemoryStore(time.Hour),
		"file":   session.NewFileStore(t.TempDir(), time.Hour),
	}

	for name, store := range stores {
		t.Run(name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			router := routing.New()
			carts(middleware.StartSession{Store: store})(router)
			router.Middleware(middleware.StartSession{Store: store}).Get("/slow", func(r *web.Request) *web.Response {
				r.Session().Put("seen", true)
				close(started)
				<-release

				return web.NoContent()
			})
			router.Middleware(middleware.StartSession{Store: store}).Post("/logout", func(r *web.Request) *web.Response {
				r.Session().Invalidate()

				return web.NoContent()
			})
			handler, err := router.Handler()
			if err != nil {
				t.Fatal(err)
			}
			kernel := newKernel(settings(), handler, router.Lookup)
			browser := func() *webtest.Client { return webtest.New(t, kernel) }

			id := browser().Post("/cart", url.Values{"items": {"3"}}).Cookie("laravel_session").Value

			slow := make(chan struct{})
			go func() {
				defer close(slow)
				browser().WithCookie("laravel_session", id).Get("/slow").AssertNoContent()
			}()
			<-started
			browser().WithCookie("laravel_session", id).Post("/logout", nil).AssertNoContent()
			close(release)
			<-slow

			if stored, err := store.Read(t.Context(), id); stored != nil || err != nil {
				t.Errorf("the signed-out session is stored again: %s (%v)", stored, err)
			}
			after := browser().WithCookie("laravel_session", id).Get("/cart").AssertSee("items= ")
			if after.Cookie("laravel_session").Value == id {
				t.Errorf("a follow-up request with the signed-out cookie reused ID %q", id)
			}
			if stored, err := store.Read(t.Context(), id); stored != nil || err != nil {
				t.Errorf("a follow-up request resurrected the signed-out session: %s (%v)", stored, err)
			}
		})
	}
}

func TestAStoredSessionRecordsTheClient(t *testing.T) {
	recorder := &recordingStore{Store: session.NewMemoryStore(time.Hour)}
	client := serve(t, settings(), carts(middleware.StartSession{Store: recorder})).
		WithoutRedirects().
		WithHeader("User-Agent", strings.Repeat("é", 600))

	client.Post("/cart", url.Values{"items": {"3"}})
	client.Get("/cart")

	if len(recorder.writes) != 2 {
		t.Fatalf("the store got %d writes, want 2", len(recorder.writes))
	}
	first, second := recorder.writes[0], recorder.writes[1]
	if first.Existing || !second.Existing {
		t.Errorf("Existing was %v then %v, want false then true", first.Existing, second.Existing)
	}
	if second.IP != "192.0.2.1" {
		t.Errorf("IP = %q, want 192.0.2.1", second.IP)
	}
	if second.UserAgent != strings.Repeat("é", 500) {
		t.Errorf("the user agent has %d characters, want its first 500", len([]rune(second.UserAgent)))
	}
}

// recordingStore records what each write says about its request.
type recordingStore struct {
	session.Store
	writes    []session.Write
	collected int
}

func (s *recordingStore) Write(ctx context.Context, id string, payload []byte, write session.Write) error {
	s.writes = append(s.writes, write)

	return s.Store.Write(ctx, id, payload, write)
}

func (s *recordingStore) CollectGarbage(ctx context.Context) error {
	s.collected++
	if collector, ok := s.Store.(session.GarbageCollector); ok {
		return collector.CollectGarbage(ctx)
	}

	return nil
}
