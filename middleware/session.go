package middleware

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/crypt"
	"go.laravel.com/internal/scope"
	"go.laravel.com/session"
	"go.laravel.com/str"
	"go.laravel.com/web"
)

// StartSession loads the visitor's [session.Session] before the handler runs
// and persists it before the response is sent. Handlers access the session
// through [web.Request.Session].
type StartSession struct {
	// Store persists session payloads on the server. When Store is nil,
	// StartSession stores the entire session inside the session cookie, which
	// requires SESSION_DRIVER=cookie and [EncryptCookies] running outside
	// StartSession. With a non-nil Store, SESSION_DRIVER may be any driver.
	Store session.Store
}

// Handle loads the session from the cookie or Store, attaches it to r, calls
// next, ages flash data, saves the session, and attaches the session cookie to
// the response.
func (m StartSession) Handle(r *web.Request, next web.Next) *web.Response {
	cfg := config.From(r).Session

	driver, err := m.driver(r, cfg)
	if err != nil {
		return web.Fail(err)
	}

	var sent string
	if c, err := r.Cookie(cfg.Cookie); err == nil {
		sent = c.Value
	}

	s, err := driver.load(r, sent)
	if err != nil {
		return web.Fail(err)
	}
	r.SetSession(s)

	remember := r.Method == http.MethodGet && r.Route().URI != "" && !r.IsAJAX() && !r.IsPrefetch()
	url := r.FullURL()

	res := next(r)

	if remember {
		s.SetPreviousURL(url)
	}
	s.AgeFlash()

	value, err := driver.save(r, s)
	if err != nil {
		return web.Fail(err)
	}

	sessionCookie := lastingAsSession(cfg, cfg.Cookie, value)
	sessionCookie.HttpOnly = cfg.HTTPOnly

	return res.WithCookie(sessionCookie)
}

// lastingAsSession returns a cookie that the browser keeps as long as the
// session lasts: until the browser closes, or for the session's lifetime.
func lastingAsSession(cfg config.Session, name, value string) *http.Cookie {
	c := &http.Cookie{Name: name, Value: value}
	if !cfg.ExpireOnClose {
		c.MaxAge = int(cfg.Lifetime / time.Second)
	}

	return c
}

// A driver keeps sessions between requests, and the session cookie carries
// what it needs to find a session again.
type driver interface {
	// load returns the session that the cookie's value finds, or a new one.
	load(r *web.Request, value string) (*session.Session, error)
	// save keeps the session and returns the cookie's next value.
	save(r *web.Request, s *session.Session) (string, error)
}

func (m StartSession) driver(r *web.Request, cfg config.Session) (driver, error) {
	if m.Store == nil {
		switch encrypts, runs := encryptsCookie(r, cfg.Cookie); {
		case cfg.Driver != "cookie":
			return nil, fmt.Errorf("middleware: SESSION_DRIVER is %q, but this StartSession has no Store, so it would keep sessions in cookies: give it a Store, or keep the StartSession that the web middleware group starts with", cfg.Driver)
		case !runs:
			return nil, errors.New("middleware: the cookie session driver requires the EncryptCookies middleware")
		case !encrypts:
			return nil, fmt.Errorf("middleware: the cookie session driver requires the %s cookie to be encrypted: remove it from EncryptCookies.Except", cfg.Cookie)
		}

		return cookieDriver{}, nil
	}

	if !cfg.Encrypt {
		return &storeDriver{store: m.Store}, nil
	}
	encrypter, err := crypt.From(r)
	if err != nil {
		return nil, err
	}

	return &storeDriver{store: m.Store, encrypter: encrypter}, nil
}

// cookieDriver keeps the whole session in its cookie, which EncryptCookies
// encrypts so the visitor can neither read nor change it.
type cookieDriver struct{}

// cookiePayload is a session as the cookie driver keeps it. The browser
// decides how long it keeps the cookie, so the payload carries its expiry.
type cookiePayload struct {
	ID      string         `json:"id"`
	Session jsontext.Value `json:"session"`
	Expires int64          `json:"expires"`
}

func (cookieDriver) load(r *web.Request, value string) (*session.Session, error) {
	var payload cookiePayload
	if json.Unmarshal([]byte(value), &payload) != nil || payload.Expires <= scope.Now(r).Unix() {
		return session.New("", nil), nil
	}

	return session.New(payload.ID, payload.Session), nil
}

func (cookieDriver) save(r *web.Request, s *session.Session) (string, error) {
	payload, err := json.Marshal(cookiePayload{
		ID:      s.ID(),
		Session: s.Encode(),
		Expires: scope.Now(r).Add(config.From(r).Session.Lifetime).Unix(),
	})

	return string(payload), err
}

// storeDriver keeps sessions in a store, and the cookie carries the
// session's ID. Each request has its own.
type storeDriver struct {
	store session.Store
	// encrypter encrypts the payloads, or is nil when SESSION_ENCRYPT is off.
	encrypter *crypt.Encrypter
	// found is the ID of the session the store had when the request
	// started, or "" when it had none.
	found string
}

func (d *storeDriver) load(r *web.Request, id string) (*session.Session, error) {
	if !session.ValidID(id) {
		return session.New("", nil), nil
	}

	stored, err := d.store.Read(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if collector, ok := d.store.(session.GarbageCollector); ok && config.From(r).Session.Lottery.Draw(r) {
		if err := collector.CollectGarbage(r.Context()); err != nil {
			r.Report(err)
		}
	}

	// Never adopt an ID the store doesn't hold: a client-chosen, expired,
	// or destroyed ID gets a fresh server-generated session ID instead.
	if stored == nil {
		return session.New("", nil), nil
	}
	d.found = id

	if d.encrypter != nil {
		// A payload encrypted with a key the application no longer has
		// starts the session empty.
		decrypted, err := d.encrypter.DecryptString(string(stored))
		stored = []byte(decrypted)
		if err != nil {
			stored = nil
		}
	}

	return session.New(id, stored), nil
}

func (d *storeDriver) save(r *web.Request, s *session.Session) (string, error) {
	for _, id := range s.Destroyed() {
		if err := d.store.Destroy(r.Context(), id); err != nil {
			return "", err
		}
	}

	if userID := s.OthersDestroyed(); userID != "" {
		if sessions, ok := d.store.(session.UserSessions); ok {
			if err := sessions.DestroyOthers(r.Context(), userID, s.ID()); err != nil {
				return "", err
			}
		}
	}

	payload := s.Encode()
	if d.encrypter != nil {
		payload = []byte(d.encrypter.EncryptString(string(payload)))
	}

	write := session.Write{
		Existing:  d.found != "" && d.found == s.ID(),
		IP:        r.IP(),
		UserAgent: str.Take(r.UserAgent(), 500),
	}
	write.UserID, _ = s.Value[string](session.UserIDKey)

	return s.ID(), d.store.Write(r.Context(), s.ID(), payload, write)
}
