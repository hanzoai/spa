package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

type metafileImport struct {
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	External bool   `json:"external"`
}

type metafileOutputDetail struct {
	Bytes      int64            `json:"bytes"`
	EntryPoint string           `json:"entryPoint"`
	CSSBundle  string           `json:"cssBundle"`
	Imports    []metafileImport `json:"imports"`
	Exports    []string         `json:"exports"`
}

type fullEsbuildMetafile struct {
	Outputs map[string]metafileOutputDetail `json:"outputs"`
}

var trailingHashJSRE = regexp.MustCompile(`-[A-Z2-7]{8}(\.m?js)$`)

// base32Hash8 returns a deterministic 8-character uppercase base32 digest
// matching esbuild's chunk hash format ([A-Z2-7]{8}).
func base32Hash8(data []byte) string {
	sum := sha256.Sum256(data)
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	return enc[:8]
}

// isJSOutput reports whether a metafile output path is a JS module file.
func isJSOutput(p string) bool {
	return strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".mjs")
}

// sanitizeExportAlias converts an arbitrary ESM export name into a valid JS identifier fragment.
func sanitizeExportAlias(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_x%02x", c)
		}
	}
	return b.String()
}

// replaceFilenameHash swaps the trailing -<8CHAR>.js hash on a chunk filename
// with newHash, or appends -<newHash> before the extension if none exists.
func replaceFilenameHash(p, newHash string) string {
	if trailingHashJSRE.MatchString(p) {
		return trailingHashJSRE.ReplaceAllString(p, "-"+newHash+"$1")
	}
	ext := filepath.Ext(p)
	return strings.TrimSuffix(p, ext) + "-" + newHash + ext
}

// consolidateEntryStaticChunks eliminates esbuild's eager micro-chunk waterfall
// on initial page load by merging every static JS dependency reachable from the
// entry module via static `import` statements into a single consolidated entry
// bundle. Dynamic `import()` chunks remain lazy and are rewritten to import
// their shared symbols directly from the consolidated entry bundle (which is
// already resident in the browser's ESM module registry with zero extra network
// requests).
//
// All modified lazy chunks receive deterministic content-derived filenames so
// immutable CDN/browser caching across releases remains 100% safe and builds
// stay byte-for-byte deterministic.
func consolidateEntryStaticChunks(
	cfg resolvedBuildConfig,
	metaJSON string,
	jsEntry string,
	assets []string,
	totalBytes int64,
) (string, []string, int64, error) {
	if cfg.dev || cfg.noConsolidate {
		return jsEntry, assets, totalBytes, nil
	}

	var meta fullEsbuildMetafile
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		return "", nil, 0, fmt.Errorf("consolidate: parse esbuild metafile: %w", err)
	}

	basePath := normalizeBasePath(cfg.basePath)
	diskPathOf := func(outKey string) string {
		if filepath.IsAbs(outKey) {
			return filepath.Clean(outKey)
		}
		return filepath.Clean(filepath.Join(cfg.absRoot, filepath.FromSlash(outKey)))
	}
	pubURLOf := func(outKey string) string {
		disk := diskPathOf(outKey)
		rel, err := filepath.Rel(cfg.outDir, disk)
		if err != nil {
			return basePath + filepath.ToSlash(outKey)
		}
		return basePath + filepath.ToSlash(rel)
	}

	// Build maps between metafile output keys, disk paths, and public URLs.
	keyByPub := make(map[string]string, len(meta.Outputs))
	pubByKey := make(map[string]string, len(meta.Outputs))
	diskByKey := make(map[string]string, len(meta.Outputs))
	var entryKey string
	for k := range meta.Outputs {
		if !isJSOutput(k) {
			continue
		}
		pub := pubURLOf(k)
		keyByPub[pub] = k
		pubByKey[k] = pub
		diskByKey[k] = diskPathOf(k)
		if pub == jsEntry {
			entryKey = k
		}
	}
	if entryKey == "" {
		return jsEntry, assets, totalBytes, nil
	}

	// Step 1: BFS static JS import graph S reachable from entryKey.
	staticSet := map[string]bool{entryKey: true}
	queue := []string{entryKey}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, imp := range meta.Outputs[cur].Imports {
			if imp.External || imp.Kind != "import-statement" || !isJSOutput(imp.Path) {
				continue
			}
			if _, ok := meta.Outputs[imp.Path]; !ok {
				continue
			}
			if !staticSet[imp.Path] {
				staticSet[imp.Path] = true
				queue = append(queue, imp.Path)
			}
		}
	}
	// Already a single JS file for the initial static graph.
	if len(staticSet) <= 1 {
		return jsEntry, assets, totalBytes, nil
	}

	// Collect sorted lazy JS outputs and determine which static chunks are
	// referenced by lazy chunks (statically or dynamically).
	var lazyKeys []string
	for k := range meta.Outputs {
		if isJSOutput(k) && !staticSet[k] {
			lazyKeys = append(lazyKeys, k)
		}
	}
	sort.Strings(lazyKeys)

	staticRefByLazy := make(map[string]bool)
	dynRefToStatic := make(map[string]bool)
	for _, lk := range lazyKeys {
		for _, imp := range meta.Outputs[lk].Imports {
			if imp.External || !staticSet[imp.Path] {
				continue
			}
			if imp.Kind == "import-statement" {
				staticRefByLazy[imp.Path] = true
			} else if imp.Kind == "dynamic-import" {
				dynRefToStatic[imp.Path] = true
			}
		}
	}
	for sk := range staticSet {
		for _, imp := range meta.Outputs[sk].Imports {
			if imp.External || !staticSet[imp.Path] {
				continue
			}
			if imp.Kind == "dynamic-import" {
				dynRefToStatic[imp.Path] = true
			}
		}
	}

	// Scan lazy chunks to detect if any chunk uses `import * as ns from "<c>"`.
	needsNamespace := make(map[string]bool)
	lazyRawBytes := make(map[string][]byte, len(lazyKeys))
	for _, lk := range lazyKeys {
		usesStatic := false
		for _, imp := range meta.Outputs[lk].Imports {
			if !imp.External && staticSet[imp.Path] && imp.Kind == "import-statement" {
				usesStatic = true
				break
			}
		}
		if !usesStatic {
			continue
		}
		raw, err := os.ReadFile(diskByKey[lk])
		if err != nil {
			return "", nil, 0, fmt.Errorf("consolidate: read lazy chunk %s: %w", lk, err)
		}
		lazyRawBytes[lk] = raw
		detectNamespaceImports(string(raw), keyByPub, staticSet, needsNamespace)
	}

	// Step 2: Assign deterministic export aliases for every static chunk
	// referenced by lazy chunks (or dynamically imported).
	var exportedStaticKeys []string
	for sk := range staticSet {
		if staticRefByLazy[sk] || dynRefToStatic[sk] {
			exportedStaticKeys = append(exportedStaticKeys, sk)
		}
	}
	sort.Strings(exportedStaticKeys)

	// aliasMap[staticKey][exportName] = exportedAliasOnConsolidatedEntry
	aliasMap := make(map[string]map[string]string, len(exportedStaticKeys))
	nsAliasMap := make(map[string]string, len(exportedStaticKeys))

	var virtualEntry strings.Builder
	entryDiskJSON, _ := json.Marshal(diskByKey[entryKey])
	fmt.Fprintf(&virtualEntry, "import %s;\n", entryDiskJSON)

	for idx, sk := range exportedStaticKeys {
		exps := append([]string(nil), meta.Outputs[sk].Exports...)
		sort.Strings(exps)
		if len(exps) > 0 {
			m := make(map[string]string, len(exps))
			used := make(map[string]bool, len(exps))
			var clauses []string
			for _, exp := range exps {
				alias := fmt.Sprintf("__s%d_%s", idx, sanitizeExportAlias(exp))
				for used[alias] {
					alias += "_"
				}
				used[alias] = true
				m[exp] = alias
				if isValidJSIdent(exp) {
					clauses = append(clauses, fmt.Sprintf("%s as %s", exp, alias))
				} else {
					qExp, _ := json.Marshal(exp)
					clauses = append(clauses, fmt.Sprintf("%s as %s", qExp, alias))
				}
			}
			aliasMap[sk] = m
			skDiskJSON, _ := json.Marshal(diskByKey[sk])
			fmt.Fprintf(&virtualEntry, "export { %s } from %s;\n", strings.Join(clauses, ", "), skDiskJSON)
		}
		if needsNamespace[sk] {
			nsAlias := fmt.Sprintf("__s%d__ns", idx)
			nsAliasMap[sk] = nsAlias
			skDiskJSON, _ := json.Marshal(diskByKey[sk])
			fmt.Fprintf(&virtualEntry, "export * as %s from %s;\n", nsAlias, skDiskJSON)
		}
	}

	// Step 3: Run Pass-2 esbuild in memory to bundle all static chunks S into
	// a single consolidated entry module, leaving lazy chunks external.
	assetsDir := filepath.Join(cfg.outDir, "assets")
	consolidatePlugin := api.Plugin{
		Name: "spa-consolidate-static",
		Setup: func(build api.PluginBuild) {
			build.OnResolve(api.OnResolveOptions{Filter: `.*`}, func(args api.OnResolveArgs) (api.OnResolveResult, error) {
				p := args.Path
				// Resolve public URL or relative path against output set FIRST
				// (note: public URLs like "/assets/chunks/..." start with "/" so
				// filepath.IsAbs would falsely match them on Unix!).
				candidatePub := p
				if strings.HasPrefix(p, "./") || strings.HasPrefix(p, "../") {
					absTarget := filepath.Clean(filepath.Join(args.ResolveDir, filepath.FromSlash(p)))
					if rel, err := filepath.Rel(cfg.outDir, absTarget); err == nil && !strings.HasPrefix(rel, "..") {
						candidatePub = basePath + filepath.ToSlash(rel)
					}
				}
				if k, ok := keyByPub[candidatePub]; ok {
					if staticSet[k] && args.Kind != api.ResolveJSDynamicImport {
						return api.OnResolveResult{Path: diskByKey[k]}, nil
					}
					return api.OnResolveResult{Path: candidatePub, External: true}, nil
				}
				// Direct absolute disk path from our virtual entry (inside cfg.outDir).
				if filepath.IsAbs(p) && strings.HasPrefix(filepath.Clean(p), filepath.Clean(cfg.outDir)+string(os.PathSeparator)) {
					return api.OnResolveResult{Path: p}, nil
				}
				return api.OnResolveResult{Path: p, External: true}, nil
			})
		},
	}

	pass2Opts := api.BuildOptions{
		Banner: cfg.banners(),
		Stdin: &api.StdinOptions{
			Contents:   virtualEntry.String(),
			ResolveDir: assetsDir,
			Loader:     api.LoaderJS,
		},
		Bundle:            true,
		Format:            api.FormatESModule,
		Splitting:         false,
		Platform:          api.PlatformBrowser,
		Target:            api.ES2022,
		MinifyWhitespace:  !cfg.dev,
		MinifyIdentifiers: !cfg.dev,
		MinifySyntax:      !cfg.dev,
		Sourcemap:         cfg.sourceMap,
		Outfile:           filepath.Join(assetsDir, "main-consolidated.js"),
		Write:             false,
		Plugins:           []api.Plugin{consolidatePlugin},
	}

	res2 := api.Build(pass2Opts)
	if len(res2.Errors) > 0 {
		return "", nil, 0, fmt.Errorf("consolidate pass 2: %w", formatEsbuildErrors(res2.Errors))
	}

	var mainBytes []byte
	var mainMapBytes []byte
	for _, f := range res2.OutputFiles {
		if strings.HasSuffix(f.Path, ".map") {
			mainMapBytes = f.Contents
		} else {
			mainBytes = f.Contents
		}
	}
	if len(mainBytes) == 0 {
		return "", nil, 0, fmt.Errorf("consolidate pass 2 produced empty entry output")
	}

	// Step 4: Deterministic content hash for consolidated entry + every lazy
	// chunk whose contents change (transitively referencing S).
	consolTag := base32Hash8(mainBytes)
	newEntryFile := "main-" + consolTag + ".js"
	newEntryPub := basePath + "assets/" + newEntryFile
	newEntryDisk := filepath.Join(assetsDir, newEntryFile)

	// Build reverse dependency graph among lazy chunks + dynamic shims so any
	// lazy chunk referencing a renamed chunk also gets a deterministic new hash.
	changedLazy := make(map[string]bool)
	var revQueue []string
	markChanged := func(k string) {
		if !changedLazy[k] {
			changedLazy[k] = true
			revQueue = append(revQueue, k)
		}
	}
	for _, lk := range lazyKeys {
		for _, imp := range meta.Outputs[lk].Imports {
			if !imp.External && staticSet[imp.Path] {
				markChanged(lk)
				break
			}
		}
	}
	// Also mark any static chunk that is dynamically imported (it becomes a
	// fresh 1-line re-export shim pointing at newEntryPub).
	shimKeys := make(map[string]bool)
	for sk := range dynRefToStatic {
		shimKeys[sk] = true
		markChanged(sk)
	}

	revImporters := make(map[string][]string)
	for _, lk := range lazyKeys {
		for _, imp := range meta.Outputs[lk].Imports {
			if !imp.External && isJSOutput(imp.Path) {
				revImporters[imp.Path] = append(revImporters[imp.Path], lk)
			}
		}
	}
	for len(revQueue) > 0 {
		cur := revQueue[0]
		revQueue = revQueue[1:]
		for _, parent := range revImporters[cur] {
			if !staticSet[parent] {
				markChanged(parent)
			}
		}
	}

	// Compute deterministic oldPub -> newPub mapping for every changed chunk.
	oldToNewPub := make(map[string]string, len(changedLazy))
	oldToNewDisk := make(map[string]string, len(changedLazy))
	var changedList []string
	for k := range changedLazy {
		changedList = append(changedList, k)
	}
	sort.Strings(changedList)
	for _, k := range changedList {
		oldPub := pubByKey[k]
		newHash := base32Hash8([]byte(oldPub + ":" + consolTag))
		newPub := replaceFilenameHash(oldPub, newHash)
		oldToNewPub[oldPub] = newPub
		oldToNewDisk[k] = publicURLToDiskPath(cfg.outDir, basePath, newPub)
	}

	// Build fast deterministic replacer for quoted renamed chunk URLs.
	var urlReplacer *strings.Replacer
	if len(oldToNewPub) > 0 {
		pairs := make([]string, 0, len(oldToNewPub)*4)
		for _, k := range changedList {
			oldPub := pubByKey[k]
			newPub := oldToNewPub[oldPub]
			pairs = append(pairs,
				`"`+oldPub+`"`, `"`+newPub+`"`,
				`'`+oldPub+`'`, `'`+newPub+`'`,
			)
		}
		urlReplacer = strings.NewReplacer(pairs...)
	}

	// Rewrite references to renamed lazy chunks inside consolidated mainBytes,
	// and fix linked sourcemap comment if present.
	mainStr := string(mainBytes)
	if urlReplacer != nil {
		mainStr = urlReplacer.Replace(mainStr)
	}
	if cfg.sourceMap == api.SourceMapLinked {
		mainStr = strings.ReplaceAll(mainStr, "//# sourceMappingURL=main-consolidated.js.map", "//# sourceMappingURL="+newEntryFile+".map")
	}

	// Step 5: Rewrite every changed lazy chunk (in memory first so any failure
	// leaves disk clean and fail-closed).
	rewrittenLazy := make(map[string][]byte, len(changedList))
	for _, k := range changedList {
		if shimKeys[k] {
			// Emit tiny 1-line re-export shim for dynamically imported static chunk.
			rewrittenLazy[k] = buildStaticShimBytes(meta.Outputs[k].Exports, aliasMap[k], newEntryPub)
			continue
		}
		raw, ok := lazyRawBytes[k]
		if !ok {
			var err error
			raw, err = os.ReadFile(diskByKey[k])
			if err != nil {
				return "", nil, 0, fmt.Errorf("consolidate: read lazy chunk %s: %w", k, err)
			}
		}
		rewritten, err := rewriteLazyChunkImports(
			string(raw),
			keyByPub,
			staticSet,
			aliasMap,
			nsAliasMap,
			meta.Outputs,
			newEntryPub,
			urlReplacer,
		)
		if err != nil {
			return "", nil, 0, fmt.Errorf("consolidate: rewrite %s: %w", k, err)
		}
		if cfg.sourceMap == api.SourceMapLinked {
			oldBase := filepath.Base(diskByKey[k])
			newBase := filepath.Base(oldToNewDisk[k])
			rewritten = strings.ReplaceAll(rewritten, "//# sourceMappingURL="+oldBase+".map", "//# sourceMappingURL="+newBase+".map")
		}
		rewrittenLazy[k] = []byte(rewritten)
	}

	// Step 6: Commit changes atomically to dist/assets/.
	// Write new consolidated entry (and sourcemap if present).
	if err := os.WriteFile(newEntryDisk, []byte(mainStr), 0o644); err != nil {
		return "", nil, 0, fmt.Errorf("consolidate: write consolidated entry: %w", err)
	}
	if len(mainMapBytes) > 0 && (cfg.sourceMap == api.SourceMapLinked || cfg.sourceMap == api.SourceMapExternal) {
		if err := os.WriteFile(newEntryDisk+".map", mainMapBytes, 0o644); err != nil {
			return "", nil, 0, fmt.Errorf("consolidate: write consolidated sourcemap: %w", err)
		}
	}

	// Write rewritten lazy chunks & shims; migrate sourcemaps if present.
	for _, k := range changedList {
		newDisk := oldToNewDisk[k]
		if err := os.MkdirAll(filepath.Dir(newDisk), 0o755); err != nil {
			return "", nil, 0, fmt.Errorf("consolidate: mkdir %s: %w", filepath.Dir(newDisk), err)
		}
		if err := os.WriteFile(newDisk, rewrittenLazy[k], 0o644); err != nil {
			return "", nil, 0, fmt.Errorf("consolidate: write %s: %w", newDisk, err)
		}
		oldDisk := diskByKey[k]
		if !shimKeys[k] && oldDisk != newDisk {
			if _, err := os.Stat(oldDisk + ".map"); err == nil {
				_ = os.Rename(oldDisk+".map", newDisk+".map")
			}
		}
	}

	// Remove old static chunks (including old main entry) and old paths of
	// renamed lazy chunks.
	keepDisk := map[string]bool{filepath.Clean(newEntryDisk): true}
	for _, k := range changedList {
		keepDisk[filepath.Clean(oldToNewDisk[k])] = true
	}
	for sk := range staticSet {
		oldDisk := filepath.Clean(diskByKey[sk])
		if !keepDisk[oldDisk] {
			_ = os.Remove(oldDisk)
			_ = os.Remove(oldDisk + ".map")
		}
	}
	for _, k := range changedList {
		oldDisk := filepath.Clean(diskByKey[k])
		if !keepDisk[oldDisk] {
			_ = os.Remove(oldDisk)
			_ = os.Remove(oldDisk + ".map")
		}
	}

	// Rebuild assets list and totalBytes accurately from remaining outputs.
	removedPubs := make(map[string]bool, len(staticSet)+len(changedList))
	for sk := range staticSet {
		removedPubs[pubByKey[sk]] = true
	}
	for _, k := range changedList {
		removedPubs[pubByKey[k]] = true
	}

	newAssetSet := make(map[string]bool, len(assets))
	for _, a := range assets {
		if removedPubs[a] {
			continue
		}
		newAssetSet[a] = true
	}
	newAssetSet[newEntryPub] = true
	for _, k := range changedList {
		newAssetSet[oldToNewPub[pubByKey[k]]] = true
	}

	newAssets := make([]string, 0, len(newAssetSet))
	var newTotalBytes int64
	for a := range newAssetSet {
		newAssets = append(newAssets, a)
		if fi, err := os.Stat(publicURLToDiskPath(cfg.outDir, basePath, a)); err == nil {
			newTotalBytes += fi.Size()
		}
	}
	sort.Strings(newAssets)

	return newEntryPub, newAssets, newTotalBytes, nil
}

func isValidJSIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func buildStaticShimBytes(exports []string, aliases map[string]string, newEntryPub string) []byte {
	sorted := append([]string(nil), exports...)
	sort.Strings(sorted)
	var specs []string
	for _, exp := range sorted {
		alias, ok := aliases[exp]
		if !ok {
			continue
		}
		if isValidJSIdent(exp) {
			specs = append(specs, fmt.Sprintf("%s as %s", alias, exp))
		} else {
			qExp, _ := json.Marshal(exp)
			specs = append(specs, fmt.Sprintf("%s as %s", alias, qExp))
		}
	}
	qEntry, _ := json.Marshal(newEntryPub)
	if len(specs) == 0 {
		return []byte(fmt.Sprintf("import%s;\n", qEntry))
	}
	return []byte(fmt.Sprintf("export{%s}from%s;\n", strings.Join(specs, ","), qEntry))
}

// esmStaticStmtRE matches top-level ESM static import and export...from
// statements emitted by esbuild. It intentionally stops right after the module
// specifier quote (leaving any trailing `;` for the next adjacent match).
var esmStaticStmtRE = regexp.MustCompile(
	`(?m)(^|;|\n)\s*(import|export)(?:` +
		`(\s*\{[^}]*\}\s*from\s*)` + // group 3: { a as b } from
		`|(\s*\*\s*as\s+[A-Za-z_$][A-Za-z0-9_$]*\s*from\s*)` + // group 4: * as ns from
		`|(\s*\*\s*from\s*)` + // group 5: * from (export * from)
		`|(\s*[A-Za-z_$][A-Za-z0-9_$]*\s*,\s*\{[^}]*\}\s*from\s*)` + // group 6: def, { a } from
		`|(\s*[A-Za-z_$][A-Za-z0-9_$]*\s*,\s*\*\s*as\s+[A-Za-z_$][A-Za-z0-9_$]*\s*from\s*)` + // group 7: def, * as ns from
		`|(\s*[A-Za-z_$][A-Za-z0-9_$]*\s*from\s*)` + // group 8: def from
		`|(\s*)` + // group 9: side-effect import "..."
		`)(?:"([^"]+)"|'([^']+)')`,
)

func detectNamespaceImports(src string, keyByPub map[string]string, staticSet map[string]bool, needsNS map[string]bool) {
	for _, m := range esmStaticStmtRE.FindAllStringSubmatch(src, -1) {
		spec := m[10]
		if spec == "" {
			spec = m[11]
		}
		k, ok := keyByPub[spec]
		if !ok || !staticSet[k] {
			continue
		}
		if m[4] != "" || m[7] != "" {
			needsNS[k] = true
		}
	}
}

func rewriteLazyChunkImports(
	src string,
	keyByPub map[string]string,
	staticSet map[string]bool,
	aliasMap map[string]map[string]string,
	nsAliasMap map[string]string,
	outputs map[string]metafileOutputDetail,
	newEntryPub string,
	urlReplacer *strings.Replacer,
) (string, error) {
	var mergedSpecs []string
	seenMerged := make(map[string]bool)
	hadStaticImport := false
	addMerged := func(clause string) {
		if !seenMerged[clause] {
			seenMerged[clause] = true
			mergedSpecs = append(mergedSpecs, clause)
		}
	}

	var firstErr error
	var out strings.Builder
	lastEnd := 0
	matches := esmStaticStmtRE.FindAllStringSubmatchIndex(src, -1)
	for _, loc := range matches {
		fullStart, fullEnd := loc[0], loc[1]
		// Extract submatch strings safely.
		sub := func(idx int) string {
			s, e := loc[idx*2], loc[idx*2+1]
			if s < 0 || e < 0 {
				return ""
			}
			return src[s:e]
		}
		sep := sub(1)
		kw := sub(2)
		namedClause := sub(3)
		nsClause := sub(4)
		starClause := sub(5)
		defNamedClause := sub(6)
		defNSClause := sub(7)
		defClause := sub(8)
		spec := sub(10)
		if spec == "" {
			spec = sub(11)
		}

		k, ok := keyByPub[spec]
		if !ok || !staticSet[k] {
			continue
		}

		// Copy untouched prefix before this match. Only emit sep if it isn't a
		// redundant semicolon right after another stripped statement.
		prefix := src[lastEnd:fullStart]
		out.WriteString(prefix)
		if sep != ";" || (out.Len() > 0 && !strings.HasSuffix(out.String(), ";")) {
			out.WriteString(sep)
		}
		lastEnd = fullEnd

		aliases := aliasMap[k]
		mapName := func(orig string) (string, error) {
			a, exists := aliases[orig]
			if !exists {
				return "", fmt.Errorf("missing export alias for %q in static chunk %s", orig, k)
			}
			return a, nil
		}

		if kw == "import" {
			hadStaticImport = true
			switch {
			case namedClause != "":
				specs, err := remapNamedList(namedClause, mapName)
				if err != nil {
					firstErr = err
					break
				}
				for _, s := range specs {
					addMerged(s)
				}
			case nsClause != "":
				local := extractNamespaceLocal(nsClause)
				nsAlias, ok := nsAliasMap[k]
				if !ok {
					firstErr = fmt.Errorf("missing namespace alias for static chunk %s", k)
					break
				}
				addMerged(nsAlias + " as " + local)
			case defNamedClause != "":
				defLocal, rest, _ := strings.Cut(strings.TrimSpace(defNamedClause), ",")
				defAlias, err := mapName("default")
				if err != nil {
					firstErr = err
					break
				}
				addMerged(defAlias + " as " + strings.TrimSpace(defLocal))
				specs, err := remapNamedList(rest, mapName)
				if err != nil {
					firstErr = err
					break
				}
				for _, s := range specs {
					addMerged(s)
				}
			case defNSClause != "":
				defLocal, rest, _ := strings.Cut(strings.TrimSpace(defNSClause), ",")
				defAlias, err := mapName("default")
				if err != nil {
					firstErr = err
					break
				}
				addMerged(defAlias + " as " + strings.TrimSpace(defLocal))
				nsAlias, ok := nsAliasMap[k]
				if !ok {
					firstErr = fmt.Errorf("missing namespace alias for static chunk %s", k)
					break
				}
				addMerged(nsAlias + " as " + extractNamespaceLocal(rest))
			case defClause != "":
				defLocal := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(defClause), "from"))
				defAlias, err := mapName("default")
				if err != nil {
					firstErr = err
					break
				}
				addMerged(defAlias + " as " + defLocal)
			default:
				// Side-effect import of static chunk (already evaluated by entry).
			}
		} else if kw == "export" {
			qEntry, _ := json.Marshal(newEntryPub)
			switch {
			case namedClause != "":
				specs, err := remapNamedList(namedClause, mapName)
				if err != nil {
					firstErr = err
					break
				}
				fmt.Fprintf(&out, "export{%s}from%s", strings.Join(specs, ","), qEntry)
			case starClause != "":
				var specs []string
				exps := append([]string(nil), outputs[k].Exports...)
				sort.Strings(exps)
				for _, exp := range exps {
					if exp == "default" {
						continue
					}
					a, err := mapName(exp)
					if err != nil {
						firstErr = err
						break
					}
					if isValidJSIdent(exp) {
						specs = append(specs, a+" as "+exp)
					} else {
						qExp, _ := json.Marshal(exp)
						specs = append(specs, fmt.Sprintf("%s as %s", a, qExp))
					}
				}
				if len(specs) > 0 {
					fmt.Fprintf(&out, "export{%s}from%s", strings.Join(specs, ","), qEntry)
				}
			default:
				firstErr = fmt.Errorf("unsupported export form referencing static chunk %s", k)
			}
		}
		if firstErr != nil {
			return "", firstErr
		}
	}
	out.WriteString(src[lastEnd:])

	result := out.String()
	// Prepend the single merged import from consolidated entry.
	if hadStaticImport {
		qEntry, _ := json.Marshal(newEntryPub)
		var header string
		if len(mergedSpecs) > 0 {
			header = fmt.Sprintf("import{%s}from%s;", strings.Join(mergedSpecs, ","), qEntry)
		} else {
			header = fmt.Sprintf("import%s;", qEntry)
		}
		// Avoid leading stray semicolon if first statement was stripped.
		result = header + strings.TrimLeft(result, ";")
	}

	if urlReplacer != nil {
		result = urlReplacer.Replace(result)
	}

	// Fail-closed invariant: no removed static chunk URL may survive in this lazy chunk.
	for pub, k := range keyByPub {
		if staticSet[k] && bytes.Contains([]byte(result), []byte(pub)) {
			return "", fmt.Errorf("unrewritten reference to consolidated static chunk %s remained", pub)
		}
	}
	return result, nil
}

func remapNamedList(clause string, mapName func(string) (string, error)) ([]string, error) {
	openIdx := strings.IndexByte(clause, '{')
	closeIdx := strings.LastIndexByte(clause, '}')
	if openIdx < 0 || closeIdx <= openIdx {
		return nil, fmt.Errorf("malformed named clause %q", clause)
	}
	inner := strings.TrimSpace(clause[openIdx+1 : closeIdx])
	if inner == "" {
		return nil, nil
	}
	parts := strings.Split(inner, ",")
	out := make([]string, 0, len(parts))
	for _, raw := range parts {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		orig, local := item, item
		if idx := strings.Index(item, " as "); idx >= 0 {
			orig = strings.TrimSpace(item[:idx])
			local = strings.TrimSpace(item[idx+4:])
		}
		// Unquote string export names if present (ES2022 arbitrary module namespace identifiers).
		origKey := orig
		if len(origKey) >= 2 && (origKey[0] == '"' || origKey[0] == '\'') {
			var unq string
			if err := json.Unmarshal([]byte(origKey), &unq); err == nil {
				origKey = unq
			} else {
				origKey = origKey[1 : len(origKey)-1]
			}
		}
		alias, err := mapName(origKey)
		if err != nil {
			return nil, err
		}
		out = append(out, alias+" as "+local)
	}
	return out, nil
}

func extractNamespaceLocal(clause string) string {
	s := strings.TrimSpace(clause)
	s = strings.TrimSuffix(s, "from")
	s = strings.TrimSpace(s)
	if idx := strings.Index(s, "as"); idx >= 0 {
		return strings.TrimSpace(s[idx+2:])
	}
	return s
}
