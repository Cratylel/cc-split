package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
	"time"
)

// toAnthropic reports whether split mode sends model to Anthropic. LiteLLM lists
// its non-Claude models to Claude Code as claude-router-*, which stay with it.
func toAnthropic(model string) bool {
	return strings.HasPrefix(model, "claude-") && !strings.HasPrefix(model, "claude-router-")
}

type modelList struct {
	Data    []map[string]any `json:"data"`
	HasMore bool             `json:"has_more"`
	FirstID string           `json:"first_id,omitempty"`
	LastID  string           `json:"last_id,omitempty"`
}

type upstreamModels struct {
	list   modelList
	status int
	body   []byte
	err    error
}

// fetchModels sends r to the upstream behind p, with the same header rewrites.
func fetchModels(r *http.Request, p *httputil.ReverseProxy) (res upstreamModels) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out := r.Clone(ctx)
	out.RequestURI = ""
	// Without Accept-Encoding the transport handles compression itself.
	for _, h := range []string{"Accept-Encoding", "Connection", "Upgrade"} {
		out.Header.Del(h)
	}
	// One page holds everything; the client's paging cannot span two upstreams.
	q := out.URL.Query()
	q.Del("after_id")
	q.Del("before_id")
	q.Set("limit", "1000")
	out.URL.RawQuery = q.Encode()
	p.Rewrite(&httputil.ProxyRequest{In: r, Out: out})

	transport := p.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := transport.RoundTrip(out)
	if err != nil {
		res.err = err
		return res
	}
	defer resp.Body.Close()
	res.status = resp.StatusCode
	res.body, res.err = io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if res.err == nil && res.status != http.StatusOK {
		res.err = fmt.Errorf("status %d", res.status)
	}
	if res.err == nil {
		res.err = json.Unmarshal(res.body, &res.list)
	}
	return res
}

// serveModels answers GET /v1/models with both upstreams' lists. If only one
// upstream works, its models are returned alone.
func serveModels(w http.ResponseWriter, r *http.Request, cfg Config, anthropic, alt *httputil.ReverseProxy) {
	altCh := make(chan upstreamModels, 1)
	go func() { altCh <- fetchModels(r, alt) }()
	a := fetchModels(r, anthropic)
	b := <-altCh

	for name, err := range map[string]error{"anthropic": a.err, "alt": b.err} {
		if err != nil {
			log.Printf("GET /v1/models: %s: %v", name, err)
		}
	}
	if a.err != nil && b.err != nil {
		status := cmp.Or(a.status, http.StatusBadGateway)
		if status == http.StatusOK {
			status = http.StatusBadGateway
		}
		http.Error(w, cmp.Or(string(a.body), errors.Join(a.err, b.err).Error()), status)
		return
	}

	merged := modelList{Data: []map[string]any{}}
	seen := map[string]bool{}
	add := func(res upstreamModels, isAlt bool) {
		if res.err != nil {
			return
		}
		for _, m := range res.list.Data {
			id, _ := m["id"].(string)
			// In split mode an alt claude-* model could never be reached.
			if id == "" || seen[id] || (isAlt && cfg.Mode == "split" && toAnthropic(id)) {
				continue
			}
			seen[id] = true
			// Fill in the Anthropic fields an OpenAI-style entry lacks.
			for field, value := range map[string]string{"type": "model", "display_name": id, "created_at": "1970-01-01T00:00:00Z"} {
				if _, ok := m[field]; !ok {
					m[field] = value
				}
			}
			merged.Data = append(merged.Data, m)
		}
	}
	add(a, false)
	add(b, true)
	var names upstreamModels
	for _, name := range slices.Sorted(maps.Keys(cfg.Aliases)) {
		names.list.Data = append(names.list.Data, map[string]any{"id": name})
	}
	add(names, false)
	if n := len(merged.Data); n > 0 {
		merged.FirstID, _ = merged.Data[0]["id"].(string)
		merged.LastID, _ = merged.Data[n-1]["id"].(string)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(merged)
}
