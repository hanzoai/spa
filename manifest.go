package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	bundleManifestSchemaVersion = "spa-bundle-manifest-v1"
	bundleManifestFilename      = "bundle-manifest.json"
)

// BundleFileEntry records the deterministic relative path, byte size, and
// SHA-256 hex digest for a single file inside an emitted dist/ bundle.
type BundleFileEntry struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// BundleManifest is written to <out>/bundle-manifest.json after every
// production build. Every field is deterministic across machines and wall-clock
// times so hosting targets (hanzod, Hanzo Ingress, S3, local FS, air-gapped
// static servers) can verify end-to-end bundle integrity before activation.
type BundleManifest struct {
	SchemaVersion   string            `json:"schemaVersion"`
	BundleDigest    string            `json:"bundleDigest"`
	InputHash       string            `json:"inputHash"`
	CompilerVersion string            `json:"compilerVersion"`
	BasePath        string            `json:"basePath"`
	Routes          []string          `json:"routes"`
	Files           []BundleFileEntry `json:"files"`
}

// computeBundleDigest returns the SHA-256 hex digest over the canonical
// lexicographically sorted file-digest table (`<sha256>  <bytes>  <path>\n`).
func computeBundleDigest(files []BundleFileEntry) string {
	sorted := make([]BundleFileEntry, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Path < sorted[j].Path
	})
	h := sha256.New()
	for _, f := range sorted {
		fmt.Fprintf(h, "%s  %d  %s\n", f.SHA256, f.Bytes, f.Path)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func sha256Bytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isBundleManifestFile(relSlash string) bool {
	return relSlash == bundleManifestFilename ||
		relSlash == bundleManifestFilename+".gz" ||
		relSlash == bundleManifestFilename+".br"
}

// buildBundleManifest scans outDir, hashes every emitted file (excluding
// bundle-manifest.json itself), and builds a deterministic BundleManifest.
func buildBundleManifest(outDir, inputHash, basePath string, routes []string) (BundleManifest, error) {
	files, err := collectBundleFiles(outDir)
	if err != nil {
		return BundleManifest{}, err
	}

	sortedRoutes := make([]string, 0, len(routes))
	sortedRoutes = append(sortedRoutes, routes...)
	sort.Strings(sortedRoutes)

	return BundleManifest{
		SchemaVersion:   bundleManifestSchemaVersion,
		BundleDigest:    computeBundleDigest(files),
		InputHash:       inputHash,
		CompilerVersion: version,
		BasePath:        normalizeBasePath(basePath),
		Routes:          sortedRoutes,
		Files:           files,
	}, nil
}

func collectBundleFiles(outDir string) ([]BundleFileEntry, error) {
	var files []BundleFileEntry
	err := filepath.WalkDir(outDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(outDir, path)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if isBundleManifestFile(relSlash) {
			return nil
		}
		if isSecretFile(relSlash) {
			return nil
		}
		digest, size, err := sha256File(path)
		if err != nil {
			return err
		}
		files = append(files, BundleFileEntry{
			Path:   relSlash,
			Bytes:  size,
			SHA256: digest,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].Path < files[j].Path
	})
	if files == nil {
		files = []BundleFileEntry{}
	}
	return files, nil
}

func writeBundleManifest(outDir string, bm BundleManifest) error {
	raw, err := json.MarshalIndent(bm, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(filepath.Join(outDir, bundleManifestFilename), raw, 0o644)
}

func readBundleManifest(distDir string) (*BundleManifest, error) {
	raw, err := os.ReadFile(filepath.Join(distDir, bundleManifestFilename))
	if err != nil {
		return nil, err
	}
	var bm BundleManifest
	if err := json.Unmarshal(raw, &bm); err != nil {
		return nil, err
	}
	return &bm, nil
}

// VerifyBundleManifest verifies a dist/ directory end-to-end against its
// bundle-manifest.json: checks bundleDigest against the canonical sorted file
// table, verifies every listed file's byte count and SHA-256, and rejects any
// missing or unmanifested extra files.
func VerifyBundleManifest(distDir string) (*BundleManifest, error) {
	bm, err := readBundleManifest(distDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", bundleManifestFilename, err)
	}
	if bm.SchemaVersion != bundleManifestSchemaVersion {
		return nil, fmt.Errorf("unsupported bundle manifest schema %q", bm.SchemaVersion)
	}
	if len(bm.BundleDigest) != 64 {
		return nil, errors.New("invalid bundleDigest length")
	}

	// Ensure files[] is sorted and contains no duplicates or unsafe paths.
	seen := make(map[string]BundleFileEntry, len(bm.Files))
	for i, f := range bm.Files {
		if f.Path == "" || strings.HasPrefix(f.Path, "/") || strings.Contains(f.Path, "..") {
			return nil, fmt.Errorf("unsafe path in bundle manifest: %q", f.Path)
		}
		if i > 0 && bm.Files[i-1].Path >= f.Path {
			return nil, fmt.Errorf("bundle manifest files not strictly sorted at %q", f.Path)
		}
		seen[f.Path] = f
	}

	expectedDigest := computeBundleDigest(bm.Files)
	if bm.BundleDigest != expectedDigest {
		return nil, fmt.Errorf("bundleDigest mismatch: manifest=%s computed=%s", bm.BundleDigest, expectedDigest)
	}

	actualFiles, err := collectBundleFiles(distDir)
	if err != nil {
		return nil, fmt.Errorf("scan bundle files: %w", err)
	}
	if len(actualFiles) != len(bm.Files) {
		return nil, fmt.Errorf("bundle file count mismatch: disk=%d manifest=%d", len(actualFiles), len(bm.Files))
	}
	for i, actual := range actualFiles {
		want := bm.Files[i]
		if actual.Path != want.Path {
			return nil, fmt.Errorf("bundle file path mismatch: disk=%q manifest=%q", actual.Path, want.Path)
		}
		if actual.Bytes != want.Bytes {
			return nil, fmt.Errorf("bundle file %q size mismatch: disk=%d manifest=%d", actual.Path, actual.Bytes, want.Bytes)
		}
		if actual.SHA256 != want.SHA256 {
			return nil, fmt.Errorf("bundle file %q sha256 mismatch: disk=%s manifest=%s", actual.Path, actual.SHA256, want.SHA256)
		}
	}
	return bm, nil
}
