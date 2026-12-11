package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/evanw/esbuild/pkg/api"
)

// ProxyRule defines a dev-server reverse proxy rule for a URL path prefix.
type ProxyRule struct {
	Prefix      string
	Target      *url.URL
	StripPrefix bool
}

type proxyFlag []ProxyRule

func (p *proxyFlag) String() string {
	if p == nil || len(*p) == 0 {
		return ""
	}
	parts := make([]string, 0, len(*p))
	for _, r := range *p {
		sep := "="
		if r.StripPrefix {
			sep = "=>"
		}
		parts = append(parts, r.Prefix+sep+r.Target.String())
	}
	return strings.Join(parts, ",")
}

func (p *proxyFlag) Set(val string) error {
	rule, err := parseProxyRule(val)
	if err != nil {
		return err
	}
	*p = append(*p, rule)
	return nil
}

// parseProxyRule parses a -proxy flag value:
//   - "/prefix=https://target"  forwards requests preserving /prefix
//   - "/prefix=>https://target" forwards requests stripping /prefix
func parseProxyRule(spec string) (ProxyRule, error) {
	spec = strings.TrimSpace(spec)
	var rawPrefix, rawTarget string
	var strip bool
	if p, t, ok := strings.Cut(spec, "=>"); ok {
		rawPrefix, rawTarget, strip = strings.TrimSpace(p), strings.TrimSpace(t), true
	} else if p, t, ok := strings.Cut(spec, "="); ok {
		rawPrefix, rawTarget, strip = strings.TrimSpace(p), strings.TrimSpace(t), false
	} else {
		return ProxyRule{}, fmt.Errorf("invalid proxy rule %q: expected /prefix=https://target or /prefix=>https://target", spec)
	}

	if !strings.HasPrefix(rawPrefix, "/") {
		return ProxyRule{}, fmt.Errorf("invalid proxy prefix %q: must start with '/'", rawPrefix)
	}
	prefix := strings.TrimRight(rawPrefix, "/")
	if prefix == "" {
		return ProxyRule{}, fmt.Errorf("invalid proxy prefix %q: cannot proxy root '/'", rawPrefix)
	}
	target, err := url.Parse(rawTarget)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return ProxyRule{}, fmt.Errorf("invalid proxy target %q for prefix %q", rawTarget, prefix)
	}
	return ProxyRule{
		Prefix:      prefix,
		Target:      target,
		StripPrefix: strip,
	}, nil
}

// DevOptions configures the native Go `spa dev` HMR development server.
type DevOptions struct {
	BuildOptions
	Host      string
	Port      string
	APIOrigin string
	Proxies   []ProxyRule
}

func runDevCLI(args []string) {
	fs := flag.NewFlagSet("dev", flag.ExitOnError)
	var opts DevOptions
	var aliases aliasFlag
	var proxies proxyFlag
	defaultPort := os.Getenv("PORT")
	if defaultPort == "" {
		defaultPort = "3000"
	}
	defaultAPI := os.Getenv("HANZO_API_ORIGIN")
	if defaultAPI == "" {
		defaultAPI = "https://api.hanzo.ai"
	}

	fs.StringVar(&opts.Root, "root", ".", "Project root directory")
	fs.StringVar(&opts.Entry, "entry", "", "Entry file (auto-detects index.html script or src/main.tsx, src/index.tsx, src/main.ts, src/index.ts)")
	fs.StringVar(&opts.OutDir, "out", "dist", "Output directory")
	fs.StringVar(&opts.BasePath, "base-path", "/", "URL base path prefix for emitted assets and config.json (e.g. /admin)")
	fs.StringVar(&opts.Title, "title", "", "HTML document title (defaults to package.json name or \"Hanzo\")")
	fs.StringVar(&opts.PublicDir, "public", "", "Static public directory to copy into out (defaults to <root>/public if present)")
	fs.StringVar(&opts.HTMLFile, "html", "", "Custom HTML template file (defaults to <root>/index.html if present)")
	fs.Var(&aliases, "alias", "Repeatable module alias mapping from=to (relative paths resolve against -root)")
	fs.StringVar(&opts.SourceMap, "sourcemap", "inline", "Source map mode: inline, linked, external, none")
	fs.StringVar(&opts.Host, "host", "127.0.0.1", "Dev server bind host")
	fs.StringVar(&opts.Port, "port", defaultPort, "Dev server port")
	fs.StringVar(&opts.APIOrigin, "api", defaultAPI, "Upstream API origin for /v1/* and /zap/* proxy (defaults to HANZO_API_ORIGIN or https://api.hanzo.ai)")
	fs.Var(&proxies, "proxy", "Repeatable reverse proxy rule: /prefix=https://target (keep prefix) or /prefix=>https://target (strip prefix)")
	_ = fs.Parse(args)
	if len(aliases) > 0 {
		opts.Aliases = map[string]string(aliases)
	}
	if len(proxies) > 0 {
		opts.Proxies = []ProxyRule(proxies)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := RunDev(ctx, opts); err != nil {
		log.Fatalf("spa dev: %v", err)
	}
}

// RunDev starts esbuild in watch mode with live SSE reload on /__gui_hmr,
// /v1/* proxying to APIOrigin, and SPA serving from outDir.
func RunDev(ctx context.Context, opts DevOptions) error {
	opts.Dev = true
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.Port == "" {
		opts.Port = "3000"
	}
	if opts.APIOrigin == "" {
		opts.APIOrigin = envOr("HANZO_API_ORIGIN", "https://api.hanzo.ai")
	}

	cfg, err := resolveBuildConfig(opts.BuildOptions)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(cfg.outDir, "assets"), 0o755); err != nil {
		return fmt.Errorf("mkdir assets: %w", err)
	}
	if err := copyStaticAssets(cfg); err != nil {
		return err
	}
	if err := writeBuildConfig(cfg.outDir); err != nil {
		return fmt.Errorf("write config.json: %w", err)
	}

	hub := newHMRHub()
	esOpts := createEsbuildOptions(cfg)
	esOpts.Plugins = append(esOpts.Plugins, hmrNotifyPlugin(cfg, hub))

	esCtx, ctxErr := api.Context(esOpts)
	if ctxErr != nil {
		return fmt.Errorf("esbuild context: %s", ctxErr.Error())
	}
	defer esCtx.Dispose()

	if err := esCtx.Watch(api.WatchOptions{}); err != nil {
		return fmt.Errorf("esbuild watch: %w", err)
	}

	handler, err := newDevHandler(cfg.outDir, hub, opts.APIOrigin, opts.Proxies...)
	if err != nil {
		return err
	}
	if cfg.basePath != "/" {
		handler = stripDevBasePath(cfg.basePath, handler)
	}

	addr := opts.Host + ":" + opts.Port
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("spa dev: http://%s (root=%s, out=%s, api=%s)", addr, cfg.absRoot, cfg.outDir, opts.APIOrigin)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func hmrNotifyPlugin(cfg resolvedBuildConfig, hub *hmrHub) api.Plugin {
	return api.Plugin{
		Name: "hanzo-gui-hmr-notify",
		Setup: func(build api.PluginBuild) {
			build.OnEnd(func(result *api.BuildResult) (api.OnEndResult, error) {
				if len(result.Errors) > 0 {
					return api.OnEndResult{}, nil
				}
				jsEntry := cfg.basePath + "assets/main.js"
				var cssEntries []string
				if result.Metafile != "" {
					if js, css, _, _, err := parseBuildMetafile(result.Metafile, cfg.absRoot, cfg.outDir, cfg.entryPath, cfg.basePath); err == nil {
						jsEntry = js
						cssEntries = css
					}
				}
				htmlDoc, err := renderHTMLDocument(cfg.htmlTemplate, htmlRenderParams{
					Title:      cfg.title,
					BasePath:   cfg.basePath,
					JSEntry:    jsEntry,
					CSSEntries: cssEntries,
					DevHMR:     true,
				})
				if err != nil {
					log.Printf("spa dev: render html: %v", err)
					return api.OnEndResult{}, nil
				}
				if err := writeSPAShells(cfg.outDir, htmlDoc); err != nil {
					log.Printf("spa dev: write shells: %v", err)
					return api.OnEndResult{}, nil
				}
				hub.Broadcast()
				log.Printf("spa dev: rebuilt -> %s (css=%d)", jsEntry, len(cssEntries))
				return api.OnEndResult{}, nil
			})
		},
	}
}

type hmrHub struct {
	mu      sync.Mutex
	clients map[chan struct{}]struct{}
}

func newHMRHub() *hmrHub {
	return &hmrHub{
		clients: make(map[chan struct{}]struct{}),
	}
}

func (h *hmrHub) subscribe() (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.clients, ch)
		h.mu.Unlock()
	}
}

func (h *hmrHub) Broadcast() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (h *hmrHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(":\n\n"))
	flusher.Flush()

	ch, unsubscribe := h.subscribe()
	defer unsubscribe()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			if _, err := w.Write([]byte("data: reload\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func newReverseProxy(rule ProxyRule) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			if rule.StripPrefix {
				stripped := strings.TrimPrefix(pr.In.URL.Path, rule.Prefix)
				if stripped == "" {
					stripped = "/"
				} else if !strings.HasPrefix(stripped, "/") {
					stripped = "/" + stripped
				}
				pr.Out.URL.Path = stripped
				pr.Out.URL.RawPath = ""
				if pr.In.URL.RawPath != "" {
					if rawStripped := strings.TrimPrefix(pr.In.URL.RawPath, rule.Prefix); rawStripped != pr.In.URL.RawPath {
						if rawStripped == "" {
							rawStripped = "/"
						} else if !strings.HasPrefix(rawStripped, "/") {
							rawStripped = "/" + rawStripped
						}
						pr.Out.URL.RawPath = rawStripped
					}
				}
			}
			pr.SetURL(rule.Target)
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error":  fmt.Sprintf("proxy upstream unreachable at %s", rule.Target.String()),
				"detail": err.Error(),
			})
		},
	}
}

func stripDevBasePath(basePath string, next http.Handler) http.Handler {
	prefix := strings.TrimSuffix(normalizeBasePath(basePath), "/")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			r2 := r.Clone(r.Context())
			trimmed := strings.TrimPrefix(r.URL.Path, prefix)
			if trimmed == "" {
				trimmed = "/"
			}
			r2.URL.Path = trimmed
			next.ServeHTTP(w, r2)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newDevHandler(outDir string, hub *hmrHub, apiOrigin string, proxies ...ProxyRule) (http.Handler, error) {
	upstream, err := url.Parse(apiOrigin)
	if err != nil || upstream.Scheme == "" || upstream.Host == "" {
		return nil, fmt.Errorf("invalid api origin %q", apiOrigin)
	}

	mux := http.NewServeMux()
	mux.Handle("/__gui_hmr", hub)

	registered := map[string]bool{}
	for _, rule := range proxies {
		if rule.Prefix == "" || rule.Prefix == "/" || rule.Target == nil {
			return nil, fmt.Errorf("invalid proxy rule: prefix=%q target=%v", rule.Prefix, rule.Target)
		}
		if registered[rule.Prefix] {
			continue
		}
		registered[rule.Prefix] = true
		rp := newReverseProxy(rule)
		mux.Handle(rule.Prefix, rp)
		mux.Handle(rule.Prefix+"/", rp)
	}

	apiProxy := newReverseProxy(ProxyRule{Prefix: "/v1", Target: upstream, StripPrefix: false})
	if !registered["/v1"] {
		mux.Handle("/v1", apiProxy)
		mux.Handle("/v1/", apiProxy)
	}
	if !registered["/zap"] {
		mux.Handle("/zap/", apiProxy)
	}

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`{"status":"ok","mode":"dev"}`))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		serveDevStatic(w, r, outDir)
	})
	return mux, nil
}

func serveDevStatic(w http.ResponseWriter, r *http.Request, root string) {
	clean := filepath.Clean(r.URL.Path)
	path := filepath.Join(root, clean)

	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, path)
		return
	}
	idx := filepath.Join(path, "index.html")
	if fi, err := os.Stat(idx); err == nil && !fi.IsDir() {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, idx)
		return
	}
	if assetExtensions[strings.ToLower(filepath.Ext(clean))] || strings.HasPrefix(clean, "/img/") || strings.HasPrefix(clean, "/fonts/") {
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, filepath.Join(root, "index.html"))
}
