package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultCacheTokenEnv = "HANZO_CACHE_TOKEN"
	maxCASArchiveBytes   = 512 * 1024 * 1024 // 512 MiB safety cap
)

var (
	// ErrCASOffline is returned whenever remote CAS network access is attempted
	// while -offline mode is enabled.
	ErrCASOffline = errors.New("cas: network fetch/upload refused in -offline mode")
	// ErrCASMiss indicates the requested artifact was not found on the remote CAS (404).
	ErrCASMiss = errors.New("cas: artifact not found")
	// ErrCASIntegrityMismatch indicates a downloaded archive failed SHA-256 or
	// bundle-manifest verification (fail closed).
	ErrCASIntegrityMismatch = errors.New("cas: archive integrity mismatch")
	// ErrCASSecretFile indicates a secret file was encountered in an archive.
	ErrCASSecretFile = errors.New("cas: refused secret file in archive")
)

// resolveCacheDir resolves the build cache directory according to:
//  1. explicit -cache-dir flag ("xdg" selects XDG cache dir)
//  2. HANZO_SPA_CACHE_DIR env var
//  3. XDG_CACHE_HOME env var (<XDG_CACHE_HOME>/hanzo/spa)
//  4. default <root>/.spa-cache
func resolveCacheDir(absRoot, explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		if strings.EqualFold(s, "xdg") {
			return xdgSPACacheDir()
		}
		if !filepath.IsAbs(s) {
			return filepath.Clean(filepath.Join(absRoot, s))
		}
		return filepath.Clean(s)
	}
	if env := strings.TrimSpace(os.Getenv("HANZO_SPA_CACHE_DIR")); env != "" {
		return filepath.Clean(env)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "hanzo", "spa")
	}
	return filepath.Join(absRoot, ".spa-cache")
}

func xdgSPACacheDir() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(filepath.Clean(xdg), "hanzo", "spa")
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "hanzo", "spa")
	}
	return filepath.Join(os.TempDir(), "hanzo-spa-cache")
}

// isSecretFile reports whether a relative path matches any forbidden secret or
// credential filename that must NEVER be archived in a local or remote cache:
// .env, .env.*, *.pem, *.key, *.p12, id_rsa*, credentials.json.
func isSecretFile(relPath string) bool {
	slash := filepath.ToSlash(strings.TrimSpace(relPath))
	if slash == "" {
		return false
	}
	for seg := range strings.SplitSeq(slash, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if isSecretBasename(seg) {
			return true
		}
	}
	return false
}

func isSecretBasename(name string) bool {
	lower := strings.ToLower(name)
	// Strip precompression suffixes so credentials.json.gz or server.key.br are caught too.
	for _, ext := range []string{".gz", ".br"} {
		if strings.HasSuffix(lower, ext) {
			lower = strings.TrimSuffix(lower, ext)
		}
	}
	if lower == ".env" || strings.HasPrefix(lower, ".env.") {
		return true
	}
	if strings.HasSuffix(lower, ".pem") || strings.HasSuffix(lower, ".key") || strings.HasSuffix(lower, ".p12") {
		return true
	}
	if strings.HasPrefix(lower, "id_rsa") {
		return true
	}
	if lower == "credentials.json" {
		return true
	}
	return false
}

// packDistTarGz deterministically archives distDir into a .tar.gz payload,
// enforcing the secret-exclusion filter so forbidden secret files are never
// included. Returns the raw archive bytes, its SHA-256 hex digest, and the
// sorted list of any skipped secret paths.
func packDistTarGz(distDir string) ([]byte, string, []string, error) {
	var relFiles []string
	var skippedSecrets []string

	err := filepath.WalkDir(distDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(distDir, path)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if isSecretFile(relSlash) {
			skippedSecrets = append(skippedSecrets, relSlash)
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		relFiles = append(relFiles, relSlash)
		return nil
	})
	if err != nil {
		return nil, "", nil, err
	}
	sort.Strings(relFiles)
	sort.Strings(skippedSecrets)

	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.DefaultCompression)
	if err != nil {
		return nil, "", nil, err
	}
	gw.ModTime = time.Time{}
	gw.OS = 255
	tw := tar.NewWriter(gw)

	for _, relSlash := range relFiles {
		diskPath := filepath.Join(distDir, filepath.FromSlash(relSlash))
		raw, err := os.ReadFile(diskPath)
		if err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, "", nil, err
		}
		hdr := &tar.Header{
			Name:     relSlash,
			Mode:     0o644,
			Size:     int64(len(raw)),
			ModTime:  time.Unix(0, 0).UTC(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, "", nil, err
		}
		if _, err := tw.Write(raw); err != nil {
			_ = tw.Close()
			_ = gw.Close()
			return nil, "", nil, err
		}
	}

	if err := tw.Close(); err != nil {
		_ = gw.Close()
		return nil, "", nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, "", nil, err
	}
	archiveBytes := buf.Bytes()
	return archiveBytes, sha256Bytes(archiveBytes), skippedSecrets, nil
}

// extractVerifiedTarGz verifies archiveBytes against expectedArchiveSHA256
// BEFORE extraction, unpacks safely into a sibling staging directory (rejecting
// path traversal, symlinks, and forbidden secret files), verifies the contained
// bundle-manifest.json and expectedInputHash, and atomically swaps into destDir.
// Fails closed on any integrity mismatch without modifying destDir.
func extractVerifiedTarGz(archiveBytes []byte, expectedArchiveSHA256, expectedInputHash, destDir string) error {
	actualArchiveSHA256 := sha256Bytes(archiveBytes)
	if expectedArchiveSHA256 != "" && !strings.EqualFold(actualArchiveSHA256, expectedArchiveSHA256) {
		return fmt.Errorf("%w: archive sha256 got %s want %s", ErrCASIntegrityMismatch, actualArchiveSHA256, expectedArchiveSHA256)
	}

	gr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return fmt.Errorf("%w: invalid gzip archive: %v", ErrCASIntegrityMismatch, err)
	}
	defer gr.Close()

	parent := filepath.Dir(destDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	stagingDir, err := os.MkdirTemp(parent, ".spa-cas-stage-*")
	if err != nil {
		return err
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	tr := tar.NewReader(gr)
	var totalWritten int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: invalid tar stream: %v", ErrCASIntegrityMismatch, err)
		}
		relSlash := filepath.ToSlash(strings.TrimPrefix(hdr.Name, "./"))
		if relSlash == "" || relSlash == "." {
			continue
		}
		if strings.HasPrefix(relSlash, "/") || strings.Contains(relSlash, "..") {
			return fmt.Errorf("%w: unsafe archive path %q", ErrCASIntegrityMismatch, hdr.Name)
		}
		if isSecretFile(relSlash) {
			return fmt.Errorf("%w: %q", ErrCASSecretFile, relSlash)
		}

		dstPath := filepath.Join(stagingDir, filepath.FromSlash(relSlash))
		if !strings.HasPrefix(dstPath, stagingDir+string(os.PathSeparator)) {
			return fmt.Errorf("%w: path escapes staging dir %q", ErrCASIntegrityMismatch, hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dstPath, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 || totalWritten+hdr.Size > maxCASArchiveBytes {
				return fmt.Errorf("%w: archive exceeds size limit", ErrCASIntegrityMismatch)
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			n, copyErr := io.Copy(out, io.LimitReader(tr, hdr.Size+1))
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("%w: read archive entry %q: %v", ErrCASIntegrityMismatch, relSlash, copyErr)
			}
			if closeErr != nil {
				return closeErr
			}
			if n != hdr.Size {
				return fmt.Errorf("%w: truncated archive entry %q", ErrCASIntegrityMismatch, relSlash)
			}
			totalWritten += n
		default:
			return fmt.Errorf("%w: unsupported tar entry type %d for %q", ErrCASIntegrityMismatch, hdr.Typeflag, relSlash)
		}
	}

	// Verify gzip trailer checksum by draining any remaining bytes.
	if _, err := io.Copy(io.Discard, gr); err != nil {
		return fmt.Errorf("%w: gzip checksum verification failed: %v", ErrCASIntegrityMismatch, err)
	}

	// Verify end-to-end bundle-manifest.json before activating stagingDir.
	bm, err := VerifyBundleManifest(stagingDir)
	if err != nil {
		return fmt.Errorf("%w: bundle verification failed: %v", ErrCASIntegrityMismatch, err)
	}
	if expectedInputHash != "" && bm.InputHash != expectedInputHash {
		return fmt.Errorf("%w: bundle inputHash got %s want %s", ErrCASIntegrityMismatch, bm.InputHash, expectedInputHash)
	}

	// Also verify build-manifest.json inputHash if present.
	if rawBM, err := os.ReadFile(filepath.Join(stagingDir, "build-manifest.json")); err == nil {
		var buildMan BuildManifest
		if jsonErr := json.Unmarshal(rawBM, &buildMan); jsonErr != nil {
			return fmt.Errorf("%w: invalid build-manifest.json: %v", ErrCASIntegrityMismatch, jsonErr)
		}
		if expectedInputHash != "" && buildMan.InputHash != expectedInputHash {
			return fmt.Errorf("%w: build-manifest inputHash got %s want %s", ErrCASIntegrityMismatch, buildMan.InputHash, expectedInputHash)
		}
	}

	// Atomically replace destDir with verified stagingDir.
	var backupDir string
	if _, err := os.Stat(destDir); err == nil {
		backupDir = filepath.Join(parent, fmt.Sprintf(".spa-cas-old-%d", time.Now().UnixNano()))
		if err := os.Rename(destDir, backupDir); err != nil {
			backupDir = ""
			if rmErr := os.RemoveAll(destDir); rmErr != nil {
				return rmErr
			}
		}
	}
	if err := os.Rename(stagingDir, destDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, destDir)
		}
		return err
	}
	cleanupStaging = false
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

// RemoteCAS implements the optional shared HTTP content-addressed artifact
// cache wire contract shared across SPA, Build, CI, and Factory:
//   - GET <baseURL>/v1/cas/<sha256>.tar.gz (verified before extraction)
//   - PUT <baseURL>/v1/cas/<sha256>.tar.gz with Authorization: Bearer <token>
type RemoteCAS struct {
	BaseURL    string
	TokenEnv   string
	Offline    bool
	HTTPClient *http.Client
}

func newRemoteCAS(baseURL, tokenEnv string, offline bool) *RemoteCAS {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil
	}
	if strings.TrimSpace(tokenEnv) == "" {
		tokenEnv = defaultCacheTokenEnv
	}
	return &RemoteCAS{
		BaseURL:  baseURL,
		TokenEnv: tokenEnv,
		Offline:  offline,
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

func (c *RemoteCAS) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *RemoteCAS) token() string {
	envName := c.TokenEnv
	if envName == "" {
		envName = defaultCacheTokenEnv
	}
	return strings.TrimSpace(os.Getenv(envName))
}

func (c *RemoteCAS) artifactURL(sha256Key string) string {
	return strings.TrimRight(c.BaseURL, "/") + "/v1/cas/" + sha256Key + ".tar.gz"
}

// Get fetches GET <baseURL>/v1/cas/<inputHash>.tar.gz, verifies SHA-256 and
// bundle-manifest integrity before extraction, and atomically restores destDir.
// Returns archiveSHA256 and the restored BuildManifest on hit.
func (c *RemoteCAS) Get(ctx context.Context, inputHash, expectedArchiveSHA256, destDir string) (*BuildManifest, string, error) {
	if c == nil || c.BaseURL == "" {
		return nil, "", ErrCASMiss
	}
	if c.Offline {
		return nil, "", ErrCASOffline
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.artifactURL(inputHash), nil)
	if err != nil {
		return nil, "", err
	}
	if tok := c.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, "", ErrCASMiss
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("cas GET %s: unexpected HTTP %d", c.artifactURL(inputHash), resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCASArchiveBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(body)) > maxCASArchiveBytes {
		return nil, "", fmt.Errorf("%w: remote archive exceeds max size", ErrCASIntegrityMismatch)
	}

	headerSHA := strings.TrimSpace(resp.Header.Get("X-SPA-Archive-SHA256"))
	if headerSHA == "" {
		headerSHA = strings.TrimSpace(resp.Header.Get("X-Content-SHA256"))
	}
	wantSHA := expectedArchiveSHA256
	if wantSHA != "" && headerSHA != "" && !strings.EqualFold(wantSHA, headerSHA) {
		return nil, "", fmt.Errorf("%w: archive header sha256 %s != expected %s", ErrCASIntegrityMismatch, headerSHA, wantSHA)
	}
	if wantSHA == "" {
		wantSHA = headerSHA
	}

	if err := extractVerifiedTarGz(body, wantSHA, inputHash, destDir); err != nil {
		return nil, "", err
	}

	rawMan, err := os.ReadFile(filepath.Join(destDir, "build-manifest.json"))
	if err != nil {
		return nil, "", fmt.Errorf("%w: missing build-manifest.json after restore: %v", ErrCASIntegrityMismatch, err)
	}
	var manifest BuildManifest
	if err := json.Unmarshal(rawMan, &manifest); err != nil {
		return nil, "", fmt.Errorf("%w: invalid build-manifest.json: %v", ErrCASIntegrityMismatch, err)
	}
	return &manifest, sha256Bytes(body), nil
}

// Put archives distDir (excluding secret files) and uploads it to
// PUT <baseURL>/v1/cas/<inputHash>.tar.gz with Authorization: Bearer <token>.
func (c *RemoteCAS) Put(ctx context.Context, inputHash, distDir string) (string, []string, error) {
	if c == nil || c.BaseURL == "" {
		return "", nil, nil
	}
	if c.Offline {
		return "", nil, ErrCASOffline
	}
	archiveBytes, archiveSHA, skippedSecrets, err := packDistTarGz(distDir)
	if err != nil {
		return "", nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.artifactURL(inputHash), bytes.NewReader(archiveBytes))
	if err != nil {
		return "", skippedSecrets, err
	}
	req.ContentLength = int64(len(archiveBytes))
	req.Header.Set("Content-Type", "application/gzip")
	req.Header.Set("X-SPA-Input-Hash", inputHash)
	req.Header.Set("X-SPA-Archive-SHA256", archiveSHA)
	if tok := c.token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	resp, err := c.client().Do(req)
	if err != nil {
		return "", skippedSecrets, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", skippedSecrets, fmt.Errorf("cas PUT %s: unexpected HTTP %d", c.artifactURL(inputHash), resp.StatusCode)
	}
	return archiveSHA, skippedSecrets, nil
}
