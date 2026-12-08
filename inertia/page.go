package inertia

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"go.laravel.com/config"
	"go.laravel.com/head"
	"go.laravel.com/internal/inertiadevtools"
	"go.laravel.com/view"
	"go.laravel.com/vite"
	"go.laravel.com/web"
)

// Session keys, the same as Inertia's Laravel adapter uses.
const (
	flashKey            = "inertia.flash_data"
	clearHistoryKey     = "inertia.clear_history"
	preserveFragmentKey = "inertia.preserve_fragment"
)

// page is the page object the client renders.
type page struct {
	Component string `json:"component"`
	// Props and Flash are maps, or the JSON of one when the page preserves
	// big integers.
	Props               any    `json:"props"`
	URL                 string `json:"url"`
	Version             string `json:"version"`
	metadata            `json:",inline"`
	PreserveBigIntegers bool `json:"preserveBigIntegers,omitzero"`
	ClearHistory        bool `json:"clearHistory,omitzero"`
	EncryptHistory      bool `json:"encryptHistory,omitzero"`
	PreserveFragment    bool `json:"preserveFragment,omitzero"`
	Flash               any  `json:"flash,omitempty"`
}

// Page is implemented by typed Inertia page structs rendered with [RenderPage].
// Exported fields of the struct become page props using their json tag names
// (or field names when untagged), and fields may hold any value or prop wrapper
// such as [Defer], [Lazy], [Optional], [Merge], [Once], [Scroll], or [Live].
type Page interface {
	Component() string
}

// Render returns a response for the given Inertia page component, such as
// "Users/Show" (resources/js/pages/Users/Show.tsx), with optional props.
//
// Full page visits receive the rendered root view containing the page payload,
// and Inertia visits receive the page payload as JSON. Props resolve after the
// handler returns, and partial reloads evaluate only the [Func] props the
// client requested. Calling Render on a route without [Middleware] fails the
// response with a 500 error.
func Render(component string, props ...Props) *web.Response {
	merged := Props{}
	for _, p := range props {
		maps.Copy(merged, p)
	}

	return web.HTML("").Then(func(r *web.Request, res *web.Response) error {
		return render(r, res, component, merged)
	})
}

// RenderPage returns an Inertia response for a typed [Page] struct:
//
//	type ShowPost struct {
//		Post models.Post `json:"post"`
//	}
//	func (ShowPost) Component() string { return "Posts/Show" }
//
//	return inertia.RenderPage(ShowPost{Post: post})
func RenderPage(p Page) *web.Response {
	return Render(p.Component(), pageProps(p))
}

func pageProps(p Page) Props {
	props := Props{}
	v := reflect.ValueOf(p)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return props
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		panic(fmt.Sprintf("inertia: RenderPage needs a struct Page, not %T", p))
	}
	collectStructProps(props, v)

	return props
}

// collectStructProps adds a struct's exported fields to props, named as
// their json tags name them, and the fields of an untagged embedded struct
// as its own. Like encoding/json, it promotes the fields of an unexported
// embedded struct, but not of a pointer to one.
func collectStructProps(props Props, v reflect.Value) {
	for f, fv := range v.Fields() {
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		promoted := f.Anonymous && f.Type.Kind() == reflect.Struct && name == ""
		if (!f.IsExported() && !promoted) || tag == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			if fv.Kind() == reflect.Pointer {
				if fv.IsNil() {
					continue
				}
				fv = fv.Elem()
			}
			if fv.Kind() == reflect.Struct {
				collectStructProps(props, fv)
				continue
			}
		}
		if (strings.Contains(opts, "omitzero") || strings.Contains(opts, "omitempty")) && fv.IsZero() {
			continue
		}
		props[cmp.Or(name, f.Name)] = fv.Interface()
	}
}

func render(r *web.Request, res *web.Response, component string, props Props) error {
	st, err := from(r, "Render")
	if err != nil {
		return err
	}
	if err := guardHead("page", props); err != nil {
		return err
	}

	p, err := st.page(r, component, props)
	if err != nil {
		return err
	}
	resolved, _ := p.Props.(map[string]any)
	if st.bigInts {
		if p.Props, err = bigIntegers(p.Props); err != nil {
			return fmt.Errorf("inertia: encoding the props of %s: %w", component, err)
		}
		if p.Flash != nil {
			if p.Flash, err = bigIntegers(p.Flash); err != nil {
				return fmt.Errorf("inertia: encoding the flash data of %s: %w", component, err)
			}
		}
	}

	// Escaping HTML lets the root view hold the page in a script element.
	encoded, err := json.Marshal(p, json.Deterministic(true), jsontext.EscapeForHTML(true))
	if err != nil {
		return fmt.Errorf("inertia: encoding the props of %s: %w", component, err)
	}

	if r.Header.Get(headerInertia) != "" {
		res.Body = encoded
		res.Header.Set("Content-Type", "application/json")
		res.Header.Set(headerInertia, "true")
	} else if res.Body, err = st.rootView(r, p, resolved, encoded); err != nil {
		return err
	}
	inertiadevtools.Page(r, component, encoded)

	return nil
}

func (st *state) page(r *web.Request, component string, props Props) (*page, error) {
	rs := newResolver(r, component)
	resolved, err := rs.resolve(r.Context(), st.shared, props)
	if err != nil {
		return nil, err
	}

	p := &page{
		Component:           component,
		Props:               resolved,
		URL:                 cmp.Or(r.RequestURI, r.URL.RequestURI()),
		Version:             st.version,
		metadata:            rs.meta,
		PreserveBigIntegers: st.bigInts,
		EncryptHistory:      st.encrypt,
	}
	if r.HasSession() {
		s := r.Session()
		if _, ok := s.Pull[any](clearHistoryKey); ok {
			p.ClearHistory = true
		}
		if _, ok := s.Pull[any](preserveFragmentKey); ok {
			p.PreserveFragment = true
		}
		if flashed, ok := s.Value[map[string]string](flashKey); ok && len(flashed) > 0 {
			s.Forget(flashKey)
			values := make(map[string]jsontext.Value, len(flashed))
			for key, value := range flashed {
				values[key] = jsontext.Value(value)
			}
			p.Flash = values
		}
	}

	return p, nil
}

// Root is the template data passed to the root view (resources/views/app.html)
// on full page visits:
//
//	<!DOCTYPE html>
//	<html lang="en">
//		<head>
//			{{vite "resources/js/app.tsx" (print "resources/js/pages/" .Component ".tsx")}}
//			{{.Head}}
//		</head>
//		<body>
//			{{.Body}}
//		</body>
//	</html>
type Root struct {
	// Component is the page component name, such as "Users/Show".
	Component string
	// Props holds the resolved props sent to the page component.
	Props map[string]any
	// URL is the current page URL, such as "/users/1?tab=posts".
	URL string
	// Version is the current asset version string.
	Version string
	// Head contains the server-rendered head tags from [head.Merge], followed by
	// any additional tags returned by server-side rendering.
	Head template.HTML
	// Body contains the mount element and embedded page JSON payload, or the
	// HTML returned by server-side rendering.
	Body template.HTML
	// SSR reports whether Body was produced by the server-side rendering server.
	SSR bool
	// Data holds per-request values passed to [ViewData] for the root template
	// only, such as {{.Data.theme}}. These values are not sent to the client page.
	Data map[string]any
}

func (st *state) rootView(r *web.Request, p *page, props map[string]any, encoded []byte) ([]byte, error) {
	tags, err := head.Tags(r.Context())
	if err != nil {
		return nil, err
	}

	var rendered []string
	var body string
	ssr := false
	if !st.noSSR {
		rendered, body, ssr = serverRender(r, encoded)
	}
	if !ssr {
		id := html.EscapeString(st.rootID)
		body = `<script data-page="` + id + `" type="application/json">` + string(encoded) + `</script><div id="` + id + `"></div>`
	}
	body += inertiadevtools.Discovery(r)
	tags = append(tags, foreign(tags, rendered)...)

	return view.Render(r, cmp.Or(st.view, "app"), Root{
		Component: p.Component,
		Props:     props,
		URL:       p.URL,
		Version:   p.Version,
		Head:      template.HTML(strings.Join(tags, "\n")),
		Body:      template.HTML(body),
		SSR:       ssr,
		Data:      st.viewData,
	})
}

// inertiaKey matches the data-inertia attribute in an element's opening tag.
var inertiaKey = regexp.MustCompile(`^<[^>]*?\sdata-inertia=["']([^"']*)["']`)

// foreign returns the head elements that server-side rendering returned
// whose data-inertia key none of the head's tags has. The rest render the
// head's metadata again, from the head prop.
func foreign(tags, rendered []string) []string {
	keys := map[string]bool{}
	for _, tag := range tags {
		if match := inertiaKey.FindStringSubmatch(tag); match != nil {
			keys[match[1]] = true
		}
	}

	var others []string
	for _, element := range rendered {
		if match := inertiaKey.FindStringSubmatch(element); match == nil || !keys[match[1]] {
			others = append(others, element)
		}
	}

	return others
}

// Location instructs the browser to perform a full page visit to url, which is
// useful for external destinations such as a payment provider. For Inertia
// visits it returns a 409 Conflict with an X-Inertia-Location header. For
// standard requests it returns a 302 redirect.
func Location(url string) *web.Response {
	return web.NoContent().Then(func(r *web.Request, res *web.Response) error {
		if r.Header.Get(headerInertia) != "" {
			res.Status = http.StatusConflict
			res.Header.Set(headerLocation, url)
		} else {
			res.Status = http.StatusFound
			res.Header.Set("Location", url)
		}

		return nil
	})
}

// Flash stores a one-time value under key in the next rendered page's flash
// field rather than its props, such as a toast notification after saving a
// form. Flash data survives redirects until a page renders it, and does not
// reappear when the visitor navigates back through browser history.
//
// Flash panics if value cannot be encoded as JSON or if the route does not
// have session middleware.
func Flash(r *web.Request, key string, value any) {
	// The session keeps each value's JSON, so a number reaches the page
	// exactly as it encoded, rather than as a float64.
	encoded, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		panic(fmt.Sprintf("inertia.Flash: the %T flashed as %q can't encode as JSON: %v", value, key, err))
	}

	s := r.Session()
	flashed, _ := s.Value[map[string]string](flashKey)
	if flashed == nil {
		flashed = map[string]string{}
	}
	flashed[key] = string(encoded)

	s.Flash(flashKey, flashed)
}

// Share adds a prop shared with the page rendered by r, such as from
// route-group middleware or a handler:
//
//	inertia.Share(r, "tenant", tenant)
//
// A page's own prop replaces a shared prop with the same name, while a dotted
// key such as "auth.can" merges into a shared "auth" prop. Share panics if the
// route does not have [Middleware] or if key would replace the reserved "head"
// prop.
func Share(r *web.Request, key string, value any) {
	st := mustFrom(r, "Share")
	if isHeadProp(key) {
		panic(fmt.Sprintf("inertia.Share: the shared prop %q would replace the page's head, which Laravel sends as the prop %q: rename it", key, headProp))
	}
	st.shared[key] = value
}

// EncryptHistory controls whether the state of the page rendered by r is
// encrypted in browser history. Calling EncryptHistory(r) enables encryption;
// passing false disables it for this page even when [Middleware.EncryptHistory]
// is enabled globally. It panics if the route does not have [Middleware].
func EncryptHistory(r *web.Request, enabled ...bool) {
	mustFrom(r, "EncryptHistory").encrypt = len(enabled) == 0 || enabled[0]
}

// ViewData attaches a key-value pair to [Root.Data] for the root template of
// the page rendered by r, such as a theme class on the <html> element:
//
//	inertia.ViewData(r, "theme", "dark")
//
//	return inertia.Render("Dashboard", inertia.Props{})
//
// These values are not sent to the client page component and are ignored on
// Inertia visits, which do not render the root template. ViewData panics if
// the route does not have [Middleware].
func ViewData(r *web.Request, key string, value any) {
	mustFrom(r, "ViewData").viewData[key] = value
}

// WithoutSSR disables server-side rendering for the page rendered by r even
// when SSR is enabled globally, such as for a page that depends on browser
// globals during render. It panics if the route does not have [Middleware].
func WithoutSSR(r *web.Request) {
	mustFrom(r, "WithoutSSR").noSSR = true
}

// PreserveBigIntegers controls BigInt encoding for integers outside
// JavaScript's safe range on the page rendered by r. Calling
// PreserveBigIntegers(r) enables it; passing false disables it for this page
// even when [Middleware.PreserveBigIntegers] is enabled globally. It panics if
// the route does not have [Middleware].
func PreserveBigIntegers(r *web.Request, enabled ...bool) {
	mustFrom(r, "PreserveBigIntegers").bigInts = len(enabled) == 0 || enabled[0]
}

// PreserveFragment tells the Inertia client to carry the original URL fragment
// (such as #install) onto the redirect destination returned by r. Because
// browsers do not send URL fragments to the server, the client applies it
// after the redirect. The session keeps the request until the next page
// renders, so it survives any further redirects on the way. It panics if the
// route does not have session middleware.
func PreserveFragment(r *web.Request) {
	r.Session().Put(preserveFragmentKey, true)
}

// ClearHistory instructs the client to discard encrypted browser history on
// the next rendered page, such as after a user signs out. The session keeps
// the request until that page renders, so it survives any redirects on the
// way. It panics if the route does not have session middleware.
func ClearHistory(r *web.Request) {
	r.Session().Put(clearHistoryKey, true)
}

// serverRender renders the page with the SSR server, when INERTIA_SSR is
// on. A server that is down, slow, or fails leaves the page to the client.
func serverRender(r *web.Request, encoded []byte) (head []string, body string, ok bool) {
	cfg := config.From(r).Inertia
	if !cfg.SSR {
		return nil, "", false
	}

	url := cfg.SSRURL + "/render"
	if hot, ok := vite.From(r).HotURL(); ok {
		url = hot + "/__inertia_ssr"
	}

	rendered, err := postPage(r.Context(), url, encoded)
	if err != nil {
		r.Report(fmt.Errorf("inertia: server-side rendering at %s failed, so the page renders in the browser: %w", url, err))
		return nil, "", false
	}
	// Vite's development server answers null while it warms up.
	if rendered == nil {
		return nil, "", false
	}

	return rendered.Head, rendered.Body, true
}

type ssrPage struct {
	Head []string `json:"head"`
	Body string   `json:"body"`
}

// ssrTimeout is how long a page waits for the SSR server before it renders
// in the browser instead.
const ssrTimeout = 5 * time.Second

func postPage(ctx context.Context, url string, encoded []byte) (*ssrPage, error) {
	ctx, cancel := context.WithTimeout(ctx, ssrTimeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")

	reply, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer reply.Body.Close()
	if reply.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server answered %s", reply.Status)
	}

	var rendered *ssrPage
	err = json.UnmarshalRead(reply.Body, &rendered)

	return rendered, err
}

// maxSafeInteger is the largest integer that JavaScript holds exactly,
// 2^53-1, as digits.
const maxSafeInteger = "9007199254740991"

// bigIntegers returns value as JSON in which each integer beyond
// JavaScript's safe range is {"$bigint": "digits"}, the marker that the
// client turns into a BigInt.
func bigIntegers(value any) (jsontext.Value, error) {
	encoded, err := json.Marshal(value, json.Deterministic(true))
	if err != nil {
		return nil, err
	}

	var out bytes.Buffer
	dec := jsontext.NewDecoder(bytes.NewReader(encoded))
	enc := jsontext.NewEncoder(&out)
	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if tok.Kind() == '0' && unsafeInteger(tok.String()) {
			for _, t := range []jsontext.Token{jsontext.BeginObject, jsontext.String("$bigint"), jsontext.String(tok.String()), jsontext.EndObject} {
				if err := enc.WriteToken(t); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := enc.WriteToken(tok); err != nil {
			return nil, err
		}
	}

	return bytes.TrimSpace(out.Bytes()), nil
}

func unsafeInteger(number string) bool {
	digits := strings.TrimPrefix(number, "-")
	if strings.ContainsFunc(digits, func(c rune) bool { return c < '0' || c > '9' }) {
		return false
	}

	return len(digits) > len(maxSafeInteger) || len(digits) == len(maxSafeInteger) && digits > maxSafeInteger
}
