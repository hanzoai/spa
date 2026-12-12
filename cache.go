package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	maxBuildCacheEntries = 3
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

func shortHash(h string) string {
	if len(h) <= 12 {
		return h
	}
	return h[:12]
}

// tryRestoreCache checks <cacheDir>/<inputHash>/dist, verifies its manifests
// (build-manifest.json and bundle-manifest.json), and atomically restores it
// into outDir if valid. Returns (manifest, bundleManifest, true, nil) on a hit.
func tryRestoreCache(cacheDir, inputHash, outDir string) (*BuildManifest, *BundleManifest, bool, error) {
	if cacheDir == "" || inputHash == "" {
		return nil, nil, false, nil
	}
	entryDir := filepath.Join(cacheDir, inputHash)
	cachedDist := filepath.Join(entryDir, "dist")
	manifestPath := filepath.Join(cachedDist, "build-manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, nil, false, nil
	}
	var manifest BuildManifest
	if err := json.Unmarshal(raw, &manifest); err != nil || manifest.InputHash != inputHash {
		return nil, nil, false, nil
	}

	var bundleManifest *BundleManifest
	if _, statErr := os.Stat(filepath.Join(cachedDist, bundleManifestFilename)); statErr == nil {
		bm, verifyErr := VerifyBundleManifest(cachedDist)
		if verifyErr != nil || bm.InputHash != inputHash {
			return nil, nil, false, nil
		}
		bundleManifest = bm

		// Fast path: if outDir already holds the exact verified bundle for this
		// inputHash + bundleDigest, skip redundant disk copy/rename.
		if existingBM, err := VerifyBundleManifest(outDir); err == nil &&
			existingBM.InputHash == inputHash &&
			existingBM.BundleDigest == bm.BundleDigest {
			now := time.Now()
			_ = os.Chtimes(entryDir, now, now)
			return &manifest, bundleManifest, true, nil
		}
	}

	if err := atomicCopyDirReplace(cachedDist, outDir); err != nil {
		return nil, nil, false, err
	}
	now := time.Now()
	_ = os.Chtimes(entryDir, now, now)
	return &manifest, bundleManifest, true, nil
}

// saveBuildCache stores a completed outDir into <cacheDir>/<inputHash>/dist
// atomically (enforcing the secret-exclusion filter) and prunes old entries
// beyond maxBuildCacheEntries.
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
	if err := copyDirNoSecrets(outDir, dstDist); err != nil {
		return err
	}

	entryDir := filepath.Join(cacheDir, inputHash)
	if err := os.Rename(tmpDir, entryDir); err != nil {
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

// copyDirNoSecrets copies src into dst while excluding any secret/credential
// files matched by isSecretFile.
func copyDirNoSecrets(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		if isSecretFile(filepath.ToSlash(rel)) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(path, target)
	})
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

	if err := copyDirNoSecrets(srcDir, stagingDir); err != nil {
		return err
	}

	var backupDir string
	if _, err := os.Stat(dstDir); err == nil {
		backupDir = filepath.Join(parent, fmt.Sprintf(".spa-old-%d", time.Now().UnixNano()))
		if err := os.Rename(dstDir, backupDir); err != nil {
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
