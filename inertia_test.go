package laravel_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/broadcast"
	"go.laravel.com/config"
	"go.laravel.com/inertia"
	"go.laravel.com/internal/testviews"
	"go.laravel.com/laraveltest"
	"go.laravel.com/middleware"
	"go.laravel.com/pagination"
	"go.laravel.com/routing"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

type inertiaOptions struct {
	cfg        func(*config.Config)
	middleware inertia.Middleware
	routes     func(route *routing.Router, _ *config.Config)
	errors     web.Errors
}

func inertiaApp(t *testing.T, o inertiaOptions) *webtest.Client {
	cfg := laraveltest.Config()
	if o.cfg != nil {
		o.cfg(cfg)
	}
	if o.middleware.Version == nil {
		o.middleware.Version = func(*web.Request) string { return "v1" }
	}

	return laraveltest.New(t, laravel.Options{
		Config:    cfg,
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(o.middleware)
		},
		Routes: laravel.Routes{Web: o.routes},
		Errors: o.errors,
	}).Client
}

// visit returns a client that makes Inertia visits with the current asset
// version.
func visit(client *webtest.Client) *webtest.Client {
	return client.WithHeader("X-Inertia", "true").WithHeader("X-Inertia-Version", "v1").WithHeader("X-Requested-With", "XMLHttpRequest").
		WithHeader("Accept", "text/html, application/xhtml+xml")
}

func TestInertiaDevToolsRecordsOnlyLocalOptIn(t *testing.T) {
	const discovery = "X-Inertia-Devtools-Id"
	for _, tc := range []struct {
		name    string
		env     config.Environment
		enabled bool
	}{
		{"opted in", config.Local, true},
		{"disabled", config.Local, false},
		{"production", config.Production, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := laraveltest.Config()
			cfg.App.Env, cfg.Inertia.DevTools = tc.env, tc.enabled
			app, err := laravel.New(laravel.Options{
				Config: cfg, Views: testviews.Files, ViewFuncs: testviews.Funcs,
				Middleware: func(m *laravel.Middleware, _ *config.Config) { m.Web.Append(inertia.Middleware{}) },
				Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
					route.Get("/settings", func(*web.Request) *web.Response {
						return inertia.Render("Settings", inertia.Props{"profile": map[string]string{"name": "Avery", "api_token": "private-value"}})
					})
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close() })
			request := func(path, remote string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil)
				r.RemoteAddr = remote
				r.Header.Set("Authorization", "Bearer private-value")
				w := httptest.NewRecorder()
				app.ServeHTTP(w, r)
				return w
			}
			initial := request("/settings", "127.0.0.1:10000")
			id := initial.Header().Get(discovery)
			if !tc.enabled || tc.env != config.Local {
				if id != "" || strings.Contains(initial.Body.String(), "data-inertia-devtools-id") {
					t.Fatal("DevTools discovery was enabled")
				}
				return
			}
			if id == "" || !strings.Contains(initial.Body.String(), `data-inertia-devtools-id type="application/json">"`+id+`"`) {
				t.Fatal("the page did not publish a matching discovery tag and header")
			}
			path := "/_inertia/devtools/entries/" + id
			entry := request(path, "127.0.0.1:10000")
			var body struct {
				Props struct {
					Profile map[string]string `json:"profile"`
				} `json:"propValues"`
			}
			if err := json.Unmarshal(entry.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if entry.Code != http.StatusOK || entry.Header().Get(discovery) != "" || body.Props.Profile["name"] != "Avery" || body.Props.Profile["api_token"] != "[REDACTED]" || strings.Contains(entry.Body.String(), "private-value") {
				t.Fatalf("unexpected DevTools entry: %d %s", entry.Code, entry.Body.String())
			}
			if remote := request(path, "192.0.2.4:10000"); remote.Code != http.StatusNotFound {
				t.Fatalf("remote DevTools request returned %d, want 404", remote.Code)
			}
		})
	}
}

func TestAFullVisitRendersThePageIntoTheRootView(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{Share: func(*web.Request) (inertia.Props, error) {
			return inertia.Props{"app.name": "Laravel"}, nil
		}},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/users/{user}", func(r *web.Request) *web.Response {
				return inertia.Render("Users/Show", inertia.Props{"user": map[string]any{"name": "</script><b>Taylor</b>"}})
			})
		},
	})

	res := client.Get("/users/1?tab=posts").AssertOK().
		AssertHeader("Content-Type", "text/html; charset=utf-8").
		AssertHeader("Vary", "X-Inertia").
		AssertSee(`<head><title data-inertia="title">Laravel</title></head>`).
		AssertSee(`<script data-page="app" type="application/json">{"component":"Users/Show","props":{"app":{"name":"Laravel"},"errors":{},"head":["\u003ctitle data-inertia=\"title\"\u003eLaravel\u003c/title\u003e"],"user":{"name":"\u003c/script\u003e\u003cb\u003eTaylor\u003c/b\u003e"}},"url":"/users/1?tab=posts","version":"v1","sharedProps":["app","errors","head"]}</script><div id="app"></div>`).
		AssertInertia("Users/Show").
		AssertProp("user.name", "</script><b>Taylor</b>")

	if strings.Contains(res.Body, "clearHistory") || strings.Contains(res.Body, "encryptHistory") {
		t.Errorf("the page has history flags it didn't set: %s", res.Body)
	}
}

func TestAPagesNestedPropsJoinTheSharedOnes(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{Share: func(*web.Request) (inertia.Props, error) {
			return inertia.Props{"auth.user": "Taylor", "app": inertia.Props{"name": "Laravel"}}, nil
		}},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(*web.Request) *web.Response {
				return inertia.Render("Posts/Index", inertia.Props{"auth.can": []string{"create"}, "app.locale": "en"})
			})
		},
	})

	visit(client).Get("/posts").AssertOK().
		AssertProp("auth", map[string]any{"user": "Taylor", "can": []string{"create"}}).
		AssertProp("app", map[string]any{"name": "Laravel", "locale": "en"}).
		AssertJSONPath("sharedProps", []string{"app", "auth", "errors", "head"})
}

func TestANestedPropJoinsASharedFunc(t *testing.T) {
	var runs atomic.Int32
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{Share: func(*web.Request) (inertia.Props, error) {
			return inertia.Props{"auth": inertia.Func(func(context.Context) (any, error) {
				runs.Add(1)
				return map[string]any{"user": "Taylor"}, nil
			})}, nil
		}},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(*web.Request) *web.Response {
				return inertia.Render("Posts/Index", inertia.Props{"auth.can": []string{"create"}, "posts": []int{1}})
			})
		},
	})

	page := client.Get("/posts").AssertOK().AssertProp("auth", map[string]any{"user": "Taylor", "can": []string{"create"}})
	page.ReloadOnly("posts").AssertPropMissing("auth")
	if got := runs.Load(); got != 1 {
		t.Errorf("the shared Func ran %d times, want only for the full visit", got)
	}
}

func TestANestedPropJoinsASharedProp(t *testing.T) {
	var runs atomic.Int32
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{Share: func(*web.Request) (inertia.Props, error) {
			return inertia.Props{
				"auth": inertia.Lazy(func(context.Context) (map[string]any, error) {
					runs.Add(1)
					return map[string]any{"user": "Taylor"}, nil
				}),
				"app": inertia.Always(map[string]any{"name": "Laravel"}),
			}, nil
		}},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/posts", func(*web.Request) *web.Response {
				return inertia.Render("Posts/Index", inertia.Props{
					"auth.can":   []string{"create"},
					"app.locale": "en",
					"posts":      []int{1},
				})
			})
		},
	})

	page := client.Get("/posts").AssertOK().
		AssertProp("auth", map[string]any{"user": "Taylor", "can": []string{"create"}}).
		AssertProp("app", map[string]any{"name": "Laravel", "locale": "en"})
	page.ReloadOnly("posts").
		AssertPropMissing("auth").
		AssertProp("app", map[string]any{"name": "Laravel", "locale": "en"})
	if got := runs.Load(); got != 1 {
		t.Errorf("the shared Lazy prop ran %d times, want only for the full visit", got)
	}
}

func TestAnInertiaVisitReceivesThePageAsJSON(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Inertia("/about", "About")
	}})

	visit(client).Get("/about").AssertOK().
		AssertHeader("Content-Type", "application/json").
		AssertHeader("X-Inertia", "true").
		AssertHeader("Vary", "X-Inertia").
		AssertJSON(map[string]any{
			"component":   "About",
			"props":       map[string]any{"errors": map[string]any{}, "head": []string{`<title data-inertia="title">Laravel</title>`}},
			"url":         "/about",
			"version":     "v1",
			"sharedProps": []string{"errors", "head"},
		})
}

func TestFlashDataLastsUntilAPageShowsIt(t *testing.T) {
	var renders atomic.Int32
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Post("/posts", func(r *web.Request) *web.Response {
			inertia.Flash(r, "message", "Saved")
			return web.Redirect("/posts")
		})
		route.Get("/posts", func(*web.Request) *web.Response {
			renders.Add(1)
			return inertia.Render("Posts/Index", nil)
		})
		route.Get("/articles", func(*web.Request) *web.Response { return web.Redirect("/posts") })
	}})
	client = client.WithoutRedirects()

	client.Post("/posts", nil).AssertRedirect("/posts")

	client.WithHeader("X-Inertia", "true").WithHeader("X-Inertia-Version", "v0").Get("/posts?page=2").
		AssertStatus(http.StatusConflict).
		AssertHeader("X-Inertia-Location", "http://example.com/posts?page=2").
		AssertHeader("X-Inertia-Version", "v1")
	if got := renders.Load(); got != 0 {
		t.Errorf("the handler ran %d times for a stale version, want 0", got)
	}
	client.Get("/articles").AssertRedirect("/posts")

	res := client.Get("/posts").AssertOK().AssertFlash("message", "Saved")
	res.AssertSessionMissing("inertia.flash_data")

	client.Get("/posts").AssertDontSee(`"flash"`)
}

func TestInertiaVisitsRedirectAsTheClientNeeds(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Put("/posts/1", func(*web.Request) *web.Response { return web.Redirect("/posts") })
		route.Post("/posts", func(*web.Request) *web.Response { return web.Redirect("/posts") })
		route.Post("/posts/1/comments", func(*web.Request) *web.Response { return web.Redirect("/posts/1#comments") })
		route.Get("/billing", func(*web.Request) *web.Response {
			return inertia.Location("https://billing.example.com/portal")
		})
	}})
	client = client.WithoutRedirects()
	inertiaClient := visit(client)

	inertiaClient.Put("/posts/1", nil).AssertStatus(http.StatusSeeOther).AssertHeader("Location", "/posts")
	inertiaClient.Post("/posts", nil).AssertStatus(http.StatusFound)
	client.Put("/posts/1", nil).AssertStatus(http.StatusFound)

	inertiaClient.Post("/posts/1/comments", nil).
		AssertStatus(http.StatusConflict).
		AssertHeader("X-Inertia-Redirect", "/posts/1#comments").
		AssertHeaderMissing("Location")
	inertiaClient.WithHeader("Purpose", "prefetch").Post("/posts/1/comments", nil).AssertStatus(http.StatusFound)

	inertiaClient.Get("/billing").
		AssertStatus(http.StatusConflict).
		AssertHeader("X-Inertia-Location", "https://billing.example.com/portal")
	client.Get("/billing").AssertRedirect("https://billing.example.com/portal")
}

func TestAPartialReloadResolvesOnlyThePropsItAsksFor(t *testing.T) {
	var queries atomic.Int32
	count := func(value any) inertia.Func {
		return func(context.Context) (any, error) {
			queries.Add(1)
			return value, nil
		}
	}
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/users", func(r *web.Request) *web.Response {
			return inertia.Render("Users/Index", inertia.Props{
				"users": inertia.Lazy(func(context.Context) ([]string, error) {
					queries.Add(1)
					return []string{"Taylor"}, nil
				}),
				"filters": map[string]any{"role": "admin", "sort": "name"},
				"auth":    inertia.Always("taylor"),
				"stats":   inertia.Optional(count(7)),
			})
		})
	}})

	full := client.Get("/users").AssertOK().
		AssertProp("users", []string{"Taylor"}).
		AssertPropMissing("stats")
	if got := queries.Swap(0); got != 1 {
		t.Errorf("the full visit ran %d props, want 1", got)
	}

	full.ReloadOnly("stats").AssertOK().
		AssertJSONPath("props", map[string]any{"stats": 7, "auth": "taylor", "errors": map[string]any{}})
	if got := queries.Swap(0); got != 1 {
		t.Errorf("the reload ran %d props, want only stats", got)
	}

	full.ReloadOnly("filters.role").
		AssertJSONPath("props", map[string]any{"filters": map[string]any{"role": "admin"}, "auth": "taylor", "errors": map[string]any{}})
	// Leaving props out of a reload includes the optional ones it doesn't
	// name.
	full.ReloadExcept("users", "stats", "filters.sort", "head").
		AssertJSONPath("props", map[string]any{"filters": map[string]any{"role": "admin"}, "auth": "taylor", "errors": map[string]any{}})
	if got := queries.Swap(0); got != 0 {
		t.Errorf("the reloads ran %d props they didn't ask for", got)
	}

	// A reload for another component receives every prop.
	visit(client).WithHeader("X-Inertia-Partial-Component", "Users/Edit").WithHeader("X-Inertia-Partial-Data", "stats").
		Get("/users").AssertProp("users", []string{"Taylor"}).AssertPropMissing("stats")
}

func TestDeferredPropsLoadAfterThePageInTheirGroups(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/dashboard", func(r *web.Request) *web.Response {
			return inertia.Render("Dashboard", inertia.Props{
				"activity": inertia.Defer(func(context.Context) ([]string, error) { return []string{"Signed in"}, nil }),
				"sales":    inertia.Defer(func(context.Context) (int, error) { return 120, nil }, "reports"),
				"visits":   inertia.Defer(func(context.Context) (int, error) { return 9, nil }, "reports"),
				"feed": inertia.Defer(func(context.Context) (any, error) {
					return nil, errors.New("the feed is down")
				}).Rescue(),
			})
		})
	}})

	page := client.Get("/dashboard").AssertOK().
		AssertDeferred("activity", "sales", "visits").
		AssertPropMissing("activity").
		AssertSee(`"deferredProps":{"default":["activity","feed"],"reports":["sales","visits"]}`)

	page.ReloadOnly("sales", "visits").AssertProp("sales", 120).AssertProp("visits", 9).AssertPropMissing("activity")
	page.ReloadOnly("activity", "feed").AssertOK().
		AssertProp("activity", []string{"Signed in"}).
		AssertPropMissing("feed").
		AssertJSONPath("rescuedProps", []string{"feed"})

	page.LoadDeferredGroups("reports").AssertProp("sales", 120).AssertProp("visits", 9).AssertPropMissing("activity")
	page.LoadDeferredProps().AssertProp("activity", []string{"Signed in"}).AssertProp("sales", 120).AssertProp("visits", 9)
	page.Reload().AssertOK().AssertDeferred("activity", "sales", "visits").AssertPropMissing("sales")
}

func TestMergeAndOncePropsDescribeThemselvesToTheClient(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/feed", func(r *web.Request) *web.Response {
			return inertia.Render("Feed", inertia.Props{
				"posts":    inertia.Merge([]int{3, 4}).MatchOn("id"),
				"messages": inertia.Defer(func(context.Context) (any, error) { return []int{1}, nil }).Prepend(),
				"settings": inertia.DeepMerge(map[string]any{"theme": "dark"}),
				"plans":    inertia.Once([]string{"pro"}),
			})
		})
	}})

	client.Get("/feed").AssertOK().
		AssertSee(`"mergeProps":["posts"],"prependProps":["messages"],"deepMergeProps":["settings"],"matchPropsOn":["posts.id"]`).
		AssertSee(`"onceProps":{"plans":{"prop":"plans","expiresAt":null}}`)

	// The client already has the once prop, so a visit leaves it out.
	visit(client).WithHeader("X-Inertia-Except-Once-Props", "plans").Get("/feed").
		AssertPropMissing("plans").
		AssertJSONPath("onceProps.plans.prop", "plans")

	// A reset reload replaces the merged prop.
	visit(client).WithHeader("X-Inertia-Reset", "posts").Get("/feed").AssertDontSee(`"mergeProps"`).AssertDontSee(`"matchPropsOn"`)
}

func TestPropsMergeAtNestedPathsAndShareOnceKeys(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/users", func(r *web.Request) *web.Response {
			return inertia.Render("Users/Index", inertia.Props{
				"users":    inertia.Merge(map[string]any{"data": []int{1, 2}, "total": 4}).AppendAt("data").MatchOn("data.id"),
				"messages": inertia.Lazy(func(context.Context) (map[string]any, error) { return map[string]any{"items": []int{9}}, nil }).PrependAt("items"),
				"plans":    inertia.Once([]string{"pro"}).As("billing.plans"),
			})
		})
	}})

	client.Get("/users").AssertOK().
		AssertSee(`"mergeProps":["users.data"],"prependProps":["messages.items"],"matchPropsOn":["users.data.id"]`).
		AssertSee(`"onceProps":{"billing.plans":{"prop":"plans","expiresAt":null}}`)

	// The client keeps the once prop under its key, not its name.
	visit(client).WithHeader("X-Inertia-Except-Once-Props", "plans").Get("/users").AssertProp("plans", []any{"pro"})
	visit(client).WithHeader("X-Inertia-Except-Once-Props", "billing.plans").Get("/users").
		AssertPropMissing("plans").
		AssertSee(`"onceProps":{"billing.plans":{"prop":"plans","expiresAt":null}}`)
}

func TestARootViewReceivesItsOwnDataAndAPageMayKeepTheFragment(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{RootView: "themed"},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/dashboard", func(r *web.Request) *web.Response {
				inertia.ViewData(r, "theme", "dark")
				return inertia.Render("Dashboard", nil)
			})
			route.Inertia("/plain", "Plain")
			route.Post("/comments", func(r *web.Request) *web.Response {
				inertia.PreserveFragment(r)
				return web.Redirect("/plain")
			})
		},
	})

	res := client.Get("/dashboard").AssertOK().AssertSee(`<html class="dark">`)
	if strings.Contains(res.Body, "theme") {
		t.Errorf("the page received the root view's data: %s", res.Body)
	}
	client.Get("/plain").AssertOK().AssertSee(`<html class="">`)
	visit(client).Get("/plain").AssertDontSee("preserveFragment")

	client.WithoutRedirects().Post("/comments", nil).AssertRedirect("/plain")
	visit(client).Get("/plain").AssertJSONPath("preserveFragment", true)
	visit(client).Get("/plain").AssertDontSee("preserveFragment")
}

func TestAnExpiredInertiaFormGoesBackWithTheRenderHooksFlash(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{Share: func(r *web.Request) (inertia.Props, error) {
			return inertia.Props{"notice": r.Session().Get("notice")}, nil
		}},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Inertia("/profile", "Profile")
			route.Patch("/profile", func(r *web.Request) *web.Response { return web.Text("saved") })
			route.Patch("/forbidden", func(r *web.Request) *web.Response { return web.Abortf(http.StatusForbidden, "Denied.") })
		},
		errors: web.Errors{Render: func(r *web.Request, err error) *web.Response {
			if errors.Is(err, middleware.ErrCSRFTokenMismatch) && r.Header.Get("X-Inertia") != "" {
				return web.Back().WithStatus(http.StatusSeeOther).With("notice", "The page expired. Please try again.")
			}
			return nil
		}},
	})
	crossSite := client.WithoutRedirects().WithHeader("Sec-Fetch-Site", "cross-site")

	visit(crossSite).WithHeader("Referer", "/profile").Patch("/profile", url.Values{"_token": {"stale"}}).AssertStatus(http.StatusSeeOther).AssertRedirect("/profile")
	visit(client).Get("/profile").AssertProp("notice", "The page expired. Please try again.")
	crossSite.Patch("/profile", nil).AssertForbidden().AssertHeader("X-CSRF-Error", "token-mismatch")
	visit(client.WithoutRedirects()).WithHeader("Referer", "/profile").Patch("/forbidden", nil).
		AssertForbidden().
		AssertHeaderMissing("X-CSRF-Error").
		AssertSee("Denied.")
}

func TestAFuncPropMayReturnAPropOrMap(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/feed", func(r *web.Request) *web.Response {
			return inertia.Render("Feed", inertia.Props{
				"posts": inertia.Func(func(context.Context) (any, error) { return inertia.Merge([]int{1}), nil }),
				"later": inertia.Func(func(context.Context) (any, error) {
					return inertia.Defer(func(context.Context) (any, error) { return 2, nil }), nil
				}),
				"filters": inertia.Func(func(context.Context) (any, error) {
					return map[string]any{"role": "admin", "sort": "name"}, nil
				}),
				"plans": inertia.Once([]string{"pro"}),
			})
		})
	}})

	page := client.Get("/feed").AssertOK().
		AssertProp("posts", []int{1}).
		AssertPropMissing("later").
		AssertSee(`"mergeProps":["posts"]`).
		AssertSee(`"deferredProps":{"default":["later"]}`)

	// The children of a Func's map aren't filtered.
	page.ReloadOnly("filters.role").AssertProp("filters", map[string]any{"role": "admin", "sort": "name"}).
		AssertDontSee(`"mergeProps"`).
		AssertDontSee(`"onceProps"`)
	page.ReloadOnly("later").AssertProp("later", 2)

	// Only an Inertia visit leaves out a once prop the client has.
	client.WithHeader("X-Inertia-Except-Once-Props", "plans").Get("/feed").AssertProp("plans", []string{"pro"})
}

func TestScrollPropsLoadTheNextPageAlone(t *testing.T) {
	var queries atomic.Int32
	users := []string{"Abigail", "Jess", "Taylor"}
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/users", func(r *web.Request) *web.Response {
			return inertia.Render("Users/Index", inertia.Props{
				"users": inertia.Scroll(func(context.Context) (any, error) {
					page := r.Page(2)
					return pagination.New(users[min(page.Offset(), len(users)):min(page.Offset()+page.Size, len(users))], len(users), page), nil
				}),
				"teams": inertia.Func(func(context.Context) (any, error) {
					queries.Add(1)
					return []string{"Laravel"}, nil
				}),
				"broken": inertia.Optional(func(context.Context) (any, error) { return inertia.Scroll([]string{"Taylor"}), nil }),
			})
		})
	}})

	visit(client).Get("/users").AssertOK().
		AssertProp("users.data", []string{"Abigail", "Jess"}).
		AssertJSONPath("mergeProps", []string{"users.data"}).
		AssertJSONPath("scrollProps", map[string]any{
			"users": map[string]any{"pageName": "page", "previousPage": nil, "nextPage": 2, "currentPage": 1, "reset": false},
		})
	queries.Store(0)

	// <InfiniteScroll> asks for the next page's prop alone.
	next := visit(client).WithHeader("X-Inertia-Partial-Component", "Users/Index").WithHeader("X-Inertia-Partial-Data", "users")
	next.Get("/users?page=2").AssertOK().
		AssertProp("users.data", []string{"Taylor"}).
		AssertPropMissing("teams").
		AssertJSONPath("mergeProps", []string{"users.data"}).
		AssertJSONPath("scrollProps.users", map[string]any{"pageName": "page", "previousPage": 1, "nextPage": nil, "currentPage": 2, "reset": false})
	if got := queries.Load(); got != 0 {
		t.Errorf("loading the next page ran %d other props", got)
	}

	// Scrolling up prepends the previous page, and a reset replaces the pages.
	next.WithHeader("X-Inertia-Infinite-Scroll-Merge-Intent", "prepend").Get("/users?page=1").
		AssertJSONPath("prependProps", []string{"users.data"}).
		AssertDontSee(`"mergeProps"`)
	next.WithHeader("X-Inertia-Reset", "users").Get("/users").
		AssertDontSee(`"mergeProps"`).
		AssertJSONPath("scrollProps.users.reset", true)

	visit(client).WithHeader("X-Inertia-Partial-Component", "Users/Index").WithHeader("X-Inertia-Partial-Data", "broken").
		Get("/users").AssertStatus(http.StatusInternalServerError)
}

func TestValidationErrorsReachThePageThatSentTheForm(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Inertia("/posts/create", "Posts/Create")
		route.Post("/posts", func(r *web.Request) *web.Response {
			if _, err := r.Validate[titled](); err != nil {
				return web.Fail(err)
			}
			return web.Redirect("/posts")
		})
		route.Post("/login", func(r *web.Request) *web.Response {
			if _, err := r.ValidateIn[titled]("login"); err != nil {
				return web.Fail(err)
			}
			return web.Redirect("/")
		})
	}})
	client = client.WithoutRedirects()
	form := visit(client).WithHeader("Referer", "http://example.com/posts/create")

	form.Post("/posts", url.Values{"title": {"Go"}}).AssertRedirect("/posts/create")
	visit(client).Get("/posts/create").AssertProp("errors", map[string]any{"title": "The title field must be at least 5 characters."})

	form.Post("/posts", url.Values{}).AssertRedirect("/posts/create")
	visit(client).WithHeader("X-Inertia-Error-Bag", "createPost").Get("/posts/create").
		AssertProp("errors", map[string]any{"createPost": map[string]any{"title": "The title field is required."}})

	form.Post("/login", url.Values{}).AssertRedirect("/posts/create")
	visit(client).Get("/posts/create").
		AssertProp("errors", map[string]any{"login": map[string]any{"title": "The title field is required."}})

	visit(client).Get("/posts/create").AssertProp("errors", map[string]any{})
}

func TestErrorsRenderAsTheErrorPage(t *testing.T) {
	routes := func(route *routing.Router, _ *config.Config) {
		route.Get("/forbidden", func(*web.Request) *web.Response { return web.Abort(http.StatusForbidden) })
		route.Get("/edit", func(*web.Request) *web.Response {
			return web.Abortf(http.StatusForbidden, "Only the author may edit it.")
		})
		route.Get("/upgrade", func(*web.Request) *web.Response { return web.Abortf(http.StatusPaymentRequired, "Upgrade your plan.") })
		route.Get("/broken", func(*web.Request) *web.Response { return web.Fail(errors.New("the disk is full")) })
		route.Post("/checkout", func(*web.Request) *web.Response { return web.Fail(cardDeclined{code: "insufficient_funds"}) })
		route.Fallback(func(*web.Request) *web.Response { return web.Abort(http.StatusNotFound) })
	}
	client := inertiaApp(t, inertiaOptions{middleware: inertia.Middleware{ErrorPage: "Error"}, routes: routes})

	client.Get("/nowhere").AssertNotFound().AssertInertia("Error").
		AssertProp("error", map[string]any{"status": 404, "message": "Not Found"})
	visit(client).Get("/forbidden").AssertForbidden().AssertHeader("X-Inertia", "true").AssertProp("error.status", 403)
	client.WithHeader("Accept", "application/json").Get("/forbidden").AssertForbidden().AssertJSONPath("message", "Forbidden")
	// The page shows the status's reason phrase, except a 403's message.
	visit(client).Get("/upgrade").AssertStatus(http.StatusPaymentRequired).
		AssertProp("error", map[string]any{"status": 402, "message": "Payment Required"})
	visit(client).Get("/edit").AssertForbidden().
		AssertProp("error", map[string]any{"status": 403, "message": "Only the author may edit it."})

	// An error that renders its own page keeps it.
	client.Post("/checkout", nil).AssertStatus(http.StatusPaymentRequired).
		AssertInertia("Billing/CardDeclined").
		AssertProp("code", "insufficient_funds")

	// Debug mode keeps its page for server errors, which shows the cause.
	client.Get("/broken").AssertStatus(http.StatusInternalServerError).AssertSee("the disk is full").AssertDontSee(`data-page`)

	production := inertiaApp(t, inertiaOptions{
		cfg:        func(cfg *config.Config) { cfg.App.Debug = false },
		middleware: inertia.Middleware{ErrorPage: "Error"},
		routes:     routes,
	})
	production.Get("/broken").AssertStatus(http.StatusInternalServerError).
		AssertProp("error.message", "Server Error").
		AssertDontSee("the disk is full")

	// Without an error page, errors render as on other routes.
	inertiaApp(t, inertiaOptions{routes: routes}).Get("/forbidden").AssertForbidden().AssertDontSee(`data-page`)
}

func TestTheErrorPageKeepsSharedPropsNamedStatusAndMessage(t *testing.T) {
	share := func(*web.Request) (inertia.Props, error) {
		return inertia.Props{"status": "The page expired.", "message": "Welcome back"}, nil
	}
	client := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{ErrorPage: "Error", Share: share},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Fallback(func(*web.Request) *web.Response { return web.Abort(http.StatusNotFound) })
		},
	})

	visit(client).Get("/nowhere").AssertNotFound().AssertInertia("Error").
		AssertProp("status", "The page expired.").
		AssertProp("message", "Welcome back").
		AssertProp("error", map[string]any{"status": 404, "message": "Not Found"})
}

type cardDeclined struct{ code string }

func (cardDeclined) Error() string { return "Your card was declined." }

func (e cardDeclined) Respond(*web.Request) *web.Response {
	return inertia.Render("Billing/CardDeclined", inertia.Props{"code": e.code}).WithStatus(http.StatusPaymentRequired)
}

func TestAPageOnARouteWithoutTheMiddlewareIsAServerError(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Config: laraveltest.Config(),
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) { route.Inertia("/", "Welcome") }},
	})

	client.Get("/").AssertStatus(http.StatusInternalServerError).AssertSee("add inertia.Middleware")
}

func TestAFullVisitNeedsARootView(t *testing.T) {
	client := laraveltest.New(t, laravel.Options{
		Config: laraveltest.Config(),
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(inertia.Middleware{Version: func(*web.Request) string { return "v1" }})
		},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) { route.Inertia("/", "Welcome") }},
	})

	client.Get("/").AssertStatus(http.StatusInternalServerError).AssertSee("there&#39;s no view named app: add resources/views/app.html")
	visit(client.Client).Get("/").AssertOK().AssertInertia("Welcome")
}

func TestHistoryEncryptionAndClearing(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/account", func(r *web.Request) *web.Response {
			inertia.EncryptHistory(r)
			return inertia.Render("Account", nil)
		})
		route.Post("/logout", func(r *web.Request) *web.Response {
			inertia.ClearHistory(r)
			return web.Redirect("/")
		})
		route.Inertia("/", "Welcome")
	}})
	client = client.WithoutRedirects()

	visit(client).Get("/account").AssertJSONPath("encryptHistory", true)
	client.Post("/logout", nil).AssertRedirect("/")
	visit(client).Get("/").AssertJSONPath("clearHistory", true)
	visit(client).Get("/").AssertOK().AssertDontSee("clearHistory")

	everywhere := inertiaApp(t, inertiaOptions{
		middleware: inertia.Middleware{EncryptHistory: true},
		routes: func(route *routing.Router, _ *config.Config) {
			route.Inertia("/", "Welcome")
			route.Get("/public", func(r *web.Request) *web.Response {
				inertia.EncryptHistory(r, false)
				return inertia.Render("Public", nil)
			})
		},
	})
	visit(everywhere).Get("/").AssertJSONPath("encryptHistory", true)
	visit(everywhere).Get("/public").AssertOK().AssertDontSee("encryptHistory")
}

func TestHistoryFlagsWaitForThePageThroughRedirects(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Post("/logout", func(r *web.Request) *web.Response {
			inertia.ClearHistory(r)
			return web.Redirect("/")
		})
		route.Post("/comments", func(r *web.Request) *web.Response {
			inertia.PreserveFragment(r)
			return web.Redirect("/")
		})
		// The home page sends a guest on to the login page, as
		// auth.Authenticate does.
		route.Get("/", func(*web.Request) *web.Response { return web.Redirect("/login") })
		route.Inertia("/login", "Login")
	}})
	client = client.WithoutRedirects()

	client.Post("/logout", nil).AssertRedirect("/")
	visit(client).Get("/").AssertRedirect("/login")
	visit(client).Get("/login").AssertJSONPath("clearHistory", true)
	visit(client).Get("/login").AssertOK().AssertDontSee("clearHistory")

	client.Post("/comments", nil).AssertRedirect("/")
	visit(client).Get("/").AssertRedirect("/login")
	visit(client).Get("/login").AssertJSONPath("preserveFragment", true)
	visit(client).Get("/login").AssertOK().AssertDontSee("preserveFragment")
}

func TestServerSideRenderingFillsTheRootView(t *testing.T) {
	var received string
	ssr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		received = r.URL.Path + " " + string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":["<title inertia>Welcome</title>","<meta name=\"x\">"],"body":"<div id=\"app\" data-server-rendered=\"true\">Hi</div>"}`))
	}))
	t.Cleanup(ssr.Close)

	enable := func(url string) func(*config.Config) {
		return func(cfg *config.Config) {
			cfg.Inertia.SSR = true
			cfg.Inertia.SSRURL = url
		}
	}
	routes := func(route *routing.Router, _ *config.Config) { route.Inertia("/", "Welcome") }

	inertiaApp(t, inertiaOptions{cfg: enable(ssr.URL), routes: routes}).Get("/").AssertOK().
		AssertSee("<head><title data-inertia=\"title\">Laravel</title>\n<title inertia>Welcome</title>\n<meta name=\"x\"></head>").
		AssertSee(`<body><div id="app" data-server-rendered="true">Hi</div></body>`)
	if !strings.HasPrefix(received, `/render {"component":"Welcome"`) {
		t.Errorf("the SSR server received %q", received)
	}

	// Vite's development server answers null while it warms up, which
	// leaves the page to the browser without a report.
	warming := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`null`))
	}))
	t.Cleanup(warming.Close)
	var reported error
	hooks := web.Errors{Report: func(_ context.Context, err error) { reported = err }}
	inertiaApp(t, inertiaOptions{cfg: enable(warming.URL), routes: routes, errors: hooks}).Get("/").AssertOK().
		AssertInertia("Welcome")
	if reported != nil {
		t.Errorf("a warming SSR server was reported: %v", reported)
	}

	// An SSR server that is down or misnamed leaves the page to the browser,
	// and the failure is reported.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	for _, url := range []string{down.URL, "127.0.0.1:13714"} {
		var reported error
		hooks := web.Errors{Report: func(_ context.Context, err error) { reported = err }}
		inertiaApp(t, inertiaOptions{cfg: enable(url), routes: routes, errors: hooks}).Get("/").AssertOK().
			AssertSee(`<script data-page="app" type="application/json">{"component":"Welcome"`).
			AssertInertia("Welcome")
		if reported == nil || !strings.Contains(reported.Error(), "server-side rendering at "+url) {
			t.Errorf("for the SSR server at %s, the report was %v", url, reported)
		}
	}
}

type orderUpdated struct{ ID int64 }

func (e orderUpdated) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.ID)), broadcast.Public("orders")}
}

func (orderUpdated) BroadcastAs() string { return "order.updated" }

type parcelShipped struct{ ID int64 }

func (e parcelShipped) BroadcastOn() []broadcast.Channel {
	return []broadcast.Channel{broadcast.Private(fmt.Sprintf("orders.%d", e.ID))}
}

type nowhere struct{}

func (nowhere) BroadcastOn() []broadcast.Channel { return nil }

func TestALivePropTellsTheClientWhichBroadcastsReloadIt(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/orders/42", func(r *web.Request) *web.Response {
			return inertia.Render("Orders/Show", inertia.Props{
				"order": inertia.Optional(func(context.Context) (any, error) { return "shipped", nil }).
					Live(orderUpdated{ID: 42}).Live(parcelShipped{ID: 42}, orderUpdated{ID: 42}),
				"orders":   inertia.Defer(func(context.Context) (any, error) { return 3, nil }).LiveOn(broadcast.Presence("warehouse"), parcelShipped{}).Throttle(5 * time.Second),
				"count":    inertia.Live(1, parcelShipped{ID: 42}),
				"customer": "Taylor",
			})
		})
	}})

	page := client.Get("/orders/42").AssertOK().AssertPropMissing("order").AssertProp("count", 1).
		AssertSee(`"liveProps":{` +
			`"count":{"listeners":[{"channel":{"name":"orders.42","type":"private"},"events":["parcelShipped"]}]},` +
			`"order":{"listeners":[{"channel":{"name":"orders.42","type":"private"},"events":["order.updated","parcelShipped"]},{"channel":{"name":"orders","type":"public"},"events":["order.updated"]}]},` +
			`"orders":{"listeners":[{"channel":{"name":"warehouse","type":"presence"},"events":["parcelShipped"]}],"throttle":5000}}`)

	// The reload a broadcast makes describes only the props it reloads.
	page.ReloadOnly("order").AssertProp("order", "shipped").AssertPropMissing("count").
		AssertJSONPath("liveProps", map[string]any{"order": map[string]any{"listeners": []any{
			map[string]any{"channel": map[string]any{"name": "orders.42", "type": "private"}, "events": []any{"order.updated", "parcelShipped"}},
			map[string]any{"channel": map[string]any{"name": "orders", "type": "public"}, "events": []any{"order.updated"}},
		}}})
	page.ReloadOnly("customer").AssertDontSee(`"liveProps"`)
}

func TestALivePropTheClientCantFollowFailsThePage(t *testing.T) {
	for name, prop := range map[string]*inertia.Prop{
		"an event without channels": inertia.Live(1, nowhere{}),
		"merging":                   inertia.Merge([]int{1}).Live(parcelShipped{ID: 1}),
		"no events":                 inertia.Live(1),
		"a throttle alone":          inertia.Always(1).Throttle(time.Second),
		"an invalid channel":        inertia.Always(1).LiveOn(broadcast.Private("orders 42"), parcelShipped{}),
	} {
		client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
			route.Get("/orders", func(r *web.Request) *web.Response {
				return inertia.Render("Orders/Index", inertia.Props{"orders": prop})
			})
		}})

		res := client.Get("/orders").AssertStatus(http.StatusInternalServerError)
		if !strings.Contains(res.Body, "orders") || !strings.Contains(res.Body, "live") {
			t.Errorf("a live prop with %s fails with %q", name, res.Body)
		}
	}
}

func TestPropsTakeFunctionsThatReturnAnyType(t *testing.T) {
	var runs atomic.Int32
	plans := func(context.Context) ([]string, error) {
		runs.Add(1)
		return []string{"pro"}, nil
	}
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/billing", func(r *web.Request) *web.Response {
			return inertia.Render("Billing", inertia.Props{
				"plans":    inertia.Once(plans).As("billing.plans"),
				"invoices": inertia.Merge(func(context.Context) ([]int, error) { return []int{7}, nil }),
				"total":    func(context.Context) (int, error) { return 42, nil },
			})
		})
	}})

	client.Get("/billing").AssertOK().
		AssertProp("plans", []string{"pro"}).
		AssertProp("invoices", []int{7}).
		AssertProp("total", 42)

	// A client that keeps the plans doesn't make the function run.
	visit(client).WithHeader("X-Inertia-Except-Once-Props", "billing.plans").Get("/billing").AssertPropMissing("plans")
	if got := runs.Load(); got != 1 {
		t.Errorf("the plans function ran %d times, want once", got)
	}
}

type slugged struct {
	Slug string `json:"slug"`
}

func (f *slugged) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Slug, rule.Min(5), rule.StartsWith("post-")))
}

func TestAllErrorsSendsEveryMessageOfAField(t *testing.T) {
	for _, all := range []bool{false, true} {
		client := inertiaApp(t, inertiaOptions{
			middleware: inertia.Middleware{AllErrors: all},
			routes: func(route *routing.Router, _ *config.Config) {
				route.Inertia("/posts/create", "Posts/Create")
				route.Post("/posts", func(r *web.Request) *web.Response {
					if _, err := r.Validate[slugged](); err != nil {
						return web.Fail(err)
					}
					return web.Redirect("/posts")
				})
			},
		}).WithoutRedirects()

		visit(client).WithHeader("Referer", "http://example.com/posts/create").
			Post("/posts", url.Values{"slug": {"go"}}).AssertRedirect("/posts/create")

		min, prefix := "The slug field must be at least 5 characters.", "The slug field must start with one of the following: post-."
		want := map[string]any{"slug": min}
		if all {
			want = map[string]any{"slug": []string{min, prefix}}
		}
		visit(client).Get("/posts/create").AssertProp("errors", want)
	}
}

func TestPreservedBigIntegersReachTheClientAsBigIntMarkers(t *testing.T) {
	props := func(r *web.Request) *web.Response {
		inertia.Flash(r, "created", uint64(18446744073709551615))
		return inertia.Render("Orders/Show", inertia.Props{
			"order": map[string]any{
				"id":     int64(9007199254740993),
				"safe":   int64(9007199254740991),
				"lowest": int64(-9007199254740992),
				"total":  1e300,
				"label":  "12345678901234567890",
			},
		})
	}
	routes := func(route *routing.Router, _ *config.Config) {
		route.Get("/orders", props)
		route.Get("/one", func(r *web.Request) *web.Response {
			inertia.PreserveBigIntegers(r)
			return inertia.Render("One", inertia.Props{"id": int64(9007199254740993)})
		})
		route.Get("/plain", func(r *web.Request) *web.Response {
			inertia.PreserveBigIntegers(r, false)
			return inertia.Render("Plain", inertia.Props{"id": int64(9007199254740993)})
		})
	}

	global := visit(inertiaApp(t, inertiaOptions{middleware: inertia.Middleware{PreserveBigIntegers: true}, routes: routes}))
	res := global.
		Get("/orders").AssertOK().
		AssertJSONPath("preserveBigIntegers", true).
		AssertJSONPath("props.order", map[string]any{
			"id":     map[string]any{"$bigint": "9007199254740993"},
			"safe":   9007199254740991,
			"lowest": map[string]any{"$bigint": "-9007199254740992"},
			"total":  1e300,
			"label":  "12345678901234567890",
		}).
		AssertJSONPath("flash.created", map[string]any{"$bigint": "18446744073709551615"}).
		AssertProp("order.id", int64(9007199254740993)).
		AssertProp("order.lowest", int64(-9007199254740992)).
		AssertFlash("created", uint64(18446744073709551615))
	if got := res.Prop[int64]("order.id"); got != 9007199254740993 {
		t.Errorf("Prop[int64](order.id) = %d, want 9007199254740993", got)
	}
	if strings.Contains(res.Body, `"version":{"$bigint"`) {
		t.Errorf("the page's metadata was rewritten: %s", res.Body)
	}
	global.Get("/plain").AssertOK().AssertDontSee("preserveBigIntegers").AssertDontSee("$bigint")

	// A full visit embeds the markers in the root view's script.
	inertiaApp(t, inertiaOptions{middleware: inertia.Middleware{PreserveBigIntegers: true}, routes: routes}).Get("/orders").AssertOK().
		AssertSee(`"id":{"$bigint":"9007199254740993"}`).
		AssertProp("order.id", int64(9007199254740993))

	plain := visit(inertiaApp(t, inertiaOptions{routes: routes}))
	plain.Get("/orders").AssertOK().AssertDontSee("preserveBigIntegers").AssertDontSee("$bigint")
	plain.Get("/one").AssertOK().
		AssertJSONPath("props.id", map[string]any{"$bigint": "9007199254740993"}).
		AssertProp("id", int64(9007199254740993))
}

func TestTheRootViewReceivesThePageAndMountsInTheRootID(t *testing.T) {
	ssr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"head":[],"body":"<div id=\"root\" data-server-rendered=\"true\">Hi</div>"}`))
	}))
	t.Cleanup(ssr.Close)

	routes := func(route *routing.Router, _ *config.Config) {
		route.Get("/users/{user}", func(r *web.Request) *web.Response {
			return inertia.Render("Users/Show", inertia.Props{"user": map[string]any{"name": "Taylor"}})
		})
		route.Get("/map", func(r *web.Request) *web.Response {
			inertia.WithoutSSR(r)
			return inertia.Render("Map", nil)
		})
	}

	client := inertiaApp(t, inertiaOptions{middleware: inertia.Middleware{RootView: "described", RootID: "root"}, routes: routes})
	client.Get("/users/7?tab=posts").AssertOK().
		AssertSee(`<p>Users/Show at /users/7?tab=posts, version v1, for Taylor, rendered on the server: false</p>`).
		AssertSee(`<script data-page="root" type="application/json">{"component":"Users/Show"`).
		AssertSee(`<div id="root"></div>`)

	ssrClient := inertiaApp(t, inertiaOptions{
		cfg: func(cfg *config.Config) {
			cfg.Inertia.SSR = true
			cfg.Inertia.SSRURL = ssr.URL
		},
		middleware: inertia.Middleware{RootView: "described", RootID: "root"},
		routes:     routes,
	})
	ssrClient.Get("/users/7").AssertOK().
		AssertSee(`rendered on the server: true</p>`).
		AssertSee(`<div id="root" data-server-rendered="true">Hi</div>`)

	// A page that opts out of server-side rendering renders in the browser.
	ssrClient.Get("/map").AssertOK().
		AssertSee(`rendered on the server: false</p>`).
		AssertSee(`<script data-page="root" type="application/json">{"component":"Map"`)
}

func TestAScrollPropMergesTheItemsAtItsWrapper(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/users", func(r *web.Request) *web.Response {
			return inertia.Render("Users/Index", inertia.Props{
				"users": inertia.Scroll(feed{Items: []string{"Taylor"}}).Wrapper("items"),
			})
		})
	}})

	visit(client).Get("/users").AssertOK().
		AssertProp("users.items", []string{"Taylor"}).
		AssertJSONPath("mergeProps", []string{"users.items"})
	visit(client).WithHeader("X-Inertia-Infinite-Scroll-Merge-Intent", "prepend").Get("/users").
		AssertJSONPath("prependProps", []string{"users.items"})
}

// feed is a page of items that keeps them under items rather than data.
type feed struct {
	Items []string `json:"items"`
}

func (feed) ScrollMetadata() pagination.ScrollMetadata {
	return pagination.ScrollMetadata{PageName: "cursor", NextPage: "abc"}
}

type PostAuthor struct {
	Author string
}

// postStats is unexported, as a page's shared props often are, and its
// fields are props as encoding/json promotes them.
type postStats struct {
	Views int `json:"views"`
}

type showPostPage struct {
	PostAuthor
	postStats
	Title    string `json:"title"`
	Draft    bool   `json:"draft,omitzero"`
	Comments any    `json:"comments"`
	Ignored  string `json:"-"`
}

func (showPostPage) Component() string { return "Posts/Show" }

func TestRenderMergesPropsAndRenderPageReadsAStruct(t *testing.T) {
	client := inertiaApp(t, inertiaOptions{routes: func(route *routing.Router, _ *config.Config) {
		route.Get("/dashboard", func(*web.Request) *web.Response {
			return inertia.Render("Dashboard", inertia.Props{"a": 1}, inertia.Props{"b": 2})
		})
		route.Get("/posts/1", func(*web.Request) *web.Response {
			return inertia.RenderPage(&showPostPage{
				PostAuthor: PostAuthor{Author: "Taylor"},
				postStats:  postStats{Views: 3},
				Title:      "Hello",
				Comments:   inertia.Optional(func(context.Context) (any, error) { return []string{"nice"}, nil }),
				Ignored:    "secret",
			})
		})
	}})

	v := visit(client)
	v.Get("/dashboard").AssertOK().
		AssertProp("a", 1).
		AssertProp("b", 2)

	v.Get("/posts/1").AssertOK().
		AssertJSONPath("component", "Posts/Show").
		AssertProp("title", "Hello").
		AssertProp("Author", "Taylor").
		AssertProp("views", 3).
		AssertPropMissing("draft").
		AssertPropMissing("comments").
		AssertPropMissing("Ignored")

	v.WithHeader("X-Inertia-Partial-Component", "Posts/Show").
		WithHeader("X-Inertia-Partial-Data", "comments").
		Get("/posts/1").AssertOK().
		AssertProp("comments", []string{"nice"})
}

func TestOncePropsRefreshConditionallyAndExpireAfterADuration(t *testing.T) {
	now := time.Date(2026, time.December, 2, 10, 0, 0, 0, time.UTC)
	fixed := now.Add(2 * time.Hour)

	client := laraveltest.New(t, laravel.Options{
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(inertia.Middleware{})
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/plans", func(r *web.Request) *web.Response {
					return inertia.Render("Plans", inertia.Props{
						"plans":  inertia.Once([]string{"pro"}).Fresh(r.URL.Query().Get("refresh") == "1").For(24 * time.Hour),
						"always": inertia.Once([]string{"v2"}).Fresh(),
						"plain":  inertia.Lazy(func(context.Context) (string, error) { return "ok", nil }).Fresh(false),
						"until":  inertia.Once("a").For(time.Hour).Until(fixed),
						"for":    inertia.Once("b").Until(fixed).For(30 * time.Minute),
					})
				})
			},
		},
	})
	client.TravelTo(now)

	v := client.WithHeader("X-Inertia", "true")
	v.Get("/plans").AssertOK().
		AssertProp("plans", []string{"pro"}).
		AssertProp("plain", "ok").
		AssertJSONPath("onceProps.plans.expiresAt", now.Add(24*time.Hour).UnixMilli()).
		AssertJSONPath("onceProps.until.expiresAt", fixed.UnixMilli()).
		AssertJSONPath("onceProps.for.expiresAt", now.Add(30*time.Minute).UnixMilli()).
		AssertJSONMissingPath("onceProps.plain")

	cached := v.WithHeader("X-Inertia-Except-Once-Props", "plans,always")
	cached.Get("/plans").AssertOK().
		AssertPropMissing("plans").
		AssertProp("always", []string{"v2"})
	cached.Get("/plans?refresh=1").AssertOK().
		AssertProp("plans", []string{"pro"})
}

func TestShareAddsPerRequestSharedProps(t *testing.T) {
	tenantMiddleware := web.MiddlewareFunc(func(r *web.Request, next web.Next) *web.Response {
		inertia.Share(r, "tenant", "acme")
		inertia.Share(r, "auth.can", []string{"edit"})
		return next(r)
	})

	client := laraveltest.New(t, laravel.Options{
		Views:     testviews.Files,
		ViewFuncs: testviews.Funcs,
		Middleware: func(m *laravel.Middleware, _ *config.Config) {
			m.Web.Append(inertia.Middleware{
				ErrorPage: "Error",
				Share: func(*web.Request) (inertia.Props, error) {
					return inertia.Props{
						"auth": inertia.Func(func(context.Context) (any, error) {
							return inertia.Props{"user": "Taylor"}, nil
						}),
					}, nil
				},
			})
		},
		Routes: laravel.Routes{
			Web: func(route *routing.Router, _ *config.Config) {
				route.Inertia("/home", "Home")
				route.Middleware(tenantMiddleware).Group(func(route *routing.Router) {
					route.Inertia("/billing", "Billing")
					route.Get("/override", func(*web.Request) *web.Response {
						return inertia.Render("Billing", inertia.Props{"tenant": "custom"})
					})
					route.Get("/forbidden", func(*web.Request) *web.Response {
						return web.Abort(http.StatusForbidden)
					})
				})
				route.Get("/head-clash", func(r *web.Request) *web.Response {
					var panicked any
					func() {
						defer func() { panicked = recover() }()
						inertia.Share(r, "head", "nope")
					}()
					var nested any
					func() {
						defer func() { nested = recover() }()
						inertia.Share(r, "head.title", "nope")
					}()
					return web.JSON(map[string]any{"head": fmt.Sprint(panicked), "nested": fmt.Sprint(nested)})
				})
			},
			API: func(route *routing.Router, _ *config.Config) {
				route.Get("/no-inertia", func(r *web.Request) *web.Response {
					var panicked any
					func() {
						defer func() { panicked = recover() }()
						inertia.Share(r, "tenant", "acme")
					}()
					return web.Text(fmt.Sprint(panicked))
				})
			},
		},
	})

	v := client.WithHeader("X-Inertia", "true")
	v.Get("/billing").AssertOK().
		AssertProp("tenant", "acme").
		AssertProp("auth", map[string]any{"user": "Taylor", "can": []string{"edit"}}).
		AssertJSONPath("sharedProps", []string{"auth", "errors", "head", "tenant"})

	v.Get("/home").AssertOK().
		AssertPropMissing("tenant").
		AssertProp("auth", map[string]any{"user": "Taylor"})

	v.Get("/override").AssertOK().
		AssertProp("tenant", "custom")

	v.Get("/forbidden").AssertForbidden().
		AssertInertia("Error").
		AssertProp("tenant", "acme")

	client.Get("/head-clash").AssertOK().
		AssertSee(`inertia.Share: the shared prop \"head\" would replace the page's head`).
		AssertSee(`inertia.Share: the shared prop \"head.title\" would replace the page's head`)

	client.Get("/api/no-inertia").AssertOK().
		AssertSee("inertia.Share: GET /api/no-inertia has no Inertia")
}
