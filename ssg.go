package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// RouteSpec describes a single static route emitted by native SSG (-routes / -ssg).
type RouteSpec struct {
	Path        string `json:"path"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Canonical   string `json:"canonical,omitempty"`
}

type routesFileEnvelope struct {
	CanonicalBase string      `json:"canonicalBase,omitempty"`
	Routes        []RouteSpec `json:"routes"`
}

// normalizeRoutePath validates and canonicalizes a route path (e.g. "app/home/"
// -> "/app/home"). Rejects path traversal and reserved internal prefixes.
func normalizeRoutePath(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty route path")
	}
	if strings.Contains(s, "\\") || strings.ContainsAny(s, "?#") {
		return "", fmt.Errorf("invalid route path %q", raw)
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	for seg := range strings.SplitSeq(s, "/") {
		if seg == ".." {
			return "", fmt.Errorf("route path %q must not contain '..'", raw)
		}
	}
	cleaned := path.Clean(s)
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	if cleaned == "/_host" || strings.HasPrefix(cleaned, "/_host/") {
		return "", fmt.Errorf("route path %q uses reserved /_host prefix", raw)
	}
	return cleaned, nil
}

// parseRoutesFlag parses -routes (comma-separated route list or JSON file path)
// and optional -ssg auto-detection of routes.json / spa.routes.json in absRoot.
// Returns sorted, deduplicated routes, the resolved JSON file path (if loaded
// from disk, for dependency graph tracking), and any canonicalBase from the file.
func parseRoutesFlag(absRoot, rawRoutes string, enableSSG bool) ([]RouteSpec, string, string, error) {
	raw := strings.TrimSpace(rawRoutes)
	var routesFile string

	if raw == "" {
		if !enableSSG {
			return nil, "", "", nil
		}
		for _, candidate := range []string{"routes.json", "spa.routes.json"} {
			p := filepath.Join(absRoot, candidate)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				routesFile = p
				break
			}
		}
		if routesFile == "" {
			return nil, "", "", nil
		}
	} else {
		// Determine whether raw is a JSON file path or a comma-separated list.
		candidate := raw
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(absRoot, candidate)
		}
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			routesFile = candidate
		} else if strings.HasSuffix(strings.ToLower(raw), ".json") && !strings.Contains(raw, ",") {
			return nil, "", "", fmt.Errorf("routes file not found: %s", candidate)
		}
	}

	var parsed []RouteSpec
	var fileCanonicalBase string

	if routesFile != "" {
		data, err := os.ReadFile(routesFile)
		if err != nil {
			return nil, "", "", fmt.Errorf("read routes file %s: %w", routesFile, err)
		}
		trimmed := strings.TrimSpace(string(data))
		if strings.HasPrefix(trimmed, "[") {
			if err := json.Unmarshal(data, &parsed); err != nil {
				return nil, "", "", fmt.Errorf("parse routes JSON array %s: %w", routesFile, err)
			}
		} else {
			var env routesFileEnvelope
			if err := json.Unmarshal(data, &env); err != nil {
				return nil, "", "", fmt.Errorf("parse routes JSON %s: %w", routesFile, err)
			}
			parsed = env.Routes
			fileCanonicalBase = strings.TrimSpace(env.CanonicalBase)
		}
	} else {
		for part := range strings.SplitSeq(raw, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			parsed = append(parsed, RouteSpec{Path: part})
		}
	}

	byPath := make(map[string]RouteSpec, len(parsed))
	for _, r := range parsed {
		norm, err := normalizeRoutePath(r.Path)
		if err != nil {
			return nil, "", "", err
		}
		r.Path = norm
		r.Title = strings.TrimSpace(r.Title)
		r.Description = strings.TrimSpace(r.Description)
		r.Canonical = strings.TrimSpace(r.Canonical)
		byPath[norm] = r
	}

	out := make([]RouteSpec, 0, len(byPath))
	for _, r := range byPath {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	return out, routesFile, fileCanonicalBase, nil
}

// writeSSGRoutes emits dist/<route>/index.html for every configured route with
// route-specific <title>, <meta name="description">, and <link rel="canonical">.
// Returns the deterministic sorted list of emitted route paths.
func writeSSGRoutes(cfg resolvedBuildConfig, baseParams htmlRenderParams) ([]string, error) {
	if len(cfg.routes) == 0 {
		return []string{}, nil
	}

	canonicalBase := strings.TrimRight(strings.TrimSpace(cfg.canonicalBase), "/")
	emitted := make([]string, 0, len(cfg.routes))

	for _, r := range cfg.routes {
		params := baseParams
		if r.Title != "" {
			params.Title = r.Title
			params.OverrideTitle = true
		}
		params.Description = r.Description
		if r.Canonical != "" {
			params.Canonical = r.Canonical
		} else if canonicalBase != "" {
			params.Canonical = canonicalBase + r.Path
		}

		doc, err := renderHTMLDocument(cfg.htmlTemplate, params)
		if err != nil {
			return nil, fmt.Errorf("render ssg route %s: %w", r.Path, err)
		}

		var dst string
		if r.Path == "/" {
			dst = filepath.Join(cfg.outDir, "index.html")
		} else {
			rel := strings.TrimPrefix(r.Path, "/")
			dst = filepath.Join(cfg.outDir, filepath.FromSlash(rel), "index.html")
		}
		// Defense-in-depth: ensure destination stays within cfg.outDir.
		absOut, _ := filepath.Abs(cfg.outDir)
		absDst, _ := filepath.Abs(dst)
		if absDst != filepath.Join(absOut, "index.html") && !strings.HasPrefix(absDst, absOut+string(os.PathSeparator)) {
			return nil, fmt.Errorf("ssg route %q escapes output directory", r.Path)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir ssg route %s: %w", r.Path, err)
		}
		if err := os.WriteFile(dst, []byte(doc), 0o644); err != nil {
			return nil, fmt.Errorf("write ssg route %s: %w", r.Path, err)
		}
		emitted = append(emitted, r.Path)
	}

	sort.Strings(emitted)
	return emitted, nil
}
