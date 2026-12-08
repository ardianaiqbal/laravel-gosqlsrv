package urls

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/crypt"
)

var (
	// ErrInvalidSignature reports that a URL's signature is missing, malformed,
	// or does not match the URL.
	ErrInvalidSignature = errors.New("urls: invalid signature")
	// ErrExpired reports that a signed URL has a valid signature but is past
	// its expiration time.
	ErrExpired = errors.New("urls: signed URL has expired")
)

// SignedRoute builds a signed URL for the named route, accepting parameters
// the same way as [Generator.Route]:
//
//	link, err := g.SignedRoute("unsubscribe", "user", user.ID)
//
// The [go.laravel.com/middleware.ValidateSignature] middleware rejects the URL
// if any part of it changes. SignedRoute returns [crypt.ErrMissingKey] if
// g.Key is empty, an error if any parameter is named "signature" or "expires",
// or any error returned by [Generator.Route].
func (g *Generator) SignedRoute(name string, params ...any) (string, error) {
	return g.signedRoute(name, params, Params{})
}

// TemporarySignedRoute builds a signed URL for the named route that expires
// after lifetime:
//
//	link, err := g.TemporarySignedRoute("invitations.accept", 7*24*time.Hour, "event", event.ID)
//
// It returns the same errors as [Generator.SignedRoute].
func (g *Generator) TemporarySignedRoute(name string, lifetime time.Duration, params ...any) (string, error) {
	return g.TemporarySignedRouteUntil(name, g.time().Add(lifetime), params...)
}

// TemporarySignedRouteUntil builds a signed URL for the named route that
// expires at expires, such as when an invoice falls due:
//
//	link, err := g.TemporarySignedRouteUntil("invoices.pay", invoice.DueAt, "invoice", invoice.ID)
//
// It returns the same errors as [Generator.SignedRoute].
func (g *Generator) TemporarySignedRouteUntil(name string, expires time.Time, params ...any) (string, error) {
	return g.signedRoute(name, params, Params{"expires": expires.Unix()})
}

// TemporarySignedURL builds a signed URL for path and query that expires after
// lifetime. Pass path already URL-escaped, as an incoming request sends it:
//
//	link, err := g.TemporarySignedURL("/downloads/report%201.pdf", time.Hour, nil)
//
// Existing query parameters and any fragment in path are preserved, with query
// merged on top before signing. It returns [crypt.ErrMissingKey] if g.Key is
// empty, or an error if path is malformed or if path's query or query contains
// the reserved "signature" or "expires" keys.
func (g *Generator) TemporarySignedURL(path string, lifetime time.Duration, query url.Values) (string, error) {
	return g.TemporarySignedURLUntil(path, g.time().Add(lifetime), query)
}

// TemporarySignedURLUntil builds a signed URL for path and query that expires
// at expires. See [Generator.TemporarySignedURL] for path escaping, query and
// fragment handling, and error conditions.
func (g *Generator) TemporarySignedURLUntil(path string, expires time.Time, query url.Values) (string, error) {
	if g.Key == "" {
		return "", crypt.ErrMissingKey
	}
	if err := reserved(query); err != nil {
		return "", fmt.Errorf("urls: %w", err)
	}
	parsed, err := url.Parse("/" + strings.TrimLeft(path, "/"))
	if err != nil {
		return "", fmt.Errorf("urls: %w", err)
	}
	existing, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return "", fmt.Errorf("urls: %w", err)
	}
	if err := reserved(existing); err != nil {
		return "", fmt.Errorf("urls: %w", err)
	}

	values := url.Values{}
	maps.Copy(values, existing)
	maps.Copy(values, query)
	values.Set("expires", strconv.FormatInt(expires.Unix(), 10))

	signed := g.sign(join(g.Root, parsed.EscapedPath()) + "?" + values.Encode())
	if fragment := parsed.EscapedFragment(); fragment != "" {
		signed += "#" + fragment
	}

	return signed, nil
}

// signedRoute signs the URL to a named route with params and the signed
// URL's own parameters.
func (g *Generator) signedRoute(name string, given []any, signed Params) (string, error) {
	if g.Key == "" {
		return "", crypt.ErrMissingKey
	}
	params, err := paramsOf(given)
	if err == nil {
		err = reserved(params)
	}
	if err != nil {
		return "", fmt.Errorf("urls: route %q: %w", name, err)
	}
	maps.Copy(signed, params)

	link, err := g.route(name, signed)
	if err != nil {
		return "", err
	}

	return g.sign(link), nil
}

// reserved reports a parameter that a signed URL keeps for itself.
func reserved[V any](params map[string]V) error {
	for _, name := range []string{"signature", "expires"} {
		if _, ok := params[name]; ok {
			return fmt.Errorf("%q is reserved in signed URLs, so rename the parameter", name)
		}
	}

	return nil
}

// sign returns link with its signature added to its query string.
func (g *Generator) sign(link string) string {
	separator := "?"
	if strings.Contains(link, "?") {
		separator = "&"
	}

	return link + separator + "signature=" + hex.EncodeToString(mac(g.Key, link))
}

// Verify checks the HMAC signature and optional expiration timestamp of link
// using its escaped path and raw query string. Query parameters listed in
// ignore or g.Ignore are excluded from signature verification. Verify returns
// [crypt.ErrMissingKey] if g.Key is empty, [ErrInvalidSignature] if the
// signature is missing or invalid, or [ErrExpired] if the signature is valid
// but the URL has expired.
func (g *Generator) Verify(link *url.URL, ignore ...string) error {
	if g.Key == "" {
		return crypt.ErrMissingKey
	}

	var signatures, expiries, kept []string
	for pair := range strings.SplitSeq(link.RawQuery, "&") {
		name, value, _ := strings.Cut(pair, "=")
		switch {
		case name == "signature":
			signatures = append(signatures, value)
		case name == "expires":
			expiries = append(expiries, value)
			kept = append(kept, pair)
		case pair == "" || slices.Contains(g.Ignore, name) || slices.Contains(ignore, name):
		default:
			kept = append(kept, pair)
		}
	}
	if len(signatures) != 1 || len(expiries) > 1 {
		return ErrInvalidSignature
	}

	signed := join(g.Root, link.EscapedPath())
	if len(kept) > 0 {
		signed += "?" + strings.Join(kept, "&")
	}

	given, err := hex.DecodeString(signatures[0])
	if err != nil {
		return ErrInvalidSignature
	}
	// Every key is checked, so the time taken doesn't say which matched.
	valid := hmac.Equal(given, mac(g.Key, signed))
	for _, key := range g.PreviousKeys {
		if hmac.Equal(given, mac(key, signed)) {
			valid = true
		}
	}
	if !valid {
		return ErrInvalidSignature
	}

	if len(expiries) == 1 {
		at, err := strconv.ParseInt(expiries[0], 10, 64)
		if err != nil {
			return ErrInvalidSignature
		}
		if g.time().Unix() > at {
			return ErrExpired
		}
	}

	return nil
}

func (g *Generator) time() time.Time {
	if g.Now != nil {
		return g.Now()
	}

	return time.Now()
}

func mac(key, link string) []byte {
	hash := hmac.New(sha256.New, []byte(key))
	hash.Write([]byte(link))

	return hash.Sum(nil)
}
