package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	buildCacheSchemaVersion = "spa-build-cache-v2"
	maxBuildCacheEntries    = 3
)

var lockfileCandidates = []string{
	"pnpm-lock.yaml",
	"package-lock.json",
	"bun.lock",
	"bun.lockb",
	"yarn.lock",
	"tsconfig.json",
	"jsconfig.json",
}

var probedNodePackages = []string{
	"@hanzo/app",
	"@hanzo/font",
	"@hanzo/gui",
	"@hanzo/ui",
	"@hanzogui/core",
	"@hanzogui/next-theme",
	"@hanzogui/portal",
	"@hanzogui/react-native-svg",
	"@hanzogui/react-native-web-lite",
	"@hanzogui/toast",
	"@hanzogui/web",
	"react",
	"react-dom",
	"react-native",
	"react-native-svg",
	"react-native-web",
}

// computeBuildInputHash computes a deterministic SHA-256 hex digest covering
// resolved project inputs (src/, public/, index.html, package.json, lockfiles,
// entry, aliases, resolved runtime packages, SPA_* config.json) plus build
// flags and compiler version. Output directory and wall-clock timestamps are
// excluded so identical builds produce identical hashes and dist/ trees.
func computeBuildInputHash(cfg resolvedBuildConfig) (string, error) {
	h := sha256.New()
	writeKV := func(k, v string) {
		_, _ = io.WriteString(h, k)
		_, _ = h.Write([]byte{0})
		_, _ = io.WriteString(h, v)
		_, _ = h.Write([]byte{'\n'})
	}

	writeKV("schema", buildCacheSchemaVersion)
	writeKV("version", version)
	writeKV("basePath", cfg.basePath)
	writeKV("title", cfg.title)
	writeKV("compress", fmt.Sprintf("%t", cfg.compress))
	writeKV("sourcemap", cfg.sourceMapMode)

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

	// Include canonical config.json payload derived from SPA_* env vars.
	writeKV("config.json", string(buildConfigBytes(false)))

	// Include resolved HTML template content (covers both index.html and custom -html).
	writeKV("htmlTemplate", cfg.htmlTemplate)

	// Hash project root metadata files.
	for _, name := range append([]string{"package.json", "index.html"}, lockfileCandidates...) {
		if err := hashFileIfExists(h, "root/"+name, filepath.Join(cfg.absRoot, name)); err != nil {
			return "", err
		}
	}

	// If running inside a monorepo where lockfiles live in a parent workspace
	// directory alongside node_modules, include the nearest parent lockfiles too.
	if wsRoot := findWorkspaceLockRoot(cfg.absRoot); wsRoot != "" && wsRoot != cfg.absRoot {
		for _, name := range lockfileCandidates[:5] {
			if err := hashFileIfExists(h, "workspace/"+name, filepath.Join(wsRoot, name)); err != nil {
				return "", err
			}
		}
	}

	// Hash source directories.
	skipDirs := map[string]bool{
		".git":         true,
		".spa-cache":   true,
		"node_modules": true,
	}
	if relOut, err := filepath.Rel(cfg.absRoot, cfg.outDir); err == nil && !strings.HasPrefix(relOut, "..") {
		skipDirs[filepath.ToSlash(relOut)] = true
	}
	if relCache, err := filepath.Rel(cfg.absRoot, cfg.cacheDir); err == nil && !strings.HasPrefix(relCache, "..") {
		skipDirs[filepath.ToSlash(relCache)] = true
	}

	hashedDirs := map[string]bool{}
	hashDirOnce := func(prefix, dir string) error {
		if dir == "" {
			return nil
		}
		clean := filepath.Clean(dir)
		if hashedDirs[clean] {
			return nil
		}
		fi, err := os.Stat(clean)
		if err != nil || !fi.IsDir() {
			return nil
		}
		hashedDirs[clean] = true
		return hashDirectoryTree(h, prefix, clean, skipDirs)
	}

	if err := hashDirOnce("src", filepath.Join(cfg.absRoot, "src")); err != nil {
		return "", err
	}
	if err := hashDirOnce("public", cfg.publicDir); err != nil {
		return "", err
	}
	if err := hashDirOnce("docs", filepath.Join(cfg.absRoot, "docs")); err != nil {
		return "", err
	}
	if err := hashDirOnce("content", filepath.Join(cfg.absRoot, "content")); err != nil {
		return "", err
	}

	// If entry file sits outside src/, hash it (and its containing directory if not absRoot).
	entryDir := filepath.Clean(filepath.Dir(cfg.entryPath))
	srcDir := filepath.Clean(filepath.Join(cfg.absRoot, "src"))
	if entryDir != srcDir && !strings.HasPrefix(entryDir, srcDir+string(os.PathSeparator)) {
		if entryDir != cfg.absRoot {
			if err := hashDirOnce("entrydir", entryDir); err != nil {
				return "", err
			}
		} else {
			if err := hashFileIfExists(h, "entryfile/"+filepath.Base(cfg.entryPath), cfg.entryPath); err != nil {
				return "", err
			}
		}
	}

	// Hash local file alias targets outside src/.
	if len(cfg.aliases) > 0 {
		keys := make([]string, 0, len(cfg.aliases))
		for k := range cfg.aliases {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			target := cfg.aliases[k]
			if strings.HasPrefix(target, ".") || filepath.IsAbs(target) {
				absTarget := target
				if !filepath.IsAbs(absTarget) {
					absTarget = filepath.Join(cfg.absRoot, filepath.FromSlash(target))
				}
				if resolved, ok := resolveFilePath(absTarget); ok {
					if err := hashFileIfExists(h, "aliasfile/"+k, resolved); err != nil {
						return "", err
					}
				}
			}
		}
	}

	// Hash resolved package.json manifests for the key runtime packages probed by
	// hanzoGuiPlugin so adding/upgrading a package invalidates the cache without
	// walking all of node_modules or embedding absolute paths.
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
		if pkgDir, pkgJSON, ok := resolveNodePackage(search, pkgName); ok {
			if err := hashFileIfExists(h, "pkg/"+pkgName, pkgJSON); err != nil {
				return "", err
			}
			if pkgName == "@hanzo/app" {
				if err := hashDirOnce("pkg/@hanzo/app/assets", filepath.Join(pkgDir, "assets")); err != nil {
					return "", err
				}
			}
		} else {
			writeKV("pkg/"+pkgName, "absent")
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

func findWorkspaceLockRoot(absRoot string) string {
	dir := filepath.Dir(absRoot)
	for dir != "" && dir != filepath.Dir(dir) {
		for _, lf := range lockfileCandidates[:5] {
			if fi, err := os.Stat(filepath.Join(dir, lf)); err == nil && !fi.IsDir() {
				return dir
			}
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func hashFileIfExists(h hash.Hash, label, path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.IsDir() {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	_, _ = io.WriteString(h, "file:")
	_, _ = io.WriteString(h, label)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(raw)
	_, _ = h.Write([]byte{'\n'})
	return nil
}

func hashDirectoryTree(h hash.Hash, prefix, rootDir string, skipDirs map[string]bool) error {
	var relFiles []string
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rootDir, path)
		if err != nil || rel == "." {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDirs[d.Name()] || skipDirs[slashRel] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if fi, statErr := os.Stat(path); statErr != nil || fi.IsDir() {
				return nil
			}
		}
		relFiles = append(relFiles, slashRel)
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(relFiles)
	for _, rel := range relFiles {
		if err := hashFileIfExists(h, prefix+"/"+rel, filepath.Join(rootDir, filepath.FromSlash(rel))); err != nil {
			return err
		}
	}
	return nil
}

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

// tryRestoreCache checks <cacheDir>/<inputHash>/dist and atomically restores it
// into outDir if valid. Returns (manifest, true, nil) on a cache hit.
func tryRestoreCache(cacheDir, inputHash, outDir string) (*BuildManifest, bool, error) {
	if cacheDir == "" || inputHash == "" {
		return nil, false, nil
	}
	entryDir := filepath.Join(cacheDir, inputHash)
	cachedDist := filepath.Join(entryDir, "dist")
	manifestPath := filepath.Join(cachedDist, "build-manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, false, nil
	}
	var manifest BuildManifest
	if err := json.Unmarshal(raw, &manifest); err != nil || manifest.InputHash != inputHash {
		return nil, false, nil
	}

	if err := atomicCopyDirReplace(cachedDist, outDir); err != nil {
		return nil, false, err
	}
	now := time.Now()
	_ = os.Chtimes(entryDir, now, now)
	return &manifest, true, nil
}

// saveBuildCache stores a completed outDir into <cacheDir>/<inputHash>/dist
// atomically and prunes old entries beyond maxBuildCacheEntries.
func saveBuildCache(cacheDir, inputHash, outDir string) error {
	if cacheDir == "" || inputHash == "" {
		return nil
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		return err
	}

	tmpDir, err := os.MkdirTemp(cacheDir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	dstDist := filepath.Join(tmpDir, "dist")
	if err := os.MkdirAll(dstDist, 0o755); err != nil {
		return err
	}
	if err := copyDir(outDir, dstDist); err != nil {
		return err
	}

	entryDir := filepath.Join(cacheDir, inputHash)
	if err := os.Rename(tmpDir, entryDir); err != nil {
		// Another build may have populated the exact same content-addressed entry;
		// replace cleanly if needed.
		if _, statErr := os.Stat(filepath.Join(entryDir, "dist", "build-manifest.json")); statErr == nil {
			now := time.Now()
			_ = os.Chtimes(entryDir, now, now)
			return pruneBuildCache(cacheDir, maxBuildCacheEntries)
		}
		_ = os.RemoveAll(entryDir)
		if err2 := os.Rename(tmpDir, entryDir); err2 != nil {
			return err2
		}
	}
	now := time.Now()
	_ = os.Chtimes(entryDir, now, now)
	return pruneBuildCache(cacheDir, maxBuildCacheEntries)
}

func pruneBuildCache(cacheDir string, keep int) error {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return err
	}
	type cacheEntry struct {
		name  string
		mtime int64
	}
	var valid []cacheEntry
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		valid = append(valid, cacheEntry{
			name:  e.Name(),
			mtime: info.ModTime().UnixNano(),
		})
	}
	if len(valid) <= keep {
		return nil
	}
	sort.Slice(valid, func(i, j int) bool {
		if valid[i].mtime != valid[j].mtime {
			return valid[i].mtime > valid[j].mtime
		}
		return valid[i].name > valid[j].name
	})
	for _, old := range valid[keep:] {
		_ = os.RemoveAll(filepath.Join(cacheDir, old.name))
	}
	return nil
}

// atomicCopyDirReplace copies srcDir into a sibling staging directory of dstDir
// and atomically swaps it into place so dstDir is never observed half-populated.
func atomicCopyDirReplace(srcDir, dstDir string) error {
	parent := filepath.Dir(dstDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stagingDir, err := os.MkdirTemp(parent, ".spa-restore-*")
	if err != nil {
		return err
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	if err := copyDir(srcDir, stagingDir); err != nil {
		return err
	}

	var backupDir string
	if _, err := os.Stat(dstDir); err == nil {
		backupDir = filepath.Join(parent, fmt.Sprintf(".spa-old-%d", time.Now().UnixNano()))
		if err := os.Rename(dstDir, backupDir); err != nil {
			// Fall back to removing dstDir if rename failed.
			backupDir = ""
			if rmErr := os.RemoveAll(dstDir); rmErr != nil {
				return rmErr
			}
		}
	}

	if err := os.Rename(stagingDir, dstDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, dstDir)
		}
		return err
	}
	cleanupStaging = false
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}
