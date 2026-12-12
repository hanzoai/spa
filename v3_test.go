package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBuildDependencyGraphInvalidation(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, ".spa-cache")

	// Clear any host SPA_* vars that could interfere, and set clean baseline env.
	t.Setenv("SPA_API_HOST", "https://api.hanzo.ai")
	t.Setenv("SPA_API_TOKEN", "initial-secret-token")
	t.Setenv("SPA_ADMIN_SECRET", "initial-secret")
	t.Setenv("SPA_SIGNING_KEY", "initial-key")
	t.Setenv("SPA_DB_PASSWORD", "initial-pass")
	t.Setenv("SPA_AWS_CREDENTIALS", "initial-cred")

	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"depgraph-app","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(root, "public", "logo.svg"), `<svg xmlns="http://www.w3.org/2000/svg"/>`)
	writeTestFile(t, filepath.Join(root, "README.md"), "# Initial README\n")
	writeTestFile(t, filepath.Join(root, "docs", "guide.md"), "# Guide v1\n")
	writeTestFile(t, filepath.Join(root, "tests", "app.test.ts"), `export const testV = 1;`)
	writeTestFile(t, filepath.Join(root, "src", "unused.ts"), `export const unused = "UNIMPORTED_V1";`)
	writeTestFile(t, filepath.Join(root, "src", "helper.ts"), `export const helperVal = "HELPER_V1";`)
	writeTestFile(t, filepath.Join(root, "src", "App.tsx"), `
import { helperVal } from "./helper";
export const renderApp = () => "APP_V1:" + helperVal;
`)
	writeTestFile(t, filepath.Join(root, "src", "main.tsx"), `
import { renderApp } from "./App";
console.log(renderApp());
`)

	// 1) Cold build populates .spa-cache/graph.json.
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
		t.Fatal("cold build must be a cache miss")
	}

	graph, err := loadBuildGraph(cacheDir)
	if err != nil {
		t.Fatalf("load graph.json: %v", err)
	}
	for _, mustTrack := range []string{"src/main.tsx", "src/App.tsx", "src/helper.ts", "package.json", "public/logo.svg"} {
		if _, ok := graph.Files[mustTrack]; !ok {
			t.Errorf("graph.json missing tracked input %q (have: %v)", mustTrack, graph.Files)
		}
	}
	for _, mustIgnore := range []string{"README.md", "docs/guide.md", "tests/app.test.ts", "src/unused.ts"} {
		if _, ok := graph.Files[mustIgnore]; ok {
			t.Errorf("graph.json must not track unrelated file %q", mustIgnore)
		}
	}

	// 2) Modify unrelated files (README.md, docs/, tests/, unimported src/unused.ts)
	// AND rotate secret/credential SPA_* env vars -> MUST still be an immediate cache hit!
	writeTestFile(t, filepath.Join(root, "README.md"), "# Modified README with lots of prose\n")
	writeTestFile(t, filepath.Join(root, "docs", "guide.md"), "# Guide v2\n")
	writeTestFile(t, filepath.Join(root, "tests", "app.test.ts"), `export const testV = 999;`)
	writeTestFile(t, filepath.Join(root, "src", "unused.ts"), `export const unused = "UNIMPORTED_V2";`)
	t.Setenv("SPA_API_TOKEN", "rotated-secret-token")
	t.Setenv("SPA_ADMIN_SECRET", "rotated-secret")
	t.Setenv("SPA_SIGNING_KEY", "rotated-key")
	t.Setenv("SPA_DB_PASSWORD", "rotated-pass")
	t.Setenv("SPA_AWS_CREDENTIALS", "rotated-cred")

	res2, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("build after unrelated edits failed: %v", err)
	}
	if !res2.CacheHit || res2.CacheSource != "local" {
		t.Fatalf("expected local cache hit after unrelated edits & secret env rotation; got hit=%v source=%q reasons=%v",
			res2.CacheHit, res2.CacheSource, res2.CacheMissReasons)
	}
	if res2.Manifest.InputHash != res1.Manifest.InputHash {
		t.Fatalf("inputHash changed after unrelated edits: got %s want %s", res2.Manifest.InputHash, res1.Manifest.InputHash)
	}

	// 3) Modify imported src/App.tsx -> cache miss reporting exact changed file!
	writeTestFile(t, filepath.Join(root, "src", "App.tsx"), `
import { helperVal } from "./helper";
export const renderApp = () => "APP_V2:" + helperVal;
`)
	res3, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("build after src/App.tsx edit failed: %v", err)
	}
	if res3.CacheHit {
		t.Fatal("editing imported src/App.tsx must invalidate cache")
	}
	summary3 := formatBuildSummary(res3)
	if !strings.Contains(summary3, "cache miss: modified src/App.tsx") {
		t.Errorf("build stdout summary must report exact changed file, got:\n%s", summary3)
	}
	jsPath := publicURLToDiskPath(res3.OutDir, "/", res3.Manifest.EntryJS)
	jsRaw, err := os.ReadFile(jsPath)
	if err != nil {
		t.Fatalf("read rebuilt entry JS: %v", err)
	}
	if !strings.Contains(string(jsRaw), "APP_V2:") {
		t.Errorf("rebuilt JS missing APP_V2 marker")
	}

	// 4) Adding a new file in public/ invalidates and reports the added file.
	writeTestFile(t, filepath.Join(root, "public", "robots.txt"), "User-agent: *\nAllow: /\n")
	res4, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("build after public/robots.txt add failed: %v", err)
	}
	if res4.CacheHit {
		t.Fatal("adding public/robots.txt must invalidate cache")
	}
	summary4 := formatBuildSummary(res4)
	if !strings.Contains(summary4, "added public/robots.txt") {
		t.Errorf("expected summary to mention added public/robots.txt, got:\n%s", summary4)
	}

	// 5) Changing a build-relevant non-secret SPA_* env var invalidates cache.
	t.Setenv("SPA_API_HOST", "https://staging-api.hanzo.ai")
	res5, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist",
		CacheDir: cacheDir,
		Compress: true,
	})
	if err != nil {
		t.Fatalf("build after SPA_API_HOST change failed: %v", err)
	}
	if res5.CacheHit {
		t.Fatal("changing non-secret SPA_API_HOST must invalidate cache")
	}

	// 6) Verify resolveCacheDir precedence: flag > HANZO_SPA_CACHE_DIR > XDG_CACHE_HOME > <root>/.spa-cache.
	t.Setenv("HANZO_SPA_CACHE_DIR", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if got := resolveCacheDir(root, ""); got != filepath.Join(root, ".spa-cache") {
		t.Errorf("default cacheDir = %q, want %q", got, filepath.Join(root, ".spa-cache"))
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Join(root, "xdg-cache"))
	if got := resolveCacheDir(root, ""); got != filepath.Join(root, "xdg-cache", "hanzo", "spa") {
		t.Errorf("XDG cacheDir = %q, want %q", got, filepath.Join(root, "xdg-cache", "hanzo", "spa"))
	}
	t.Setenv("HANZO_SPA_CACHE_DIR", filepath.Join(root, "hanzo-env-cache"))
	if got := resolveCacheDir(root, ""); got != filepath.Join(root, "hanzo-env-cache") {
		t.Errorf("HANZO_SPA_CACHE_DIR = %q, want %q", got, filepath.Join(root, "hanzo-env-cache"))
	}
	if got := resolveCacheDir(root, "explicit-cache"); got != filepath.Join(root, "explicit-cache") {
		t.Errorf("explicit flag cacheDir = %q, want %q", got, filepath.Join(root, "explicit-cache"))
	}
}

func TestRemoteCASUploadDownloadCorruptionOfflineAndSecretExclusion(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"cas-app","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("CAS_BUNDLE_OK");`)

	const wantToken = "test-cas-bearer-token-xyz"
	t.Setenv("TEST_CAS_TOKEN", wantToken)

	type storedBlob struct {
		data       []byte
		archiveSHA string
	}
	var mu sync.Mutex
	blobs := map[string]storedBlob{}
	putCount := 0
	getCount := 0
	totalReqs := 0
	var lastAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		totalReqs++
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()

		if !strings.HasPrefix(r.URL.Path, "/v1/cas/") || !strings.HasSuffix(r.URL.Path, ".tar.gz") {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/cas/"), ".tar.gz")

		switch r.Method {
		case http.MethodPut:
			if r.Header.Get("Authorization") != "Bearer "+wantToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			mu.Lock()
			putCount++
			blobs[key] = storedBlob{
				data:       body,
				archiveSHA: r.Header.Get("X-SPA-Archive-SHA256"),
			}
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			mu.Lock()
			getCount++
			blob, ok := blobs[key]
			mu.Unlock()
			if !ok {
				http.NotFound(w, r)
				return
			}
			if blob.archiveSHA != "" {
				w.Header().Set("X-SPA-Archive-SHA256", blob.archiveSHA)
			}
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(blob.data)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	// 1) Machine A builds cold and uploads to remote CAS.
	cacheDir1 := filepath.Join(t.TempDir(), "cache-a")
	res1, err := RunBuild(BuildOptions{
		Root:          root,
		OutDir:        "dist-a",
		CacheDir:      cacheDir1,
		CacheRemote:   srv.URL,
		CacheTokenEnv: "TEST_CAS_TOKEN",
		Compress:      true,
	})
	if err != nil {
		t.Fatalf("build 1 with remote CAS failed: %v", err)
	}
	if res1.CacheHit {
		t.Fatal("build 1 should be a cache miss")
	}
	mu.Lock()
	gotPuts := putCount
	gotAuth := lastAuth
	blob, hasBlob := blobs[res1.Manifest.InputHash]
	mu.Unlock()
	if gotPuts != 1 || !hasBlob {
		t.Fatalf("expected 1 remote PUT for %s, got puts=%d hasBlob=%v", res1.Manifest.InputHash, gotPuts, hasBlob)
	}
	if gotAuth != "Bearer "+wantToken {
		t.Errorf("Authorization header = %q, want %q", gotAuth, "Bearer "+wantToken)
	}
	if blob.archiveSHA != sha256Bytes(blob.data) {
		t.Errorf("X-SPA-Archive-SHA256 = %q, want %q", blob.archiveSHA, sha256Bytes(blob.data))
	}

	// 2) Machine B starts with a completely EMPTY cacheDir2 and gets a remote CAS hit!
	cacheDir2 := filepath.Join(t.TempDir(), "cache-b")
	res2, err := RunBuild(BuildOptions{
		Root:          root,
		OutDir:        "dist-b",
		CacheDir:      cacheDir2,
		CacheRemote:   srv.URL,
		CacheTokenEnv: "TEST_CAS_TOKEN",
		Compress:      true,
	})
	if err != nil {
		t.Fatalf("build 2 remote CAS hit failed: %v", err)
	}
	if !res2.CacheHit || res2.CacheSource != "remote" {
		t.Fatalf("expected remote cache hit on fresh cacheDir2, got hit=%v source=%q", res2.CacheHit, res2.CacheSource)
	}
	files1 := collectDirFiles(t, res1.OutDir)
	files2 := collectDirFiles(t, res2.OutDir)
	if len(files1) != len(files2) {
		t.Fatalf("remote restored file count = %d, want %d", len(files2), len(files1))
	}
	for rel, b1 := range files1 {
		if !bytes.Equal(b1, files2[rel]) {
			t.Fatalf("remote restored file %s does not match original", rel)
		}
	}

	// 3) -offline strictly refuses ALL network fetches & uploads (zero HTTP requests).
	mu.Lock()
	reqsBeforeOffline := totalReqs
	mu.Unlock()

	offlineClient := newRemoteCAS(srv.URL, "TEST_CAS_TOKEN", true)
	if _, _, err := offlineClient.Get(context.Background(), res1.Manifest.InputHash, "", filepath.Join(t.TempDir(), "out")); !errors.Is(err, ErrCASOffline) {
		t.Fatalf("offlineClient.Get err = %v, want ErrCASOffline", err)
	}
	if _, _, err := offlineClient.Put(context.Background(), res1.Manifest.InputHash, res1.OutDir); !errors.Is(err, ErrCASOffline) {
		t.Fatalf("offlineClient.Put err = %v, want ErrCASOffline", err)
	}

	cacheDirOffline := filepath.Join(t.TempDir(), "cache-offline")
	resOffline, err := RunBuild(BuildOptions{
		Root:          root,
		OutDir:        "dist-offline",
		CacheDir:      cacheDirOffline,
		CacheRemote:   srv.URL,
		CacheTokenEnv: "TEST_CAS_TOKEN",
		Offline:       true,
		Compress:      true,
	})
	if err != nil {
		t.Fatalf("offline build failed: %v", err)
	}
	if resOffline.CacheHit {
		t.Fatal("offline build with empty local cache must not hit remote")
	}
	mu.Lock()
	reqsAfterOffline := totalReqs
	mu.Unlock()
	if reqsAfterOffline != reqsBeforeOffline {
		t.Fatalf("-offline mode sent %d network requests, want 0", reqsAfterOffline-reqsBeforeOffline)
	}

	// 4) SHA-256 corruption on remote CAS -> MUST fail closed BEFORE extraction!
	corrupted := make([]byte, len(blob.data))
	copy(corrupted, blob.data)
	corrupted[len(corrupted)/2] ^= 0xff
	mu.Lock()
	blobs[res1.Manifest.InputHash] = storedBlob{
		data:       corrupted,
		archiveSHA: blob.archiveSHA, // original header SHA no longer matches corrupted bytes
	}
	mu.Unlock()

	corruptDest := filepath.Join(t.TempDir(), "dist-corrupt")
	onlineClient := newRemoteCAS(srv.URL, "TEST_CAS_TOKEN", false)
	if _, _, err := onlineClient.Get(context.Background(), res1.Manifest.InputHash, blob.archiveSHA, corruptDest); !errors.Is(err, ErrCASIntegrityMismatch) {
		t.Fatalf("corrupted remote archive err = %v, want ErrCASIntegrityMismatch", err)
	}
	if _, err := os.Stat(corruptDest); !os.IsNotExist(err) {
		t.Fatal("corrupted archive must NOT create or activate destDir")
	}

	// Even via RunBuild, corrupted remote CAS must fail closed!
	cacheDirCorrupt := filepath.Join(t.TempDir(), "cache-corrupt")
	if _, err := RunBuild(BuildOptions{
		Root:          root,
		OutDir:        "dist-runbuild-corrupt",
		CacheDir:      cacheDirCorrupt,
		CacheRemote:   srv.URL,
		CacheTokenEnv: "TEST_CAS_TOKEN",
		Compress:      true,
	}); !errors.Is(err, ErrCASIntegrityMismatch) {
		t.Fatalf("RunBuild against corrupted remote CAS err = %v, want ErrCASIntegrityMismatch", err)
	}

	// 5) Secret-file exclusion: NEVER archive .env, .env.*, *.pem, *.key, *.p12, id_rsa*, credentials.json.
	secretDir := t.TempDir()
	writeTestFile(t, filepath.Join(secretDir, "index.html"), "<html>ok</html>")
	writeTestFile(t, filepath.Join(secretDir, "assets", "app.js"), "console.log(1);")
	secretFiles := []string{
		".env",
		".env.production",
		"certs/server.pem",
		"certs/private.key",
		"certs/client.p12",
		"ssh/id_rsa",
		"ssh/id_rsa.pub",
		"gcp/credentials.json",
	}
	for _, sf := range secretFiles {
		writeTestFile(t, filepath.Join(secretDir, filepath.FromSlash(sf)), "TOP_SECRET_MATERIAL")
	}

	archiveBytes, _, skipped, err := packDistTarGz(secretDir)
	if err != nil {
		t.Fatalf("packDistTarGz failed: %v", err)
	}
	if len(skipped) != len(secretFiles) {
		t.Fatalf("skipped secrets count = %d (%v), want %d (%v)", len(skipped), skipped, len(secretFiles), secretFiles)
	}
	// Inspect tar entries to prove ZERO secret files are present in archiveBytes.
	gr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	tr := tar.NewReader(gr)
	var archivedNames []string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next: %v", err)
		}
		archivedNames = append(archivedNames, hdr.Name)
		if isSecretFile(hdr.Name) {
			t.Errorf("secret file %q leaked into CAS archive!", hdr.Name)
		}
	}
	_ = gr.Close()
	sort.Strings(archivedNames)
	wantArchived := []string{"assets/app.js", "index.html"}
	if strings.Join(archivedNames, ",") != strings.Join(wantArchived, ",") {
		t.Errorf("archived files = %v, want %v", archivedNames, wantArchived)
	}

	// Crafted remote archive containing a secret file (.env) must fail closed on extract!
	var badBuf bytes.Buffer
	gw := gzip.NewWriter(&badBuf)
	tw := tar.NewWriter(gw)
	payload := []byte("SECRET=123\n")
	_ = tw.WriteHeader(&tar.Header{Name: ".env", Mode: 0o644, Size: int64(len(payload)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(payload)
	_ = tw.Close()
	_ = gw.Close()
	badDest := filepath.Join(t.TempDir(), "bad-secret-extract")
	if err := extractVerifiedTarGz(badBuf.Bytes(), "", "", badDest); !errors.Is(err, ErrCASSecretFile) {
		t.Fatalf("extract archive containing .env err = %v, want ErrCASSecretFile", err)
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatal("archive containing secret file must not create destDir")
	}
}

func TestBuildSSGRoutesMultiRouteDeliveryAndSEO(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"hanzo-markets","displayName":"Hanzo Markets"}`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("SSG_APP_BOOT");`)
	routesJSON := `[
  {
    "path": "/app/home",
    "title": "Home · Hanzo Markets",
    "description": "Real-time sovereign markets dashboard",
    "canonical": "https://markets.hanzo.ai/app/home"
  },
  {
    "path": "/app/packets",
    "title": "Packets · Hanzo Markets",
    "description": "Live packet explorer and telemetry"
  }
]`
	routesFile := filepath.Join(root, "routes.json")
	writeTestFile(t, routesFile, routesJSON)

	// 1) Build with -routes pointing to JSON file + -canonical-base + compression.
	res, err := RunBuild(BuildOptions{
		Root:          root,
		OutDir:        "dist",
		Routes:        "routes.json",
		CanonicalBase: "https://markets.hanzo.ai",
		Compress:      true,
		NoCache:       true,
	})
	if err != nil {
		t.Fatalf("SSG build failed: %v", err)
	}

	homeHTMLPath := filepath.Join(res.OutDir, "app", "home", "index.html")
	packetsHTMLPath := filepath.Join(res.OutDir, "app", "packets", "index.html")
	for _, p := range []string{homeHTMLPath, packetsHTMLPath} {
		for _, suffix := range []string{"", ".gz", ".br"} {
			if _, err := os.Stat(p + suffix); err != nil {
				t.Fatalf("expected SSG output %s%s: %v", p, suffix, err)
			}
		}
	}

	homeBytes, _ := os.ReadFile(homeHTMLPath)
	homeHTML := string(homeBytes)
	for _, want := range []string{
		`<title>Home · Hanzo Markets</title>`,
		`<meta name="description" content="Real-time sovereign markets dashboard" />`,
		`<link rel="canonical" href="https://markets.hanzo.ai/app/home" />`,
		res.Manifest.EntryJS,
	} {
		if !strings.Contains(homeHTML, want) {
			t.Errorf("dist/app/home/index.html missing %q\n%s", want, homeHTML)
		}
	}

	packetsBytes, _ := os.ReadFile(packetsHTMLPath)
	packetsHTML := string(packetsBytes)
	for _, want := range []string{
		`<title>Packets · Hanzo Markets</title>`,
		`<meta name="description" content="Live packet explorer and telemetry" />`,
		`<link rel="canonical" href="https://markets.hanzo.ai/app/packets" />`,
	} {
		if !strings.Contains(packetsHTML, want) {
			t.Errorf("dist/app/packets/index.html missing %q\n%s", want, packetsHTML)
		}
	}

	// Serve via real spaHandler and verify HTTP 200 with per-route SEO metadata!
	srv := httptest.NewServer(spaHandler(res.OutDir))
	defer srv.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	for _, tc := range []struct {
		path      string
		wantTitle string
	}{
		{"/app/home", "<title>Home · Hanzo Markets</title>"},
		{"/app/packets", "<title>Packets · Hanzo Markets</title>"},
	} {
		resp, err := client.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		if !strings.Contains(string(body), tc.wantTitle) {
			t.Errorf("GET %s missing %q in response:\n%s", tc.path, tc.wantTitle, body)
		}
	}

	// 2) Comma-separated -routes list with custom index.html template.
	rootCSV := t.TempDir()
	writeTestFile(t, filepath.Join(rootCSV, "index.html"), `<!doctype html>
<html><head><title>Custom Base</title></head><body><div id="root"></div><script type="module" src="/src/main.ts"></script></body></html>`)
	writeTestFile(t, filepath.Join(rootCSV, "src", "main.ts"), `console.log("CSV_SSG");`)

	resCSV, err := RunBuild(BuildOptions{
		Root:     rootCSV,
		OutDir:   "dist",
		Routes:   "/app/home, /app/packets",
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("CSV routes build failed: %v", err)
	}
	for _, rel := range []string{"app/home/index.html", "app/home/index.html.gz", "app/home/index.html.br", "app/packets/index.html", "app/packets/index.html.gz", "app/packets/index.html.br"} {
		if _, err := os.Stat(filepath.Join(resCSV.OutDir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("CSV routes build missing %s: %v", rel, err)
		}
	}

	// 3) Reject unsafe path traversal in -routes.
	if _, err := RunBuild(BuildOptions{
		Root:   rootCSV,
		OutDir: "dist-bad",
		Routes: "/../etc/passwd",
	}); err == nil {
		t.Error("expected error for path traversal in -routes")
	}
}

func TestBuildSignedReproducibleBundleManifest(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "package.json"), `{"name":"signed-bundle-app","version":"1.0.0"}`)
	writeTestFile(t, filepath.Join(root, "public", "favicon.svg"), `<svg xmlns="http://www.w3.org/2000/svg"/>`)
	writeTestFile(t, filepath.Join(root, "src", "main.ts"), `console.log("SIGNED_REPRODUCIBLE_BUNDLE");`)

	// Two completely independent builds separated in time.
	res1, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist1",
		BasePath: "/markets",
		Routes:   "/app/packets,/app/home",
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("build 1 failed: %v", err)
	}

	time.Sleep(15 * time.Millisecond)

	res2, err := RunBuild(BuildOptions{
		Root:     root,
		OutDir:   "dist2",
		BasePath: "/markets",
		Routes:   "/app/home,/app/packets", // different CLI order -> still identical sorted output!
		Compress: true,
		NoCache:  true,
	})
	if err != nil {
		t.Fatalf("build 2 failed: %v", err)
	}

	raw1, err := os.ReadFile(filepath.Join(res1.OutDir, "bundle-manifest.json"))
	if err != nil {
		t.Fatalf("read dist1/bundle-manifest.json: %v", err)
	}
	raw2, err := os.ReadFile(filepath.Join(res2.OutDir, "bundle-manifest.json"))
	if err != nil {
		t.Fatalf("read dist2/bundle-manifest.json: %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatalf("bundle-manifest.json differs across independent builds!\ndist1:\n%s\ndist2:\n%s", raw1, raw2)
	}

	var bm BundleManifest
	if err := json.Unmarshal(raw1, &bm); err != nil {
		t.Fatalf("unmarshal bundle-manifest.json: %v", err)
	}
	if len(bm.BundleDigest) != 64 || bm.BundleDigest != res2.BundleManifest.BundleDigest {
		t.Fatalf("unexpected bundleDigest: bm1=%q bm2=%q", bm.BundleDigest, res2.BundleManifest.BundleDigest)
	}
	if bm.InputHash != res1.Manifest.InputHash || len(bm.InputHash) != 64 {
		t.Errorf("bundle manifest inputHash=%q want %q", bm.InputHash, res1.Manifest.InputHash)
	}
	if bm.CompilerVersion != version {
		t.Errorf("compilerVersion=%q want %q", bm.CompilerVersion, version)
	}
	if bm.BasePath != "/markets/" {
		t.Errorf("basePath=%q want /markets/", bm.BasePath)
	}
	if strings.Join(bm.Routes, ",") != "/app/home,/app/packets" {
		t.Errorf("routes=%v want [/app/home /app/packets]", bm.Routes)
	}
	if len(bm.Files) < 6 {
		t.Errorf("expected >=6 files in bundle-manifest.json, got %d", len(bm.Files))
	}
	for i, f := range bm.Files {
		if f.Path == "bundle-manifest.json" {
			t.Error("bundle-manifest.json must not hash itself")
		}
		if len(f.SHA256) != 64 || f.Bytes <= 0 {
			t.Errorf("invalid file entry %+v", f)
		}
		if i > 0 && bm.Files[i-1].Path >= f.Path {
			t.Errorf("bundle-manifest files[] not strictly sorted at %s", f.Path)
		}
	}

	// End-to-end verification passes on clean bundle.
	if _, err := VerifyBundleManifest(res1.OutDir); err != nil {
		t.Fatalf("VerifyBundleManifest(dist1) failed: %v", err)
	}

	// Tampering with any emitted file fails verification!
	targetFile := filepath.Join(res1.OutDir, "app", "home", "index.html")
	origBytes, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, append(origBytes, ' '), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBundleManifest(res1.OutDir); err == nil {
		t.Fatal("VerifyBundleManifest must fail after tampering with dist/app/home/index.html")
	}

	// Restoring original file passes again; injecting an extra unmanifested file fails!
	if err := os.WriteFile(targetFile, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(res1.OutDir, "untracked.js"), "alert(1)")
	if _, err := VerifyBundleManifest(res1.OutDir); err == nil {
		t.Fatal("VerifyBundleManifest must fail when an unexpected unmanifested file is present")
	}
}
