package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type seen struct {
	name, path, query, body string
	header                  http.Header
}

// setup starts fake anthropic and alt backends behind a proxy built from cfg.
func setup(t *testing.T, cfg Config) (string, *seen) {
	t.Helper()
	got := &seen{}
	backend := func(name string) *url.URL {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			*got = seen{name, r.URL.Path, r.URL.RawQuery, string(b), r.Header.Clone()}
		}))
		t.Cleanup(s.Close)
		u, _ := url.Parse(s.URL)
		return u
	}
	anthropic := backend("anthropic")
	cfg.AltBase = backend("alt")
	p := httptest.NewServer(NewProxy(cfg, anthropic, http.DefaultTransport))
	t.Cleanup(p.Close)
	return p.URL, got
}

func post(t *testing.T, url, body string, header http.Header) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header = header.Clone()
	if req.Header == nil {
		req.Header = http.Header{}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
}

func TestRouting(t *testing.T) {
	cases := []struct {
		mode, path, body, want string
	}{
		{"basic", "/v1/messages", `{"model":"claude-opus-5-5"}`, "alt"},
		{"basic", "/v1/messages/count_tokens", `{"model":"claude-opus-5-5"}`, "alt"},
		{"split", "/v1/messages", `{"model":"claude-router-6770"}`, "alt"},
		{"basic", "/v1/messagesfoo", ``, "anthropic"},
		{"basic", "/api/oauth/token", `{}`, "anthropic"},
		{"split", "/v1/messages", `{"model":"claude-opus-5-5"}`, "anthropic"},
		{"split", "/v1/messages/count_tokens", `{"model":"claude-haiku-5-5"}`, "anthropic"},
		{"split", "/v1/messages", `{"model":"gpt-5"}`, "alt"},
		{"split", "/v1/messages", `not json`, "alt"},
		{"split", "/api/event_logging", `{}`, "anthropic"},
	}
	for _, c := range cases {
		base, got := setup(t, Config{Mode: c.mode})
		post(t, base+c.path+"?beta=true", c.body, nil)
		if got.name != c.want || got.path != c.path || got.query != "beta=true" || got.body != c.body {
			t.Errorf("%s %s %s: got %+v, want %s", c.mode, c.path, c.body, *got, c.want)
		}
	}
}

var ccHeaders = http.Header{
	"Authorization":     {"Bearer oauth-token"},
	"Anthropic-Beta":    {"claude-code-20250219,oauth-2025-04-20,context-1m"},
	"X-Litellm-Api-Key": {"sk-litellm"},
}

func TestAltHeadersPassThroughByDefault(t *testing.T) {
	base, got := setup(t, Config{Mode: "basic"})
	post(t, base+"/v1/messages", `{}`, ccHeaders)
	for k := range ccHeaders {
		if got.header.Get(k) != ccHeaders.Get(k) {
			t.Errorf("%s = %q", k, got.header.Get(k))
		}
	}
}

func TestAltDropOAuthBeta(t *testing.T) {
	base, got := setup(t, Config{Mode: "basic", DropOAuthBeta: true})
	post(t, base+"/v1/messages", `{}`, ccHeaders)
	if v := got.header.Get("Anthropic-Beta"); v != "claude-code-20250219,context-1m" {
		t.Errorf("beta = %q", v)
	}
	post(t, base+"/v1/messages", `{}`, http.Header{"Anthropic-Beta": {"oauth-2025-04-20"}})
	if v, ok := got.header["Anthropic-Beta"]; ok {
		t.Errorf("empty beta header not removed: %q", v)
	}
}

func TestAltDropOAuthToken(t *testing.T) {
	base, got := setup(t, Config{Mode: "basic", DropOAuthBeta: true})
	post(t, base+"/v1/messages", `{}`, ccHeaders)
	if v, ok := got.header["Authorization"]; ok {
		t.Errorf("OAuth token reached alt: %q", v)
	}
	if got.header.Get("X-Litellm-Api-Key") != "sk-litellm" {
		t.Errorf("litellm key lost")
	}
}

// Claude Code logged in with an API key sends it as x-api-key, not Authorization.
func TestAltDropAnthropicAPIKey(t *testing.T) {
	header := http.Header{"X-Api-Key": {"sk-ant-fake"}, "X-Litellm-Api-Key": {"sk-litellm"}}
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		base, got := setup(t, Config{Mode: "split", DropOAuthBeta: true})
		post(t, base+path, `{"model":"gpt-5"}`, header)
		if v, ok := got.header["X-Api-Key"]; got.name != "alt" || ok {
			t.Errorf("%s: Anthropic API key reached %s: %q", path, got.name, v)
		}
		if got.header.Get("X-Litellm-Api-Key") != "sk-litellm" {
			t.Errorf("%s: litellm key lost", path)
		}
		post(t, base+path, `{"model":"claude-x"}`, header)
		if got.name != "anthropic" || got.header.Get("X-Api-Key") != "sk-ant-fake" {
			t.Errorf("%s: login lost on the way to %s", path, got.name)
		}
	}
}

// A key for ALT_BASE can also come as x-api-key, from ANTHROPIC_CUSTOM_HEADERS.
func TestAltKeepsItsOwnAPIKey(t *testing.T) {
	base, got := setup(t, Config{Mode: "split", DropOAuthBeta: true})
	for _, key := range []string{"sk-litellm", "Bearer sk-litellm"} {
		post(t, base+"/v1/messages", `{"model":"gpt-5"}`, http.Header{"X-Api-Key": {key}})
		if got.name != "alt" || got.header.Get("X-Api-Key") != key {
			t.Errorf("%s got key %q, want %q", got.name, got.header.Get("X-Api-Key"), key)
		}
	}
}

func TestAltAPIKey(t *testing.T) {
	base, got := setup(t, Config{Mode: "basic", AltAPIKey: "sk-alt", DropOAuthBeta: true})
	post(t, base+"/v1/messages", `{}`, ccHeaders)
	if got.header.Get("Authorization") != "Bearer sk-alt" || got.header.Get("X-Api-Key") != "sk-alt" {
		t.Errorf("headers %v", got.header)
	}
	if got.header.Get("X-Litellm-Api-Key") != "sk-litellm" {
		t.Errorf("litellm key lost")
	}
}

func TestAnthropicRouteKeepsLogin(t *testing.T) {
	base, got := setup(t, Config{Mode: "split", AltAPIKey: "sk-alt", DropOAuthBeta: true})
	post(t, base+"/v1/messages", `{"model":"claude-x"}`, ccHeaders)
	for _, k := range []string{"Authorization", "Anthropic-Beta"} {
		if got.header.Get(k) != ccHeaders.Get(k) {
			t.Errorf("%s = %q", k, got.header.Get(k))
		}
	}
	if got.header.Get("X-Api-Key") != "" || got.header.Get("X-Forwarded-For") != "" {
		t.Errorf("headers added: %v", got.header)
	}
	if v := got.header.Get("X-Litellm-Api-Key"); v != "" {
		t.Errorf("litellm key sent to Anthropic: %q", v)
	}
}

func TestStreaming(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "14")
		io.WriteString(w, "first\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "second.\n")
	}))
	defer s.Close()
	defer close(release)
	u, _ := url.Parse(s.URL)
	p := httptest.NewServer(NewProxy(Config{Mode: "basic", AltBase: u}, u, http.DefaultTransport))
	defer p.Close()
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Post(p.URL+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	if line != "first\n" {
		t.Fatalf("first chunk not flushed: %q %v", line, err)
	}
}

func TestCAAndLeaf(t *testing.T) {
	dir := t.TempDir()
	if err := InitCA(dir); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if err := InitCA(dir); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(filepath.Join(dir, "ca.pem"))
	if string(first) != string(second) {
		t.Fatal("CA overwritten")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "ca-key.pem")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
	leaf, err := LeafCert(dir, "api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(first)
	s := httptest.NewUnstartedServer(http.NotFoundHandler())
	s.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	s.StartTLS()
	defer s.Close()
	conn, err := tls.Dial("tcp", s.Listener.Addr().String(), &tls.Config{RootCAs: roots, ServerName: "api.anthropic.com"})
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
}

// The upstream lookup must ignore /etc/hosts, or the proxy would dial itself.
func TestLookupASkipsHostsFile(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 512)
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		res := append([]byte{}, buf[:n]...)
		res[2], res[3] = 0x81, 0x80
		binary.BigEndian.PutUint16(res[6:], 2)
		// CNAME then A, both naming the question via a compression pointer.
		res = append(res, 0xc0, 12, 0, 5, 0, 1, 0, 0, 0, 60, 0, 2, 0xc0, 12)
		res = append(res, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 7)
		pc.WriteTo(res, addr)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ip, err := lookupA(ctx, pc.LocalAddr().String(), "localhost")
	if err != nil || ip.String() != "192.0.2.7" {
		t.Fatalf("got %v %v", ip, err)
	}
}

func TestThreadsRefusedOnAlt(t *testing.T) {
	cases := []struct {
		path, body string
		refused    bool
	}{
		{"/v1/messages", `{"model":"gpt-5","thread":{"type":"create"}}`, true},
		{"/v1/messages/threads/thrd_1/messages", `{"model":"gpt-5"}`, true},
		{"/v1/messages", `{"model":"gpt-5","thread":null}`, false},
		{"/v1/messages", `{"model":"gpt-5","messages":[{"content":"thread"}]}`, false},
		{"/v1/messages", `{"model":"claude-opus-5-5","thread":{"type":"create"}}`, false},
		{"/v1/messages/threads/thrd_1/messages", `{"model":"claude-opus-5-5"}`, false},
	}
	for _, c := range cases {
		base, got := setup(t, Config{Mode: "split"})
		res, err := http.Post(base+c.path, "application/json", strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		refused := res.StatusCode == 400 && strings.Contains(string(b), `"error_code":"thread_unsupported_request"`)
		if refused != c.refused || refused == (got.name != "") {
			t.Errorf("%s %s: status %d body %s reached %q", c.path, c.body, res.StatusCode, b, got.name)
		}
	}
}
