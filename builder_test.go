package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/evanw/esbuild/pkg/api"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestBuildHanzoGuiEndToEnd(t *testing.T) {
	workspace := t.TempDir()
	// Put node_modules at monorepo root, app under apps/web, to verify upward walk.
	nm := filepath.Join(workspace, "node_modules")
	appRoot := filepath.Join(workspace, "apps", "web")

	// Minimal react/jsx-runtime so JSXAutomatic compiles completely offline.
	writeTestFile(t, filepath.Join(nm, "react", "package.json"), `{"name":"react","version":"19.0.0","exports":{".":"./index.js","./jsx-runtime":"./jsx-runtime.js"}}`)
	writeTestFile(t, filepath.Join(nm, "react", "index.js"), `export const createElement = (type, props, ...children) => ({ type, props, children });`)
	writeTestFile(t, filepath.Join(nm, "react", "jsx-runtime.js"), `export const jsx = (type, props) => ({ type, props }); export const jsxs = jsx; export const Fragment = Symbol("Fragment");`)

	// Canonical @hanzogui/core, @hanzogui/web, @hanzo/gui.
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "core", "package.json"), `{"name":"@hanzogui/core","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "core", "dist", "esm", "index.js"), `export const CORE_TOKEN = "SINGLETON_CORE_INSTANCE"; export const createTheme = (name) => ({ name, token: CORE_TOKEN });`)

	writeTestFile(t, filepath.Join(nm, "@hanzogui", "web", "package.json"), `{"name":"@hanzogui/web","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "web", "dist", "esm", "index.js"), `import { CORE_TOKEN } from "@hanzogui/core"; export const WEB_TOKEN = "WEB:" + CORE_TOKEN;`)

	writeTestFile(t, filepath.Join(nm, "@hanzo", "gui", "package.json"), `{"name":"@hanzo/gui","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzo", "gui", "dist", "esm", "index.js"), `import { CORE_TOKEN } from "@hanzogui/core"; import { WEB_TOKEN } from "@hanzogui/web"; export const GUI_BUNDLE = CORE_TOKEN + "|" + WEB_TOKEN; export const YStack = ({ children }) => children;`)

	// Transitive package carrying its own nested duplicate @hanzogui/core that MUST be deduped away.
	writeTestFile(t, filepath.Join(nm, "some-ui-lib", "package.json"), `{"name":"some-ui-lib","version":"1.0.0","module":"./index.js"}`)
	writeTestFile(t, filepath.Join(nm, "some-ui-lib", "node_modules", "@hanzogui", "core", "package.json"), `{"name":"@hanzogui/core","version":"0.9.0"}`)
	writeTestFile(t, filepath.Join(nm, "some-ui-lib", "node_modules", "@hanzogui", "core", "dist", "esm", "index.js"), `export const CORE_TOKEN = "DUPLICATE_CORE_SHOULD_NOT_WIN";`)
	writeTestFile(t, filepath.Join(nm, "some-ui-lib", "index.js"), `import { CORE_TOKEN } from "@hanzogui/core"; import { View } from "react-native"; export const LIB_MARKER = CORE_TOKEN + ":" + View;`)

	// @hanzogui/react-native-web-lite + subpaths + package.json + Libraries/Utilities.
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-web-lite", "package.json"), `{"name":"@hanzogui/react-native-web-lite","version":"1.2.3"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-web-lite", "dist", "esm", "index.js"), `export const View = "RNWL_LITE_MARKER";`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-web-lite", "dist", "esm", "StyleSheet.js"), `export const StyleSheet = "RNWL_STYLESHEET_SUBPATH";`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-web-lite", "Libraries", "Utilities", "codegenNativeComponent.js"), `export default function codegenNativeComponent() { return "RNWL_CODEGEN_COMPONENT"; }`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-web-lite", "Libraries", "Utilities", "codegenNativeCommand.js"), `export default function codegenNativeCommand() { return "RNWL_CODEGEN_COMMAND"; }`)

	// @hanzogui/react-native-svg.
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-svg", "package.json"), `{"name":"@hanzogui/react-native-svg","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "react-native-svg", "dist", "esm", "index.js"), `export const Svg = "RNSVG_MARKER";`)

	// @hanzo/font with ./css export pointing to ./dist/zen.css.
	writeTestFile(t, filepath.Join(nm, "@hanzo", "font", "package.json"), `{"name":"@hanzo/font","version":"1.0.0","exports":{"./css":"./dist/zen.css"}}`)
	writeTestFile(t, filepath.Join(nm, "@hanzo", "font", "dist", "zen.css"), `:root { --hanzo-font-zen: "Zen Sans", sans-serif; }\n`)

	// App files under apps/web.
	writeTestFile(t, filepath.Join(appRoot, "package.json"), `{"name":"@hanzo/test-gui-app","displayName":"Hanzo Packets"}`)
	writeTestFile(t, filepath.Join(appRoot, "public", "favicon.svg"), `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"></svg>`)
	writeTestFile(t, filepath.Join(appRoot, "src", "app.css"), `body { color: #ffffff; font-family: var(--hanzo-font-zen); }\n`)
	writeTestFile(t, filepath.Join(appRoot, "src", "components", "Greeting.tsx"), `export function Greeting() { return <div>GREETING_FROM_TILDE_ALIAS</div>; }`)
	writeTestFile(t, filepath.Join(appRoot, "src", "main.tsx"), `
import "@hanzo/font/css";
import "./app.css";
import { GUI_BUNDLE, YStack } from "@hanzo/gui";
import { CORE_TOKEN } from "@hanzogui/core";
import { LIB_MARKER } from "some-ui-lib";
import { View } from "react-native";
import { View as WebView } from "react-native-web";
import rnPkg from "react-native/package.json";
import { StyleSheet } from "react-native-web/dist/exports/StyleSheet";
import codegenComp from "react-native/Libraries/Utilities/codegenNativeComponent";
import codegenCmd from "react-native/Libraries/Utilities/codegenNativeCommand";
import { Svg } from "react-native-svg";
import { Greeting } from "~/components/Greeting";

export const boot = () => ({
  gui: GUI_BUNDLE,
  core: CORE_TOKEN,
  lib: LIB_MARKER,
  view: View,
  webView: WebView,
  rnVersion: rnPkg.version,
  sheet: StyleSheet,
  comp: codegenComp(),
  cmd: codegenCmd(),
  svg: Svg,
  el: <YStack><Greeting /></YStack>,
  env: process.env.GUI_TARGET,
});
console.log(boot());
`)

	t.Setenv("SPA_API_HOST", "https://api.hanzo.ai")
	t.Setenv("SPA_CHAIN_ID", "36963")
	t.Setenv("SPA_ADMIN_SECRET", "must-not-leak")

	res, err := RunBuild(BuildOptions{
		Root:     appRoot,
		OutDir:   "dist",
		Compress: true,
	})
	if err != nil {
		t.Fatalf("RunBuild failed: %v", err)
	}

	distDir := filepath.Join(appRoot, "dist")
	if res.OutDir != distDir {
		t.Fatalf("OutDir = %q, want %q", res.OutDir, distDir)
	}

	// Verify index.html and 404.html exist and are identical.
	idxBytes, err := os.ReadFile(filepath.Join(distDir, "index.html"))
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	notFoundBytes, err := os.ReadFile(filepath.Join(distDir, "404.html"))
	if err != nil {
		t.Fatalf("read 404.html: %v", err)
	}
	if string(idxBytes) != string(notFoundBytes) {
		t.Error("dist/404.html must be identical to dist/index.html")
	}
	idxHTML := string(idxBytes)
	for _, want := range []string{
		"<title>Hanzo Packets</title>",
		"background:#000000",
		"window.process",
		"GUI_TARGET",
		"TAMAGUI_TARGET",
		"/config.json",
		`<link rel="modulepreload" href="` + res.Manifest.EntryJS + `"`,
		`import("` + res.Manifest.EntryJS + `")`,
	} {
		if !strings.Contains(idxHTML, want) {
			t.Errorf("index.html missing %q\n%s", want, idxHTML)
		}
	}

	// Verify entry JS & CSS naming and contents.
	if !strings.HasPrefix(res.Manifest.EntryJS, "/assets/main-") || !strings.HasSuffix(res.Manifest.EntryJS, ".js") {
		t.Fatalf("unexpected EntryJS = %q", res.Manifest.EntryJS)
	}
	if len(res.Manifest.CSS) == 0 {
		t.Fatalf("expected at least 1 CSS bundle in manifest, got %+v", res.Manifest)
	}
	entryCSS := res.Manifest.CSS[0]
	if !strings.HasPrefix(entryCSS, "/assets/main-") || !strings.HasSuffix(entryCSS, ".css") {
		t.Fatalf("unexpected CSS entry = %q", entryCSS)
	}

	jsDiskPath := filepath.Join(distDir, filepath.FromSlash(strings.TrimPrefix(res.Manifest.EntryJS, "/")))
	jsRaw, err := os.ReadFile(jsDiskPath)
	if err != nil {
		t.Fatalf("read built js %s: %v", jsDiskPath, err)
	}
	jsStr := string(jsRaw)
	for _, want := range []string{
		"SINGLETON_CORE_INSTANCE",
		"RNWL_LITE_MARKER",
		"RNWL_STYLESHEET_SUBPATH",
		"RNWL_CODEGEN_COMPONENT",
		"RNWL_CODEGEN_COMMAND",
		"RNSVG_MARKER",
		"GREETING_FROM_TILDE_ALIAS",
		"1.2.3",
	} {
		if !strings.Contains(jsStr, want) {
			t.Errorf("built JS missing expected marker %q", want)
		}
	}
	if strings.Contains(jsStr, "DUPLICATE_CORE_SHOULD_NOT_WIN") {
		t.Error("nested duplicate @hanzogui/core leaked into bundle; single-instance deduping failed")
	}

	cssDiskPath := filepath.Join(distDir, filepath.FromSlash(strings.TrimPrefix(entryCSS, "/")))
	cssRaw, err := os.ReadFile(cssDiskPath)
	if err != nil {
		t.Fatalf("read built css %s: %v", cssDiskPath, err)
	}
	cssStr := string(cssRaw)
	if !strings.Contains(cssStr, "--hanzo-font-zen") || !strings.Contains(cssStr, "#fff") {
		t.Errorf("built CSS missing @hanzo/font/css or app.css rules: %s", cssStr)
	}

	// Verify public/ copy.
	if _, err := os.Stat(filepath.Join(distDir, "favicon.svg")); err != nil {
		t.Errorf("expected copied public/favicon.svg in dist: %v", err)
	}

	// Verify config.json and that it is NOT precompressed (so spa serve runtime updates work).
	cfgRaw, err := os.ReadFile(filepath.Join(distDir, "config.json"))
	if err != nil {
		t.Fatalf("read config.json: %v", err)
	}
	var cfgMap map[string]any
	if err := json.Unmarshal(cfgRaw, &cfgMap); err != nil {
		t.Fatalf("unmarshal config.json: %v", err)
	}
	if cfgMap["apiHost"] != "https://api.hanzo.ai" {
		t.Errorf("config.json apiHost = %v", cfgMap["apiHost"])
	}
	if cfgMap["chainId"].(float64) != 36963 {
		t.Errorf("config.json chainId = %v", cfgMap["chainId"])
	}
	if _, leaked := cfgMap["adminSecret"]; leaked {
		t.Error("SPA_ADMIN_SECRET must not be templated into config.json")
	}
	if _, err := os.Stat(filepath.Join(distDir, "config.json.gz")); !os.IsNotExist(err) {
		t.Error("config.json must not be precompressed")
	}

	// Verify .gz and .br precompressed siblings exist and match original JS bytes.
	if _, err := os.Stat(jsDiskPath + ".gz"); err != nil {
		t.Fatalf("expected %s.gz: %v", jsDiskPath, err)
	}
	if _, err := os.Stat(jsDiskPath + ".br"); err != nil {
		t.Fatalf("expected %s.br: %v", jsDiskPath, err)
	}

	// Verify build-manifest.json on disk.
	manifestRaw, err := os.ReadFile(filepath.Join(distDir, "build-manifest.json"))
	if err != nil {
		t.Fatalf("read build-manifest.json: %v", err)
	}
	var diskManifest BuildManifest
	if err := json.Unmarshal(manifestRaw, &diskManifest); err != nil {
		t.Fatalf("unmarshal build-manifest.json: %v", err)
	}
	if diskManifest.EntryJS != res.Manifest.EntryJS || diskManifest.AssetCount < 2 || diskManifest.TotalBytes <= 0 || diskManifest.Precompressed < 2 {
		t.Errorf("unexpected build-manifest.json: %+v", diskManifest)
	}

	// Serve built dist/ through the real spaHandler and verify HTTP behavior end-to-end.
	srv := httptest.NewServer(spaHandler(distDir))
	defer srv.Close()

	// Disable automatic gzip decompression on client so we can inspect Content-Encoding directly.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	// 1) GET / -> 200 HTML shell
	resp, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if string(body) != idxHTML {
		t.Error("GET / did not return built index.html")
	}

	// 2) GET /app/packets -> 200 SPA fallback
	resp, err = client.Get(srv.URL + "/app/packets")
	if err != nil {
		t.Fatalf("GET /app/packets: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != idxHTML {
		t.Fatalf("GET /app/packets = %d, want 200 SPA fallback", resp.StatusCode)
	}

	// 3) GET /assets/main-*.js with Accept-Encoding: gzip -> 200 + Content-Encoding: gzip + immutable cache
	req, _ := http.NewRequest("GET", srv.URL+res.Manifest.EntryJS, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET %s (gzip): %v", res.Manifest.EntryJS, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", res.Manifest.EntryJS, resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", got)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("Cache-Control = %q, want immutable", cc)
	}
	gzr, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	inflated, err := io.ReadAll(gzr)
	gzr.Close()
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if string(inflated) != jsStr {
		t.Error("gzip-served JS payload does not match disk JS bytes")
	}

	// 4) GET /assets/main-*.js with Accept-Encoding: br -> 200 + Content-Encoding: br
	req, _ = http.NewRequest("GET", srv.URL+res.Manifest.EntryJS, nil)
	req.Header.Set("Accept-Encoding", "br, gzip")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("GET %s (br): %v", res.Manifest.EntryJS, err)
	}
	if got := resp.Header.Get("Content-Encoding"); got != "br" {
		t.Errorf("Content-Encoding = %q, want br", got)
	}
	brInflated, err := io.ReadAll(brotli.NewReader(resp.Body))
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read brotli body: %v", err)
	}
	if string(brInflated) != jsStr {
		t.Error("brotli-served JS payload does not match disk JS bytes")
	}

	// 5) Missing hashed asset -> 404 (not SPA shell)
	resp, err = client.Get(srv.URL + "/assets/missing-deadbeef.js")
	if err != nil {
		t.Fatalf("GET missing asset: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing asset status = %d, want 404", resp.StatusCode)
	}
}

func TestBuildPlainSPAWithoutHanzoGui(t *testing.T) {
	root := t.TempDir()
	// Plain TS SPA with NO node_modules at all, custom index.html, and src/index.ts auto-detect.
	writeTestFile(t, filepath.Join(root, "index.html"), `<!doctype html>
<html>
  <head>
    <title>{{TITLE}}</title>
  </head>
  <body>
    <div id="app"></div>
    <script type="module" src="/src/index.ts"></script>
  </body>
</html>
`)
	writeTestFile(t, filepath.Join(root, "src", "helper.ts"), `export const answer = 42;`)
	writeTestFile(t, filepath.Join(root, "src", "index.ts"), `import { answer } from "~/helper"; console.log("PLAIN_SPA_OK", answer);`)

	res, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		Title:    "Plain App",
		Compress: false,
	})
	if err != nil {
		t.Fatalf("RunBuild plain SPA failed: %v", err)
	}
	if res.Manifest.Precompressed != 0 {
		t.Errorf("Precompressed = %d, want 0 when Compress=false", res.Manifest.Precompressed)
	}
	htmlRaw, err := os.ReadFile(filepath.Join(root, "dist", "index.html"))
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	htmlStr := string(htmlRaw)
	if !strings.Contains(htmlStr, "<title>Plain App</title>") {
		t.Errorf("custom template title not substituted:\n%s", htmlStr)
	}
	if strings.Contains(htmlStr, `/src/index.ts`) {
		t.Errorf("dev src script tag should be stripped from custom template:\n%s", htmlStr)
	}
	if !strings.Contains(htmlStr, res.Manifest.EntryJS) {
		t.Errorf("built JS entry not injected into custom template:\n%s", htmlStr)
	}
}

func TestDevHandlerSSEAndProxy(t *testing.T) {
	// Mock upstream API server.
	var gotMethod, gotPath, gotQuery, gotHeader string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotHeader = r.Header.Get("X-Test-Client")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":["zen-1"]}`))
	}))
	defer upstream.Close()

	outDir := t.TempDir()
	writeTestFile(t, filepath.Join(outDir, "index.html"), `<!doctype html><html><body>DEV_SHELL</body></html>`)
	writeTestFile(t, filepath.Join(outDir, "assets", "main.js"), `console.log("dev");`)

	hub := newHMRHub()
	handler, err := newDevHandler(outDir, hub, upstream.URL)
	if err != nil {
		t.Fatalf("newDevHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// 1) Test /v1/* reverse proxy.
	req, _ := http.NewRequest("GET", srv.URL+"/v1/models?limit=5", nil)
	req.Header.Set("X-Test-Client", "spa-dev-test")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/models status = %d, want 200", resp.StatusCode)
	}
	if string(body) != `{"models":["zen-1"]}` {
		t.Errorf("/v1/models body = %q", body)
	}
	if gotMethod != "GET" || gotPath != "/v1/models" || gotQuery != "limit=5" || gotHeader != "spa-dev-test" {
		t.Errorf("upstream saw method=%q path=%q query=%q header=%q", gotMethod, gotPath, gotQuery, gotHeader)
	}

	// 2) Test SSE /__gui_hmr stream receives reload broadcast.
	sseResp, err := http.Get(srv.URL + "/__gui_hmr")
	if err != nil {
		t.Fatalf("GET /__gui_hmr: %v", err)
	}
	defer sseResp.Body.Close()
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(sseResp.Body)
	// Read initial comment keepalive (":\n\n").
	line, err := reader.ReadString('\n')
	if err != nil || line != ":\n" {
		t.Fatalf("expected initial SSE keepalive, got %q (err=%v)", line, err)
	}
	_, _ = reader.ReadString('\n') // blank line

	// Trigger reload broadcast and verify client receives "data: reload\n".
	reloadCh := make(chan string, 1)
	go func() {
		l, err := reader.ReadString('\n')
		if err != nil {
			reloadCh <- "ERR:" + err.Error()
			return
		}
		reloadCh <- l
	}()

	hub.Broadcast()

	select {
	case got := <-reloadCh:
		if got != "data: reload\n" {
			t.Fatalf("SSE event = %q, want %q", got, "data: reload\n")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSE reload event")
	}

	// 3) Test dev SPA fallback & missing asset 404.
	resp, err = http.Get(srv.URL + "/app/packets")
	if err != nil {
		t.Fatalf("GET /app/packets: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "DEV_SHELL") {
		t.Errorf("dev SPA fallback failed: status=%d body=%q", resp.StatusCode, body)
	}

	resp, err = http.Get(srv.URL + "/assets/nope.js")
	if err != nil {
		t.Fatalf("GET missing dev asset: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing dev asset status = %d, want 404", resp.StatusCode)
	}

	// 4) Test /health in dev mode.
	resp, err = http.Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"mode":"dev"`) {
		t.Errorf("dev /health = %d %q", resp.StatusCode, body)
	}
}

func TestDevEsbuildWatchRebuildsAndBroadcasts(t *testing.T) {
	root := t.TempDir()
	entry := filepath.Join(root, "src", "main.ts")
	writeTestFile(t, entry, `export const v = 1; console.log(v);`)

	cfg, err := resolveBuildConfig(BuildOptions{
		Root:   root,
		OutDir: "dist",
		Dev:    true,
	})
	if err != nil {
		t.Fatalf("resolveBuildConfig: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.outDir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}

	hub := newHMRHub()
	ch, unsub := hub.subscribe()
	defer unsub()

	esOpts := createEsbuildOptions(cfg)
	esOpts.Plugins = append(esOpts.Plugins, hmrNotifyPlugin(cfg, hub))

	esCtx, ctxErr := api.Context(esOpts)
	if ctxErr != nil {
		t.Fatalf("api.Context: %v", ctxErr)
	}
	defer esCtx.Dispose()

	if err := esCtx.Watch(api.WatchOptions{}); err != nil {
		t.Fatalf("esCtx.Watch: %v", err)
	}

	// Wait for initial watch build notification.
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial watch build")
	}

	idxRaw, err := os.ReadFile(filepath.Join(cfg.outDir, "index.html"))
	if err != nil {
		t.Fatalf("read dev index.html: %v", err)
	}
	if !strings.Contains(string(idxRaw), `/__gui_hmr`) || !strings.Contains(string(idxRaw), `"/assets/main.js"`) {
		t.Errorf("dev index.html missing HMR script or /assets/main.js:\n%s", idxRaw)
	}
}

func TestBuildWebFirstExtensionsAndRNWebFallback(t *testing.T) {
	root := t.TempDir()
	nm := filepath.Join(root, "node_modules")

	// Minimal react + react-dom + jsx runtimes.
	writeTestFile(t, filepath.Join(nm, "react", "package.json"), `{"name":"react","version":"19.0.0","exports":{".":"./index.js","./jsx-runtime":"./jsx-runtime.js","./jsx-dev-runtime":"./jsx-dev-runtime.js"}}`)
	writeTestFile(t, filepath.Join(nm, "react", "index.js"), `export const REACT_ROOT_SINGLETON = "REACT_ROOT_OK";`)
	writeTestFile(t, filepath.Join(nm, "react", "jsx-runtime.js"), `export const jsx = (t, p) => ({ t, p }); export const jsxs = jsx; export const Fragment = Symbol("F");`)
	writeTestFile(t, filepath.Join(nm, "react", "jsx-dev-runtime.js"), `export const jsxDEV = (t, p) => ({ t, p });`)
	writeTestFile(t, filepath.Join(nm, "react-dom", "package.json"), `{"name":"react-dom","version":"19.0.0","exports":{".":"./index.js","./client":"./client.js"}}`)
	writeTestFile(t, filepath.Join(nm, "react-dom", "index.js"), `export const REACT_DOM_SINGLETON = "REACT_DOM_ROOT_OK";`)
	writeTestFile(t, filepath.Join(nm, "react-dom", "client.js"), `export const createRoot = () => ({ render() {} });`)

	// NO @hanzogui/react-native-web-lite installed; ONLY react-native-web + native Flow react-native.
	writeTestFile(t, filepath.Join(nm, "react-native", "package.json"), `{"name":"react-native","version":"0.88.0","main":"index.js"}`)
	writeTestFile(t, filepath.Join(nm, "react-native", "index.js"), `import typeof * as BrokenFlow from './flow';`)

	writeTestFile(t, filepath.Join(nm, "react-native-web", "package.json"), `{"name":"react-native-web","version":"0.21.4","module":"dist/index.js"}`)
	writeTestFile(t, filepath.Join(nm, "react-native-web", "dist", "index.js"), `export const View = "RNW_FALLBACK_VIEW";`)
	writeTestFile(t, filepath.Join(nm, "react-native-web", "dist", "exports", "StyleSheet", "index.js"), `export const StyleSheet = "RNW_FALLBACK_STYLESHEET";`)
	writeTestFile(t, filepath.Join(nm, "react-native-web", "dist", "modules", "AssetRegistry", "index.js"), `export const getAssetByID = () => "RNW_ASSET_REGISTRY_OK";`)

	// react-native-svg with BOTH native Flow .js and .web.js (NO @hanzogui/react-native-svg installed).
	writeTestFile(t, filepath.Join(nm, "react-native-svg", "package.json"), `{"name":"react-native-svg","version":"15.15.5","module":"lib/module/index.js"}`)
	writeTestFile(t, filepath.Join(nm, "react-native-svg", "lib", "module", "index.js"), `export { Svg } from "./ReactNativeSVG";`)
	writeTestFile(t, filepath.Join(nm, "react-native-svg", "lib", "module", "ReactNativeSVG.js"), `import type { FlowOnly } from "./broken"; export const Svg = "NATIVE_SVG_MUST_NOT_LOAD";`)
	writeTestFile(t, filepath.Join(nm, "react-native-svg", "lib", "module", "ReactNativeSVG.web.js"), `import { getAssetByID } from "@react-native/assets-registry/registry"; export const Svg = "WEB_SVG_OK:" + getAssetByID();`)

	// Complete deduping: @hanzo/ui, @hanzogui/portal, @hanzogui/toast at root AND nested duplicate inside a transitive dep.
	writeTestFile(t, filepath.Join(nm, "@hanzo", "ui", "package.json"), `{"name":"@hanzo/ui","version":"8.35.0","exports":{".":{"import":"./dist/index.js"}}}`)
	writeTestFile(t, filepath.Join(nm, "@hanzo", "ui", "dist", "index.js"), `export const UI_SINGLETON = "ROOT_UI_SINGLETON";`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "portal", "package.json"), `{"name":"@hanzogui/portal","version":"8.3.5"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "portal", "dist", "esm", "index.js"), `export const PORTAL_SINGLETON = "ROOT_PORTAL_SINGLETON";`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "toast", "package.json"), `{"name":"@hanzogui/toast","version":"8.3.5"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "toast", "dist", "esm", "index.js"), `export const TOAST_SINGLETON = "ROOT_TOAST_SINGLETON";`)

	writeTestFile(t, filepath.Join(nm, "nested-dep", "package.json"), `{"name":"nested-dep","version":"1.0.0","module":"./index.js"}`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "react", "package.json"), `{"name":"react","version":"18.0.0","main":"./index.js"}`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "react", "index.js"), `export const REACT_ROOT_SINGLETON = "DUPLICATE_REACT_LEAK";`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "@hanzogui", "portal", "package.json"), `{"name":"@hanzogui/portal","version":"8.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "@hanzogui", "portal", "dist", "esm", "index.js"), `export const PORTAL_SINGLETON = "DUPLICATE_PORTAL_LEAK";`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "@hanzogui", "toast", "package.json"), `{"name":"@hanzogui/toast","version":"8.0.0"}`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "node_modules", "@hanzogui", "toast", "dist", "esm", "index.js"), `export const TOAST_SINGLETON = "DUPLICATE_TOAST_LEAK";`)
	writeTestFile(t, filepath.Join(nm, "nested-dep", "index.js"), `
import { REACT_ROOT_SINGLETON } from "react";
import { PORTAL_SINGLETON } from "@hanzogui/portal";
import { TOAST_SINGLETON } from "@hanzogui/toast";
export const NESTED_OUT = [REACT_ROOT_SINGLETON, PORTAL_SINGLETON, TOAST_SINGLETON].join("|");
`)

	// Local component with both .tsx and .web.tsx to verify web-first ResolveExtensions.
	writeTestFile(t, filepath.Join(root, "src", "PlatformBox.tsx"), `export const PLATFORM_MARKER = "NATIVE_TSX_SHOULD_NOT_WIN";`)
	writeTestFile(t, filepath.Join(root, "src", "PlatformBox.web.tsx"), `export const PLATFORM_MARKER = "WEB_TSX_WINS";`)

	writeTestFile(t, filepath.Join(root, "src", "main.tsx"), `
import { REACT_ROOT_SINGLETON } from "react";
import { REACT_DOM_SINGLETON } from "react-dom";
import { UI_SINGLETON } from "@hanzo/ui";
import { View } from "react-native";
import { StyleSheet } from "react-native/dist/exports/StyleSheet";
import { Svg } from "react-native-svg";
import { NESTED_OUT } from "nested-dep";
import { PLATFORM_MARKER } from "./PlatformBox";

console.log({
  react: REACT_ROOT_SINGLETON,
  reactDom: REACT_DOM_SINGLETON,
  ui: UI_SINGLETON,
  view: View,
  sheet: StyleSheet,
  svg: Svg,
  nested: NESTED_OUT,
  platform: PLATFORM_MARKER,
  mode: import.meta.env.MODE,
  prod: import.meta.env.PROD,
  dev: import.meta.env.DEV,
  nodeEnv: process.env.NODE_ENV,
});
`)

	res, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		Compress: false,
	})
	if err != nil {
		t.Fatalf("RunBuild failed: %v", err)
	}

	jsPath := filepath.Join(root, "dist", filepath.FromSlash(strings.TrimPrefix(res.Manifest.EntryJS, "/")))
	jsRaw, err := os.ReadFile(jsPath)
	if err != nil {
		t.Fatalf("read js: %v", err)
	}
	js := string(jsRaw)

	for _, want := range []string{
		"WEB_TSX_WINS",
		"RNW_FALLBACK_VIEW",
		"RNW_FALLBACK_STYLESHEET",
		"WEB_SVG_OK:",
		"RNW_ASSET_REGISTRY_OK",
		"REACT_ROOT_OK",
		"REACT_DOM_ROOT_OK",
		"ROOT_UI_SINGLETON",
		"ROOT_PORTAL_SINGLETON",
		"ROOT_TOAST_SINGLETON",
		`"production"`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("built JS missing %q\n%s", want, js)
		}
	}
	for _, forbidden := range []string{
		"NATIVE_TSX_SHOULD_NOT_WIN",
		"NATIVE_SVG_MUST_NOT_LOAD",
		"DUPLICATE_REACT_LEAK",
		"DUPLICATE_PORTAL_LEAK",
		"DUPLICATE_TOAST_LEAK",
		"import.meta.env",
	} {
		if strings.Contains(js, forbidden) {
			t.Errorf("built JS unexpectedly contains %q", forbidden)
		}
	}
}

func TestBuildBasePathAdmin(t *testing.T) {
	// Verify normalization edge cases first.
	for _, tc := range []struct {
		in, want string
	}{
		{"", "/"},
		{"/", "/"},
		{"/admin", "/admin/"},
		{"/admin/", "/admin/"},
		{"admin", "/admin/"},
		{"/app/admin/", "/app/admin/"},
	} {
		if got := normalizeBasePath(tc.in); got != tc.want {
			t.Errorf("normalizeBasePath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "src", "logo.svg"), `<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
	writeTestFile(t, filepath.Join(root, "src", "app.css"), `body { background: url("./logo.svg"); }`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `import "./app.css"; console.log("ADMIN_APP", import.meta.env.BASE_URL, import.meta.env.MODE, import.meta.env.PROD, import.meta.env.DEV);`)

	res, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		BasePath: "/admin",
		Title:    "Admin Portal",
		Compress: false,
	})
	if err != nil {
		t.Fatalf("RunBuild with BasePath=/admin failed: %v", err)
	}

	if !strings.HasPrefix(res.Manifest.EntryJS, "/admin/assets/main-") {
		t.Fatalf("EntryJS = %q, want prefix /admin/assets/main-", res.Manifest.EntryJS)
	}
	if len(res.Manifest.CSS) != 1 || !strings.HasPrefix(res.Manifest.CSS[0], "/admin/assets/main-") {
		t.Fatalf("CSS = %v, want single /admin/assets/main-*.css", res.Manifest.CSS)
	}

	distDir := filepath.Join(root, "dist")
	idxRaw, err := os.ReadFile(filepath.Join(distDir, "index.html"))
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	nfRaw, err := os.ReadFile(filepath.Join(distDir, "404.html"))
	if err != nil {
		t.Fatalf("read 404.html: %v", err)
	}
	if string(idxRaw) != string(nfRaw) {
		t.Error("404.html must match index.html when --base-path is set")
	}

	idxHTML := string(idxRaw)
	for _, want := range []string{
		`href="` + res.Manifest.CSS[0] + `"`,
		`import("` + res.Manifest.EntryJS + `")`,
		`fetch("/admin/config.json"`,
	} {
		if !strings.Contains(idxHTML, want) {
			t.Errorf("index.html missing %q\n%s", want, idxHTML)
		}
	}

	// Verify CSS publicPath rewritten to /admin/assets/media/...
	cssRel := strings.TrimPrefix(res.Manifest.CSS[0], "/admin/")
	cssRaw, err := os.ReadFile(filepath.Join(distDir, filepath.FromSlash(cssRel)))
	if err != nil {
		t.Fatalf("read css: %v", err)
	}
	if !strings.Contains(string(cssRaw), "/admin/assets/media/logo-") {
		t.Errorf("CSS asset URL did not use /admin/assets/ PublicPath: %s", cssRaw)
	}

	// Verify custom HTML template asset/config rewriting under --base-path /admin.
	customHTML, err := renderHTMLDocument(
		`<!doctype html><html><head><link rel="preload" href="/assets/font.woff2" /><script src="/assets/boot.js"></script></head><body><div id="root"></div></body></html>`,
		htmlRenderParams{
			Title:      "Admin",
			BasePath:   "/admin",
			JSEntry:    "/admin/assets/main-123.js",
			CSSEntries: []string{"/admin/assets/main-123.css"},
		},
	)
	if err != nil {
		t.Fatalf("renderHTMLDocument: %v", err)
	}
	for _, want := range []string{
		`href="/admin/assets/font.woff2"`,
		`src="/admin/assets/boot.js"`,
		`href="/admin/assets/main-123.css"`,
		`fetch("/admin/config.json"`,
		`import("/admin/assets/main-123.js")`,
	} {
		if !strings.Contains(customHTML, want) {
			t.Errorf("custom HTML missing %q\n%s", want, customHTML)
		}
	}
}

func TestBuildAliasesAndAutoThemeShim(t *testing.T) {
	root := t.TempDir()
	nm := filepath.Join(root, "node_modules")

	// Package "bar-pkg" for bare-specifier alias testing ("foo-pkg=bar-pkg").
	writeTestFile(t, filepath.Join(nm, "bar-pkg", "package.json"), `{"name":"bar-pkg","version":"1.0.0","module":"./index.js"}`)
	writeTestFile(t, filepath.Join(nm, "bar-pkg", "index.js"), `export const BAR_VALUE = "BARE_ALIAS_TARGET_OK";`)

	// src/theme-shim.ts auto-aliased when @hanzogui/next-theme is NOT installed.
	writeTestFile(t, filepath.Join(root, "src", "theme-shim.ts"), `export const useTheme = () => "AUTO_THEME_SHIM_OK";`)
	writeTestFile(t, filepath.Join(root, "src", "custom-override.ts"), `export const OVERRIDE = "EXPLICIT_FILE_ALIAS_OK";`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `
import { useTheme } from "@hanzogui/next-theme";
import { BAR_VALUE } from "foo-pkg";
import { OVERRIDE } from "virtual/override";
console.log(useTheme(), BAR_VALUE, OVERRIDE);
`)

	// Verify aliasFlag parsing as well.
	var af aliasFlag
	if err := af.Set("virtual/override=./src/custom-override.ts"); err != nil {
		t.Fatalf("aliasFlag.Set file: %v", err)
	}
	if err := af.Set("foo-pkg=bar-pkg"); err != nil {
		t.Fatalf("aliasFlag.Set pkg: %v", err)
	}
	if err := af.Set("missing-equals"); err == nil {
		t.Fatal("aliasFlag.Set should reject input without '='")
	}

	res, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		Aliases:  map[string]string(af),
		Compress: false,
	})
	if err != nil {
		t.Fatalf("RunBuild with aliases failed: %v", err)
	}

	jsPath := filepath.Join(root, "dist", filepath.FromSlash(strings.TrimPrefix(res.Manifest.EntryJS, "/")))
	jsRaw, err := os.ReadFile(jsPath)
	if err != nil {
		t.Fatalf("read js: %v", err)
	}
	js := string(jsRaw)
	for _, want := range []string{
		"AUTO_THEME_SHIM_OK",
		"BARE_ALIAS_TARGET_OK",
		"EXPLICIT_FILE_ALIAS_OK",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("built JS missing %q\n%s", want, js)
		}
	}

	// Now install real @hanzogui/next-theme in node_modules: auto-shim must NOT override it
	// unless explicitly aliased via -alias.
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "next-theme", "package.json"), `{"name":"@hanzogui/next-theme","version":"8.3.5","module":"./index.js"}`)
	writeTestFile(t, filepath.Join(nm, "@hanzogui", "next-theme", "index.js"), `export const useTheme = () => "INSTALLED_NEXT_THEME_OK";`)

	res2, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist2",
		Aliases:  map[string]string(af),
		Compress: false,
	})
	if err != nil {
		t.Fatalf("RunBuild with installed @hanzogui/next-theme failed: %v", err)
	}
	js2Raw, err := os.ReadFile(filepath.Join(root, "dist2", filepath.FromSlash(strings.TrimPrefix(res2.Manifest.EntryJS, "/"))))
	if err != nil {
		t.Fatalf("read js2: %v", err)
	}
	if !strings.Contains(string(js2Raw), "INSTALLED_NEXT_THEME_OK") {
		t.Errorf("expected installed @hanzogui/next-theme to win when present, got: %s", js2Raw)
	}
}

func TestDevProxyParsingAndRouting(t *testing.T) {
	// 1) Unit test parseProxyRule and proxyFlag.
	var pf proxyFlag
	if err := pf.Set("/keep=https://api.example.com"); err != nil {
		t.Fatalf("parse keep proxy: %v", err)
	}
	if err := pf.Set("/engine/=>https://studio.hanzo.ai"); err != nil {
		t.Fatalf("parse strip proxy: %v", err)
	}
	if len(pf) != 2 {
		t.Fatalf("len(pf) = %d, want 2", len(pf))
	}
	if pf[0].Prefix != "/keep" || pf[0].StripPrefix || pf[0].Target.String() != "https://api.example.com" {
		t.Errorf("unexpected pf[0]: %+v", pf[0])
	}
	if pf[1].Prefix != "/engine" || !pf[1].StripPrefix || pf[1].Target.String() != "https://studio.hanzo.ai" {
		t.Errorf("unexpected pf[1]: %+v", pf[1])
	}

	for _, bad := range []string{
		"no-equals",
		"engine=https://studio.hanzo.ai",
		"/=https://studio.hanzo.ai",
		"/engine=not-a-url",
	} {
		if _, err := parseProxyRule(bad); err == nil {
			t.Errorf("parseProxyRule(%q) expected error, got nil", bad)
		}
	}

	// 2) Live HTTP routing test for keep-prefix (=), strip-prefix (=>), and default /v1 (-api).
	var gotAPIPath, gotEnginePath, gotKeepPath string
	apiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIPath = r.URL.Path
		_, _ = w.Write([]byte("API_OK"))
	}))
	defer apiUpstream.Close()

	engineUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEnginePath = r.URL.Path
		_, _ = w.Write([]byte("ENGINE_OK:" + r.URL.Path))
	}))
	defer engineUpstream.Close()

	keepUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKeepPath = r.URL.Path
		_, _ = w.Write([]byte("KEEP_OK:" + r.URL.Path))
	}))
	defer keepUpstream.Close()

	var rules proxyFlag
	if err := rules.Set("/engine=>" + engineUpstream.URL); err != nil {
		t.Fatal(err)
	}
	if err := rules.Set("/keep=" + keepUpstream.URL); err != nil {
		t.Fatal(err)
	}

	outDir := t.TempDir()
	writeTestFile(t, filepath.Join(outDir, "index.html"), `<!doctype html><html><body>OK</body></html>`)

	handler, err := newDevHandler(outDir, newHMRHub(), apiUpstream.URL, []ProxyRule(rules)...)
	if err != nil {
		t.Fatalf("newDevHandler: %v", err)
	}
	srv := httptest.NewServer(handler)
	defer srv.Close()

	// Strip-prefix proxy: /engine/jobs/123 -> /jobs/123
	resp, err := http.Get(srv.URL + "/engine/jobs/123")
	if err != nil {
		t.Fatalf("GET /engine/jobs/123: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || gotEnginePath != "/jobs/123" || string(body) != "ENGINE_OK:/jobs/123" {
		t.Errorf("/engine/jobs/123: status=%d gotPath=%q body=%q", resp.StatusCode, gotEnginePath, body)
	}

	// Keep-prefix proxy: /keep/items -> /keep/items
	resp, err = http.Get(srv.URL + "/keep/items")
	if err != nil {
		t.Fatalf("GET /keep/items: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || gotKeepPath != "/keep/items" || string(body) != "KEEP_OK:/keep/items" {
		t.Errorf("/keep/items: status=%d gotPath=%q body=%q", resp.StatusCode, gotKeepPath, body)
	}

	// Default -api /v1 proxy still works alongside custom -proxy rules.
	resp, err = http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET /v1/models: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || gotAPIPath != "/v1/models" || string(body) != "API_OK" {
		t.Errorf("/v1/models: status=%d gotPath=%q body=%q", resp.StatusCode, gotAPIPath, body)
	}
}

func collectDirFiles(t *testing.T, root string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = raw
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return out
}

func TestBuildDeterministicByteIdentical(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"det-app","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(root, "public", "robots.txt"), "User-agent: *\nAllow: /\n")
	writeTestFile(t, filepath.Join(root, "src", "styles.css"), `body { background: #111; color: #eee; margin: 0; }`)
	writeTestFile(t, filepath.Join(root, "src", "lazy.ts"), `export const lazyMsg = "LAZY_CHUNK_PAYLOAD";`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `
import "./styles.css";
export async function boot() {
  const m = await import("./lazy");
  console.log("DETERMINISTIC_OK", m.lazyMsg);
}
boot();
`)

	res1, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist1",
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("build 1 failed: %v", err)
	}

	// Sleep briefly so wall-clock timestamps differ between builds.
	time.Sleep(15 * time.Millisecond)

	res2, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist2",
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("build 2 failed: %v", err)
	}

	files1 := collectDirFiles(t, res1.OutDir)
	files2 := collectDirFiles(t, res2.OutDir)
	if len(files1) != len(files2) {
		t.Fatalf("file count mismatch: dist1=%d dist2=%d", len(files1), len(files2))
	}
	for rel, b1 := range files1 {
		b2, ok := files2[rel]
		if !ok {
			t.Fatalf("dist2 missing file %s", rel)
		}
		if !bytes.Equal(b1, b2) {
			t.Fatalf("file %s differs byte-for-byte across identical builds!\ndist1:\n%s\ndist2:\n%s", rel, b1, b2)
		}
	}

	// Verify build-manifest.json omits nondeterministic wall-clock fields.
	manifestRaw := string(files1["build-manifest.json"])
	for _, forbidden := range []string{`"durationMs"`, `"builtAt"`} {
		if strings.Contains(manifestRaw, forbidden) {
			t.Errorf("build-manifest.json must not contain nondeterministic field %s:\n%s", forbidden, manifestRaw)
		}
	}

	m := res1.Manifest
	if len(m.InputHash) != 64 {
		t.Errorf("InputHash length = %d, want 64 hex chars (%q)", len(m.InputHash), m.InputHash)
	}
	if m.EntryBytes <= 0 || m.EntryBrotliBytes <= 0 || m.EntryGzipBytes <= 0 {
		t.Errorf("expected positive entry byte metrics: %+v", m)
	}
	if m.CSSBytes <= 0 || m.CSSBrotliBytes <= 0 {
		t.Errorf("expected positive CSS byte metrics: %+v", m)
	}
	if len(m.Chunks) < 3 {
		t.Errorf("expected entry + lazy chunk + css in Chunks, got %+v", m.Chunks)
	}
	if !sort.StringsAreSorted(m.Assets) {
		t.Errorf("manifest.Assets not sorted: %v", m.Assets)
	}
	if !sort.StringsAreSorted(m.CSS) {
		t.Errorf("manifest.CSS not sorted: %v", m.CSS)
	}
	for i := 1; i < len(m.Chunks); i++ {
		if m.Chunks[i-1].Path > m.Chunks[i].Path {
			t.Errorf("manifest.Chunks not sorted by path: %+v", m.Chunks)
		}
	}

	// Verify exact initialTransferBrotliBytes = index.html.br + entry.js.br + css.br.
	htmlBr := int64(len(files1["index.html.br"]))
	wantInitialBr := htmlBr + m.EntryBrotliBytes + m.CSSBrotliBytes
	if m.InitialTransferBrotliBytes != wantInitialBr {
		t.Errorf("InitialTransferBrotliBytes = %d, want %d (html=%d + entry=%d + css=%d)",
			m.InitialTransferBrotliBytes, wantInitialBr, htmlBr, m.EntryBrotliBytes, m.CSSBrotliBytes)
	}

	// Verify preload hint in index.html.
	if !strings.Contains(string(files1["index.html"]), `<link rel="modulepreload" href="`+m.EntryJS+`"`) {
		t.Errorf("index.html missing modulepreload hint for %s:\n%s", m.EntryJS, files1["index.html"])
	}

	// Verify CLI summary reports both total bytes and initial compressed transfer.
	summary := formatBuildSummary(res1)
	if !strings.Contains(summary, "total=") || !strings.Contains(summary, "initial_br=") {
		t.Errorf("build summary missing total/initial_br: %s", summary)
	}
}

func TestBuildContentAddressedCacheHitInvalidationAndEviction(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, ".spa-cache")
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"cache-app","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("VERSION_1");`)

	// 1) Cold build populates cache.
	res1, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("cold build failed: %v", err)
	}
	if res1.CacheHit {
		t.Fatal("first build should be a cache miss")
	}
	coldFiles := collectDirFiles(t, res1.OutDir)

	// Remove dist completely to prove cache hit restores the entire dist/ tree.
	if err := os.RemoveAll(res1.OutDir); err != nil {
		t.Fatal(err)
	}

	// 2) Identical build -> cache hit, atomic restore, exact files restored.
	res2, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("cached build failed: %v", err)
	}
	if !res2.CacheHit {
		t.Fatal("second identical build should be a cache hit")
	}
	if res2.Manifest.InputHash != res1.Manifest.InputHash {
		t.Fatalf("cache hit inputHash = %s, want %s", res2.Manifest.InputHash, res1.Manifest.InputHash)
	}
	hitSummary := formatBuildSummary(res2)
	if !strings.HasPrefix(hitSummary, "spa build cache hit in ") || !strings.Contains(hitSummary, "(hash="+shortHash(res2.Manifest.InputHash)+")") {
		t.Errorf("unexpected cache hit summary: %s", hitSummary)
	}
	restoredFiles := collectDirFiles(t, res2.OutDir)
	if len(restoredFiles) != len(coldFiles) {
		t.Fatalf("restored file count = %d, want %d", len(restoredFiles), len(coldFiles))
	}
	for rel, b := range coldFiles {
		if !bytes.Equal(restoredFiles[rel], b) {
			t.Fatalf("restored file %s does not match cold build", rel)
		}
	}

	// 3) NoCache forces cold build even when cache entry exists.
	resNoCache, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("no-cache build failed: %v", err)
	}
	if resNoCache.CacheHit {
		t.Fatal("NoCache=true must bypass build cache")
	}

	// 4) Editing source file invalidates cache and triggers full rebuild.
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("VERSION_2");`)
	res3, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("build after edit failed: %v", err)
	}
	if res3.CacheHit {
		t.Fatal("build after editing src/main.ts must be a cache miss")
	}
	if res3.Manifest.InputHash == res1.Manifest.InputHash {
		t.Fatal("inputHash did not change after editing src/main.ts")
	}

	// 5) Create 3 more unique versions (total 5 distinct hashes) and verify eviction keeps latest 3.
	var latestHash string
	for _, v := range []string{"VERSION_3", "VERSION_4", "VERSION_5"} {
		time.Sleep(15 * time.Millisecond)
		writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("`+v+`");`)
		r, err := RunBuild(BuildOptions{
			Root:     root,
			OutDir:   "dist",
			CacheDir: cacheDir,
			Compress: true,
		})
		if err != nil {
			t.Fatalf("build %s failed: %v", v, err)
		}
		latestHash = r.Manifest.InputHash
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		t.Fatalf("read cache dir: %v", err)
	}
	validCount := 0
	hasLatest := false
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			validCount++
			if e.Name() == latestHash {
				hasLatest = true
			}
		}
	}
	if validCount > maxBuildCacheEntries {
		t.Errorf("cache dir retained %d entries, want <= %d", validCount, maxBuildCacheEntries)
	}
	if !hasLatest {
		t.Errorf("cache eviction removed latest entry %s", latestHash)
	}
}

func TestBuildNativeMDXCompiler(t *testing.T) {
	root := t.TempDir()
	nm := filepath.Join(root, "node_modules")

	// Minimal offline React 19 jsx-runtime.
	writeTestFile(t, filepath.Join(nm, "react", "package.json"), `{"name":"react","version":"19.0.0","exports":{".":"./index.js","./jsx-runtime":"./jsx-runtime.js"}}`)
	writeTestFile(t, filepath.Join(nm, "react", "index.js"), `export const createElement = (t, p, ...c) => ({ t, p, c });`)
	writeTestFile(t, filepath.Join(nm, "react", "jsx-runtime.js"), `export const jsx = (t, p) => ({ t, p }); export const jsxs = jsx; export const Fragment = Symbol("Fragment");`)

	writeTestFile(t, filepath.Join(root, "src", "Badge.tsx"), `
export function Badge({ label, count }: { label: string; count: number }) {
  return <span data-badge={label}>{count}</span>;
}
`)

	writeTestFile(t, filepath.Join(root, "src", "guide.mdx"), `---
title: "Hanzo SPA Compiler v2"
description: "Native Go MDX without Node"
tags:
  - go
  - mdx
draft: false
order: 2
---
import {
  Badge,
} from "./Badge";

export const customBanner = "MDX_EXPLICIT_EXPORT_OK";

# Hanzo Compiler

Welcome to ~~legacy~~ **native** builds at https://hanzo.ai!

<Badge label="v2" count={42} />

## Getting Started

| Engine | Target |
| :--- | ---: |
| esbuild | ES2022 |
| goldmark | GFM |

`+"```ts title=\"boot.ts\" showLineNumbers\nexport const insideFence = \"FENCED_CODE_PRESERVED\";\nconst x = 1 + 2;\n```"+`
`)

	writeTestFile(t, filepath.Join(root, "src", "main.tsx"), `
import Guide, { frontmatter, title, description, customBanner } from "./guide.mdx";

const CustomH1 = (p: any) => <h1 data-custom="1" {...p} />;
export const rendered = {
  frontmatter,
  title,
  description,
  customBanner,
  tree: Guide({ components: { h1: CustomH1 } }),
};
console.log(rendered);
`)

	res, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		Compress: false,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("RunBuild with .mdx failed: %v", err)
	}

	jsPath := publicURLToDiskPath(res.OutDir, "/", res.Manifest.EntryJS)
	rawJS, err := os.ReadFile(jsPath)
	if err != nil {
		t.Fatalf("read built js: %v", err)
	}
	js := string(rawJS)

	for _, want := range []string{
		"Hanzo SPA Compiler v2",
		"Native Go MDX without Node",
		"MDX_EXPLICIT_EXPORT_OK",
		"hanzo-compiler",
		"getting-started",
		"language-ts",
		`title="boot.ts" showLineNumbers`,
		"FENCED_CODE_PRESERVED",
		"https://hanzo.ai",
		"data-badge",
		"thead",
		"tbody",
		"textAlign",
		"del",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("MDX compiled bundle missing %q\n%s", want, js)
		}
	}

	// Verify frontmatter collision avoidance directly in compileMDX:
	// explicit `export const title = ...` must not collide with frontmatter `title`.
	compiled, err := compileMDX([]byte("---\ntitle: FromFrontmatter\ndescription: Kept\n---\nexport const title = \"FromExport\";\n\n# Heading\n"))
	if err != nil {
		t.Fatalf("compileMDX collision test: %v", err)
	}
	if strings.Count(compiled, "export const title =") != 1 {
		t.Errorf("expected exactly 1 `export const title =`, got:\n%s", compiled)
	}
	if !strings.Contains(compiled, `export const description = "Kept";`) {
		t.Errorf("expected non-colliding frontmatter export description:\n%s", compiled)
	}
}

func TestBuildSourceMapsWasmAndWebWorker(t *testing.T) {
	root := t.TempDir()
	// Minimal valid 8-byte WASM binary header (\0asm + version 1).
	wasmBytes := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "math.wasm"), wasmBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, "src", "icon.svg"), `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 8 8"></svg>`)
	writeTestFile(t, filepath.Join(root, "src", "font.woff2"), "wOF2_FAKE_FONT_BYTES")
	writeTestFile(t, filepath.Join(root, "src", "compute.worker.ts"), `
const factor = 7;
self.onmessage = (e: MessageEvent) => self.postMessage(Number(e.data) * factor);
`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `
import wasmUrl from "./math.wasm";
import iconUrl from "./icon.svg";
import fontUrl from "./font.woff2";
import ComputeWorker from "./compute.worker.ts?worker";
import computeWorkerUrl from "./compute.worker.ts?worker&url";

export const assets = { wasmUrl, iconUrl, fontUrl, computeWorkerUrl, worker: new ComputeWorker() };
console.log(assets);
`)

	// 1) linked sourcemap + wasm + svg + woff2 + ?worker
	resLinked, err := RunBuild(BuildOptions{
		Root:      root,
		OutDir:    "dist-linked",
		SourceMap: "linked",
		Compress:  true,
		NoCache:   true,
	})
	if err != nil {
		t.Fatalf("linked build failed: %v", err)
	}
	entryDisk := publicURLToDiskPath(resLinked.OutDir, "/", resLinked.Manifest.EntryJS)
	if _, err := os.Stat(entryDisk + ".map"); err != nil {
		t.Fatalf("linked sourcemap missing %s.map: %v", entryDisk, err)
	}
	entryJS, err := os.ReadFile(entryDisk)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(entryJS), "//# sourceMappingURL=") {
		t.Error("linked sourcemap mode must emit //# sourceMappingURL= comment")
	}

	// Verify WASM, SVG, WOFF2 emitted under /assets/media/ and Worker under /assets/workers/.
	var foundWasm, foundSvg, foundFont, foundWorker bool
	for _, a := range resLinked.Manifest.Assets {
		switch {
		case strings.HasPrefix(a, "/assets/media/math-") && strings.HasSuffix(a, ".wasm"):
			foundWasm = true
			wasmDisk := publicURLToDiskPath(resLinked.OutDir, "/", a)
			if _, err := os.Stat(wasmDisk + ".br"); err != nil {
				t.Errorf("expected precompressed .wasm.br at %s.br: %v", wasmDisk, err)
			}
		case strings.HasPrefix(a, "/assets/media/icon-") && strings.HasSuffix(a, ".svg"):
			foundSvg = true
		case strings.HasPrefix(a, "/assets/media/font-") && strings.HasSuffix(a, ".woff2"):
			foundFont = true
		case strings.HasPrefix(a, "/assets/workers/compute-") && strings.HasSuffix(a, ".js"):
			foundWorker = true
			workerDisk := publicURLToDiskPath(resLinked.OutDir, "/", a)
			wBytes, err := os.ReadFile(workerDisk)
			if err != nil {
				t.Fatalf("read worker bundle %s: %v", workerDisk, err)
			}
			if !strings.Contains(string(wBytes), "postMessage") {
				t.Errorf("worker bundle missing postMessage: %s", wBytes)
			}
		}
	}
	if !foundWasm || !foundSvg || !foundFont || !foundWorker {
		t.Errorf("missing expected emitted assets (wasm=%v svg=%v font=%v worker=%v) in %v",
			foundWasm, foundSvg, foundFont, foundWorker, resLinked.Manifest.Assets)
	}

	// 2) external sourcemap -> .map exists, NO sourceMappingURL comment in JS.
	resExt, err := RunBuild(BuildOptions{
		Root:      root,
		OutDir:    "dist-external",
		SourceMap: "external",
		Compress:  false,
		NoCache:   true,
	})
	if err != nil {
		t.Fatalf("external sourcemap build failed: %v", err)
	}
	extDisk := publicURLToDiskPath(resExt.OutDir, "/", resExt.Manifest.EntryJS)
	if _, err := os.Stat(extDisk + ".map"); err != nil {
		t.Fatalf("external sourcemap missing .map: %v", err)
	}
	extJS, _ := os.ReadFile(extDisk)
	if strings.Contains(string(extJS), "//# sourceMappingURL=") {
		t.Error("external sourcemap mode must not append sourceMappingURL to entry JS")
	}

	// 3) inline sourcemap -> no .map file, inline base64 sourceMappingURL in JS.
	resInline, err := RunBuild(BuildOptions{
		Root:      root,
		OutDir:    "dist-inline",
		SourceMap: "inline",
		Compress:  false,
		NoCache:   true,
	})
	if err != nil {
		t.Fatalf("inline sourcemap build failed: %v", err)
	}
	inlineDisk := publicURLToDiskPath(resInline.OutDir, "/", resInline.Manifest.EntryJS)
	if _, err := os.Stat(inlineDisk + ".map"); !os.IsNotExist(err) {
		t.Error("inline sourcemap mode must not emit external .map file")
	}
	inlineJS, _ := os.ReadFile(inlineDisk)
	if !strings.Contains(string(inlineJS), "//# sourceMappingURL=data:application/json;base64,") {
		t.Error("inline sourcemap mode must embed base64 sourceMappingURL")
	}

	// 4) invalid sourcemap mode returns error.
	if _, err := RunBuild(BuildOptions{Root: root, OutDir: "dist-bad", SourceMap: "bogus"}); err == nil {
		t.Error("expected error for invalid -sourcemap mode")
	}
}

func TestReleaseModuleURLs(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "src/main.ts"), `import "./style.css"; window.onclick=()=>import("./lazy")`)
	writeTestFile(t, filepath.Join(root, "src/style.css"), "body{color:red}")
	writeTestFile(t, filepath.Join(root, "src/lazy.ts"), "console.log(42)")
	build := func(release string) map[string][]byte {
		t.Helper()
		t.Setenv("SPA_ASSET_RELEASE", release)
		r, err := RunBuild(BuildOptions{Root: root, OutDir: "dist", CacheDir: filepath.Join(root, ".spa-cache")})
		if err != nil {
			t.Fatal(err)
		}
		return collectDirFiles(t, r.OutDir)
	}
	a, b := build("a"), build("b")
	count := 0
	for path := range a {
		if strings.HasSuffix(path, ".js") || strings.HasSuffix(path, ".css") {
			count++
			if _, ok := b[path]; ok {
				t.Errorf("reused %s", path)
			}
			for name, data := range b {
				if bytes.Contains(data, []byte(path)) {
					t.Errorf("%s references %s", name, path)
				}
			}
		}
	}
	if count < 3 {
		t.Fatal("expected entry, lazy JS and CSS")
	}
	for path, data := range build("b") {
		if !bytes.Equal(data, b[path]) {
			t.Errorf("unstable %s", path)
		}
	}
}
