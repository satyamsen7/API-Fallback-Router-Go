package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ============================================================
//  Hardcoded local API key — change this if you want.
//  This is the key your OpenAI-compatible client (Codex, etc.)
//  sends as Authorization: Bearer <key>. It does NOT touch the
//  upstream providers.
// ============================================================
const LocalAPIKey = "sk_Dsr21nIU2DGmYbSBE3DLrHVASLB3w7XkAASKTTqDlA0"

// ---------------- config types ----------------

type ProviderCfg struct {
	Name     string   `json:"name"`
	BaseURL  string   `json:"base_url"`
	APIKey   string   `json:"api_key"`
	Models   []string `json:"models"`
	Priority int      `json:"priority"`
}

type Config struct {
	Listen                string        `json:"listen"`
	PublicURL             string        `json:"public_url"`
	LogRequests           bool          `json:"log_requests"`
	CooldownSeconds       int           `json:"cooldown_seconds"`
	RequestTimeoutSeconds int           `json:"request_timeout_seconds"`
	Providers             []ProviderCfg `json:"providers"`
}

type Provider struct {
	Cfg         ProviderCfg
	modelSet    map[string]struct{}
	cooldownEnd atomic.Int64
	rr          atomic.Uint64
	inflight    atomic.Int64
}

func (p *Provider) Available(now time.Time) bool {
	end := p.cooldownEnd.Load()
	return end == 0 || now.UnixNano() >= end
}

func (p *Provider) HandlesModel(model string) bool {
	if len(p.modelSet) == 0 || model == "" {
		return true
	}
	_, ok := p.modelSet[strings.ToLower(model)]
	return ok
}

func (p *Provider) MarkCooldown(d time.Duration) {
	end := time.Now().Add(d).UnixNano()
	for {
		cur := p.cooldownEnd.Load()
		if end <= cur {
			return
		}
		if p.cooldownEnd.CompareAndSwap(cur, end) {
			return
		}
	}
}

func (p *Provider) ClearCooldown() { p.cooldownEnd.Store(0) }

type Registry struct {
	mu        sync.RWMutex
	providers []*Provider
}

func loadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8787"
	}
	if c.CooldownSeconds <= 0 {
		c.CooldownSeconds = 30
	}
	if c.RequestTimeoutSeconds <= 0 {
		c.RequestTimeoutSeconds = 300
	}
	if len(c.Providers) == 0 {
		return nil, fmt.Errorf("no providers configured in %s", path)
	}
	return &c, nil
}

func buildRegistry(cfg *Config) *Registry {
	provs := make([]*Provider, 0, len(cfg.Providers))
	for _, pc := range cfg.Providers {
		pc.BaseURL = strings.TrimRight(pc.BaseURL, "/")
		set := make(map[string]struct{}, len(pc.Models))
		for _, m := range pc.Models {
			set[strings.ToLower(strings.TrimSpace(m))] = struct{}{}
		}
		provs = append(provs, &Provider{Cfg: pc, modelSet: set})
	}
	sort.SliceStable(provs, func(i, j int) bool {
		return provs[i].Cfg.Priority < provs[j].Cfg.Priority
	})
	return &Registry{providers: provs}
}

func (r *Registry) Candidates(model string) []*Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	now := time.Now()
	var avail, cooling []*Provider
	for _, p := range r.providers {
		if !p.HandlesModel(model) {
			continue
		}
		if p.Available(now) {
			avail = append(avail, p)
		} else {
			cooling = append(cooling, p)
		}
	}
	rotate := func(list []*Provider) []*Provider {
		if len(list) <= 1 {
			return list
		}
		out := make([]*Provider, 0, len(list))
		byPrio := map[int][]*Provider{}
		order := []int{}
		for _, p := range list {
			if _, ok := byPrio[p.Cfg.Priority]; !ok {
				order = append(order, p.Cfg.Priority)
			}
			byPrio[p.Cfg.Priority] = append(byPrio[p.Cfg.Priority], p)
		}
		for _, prio := range order {
			group := byPrio[prio]
			if len(group) == 1 {
				out = append(out, group[0])
				continue
			}
			idx := int(group[0].rr.Add(1)-1) % len(group)
			out = append(out, group[idx:]...)
			out = append(out, group[:idx]...)
		}
		return out
	}
	return append(rotate(avail), rotate(cooling)...)
}

func (r *Registry) All() []*Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Provider, len(r.providers))
	copy(out, r.providers)
	return out
}

// ---------------- router / proxy ----------------

type Router struct {
	Cfg    *Config
	Reg    *Registry
	Client *http.Client
}

func newRouter(cfg *Config, reg *Registry) *Router {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   50,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &Router{
		Cfg: cfg,
		Reg: reg,
		Client: &http.Client{
			Transport: transport,
			Timeout:   time.Duration(cfg.RequestTimeoutSeconds) * time.Second,
		},
	}
}

func (rt *Router) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", rt.handleHealth)
	mux.HandleFunc("/status", rt.handleStatus)
	mux.HandleFunc("/", rt.handleProxy)
	return mux
}

func (rt *Router) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

func (rt *Router) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	now := time.Now()
	type row struct {
		Name        string   `json:"name"`
		BaseURL     string   `json:"base_url"`
		Models      []string `json:"models"`
		Priority    int      `json:"priority"`
		Available   bool     `json:"available"`
		CooldownEnd string   `json:"cooldown_end,omitempty"`
		Inflight    int64    `json:"inflight"`
	}
	out := []row{}
	for _, p := range rt.Reg.All() {
		r := row{
			Name:      p.Cfg.Name,
			BaseURL:   p.Cfg.BaseURL,
			Models:    p.Cfg.Models,
			Priority:  p.Cfg.Priority,
			Available: p.Available(now),
			Inflight:  p.inflight.Load(),
		}
		if end := p.cooldownEnd.Load(); end != 0 && !p.Available(now) {
			r.CooldownEnd = time.Unix(0, end).Format(time.RFC3339)
		}
		out = append(out, r)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"providers": out})
}

func checkAuth(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if !strings.HasPrefix(h, p) {
		return false
	}
	got := strings.TrimSpace(h[len(p):])
	return subtle.ConstantTimeCompare([]byte(got), []byte(LocalAPIKey)) == 1
}

var retriableStatuses = map[int]bool{
	408: true, 409: true, 425: true, 429: true,
	500: true, 502: true, 503: true, 504: true, 522: true, 524: true,
}

func (rt *Router) handleProxy(w http.ResponseWriter, r *http.Request) {
	if !checkAuth(r) {
		http.Error(w, `{"error":{"message":"invalid api key","type":"invalid_request_error"}}`, http.StatusUnauthorized)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") && r.URL.Path != "/v1" {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}
	r.Body.Close()

	model := extractModel(body)

	if r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || strings.HasPrefix(r.URL.Path, "/v1/models/")) {
		rt.serveModels(w)
		return
	}

	candidates := rt.Reg.Candidates(model)
	if len(candidates) == 0 {
		http.Error(w, `{"error":{"message":"no provider configured for requested model","type":"router_error"}}`, http.StatusBadGateway)
		return
	}

	var lastErr string
	var lastStatus int
	tried := make([]string, 0, len(candidates))

	for _, p := range candidates {
		tried = append(tried, p.Cfg.Name)
		status, retryable, msg := rt.tryProvider(w, r, body, p)
		if !retryable {
			if rt.Cfg.LogRequests {
				log.Printf("%s %s model=%q -> %s status=%d tried=%v", r.Method, r.URL.Path, model, p.Cfg.Name, status, tried)
			}
			return
		}
		lastErr = msg
		lastStatus = status
		if rt.Cfg.LogRequests {
			log.Printf("retry: %s failed status=%d msg=%s", p.Cfg.Name, status, truncate(msg, 200))
		}
	}

	body503, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"message": fmt.Sprintf("all upstream providers failed (last status %d): %s", lastStatus, truncate(lastErr, 300)),
			"type":    "router_error",
			"tried":   tried,
		},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	w.Write(body503)
}

func (rt *Router) tryProvider(w http.ResponseWriter, r *http.Request, body []byte, p *Provider) (int, bool, string) {
	url := p.Cfg.BaseURL + strings.TrimPrefix(r.URL.Path, "/v1")
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}

	ctx, cancel := context.WithTimeout(r.Context(), time.Duration(rt.Cfg.RequestTimeoutSeconds)*time.Second)
	req, err := http.NewRequestWithContext(ctx, r.Method, url, bytes.NewReader(body))
	if err != nil {
		cancel()
		return 0, true, "build req: " + err.Error()
	}

	for k, vv := range r.Header {
		switch strings.ToLower(k) {
		case "host", "authorization", "content-length", "connection",
			"proxy-connection", "keep-alive", "transfer-encoding", "upgrade":
			continue
		}
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Authorization", "Bearer "+p.Cfg.APIKey)
	if req.Header.Get("Content-Type") == "" && len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}

	p.inflight.Add(1)
	resp, err := rt.Client.Do(req)
	if err != nil {
		p.inflight.Add(-1)
		cancel()
		p.MarkCooldown(time.Duration(rt.Cfg.CooldownSeconds) * time.Second)
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return 0, false, "client canceled"
		}
		return 0, true, "network: " + err.Error()
	}

	if retriableStatuses[resp.StatusCode] {
		peek, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		p.inflight.Add(-1)
		cancel()
		cd := parseRetryAfter(resp.Header.Get("Retry-After"))
		if cd <= 0 {
			cd = time.Duration(rt.Cfg.CooldownSeconds) * time.Second
		}
		p.MarkCooldown(cd)
		return resp.StatusCode, true, string(peek)
	}

	defer func() {
		resp.Body.Close()
		p.inflight.Add(-1)
		cancel()
	}()

	if resp.StatusCode < 400 {
		p.ClearCooldown()
	}

	for k, vv := range resp.Header {
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "transfer-encoding", "upgrade":
			continue
		}
		for _, v := range vv {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Router-Provider", p.Cfg.Name)
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return resp.StatusCode, false, "client write: " + werr.Error()
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return resp.StatusCode, false, "upstream read: " + rerr.Error()
		}
	}
	return resp.StatusCode, false, ""
}

func (rt *Router) serveModels(w http.ResponseWriter) {
	seen := map[string]struct{}{}
	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	var data []modelObj
	for _, p := range rt.Reg.All() {
		for _, m := range p.Cfg.Models {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			data = append(data, modelObj{ID: m, Object: "model", OwnedBy: p.Cfg.Name})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

func extractModel(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	return probe.Model
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		d := time.Until(t)
		if d < 0 {
			return 0
		}
		return d
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ---------------- entry point ----------------

func main() {
	cfgPath := flag.String("config", "providers.json", "path to providers config JSON")
	flag.Parse()

	if _, err := os.Stat(*cfgPath); os.IsNotExist(err) {
		log.Fatalf("config file %q not found. Create it with your upstream providers.", *cfgPath)
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	reg := buildRegistry(cfg)
	rt := newRouter(cfg, reg)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           rt.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	publicURL := cfg.PublicURL
	if publicURL == "" {
		listen := cfg.Listen
		if strings.HasPrefix(listen, ":") {
			listen = "127.0.0.1" + listen
		} else if strings.HasPrefix(listen, "0.0.0.0:") {
			listen = "127.0.0.1:" + strings.TrimPrefix(listen, "0.0.0.0:")
		}
		publicURL = "http://" + listen + "/v1"
	}

	log.Printf("============================================================")
	log.Printf(" API Fallback Router — OpenAI-compatible")
	log.Printf("------------------------------------------------------------")
	log.Printf(" Base URL : %s", publicURL)
	log.Printf(" API Key  : %s", LocalAPIKey)
	log.Printf(" Providers loaded : %d", len(reg.All()))
	for _, p := range reg.All() {
		models := "*"
		if len(p.Cfg.Models) > 0 {
			models = strings.Join(p.Cfg.Models, ",")
		}
		log.Printf("   - [prio %d] %s  %s  models=%s", p.Cfg.Priority, p.Cfg.Name, p.Cfg.BaseURL, models)
	}
	log.Printf("============================================================")
	log.Printf(" Use these in your Codex/OpenAI client:")
	log.Printf("   OPENAI_BASE_URL=%s", publicURL)
	log.Printf("   OPENAI_API_KEY=%s", LocalAPIKey)
	log.Printf("============================================================")

	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	log.Println("shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
}
