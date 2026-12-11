package main

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
