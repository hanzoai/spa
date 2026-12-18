package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	buildGraphSchemaVersion = "spa-build-cache-v3"
	buildGraphFilename      = "graph.json"
	absentFileMarker        = "absent"
)

// BuildGraph persists the exact tracked input dependency graph from the most
// recent build in <cacheDir>/graph.json so subsequent builds can verify exact
// tracked inputs in O(tracked files) without walking unrelated project trees
// (README.md, tests/, docs/, unimported sources).
type BuildGraph struct {
	SchemaVersion   string            `json:"schemaVersion"`
	InputHash       string            `json:"inputHash"`
	ArchiveSHA256   string            `json:"archiveSha256,omitempty"`
	CompilerVersion string            `json:"compilerVersion"`
	GOOS            string            `json:"goos"`
	GOARCH          string            `json:"goarch"`
	ConfigHash      string            `json:"configHash"`
	Files           map[string]string `json:"files"`
	PublicFiles     []string          `json:"publicFiles,omitempty"`
}

// isBuildSecretEnvKey reports whether an environment variable name looks like
// a secret or credential that must never be hashed into build cache keys or
// persisted in cache metadata.
func isBuildSecretEnvKey(k string) bool {
	u := strings.ToUpper(k)
	for _, needle := range []string{"TOKEN", "SECRET", "KEY", "PASSWORD", "CREDENTIAL", "PRIVATE"} {
		if strings.Contains(u, needle) {
			return true
		}
	}
	return false
}

// collectBuildRelevantSPAEnv returns sorted build-relevant SPA_* key=value
// pairs, explicitly excluding secret/credential env var names.
func collectBuildRelevantSPAEnv() [][2]string {
	var pairs [][2]string
	for _, e := range os.Environ() {
		k, v, ok := strings.Cut(e, "=")
		if !ok || !strings.HasPrefix(k, "SPA_") || v == "" {
			continue
		}
		if isBuildSecretEnvKey(k) {
			continue
		}
		pairs = append(pairs, [2]string{k, v})
	}
	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i][0] < pairs[j][0]
	})
	return pairs
}

// computeBuildConfigHash computes a deterministic SHA-256 over compiler
// version, target GOOS/GOARCH, build options (basePath, title, sourcemap,
// compress, entry, aliases, routes, canonicalBase), HTML template, runtime
// package presence, and build-relevant non-secret SPA_* env vars.
func computeBuildConfigHash(cfg resolvedBuildConfig) string {
	h := sha256.New()
	writeKV := func(k, v string) {
		_, _ = io.WriteString(h, k)
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, v)
		_, _ = h.Write([]byte{'\n'})
	}

	writeKV("schema", buildGraphSchemaVersion)
	writeKV("version", version)
	writeKV("goos", runtime.GOOS)
	writeKV("goarch", runtime.GOARCH)
	if cfg.releaseBanner != "" {
		writeKV("releaseBanner", cfg.releaseBanner)
	}
	writeKV("basePath", cfg.basePath)
	writeKV("title", cfg.title)
	writeKV("compress", fmt.Sprintf("%t", cfg.compress))
	writeKV("consolidate", fmt.Sprintf("%t", !cfg.noConsolidate))
	writeKV("sourcemap", cfg.sourceMapMode)
	writeKV("canonicalBase", cfg.canonicalBase)

	if relEntry, err := filepath.Rel(cfg.absRoot, cfg.entryPath); err == nil && !strings.HasPrefix(relEntry, "..") {
		writeKV("entry", filepath.ToSlash(relEntry))
	} else {
		writeKV("entry", filepath.Base(cfg.entryPath))
	}

	if len(cfg.aliases) > 0 {
		keys := make([]string, 0, len(cfg.aliases))
		for k := range cfg.aliases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			writeKV("alias:"+k, cfg.aliases[k])
		}
	}

	if len(cfg.routes) > 0 {
		routesJSON, _ := json.Marshal(cfg.routes)
		writeKV("routes", string(routesJSON))
	}

	for _, kv := range collectBuildRelevantSPAEnv() {
		writeKV("env:"+kv[0], kv[1])
	}

	writeKV("htmlTemplate", cfg.htmlTemplate)

	// Record presence/absence of probed runtime packages so installing a new
	// package (e.g. @hanzo/gui) invalidates even before it appeared in graph.Files.
	// Pre-collect existing ancestor node_modules dirs once to avoid O(pkgs * depth) stats.
	nmDirs := findAncestorNodeModules(cfg.absRoot)
	var guiNMDirs []string
	if len(nmDirs) > 0 {
		guiNMDirs = nmDirs
		if guiDir, _, ok := resolveNodePackageInDirs(nmDirs, "@hanzo/gui"); ok {
			guiNMDirs = append(append([]string{}, nmDirs...), findAncestorNodeModules(guiDir)...)
		}
	}
	for _, pkgName := range probedNodePackages {
		if len(nmDirs) == 0 {
			writeKV("pkg-present:"+pkgName, "0")
			continue
		}
		searchDirs := nmDirs
		if strings.HasPrefix(pkgName, "@hanzogui/") || pkgName == "react-native-web" || pkgName == "@hanzo/font" {
			searchDirs = guiNMDirs
		}
		if _, _, ok := resolveNodePackageInDirs(searchDirs, pkgName); ok {
			writeKV("pkg-present:"+pkgName, "1")
		} else {
			writeKV("pkg-present:"+pkgName, "0")
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

func findAncestorNodeModules(startDir string) []string {
	if startDir == "" {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	walk := func(start string) {
		dir := filepath.Clean(start)
		for {
			if seen[dir] {
				return
			}
			seen[dir] = true
			nm := filepath.Join(dir, "node_modules")
			if fi, err := os.Stat(nm); err == nil && fi.IsDir() {
				out = append(out, nm)
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return
			}
			dir = parent
		}
	}
	walk(startDir)
	if realStart, err := filepath.EvalSymlinks(startDir); err == nil && realStart != startDir {
		walk(realStart)
	}
	return out
}

func resolveNodePackageInDirs(nmDirs []string, pkgName string) (pkgDir, pkgJSONPath string, ok bool) {
	rel := filepath.Join(filepath.FromSlash(pkgName), "package.json")
	for _, nm := range nmDirs {
		candidate := filepath.Join(nm, rel)
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			realPath, err := filepath.EvalSymlinks(candidate)
			if err != nil {
				realPath = candidate
			}
			if absPath, err := filepath.Abs(realPath); err == nil {
				realPath = absPath
			}
			return filepath.Dir(realPath), realPath, true
		}
	}
	return "", "", false
}

// extractMetafileInputPaths extracts the sorted list of resolved filesystem
// paths from esbuild's metafile `inputs` map.
func extractMetafileInputPaths(metaJSON, absRoot string) ([]string, error) {
	if strings.TrimSpace(metaJSON) == "" {
		return nil, nil
	}
	var meta esbuildMetafile
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		return nil, fmt.Errorf("parse esbuild metafile inputs: %w", err)
	}
	seen := make(map[string]bool, len(meta.Inputs))
	out := make([]string, 0, len(meta.Inputs))
	for rawKey := range meta.Inputs {
		p := normalizeMetaInputPath(rawKey, absRoot)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeMetaInputPath(rawKey, absRoot string) string {
	s := strings.TrimSpace(rawKey)
	if s == "" {
		return ""
	}
	// Strip plugin namespaces like "spa-worker:/abs/path/worker.ts".
	if idx := strings.IndexByte(s, ':'); idx > 1 {
		ns := s[:idx]
		rest := s[idx+1:]
		if ns == "spa-worker" || ns == "file" {
			s = rest
		} else {
			// Skip virtual/synthetic namespaces unless the suffix is a real file.
			cand := rest
			if !filepath.IsAbs(cand) {
				cand = filepath.Join(absRoot, filepath.FromSlash(cand))
			}
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return filepath.Clean(cand)
			}
			return ""
		}
	}
	p := filepath.FromSlash(s)
	if !filepath.IsAbs(p) {
		p = filepath.Join(absRoot, p)
	}
	p = filepath.Clean(p)
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

func canonicalGraphKey(absRoot, absPath string) string {
	clean := filepath.Clean(absPath)
	if rel, err := filepath.Rel(absRoot, clean); err == nil {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(clean)
}

func resolveGraphKey(absRoot, key string) string {
	p := filepath.FromSlash(key)
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(absRoot, p))
}

func collectPublicFilePaths(cfg resolvedBuildConfig) ([]string, error) {
	var dirs []string
	if cfg.publicDir != "" {
		if fi, err := os.Stat(cfg.publicDir); err == nil && fi.IsDir() {
			dirs = append(dirs, cfg.publicDir)
		}
	}
	if appDir, _, ok := resolveNodePackage([]string{cfg.absRoot}, "@hanzo/app"); ok {
		assetsDir := filepath.Join(appDir, "assets")
		if fi, err := os.Stat(assetsDir); err == nil && fi.IsDir() {
			dirs = append(dirs, assetsDir)
		}
	}

	seen := map[string]bool{}
	var paths []string
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, relErr := filepath.Rel(dir, p)
			if relErr != nil {
				return relErr
			}
			if isSecretFile(filepath.ToSlash(rel)) {
				return nil
			}
			clean := filepath.Clean(p)
			if !seen[clean] {
				seen[clean] = true
				paths = append(paths, clean)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// buildDependencyGraph constructs the exact BuildGraph and deterministic
// InputHash from esbuild metafile inputs, worker inputs, root/workspace
// metadata files, public/ files, custom templates/routes files, and build config.
func buildDependencyGraph(cfg resolvedBuildConfig, metaInputs, workerInputs []string) (*BuildGraph, error) {
	configHash := computeBuildConfigHash(cfg)
	files := make(map[string]string)

	trackFile := func(absPath string, trackIfAbsent bool) error {
		if absPath == "" {
			return nil
		}
		clean := filepath.Clean(absPath)
		key := canonicalGraphKey(cfg.absRoot, clean)
		if _, exists := files[key]; exists {
			return nil
		}
		fi, err := os.Stat(clean)
		if err != nil {
			if os.IsNotExist(err) {
				if trackIfAbsent {
					files[key] = absentFileMarker
				}
				return nil
			}
			return err
		}
		if fi.IsDir() {
			return nil
		}
		digest, _, err := sha256File(clean)
		if err != nil {
			return err
		}
		files[key] = digest
		return nil
	}

	// 1. Exact esbuild resolved inputs + worker sub-build inputs.
	for _, p := range metaInputs {
		if err := trackFile(p, false); err != nil {
			return nil, err
		}
	}
	for _, p := range workerInputs {
		if err := trackFile(p, false); err != nil {
			return nil, err
		}
	}

	// 2. Project root metadata files (package.json, index.html, lockfiles, tsconfig).
	for _, name := range append([]string{"package.json", "index.html"}, lockfileCandidates...) {
		if err := trackFile(filepath.Join(cfg.absRoot, name), true); err != nil {
			return nil, err
		}
	}

	// 3. Nearest workspace parent lockfiles (monorepo support).
	if wsRoot := findWorkspaceLockRoot(cfg.absRoot); wsRoot != "" && wsRoot != cfg.absRoot {
		for _, name := range lockfileCandidates[:5] {
			if err := trackFile(filepath.Join(wsRoot, name), false); err != nil {
				return nil, err
			}
		}
	}

	// 4. Custom HTML template and routes JSON files if specified.
	if cfg.htmlFilePath != "" {
		if err := trackFile(cfg.htmlFilePath, false); err != nil {
			return nil, err
		}
	}
	if cfg.routesFilePath != "" {
		if err := trackFile(cfg.routesFilePath, false); err != nil {
			return nil, err
		}
	}

	// 5. Public static files (and @hanzo/app/assets if present).
	pubPaths, err := collectPublicFilePaths(cfg)
	if err != nil {
		return nil, err
	}
	publicKeys := make([]string, 0, len(pubPaths))
	for _, p := range pubPaths {
		if err := trackFile(p, false); err != nil {
			return nil, err
		}
		publicKeys = append(publicKeys, canonicalGraphKey(cfg.absRoot, p))
	}
	sort.Strings(publicKeys)

	// 6. Local file alias targets.
	if len(cfg.aliases) > 0 {
		aliasKeys := make([]string, 0, len(cfg.aliases))
		for k := range cfg.aliases {
			aliasKeys = append(aliasKeys, k)
		}
		sort.Strings(aliasKeys)
		for _, k := range aliasKeys {
			target := cfg.aliases[k]
			if strings.HasPrefix(target, ".") || filepath.IsAbs(target) {
				absTarget := target
				if !filepath.IsAbs(absTarget) {
					absTarget = filepath.Join(cfg.absRoot, filepath.FromSlash(target))
				}
				if resolved, ok := resolveFilePath(absTarget); ok {
					if err := trackFile(resolved, false); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	// 7. Resolved package.json manifests for key runtime packages.
	baseSearch := []string{cfg.absRoot}
	guiSearch := baseSearch
	if guiDir, _, ok := resolveNodePackage(baseSearch, "@hanzo/gui"); ok {
		guiSearch = []string{cfg.absRoot, guiDir}
	}
	for _, pkgName := range probedNodePackages {
		search := baseSearch
		if strings.HasPrefix(pkgName, "@hanzogui/") || pkgName == "react-native-web" || pkgName == "@hanzo/font" {
			search = guiSearch
		}
		if _, pkgJSON, ok := resolveNodePackage(search, pkgName); ok {
			if err := trackFile(pkgJSON, false); err != nil {
				return nil, err
			}
		}
	}

	inputHash := computeGraphInputHash(configHash, files)
	return &BuildGraph{
		SchemaVersion:   buildGraphSchemaVersion,
		InputHash:       inputHash,
		CompilerVersion: version,
		GOOS:            runtime.GOOS,
		GOARCH:          runtime.GOARCH,
		ConfigHash:      configHash,
		Files:           files,
		PublicFiles:     publicKeys,
	}, nil
}

func computeGraphInputHash(configHash string, files map[string]string) string {
	h := sha256.New()
	_, _ = io.WriteString(h, "config:")
	_, _ = io.WriteString(h, configHash)
	_, _ = h.Write([]byte{'\n'})

	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = io.WriteString(h, k)
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, files[k])
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// checkDependencyGraph verifies every tracked input recorded in g against the
// current filesystem and build config. Returns (true, nil) when zero tracked
// inputs changed, or (false, sorted reasons) identifying the exact changed
// file(s) (e.g. "modified src/App.tsx", "added public/icon.svg").
func checkDependencyGraph(cfg resolvedBuildConfig, g *BuildGraph) (bool, []string) {
	if g == nil || g.SchemaVersion != buildGraphSchemaVersion || g.InputHash == "" {
		return false, []string{"invalid cache graph"}
	}
	var reasons []string
	if g.CompilerVersion != version {
		reasons = append(reasons, fmt.Sprintf("compiler version changed (%s -> %s)", g.CompilerVersion, version))
	}
	if g.GOOS != runtime.GOOS || g.GOARCH != runtime.GOARCH {
		reasons = append(reasons, fmt.Sprintf("target platform changed (%s/%s -> %s/%s)", g.GOOS, g.GOARCH, runtime.GOOS, runtime.GOARCH))
	}
	currentConfigHash := computeBuildConfigHash(cfg)
	if g.ConfigHash != currentConfigHash {
		reasons = append(reasons, "changed build config/env")
	}

	keys := make([]string, 0, len(g.Files))
	for k := range g.Files {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		wantDigest := g.Files[key]
		absPath := resolveGraphKey(cfg.absRoot, key)
		fi, err := os.Stat(absPath)
		if err != nil {
			if os.IsNotExist(err) {
				if wantDigest == absentFileMarker {
					continue
				}
				reasons = append(reasons, "deleted "+key)
				continue
			}
			reasons = append(reasons, "unreadable "+key)
			continue
		}
		if fi.IsDir() {
			if wantDigest != absentFileMarker {
				reasons = append(reasons, "modified "+key)
			}
			continue
		}
		if wantDigest == absentFileMarker {
			reasons = append(reasons, "added "+key)
			continue
		}
		actualDigest, _, err := sha256File(absPath)
		if err != nil {
			reasons = append(reasons, "unreadable "+key)
			continue
		}
		if actualDigest != wantDigest {
			reasons = append(reasons, "modified "+key)
		}
	}

	// Detect newly added files in public/ or @hanzo/app/assets.
	pubPaths, err := collectPublicFilePaths(cfg)
	if err != nil {
		reasons = append(reasons, "unreadable public/")
	} else {
		prevPub := make(map[string]bool, len(g.PublicFiles))
		for _, k := range g.PublicFiles {
			prevPub[k] = true
		}
		for _, p := range pubPaths {
			k := canonicalGraphKey(cfg.absRoot, p)
			if !prevPub[k] {
				reasons = append(reasons, "added "+k)
			}
		}
	}

	if len(reasons) > 0 {
		sort.Strings(reasons)
		return false, reasons
	}
	return true, nil
}

func loadBuildGraph(cacheDir string) (*BuildGraph, error) {
	if cacheDir == "" {
		return nil, os.ErrNotExist
	}
	raw, err := os.ReadFile(filepath.Join(cacheDir, buildGraphFilename))
	if err != nil {
		return nil, err
	}
	var g BuildGraph
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	return &g, nil
}

func saveBuildGraph(cacheDir string, g *BuildGraph) error {
	if cacheDir == "" || g == nil {
		return nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	dst := filepath.Join(cacheDir, buildGraphFilename)
	tmp, err := os.CreateTemp(cacheDir, ".graph-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, dst)
}
