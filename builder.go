package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/evanw/esbuild/pkg/api"
)

// BuildOptions configures a native Go @hanzo/gui + esbuild production or dev build.
type BuildOptions struct {
	Root            string
	Entry           string
	OutDir          string
	BasePath        string
	Title           string
	PublicDir       string
	HTMLFile        string
	Aliases         map[string]string
	SourceMap       string
	CacheDir        string
	CacheRemote     string
	CacheTokenEnv   string
	Offline         bool
	NoCache         bool
	Routes          string
	SSG             bool
	CanonicalBase   string
	Compress        bool
	NoConsolidate   bool
	MaxEntryBrBytes int64
	MaxInitBrBytes  int64
	Dev             bool
}

type aliasFlag map[string]string

func (a *aliasFlag) String() string {
	if a == nil || len(*a) == 0 {
		return ""
	}
	keys := make([]string, 0, len(*a))
	for k := range *a {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+(*a)[k])
	}
	return strings.Join(parts, ",")
}

func (a *aliasFlag) Set(val string) error {
	from, to, ok := strings.Cut(val, "=")
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if !ok || from == "" || to == "" {
		return fmt.Errorf("invalid alias %q: expected from=to", val)
	}
	if *a == nil {
		*a = make(map[string]string)
	}
	(*a)[from] = to
	return nil
}

func normalizeBasePath(raw string) string {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "/"
	}
	return "/" + trimmed + "/"
}

// ChunkInfo records exact raw and compressed byte sizes for an emitted JS/CSS chunk.
type ChunkInfo struct {
	Path string `json:"path"`
	Raw  int64  `json:"raw"`
	Br   int64  `json:"br"`
	Gz   int64  `json:"gz"`
}

// BuildManifest is written to <out>/build-manifest.json after every production build.
// All lists are sorted deterministically and wall-clock fields (e.g. durationMs,
// builtAt) are intentionally omitted so identical builds produce byte-for-byte
// identical dist/ trees.
type BuildManifest struct {
	EntryJS                    string      `json:"entryJs"`
	CSS                        []string    `json:"css"`
	Assets                     []string    `json:"assets"`
	AssetCount                 int         `json:"assetCount"`
	EntryBytes                 int64       `json:"entryBytes"`
	EntryBrotliBytes           int64       `json:"entryBrotliBytes"`
	EntryGzipBytes             int64       `json:"entryGzipBytes"`
	CSSBytes                   int64       `json:"cssBytes"`
	CSSBrotliBytes             int64       `json:"cssBrotliBytes"`
	InitialTransferBrotliBytes int64       `json:"initialTransferBrotliBytes"`
	TotalBytes                 int64       `json:"totalBytes"`
	Precompressed              int         `json:"precompressed"`
	Chunks                     []ChunkInfo `json:"chunks"`
	InputHash                  string      `json:"inputHash"`
}

// BuildResult summarizes a completed build. Wall-clock timing is exposed on
// BuildResult for CLI reporting without polluting deterministic build-manifest.json.
type BuildResult struct {
	OutDir           string
	Manifest         BuildManifest
	BundleManifest   BundleManifest
	DurationMs       int64
	CacheHit         bool
	CacheSource      string
	CacheMissReasons []string
}

type esbuildMetafile struct {
	Inputs map[string]struct {
		Bytes int64 `json:"bytes"`
	} `json:"inputs"`
	Outputs map[string]struct {
		Bytes      int64  `json:"bytes"`
		EntryPoint string `json:"entryPoint"`
		CSSBundle  string `json:"cssBundle"`
	} `json:"outputs"`
}

func runBuildCLI(args []string) {
	fs := flag.NewFlagSet("build", flag.ExitOnError)
	var opts BuildOptions
	var aliases aliasFlag
	var useCache bool
	var noCache bool
	fs.StringVar(&opts.Root, "root", ".", "Project root directory")
	fs.StringVar(&opts.Entry, "entry", "", "Entry file (auto-detects index.html script or src/main.tsx, src/index.tsx, src/main.ts, src/index.ts)")
	fs.StringVar(&opts.OutDir, "out", "dist", "Output directory")
	fs.StringVar(&opts.BasePath, "base-path", "/", "URL base path prefix for emitted assets and config.json (e.g. /admin)")
	fs.StringVar(&opts.Title, "title", "", "HTML document title (defaults to package.json name or \"Hanzo\")")
	fs.StringVar(&opts.PublicDir, "public", "", "Static public directory to copy into out (defaults to <root>/public if present)")
	fs.StringVar(&opts.HTMLFile, "html", "", "Custom HTML template file (defaults to <root>/index.html if present)")
	fs.Var(&aliases, "alias", "Repeatable module alias mapping from=to (relative paths resolve against -root)")
	fs.StringVar(&opts.SourceMap, "sourcemap", "none", "Source map mode: none, linked, external, inline")
	fs.BoolVar(&useCache, "cache", true, "Enable content-addressed build cache")
	fs.BoolVar(&noCache, "no-cache", false, "Disable content-addressed build cache (force cold build)")
	fs.StringVar(&opts.CacheDir, "cache-dir", "", "Build cache directory (defaults to HANZO_SPA_CACHE_DIR, XDG_CACHE_HOME/hanzo/spa, or <root>/.spa-cache)")
	fs.BoolVar(&opts.Offline, "offline", false, "Strictly local-only mode (refuse all remote cache network fetches/uploads)")
	fs.StringVar(&opts.CacheRemote, "cache-remote", "", "Optional remote CAS base URL (GET/PUT <url>/v1/cas/<sha256>.tar.gz)")
	fs.StringVar(&opts.CacheTokenEnv, "cache-token-env", defaultCacheTokenEnv, "Environment variable name holding Bearer token for remote CAS")
	fs.StringVar(&opts.Routes, "routes", "", "SSG routes: comma-separated paths (/app/home,/app/packets) or path to JSON file")
	fs.BoolVar(&opts.SSG, "ssg", false, "Enable native static site generation (auto-loads routes.json if -routes is unset)")
	fs.StringVar(&opts.CanonicalBase, "canonical-base", "", "Optional canonical origin prefix for SSG routes (e.g. https://markets.hanzo.ai)")
	fs.BoolVar(&opts.Compress, "compress", true, "Precompress static assets with gzip (.gz) and brotli (.br)")
	fs.BoolVar(&opts.NoConsolidate, "no-consolidate", false, "Disable static entry chunk consolidation (keep raw esbuild chunk fan-out)")
	fs.Int64Var(&opts.MaxEntryBrBytes, "max-entry-br", 0, "Fail build if consolidated entry JS Brotli bytes exceed this limit (0 = disabled, e.g. 512000 for 500 KiB)")
	fs.Int64Var(&opts.MaxInitBrBytes, "max-initial-br", 0, "Fail build if initial transfer Brotli bytes (HTML+JS+CSS) exceed this limit (0 = disabled)")
	_ = fs.Parse(args)
	if len(aliases) > 0 {
		opts.Aliases = map[string]string(aliases)
	}
	opts.NoCache = !useCache || noCache

	res, err := RunBuild(opts)
	if err != nil {
		log.Fatalf("spa build: %v", err)
	}
	fmt.Println(formatBuildSummary(res))
}

func formatBuildSummary(res *BuildResult) string {
	var prefix string
	if !res.CacheHit && len(res.CacheMissReasons) > 0 {
		prefix = "cache miss: " + strings.Join(res.CacheMissReasons, ", ") + "\n"
	}
	if res.CacheHit {
		source := ""
		if res.CacheSource == "remote" {
			source = " [remote]"
		}
		return fmt.Sprintf("spa build cache hit%s in %dms (hash=%s) -> %s (total=%dB, initial_br=%dB)",
			source,
			res.DurationMs,
			shortHash(res.Manifest.InputHash),
			res.OutDir,
			res.Manifest.TotalBytes,
			res.Manifest.InitialTransferBrotliBytes,
		)
	}
	return fmt.Sprintf("%sspa build complete in %dms -> %s (entry=%s, css=%d, assets=%d, total=%dB, initial_br=%dB, precompressed=%d, hash=%s, digest=%s)",
		prefix,
		res.DurationMs,
		res.OutDir,
		res.Manifest.EntryJS,
		len(res.Manifest.CSS),
		res.Manifest.AssetCount,
		res.Manifest.TotalBytes,
		res.Manifest.InitialTransferBrotliBytes,
		res.Manifest.Precompressed,
		shortHash(res.Manifest.InputHash),
		shortHash(res.BundleManifest.BundleDigest),
	)
}

// RunBuild executes a full production build using native Go esbuild + @hanzo/gui
// single-instance resolution, native MDX compilation, incremental dependency-
// graph invalidation, optional shared remote CAS, native multi-route SSG,
// deterministic build-manifest.json + signed bundle-manifest.json, and optional
// gzip+brotli precompression.
func RunBuild(opts BuildOptions) (*BuildResult, error) {
	started := time.Now()
	cfg, err := resolveBuildConfig(opts)
	if err != nil {
		return nil, err
	}

	if cfg.outDir == "/" || cfg.outDir == cfg.absRoot || strings.HasPrefix(cfg.absRoot, cfg.outDir+string(os.PathSeparator)) {
		return nil, fmt.Errorf("refusing to clean unsafe outdir %q (overlaps project root %q)", cfg.outDir, cfg.absRoot)
	}

	remoteCAS := newRemoteCAS(cfg.cacheRemote, cfg.cacheTokenEnv, cfg.offline)
	var missReasons []string

	// Fast path: check persisted dependency graph (.spa-cache/graph.json) FIRST.
	// If zero tracked inputs changed (even when unrelated files like README.md,
	// tests/, or docs/ changed), hit cache immediately without invoking esbuild.
	if !opts.NoCache {
		if prevGraph, loadErr := loadBuildGraph(cfg.cacheDir); loadErr == nil && prevGraph != nil {
			matched, reasons := checkDependencyGraph(cfg, prevGraph)
			if matched {
				if cachedManifest, cachedBundle, hit, restoreErr := tryRestoreCache(cfg.cacheDir, prevGraph.InputHash, cfg.outDir); restoreErr != nil {
					log.Printf("spa build: cache restore failed (%v); falling back to full build", restoreErr)
				} else if hit {
					var bm BundleManifest
					if cachedBundle != nil {
						bm = *cachedBundle
					}
					if err := checkBuildBudgets(opts, *cachedManifest); err != nil {
						return nil, err
					}
					return &BuildResult{
						OutDir:         cfg.outDir,
						Manifest:       *cachedManifest,
						BundleManifest: bm,
						DurationMs:     time.Since(started).Milliseconds(),
						CacheHit:       true,
						CacheSource:    "local",
					}, nil
				}
				if remoteCAS != nil && !cfg.offline {
					cachedManifest, archiveSHA, rErr := remoteCAS.Get(context.Background(), prevGraph.InputHash, prevGraph.ArchiveSHA256, cfg.outDir)
					if errors.Is(rErr, ErrCASIntegrityMismatch) || errors.Is(rErr, ErrCASSecretFile) {
						return nil, rErr
					}
					if rErr == nil {
						if err := saveBuildCache(cfg.cacheDir, prevGraph.InputHash, cfg.outDir); err != nil {
							log.Printf("spa build: save local cache after remote hit failed: %v", err)
						}
						if archiveSHA != "" && prevGraph.ArchiveSHA256 == "" {
							prevGraph.ArchiveSHA256 = archiveSHA
							_ = saveBuildGraph(cfg.cacheDir, prevGraph)
						}
						var bm BundleManifest
						if parsedBM, err := readBundleManifest(cfg.outDir); err == nil {
							bm = *parsedBM
						}
						return &BuildResult{
							OutDir:         cfg.outDir,
							Manifest:       *cachedManifest,
							BundleManifest: bm,
							DurationMs:     time.Since(started).Milliseconds(),
							CacheHit:       true,
							CacheSource:    "remote",
						}, nil
					}
					if !errors.Is(rErr, ErrCASMiss) {
						log.Printf("spa build: remote cache fetch failed (%v); falling back to local build", rErr)
					}
				}
			} else {
				missReasons = reasons
			}
		}
	}

	if err := os.RemoveAll(cfg.outDir); err != nil {
		return nil, fmt.Errorf("clean outdir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(cfg.outDir, "assets"), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir assets: %w", err)
	}

	if err := copyStaticAssets(cfg); err != nil {
		return nil, err
	}

	workerTracker := newWorkerAssetTracker()
	esOpts := createEsbuildOptionsWithTracker(cfg, workerTracker)
	result := api.Build(esOpts)
	if len(result.Errors) > 0 {
		return nil, formatEsbuildErrors(result.Errors)
	}

	metaInputs, err := extractMetafileInputPaths(result.Metafile, cfg.absRoot)
	if err != nil {
		return nil, err
	}
	graph, err := buildDependencyGraph(cfg, metaInputs, workerTracker.inputs())
	if err != nil {
		return nil, fmt.Errorf("build dependency graph: %w", err)
	}
	inputHash := graph.InputHash

	// Secondary cache lookup after exact graph extraction: handles cold caches
	// (e.g. fresh CI runner pulling from -cache-remote) and git branch reverts.
	if !opts.NoCache {
		if cachedManifest, cachedBundle, hit, restoreErr := tryRestoreCache(cfg.cacheDir, inputHash, cfg.outDir); restoreErr == nil && hit {
			_ = saveBuildGraph(cfg.cacheDir, graph)
			var bm BundleManifest
			if cachedBundle != nil {
				bm = *cachedBundle
			}
			return &BuildResult{
				OutDir:         cfg.outDir,
				Manifest:       *cachedManifest,
				BundleManifest: bm,
				DurationMs:     time.Since(started).Milliseconds(),
				CacheHit:       true,
				CacheSource:    "local",
			}, nil
		}
		if remoteCAS != nil && !cfg.offline {
			cachedManifest, archiveSHA, rErr := remoteCAS.Get(context.Background(), inputHash, "", cfg.outDir)
			if errors.Is(rErr, ErrCASIntegrityMismatch) || errors.Is(rErr, ErrCASSecretFile) {
				_ = os.RemoveAll(cfg.outDir)
				return nil, rErr
			}
			if rErr == nil {
				graph.ArchiveSHA256 = archiveSHA
				if err := saveBuildCache(cfg.cacheDir, inputHash, cfg.outDir); err != nil {
					log.Printf("spa build: save local cache after remote hit failed: %v", err)
				}
				if err := saveBuildGraph(cfg.cacheDir, graph); err != nil {
					log.Printf("spa build: save graph failed: %v", err)
				}
				var bm BundleManifest
				if parsedBM, err := readBundleManifest(cfg.outDir); err == nil {
					bm = *parsedBM
				}
				return &BuildResult{
					OutDir:         cfg.outDir,
					Manifest:       *cachedManifest,
					BundleManifest: bm,
					DurationMs:     time.Since(started).Milliseconds(),
					CacheHit:       true,
					CacheSource:    "remote",
				}, nil
			}
			if !errors.Is(rErr, ErrCASMiss) {
				log.Printf("spa build: remote cache fetch failed (%v); continuing local build", rErr)
			}
		}
	}

	jsEntry, cssEntries, assets, totalBytes, err := parseBuildMetafile(result.Metafile, cfg.absRoot, cfg.outDir, cfg.entryPath, cfg.basePath)
	if err != nil {
		return nil, err
	}

	jsEntry, assets, totalBytes, err = consolidateEntryStaticChunks(cfg, result.Metafile, jsEntry, assets, totalBytes)
	if err != nil {
		return nil, err
	}

	// Merge any emitted ?worker assets deterministically.
	for _, wa := range workerTracker.list() {
		assets = append(assets, wa.pubURL)
		totalBytes += wa.bytes
	}
	sort.Strings(cssEntries)
	sort.Strings(assets)

	if err := writeBuildConfig(cfg.outDir); err != nil {
		return nil, fmt.Errorf("write config.json: %w", err)
	}

	baseHTMLParams := htmlRenderParams{
		Title:      cfg.title,
		BasePath:   cfg.basePath,
		JSEntry:    jsEntry,
		CSSEntries: cssEntries,
		DevHMR:     false,
	}
	htmlDoc, err := renderHTMLDocument(cfg.htmlTemplate, baseHTMLParams)
	if err != nil {
		return nil, err
	}
	if err := writeSPAShells(cfg.outDir, htmlDoc); err != nil {
		return nil, err
	}

	emittedRoutes, err := writeSSGRoutes(cfg, baseHTMLParams)
	if err != nil {
		return nil, err
	}

	precompressed := 0
	if opts.Compress {
		n, err := precompressDir(cfg.outDir)
		if err != nil {
			return nil, fmt.Errorf("precompress: %w", err)
		}
		precompressed = n
	}

	manifest, err := buildDeterministicManifest(cfg, jsEntry, cssEntries, assets, totalBytes, precompressed, inputHash)
	if err != nil {
		return nil, err
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestBytes = append(manifestBytes, '\n')
	if err := os.WriteFile(filepath.Join(cfg.outDir, "build-manifest.json"), manifestBytes, 0o644); err != nil {
		return nil, fmt.Errorf("write build-manifest.json: %w", err)
	}

	bundleManifest, err := buildBundleManifest(cfg.outDir, inputHash, cfg.basePath, emittedRoutes)
	if err != nil {
		return nil, fmt.Errorf("build bundle-manifest.json: %w", err)
	}
	if err := writeBundleManifest(cfg.outDir, bundleManifest); err != nil {
		return nil, fmt.Errorf("write bundle-manifest.json: %w", err)
	}

	if !opts.NoCache {
		if err := saveBuildCache(cfg.cacheDir, inputHash, cfg.outDir); err != nil {
			log.Printf("spa build: save cache failed: %v", err)
		}
		if remoteCAS != nil && !cfg.offline {
			archiveSHA, _, putErr := remoteCAS.Put(context.Background(), inputHash, cfg.outDir)
			if putErr != nil {
				log.Printf("spa build: remote cache upload failed: %v", putErr)
			} else {
				graph.ArchiveSHA256 = archiveSHA
			}
		}
		if err := saveBuildGraph(cfg.cacheDir, graph); err != nil {
			log.Printf("spa build: save graph failed: %v", err)
		}
	}

	if err := checkBuildBudgets(opts, manifest); err != nil {
		return nil, err
	}

	return &BuildResult{
		OutDir:           cfg.outDir,
		Manifest:         manifest,
		BundleManifest:   bundleManifest,
		DurationMs:       time.Since(started).Milliseconds(),
		CacheHit:         false,
		CacheMissReasons: missReasons,
	}, nil
}
func checkBuildBudgets(opts BuildOptions, m BuildManifest) error {
	if opts.MaxEntryBrBytes > 0 && m.EntryBrotliBytes > opts.MaxEntryBrBytes {
		return fmt.Errorf("performance budget exceeded: entry JS brotli %d B > limit %d B (%s)", m.EntryBrotliBytes, opts.MaxEntryBrBytes, m.EntryJS)
	}
	if opts.MaxInitBrBytes > 0 && m.InitialTransferBrotliBytes > opts.MaxInitBrBytes {
		return fmt.Errorf("performance budget exceeded: initial transfer brotli %d B > limit %d B", m.InitialTransferBrotliBytes, opts.MaxInitBrBytes)
	}
	return nil
}

func buildDeterministicManifest(
	cfg resolvedBuildConfig,
	jsEntry string,
	cssEntries []string,
	assets []string,
	totalBytes int64,
	precompressed int,
	inputHash string,
) (BuildManifest, error) {
	if cssEntries == nil {
		cssEntries = []string{}
	}
	if assets == nil {
		assets = []string{}
	}
	sort.Strings(cssEntries)
	sort.Strings(assets)

	entryDisk := publicURLToDiskPath(cfg.outDir, cfg.basePath, jsEntry)
	entryRaw, entryBr, entryGz, err := measureAssetSizes(entryDisk)
	if err != nil {
		return BuildManifest{}, fmt.Errorf("measure entry %s: %w", jsEntry, err)
	}

	var cssRawTotal, cssBrTotal int64
	for _, cssURL := range cssEntries {
		cssDisk := publicURLToDiskPath(cfg.outDir, cfg.basePath, cssURL)
		raw, br, _, err := measureAssetSizes(cssDisk)
		if err != nil {
			return BuildManifest{}, fmt.Errorf("measure css %s: %w", cssURL, err)
		}
		cssRawTotal += raw
		cssBrTotal += br
	}

	_, htmlBr, _, err := measureAssetSizes(filepath.Join(cfg.outDir, "index.html"))
	if err != nil {
		return BuildManifest{}, fmt.Errorf("measure index.html: %w", err)
	}

	chunks := make([]ChunkInfo, 0, len(assets))
	for _, assetURL := range assets {
		ext := strings.ToLower(filepath.Ext(assetURL))
		if ext != ".js" && ext != ".mjs" && ext != ".css" {
			continue
		}
		disk := publicURLToDiskPath(cfg.outDir, cfg.basePath, assetURL)
		raw, br, gz, err := measureAssetSizes(disk)
		if err != nil {
			return BuildManifest{}, fmt.Errorf("measure chunk %s: %w", assetURL, err)
		}
		chunks = append(chunks, ChunkInfo{
			Path: assetURL,
			Raw:  raw,
			Br:   br,
			Gz:   gz,
		})
	}
	sort.Slice(chunks, func(i, j int) bool {
		return chunks[i].Path < chunks[j].Path
	})

	return BuildManifest{
		EntryJS:                    jsEntry,
		CSS:                        cssEntries,
		Assets:                     assets,
		AssetCount:                 len(assets),
		EntryBytes:                 entryRaw,
		EntryBrotliBytes:           entryBr,
		EntryGzipBytes:             entryGz,
		CSSBytes:                   cssRawTotal,
		CSSBrotliBytes:             cssBrTotal,
		InitialTransferBrotliBytes: htmlBr + entryBr + cssBrTotal,
		TotalBytes:                 totalBytes,
		Precompressed:              precompressed,
		Chunks:                     chunks,
		InputHash:                  inputHash,
	}, nil
}

func publicURLToDiskPath(outDir, basePath, pubURL string) string {
	normBase := normalizeBasePath(basePath)
	rel := strings.TrimPrefix(pubURL, normBase)
	rel = strings.TrimPrefix(rel, "/")
	return filepath.Join(outDir, filepath.FromSlash(rel))
}

func measureAssetSizes(diskPath string) (rawBytes, brBytes, gzBytes int64, err error) {
	fi, err := os.Stat(diskPath)
	if err != nil {
		return 0, 0, 0, err
	}
	rawBytes = fi.Size()

	haveBr := false
	if bfi, err := os.Stat(diskPath + ".br"); err == nil && !bfi.IsDir() {
		brBytes = bfi.Size()
		haveBr = true
	}
	haveGz := false
	if gfi, err := os.Stat(diskPath + ".gz"); err == nil && !gfi.IsDir() {
		gzBytes = gfi.Size()
		haveGz = true
	}
	if haveBr && haveGz {
		return rawBytes, brBytes, gzBytes, nil
	}

	raw, err := os.ReadFile(diskPath)
	if err != nil {
		return 0, 0, 0, err
	}
	if !haveBr {
		b, err := compressBrotliBytes(raw)
		if err != nil {
			return 0, 0, 0, err
		}
		brBytes = int64(len(b))
	}
	if !haveGz {
		g, err := compressGzipBytes(raw)
		if err != nil {
			return 0, 0, 0, err
		}
		gzBytes = int64(len(g))
	}
	return rawBytes, brBytes, gzBytes, nil
}

type resolvedBuildConfig struct {
	absRoot        string
	entryPath      string
	outDir         string
	cacheDir       string
	cacheRemote    string
	cacheTokenEnv  string
	offline        bool
	basePath       string
	publicDir      string
	title          string
	htmlTemplate   string
	htmlFilePath   string
	routes         []RouteSpec
	routesFilePath string
	canonicalBase  string
	aliases        map[string]string
	sourceMap      api.SourceMap
	sourceMapMode  string
	compress       bool
	noConsolidate  bool
	releaseBanner  string
	dev            bool
}

func parseSourceMap(mode string, isDev bool) (api.SourceMap, string, error) {
	norm := strings.ToLower(strings.TrimSpace(mode))
	if norm == "" {
		if isDev {
			return api.SourceMapInline, "inline", nil
		}
		return api.SourceMapNone, "none", nil
	}
	switch norm {
	case "none", "false", "off":
		return api.SourceMapNone, "none", nil
	case "linked", "true":
		return api.SourceMapLinked, "linked", nil
	case "external":
		return api.SourceMapExternal, "external", nil
	case "inline":
		return api.SourceMapInline, "inline", nil
	default:
		return api.SourceMapNone, "", fmt.Errorf("invalid -sourcemap mode %q (expected none, linked, external, inline)", mode)
	}
}

func resolveBuildConfig(opts BuildOptions) (resolvedBuildConfig, error) {
	root := opts.Root
	if root == "" {
		root = "."
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return resolvedBuildConfig{}, fmt.Errorf("resolve root: %w", err)
	}

	sm, smMode, err := parseSourceMap(opts.SourceMap, opts.Dev)
	if err != nil {
		return resolvedBuildConfig{}, err
	}

	var htmlTemplate string
	var htmlFilePath string
	if opts.HTMLFile != "" {
		p := opts.HTMLFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(absRoot, p)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return resolvedBuildConfig{}, fmt.Errorf("read html template %s: %w", p, err)
		}
		htmlTemplate = string(raw)
		htmlFilePath = filepath.Clean(p)
	} else {
		candidate := filepath.Join(absRoot, "index.html")
		if raw, err := os.ReadFile(candidate); err == nil {
			htmlTemplate = string(raw)
			htmlFilePath = candidate
		}
	}

	routes, routesFilePath, fileCanonicalBase, err := parseRoutesFlag(absRoot, opts.Routes, opts.SSG)
	if err != nil {
		return resolvedBuildConfig{}, err
	}
	canonicalBase := strings.TrimSpace(opts.CanonicalBase)
	if canonicalBase == "" {
		canonicalBase = fileCanonicalBase
	}

	entryPath, err := detectEntry(absRoot, opts.Entry, htmlTemplate)
	if err != nil {
		return resolvedBuildConfig{}, err
	}

	outDir := opts.OutDir
	if outDir == "" {
		outDir = "dist"
	}
	if !filepath.IsAbs(outDir) {
		outDir = filepath.Join(absRoot, outDir)
	}
	outDir = filepath.Clean(outDir)

	cacheDir := resolveCacheDir(absRoot, opts.CacheDir)

	publicDir := opts.PublicDir
	if publicDir == "" {
		candidate := filepath.Join(absRoot, "public")
		if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
			publicDir = candidate
		}
	} else if !filepath.IsAbs(publicDir) {
		publicDir = filepath.Join(absRoot, publicDir)
	}

	var aliases map[string]string
	if len(opts.Aliases) > 0 {
		aliases = make(map[string]string, len(opts.Aliases))
		for k, v := range opts.Aliases {
			aliases[k] = v
		}
	}

	cacheTokenEnv := strings.TrimSpace(opts.CacheTokenEnv)
	if cacheTokenEnv == "" {
		cacheTokenEnv = defaultCacheTokenEnv
	}

	// Give each production release fresh module URLs, including unchanged lazy
	// chunks. Hash the value so it cannot inject text into the generated code.
	var banner string
	if release := os.Getenv("SPA_ASSET_RELEASE"); release != "" && !opts.Dev {
		banner = fmt.Sprintf("/* release %x */", sha256.Sum256([]byte(release)))
	}
	return resolvedBuildConfig{
		releaseBanner:  banner,
		absRoot:        absRoot,
		entryPath:      entryPath,
		outDir:         outDir,
		cacheDir:       cacheDir,
		cacheRemote:    strings.TrimSpace(opts.CacheRemote),
		cacheTokenEnv:  cacheTokenEnv,
		offline:        opts.Offline,
		basePath:       normalizeBasePath(opts.BasePath),
		publicDir:      publicDir,
		title:          detectTitle(absRoot, opts.Title),
		htmlTemplate:   htmlTemplate,
		htmlFilePath:   htmlFilePath,
		routes:         routes,
		routesFilePath: routesFilePath,
		canonicalBase:  canonicalBase,
		aliases:        aliases,
		sourceMap:      sm,
		sourceMapMode:  smMode,
		compress:       opts.Compress,
		noConsolidate:  opts.NoConsolidate,
		dev:            opts.Dev,
	}, nil
}

var htmlEntrySrcRE = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc=["'](/?src/[^"']+)["'][^>]*>`)

func detectEntry(absRoot, explicit, htmlTemplate string) (string, error) {
	if explicit != "" {
		p := explicit
		if !filepath.IsAbs(p) {
			p = filepath.Join(absRoot, p)
		}
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			return "", fmt.Errorf("entry file not found: %s", p)
		}
		return p, nil
	}
	if htmlTemplate != "" {
		if m := htmlEntrySrcRE.FindStringSubmatch(htmlTemplate); len(m) == 2 {
			rel := strings.TrimPrefix(m[1], "/")
			p := filepath.Join(absRoot, filepath.FromSlash(rel))
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p, nil
			}
		}
	}
	candidates := []string{
		"src/main.tsx",
		"src/index.tsx",
		"src/main.ts",
		"src/index.ts",
	}
	for _, rel := range candidates {
		p := filepath.Join(absRoot, filepath.FromSlash(rel))
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
	}
	return "", fmt.Errorf("no entry file found in %s (checked %s)", absRoot, strings.Join(candidates, ", "))
}

func detectTitle(absRoot, explicit string) string {
	if explicit != "" {
		return explicit
	}
	raw, err := os.ReadFile(filepath.Join(absRoot, "package.json"))
	if err == nil {
		var pkg struct {
			DisplayName string `json:"displayName"`
			Name        string `json:"name"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			if pkg.DisplayName != "" {
				return pkg.DisplayName
			}
			if pkg.Name != "" {
				return pkg.Name
			}
		}
	}
	return "Hanzo"
}

type emittedWorkerAsset struct {
	pubURL string
	bytes  int64
}

type workerAssetTracker struct {
	mu       sync.Mutex
	items    map[string]int64
	inputSet map[string]bool
}

func newWorkerAssetTracker() *workerAssetTracker {
	return &workerAssetTracker{
		items:    make(map[string]int64),
		inputSet: make(map[string]bool),
	}
}

func (t *workerAssetTracker) record(pubURL string, size int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.items[pubURL] = size
	t.mu.Unlock()
}

func (t *workerAssetTracker) recordInputs(paths []string) {
	if t == nil || len(paths) == 0 {
		return
	}
	t.mu.Lock()
	for _, p := range paths {
		t.inputSet[p] = true
	}
	t.mu.Unlock()
}

func (t *workerAssetTracker) inputs() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.inputSet))
	for p := range t.inputSet {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (t *workerAssetTracker) list() []emittedWorkerAsset {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	keys := make([]string, 0, len(t.items))
	for k := range t.items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]emittedWorkerAsset, 0, len(keys))
	for _, k := range keys {
		out = append(out, emittedWorkerAsset{pubURL: k, bytes: t.items[k]})
	}
	return out
}

// workerPlugin supports Vite-compatible `?worker` and `?worker&url` imports by
// bundling the target module as a standalone ES module under assets/workers/
// and returning either a pre-wired Worker subclass or the hashed worker URL.
func workerPlugin(cfg resolvedBuildConfig, tracker *workerAssetTracker) api.Plugin {
	return api.Plugin{
		Name: "hanzo-spa-worker",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `\?worker(?:&url)?$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				urlOnly := strings.HasSuffix(args.Path, "?worker&url")
				cleanPath := strings.TrimSuffix(strings.TrimSuffix(args.Path, "?worker&url"), "?worker")

				baseDir := args.ResolveDir
				if baseDir == "" {
					baseDir = cfg.absRoot
				}
				var candidate string
				if strings.HasPrefix(cleanPath, "~/") {
					candidate = filepath.Join(cfg.absRoot, "src", filepath.FromSlash(strings.TrimPrefix(cleanPath, "~/")))
				} else if filepath.IsAbs(cleanPath) {
					candidate = cleanPath
				} else {
					candidate = filepath.Join(baseDir, filepath.FromSlash(cleanPath))
				}
				resolved, ok := resolveFilePath(candidate)
				if !ok {
					return api.OnResolveResult{}, fmt.Errorf("cannot resolve worker %q from %s", args.Path, baseDir)
				}
				return api.OnResolveResult{
					Path:       resolved,
					Namespace:  "spa-worker",
					PluginData: urlOnly,
				}, nil
			})

			build.OnLoad(api.OnLoadOptions{Filter: `.*`, Namespace: "spa-worker"}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				urlOnly, _ := args.PluginData.(bool)
				workerSM := api.SourceMapNone
				if cfg.sourceMap == api.SourceMapInline {
					workerSM = api.SourceMapInline
				}
				wRes := api.Build(api.BuildOptions{
					EntryPoints:       []string{args.Path},
					Bundle:            true,
					Format:            api.FormatESModule,
					Platform:          api.PlatformBrowser,
					Target:            api.ES2022,
					JSX:               api.JSXAutomatic,
					MinifyWhitespace:  !cfg.dev,
					MinifyIdentifiers: !cfg.dev,
					MinifySyntax:      !cfg.dev,
					Sourcemap:         workerSM,
					Metafile:          true,
					Write:             false,
					AbsWorkingDir:     cfg.absRoot,
					ResolveExtensions: []string{".web.tsx", ".web.ts", ".web.jsx", ".web.js", ".tsx", ".ts", ".jsx", ".js", ".mdx", ".json"},
					Conditions:        []string{"browser", "module", "import", "default"},
					MainFields:        []string{"browser", "module", "main"},
					Plugins:           []api.Plugin{hanzoGuiPlugin(cfg.absRoot, cfg.aliases), mdxPlugin()},
				})
				if len(wRes.Errors) > 0 {
					return api.OnLoadResult{}, formatEsbuildErrors(wRes.Errors)
				}
				if len(wRes.OutputFiles) == 0 {
					return api.OnLoadResult{}, fmt.Errorf("worker build produced no output for %s", args.Path)
				}
				workerBytes := wRes.OutputFiles[0].Contents
				baseName := strings.TrimSuffix(filepath.Base(args.Path), filepath.Ext(args.Path))
				baseName = strings.TrimSuffix(baseName, ".worker")
				if baseName == "" {
					baseName = "worker"
				}
				fileName := baseName + ".js"
				if !cfg.dev {
					sum := sha256.Sum256(workerBytes)
					fileName = fmt.Sprintf("%s-%s.js", baseName, strings.ToUpper(hex.EncodeToString(sum[:4])))
				}

				workersDir := filepath.Join(cfg.outDir, "assets", "workers")
				if err := os.MkdirAll(workersDir, 0o755); err != nil {
					return api.OnLoadResult{}, err
				}
				diskPath := filepath.Join(workersDir, fileName)
				if err := os.WriteFile(diskPath, workerBytes, 0o644); err != nil {
					return api.OnLoadResult{}, err
				}

				pubURL := normalizeBasePath(cfg.basePath) + "assets/workers/" + fileName
				tracker.record(pubURL, int64(len(workerBytes)))
				if wInputs, err := extractMetafileInputPaths(wRes.Metafile, cfg.absRoot); err == nil {
					tracker.recordInputs(wInputs)
				}

				urlJSON, _ := json.Marshal(pubURL)
				var wrapper string
				if urlOnly {
					wrapper = fmt.Sprintf("export default %s;\n", string(urlJSON))
				} else {
					wrapper = fmt.Sprintf(`export default class SpaWorker extends Worker {
  constructor(options) {
    super(%s, { type: "module", ...options });
  }
}
`, string(urlJSON))
				}
				return api.OnLoadResult{
					Contents:   &wrapper,
					Loader:     api.LoaderJS,
					WatchFiles: []string{args.Path},
				}, nil
			})
		},
	}
}

func (cfg resolvedBuildConfig) banners() map[string]string {
	if cfg.releaseBanner == "" {
		return nil
	}
	return map[string]string{"js": cfg.releaseBanner, "css": cfg.releaseBanner}
}

func createEsbuildOptions(cfg resolvedBuildConfig) api.BuildOptions {
	return createEsbuildOptionsWithTracker(cfg, nil)
}

func createEsbuildOptionsWithTracker(cfg resolvedBuildConfig, tracker *workerAssetTracker) api.BuildOptions {
	entryNames := "[name]-[hash]"
	nodeEnv := `"production"`
	isDev := "false"
	isProd := "true"
	if cfg.dev {
		entryNames = "[name]"
		nodeEnv = `"development"`
		isDev = "true"
		isProd = "false"
	}

	basePath := normalizeBasePath(cfg.basePath)
	basePathJSONBytes, _ := json.Marshal(basePath)
	basePathJSON := string(basePathJSONBytes)
	importMetaEnvJSON := fmt.Sprintf(`{"MODE":%s,"PROD":%s,"DEV":%s,"BASE_URL":%s}`, nodeEnv, isProd, isDev, basePathJSON)

	return api.BuildOptions{
		Banner: cfg.banners(),
		EntryPointsAdvanced: []api.EntryPoint{
			{InputPath: cfg.entryPath, OutputPath: "main"},
		},
		Bundle:            true,
		Format:            api.FormatESModule,
		Splitting:         true,
		Platform:          api.PlatformBrowser,
		Target:            api.ES2022,
		JSX:               api.JSXAutomatic,
		Outdir:            filepath.Join(cfg.outDir, "assets"),
		PublicPath:        basePath + "assets/",
		EntryNames:        entryNames,
		ChunkNames:        "chunks/[name]-[hash]",
		AssetNames:        "media/[name]-[hash]",
		MinifyWhitespace:  !cfg.dev,
		MinifyIdentifiers: !cfg.dev,
		MinifySyntax:      !cfg.dev,
		Sourcemap:         cfg.sourceMap,
		Metafile:          true,
		Write:             true,
		AbsWorkingDir:     cfg.absRoot,
		ResolveExtensions: []string{".web.tsx", ".web.ts", ".web.jsx", ".web.js", ".tsx", ".ts", ".jsx", ".js", ".mdx", ".json"},
		Conditions:        []string{"browser", "module", "import", "default"},
		MainFields:        []string{"browser", "module", "main"},
		Define: map[string]string{
			"process.env.NODE_ENV":       nodeEnv,
			"process.env.GUI_TARGET":     `"web"`,
			"process.env.TAMAGUI_TARGET": `"web"`,
			"__DEV__":                    isDev,
			"import.meta.env":            importMetaEnvJSON,
			"import.meta.env.MODE":       nodeEnv,
			"import.meta.env.PROD":       isProd,
			"import.meta.env.DEV":        isDev,
			"import.meta.env.BASE_URL":   basePathJSON,
		},
		Loader: map[string]api.Loader{
			".woff":  api.LoaderFile,
			".woff2": api.LoaderFile,
			".ttf":   api.LoaderFile,
			".otf":   api.LoaderFile,
			".png":   api.LoaderFile,
			".jpg":   api.LoaderFile,
			".jpeg":  api.LoaderFile,
			".webp":  api.LoaderFile,
			".avif":  api.LoaderFile,
			".gif":   api.LoaderFile,
			".svg":   api.LoaderFile,
			".ico":   api.LoaderFile,
			".wasm":  api.LoaderFile,
		},
		Plugins: []api.Plugin{
			workerPlugin(cfg, tracker),
			hanzoGuiPlugin(cfg.absRoot, cfg.aliases),
			mdxPlugin(),
		},
	}
}

// hanzoGuiPlugin creates an esbuild plugin that guarantees single-instance
// resolution of React, @hanzo/gui, @hanzo/ui, @hanzogui/{core,web,portal,toast},
// react-native -> @hanzogui/react-native-web-lite (falling back to
// react-native-web), react-native-svg -> @hanzogui/react-native-svg (when
// installed), @react-native/assets-registry/registry ->
// react-native-web/dist/modules/AssetRegistry, @hanzo/font/css, explicit
// -alias overrides, and the ~/ -> <root>/src/ alias. Only packages actually
// installed in node_modules (walking up from root for monorepos/pnpm/bun)
// register resolvers, so plain React/TS SPAs build without modification.
func hanzoGuiPlugin(absRoot string, aliases map[string]string) api.Plugin {
	baseSearch := []string{absRoot}

	guiDir, guiPkg, hasGUI := resolveNodePackage(baseSearch, "@hanzo/gui")
	guiSearch := baseSearch
	if hasGUI {
		// Project root's node_modules wins over @hanzo/gui's transitive store copy.
		guiSearch = []string{absRoot, guiDir}
	}

	reactDir, reactPkg, hasReact := resolveNodePackage(baseSearch, "react")
	reactDomDir, reactDomPkg, hasReactDom := resolveNodePackage(baseSearch, "react-dom")
	uiDir, uiPkg, hasUI := resolveNodePackage(baseSearch, "@hanzo/ui")
	coreDir, corePkg, hasCore := resolveNodePackage(guiSearch, "@hanzogui/core")
	webDir, webPkg, hasWeb := resolveNodePackage(guiSearch, "@hanzogui/web")
	portalDir, portalPkg, hasPortal := resolveNodePackage(guiSearch, "@hanzogui/portal")
	toastDir, toastPkg, hasToast := resolveNodePackage(guiSearch, "@hanzogui/toast")
	rnwlDir, rnwlPkg, hasRNWL := resolveNodePackage(guiSearch, "@hanzogui/react-native-web-lite")
	rnwDir, rnwPkg, hasRNW := resolveNodePackage(guiSearch, "react-native-web")
	rnSvgDir, rnSvgPkg, hasRNSvg := resolveNodePackage(guiSearch, "@hanzogui/react-native-svg")
	fontDir, fontPkg, hasFont := resolveNodePackage(guiSearch, "@hanzo/font")
	appDir, appPkg, hasApp := resolveNodePackage(baseSearch, "@hanzo/app")
	_, _, hasNextTheme := resolveNodePackage(baseSearch, "@hanzogui/next-theme")

	reactEntry := ""
	reactJsxEntry := ""
	reactJsxDevEntry := ""
	if hasReact {
		reactEntry = resolvePackageESM(reactDir, reactPkg)
		reactJsxEntry = resolvePackageSubpath(reactDir, reactPkg, "jsx-runtime", "jsx-runtime.js")
		reactJsxDevEntry = resolvePackageSubpath(reactDir, reactPkg, "jsx-dev-runtime", "jsx-dev-runtime.js")
	}
	reactDomEntry := ""
	reactDomClientEntry := ""
	if hasReactDom {
		reactDomEntry = resolvePackageESM(reactDomDir, reactDomPkg)
		reactDomClientEntry = resolvePackageSubpath(reactDomDir, reactDomPkg, "client", "client.js")
	}
	guiEntry := ""
	if hasGUI {
		guiEntry = resolvePackageESM(guiDir, guiPkg)
	}
	uiEntry := ""
	if hasUI {
		uiEntry = resolvePackageESM(uiDir, uiPkg)
	}
	coreEntry := ""
	if hasCore {
		coreEntry = resolvePackageESM(coreDir, corePkg)
	}
	webEntry := ""
	if hasWeb {
		webEntry = resolvePackageESM(webDir, webPkg)
	}
	portalEntry := ""
	if hasPortal {
		portalEntry = resolvePackageESM(portalDir, portalPkg)
	}
	toastEntry := ""
	if hasToast {
		toastEntry = resolvePackageESM(toastDir, toastPkg)
	}
	rnwlEntry := ""
	if hasRNWL {
		rnwlEntry = resolvePackageESM(rnwlDir, rnwlPkg)
	}
	rnwEntry := ""
	if hasRNW {
		rnwEntry = resolvePackageESM(rnwDir, rnwPkg)
	}
	assetRegistryEntry := ""
	if hasRNW {
		assetRegistryEntry, _ = resolveFilePath(filepath.Join(rnwDir, "dist", "modules", "AssetRegistry"))
	}
	if assetRegistryEntry == "" && hasRNWL {
		assetRegistryEntry, _ = resolveFilePath(filepath.Join(rnwlDir, "dist", "esm", "AssetRegistry"))
	}
	rnSvgEntry := ""
	if hasRNSvg {
		rnSvgEntry = resolvePackageESM(rnSvgDir, rnSvgPkg)
	}
	fontCSSEntry := ""
	if hasFont {
		fontCSSEntry = resolvePackageSubpath(fontDir, fontPkg, "css", "dist/zen.css")
	}
	appDistDir := ""
	if hasApp {
		if entry := resolvePackageESM(appDir, appPkg); entry != "" {
			appDistDir = filepath.Dir(entry)
		} else {
			appDistDir = filepath.Join(appDir, "dist")
		}
	}

	themeShim, _ := resolveFilePath(filepath.Join(absRoot, "src", "theme-shim"))
	reportOverride, _ := resolveFilePath(filepath.Join(absRoot, "src", "report-override"))

	srcDir := filepath.Join(absRoot, "src")

	return api.Plugin{
		Name: "hanzo-gui-native-resolve",
		Setup: func(build api.PluginBuild) {
			// User-specified -alias overrides take highest precedence.
			if len(aliases) > 0 {
				aliasKeys := make([]string, 0, len(aliases))
				for k := range aliases {
					aliasKeys = append(aliasKeys, k)
				}
				sort.Strings(aliasKeys)
				for _, from := range aliasKeys {
					target := aliases[from]
					filter := "^" + regexp.QuoteMeta(from) + "$"
					if strings.HasPrefix(target, ".") || filepath.IsAbs(target) {
						absTarget := target
						if !filepath.IsAbs(absTarget) {
							absTarget = filepath.Join(absRoot, filepath.FromSlash(target))
						}
						if resolved, ok := resolveFilePath(absTarget); ok {
							absTarget = resolved
						}
						resolvedPath := absTarget
						build.OnResolve(api.OnResolveOptions{Filter: filter}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
							return api.OnResolveResult{Path: resolvedPath}, nil
						})
					} else {
						aliasFrom, aliasTo := from, target
						build.OnResolve(api.OnResolveOptions{Filter: filter}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
							if args.Path == aliasTo || args.PluginData == aliasFrom {
								return api.OnResolveResult{}, nil
							}
							resolveDir := args.ResolveDir
							if resolveDir == "" {
								resolveDir = absRoot
							}
							res := build.Resolve(aliasTo, api.ResolveOptions{
								ResolveDir: resolveDir,
								Kind:       args.Kind,
								PluginData: aliasFrom,
							})
							if len(res.Errors) > 0 {
								// Retry from project root in case target is installed at root.
								resRoot := build.Resolve(aliasTo, api.ResolveOptions{
									ResolveDir: absRoot,
									Kind:       args.Kind,
									PluginData: aliasFrom,
								})
								if len(resRoot.Errors) == 0 {
									res = resRoot
								}
							}
							return api.OnResolveResult{
								Path:      res.Path,
								External:  res.External,
								Namespace: res.Namespace,
								Suffix:    res.Suffix,
								SideEffects: func() api.SideEffects {
									if res.SideEffects {
										return api.SideEffectsTrue
									}
									return api.SideEffectsFalse
								}(),
								Errors:   res.Errors,
								Warnings: res.Warnings,
							}, nil
						})
					}
				}
			}

			// Single-instance deduping for React & @hanzo/gui runtime contexts.
			if reactEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: reactEntry}, nil
				})
			}
			if reactJsxEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react/jsx-runtime$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: reactJsxEntry}, nil
				})
			}
			if reactJsxDevEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react/jsx-dev-runtime$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: reactJsxDevEntry}, nil
				})
			}
			if reactDomEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react-dom$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: reactDomEntry}, nil
				})
			}
			if reactDomClientEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react-dom/client$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: reactDomClientEntry}, nil
				})
			}
			if coreEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzogui/core$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: coreEntry}, nil
				})
			}
			if webEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzogui/web$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: webEntry}, nil
				})
			}
			if portalEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzogui/portal$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: portalEntry}, nil
				})
			}
			if toastEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzogui/toast$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: toastEntry}, nil
				})
			}
			if guiEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzo/gui$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: guiEntry}, nil
				})
			}
			if uiEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzo/ui$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: uiEntry}, nil
				})
			}

			// react-native -> @hanzogui/react-native-web-lite if installed,
			// falling back to react-native-web when react-native-web-lite is absent.
			if rnwlEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwlEntry}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native-web$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwlEntry}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native/package\.json$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwlPkg}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native(?:-web)?/dist/(?:exports|modules)/(.+)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					var rel string
					var subKind string
					if _, after, ok := strings.Cut(args.Path, "/dist/exports/"); ok {
						rel = after
						subKind = "exports"
					} else if _, after, ok := strings.Cut(args.Path, "/dist/modules/"); ok {
						rel = after
						subKind = "modules"
					}
					if rel == "" {
						return api.OnResolveResult{}, nil
					}
					parts := strings.Split(strings.TrimSuffix(rel, "/"), "/")
					leaf := parts[len(parts)-1]
					candidates := []string{
						filepath.Join(rnwlDir, "dist", "esm", leaf),
						filepath.Join(rnwlDir, "dist", "esm", filepath.FromSlash(rel)),
					}
					if (leaf == "index" || leaf == "index.js") && len(parts) >= 2 {
						candidates = append(candidates, filepath.Join(rnwlDir, "dist", "esm", parts[len(parts)-2]))
					}
					if hasRNW && subKind != "" {
						candidates = append(candidates, filepath.Join(rnwDir, "dist", subKind, filepath.FromSlash(rel)))
					}
					for _, c := range candidates {
						if resolved, ok := resolveFilePath(c); ok {
							return api.OnResolveResult{Path: resolved}, nil
						}
					}
					return api.OnResolveResult{Path: candidates[0]}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native/(Libraries/Utilities/codegenNativeComponent|Libraries/Utilities/codegenNativeCommand)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					rel := strings.TrimPrefix(args.Path, "react-native/")
					candidate := filepath.Join(rnwlDir, filepath.FromSlash(rel))
					if resolved, ok := resolveFilePath(candidate); ok {
						return api.OnResolveResult{Path: resolved}, nil
					}
					return api.OnResolveResult{Path: candidate}, nil
				})
			} else if rnwEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwEntry}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native-web$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwEntry}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native/package\.json$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnwPkg}, nil
				})
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native/dist/(.+)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					rel := strings.TrimPrefix(args.Path, "react-native/dist/")
					candidate := filepath.Join(rnwDir, "dist", filepath.FromSlash(rel))
					if resolved, ok := resolveFilePath(candidate); ok {
						return api.OnResolveResult{Path: resolved}, nil
					}
					return api.OnResolveResult{Path: candidate}, nil
				})
			}

			if assetRegistryEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@react-native/assets-registry/registry$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: assetRegistryEntry}, nil
				})
			}
			if rnSvgEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^react-native-svg$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: rnSvgEntry}, nil
				})
			}
			if fontCSSEntry != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzo/font/css$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: fontCSSEntry}, nil
				})
			}
			if !hasNextTheme && themeShim != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzogui/next-theme$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					return api.OnResolveResult{Path: themeShim}, nil
				})
			}
			if reportOverride != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^\./Report\.js$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					if strings.Contains(args.ResolveDir, "@hanzo/app") || strings.Contains(args.ResolveDir, "@hanzo+app") {
						return api.OnResolveResult{Path: reportOverride}, nil
					}
					return api.OnResolveResult{}, nil
				})
			}
			if appDistDir != "" {
				build.OnResolve(api.OnResolveOptions{Filter: `^@hanzo/app/dist/(.+)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
					rel := strings.TrimPrefix(args.Path, "@hanzo/app/dist/")
					candidate := filepath.Join(appDistDir, filepath.FromSlash(rel))
					if resolved, ok := resolveFilePath(candidate); ok {
						return api.OnResolveResult{Path: resolved}, nil
					}
					return api.OnResolveResult{Path: candidate}, nil
				})
			}
			build.OnResolve(api.OnResolveOptions{Filter: `^~/(.+)$`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				rel := strings.TrimPrefix(args.Path, "~/")
				candidate := filepath.Join(srcDir, filepath.FromSlash(rel))
				if resolved, ok := resolveFilePath(candidate); ok {
					return api.OnResolveResult{Path: resolved}, nil
				}
				return api.OnResolveResult{}, fmt.Errorf("cannot resolve %q under %s", args.Path, srcDir)
			})
		},
	}
}

// resolveNodePackage walks up from each startDir (and its symlink-resolved real
// path for pnpm/bun stores) looking for node_modules/<pkgName>/package.json.
func resolveNodePackage(startDirs []string, pkgName string) (pkgDir, pkgJSONPath string, ok bool) {
	seen := map[string]bool{}
	pkgRel := filepath.Join("node_modules", filepath.FromSlash(pkgName), "package.json")

	walkUp := func(start string) (string, string, bool) {
		if start == "" {
			return "", "", false
		}
		dir := filepath.Clean(start)
		for {
			if seen[dir] {
				return "", "", false
			}
			seen[dir] = true

			candidate := filepath.Join(dir, pkgRel)
			if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
				realPath, err := filepath.EvalSymlinks(candidate)
				if err != nil {
					realPath = candidate
				}
				absPath, err := filepath.Abs(realPath)
				if err == nil {
					realPath = absPath
				}
				return filepath.Dir(realPath), realPath, true
			}

			parent := filepath.Dir(dir)
			if parent == dir {
				return "", "", false
			}
			dir = parent
		}
	}

	for _, s := range startDirs {
		if s == "" {
			continue
		}
		if d, p, found := walkUp(s); found {
			return d, p, true
		}
		if realStart, err := filepath.EvalSymlinks(s); err == nil && realStart != s {
			if d, p, found := walkUp(realStart); found {
				return d, p, true
			}
		}
	}
	return "", "", false
}

// resolvePackageESM returns the canonical ESM entry file for a resolved npm package.
func resolvePackageESM(pkgDir, pkgJSONPath string) string {
	// Fast path matching @hanzo/gui and @hanzogui/* build layout.
	esmDefault := filepath.Join(pkgDir, "dist", "esm", "index.js")
	if fi, err := os.Stat(esmDefault); err == nil && !fi.IsDir() {
		return esmDefault
	}

	raw, err := os.ReadFile(pkgJSONPath)
	if err == nil {
		var pkg map[string]any
		if json.Unmarshal(raw, &pkg) == nil {
			if exportsVal, ok := pkg["exports"]; ok {
				if target := resolveExportTarget(exportsVal, "."); target != "" {
					if resolved, ok := resolveFilePath(filepath.Join(pkgDir, filepath.FromSlash(target))); ok {
						return resolved
					}
				}
			}
			for _, field := range []string{"module", "browser", "main"} {
				if s, ok := pkg[field].(string); ok && s != "" {
					if resolved, ok := resolveFilePath(filepath.Join(pkgDir, filepath.FromSlash(s))); ok {
						return resolved
					}
				}
			}
		}
	}

	if resolved, ok := resolveFilePath(filepath.Join(pkgDir, "index")); ok {
		return resolved
	}
	return ""
}

// resolvePackageSubpath resolves a package.json subpath export (e.g. "css" -> "./css")
// with ordered relative file fallbacks.
func resolvePackageSubpath(pkgDir, pkgJSONPath, subpath string, fallbacks ...string) string {
	raw, err := os.ReadFile(pkgJSONPath)
	if err == nil {
		var pkg map[string]any
		if json.Unmarshal(raw, &pkg) == nil {
			if exportsVal, ok := pkg["exports"]; ok {
				if target := resolveExportTarget(exportsVal, "./"+strings.TrimPrefix(subpath, "./")); target != "" {
					if resolved, ok := resolveFilePath(filepath.Join(pkgDir, filepath.FromSlash(target))); ok {
						return resolved
					}
				}
			}
		}
	}
	for _, fb := range fallbacks {
		if resolved, ok := resolveFilePath(filepath.Join(pkgDir, filepath.FromSlash(fb))); ok {
			return resolved
		}
	}
	return ""
}

func resolveExportTarget(exportsVal any, key string) string {
	switch v := exportsVal.(type) {
	case string:
		if key == "." {
			return v
		}
	case map[string]any:
		if sub, ok := v[key]; ok {
			return resolveConditionTarget(sub)
		}
		if key == "." {
			return resolveConditionTarget(v)
		}
	}
	return ""
}

func resolveConditionTarget(val any) string {
	switch v := val.(type) {
	case string:
		return v
	case map[string]any:
		for _, cond := range []string{"browser", "import", "module", "style", "default"} {
			if sub, ok := v[cond]; ok {
				if target := resolveConditionTarget(sub); target != "" {
					return target
				}
			}
		}
	}
	return ""
}

var resolveExtensions = []string{".web.tsx", ".web.ts", ".web.jsx", ".web.js", ".tsx", ".ts", ".jsx", ".js", ".mjs", ".cjs", ".mdx", ".css", ".json"}

func resolveFilePath(candidate string) (string, bool) {
	if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
		return candidate, true
	}
	for _, ext := range resolveExtensions {
		p := candidate + ext
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, true
		}
	}
	if fi, err := os.Stat(candidate); err == nil && fi.IsDir() {
		for _, ext := range resolveExtensions {
			p := filepath.Join(candidate, "index"+ext)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p, true
			}
		}
	}
	return "", false
}

func parseBuildMetafile(metaJSON, absRoot, outDir, entryPath, basePath string) (jsEntry string, cssEntries []string, assets []string, totalBytes int64, err error) {
	basePath = normalizeBasePath(basePath)
	var meta esbuildMetafile
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		return "", nil, nil, 0, fmt.Errorf("parse esbuild metafile: %w", err)
	}

	absOutDir, _ := filepath.Abs(outDir)
	normEntry := filepath.ToSlash(entryPath)
	relEntry := normEntry
	if r, err := filepath.Rel(absRoot, entryPath); err == nil {
		relEntry = filepath.ToSlash(r)
	}

	toPublicURL := func(metaOutPath string) string {
		absOut := metaOutPath
		if !filepath.IsAbs(absOut) {
			absOut = filepath.Join(absRoot, filepath.FromSlash(metaOutPath))
		}
		if rel, err := filepath.Rel(absOutDir, absOut); err == nil && !strings.HasPrefix(rel, "..") {
			return basePath + strings.TrimPrefix(filepath.ToSlash(rel), "/")
		}
		s := filepath.ToSlash(metaOutPath)
		if idx := strings.Index(s, "assets/"); idx >= 0 {
			return basePath + s[idx:]
		}
		return basePath + strings.TrimPrefix(s, "/")
	}

	cssSeen := map[string]bool{}
	addCSS := func(u string) {
		if u == "" || cssSeen[u] {
			return
		}
		cssSeen[u] = true
		cssEntries = append(cssEntries, u)
	}

	outKeys := make([]string, 0, len(meta.Outputs))
	for k := range meta.Outputs {
		outKeys = append(outKeys, k)
	}
	sort.Strings(outKeys)

	for _, outPath := range outKeys {
		info := meta.Outputs[outPath]
		totalBytes += info.Bytes
		pubURL := toPublicURL(outPath)
		assets = append(assets, pubURL)

		ep := filepath.ToSlash(info.EntryPoint)
		if ep != "" && strings.HasSuffix(outPath, ".js") {
			if ep == relEntry || ep == normEntry || strings.HasSuffix(normEntry, "/"+ep) {
				jsEntry = pubURL
				if info.CSSBundle != "" {
					addCSS(toPublicURL(info.CSSBundle))
				}
			}
		}
	}

	// Fallback if entryPoint matched by relative path differently: pick the single non-chunk JS entry.
	if jsEntry == "" {
		for _, outPath := range outKeys {
			info := meta.Outputs[outPath]
			if info.EntryPoint != "" && strings.HasSuffix(outPath, ".js") {
				jsEntry = toPublicURL(outPath)
				if info.CSSBundle != "" {
					addCSS(toPublicURL(info.CSSBundle))
				}
				break
			}
		}
	}

	if jsEntry == "" {
		return "", nil, nil, 0, fmt.Errorf("could not locate JS entry output for %s in esbuild metafile", relEntry)
	}

	for _, outPath := range outKeys {
		if !strings.HasSuffix(outPath, ".css") {
			continue
		}
		pubURL := toPublicURL(outPath)
		if !strings.HasPrefix(pubURL, basePath+"assets/chunks/") {
			addCSS(pubURL)
		}
	}

	if cssEntries == nil {
		cssEntries = []string{}
	}
	if assets == nil {
		assets = []string{}
	}
	return jsEntry, cssEntries, assets, totalBytes, nil
}

type htmlRenderParams struct {
	Title         string
	OverrideTitle bool
	Description   string
	Canonical     string
	BasePath      string
	JSEntry       string
	CSSEntries    []string
	DevHMR        bool
}

var (
	devSrcScriptRE      = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc=["']/?src/[^"']+["'][^>]*>\s*</script>\s*`)
	htmlAssetAttrRE     = regexp.MustCompile(`(?i)\b(src|href)=(["'])/(assets/|config\.json)`)
	htmlTitleTagRE      = regexp.MustCompile(`(?is)<title\b[^>]*>.*?</title>`)
	htmlMetaDescTagRE   = regexp.MustCompile(`(?i)<meta\b[^>]*\bname=["']description["'][^>]*>`)
	htmlCanonicalLinkRE = regexp.MustCompile(`(?i)<link\b[^>]*\brel=["']canonical["'][^>]*>`)
)

func renderHTMLDocument(customTemplate string, p htmlRenderParams) (string, error) {
	basePath := normalizeBasePath(p.BasePath)
	nodeEnv := "production"
	if p.DevHMR {
		nodeEnv = "development"
	}
	nodeEnvJSON, _ := json.Marshal(nodeEnv)
	jsEntryJSON, _ := json.Marshal(p.JSEntry)
	configURLJSON, _ := json.Marshal(basePath + "config.json")

	var headLinksBuf strings.Builder
	if p.JSEntry != "" {
		fmt.Fprintf(&headLinksBuf, "    <link rel=\"modulepreload\" href=\"%s\" crossorigin />\n", html.EscapeString(p.JSEntry))
	}
	for _, href := range p.CSSEntries {
		fmt.Fprintf(&headLinksBuf, "    <link rel=\"stylesheet\" crossorigin href=\"%s\" />\n", html.EscapeString(href))
	}

	bootScript := fmt.Sprintf(`    <script>
      window.process = window.process || { env: { NODE_ENV: %s, GUI_TARGET: 'web', TAMAGUI_TARGET: 'web' } };
      window.global = window.global || window;
      (async () => {
        try {
          const r = await fetch(%s, { cache: 'no-store' });
          if (r.ok) window.__HANZO_SPA_CONFIG__ = await r.json();
        } catch {}
        await import(%s);
      })();
    </script>`, string(nodeEnvJSON), string(configURLJSON), string(jsEntryJSON))

	if p.DevHMR {
		bootScript += "\n    <script>new EventSource('/__gui_hmr').onmessage = () => location.reload();</script>"
	}

	if customTemplate != "" {
		doc := customTemplate
		escapedTitle := html.EscapeString(p.Title)
		doc = strings.ReplaceAll(doc, "{{TITLE}}", escapedTitle)
		doc = strings.ReplaceAll(doc, "{{DESCRIPTION}}", html.EscapeString(p.Description))
		doc = strings.ReplaceAll(doc, "{{CANONICAL}}", html.EscapeString(p.Canonical))
		doc = devSrcScriptRE.ReplaceAllString(doc, "")
		if basePath != "/" {
			doc = htmlAssetAttrRE.ReplaceAllString(doc, "${1}=${2}"+basePath+"${3}")
		}
		var seoHead strings.Builder
		if p.OverrideTitle {
			titleTag := "<title>" + escapedTitle + "</title>"
			if htmlTitleTagRE.MatchString(doc) {
				doc = htmlTitleTagRE.ReplaceAllString(doc, titleTag)
			} else {
				fmt.Fprintf(&seoHead, "    %s\n", titleTag)
			}
		}
		if p.Description != "" {
			descTag := fmt.Sprintf(`<meta name="description" content="%s" />`, html.EscapeString(p.Description))
			if htmlMetaDescTagRE.MatchString(doc) {
				doc = htmlMetaDescTagRE.ReplaceAllString(doc, descTag)
			} else {
				fmt.Fprintf(&seoHead, "    %s\n", descTag)
			}
		}
		if p.Canonical != "" {
			canonTag := fmt.Sprintf(`<link rel="canonical" href="%s" />`, html.EscapeString(p.Canonical))
			if htmlCanonicalLinkRE.MatchString(doc) {
				doc = htmlCanonicalLinkRE.ReplaceAllString(doc, canonTag)
			} else {
				fmt.Fprintf(&seoHead, "    %s\n", canonTag)
			}
		}
		injectedHead := seoHead.String() + headLinksBuf.String()
		if injectedHead != "" {
			if idx := indexCaseInsensitive(doc, "</head>"); idx >= 0 {
				doc = doc[:idx] + injectedHead + doc[idx:]
			} else {
				doc = injectedHead + doc
			}
		}
		if idx := indexCaseInsensitive(doc, "</body>"); idx >= 0 {
			doc = doc[:idx] + bootScript + "\n  " + doc[idx:]
		} else {
			doc += "\n" + bootScript + "\n"
		}
		return doc, nil
	}

	var seoMetaBuf strings.Builder
	if p.Description != "" {
		fmt.Fprintf(&seoMetaBuf, "    <meta name=\"description\" content=\"%s\" />\n", html.EscapeString(p.Description))
	}
	if p.Canonical != "" {
		fmt.Fprintf(&seoMetaBuf, "    <link rel=\"canonical\" href=\"%s\" />\n", html.EscapeString(p.Canonical))
	}

	return fmt.Sprintf(`<!doctype html>
<html lang="en">
  <head>
    <meta charset="UTF-8" />
    <meta name="viewport" content="width=device-width, initial-scale=1.0, viewport-fit=cover, interactive-widget=resizes-content" />
    <meta name="color-scheme" content="dark light" />
    <title>%s</title>
%s    <style>html,body,#root{height:100%%;margin:0}html,body{background:#000000;overscroll-behavior:none}::selection{background:#8b5cf647}[role=menu]{pointer-events:auto}</style>
%s  </head>
  <body>
    <div id="root"></div>
%s
  </body>
</html>
`, html.EscapeString(p.Title), seoMetaBuf.String(), headLinksBuf.String(), bootScript), nil
}

func indexCaseInsensitive(s, sub string) int {
	return strings.Index(strings.ToLower(s), strings.ToLower(sub))
}

func writeSPAShells(outDir, htmlDoc string) error {
	b := []byte(htmlDoc)
	if err := os.WriteFile(filepath.Join(outDir, "index.html"), b, 0o644); err != nil {
		return fmt.Errorf("write index.html: %w", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "404.html"), b, 0o644); err != nil {
		return fmt.Errorf("write 404.html: %w", err)
	}
	return nil
}

// buildConfigBytes returns the deterministic JSON bytes for config.json derived
// from non-sensitive SPA_* env vars. Always includes at least {"v":1}.
func buildConfigBytes(warn bool) []byte {
	vars := map[string]any{"v": 1}
	for _, e := range os.Environ() {
		k, v, ok := strings.Cut(e, "=")
		if !ok || !strings.HasPrefix(k, "SPA_") || v == "" {
			continue
		}
		if isSensitiveKey(k) {
			if warn {
				log.Printf("spa: refusing to template %s into browser config.json (looks secret)", k)
			}
			continue
		}
		vars[toCamel(strings.TrimPrefix(k, "SPA_"))] = parseValue(v)
	}
	return marshalSorted(vars)
}

// writeBuildConfig writes <outDir>/config.json from SPA_* env vars (excluding
// sensitive keys). Always writes at least {"v":1} so /config.json exists on
// static hosts and can be overridden at startup by `spa serve`.
func writeBuildConfig(outDir string) error {
	return os.WriteFile(filepath.Join(outDir, "config.json"), buildConfigBytes(true), 0o644)
}

func copyStaticAssets(cfg resolvedBuildConfig) error {
	if cfg.publicDir != "" {
		if err := copyDirNoSecrets(cfg.publicDir, cfg.outDir); err != nil {
			return fmt.Errorf("copy public dir %s: %w", cfg.publicDir, err)
		}
	}
	// If @hanzo/app ships static room assets, copy them into outDir cleanly.
	if appDir, _, ok := resolveNodePackage([]string{cfg.absRoot}, "@hanzo/app"); ok {
		assetsDir := filepath.Join(appDir, "assets")
		if fi, err := os.Stat(assetsDir); err == nil && fi.IsDir() {
			if err := copyDirNoSecrets(assetsDir, cfg.outDir); err != nil {
				return fmt.Errorf("copy @hanzo/app assets: %w", err)
			}
		}
	}
	return nil
}

func copyDir(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

var compressibleExtensions = map[string]bool{
	".html": true,
	".js":   true,
	".css":  true,
	".json": true,
	".svg":  true,
	".wasm": true,
}

const maxCompressBytes = 8 * 1024 * 1024

func precompressDir(dir string) (int, error) {
	count := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// Never precompress config.json: `spa serve` rewrites config.json at
		// container startup and precompressed siblings would shadow the update.
		if d.Name() == "config.json" {
			return nil
		}
		if !compressibleExtensions[strings.ToLower(filepath.Ext(d.Name()))] {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() == 0 || info.Size() > maxCompressBytes {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := writeGzipFile(path+".gz", raw); err != nil {
			return err
		}
		if err := writeBrotliFile(path+".br", raw); err != nil {
			return err
		}
		count++
		return nil
	})
	return count, err
}

func compressGzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w, err := gzip.NewWriterLevel(&buf, 6)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func compressBrotliBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, 4)
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeGzipFile(dst string, raw []byte) error {
	b, err := compressGzipBytes(raw)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func writeBrotliFile(dst string, raw []byte) error {
	b, err := compressBrotliBytes(raw)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, b, 0o644)
}

func formatEsbuildErrors(errs []api.Message) error {
	if len(errs) == 0 {
		return nil
	}
	msgs := api.FormatMessages(errs, api.FormatMessagesOptions{
		Kind: api.ErrorMessage,
	})
	return errors.New(strings.TrimSpace(strings.Join(msgs, "\n")))
}
