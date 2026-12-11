package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/evanw/esbuild/pkg/api"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"gopkg.in/yaml.v3"
)

// mdxPlugin registers a native Go esbuild OnLoad plugin for .mdx files.
// It parses optional YAML frontmatter, preserves top-level ESM import/export
// declarations, and compiles the Markdown body via goldmark (GFM + heading
// auto-slugs) into React 19 automatic-JSX without requiring Node or @mdx-js/mdx.
func mdxPlugin() api.Plugin {
	return api.Plugin{
		Name: "hanzo-spa-mdx",
		Setup: func(build api.PluginBuild) {
			build.OnLoad(api.OnLoadOptions{Filter: `\.mdx$`}, func(args api.OnLoadArgs) (api.OnLoadResult, error) {
				raw, err := os.ReadFile(args.Path)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				jsx, err := compileMDX(raw)
				if err != nil {
					return api.OnLoadResult{}, fmt.Errorf("mdx %s: %w", args.Path, err)
				}
				return api.OnLoadResult{
					Contents:   &jsx,
					Loader:     api.LoaderJSX,
					ResolveDir: filepath.Dir(args.Path),
				}, nil
			})
		},
	}
}

var mdxMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
)

// compileMDX compiles raw .mdx bytes into an ESM JSX module exporting
// `frontmatter`, optional non-colliding frontmatter fields, any preserved
// top-level ESM import/export statements, and `export default function MDXContent(props = {})`.
func compileMDX(raw []byte) (string, error) {
	// Strip UTF-8 BOM and normalize line endings.
	src := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	src = strings.ReplaceAll(src, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")

	frontmatter, body, err := extractFrontmatter(src)
	if err != nil {
		return "", err
	}

	imports, exports, explicitExports, mdBody := extractTopLevelESM(body)

	// Protect JSX component lines with expression props (e.g. <Badge count={42} />)
	// from being mangled by CommonMark text parsing by replacing them with
	// deterministic HTML-comment placeholders restored during JSX emission.
	mdBody, jsxPlaceholders := protectJSXBlocks(mdBody)

	mdBytes := []byte(mdBody)
	doc := mdxMarkdown.Parser().Parse(text.NewReader(mdBytes))

	var jsxBody bytes.Buffer
	if err := renderMDXNode(&jsxBody, doc, mdBytes, jsxPlaceholders); err != nil {
		return "", err
	}

	var out strings.Builder
	for _, imp := range imports {
		out.WriteString(imp)
		out.WriteByte('\n')
	}

	fmJSON, err := json.Marshal(frontmatter)
	if err != nil {
		return "", fmt.Errorf("marshal frontmatter: %w", err)
	}
	if !explicitExports["frontmatter"] {
		fmt.Fprintf(&out, "export const frontmatter = %s;\n", string(fmJSON))
	}

	// Export valid non-colliding top-level frontmatter fields (e.g. title, description)
	// in deterministic sorted key order.
	fmKeys := make([]string, 0, len(frontmatter))
	for k := range frontmatter {
		fmKeys = append(fmKeys, k)
	}
	sort.Strings(fmKeys)
	for _, k := range fmKeys {
		if k == "frontmatter" || k == "MDXContent" || k == "default" {
			continue
		}
		if explicitExports[k] || !isValidJSIdentifier(k) {
			continue
		}
		valJSON, err := json.Marshal(frontmatter[k])
		if err != nil {
			return "", fmt.Errorf("marshal frontmatter[%q]: %w", k, err)
		}
		fmt.Fprintf(&out, "export const %s = %s;\n", k, string(valJSON))
	}

	for _, exp := range exports {
		out.WriteString(exp)
		out.WriteByte('\n')
	}

	out.WriteString(`export default function MDXContent(props = {}) {
  const _components = {
    a: "a",
    blockquote: "blockquote",
    br: "br",
    code: "code",
    del: "del",
    em: "em",
    h1: "h1",
    h2: "h2",
    h3: "h3",
    h4: "h4",
    h5: "h5",
    h6: "h6",
    hr: "hr",
    img: "img",
    input: "input",
    li: "li",
    ol: "ol",
    p: "p",
    pre: "pre",
    strong: "strong",
    table: "table",
    tbody: "tbody",
    td: "td",
    th: "th",
    thead: "thead",
    tr: "tr",
    ul: "ul",
    ...props.components,
  };
  return (
    <>
`)
	out.WriteString(jsxBody.String())
	out.WriteString(`    </>
  );
}
`)
	return out.String(), nil
}

// extractFrontmatter splits an optional leading YAML frontmatter block (`--- ... ---`).
func extractFrontmatter(src string) (map[string]any, string, error) {
	fm := map[string]any{}
	if !strings.HasPrefix(src, "---\n") && src != "---" {
		return fm, src, nil
	}
	rest := src[4:]
	lines := strings.Split(rest, "\n")
	endIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" || trimmed == "..." {
			endIdx = i
			break
		}
	}
	if endIdx < 0 {
		return fm, src, nil
	}

	yamlText := strings.Join(lines[:endIdx], "\n")
	if strings.TrimSpace(yamlText) != "" {
		var parsed map[string]any
		if err := yaml.Unmarshal([]byte(yamlText), &parsed); err != nil {
			return nil, "", fmt.Errorf("parse YAML frontmatter: %w", err)
		}
		if parsed != nil {
			fm = normalizeYAMLMap(parsed)
		}
	}
	body := strings.Join(lines[endIdx+1:], "\n")
	return fm, body, nil
}

func normalizeYAMLMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeYAMLValue(v)
	}
	return out
}

func normalizeYAMLValue(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		return normalizeYAMLMap(tv)
	case map[any]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[fmt.Sprint(k)] = normalizeYAMLValue(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, item := range tv {
			out[i] = normalizeYAMLValue(item)
		}
		return out
	default:
		return v
	}
}

var (
	esmImportStartRE = regexp.MustCompile(`^import(?:\s+[\w*{'"\n]|\s*["'])`)
	esmExportStartRE = regexp.MustCompile(`^export\s+(?:const|let|var|function|async\s+function|class|\{|\*)`)
	esmExportDeclRE  = regexp.MustCompile(`^export\s+(?:const|let|var|function|async\s+function|class)\s+([A-Za-z_$][A-Za-z0-9_$]*)`)
	esmExportListRE  = regexp.MustCompile(`^export\s*\{([^}]*)\}`)
)

// extractTopLevelESM pulls top-level ESM import and export statements out of
// Markdown text while ignoring anything inside fenced code blocks.
func extractTopLevelESM(body string) (imports, exports []string, exportedNames map[string]bool, markdown string) {
	exportedNames = map[string]bool{}
	lines := strings.Split(body, "\n")
	mdLines := make([]string, 0, len(lines))

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimLeft(line, " \t")

		if ch, n, ok := matchFenceOpen(trimmed); ok {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
			} else if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			mdLines = append(mdLines, line)
			continue
		}

		if inFence {
			mdLines = append(mdLines, line)
			continue
		}

		isImport := esmImportStartRE.MatchString(trimmed)
		isExport := !isImport && esmExportStartRE.MatchString(trimmed)
		if !isImport && !isExport {
			mdLines = append(mdLines, line)
			continue
		}

		// Accumulate multi-line statement until braces/parens/brackets balance
		// (and for imports, until a string literal terminator is seen).
		stmtLines := []string{line}
		for {
			joined := strings.Join(stmtLines, "\n")
			if esmStatementComplete(joined, isImport) {
				break
			}
			if i+1 >= len(lines) {
				break
			}
			i++
			stmtLines = append(stmtLines, lines[i])
		}
		stmt := strings.TrimSpace(strings.Join(stmtLines, "\n"))
		if isImport {
			imports = append(imports, stmt)
		} else {
			exports = append(exports, stmt)
			recordExportedNames(stmt, exportedNames)
		}
		mdLines = append(mdLines, "")
	}

	return imports, exports, exportedNames, strings.Join(mdLines, "\n")
}

func matchFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func esmStatementComplete(stmt string, isImport bool) bool {
	depthBrace := 0
	depthParen := 0
	depthBracket := 0
	inSingle := false
	inDouble := false
	inTemplate := false
	escaped := false
	hasString := false

	for i := 0; i < len(stmt); i++ {
		c := stmt[i]
		if escaped {
			escaped = false
			continue
		}
		if inSingle {
			if c == '\\' {
				escaped = true
			} else if c == '\'' {
				inSingle = false
				hasString = true
			}
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
				hasString = true
			}
			continue
		}
		if inTemplate {
			if c == '\\' {
				escaped = true
			} else if c == '`' {
				inTemplate = false
			}
			continue
		}
		switch c {
		case '\'':
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inTemplate = true
		case '{':
			depthBrace++
		case '}':
			if depthBrace > 0 {
				depthBrace--
			}
		case '(':
			depthParen++
		case ')':
			if depthParen > 0 {
				depthParen--
			}
		case '[':
			depthBracket++
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
		}
	}

	if inSingle || inDouble || inTemplate || depthBrace > 0 || depthParen > 0 || depthBracket > 0 {
		return false
	}
	if isImport {
		return hasString
	}
	trimmed := strings.TrimSpace(stmt)
	return !strings.HasSuffix(trimmed, "=") && !strings.HasSuffix(trimmed, ",") && !strings.HasSuffix(trimmed, "=>")
}

func recordExportedNames(stmt string, out map[string]bool) {
	if m := esmExportDeclRE.FindStringSubmatch(stmt); len(m) == 2 {
		out[m[1]] = true
		return
	}
	if m := esmExportListRE.FindStringSubmatch(stmt); len(m) == 2 {
		for part := range strings.SplitSeq(m[1], ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if _, after, ok := strings.Cut(part, " as "); ok {
				out[strings.TrimSpace(after)] = true
			} else {
				out[part] = true
			}
		}
	}
}

var jsxComponentLineRE = regexp.MustCompile(`^<[A-Z][A-Za-z0-9_.]*(?:\s[^>]*|)\/>\s*$`)

// protectJSXBlocks replaces standalone self-closing JSX component lines (e.g.
// `<Widget count={42} />`) outside code fences with deterministic HTML comment
// placeholders so goldmark preserves JS expression attributes verbatim.
func protectJSXBlocks(md string) (string, map[string]string) {
	placeholders := map[string]string{}
	lines := strings.Split(md, "\n")
	out := make([]string, 0, len(lines))

	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	counter := 0

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if ch, n, ok := matchFenceOpen(trimmed); ok {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
			} else if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
			}
			out = append(out, line)
			continue
		}
		if !inFence && jsxComponentLineRE.MatchString(trimmed) {
			token := fmt.Sprintf("<!--SPA_MDX_JSX_%d-->", counter)
			counter++
			placeholders[token] = trimmed
			out = append(out, token)
			continue
		}
		out = append(out, line)
	}

	return strings.Join(out, "\n"), placeholders
}

func renderMDXNode(w *bytes.Buffer, node ast.Node, src []byte, jsxPlaceholders map[string]string) error {
	switch n := node.(type) {
	case *ast.Document:
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if err := renderMDXNode(w, c, src, jsxPlaceholders); err != nil {
				return err
			}
		}

	case *ast.Heading:
		tag := fmt.Sprintf("_components.h%d", n.Level)
		w.WriteString("      <")
		w.WriteString(tag)
		if idAttr, ok := n.AttributeString("id"); ok {
			if idStr := attrBytesToString(idAttr); idStr != "" {
				fmt.Fprintf(w, " id=%s", jsxStringAttr(idStr))
			}
		}
		w.WriteByte('>')
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		fmt.Fprintf(w, "</%s>\n", tag)

	case *ast.Paragraph:
		w.WriteString("      <_components.p>")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.p>\n")

	case *ast.TextBlock:
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}

	case *ast.Blockquote:
		w.WriteString("      <_components.blockquote>\n")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("      </_components.blockquote>\n")

	case *ast.List:
		tag := "_components.ul"
		if n.IsOrdered() {
			tag = "_components.ol"
		}
		w.WriteString("      <")
		w.WriteString(tag)
		if n.IsOrdered() && n.Start != 1 {
			fmt.Fprintf(w, " start={%d}", n.Start)
		}
		w.WriteString(">\n")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		fmt.Fprintf(w, "      </%s>\n", tag)

	case *ast.ListItem:
		w.WriteString("        <_components.li>")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.li>\n")

	case *ast.ThematicBreak:
		w.WriteString("      <_components.hr />\n")

	case *ast.FencedCodeBlock:
		info := ""
		if n.Info != nil {
			info = strings.TrimSpace(string(n.Info.Segment.Value(src)))
		}
		lang, meta := splitCodeInfo(info)
		code := collectBlockLines(n, src)
		w.WriteString("      <_components.pre")
		if lang != "" {
			fmt.Fprintf(w, " data-language=%s", jsxStringAttr(lang))
		}
		if meta != "" {
			fmt.Fprintf(w, " data-meta=%s metastring=%s", jsxStringAttr(meta), jsxStringAttr(meta))
		}
		w.WriteString("><_components.code")
		if lang != "" {
			fmt.Fprintf(w, " className=%s", jsxStringAttr("language-"+lang))
		}
		if meta != "" {
			fmt.Fprintf(w, " data-meta=%s metastring=%s", jsxStringAttr(meta), jsxStringAttr(meta))
		}
		fmt.Fprintf(w, ">{%s}</_components.code></_components.pre>\n", jsxStringExpr(code))

	case *ast.CodeBlock:
		code := collectBlockLines(n, src)
		fmt.Fprintf(w, "      <_components.pre><_components.code>{%s}</_components.code></_components.pre>\n", jsxStringExpr(code))

	case *ast.HTMLBlock:
		raw := strings.TrimSpace(collectBlockLines(n, src))
		if restored, ok := jsxPlaceholders[raw]; ok {
			w.WriteString("      ")
			w.WriteString(restored)
			w.WriteByte('\n')
			return nil
		}
		sanitized := sanitizeRawJSX(raw)
		if sanitized != "" {
			w.WriteString("      ")
			w.WriteString(sanitized)
			w.WriteByte('\n')
		}

	case *extast.Table:
		w.WriteString("      <_components.table>\n")
		hasBody := false
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if _, isHeader := c.(*extast.TableHeader); isHeader {
				if err := renderMDXNode(w, c, src, jsxPlaceholders); err != nil {
					return err
				}
				continue
			}
			if !hasBody {
				w.WriteString("        <_components.tbody>\n")
				hasBody = true
			}
			if err := renderMDXNode(w, c, src, jsxPlaceholders); err != nil {
				return err
			}
		}
		if hasBody {
			w.WriteString("        </_components.tbody>\n")
		}
		w.WriteString("      </_components.table>\n")

	case *extast.TableHeader:
		w.WriteString("        <_components.thead><_components.tr>")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.tr></_components.thead>\n")

	case *extast.TableRow:
		w.WriteString("          <_components.tr>")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.tr>\n")

	case *extast.TableCell:
		tag := "_components.td"
		if _, isHeader := n.Parent().(*extast.TableHeader); isHeader {
			tag = "_components.th"
		}
		w.WriteByte('<')
		w.WriteString(tag)
		switch n.Alignment {
		case extast.AlignLeft:
			w.WriteString(` style={{ textAlign: "left" }}`)
		case extast.AlignCenter:
			w.WriteString(` style={{ textAlign: "center" }}`)
		case extast.AlignRight:
			w.WriteString(` style={{ textAlign: "right" }}`)
		}
		w.WriteByte('>')
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		fmt.Fprintf(w, "</%s>", tag)

	case *ast.Text:
		val := string(n.Segment.Value(src))
		if val != "" {
			fmt.Fprintf(w, "{%s}", jsxStringExpr(val))
		}
		if n.HardLineBreak() {
			w.WriteString("<_components.br />")
		} else if n.SoftLineBreak() {
			w.WriteString(`{"\n"}`)
		}

	case *ast.String:
		if len(n.Value) > 0 {
			fmt.Fprintf(w, "{%s}", jsxStringExpr(string(n.Value)))
		}

	case *ast.CodeSpan:
		var codeBuf bytes.Buffer
		for c := n.FirstChild(); c != nil; c = c.NextSibling() {
			if tn, ok := c.(*ast.Text); ok {
				codeBuf.Write(tn.Segment.Value(src))
			} else if sn, ok := c.(*ast.String); ok {
				codeBuf.Write(sn.Value)
			}
		}
		fmt.Fprintf(w, "<_components.code>{%s}</_components.code>", jsxStringExpr(codeBuf.String()))

	case *ast.Emphasis:
		tag := "_components.em"
		if n.Level == 2 {
			tag = "_components.strong"
		}
		fmt.Fprintf(w, "<%s>", tag)
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		fmt.Fprintf(w, "</%s>", tag)

	case *extast.Strikethrough:
		w.WriteString("<_components.del>")
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.del>")

	case *extast.TaskCheckBox:
		if n.IsChecked {
			w.WriteString(`<_components.input type="checkbox" checked={true} readOnly />`)
		} else {
			w.WriteString(`<_components.input type="checkbox" checked={false} readOnly />`)
		}

	case *ast.Link:
		fmt.Fprintf(w, "<_components.a href=%s", jsxStringAttr(string(n.Destination)))
		if len(n.Title) > 0 {
			fmt.Fprintf(w, " title=%s", jsxStringAttr(string(n.Title)))
		}
		w.WriteByte('>')
		if err := renderMDXChildren(w, n, src, jsxPlaceholders); err != nil {
			return err
		}
		w.WriteString("</_components.a>")

	case *ast.AutoLink:
		urlStr := string(n.URL(src))
		label := string(n.Label(src))
		href := urlStr
		if n.AutoLinkType == ast.AutoLinkEmail && !strings.HasPrefix(strings.ToLower(href), "mailto:") {
			href = "mailto:" + href
		}
		fmt.Fprintf(w, "<_components.a href=%s>{%s}</_components.a>", jsxStringAttr(href), jsxStringExpr(label))

	case *ast.Image:
		alt := collectPlainText(n, src)
		fmt.Fprintf(w, "<_components.img src=%s alt=%s", jsxStringAttr(string(n.Destination)), jsxStringAttr(alt))
		if len(n.Title) > 0 {
			fmt.Fprintf(w, " title=%s", jsxStringAttr(string(n.Title)))
		}
		w.WriteString(" />")

	case *ast.RawHTML:
		var rawBuf bytes.Buffer
		for i := 0; i < n.Segments.Len(); i++ {
			seg := n.Segments.At(i)
			rawBuf.Write(seg.Value(src))
		}
		rawStr := strings.TrimSpace(rawBuf.String())
		if restored, ok := jsxPlaceholders[rawStr]; ok {
			w.WriteString(restored)
			return nil
		}
		w.WriteString(sanitizeRawJSX(rawBuf.String()))

	default:
		if err := renderMDXChildren(w, node, src, jsxPlaceholders); err != nil {
			return err
		}
	}
	return nil
}

func renderMDXChildren(w *bytes.Buffer, n ast.Node, src []byte, jsxPlaceholders map[string]string) error {
	for c := n.FirstChild(); c != nil; c = c.NextSibling() {
		if err := renderMDXNode(w, c, src, jsxPlaceholders); err != nil {
			return err
		}
	}
	return nil
}

func collectBlockLines(n ast.Node, src []byte) string {
	var buf bytes.Buffer
	lines := n.Lines()
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		buf.Write(seg.Value(src))
	}
	return buf.String()
}

func collectPlainText(n ast.Node, src []byte) string {
	var buf bytes.Buffer
	_ = ast.Walk(n, func(curr ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch tn := curr.(type) {
		case *ast.Text:
			buf.Write(tn.Segment.Value(src))
		case *ast.String:
			buf.Write(tn.Value)
		}
		return ast.WalkContinue, nil
	})
	return buf.String()
}

func splitCodeInfo(info string) (lang, meta string) {
	if info == "" {
		return "", ""
	}
	if idx := strings.IndexAny(info, " \t"); idx >= 0 {
		return info[:idx], strings.TrimSpace(info[idx+1:])
	}
	return info, ""
}

func attrBytesToString(v any) string {
	switch tv := v.(type) {
	case []byte:
		return string(tv)
	case string:
		return tv
	default:
		return fmt.Sprint(v)
	}
}

func jsxStringExpr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func jsxStringAttr(s string) string {
	return "{" + jsxStringExpr(s) + "}"
}

var htmlCommentRE = regexp.MustCompile(`(?s)<!--(.*?)-->`)

func sanitizeRawJSX(raw string) string {
	return htmlCommentRE.ReplaceAllString(raw, "")
}

var jsReservedWords = map[string]bool{
	"break": true, "case": true, "catch": true, "class": true, "const": true,
	"continue": true, "debugger": true, "default": true, "delete": true, "do": true,
	"else": true, "enum": true, "export": true, "extends": true, "false": true,
	"finally": true, "for": true, "function": true, "if": true, "import": true,
	"in": true, "instanceof": true, "new": true, "null": true, "return": true,
	"super": true, "switch": true, "this": true, "throw": true, "true": true,
	"try": true, "typeof": true, "var": true, "void": true, "while": true,
	"with": true, "yield": true, "let": true, "static": true, "await": true,
	"implements": true, "interface": true, "package": true, "private": true,
	"protected": true, "public": true,
}

func isValidJSIdentifier(s string) bool {
	if s == "" || jsReservedWords[s] {
		return false
	}
	for i, r := range s {
		if i == 0 {
			if !(unicode.IsLetter(r) || r == '_' || r == '$') {
				return false
			}
		} else {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$') {
				return false
			}
		}
	}
	return true
}
