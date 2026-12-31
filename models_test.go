package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
)

// models calls GET /v1/models through a proxy whose backends answer as given.
func models(t *testing.T, cfg Config, anthropic, alt http.HandlerFunc) (int, []map[string]any) {
	t.Helper()
	serve := func(h http.HandlerFunc) *url.URL {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		u, _ := url.Parse(s.URL)
		return u
	}
	anthropicURL := serve(anthropic)
	cfg.AltBase = serve(alt)
	p := httptest.NewServer(NewProxy(cfg, anthropicURL, http.DefaultTransport))
	t.Cleanup(p.Close)
	req, _ := http.NewRequest("GET", p.URL+"/v1/models?limit=1", nil)
	req.Header = ccHeaders.Clone()
	req.Header.Set("Accept-Encoding", "br")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	var list struct {
		Data []map[string]any `json:"data"`
	}
	json.Unmarshal(body, &list)
	return res.StatusCode, list.Data
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func ids(data []map[string]any) (out []string) {
	for _, m := range data {
		out = append(out, m["id"].(string))
	}
	return
}

const (
	anthropicList = `{"data":[{"type":"model","id":"claude-a","display_name":"Claude A"}],"has_more":false}`
	altList       = `{"object":"list","data":[{"id":"claude-a","object":"model"},{"id":"claude-b"},{"id":"claude-router-6770"},{"id":"gpt-5"}]}`
)

func TestModelsMerged(t *testing.T) {
	for mode, want := range map[string][]string{
		// claude-b would be routed to Anthropic in split mode, so it is not listed.
		"split": {"claude-a", "claude-router-6770", "gpt-5"},
		"basic": {"claude-a", "claude-b", "claude-router-6770", "gpt-5"},
	} {
		status, data := models(t, Config{Mode: mode}, reply(200, anthropicList), reply(200, altList))
		if status != 200 || !slices.Equal(ids(data), want) {
			t.Fatalf("%s: %d %v", mode, status, ids(data))
		}
		last := data[len(data)-1]
		if data[0]["display_name"] != "Claude A" || last["type"] != "model" || last["display_name"] != "gpt-5" || last["created_at"] == nil {
			t.Errorf("%s: %v", mode, data)
		}
	}
}

func TestModelsRequests(t *testing.T) {
	check := func(name, auth, litellm, limit string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			h := r.Header
			if h.Get("Authorization") != auth || h.Get("X-Litellm-Api-Key") != litellm || r.URL.Query().Get("limit") != limit || h.Get("Accept-Encoding") == "br" {
				t.Errorf("%s got %v %s", name, h, r.URL.RawQuery)
			}
			io.WriteString(w, `{"data":[]}`)
		}
	}
	models(t, Config{Mode: "split", DropOAuthBeta: true},
		check("anthropic", "Bearer oauth-token", "", "1000"),
		check("alt", "", "sk-litellm", "1000"))
}

func TestModelsKeepAnthropicAPIKeyFromAlt(t *testing.T) {
	var anthropicKey, altKey string
	backend := func(key *string) *url.URL {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*key = r.Header.Get("X-Api-Key")
			io.WriteString(w, `{"data":[]}`)
		}))
		t.Cleanup(s.Close)
		u, _ := url.Parse(s.URL)
		return u
	}
	cfg := Config{Mode: "split", DropOAuthBeta: true, AltBase: backend(&altKey)}
	p := httptest.NewServer(NewProxy(cfg, backend(&anthropicKey), http.DefaultTransport))
	defer p.Close()
	req, _ := http.NewRequest("GET", p.URL+"/v1/models", nil)
	req.Header.Set("X-Api-Key", "sk-ant-fake")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if anthropicKey != "sk-ant-fake" || altKey != "" {
		t.Errorf("anthropic got key %q, alt got %q", anthropicKey, altKey)
	}
}

func TestModelsOneSideFails(t *testing.T) {
	status, data := models(t, Config{Mode: "split"}, reply(200, anthropicList), reply(401, `{}`))
	if status != 200 || !slices.Equal(ids(data), []string{"claude-a"}) {
		t.Errorf("alt down: %d %v", status, ids(data))
	}
	status, data = models(t, Config{Mode: "split"}, reply(401, `{}`), reply(200, altList))
	if status != 200 || !slices.Equal(ids(data), []string{"claude-router-6770", "gpt-5"}) {
		t.Errorf("anthropic down: %d %v", status, ids(data))
	}
	if status, _ = models(t, Config{Mode: "split"}, reply(401, `{}`), reply(500, `{}`)); status != 401 {
		t.Errorf("both down: %d", status)
	}
}
