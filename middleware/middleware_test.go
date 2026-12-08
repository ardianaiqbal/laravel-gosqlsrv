package middleware_test

import (
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"

	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/internal/scope"
	"go.laravel.com/routing"
	"go.laravel.com/urls"
	"go.laravel.com/web"
	"go.laravel.com/webtest"
)

var testKey = "base64:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("\x01", 32)))

// settings returns the default configuration with an application key, in
// the testing environment.
func settings() *config.Config {
	cfg := config.Default()
	cfg.App.Key = testKey
	cfg.App.Env = config.Testing

	return cfg
}

type testScope struct {
	cfg       *config.Config
	logger    *slog.Logger
	encrypter *crypt.Encrypter
	cipherErr error
	urls      *urls.Generator
	clock     *scope.Clock
}

func (s testScope) Config() *config.Config               { return s.cfg }
func (s testScope) Logger() *slog.Logger                 { return s.logger }
func (s testScope) Encrypter() (*crypt.Encrypter, error) { return s.encrypter, s.cipherErr }
func (s testScope) URLs() *urls.Generator                { return s.urls }
func (s testScope) Clock() *scope.Clock                  { return s.clock }

// newKernel returns a web.Kernel wired with a minimal test scope providing
// config, encryption, and URL generation.
func newKernel(cfg *config.Config, handler web.Handler, routes func(name string) (urls.NamedRoute, bool)) *web.Kernel {
	if cfg == nil {
		cfg = config.Default()
	}
	logger := slog.New(slog.DiscardHandler)
	encrypter, encrypterErr := crypt.New(cfg.App.Key, cfg.App.Cipher, cfg.App.PreviousKeys...)
	generator := &urls.Generator{
		Root:         cfg.App.URL,
		Key:          cfg.App.Key,
		PreviousKeys: cfg.App.PreviousKeys,
		Ignore:       cfg.App.SignedURLIgnore,
		Lookup:       routes,
	}

	clock := &scope.Clock{}

	return &web.Kernel{
		Config:  cfg,
		Handler: handler,
		Logger:  logger,
		Scope: func(r *web.Request) context.Context {
			return scope.With(r.Context(), testScope{
				cfg:       cfg,
				logger:    logger,
				encrypter: encrypter,
				cipherErr: encrypterErr,
				urls:      generator.WithRoot(r.Root()),
				clock:     clock,
			})
		},
	}
}

// serve returns a client for the routes that register adds, in an
// application configured by cfg. The global middleware runs before routing.
func serve(t *testing.T, cfg *config.Config, register func(route *routing.Router), global ...web.Middleware) *webtest.Client {
	t.Helper()

	router := routing.New()
	register(router)
	handler, err := router.Handler()
	if err != nil {
		t.Fatal(err)
	}

	return webtest.New(t, newKernel(cfg, handler.Through(global...), router.Lookup))
}

func text(body string) web.Handler {
	return func(*web.Request) *web.Response {
		return web.Text(body)
	}
}
