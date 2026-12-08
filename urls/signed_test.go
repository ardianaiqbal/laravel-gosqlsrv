package urls

import (
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"go.laravel.com/crypt"
)

// Laravel Classic signed this URL with this key, so both frameworks accept
// each other's links.
func TestSignedURLsMatchLaravelClassic(t *testing.T) {
	const signed = "http://localhost/invoices/1?expires=2000000000&signature=f3721b4dfac03380e99b29a5e9cf416e4d307bfcec9972cfbc5d55bb419cdb7f"

	g := generator()
	g.Now = func() time.Time { return time.Unix(2_000_000_000-3600, 0) }

	got, err := g.TemporarySignedRoute("invoices", time.Hour, Params{"invoice": 1})
	if err != nil || got != signed {
		t.Fatalf("TemporarySignedRoute = %q, %v, want %q", got, err, signed)
	}

	_, query, _ := strings.Cut(signed, "?")
	if err := g.Verify(at("/invoices/1", query)); err != nil {
		t.Errorf("Verify = %v", err)
	}

	// A link that expires at a time, rather than after a span, signs the
	// same way, whatever the time is now.
	g.Now = func() time.Time { return time.Unix(1_000_000_000, 0) }
	expires := time.Unix(2_000_000_000, 0)
	if got, err := g.TemporarySignedRouteUntil("invoices", expires, Params{"invoice": 1}); err != nil || got != signed {
		t.Errorf("TemporarySignedRouteUntil = %q, %v, want %q", got, err, signed)
	}
	if got, err := g.TemporarySignedURLUntil("/invoices/1", expires, nil); err != nil || got != signed {
		t.Errorf("TemporarySignedURLUntil = %q, %v, want %q", got, err, signed)
	}
}

func TestVerify(t *testing.T) {
	g := generator()
	signed, _ := g.TemporarySignedRoute("invoices", time.Hour, Params{"invoice": 1, "plan": "pro"})
	_, query, _ := strings.Cut(signed, "?")

	tests := []struct {
		name  string
		path  string
		query string
		want  error
	}{
		{"intact", "/invoices/1", query, nil},
		{"trailing slash", "/invoices/1/", query, nil},
		{"another path", "/invoices/2", query, ErrInvalidSignature},
		{"changed value", "/invoices/1", strings.Replace(query, "plan=pro", "plan=max", 1), ErrInvalidSignature},
		{"added parameter", "/invoices/1", "admin=1&" + query, ErrInvalidSignature},
		{"no signature", "/invoices/1", "plan=pro", ErrInvalidSignature},
		{"two signatures", "/invoices/1", query + "&signature=00", ErrInvalidSignature},
		{"two expiries", "/invoices/1", "expires=9999999999&" + query, ErrInvalidSignature},
	}

	for _, test := range tests {
		if err := g.Verify(at(test.path, test.query)); !errors.Is(err, test.want) {
			t.Errorf("%s: Verify = %v, want %v", test.name, err, test.want)
		}
	}

	g.Now = func() time.Time { return time.Unix(1_900_000_000, 0).Add(time.Hour + time.Second) }
	if err := g.Verify(at("/invoices/1", query)); !errors.Is(err, ErrExpired) {
		t.Errorf("past the expiry: Verify = %v, want ErrExpired", err)
	}
}

func TestVerifyIgnoresListedParametersButNeverTheExpiry(t *testing.T) {
	g := generator()
	g.Ignore = []string{"utm_source", "expires"}
	signed, _ := g.TemporarySignedRoute("invoices", time.Hour, Params{"invoice": 1})
	_, query, _ := strings.Cut(signed, "?")

	if err := g.Verify(at("/invoices/1", query+"&utm_source=mail")); err != nil {
		t.Errorf("an ignored parameter: Verify = %v", err)
	}

	if err := g.Verify(at("/invoices/1", query+"&ref=home")); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("an unlisted parameter: Verify = %v, want ErrInvalidSignature", err)
	}
	if err := g.Verify(at("/invoices/1", query+"&ref=home&utm_source=mail"), "ref"); err != nil {
		t.Errorf("a parameter ignored for this call: Verify = %v", err)
	}

	later := strings.Replace(query, "expires=1900003600", "expires=9999999999", 1)
	if err := g.Verify(at("/invoices/1", later)); !errors.Is(err, ErrInvalidSignature) {
		t.Errorf("a changed expiry: Verify = %v, want ErrInvalidSignature", err)
	}
}

func TestSignedURLsReserveTheirOwnParameters(t *testing.T) {
	g := generator()

	if _, err := g.SignedRoute("invoices", Params{"invoice": 1, "expires": "2026-12-01"}); err == nil || !strings.Contains(err.Error(), `"expires" is reserved`) {
		t.Errorf("SignedRoute with an expires parameter: err = %v", err)
	}
	if _, err := g.TemporarySignedRoute("invoices", time.Hour, Params{"invoice": 1, "expires": 0}); err == nil || !strings.Contains(err.Error(), `"expires" is reserved`) {
		t.Errorf("TemporarySignedRoute with an expires parameter: err = %v", err)
	}
	if _, err := g.SignedRoute("invoices", Params{"invoice": 1, "signature": "abc"}); err == nil || !strings.Contains(err.Error(), `"signature" is reserved`) {
		t.Errorf("SignedRoute with a signature parameter: err = %v", err)
	}
}

func TestSigningNeedsAKey(t *testing.T) {
	g := generator()
	g.Key = ""

	if _, err := g.SignedRoute("invoices", Params{"invoice": 1}); !errors.Is(err, crypt.ErrMissingKey) {
		t.Errorf("SignedRoute without a key: err = %v, want crypt.ErrMissingKey", err)
	}
}

func TestPreviousKeysVerifyButNeverSign(t *testing.T) {
	old := generator()
	signed, _ := old.SignedRoute("invoices", Params{"invoice": 1})
	_, query, _ := strings.Cut(signed, "?")

	rotated := generator()
	rotated.Key, rotated.PreviousKeys = "base64:bmV3", []string{old.Key}

	if err := rotated.Verify(at("/invoices/1", query)); err != nil {
		t.Errorf("a URL signed by the previous key: Verify = %v", err)
	}
	if resigned, _ := rotated.SignedRoute("invoices", Params{"invoice": 1}); resigned == signed {
		t.Error("the rotated generator signed with the previous key")
	}
}

func TestSignedRoutesVerifyOnTheirOwnHost(t *testing.T) {
	g := generator().WithRoot("https://localhost:8443")

	for _, test := range []struct {
		name   string
		params Params
		root   string
		path   string
	}{
		{"home", nil, "https://localhost:8443", "/"},
		{"tenant.home", Params{"account": "Acme"}, "https://ACME.example.com:8443", "/dashboard/"},
	} {
		link, err := g.SignedRoute(test.name, test.params)
		if err != nil {
			t.Fatal(err)
		}

		_, query, _ := strings.Cut(link, "?")
		if err := g.WithRoot(test.root).Verify(at(test.path, query)); err != nil {
			t.Errorf("Verify(%q) from %s = %v, want nil", link, test.root, err)
		}
	}
}

// at returns the URL a request for path and query arrives with.
func at(path, query string) *url.URL {
	return &url.URL{Path: path, RawQuery: query}
}

func TestTemporarySignedURLHandlesExistingQueryAndFragment(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		query    url.Values
		fragment string
		want     url.Values
	}{
		{
			name:  "existing query",
			path:  "/downloads/report%201.pdf?download=1",
			query: nil,
			want:  url.Values{"download": {"1"}},
		},
		{
			name:  "existing query merged with extra query",
			path:  "/files?download=1&tag=a&tag=b",
			query: url.Values{"format": {"pdf"}},
			want:  url.Values{"download": {"1"}, "tag": {"a", "b"}, "format": {"pdf"}},
		},
		{
			name:  "explicit query overrides path query",
			path:  "/files?format=csv",
			query: url.Values{"format": {"pdf"}},
			want:  url.Values{"format": {"pdf"}},
		},
		{
			name:     "fragment only",
			path:     "/downloads/report%201.pdf#page=2",
			query:    nil,
			fragment: "page=2",
			want:     url.Values{},
		},
		{
			name:     "query and fragment",
			path:     "/downloads/report%201.pdf?download=1#sec%201",
			query:    url.Values{"format": {"pdf"}},
			fragment: "sec%201",
			want:     url.Values{"download": {"1"}, "format": {"pdf"}},
		},
		{
			name:  "root query without leading slash",
			path:  "?page=2",
			query: nil,
			want:  url.Values{"page": {"2"}},
		},
		{
			name:     "root fragment without leading slash",
			path:     "#top",
			query:    nil,
			fragment: "top",
			want:     url.Values{},
		},
		{
			name:  "relative path with colon and escaped question mark",
			path:  "reports/q:1%3Fv2?download=1",
			query: nil,
			want:  url.Values{"download": {"1"}},
		},
		{
			name:     "escaped special characters and question mark in fragment",
			path:     "/downloads/a%2Bb%3F%231%202.pdf?download=1#a?b=1",
			query:    nil,
			fragment: "a?b=1",
			want:     url.Values{"download": {"1"}},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			g := generator()
			link, err := g.TemporarySignedURL(test.path, time.Hour, test.query)
			if err != nil {
				t.Fatalf("TemporarySignedURL = %v", err)
			}
			beforeFragment, _, _ := strings.Cut(link, "#")
			if strings.Count(beforeFragment, "?") != 1 {
				t.Fatalf("link %q has %d question marks before fragment, want 1", link, strings.Count(beforeFragment, "?"))
			}

			parsed, err := url.Parse(link)
			if err != nil {
				t.Fatalf("url.Parse(%q) = %v", link, err)
			}
			if got := parsed.EscapedFragment(); got != test.fragment {
				t.Errorf("EscapedFragment() = %q, want %q (link=%q)", got, test.fragment, link)
			}

			got := parsed.Query()
			if got.Get("expires") == "" || got.Get("signature") == "" {
				t.Errorf("link %q is missing expires or signature query parameters", link)
			}
			for key, wantValues := range test.want {
				if gotValues := got[key]; !slices.Equal(gotValues, wantValues) {
					t.Errorf("query[%q] = %q, want %q", key, gotValues, wantValues)
				}
			}

			if err := g.Verify(parsed); err != nil {
				t.Errorf("Verify(%q) = %v, want nil", link, err)
			}

			g.Now = func() time.Time { return time.Unix(1_900_000_000, 0).Add(time.Hour + time.Second) }
			if err := g.Verify(parsed); !errors.Is(err, ErrExpired) {
				t.Errorf("expired Verify(%q) = %v, want ErrExpired", link, err)
			}
		})
	}

	g := generator()
	expiredLink, err := g.TemporarySignedURL("/files?download=1", -time.Minute, nil)
	if err != nil {
		t.Fatalf("TemporarySignedURL = %v", err)
	}
	parsedExpired, err := url.Parse(expiredLink)
	if err != nil {
		t.Fatalf("url.Parse(%q) = %v", expiredLink, err)
	}
	if err := g.Verify(parsedExpired); !errors.Is(err, ErrExpired) {
		t.Errorf("negative lifetime Verify(%q) = %v, want ErrExpired", expiredLink, err)
	}

	specialLink, err := g.TemporarySignedURL("/downloads/a%2Bb%3F%231%202.pdf?download=1", time.Hour, nil)
	if err != nil {
		t.Fatalf("TemporarySignedURL = %v", err)
	}
	if parsedSpecial, err := url.Parse(specialLink); err != nil || parsedSpecial.EscapedPath() != "/downloads/a%2Bb%3F%231%202.pdf" {
		t.Errorf("EscapedPath of %q = %q, %v", specialLink, parsedSpecial.EscapedPath(), err)
	}
}

func TestTemporarySignedURLRejectsReservedAndMalformedInputs(t *testing.T) {
	g := generator()

	for _, path := range []string{
		"/files?expires=9999999999",
		"/files?signature=abc",
		"/files?a=%ZZ",
		"/files?a=1;b=2",
	} {
		if _, err := g.TemporarySignedURL(path, time.Hour, nil); err == nil {
			t.Errorf("TemporarySignedURL(%q) = nil, want an error", path)
		}
	}

	query := url.Values{"format": {"pdf"}}
	if _, err := g.TemporarySignedURL("/files?download=1", time.Hour, query); err != nil {
		t.Fatalf("TemporarySignedURL = %v", err)
	}
	if _, mutated := query["expires"]; mutated || len(query) != 1 {
		t.Errorf("TemporarySignedURL mutated caller's query map: %v", query)
	}
}
