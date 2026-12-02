package connector

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bujic-movie/bujic-movie/internal/service/cardigann"
	"github.com/bujic-movie/bujic-movie/internal/service/httpclient"
)

// memSession is an in-memory SessionStore for tests.
type memSession struct {
	mu      sync.Mutex
	cookies map[string]string
	state   string
	failed  string
}

func (m *memSession) Load(ctx context.Context) (map[string]string, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cookies == nil {
		return nil, "none", nil
	}
	return m.cookies, m.state, nil
}

func (m *memSession) Save(ctx context.Context, cookies map[string]string, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cookies = cookies
	m.state = "logged-in"
	return nil
}

func (m *memSession) MarkFailed(ctx context.Context, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = "failed"
	m.failed = reason
	return nil
}

func (m *memSession) MarkPending(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.state = "pending"
	return nil
}

// memClock records sleeps so tests do not wait for rate limits.
type memClock struct{}

func (memClock) Now() time.Time        { return time.Now() }
func (memClock) Sleep(d time.Duration) {}

func loadCardigann(t *testing.T, name string) *cardigann.Definition {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "search", "testdata", "definitions", name))
	if err != nil {
		t.Fatalf("read definition: %v", err)
	}
	res, err := cardigann.Parse(name, raw)
	if err != nil {
		t.Fatalf("parse definition: %v", err)
	}
	return &res.Definition
}

func newTestCardigann(t *testing.T, def *cardigann.Definition, srv *httptest.Server, session SessionStore) *CardigannConnector {
	t.Helper()
	return newTestCardigannWithConfig(t, def, srv, session,
		map[string]string{"freeleech": "false", "sort": "seeders"},
		map[string]string{"username": "bob", "password": "hunter2"})
}

func newTestCardigannWithConfig(t *testing.T, def *cardigann.Definition, srv *httptest.Server, session SessionStore, settings, secrets map[string]string) *CardigannConnector {
	t.Helper()
	exec, err := httpclient.New(nil, memClock{}, "")
	if err != nil {
		t.Fatalf("httpclient.New: %v", err)
	}
	// Point the definition at the stub server.
	cloned := *def
	cloned.Links = []string{srv.URL}
	conn, err := NewCardigann(&cloned, "假站点", settings, secrets, session, exec, "", 200)
	if err != nil {
		t.Fatalf("NewCardigann: %v", err)
	}
	return conn
}

// TST-015 / TST-005: a Cardigann definition runs end to end against a stub.
func TestTST015_CardigannSearch(t *testing.T) {
	htmlPath := filepath.Join("..", "search", "testdata", "cardigann", "search.html")
	html, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var gotUser string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/login"):
			// form login
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			gotUser = r.Form.Get("username")
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "ok"})
			_, _ = w.Write([]byte("<html>logged in</html>"))
		case strings.HasPrefix(r.URL.Path, "/torrents"):
			if c, err := r.Cookie("session"); err == nil && c.Value == "ok" {
				_, _ = w.Write(html)
				return
			}
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = w.Write(html)
		}
	}))
	defer srv.Close()

	def := loadCardigann(t, "fake-cardigann.yml")
	session := &memSession{}
	conn := newTestCardigann(t, def, srv, session)

	ctx := context.Background()
	if err := conn.LoginWithCaptcha(ctx, "1234"); err != nil {
		t.Fatalf("login: %v", err)
	}
	if _, _, _ = session.Load(ctx); session.state != "logged-in" {
		t.Fatalf("session state = %q", session.state)
	}

	releases, err := conn.Search(ctx, Query{Keyword: "怪奇物语", Categories: []int{5000}})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(releases) != 3 {
		t.Fatalf("releases = %d, want 3", len(releases))
	}
	if gotUser == "" {
		t.Errorf("login form did not render the configured username")
	}
	if !strings.HasPrefix(releases[0].DownloadURL, srv.URL) {
		t.Errorf("download url must be absolute, got %q", releases[0].DownloadURL)
	}
	if releases[0].IndexerName != "假站点" {
		t.Errorf("indexer name = %q", releases[0].IndexerName)
	}
}

// TST-013 / AC-13: a site that needs a captcha refuses to test until one is
// supplied.
func TestTST013_CardigannCaptchaRequired(t *testing.T) {
	def := loadCardigann(t, "fake-cardigann.yml")
	def.Login.Captcha = &cardigann.CaptchaBlock{Type: "image", Selector: "img.captcha"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<html></html>"))
	}))
	defer srv.Close()

	conn := newTestCardigann(t, def, srv, &memSession{})
	_, err := conn.Test(context.Background())
	var cErr *Error
	if !asError(err, &cErr) || cErr.Kind != KindCaptcha {
		t.Fatalf("kind = %v, want captcha", err)
	}
	if cErr.Field != "login.captcha" {
		t.Errorf("field = %q", cErr.Field)
	}
}

// TST-014 / AC-14: an expired session is renewed once and the search proceeds.
func TestTST014_CardigannReloginOnAuthFailure(t *testing.T) {
	html, err := os.ReadFile(filepath.Join("..", "search", "testdata", "cardigann", "search.html"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	var searchCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/login") {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "fresh"})
			_, _ = w.Write([]byte("<html>ok</html>"))
			return
		}
		searchCalls++
		c, err := r.Cookie("session")
		if err != nil || c.Value != "fresh" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write(html)
	}))
	defer srv.Close()

	def := loadCardigann(t, "fake-cardigann.yml")
	// Pre-seed an expired session cookie.
	session := &memSession{cookies: map[string]string{"session": "expired"}, state: "logged-in"}
	conn := newTestCardigann(t, def, srv, session)

	releases, err := conn.Search(context.Background(), Query{Keyword: "x"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(releases) != 3 {
		t.Fatalf("releases = %d", len(releases))
	}
	if searchCalls < 2 {
		t.Fatalf("expected a retry after re-login, calls = %d", searchCalls)
	}
}

// TST-010: wrong credentials are classified as auth with the login field.
func TestTST010_CardigannLoginFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html><div class="error">用户名或密码错误</div></html>`))
	}))
	defer srv.Close()

	def := loadCardigann(t, "fake-cardigann.yml")
	conn := newTestCardigann(t, def, srv, &memSession{})
	err := conn.LoginWithCaptcha(context.Background(), "")
	var cErr *Error
	if !asError(err, &cErr) || cErr.Kind != KindAuth {
		t.Fatalf("kind = %v, want auth", err)
	}
}

// TST-016 / REQ-09: a definition whose filter is unknown still yields results
// but the connector reports the parse problem instead of panicking.
func TestTST016_CardigannUnknownFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<table><tr><td><a class="title">T</a><a class="dl" href="/d/1">d</a></td></tr></table>`))
	}))
	defer srv.Close()

	def := &cardigann.Definition{
		ID: "x", Name: "x", Type: "public", Links: []string{srv.URL},
		Caps: cardigann.CapabilitiesBlock{Modes: map[string][]string{"search": {"q"}}},
		Search: &cardigann.SearchBlock{
			Path: "/s",
			Rows: &cardigann.RowsBlock{SelectorBlock: cardigann.SelectorBlock{Selector: "tr"}},
			Fields: cardigann.FieldMap{Entries: []cardigann.FieldEntry{
				{Name: "title", Selector: cardigann.SelectorBlock{Selector: "a.title"}},
				{Name: "download", Selector: cardigann.SelectorBlock{
					Selector: "a.dl", Attribute: "href",
					Filters: []cardigann.FilterBlock{{Name: "no_such_filter"}},
				}},
			}},
		},
	}
	conn := newTestCardigann(t, def, srv, &memSession{})
	releases, err := conn.Search(context.Background(), Query{Keyword: "x"})
	if err != nil {
		t.Fatalf("Search must tolerate unknown filters: %v", err)
	}
	if len(releases) != 1 {
		t.Fatalf("releases = %d, want 1", len(releases))
	}
}

// TST-015 / AC-15: multiple search paths run and merge.
func TestTST015_CardigannMultiplePaths(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		title := r.URL.Path
		fmt.Fprintf(w, `<table><tr><td><a class="t">%s</a><a class="d" href="/x">d</a></td></tr></table>`, title)
	}))
	defer srv.Close()

	def := &cardigann.Definition{
		ID: "x", Name: "x", Type: "public", Links: []string{srv.URL},
		Caps: cardigann.CapabilitiesBlock{Modes: map[string][]string{"search": {"q"}}},
		Search: &cardigann.SearchBlock{
			Paths: []cardigann.SearchPathBlock{
				{RequestBlock: cardigann.RequestBlock{Path: "/p1"}, Categories: []string{"2000"}},
				{RequestBlock: cardigann.RequestBlock{Path: "/p2"}, Categories: []string{"5000"}},
			},
			Rows: &cardigann.RowsBlock{SelectorBlock: cardigann.SelectorBlock{Selector: "tr"}},
			Fields: cardigann.FieldMap{Entries: []cardigann.FieldEntry{
				{Name: "title", Selector: cardigann.SelectorBlock{Selector: "a.t"}},
				{Name: "download", Selector: cardigann.SelectorBlock{Selector: "a.d", Attribute: "href"}},
			}},
		},
	}
	conn := newTestCardigann(t, def, srv, &memSession{})
	releases, err := conn.Search(context.Background(), Query{Keyword: "x"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("paths executed = %v, want 2", paths)
	}
	if len(releases) != 2 {
		t.Fatalf("releases = %d, want 2", len(releases))
	}
}

// TST-025 / BR-04: each path gets a budget share with a 2s floor.
func TestTST025_PathBudget(t *testing.T) {
	if got := pathBudget(1); got != 8*time.Second {
		t.Errorf("single path budget = %v, want 8s", got)
	}
	if got := pathBudget(4); got != 2*time.Second {
		t.Errorf("4 paths budget = %v, want 2s", got)
	}
	if got := pathBudget(20); got != 2*time.Second {
		t.Errorf("20 paths budget = %v, want floor 2s", got)
	}
}

// BR-36: a definition may only reach hosts it declares.
func TestTST050_CardigannHostAllowlist(t *testing.T) {
	def := loadCardigann(t, "fake-cardigann.yml")
	exec, _ := httpclient.New(nil, memClock{}, "")
	conn, err := NewCardigann(def, "x", nil, nil, &memSession{}, exec, "", 200)
	if err != nil {
		t.Fatalf("NewCardigann: %v", err)
	}
	if _, err := conn.Search(context.Background(), Query{Keyword: "x"}); err == nil {
		t.Fatal("search against a host outside the definition must fail")
	}
}

// A tracker row commonly carries the detail page, and its .torrent link only
// exists on that page. Pushing the page URL into a download client produced a
// "created" task the client silently dropped (Torrent Downloads), so resolution
// must follow the page and fetch the torrent bytes.
func TestResolveDownload_FollowsDetailPageAndFetchesTorrent(t *testing.T) {
	def := `
id: detail-page
name: detail page site
type: public
links:
  - https://tracker.example/
caps:
  modes:
    search: [q]
search:
  path: /search
  rows:
    selector: tr
  fields:
    title:
      selector: a.title
    download:
      selector: a.title
      attribute: href
download:
  selectors:
    - selector: a.magnet
      attribute: href
`
	parsed, err := cardigann.Parse("detail.yml", []byte(def))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	torrent := "d8:announce7:http://x4:infod4:name1:t6:lengthi1eee"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torrent/9":
			_, _ = w.Write([]byte(`<html><a class="magnet" href="/download/9.torrent">torrent</a></html>`))
		case "/download/9.torrent":
			_, _ = w.Write([]byte(torrent))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exec, _ := httpclient.New(nil, memClock{}, "")
	cloned := parsed.Definition
	cloned.Links = []string{srv.URL}
	conn, err := NewCardigann(&cloned, "站点", nil, nil, &memSession{}, exec, "", 0)
	if err != nil {
		t.Fatalf("NewCardigann: %v", err)
	}

	ref, err := conn.ResolveDownload(context.Background(), Release{
		Title:       "t",
		DownloadURL: srv.URL + "/torrent/9",
	})
	if err != nil {
		t.Fatalf("ResolveDownload: %v", err)
	}
	if ref.Type != "torrent" {
		t.Errorf("type = %q, want torrent", ref.Type)
	}
	if ref.URL != srv.URL+"/download/9.torrent" {
		t.Errorf("url = %q, want the resolved torrent link", ref.URL)
	}
	if string(ref.Torrent) != torrent {
		t.Fatalf("torrent bytes not fetched: %q", string(ref.Torrent))
	}
}

// Torrent Downloads selects its download anchor with a templated selector
// (`a[href*="{{ .Config.primarydownloadlink }}"]`). The raw template never
// matched a real page, so resolution fell through to the detail-page URL and the
// downloader received an HTML link — the reported "已提交下载 but qB 没有任务".
func TestResolveDownload_RendersTemplatedSelector(t *testing.T) {
	def := `
id: templated
name: templated site
type: public
links:
  - https://tracker.example/
caps:
  modes:
    search: [q]
settings:
  - name: primarydownloadlink
    type: select
    label: Primary Download link
    default: "magnet:"
    options:
      "magnet:": magnet
      "//itorrents.": iTorrents
search:
  path: /search
  rows:
    selector: tr
  fields:
    title:
      selector: a.title
    download:
      selector: a.title
      attribute: href
download:
  selectors:
    - selector: a[href*="{{ .Config.primarydownloadlink }}"]
      attribute: href
`
	parsed, err := cardigann.Parse("templated.yml", []byte(def))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	magnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=t"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The detail page carries the magnet anchor; the page itself must never
		// be handed to a download client.
		_, _ = w.Write([]byte(`<html><a href="` + magnet + `">magnet</a></html>`))
	}))
	defer srv.Close()

	exec, _ := httpclient.New(nil, memClock{}, "")
	cloned := parsed.Definition
	cloned.Links = []string{srv.URL}
	conn, err := NewCardigann(&cloned, "站点", nil, nil, &memSession{}, exec, "", 0)
	if err != nil {
		t.Fatalf("NewCardigann: %v", err)
	}

	ref, err := conn.ResolveDownload(context.Background(), Release{
		Title: "t", DownloadURL: srv.URL + "/torrent/9",
	})
	if err != nil {
		t.Fatalf("ResolveDownload: %v", err)
	}
	if ref.Type != "magnet" || ref.URL != magnet {
		t.Fatalf("ref = %+v, want the magnet from the detail page", ref)
	}
}

// A row that already carries a magnet must not cause a detail-page request.
func TestResolveDownload_MagnetSkipsDetailPage(t *testing.T) {
	def := loadCardigann(t, "fake-cardigann.yml")
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
	}))
	defer srv.Close()
	conn := newTestCardigann(t, def, srv, &memSession{})

	ref, err := conn.ResolveDownload(context.Background(), Release{
		Title: "t", DownloadURL: "magnet:?xt=urn:btih:abc", InfoHash: "abc", DownloadType: "magnet",
	})
	if err != nil {
		t.Fatalf("ResolveDownload: %v", err)
	}
	if ref.Type != "magnet" {
		t.Fatalf("type = %q", ref.Type)
	}
	if requests != 0 {
		t.Fatalf("magnet resolution made %d requests, want 0", requests)
	}
}

// Multi-path search must issue the paths concurrently. They are independent
// pages of the same query (1337x has four), and running them in sequence was the
// dominant cost of a search: 5 sites took 9.3s instead of 1.3s.
func TestCardigannPathsRunConcurrently(t *testing.T) {
	const paths = 4
	const perPathDelay = 300 * time.Millisecond

	var (
		mu      sync.Mutex
		inFight int
		peak    int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFight++
		if inFight > peak {
			peak = inFight
		}
		mu.Unlock()
		time.Sleep(perPathDelay)
		mu.Lock()
		inFight--
		mu.Unlock()
		_, _ = w.Write([]byte(`<table><tr><td><a class="t">x</a><a class="d" href="/x">d</a></td></tr></table>`))
	}))
	defer srv.Close()

	pathBlocks := make([]cardigann.SearchPathBlock, 0, paths)
	for i := 0; i < paths; i++ {
		pathBlocks = append(pathBlocks, cardigann.SearchPathBlock{
			RequestBlock: cardigann.RequestBlock{Path: fmt.Sprintf("/p%d", i)},
		})
	}
	def := &cardigann.Definition{
		ID: "x", Name: "x", Type: "public", Links: []string{srv.URL},
		Caps: cardigann.CapabilitiesBlock{Modes: map[string][]string{"search": {"q"}}},
		Search: &cardigann.SearchBlock{
			Paths: pathBlocks,
			Rows:  &cardigann.RowsBlock{SelectorBlock: cardigann.SelectorBlock{Selector: "tr"}},
			Fields: cardigann.FieldMap{Entries: []cardigann.FieldEntry{
				{Name: "title", Selector: cardigann.SelectorBlock{Selector: "a.t"}},
				{Name: "download", Selector: cardigann.SelectorBlock{Selector: "a.d", Attribute: "href"}},
			}},
		},
	}
	conn := newTestCardigann(t, def, srv, &memSession{})

	start := time.Now()
	releases, err := conn.Search(context.Background(), Query{Keyword: "x"})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(releases) != paths {
		t.Fatalf("releases = %d, want %d", len(releases), paths)
	}
	// Serial execution would need paths*perPathDelay (1.2s); concurrent needs ~1x.
	if elapsed > perPathDelay*2 {
		t.Errorf("elapsed = %v, want about %v; paths are running serially", elapsed, perPathDelay)
	}
	if peak < 2 {
		t.Errorf("peak in-flight = %d, want at least 2 concurrent requests", peak)
	}
}

// A multi-page search must not be serialised by the per-site rate limiter: the
// burst covers the paths issued at the same moment.
func TestCardigannMultiPathUsesRateBurst(t *testing.T) {
	var (
		mu      sync.Mutex
		bursts  []int
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			mu.Unlock()
			_, _ = w.Write([]byte(`<table><tr><td><a class="t">x</a><a class="d" href="/x">d</a></td></tr></table>`))
		})
	)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	pathBlocks := make([]cardigann.SearchPathBlock, 0, 3)
	for i := 0; i < 3; i++ {
		pathBlocks = append(pathBlocks, cardigann.SearchPathBlock{
			RequestBlock: cardigann.RequestBlock{Path: fmt.Sprintf("/p%d", i)},
		})
	}
	def := &cardigann.Definition{
		ID: "x", Name: "x", Type: "public", Links: []string{srv.URL},
		Caps: cardigann.CapabilitiesBlock{Modes: map[string][]string{"search": {"q"}}},
		Search: &cardigann.SearchBlock{
			Paths: pathBlocks,
			Rows:  &cardigann.RowsBlock{SelectorBlock: cardigann.SelectorBlock{Selector: "tr"}},
			Fields: cardigann.FieldMap{Entries: []cardigann.FieldEntry{
				{Name: "title", Selector: cardigann.SelectorBlock{Selector: "a.t"}},
				{Name: "download", Selector: cardigann.SelectorBlock{Selector: "a.d", Attribute: "href"}},
			}},
		},
	}

	// Capture the burst each request asks for.
	restore := httpclient.WaiterFactory
	httpclient.WaiterFactory = func(_ time.Duration, burst int) httpclient.Waiter {
		mu.Lock()
		bursts = append(bursts, burst)
		mu.Unlock()
		return instantWaiterConnector{}
	}
	t.Cleanup(func() { httpclient.WaiterFactory = restore })

	conn := newTestCardigann(t, def, srv, &memSession{})
	if _, err := conn.Search(context.Background(), Query{Keyword: "x"}); err != nil {
		t.Fatalf("Search: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	sawBurst := false
	for _, b := range bursts {
		if b >= 3 {
			sawBurst = true
		}
	}
	if !sawBurst {
		t.Errorf("rate bursts = %v, want the path count so pages run together", bursts)
	}
}

// instantWaiterConnector satisfies Waiter without sleeping.
type instantWaiterConnector struct{}

func (instantWaiterConnector) Wait(context.Context) error { return nil }
