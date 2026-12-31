// cc-split intercepts Claude Code's traffic to api.anthropic.com and sends
// /v1/messages calls to another API base, such as LiteLLM.
package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const host = "api.anthropic.com"

type Config struct {
	Mode          string // "basic" or "split"
	AltBase       *url.URL
	AltAPIKey     string // replaces the client's credentials on the alt route
	DropOAuthBeta bool
	Aliases       map[string]string // alias to real model name
}

func NewProxy(cfg Config, anthropicURL *url.URL, anthropicTransport http.RoundTripper) http.Handler {
	anthropic := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(anthropicURL)
			r.Out.Header.Del("X-Litellm-Api-Key") // not Anthropic's to see
		},
		Transport:     anthropicTransport,
		FlushInterval: -1,
	}
	alt := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(cfg.AltBase)
			if cfg.DropOAuthBeta {
				r.Out.Header.Del("Authorization") // carries the OAuth token
				if strings.Contains(strings.Join(r.Out.Header.Values("X-Api-Key"), ","), "sk-ant-") {
					r.Out.Header.Del("X-Api-Key") // an Anthropic API key login; any other key is meant for ALT_BASE
				}
				dropOAuthBeta(r.Out.Header)
			}
			if cfg.AltAPIKey != "" {
				r.Out.Header.Set("Authorization", "Bearer "+cfg.AltAPIKey)
				r.Out.Header.Set("X-Api-Key", cfg.AltAPIKey)
			}
		},
		FlushInterval: -1,
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			serveModels(w, r, cfg, anthropic, alt)
			return
		}
		start := time.Now()
		route, proxy, model := "anthropic", anthropic, ""
		var body []byte
		if r.URL.Path == "/v1/messages" || strings.HasPrefix(r.URL.Path, "/v1/messages/") {
			route, proxy = "alt", alt
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "reading request body: "+err.Error(), http.StatusBadRequest)
				return
			}
			var aliased bool
			model, body, aliased = resolveModel(body, cfg.Aliases) // no model means alt
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			if cfg.Mode == "split" && !aliased && toAnthropic(model) {
				route, proxy = "anthropic", anthropic
			}
		}
		rec := &statusRecorder{ResponseWriter: w}
		refuse := route == "alt" && usesThread(r.URL.Path, body)
		defer func() {
			log.Printf("%s %s model=%q -> %s %d %s", r.Method, r.URL.Path, model, route, rec.status, time.Since(start).Round(time.Millisecond))
		}()
		if refuse {
			refuseThread(rec)
			return
		}
		proxy.ServeHTTP(rec, r)
	})
}

// usesThread reports whether a request relies on a server-side message thread.
func usesThread(path string, body []byte) bool {
	if strings.HasPrefix(path, "/v1/messages/threads/") {
		return true
	}
	var req struct {
		Thread map[string]any `json:"thread"`
	}
	return json.Unmarshal(body, &req) == nil && req.Thread != nil
}

// refuseThread answers as Anthropic does for a model without threads, so the
// client resends without one. Other APIs cannot hold Anthropic's threads, and a
// gateway's wrapped version of this error hides the error code.
func refuseThread(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"message threads are not supported for this model. Send the request without thread.","details":{"error_code":"thread_unsupported_request"}}}`)
}

// dropOAuthBeta removes oauth-* flags from anthropic-beta.
func dropOAuthBeta(h http.Header) {
	var keep []string
	for _, v := range h.Values("Anthropic-Beta") {
		for _, flag := range strings.Split(v, ",") {
			if flag = strings.TrimSpace(flag); flag != "" && !strings.HasPrefix(flag, "oauth-") {
				keep = append(keep, flag)
			}
		}
	}
	h.Del("Anthropic-Beta")
	if len(keep) > 0 {
		h.Set("Anthropic-Beta", strings.Join(keep, ","))
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets ReverseProxy flush and hijack the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// upstreamTransport dials the real API even though /etc/hosts points its name here.
func upstreamTransport(dnsServer, fixedIP string) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		name, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ip := fixedIP
		if ip == "" {
			resolved, err := lookupA(ctx, dnsServer, name)
			if err != nil {
				return nil, err
			}
			ip = resolved.String()
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
	}
	return t
}

func main() {
	log.SetFlags(log.LstdFlags)
	certDir := cmp.Or(os.Getenv("CERT_DIR"), "certs")

	if len(os.Args) > 1 {
		if os.Args[1] != "init-ca" || len(os.Args) > 2 {
			log.Fatalf("usage: %s [init-ca]", os.Args[0])
		}
		if err := InitCA(certDir); err != nil {
			log.Fatal(err)
		}
		log.Printf("CA ready: %s/ca.pem", certDir)
		return
	}

	cfg := Config{
		Mode:      cmp.Or(os.Getenv("MODE"), "basic"),
		AltAPIKey: os.Getenv("ALT_API_KEY"),
	}
	if cfg.Mode != "basic" && cfg.Mode != "split" {
		log.Fatalf("MODE must be basic or split, got %q", cfg.Mode)
	}
	altBase, err := url.Parse(os.Getenv("ALT_BASE"))
	if err != nil || altBase.Host == "" || (altBase.Scheme != "http" && altBase.Scheme != "https") {
		log.Fatal("ALT_BASE must be an http(s) URL, e.g. http://localhost:4000")
	}
	if altBase.Hostname() == host {
		log.Fatalf("ALT_BASE must not be %s", host)
	}
	cfg.AltBase = altBase
	if v := os.Getenv("DROP_OAUTH_BETA"); v != "" {
		if cfg.DropOAuthBeta, err = strconv.ParseBool(v); err != nil {
			log.Fatalf("DROP_OAUTH_BETA: %v", err)
		}
	}

	if cfg.Aliases, err = parseAliases(os.Getenv("MODEL_ALIASES")); err != nil {
		log.Fatalf("MODEL_ALIASES: %v", err)
	}

	leaf, err := LeafCert(certDir, host)
	if err != nil {
		log.Fatalf("loading CA (run `%s init-ca` first): %v", os.Args[0], err)
	}
	upstream := upstreamTransport(cmp.Or(os.Getenv("UPSTREAM_DNS"), "1.1.1.1:53"), os.Getenv("UPSTREAM_IP"))
	server := &http.Server{
		Addr:              cmp.Or(os.Getenv("LISTEN"), "127.0.0.1:443"),
		Handler:           NewProxy(cfg, &url.URL{Scheme: "https", Host: host}, upstream),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{leaf}},
		ReadHeaderTimeout: 30 * time.Second,
	}
	log.Printf("listening on %s, mode=%s, alt=%s", server.Addr, cfg.Mode, altBase.Redacted())
	log.Fatal(server.ListenAndServeTLS("", ""))
}
