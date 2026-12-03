package main

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// oldProtocol answers server/discover with method-not-found, like a server from before 2026-07-28,
// so the client initializes with 2025-11-25. From 2026-07-28 the SDK refuses Elicit during a call.
type oldProtocol struct{ mcp.Transport }

func (t oldProtocol) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	return noDiscover{c}, err
}

type noDiscover struct{ mcp.Connection }

func (c noDiscover) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		m, err := c.Connection.Read(ctx)
		r, ok := m.(*jsonrpc.Request)
		if err != nil || !ok || r.Method != "server/discover" {
			return m, err
		}
		notFound := &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found"}
		if err := c.Write(ctx, &jsonrpc.Response{ID: r.ID, Error: notFound}); err != nil {
			return nil, err
		}
	}
}

type elicitEnv struct {
	cs      *mcp.ClientSession
	auth    *Auth
	runs    atomic.Int32 // runs of the probe tool's handler
	opened  atomic.Int32 // openBrowser calls
	mu      sync.Mutex
	elicits []*mcp.ElicitParams
}

// elicitSession starts a logged-out server with a probe tool, connected to a client with the given
// capabilities; answer, if set, handles elicitations after they are recorded ("" fails the request).
func elicitSession(t *testing.T, caps *mcp.ClientCapabilities, old bool, answer func(*mcp.ElicitParams) string) *elicitEnv {
	e := &elicitEnv{}
	prev := openBrowser
	openBrowser = func(string) { e.opened.Add(1) }
	t.Cleanup(func() { openBrowser = prev })

	api := httptest.NewServer(&fakeSchwab{quote: `{"AAPL":{}}`})
	t.Cleanup(api.Close)
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"access_token":"tok","refresh_token":"r","expires_in":1800}`))
	}))
	t.Cleanup(oauth.Close)
	// A free port: a login left waiting outlives the test.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	e.auth = NewAuth(Config{AppKey: "key", AppSecret: "sec", CallbackURL: "https://" + ln.Addr().String() + "/cb",
		TokenFile: filepath.Join(t.TempDir(), "token.json")})
	e.auth.TokenURL = oauth.URL
	c := &Client{BaseURL: api.URL, Auth: e.auth, HTTP: api.Client()}

	s := mcp.NewServer(&mcp.Implementation{Name: "schwab", Version: "test"}, nil)
	registerTools(s, c, Config{})
	add(s, &mcp.Tool{Name: "probe"}, func(ctx context.Context, _ struct{}) ([]byte, error) {
		e.runs.Add(1)
		return c.get(ctx, "/marketdata/v1/quotes", nil)
	})
	st, ct := mcp.NewInMemoryTransports()
	var sst mcp.Transport = st
	if old {
		sst = oldProtocol{st}
	}
	if _, err := s.Connect(t.Context(), sst, nil); err != nil {
		t.Fatal(err)
	}
	opts := &mcp.ClientOptions{Capabilities: caps}
	if answer != nil {
		opts.ElicitationHandler = func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			e.mu.Lock()
			e.elicits = append(e.elicits, req.Params)
			e.mu.Unlock()
			if action := answer(req.Params); action != "" {
				return &mcp.ElicitResult{Action: action}, nil
			}
			return nil, errors.New("elicitation failed")
		}
	}
	e.cs, err = mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, opts).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.cs.Close() })
	return e
}

func urlCaps() *mcp.ClientCapabilities {
	return &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{URL: &mcp.URLElicitationCapabilities{}}}
}

func (e *elicitEnv) elicited() []*mcp.ElicitParams {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*mcp.ElicitParams(nil), e.elicits...)
}

// approve accepts the elicitation and, like the user's browser, hits the callback with the URL's state.
func approve(t *testing.T, cb string, p *mcp.ElicitParams) string {
	u, err := url.Parse(p.URL)
	if err != nil {
		t.Error(err)
		return "cancel"
	}
	go func() {
		hc := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
		resp, err := hc.Get(cb + "?code=abc&state=" + url.QueryEscape(u.Query().Get("state")))
		if err != nil {
			t.Error(err)
			return
		}
		resp.Body.Close()
	}()
	return "accept"
}

func TestElicitLoginAccept(t *testing.T) {
	var e *elicitEnv
	e = elicitSession(t, urlCaps(), true, func(p *mcp.ElicitParams) string { return approve(t, e.auth.Cfg.CallbackURL, p) })

	if got := call(t, e.cs, "probe", nil); got != `{"AAPL":{}}` {
		t.Fatalf("probe = %q", got)
	}
	if n := e.runs.Load(); n != 2 {
		t.Errorf("handler ran %d times, want 2 (once before login, once after)", n)
	}
	el := e.elicited()
	if len(el) != 1 {
		t.Fatalf("%d elicitations, want 1", len(el))
	}
	p := el[0]
	if p.Mode != "url" || !strings.HasPrefix(p.URL, authorizeURL+"?") || !strings.Contains(p.URL, "client_id=key") ||
		p.ElicitationID == "" || p.Message == "" {
		t.Errorf("elicitation: %+v", p)
	}
	if n := e.opened.Load(); n != 0 {
		t.Errorf("browser opened %d times; the client opens the URL", n)
	}

	// The login tool itself elicits and reports the status instead of a URL.
	if got := call(t, e.cs, "login", nil); !strings.HasPrefix(got, "Logged in.") {
		t.Errorf("login = %q", got)
	}
	if n := len(e.elicited()); n != 2 || e.opened.Load() != 0 {
		t.Errorf("login tool: %d elicitations, %d browser opens", n, e.opened.Load())
	}
}

func TestElicitLoginDecline(t *testing.T) {
	e := elicitSession(t, urlCaps(), true, func(*mcp.ElicitParams) string { return "decline" })
	text, isErr := callResult(t, e.cs, "probe", nil)
	if !isErr || !strings.Contains(text, "declined the Schwab login") {
		t.Errorf("probe = %q, isError %v", text, isErr)
	}
	if n := e.runs.Load(); n != 1 {
		t.Errorf("handler ran %d times after decline, want 1", n)
	}
}

func TestElicitLoginUnsupported(t *testing.T) {
	formOnly := &mcp.ClientCapabilities{Elicitation: &mcp.ElicitationCapabilities{Form: &mcp.FormElicitationCapabilities{}}}
	never := func(*mcp.ElicitParams) string {
		t.Error("elicitation reached the client")
		return "cancel"
	}
	fail := func(*mcp.ElicitParams) string { return "" }
	for _, tc := range []struct {
		name   string
		caps   *mcp.ClientCapabilities
		old    bool
		answer func(*mcp.ElicitParams) string
	}{
		// No handler: with one, the SDK would advertise form elicitation.
		{"no elicitation", nil, true, nil},
		{"form only", formOnly, true, never},
		// The SDK refuses Elicit during a call on this protocol, so the server does not try.
		{"2026-07-28", urlCaps(), false, never},
		{"elicitation fails", urlCaps(), true, fail},
		{"unknown action", urlCaps(), true, func(*mcp.ElicitParams) string { return "dismiss" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := elicitSession(t, tc.caps, tc.old, tc.answer)
			text, isErr := callResult(t, e.cs, "probe", nil)
			if !isErr || text != errNotLoggedIn.Error() || e.runs.Load() != 1 {
				t.Errorf("probe = %q, isError %v, runs %d", text, isErr, e.runs.Load())
			}
			if text := call(t, e.cs, "login", nil); !strings.HasPrefix(text, "Open this URL") || e.opened.Load() != 1 {
				t.Errorf("login = %q, browser opens %d", text, e.opened.Load())
			}
		})
	}
}

// Concurrent calls share one login: both elicit the same URL, and one approval completes both.
func TestElicitLoginConcurrent(t *testing.T) {
	var e *elicitEnv
	var once sync.Once
	e = elicitSession(t, urlCaps(), true, func(p *mcp.ElicitParams) string {
		// Approve only after both calls asked, so neither can find the login already done.
		if len(e.elicited()) == 2 {
			once.Do(func() { approve(t, e.auth.Cfg.CallbackURL, p) })
		}
		return "accept"
	})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if text, isErr := callResult(t, e.cs, "probe", nil); isErr {
				t.Errorf("probe: %s", text)
			}
		})
	}
	wg.Wait()
	if el := e.elicited(); len(el) != 2 || el[0].URL != el[1].URL {
		t.Errorf("elicitations: %+v", el)
	}
	if n := e.runs.Load(); n != 4 {
		t.Errorf("handler ran %d times, want 4", n)
	}
}
