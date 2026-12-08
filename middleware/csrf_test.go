package middleware_test

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/cookie"
	"go.laravel.com/middleware"
	"go.laravel.com/routing"
	"go.laravel.com/session"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

// serveCSRF returns a client for an application with a form at /profile,
// behind the session and protect. Its requests come from another site, so only
// a token lets them through.
func serveCSRF(t *testing.T, protect middleware.ValidateCSRFToken) *webtest.Client {
	t.Helper()

	return serve(t, settings(), func(route *routing.Router) {
		saved := text("saved")
		route = route.Middleware(middleware.EncryptCookies{}, middleware.StartSession{}, protect)
		route.Get("/profile", saved)
		route.Post("/profile", saved)
		route.Post("/webhooks/stripe", saved)
		route.Handle("POST /uploads", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("uploaded " + r.FormValue("name")))
		}))
	}).WithHeader("Sec-Fetch-Site", "cross-site")
}

// csrfToken returns the token of the session that the client holds.
func csrfToken(client *webtest.Client) string {
	return client.Get("/profile").AssertOK().Request.Session().Token()
}

func TestRequestsThatChangeStateNeedTheSessionsToken(t *testing.T) {
	client := serveCSRF(t, middleware.ValidateCSRFToken{})
	token := csrfToken(client)

	failed := client.Post("/profile", nil).
		AssertForbidden().
		AssertHeader("X-CSRF-Error", "token-mismatch").
		AssertSee("CSRF token mismatch.")
	if !errors.Is(failed.Cause, middleware.ErrCSRFTokenMismatch) {
		t.Errorf("failed CSRF response cause was %v, want middleware.ErrCSRFTokenMismatch", failed.Cause)
	}
	client.PostJSON("/profile", nil).
		AssertForbidden().
		AssertHeader("X-CSRF-Error", "token-mismatch").
		AssertJSONPath("message", "CSRF token mismatch.")
	client.Post("/profile", url.Values{"_token": {"wrong"}}).AssertForbidden()
	client.WithHeader("X-CSRF-TOKEN", token+"x").Post("/profile", nil).AssertForbidden()

	client.Post("/profile", url.Values{"_token": {token}}).AssertOK().AssertSee("saved")
	client.Post("/profile?_token="+url.QueryEscape(token), nil).AssertForbidden()
	client.PostJSON("/profile", map[string]string{"_token": token}).AssertOK()
	client.WithHeader("X-CSRF-TOKEN", token).Post("/profile", nil).AssertOK()
}

func TestProtectLeavesAStandardHandlersBodyUnread(t *testing.T) {
	client := serveCSRF(t, middleware.ValidateCSRFToken{})
	token := csrfToken(client)
	upload := func(fields map[string]string) *http.Request {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		for name, value := range fields {
			form.WriteField(name, value)
		}
		form.Close()
		request := httptest.NewRequest(http.MethodPost, "/uploads", &body)
		request.Header.Set("Content-Type", form.FormDataContentType())

		return request
	}

	client.WithHeader("X-CSRF-TOKEN", token).Do(upload(map[string]string{"name": "avatar.png"})).
		AssertOK().
		AssertSee("uploaded avatar.png")
	client.Do(upload(map[string]string{"name": "avatar.png", "_token": token})).AssertForbidden()
}

func TestTheTokenCookieIsReadableByJavaScriptAndAcceptedBackEncrypted(t *testing.T) {
	client := serveCSRF(t, middleware.ValidateCSRFToken{})
	res := client.Get("/profile")
	token := res.Request.Session().Token()

	sent := res.AssertCookie("XSRF-TOKEN", token).Cookie("XSRF-TOKEN")
	if sent.HttpOnly || sent.MaxAge != 120*60 {
		t.Errorf("XSRF-TOKEN was sent with HttpOnly %t and Max-Age %d, want false and the session's two hours", sent.HttpOnly, sent.MaxAge)
	}

	var encrypted string
	for _, header := range res.Header.Values("Set-Cookie") {
		if c, err := http.ParseSetCookie(header); err == nil && c.Name == "XSRF-TOKEN" {
			encrypted = cookie.Unescape(c.Value)
		}
	}

	client.WithHeader("X-XSRF-TOKEN", encrypted).Post("/profile", nil).AssertOK()
	client.WithHeader("X-XSRF-TOKEN", token).Post("/profile", nil).AssertForbidden()
}

func TestPlainXSRFCookieIsAcceptedWhenUnencrypted(t *testing.T) {
	saved := func(*web.Request) *web.Response { return web.Text("saved") }

	for _, test := range []struct {
		name  string
		key   string
		stack []web.Middleware
	}{
		{
			name: "excepted from EncryptCookies",
			key:  testKey,
			stack: []web.Middleware{
				middleware.EncryptCookies{Except: []string{"XSRF-TOKEN"}},
				middleware.StartSession{},
				middleware.ValidateCSRFToken{},
			},
		},
		{
			name: "without EncryptCookies",
			key:  "",
			stack: []web.Middleware{
				middleware.StartSession{Store: session.NewMemoryStore(time.Hour)},
				middleware.ValidateCSRFToken{},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := settings()
			cfg.App.Key = test.key
			client := serve(t, cfg, func(route *routing.Router) {
				route = route.Middleware(test.stack...)
				route.Get("/profile", saved)
				route.Post("/profile", saved)
			}).WithHeader("Sec-Fetch-Site", "cross-site")

			res := client.Get("/profile").AssertOK()
			token := res.Request.Session().Token()
			if got := sent(res, "XSRF-TOKEN"); got != token {
				t.Fatalf("Set-Cookie XSRF-TOKEN = %q, want plain token %q", got, token)
			}

			client.WithHeader("X-XSRF-TOKEN", token).Post("/profile", nil).AssertOK().AssertSee("saved")
			client.WithHeader("X-XSRF-TOKEN", "wrong").Post("/profile", nil).AssertForbidden()
		})
	}
}

func TestRequestsTheBrowserCallsSameOriginPass(t *testing.T) {
	for _, test := range []struct {
		site    string
		protect middleware.ValidateCSRFToken
		status  int
	}{
		{"same-origin", middleware.ValidateCSRFToken{}, http.StatusOK},
		{"same-site", middleware.ValidateCSRFToken{}, http.StatusForbidden},
		{"same-site", middleware.ValidateCSRFToken{AllowSameSite: true}, http.StatusOK},
		{"cross-site", middleware.ValidateCSRFToken{AllowSameSite: true}, http.StatusForbidden},
		{"none", middleware.ValidateCSRFToken{}, http.StatusForbidden},
	} {
		client := serveCSRF(t, test.protect).WithHeader("Sec-Fetch-Site", test.site)

		if res := client.Post("/profile", nil); res.Status != test.status {
			t.Errorf("Sec-Fetch-Site: %s with %+v was a %d, want %d", test.site, test.protect, res.Status, test.status)
		}
	}
}

func TestOriginOnlyIgnoresTokens(t *testing.T) {
	client := serveCSRF(t, middleware.ValidateCSRFToken{OriginOnly: true})
	res := client.Get("/profile").AssertCookieMissing("XSRF-TOKEN")

	failed := client.WithHeader("X-CSRF-TOKEN", res.Request.Session().Token()).Post("/profile", nil).
		AssertForbidden().
		AssertHeaderMissing("X-CSRF-Error").
		AssertSee("Origin mismatch.")
	if errors.Is(failed.Cause, middleware.ErrCSRFTokenMismatch) {
		t.Errorf("origin-only rejection matched ErrCSRFTokenMismatch")
	}
	client.WithHeader("Sec-Fetch-Site", "same-origin").Post("/profile", nil).AssertOK()
}

func TestExceptedPathsSkipTheCheck(t *testing.T) {
	client := serveCSRF(t, middleware.ValidateCSRFToken{Except: []string{"webhooks/*"}})

	client.Post("/webhooks/stripe", nil).AssertOK()
	client.Post("/profile", nil).AssertForbidden()
}

func TestProtectNeedsASession(t *testing.T) {
	cfg := config.Default()
	cfg.App.Debug = false
	client := serve(t, cfg, func(route *routing.Router) {
		route.Middleware(middleware.ValidateCSRFToken{}).Get("/", text("home"))
	})
	client.GetJSON("/").
		AssertStatus(http.StatusInternalServerError).
		AssertJSONPath("message", "Server Error").
		AssertReportedWhere(func(err error) bool { return strings.Contains(err.Error(), "StartSession") })
}
