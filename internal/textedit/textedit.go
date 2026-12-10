// Package textedit holds the pure string transforms and path/name validation
// shared by the in-process build agent (internal/agent) and the external MCP
// editing surface (internal/server). Everything here operates on plain strings
// with no store, locking, or LLM dependency, so the exact same editing
// semantics — byte-exact find/replace with a whitespace-tolerant fallback,
// line splicing, cat -n numbering, and HTML/function path validation — back
// both the server-side agent's tools and the tools an external agent (Claude
// Code) drives over MCP. Different callers, identical behaviour.
package textedit

import (
	"errors"
	"fmt"
	"mime"
	"path"
	"sort"
	"strings"
)

// maxHTMLPathLen bounds an authored HTML path. Mirrors the agent's own cap so
// the two surfaces reject the same oversized paths.
const maxHTMLPathLen = 200

// functionsPrefix is the in-slug directory holding executable handlers. They
// are authored through write_function/edit_function and must stay unreachable
// from the generic file-write gates.
const functionsPrefix = "functions/"

// assetsPrefix holds owner-uploaded files. Written through upload tickets, not
// through any editing tool the build agent has.
const assetsPrefix = "assets/"

// EditResult is the outcome of a successful ApplyEdit: the updated content, how
// many replacements were made, and an advisory note surfaced to the caller
// (empty when there's nothing to flag, e.g. set after a whitespace-tolerant
// match). The zero value is what callers should ignore when ApplyEdit returns
// an error.
type EditResult struct {
	Content string
	Count   int
	Note    string
}

// ApplyEdit performs the find/replace at the heart of edit_file and
// edit_function. Returns an EditResult and an error. Returning the failure as a
// Go error (rather than a sentinel result) lets the caller surface it in the
// tool's Error field so the agent can recover.
//
// When exact-string matching fails, ApplyEdit attempts a whitespace-tolerant
// search: if the file contains exactly one byte range whose whitespace-
// collapsed form equals the whitespace-collapsed old_text, that range is
// replaced and EditResult.Note advises the model to copy whitespace verbatim
// next time. Zero or multiple tolerant matches still fall through to the
// original diagnostic so the model has actionable feedback.
func ApplyEdit(content, oldText, newText string, replaceAll bool) (EditResult, error) {
	count := strings.Count(content, oldText)
	if count == 0 {
		updated, ok := applyTolerantEdit(content, oldText, newText)
		if ok {
			return EditResult{Content: updated, Count: 1, Note: "applied a whitespace-tolerant match — the file's whitespace at the match site differed from old_text. Re-read the file (use read_file with start_line/end_line) to copy whitespace verbatim for predictable edits next time."}, nil
		}
		return EditResult{}, DiagnoseNotFound(content, oldText)
	}
	if count > 1 && !replaceAll {
		return EditResult{}, fmt.Errorf("old_text matches %d locations; include more surrounding context to make it unique, or set replace_all=true", count)
	}
	if replaceAll {
		return EditResult{Content: strings.ReplaceAll(content, oldText, newText), Count: count}, nil
	}
	return EditResult{Content: strings.Replace(content, oldText, newText, 1), Count: 1}, nil
}

// applyTolerantEdit looks for exactly one substring of content whose
// whitespace-collapsed form equals CollapseWS(oldText). When that uniquely
// identifies a region, it's safe to replace — the alternative is forcing the
// agent to re-read and retry. When zero or >1 candidates exist, returns
// ok=false so the caller falls through to the existing error path.
func applyTolerantEdit(content, oldText, newText string) (string, bool) {
	target := CollapseWS(oldText)
	if target == "" {
		return "", false
	}
	type span struct{ start, end int }
	var found []span
	for i := 0; i <= len(content); i++ {
		j := matchCollapsedFrom(content, i, target)
		if j < 0 {
			continue
		}
		found = append(found, span{i, j})
		if len(found) > 1 {
			return "", false // ambiguous — bail
		}
		i = j - 1 // -1 because outer loop's i++ will bump it past the match
	}
	if len(found) != 1 {
		return "", false
	}
	m := found[0]
	return content[:m.start] + newText + content[m.end:], true
}

// matchCollapsedFrom returns the smallest j such that CollapseWS(content[i:j])
// == target, or -1 if no prefix of content[i:] collapses to target. It scans
// once, collapsing whitespace on the fly and comparing each emitted byte
// against target as it goes — the moment the collapsed prefix diverges from
// target it bails (the collapsed form only grows, so it can never recover).
//
// This is a behaviour-preserving rewrite of the old "recompute CollapseWS on
// every candidate substring" inner loop: that was worst-case O(len·target²) per
// start (cubic over the file on pathological input like a long whitespace-free
// data: URI), whereas this is linear in the bytes consumed before divergence.
// CollapseWS only treats ASCII space/tab/CR/LF as whitespace, and every other
// byte — including UTF-8 continuation bytes — is emitted verbatim, so a byte-at-
// a-time scan produces exactly the same collapsed bytes as CollapseWS.
func matchCollapsedFrom(content string, i int, target string) int {
	matched := 0 // bytes of target matched by CollapseWS(content[i:j]) so far
	inWS := false
	for j := i; ; j++ {
		if matched == len(target) {
			return j
		}
		if j >= len(content) {
			return -1
		}
		var c byte
		switch content[j] {
		case ' ', '\t', '\n', '\r':
			if inWS {
				continue // inside a whitespace run — collapsed away, no output byte
			}
			inWS = true
			c = ' '
		default:
			inWS = false
			c = content[j]
		}
		if c != target[matched] {
			return -1 // diverged from target prefix; this start can't match
		}
		matched++
	}
}

// ASCIILower lowercases A-Z and returns every other byte untouched, including
// bytes that aren't valid UTF-8. The length of the result always equals the
// length of the input, which is the whole point.
//
// Use this — never strings.ToLower — when an index found in the lowered copy is
// applied back to the original string. strings.ToLower re-encodes each invalid
// byte as the three-byte U+FFFD, so the copy grows and every offset past the
// first bad byte points somewhere else; past the end, slicing the original
// panics. Stored HTML is arbitrary bytes, so that input is reachable.
func ASCIILower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// CollapseWS collapses every run of ASCII whitespace to a single space.
func CollapseWS(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	inWS := false
	for _, r := range s {
		switch r {
		case ' ', '\t', '\n', '\r':
			if !inWS {
				b.WriteByte(' ')
				inWS = true
			}
		default:
			b.WriteRune(r)
			inWS = false
		}
	}
	return b.String()
}

// ContainsCollapsedWS reports whether needle appears in haystack after every
// run of whitespace is collapsed to a single space in both. Used only for
// diagnostics — the actual replace still requires a byte-exact match.
func ContainsCollapsedWS(haystack, needle string) bool {
	return strings.Contains(CollapseWS(haystack), CollapseWS(needle))
}

// DiagnoseNotFound returns the most actionable error message for a failed
// edit lookup. The common failure mode is that the model copied old_text with
// slightly-wrong whitespace (tabs vs spaces, missing indent, extra trailing
// newline), so we check for those first and tell the model exactly what to
// fix. Falling back to a generic message would just trigger another blind
// retry.
func DiagnoseNotFound(content, oldText string) error {
	trimmed := strings.TrimSpace(oldText)
	if trimmed != "" && trimmed != oldText && strings.Contains(content, trimmed) {
		return errors.New("old_text has extra leading or trailing whitespace that the file does not contain; trim it and retry")
	}
	if ContainsCollapsedWS(content, oldText) {
		return errors.New("old_text matches only when whitespace is normalized — the file uses different indentation, tabs, or line breaks than your old_text. Re-read the file (use start_line/end_line to zoom in) and copy the whitespace verbatim")
	}
	return errors.New("old_text not found in file. Re-read the file to confirm the exact text (whitespace included), or use grep_files to locate a unique substring before retrying")
}

// SpliceLines replaces lines start..end (1-indexed, inclusive) of content with
// newText. Validates the range; returns a descriptive error if the range is
// out-of-bounds or inverted so the agent can correct itself. Empty newText
// deletes the range.
func SpliceLines(content string, start, end int, newText string) (string, error) {
	if start < 1 {
		return "", fmt.Errorf("start_line must be >= 1 (got %d)", start)
	}
	if end < start {
		return "", fmt.Errorf("end_line (%d) must be >= start_line (%d)", end, start)
	}
	lines := strings.Split(content, "\n")
	if end > len(lines) {
		return "", fmt.Errorf("end_line %d exceeds file length %d", end, len(lines))
	}
	var head, mid, tail []string
	head = lines[:start-1]
	tail = lines[end:]
	if newText != "" {
		mid = strings.Split(newText, "\n")
	}
	out := make([]string, 0, len(head)+len(mid)+len(tail))
	out = append(out, head...)
	out = append(out, mid...)
	out = append(out, tail...)
	return strings.Join(out, "\n"), nil
}

// InsertAfterLine returns content with insertContent spliced in after line
// `after` (1-indexed). after=0 prepends; after=total_lines appends.
func InsertAfterLine(content string, after int, insertContent string) (string, error) {
	lines := strings.Split(content, "\n")
	if after < 0 {
		return "", fmt.Errorf("after_line must be >= 0 (got %d)", after)
	}
	if after > len(lines) {
		return "", fmt.Errorf("after_line %d exceeds file length %d", after, len(lines))
	}
	insertLines := strings.Split(insertContent, "\n")
	out := make([]string, 0, len(lines)+len(insertLines))
	out = append(out, lines[:after]...)
	out = append(out, insertLines...)
	out = append(out, lines[after:]...)
	return strings.Join(out, "\n"), nil
}

// SliceLines returns a 1-indexed-inclusive slice of content delimited by \n,
// plus the total line count of the full content. start/end of 0 mean "from
// line 1" and "through last line" respectively, so the zero-value (both 0)
// returns the whole content unchanged. start past the end returns an empty
// slice with no error (lets the agent self-correct using total_lines).
func SliceLines(content string, start, end int) (string, int, error) {
	var total int
	if content == "" {
		total = 0
	} else {
		total = strings.Count(content, "\n") + 1
	}
	if start <= 0 && end <= 0 {
		return content, total, nil
	}
	if start > 0 && end > 0 && start > end {
		return "", total, errors.New("start_line must be <= end_line")
	}
	lines := strings.Split(content, "\n")
	if start <= 0 {
		start = 1
	}
	if end <= 0 || end > len(lines) {
		end = len(lines)
	}
	if start > len(lines) {
		return "", total, nil
	}
	return strings.Join(lines[start-1:end], "\n"), total, nil
}

// NumberLines prefixes every line in content with its 1-indexed line number
// (right-aligned to 6 columns, followed by a tab), matching the cat -n
// convention LLMs recognize from training. startOffset is the number to
// assign to the first line — pass 1 for a full-file read or the requested
// start_line for a slice, so numbers always refer to positions in the
// original file rather than the slice's local index. The empty string
// returns the empty string.
func NumberLines(content string, startOffset int) string {
	if content == "" {
		return ""
	}
	if startOffset < 1 {
		startOffset = 1
	}
	lines := strings.Split(content, "\n")
	var out strings.Builder
	out.Grow(len(content) + len(lines)*8)
	for i, line := range lines {
		if i > 0 {
			out.WriteByte('\n')
		}
		fmt.Fprintf(&out, "%6d\t%s", startOffset+i, line)
	}
	return out.String()
}

// reservedWritePrefixes are paths managed by other tools (functions/, assets/)
// that the HTML write tools must not clobber.
var reservedWritePrefixes = []string{functionsPrefix, assetsPrefix}

// reservedWritePaths are exact paths the write tools must not touch (e.g. the
// per-site sidecar persisted by the build service). Both the current and
// legacy sidecar names are reserved so an agent on a legacy site can't
// accidentally clobber pre-rebrand metadata.
//
// app.css is reserved for a different reason: it is *generated*. Every build
// and every lint_site recompiles it from the site's markup and overwrites it
// (build.Service.OptimizeCSS), so hand-authored content there is guaranteed to
// be destroyed by the next lint — silently, since the write itself succeeds.
var reservedWritePaths = map[string]bool{
	".topbanana.json":   true,
	".bloomhollow.json": true,
	".buildabear.json":  true,
	"app.css":           true,
}

// textAssetExts are the extensions ValidateTextPath accepts: HTML pages plus
// the hand-maintainable text assets a site can legitimately link same-origin.
// Binary images never come through here — they take the upload-ticket path.
var textAssetExts = map[string]bool{
	".html": true,
	".css":  true,
	".js":   true,
	".svg":  true,
	".md":   true,
	".txt":  true,
	".json": true,
	".xml":  true,
	// A web app manifest is JSON under its registered extension.
	".webmanifest": true,
}

// binaryAssetExts are the binary types (images, WebAssembly) that reach a site
// through the upload ticket rather than a text write. They can't be *written* here, but they can
// be deleted — a delete gate that only knew about text would strand every
// uploaded image on the site forever.
var binaryAssetExts = map[string]bool{
	".png":  true,
	".jpg":  true,
	".jpeg": true,
	".gif":  true,
	".webp": true,
	".ico":  true,
	".wasm": true,
}

// ValidateHTMLPath gates every tool that writes/edits HTML. Rejects anything
// that could escape the slug, smuggle non-HTML into HTML paths, or clobber
// files managed by other tools.
func ValidateHTMLPath(p string) error {
	for _, check := range htmlPathChecks {
		err := check(p)
		if err != nil {
			return err
		}
	}
	return nil
}

// ValidateTextPath gates the MCP write/edit tools, which author text assets
// (css/js/svg/md/txt/json) alongside HTML pages. Same shape rules as
// ValidateHTMLPath and the same platform-managed paths are off limits, with
// two deliberate differences: the extension set is wider, and `assets/` is
// allowed (an SVG or a stylesheet belongs there, and the whole point is that
// an author can edit one in place rather than re-upload it). `functions/`
// stays excluded — executable handlers have their own tools and their own
// enable_functions gate, and must not be reachable by a generic file write.
func ValidateTextPath(p string) error {
	for _, check := range textPathChecks {
		err := check(p)
		if err != nil {
			return err
		}
	}
	return nil
}

// ValidateDeletePath gates removing a file. Deletion needs its own gate rather
// than reusing ValidateTextPath: the platform-managed paths must be just as
// unreachable (deleting the sidecar orphans the site — no owner, no template,
// no custom domains), but uploaded images have to stay removable, and those
// never pass the text-write extension check.
func ValidateDeletePath(p string) error {
	for _, check := range deletePathChecks {
		err := check(p)
		if err != nil {
			return err
		}
	}
	return nil
}

var htmlPathChecks = []func(string) error{
	checkHTMLPathShape,
	checkHTMLPathCharset,
	checkHTMLPathSegments,
	checkPathHiddenSegments,
	checkHTMLPathExtension,
	checkHTMLPathReserved,
}

var textPathChecks = []func(string) error{
	checkHTMLPathShape,
	checkHTMLPathCharset,
	checkHTMLPathSegments,
	checkPathHiddenSegments,
	checkTextPathExtension,
	checkTextPathReserved,
}

var deletePathChecks = []func(string) error{
	checkHTMLPathShape,
	checkHTMLPathCharset,
	checkHTMLPathSegments,
	checkPathHiddenSegments,
	checkDeletePathExtension,
	checkTextPathReserved,
}

func checkHTMLPathShape(p string) error {
	switch {
	case p == "":
		return errors.New("path is required")
	case len(p) > maxHTMLPathLen:
		return fmt.Errorf("path too long (max %d chars)", maxHTMLPathLen)
	case strings.HasPrefix(p, "/"):
		return errors.New("path must be relative (no leading /)")
	case strings.Contains(p, `\`):
		return errors.New("path must use forward slashes")
	}
	return nil
}

func checkHTMLPathCharset(p string) error {
	for _, r := range p {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_' || r == '/' || r == '.':
		default:
			return fmt.Errorf("path must match [a-z0-9_/.-] (got %q)", p)
		}
	}
	return nil
}

func checkHTMLPathSegments(p string) error {
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("path %q contains an empty or relative segment", p)
		}
	}
	if path.Clean(p) != p {
		return fmt.Errorf("path %q is not canonical", p)
	}
	return nil
}

// checkPathHiddenSegments rejects any segment starting with "_" or "." —
// the in-slug reserved directories (`_state/`, `_pending/`) and the dot-file
// sidecars. The charset check permits both characters mid-name (`app_v2.html`),
// so without this a write could land on platform-managed data: `_state/x.html`
// would otherwise pass every other rule here.
func checkPathHiddenSegments(p string) error {
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, "_") || strings.HasPrefix(seg, ".") {
			return fmt.Errorf("path %q is under a reserved prefix", p)
		}
	}
	return nil
}

func checkHTMLPathExtension(p string) error {
	if !strings.HasSuffix(p, ".html") {
		return fmt.Errorf("path %q must end with .html", p)
	}
	return nil
}

func checkTextPathExtension(p string) error {
	ext := strings.ToLower(path.Ext(p))
	if !textAssetExts[ext] {
		return fmt.Errorf("path %q has unsupported extension %q (allowed: %s)", p, ext, TextAssetExtList())
	}
	return nil
}

func checkDeletePathExtension(p string) error {
	ext := strings.ToLower(path.Ext(p))
	if !textAssetExts[ext] && !binaryAssetExts[ext] {
		return fmt.Errorf("path %q has unsupported extension %q", p, ext)
	}
	return nil
}

// TextAssetExtList renders the allowed extensions in a stable order for error
// messages, so an agent that guesses wrong is told exactly what to use.
func TextAssetExtList() string {
	exts := make([]string, 0, len(textAssetExts))
	for ext := range textAssetExts {
		exts = append(exts, ext)
	}
	sort.Strings(exts)
	return strings.Join(exts, " ")
}

func checkTextPathReserved(p string) error {
	if reservedWritePaths[p] {
		return fmt.Errorf("path %q is reserved", p)
	}
	if strings.HasPrefix(p, functionsPrefix) {
		return fmt.Errorf("path %q is under reserved prefix %q — use write_function/edit_function", p, functionsPrefix)
	}
	return nil
}

func checkHTMLPathReserved(p string) error {
	if reservedWritePaths[p] {
		return fmt.Errorf("path %q is reserved", p)
	}
	for _, pfx := range reservedWritePrefixes {
		if strings.HasPrefix(p, pfx) {
			return fmt.Errorf("path %q is under reserved prefix %q", p, pfx)
		}
	}
	return nil
}

// ValidateFunctionName accepts the bare handler name (no path, no extension)
// supplied to write_function/read_function. Rejects anything that could escape
// the slug's functions/ prefix or smuggle JS into a non-function path. Names
// match [a-z0-9-_]{1,40}.
func ValidateFunctionName(name string) error {
	if name == "" {
		return errors.New("function name is required")
	}
	if len(name) > 40 {
		return errors.New("function name too long")
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-' || r == '_':
		default:
			return errors.New("function name must match [a-z0-9-_]")
		}
	}
	return nil
}

// ValidateAgentEditPath gates the build agent's read/edit tools. Same as
// ValidateTextPath minus `assets/`, which stays off limits to the agent: those
// files were uploaded by the owner through an upload ticket, and an unrelated
// edit rewriting someone's logo — with no ticket and no audit trail — is not a
// power this widening was meant to hand out. The MCP surface keeps `assets/`
// deliberately, since editing an uploaded SVG in place is the whole point
// there and the caller is the owner.
func ValidateAgentEditPath(p string) error {
	err := ValidateTextPath(p)
	if err != nil {
		return err
	}
	if strings.HasPrefix(p, assetsPrefix) {
		return fmt.Errorf("path %q is under reserved prefix %q — uploaded assets are managed by the owner, not the build agent", p, assetsPrefix)
	}
	return nil
}

// IsAgentEditable reports whether the build agent may read and rewrite a path.
// Same relationship to ValidateAgentEditPath that IsTextAsset has to
// ValidateTextPath: what a surface lists is exactly what it can edit.
func IsAgentEditable(p string) bool {
	return ValidateAgentEditPath(p) == nil
}

// IsTextAsset reports whether a stored path is one an editing tool may read
// and rewrite. Defined as "ValidateTextPath accepts it" so that what a surface
// lists is exactly what it can edit — a listing that advertises a file the
// write gate then refuses is worse than not listing it at all. Binary uploads
// fail the extension check, and the generated app.css, the sidecars,
// functions/ and the reserved _ prefixes are all excluded by the validator.
func IsTextAsset(p string) bool {
	return ValidateTextPath(p) == nil
}

// GrepEligible decides whether a stored path is worth grepping: every path an
// editing tool can rewrite, plus the function handlers, which are editable
// through write_function/edit_function rather than the generic write gate and
// so are excluded by ValidateTextPath. Binary assets and the sidecars are not
// searchable text.
func GrepEligible(path string) bool {
	if strings.HasPrefix(path, functionsPrefix) && strings.HasSuffix(path, ".js") {
		return true
	}
	return IsTextAsset(path)
}

// ContentTypeFor picks the content type to store a text file under. HTML gets
// the charset-tagged type the proxy expects; everything else falls back to the
// stdlib extension table.
//
// The explicit entries are spelled out rather than left to
// mime.TypeByExtension, which answers from the host's /etc/mime.types for
// anything outside Go's small builtin table. The runtime image is bare alpine
// with no mailcap package, so .md and .txt resolve to "" there and would be
// stored — and then served — as application/octet-stream, turning robots.txt
// into a download. Go's builtin table does cover .css/.js/.json/.svg/.xml.
func ContentTypeFor(p string) string {
	ext := strings.ToLower(path.Ext(p))
	if ct, ok := explicitContentTypes[ext]; ok {
		return ct
	}
	if ct := mime.TypeByExtension(ext); ct != "" {
		return ct
	}
	return "application/octet-stream"
}

var explicitContentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".md":   "text/markdown; charset=utf-8",
	".txt":  "text/plain; charset=utf-8",
	".xml":  "application/xml",
	// Not in Go's builtin table; browsers accept JSON here but the registered type is what installability audits look for.
	".webmanifest": "application/manifest+json",
	".wasm":        "application/wasm",
}

// GrepMatch is one literal-substring hit: the file, its 1-indexed line, and a
// length-capped snippet of that line.
type GrepMatch struct {
	Path       string `json:"path"`
	LineNumber int    `json:"line_number"`
	Snippet    string `json:"snippet"`
}

// MatchLines returns every line in content that literally contains pattern, as
// 1-indexed GrepMatch entries with snippets capped to snippetMax bytes. Path
// labels the matches. An empty pattern returns no matches.
func MatchLines(p, content, pattern string, snippetMax int) []GrepMatch {
	if pattern == "" || !strings.Contains(content, pattern) {
		return nil
	}
	var out []GrepMatch
	for i, line := range strings.Split(content, "\n") {
		if !strings.Contains(line, pattern) {
			continue
		}
		out = append(out, GrepMatch{Path: p, LineNumber: i + 1, Snippet: TruncateSnippet(line, snippetMax)})
	}
	return out
}

// TruncateSnippet caps line to limit bytes, appending an ellipsis when it had
// to cut. The cut is on a byte boundary, matching the agent's existing
// snippets.
func TruncateSnippet(line string, limit int) string {
	if len(line) <= limit {
		return line
	}
	return line[:limit] + "…"
}

// Grep result caps, shared by the build agent's grep_files tool and the MCP
// grep_files tool so the two search surfaces return consistent results.
const (
	GrepDefaultMax = 50  // default max matches when the caller doesn't ask
	GrepHardCap    = 200 // absolute ceiling regardless of the caller's request
	GrepSnippetMax = 200 // per-line snippet byte cap
)

// GrepFiles runs a literal substring search across files, reading each via the
// read callback (which returns the content and whether it's present/non-empty).
// It sorts files for deterministic output, skips ineligible paths
// (GrepEligible), clamps maxResults into [1, GrepHardCap] (0 → GrepDefaultMax),
// and accumulates matches up to that cap. Returns the matches, the total number
// of hits found (which may exceed len(matches)), and whether the cap truncated
// the result. Both the agent and MCP grep tools call this so their cap and
// scan semantics can't drift.
func GrepFiles(files []string, read func(path string) (content string, ok bool), pattern string, maxResults int) ([]GrepMatch, int, bool) {
	if maxResults <= 0 {
		maxResults = GrepDefaultMax
	}
	if maxResults > GrepHardCap {
		maxResults = GrepHardCap
	}
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)

	out := make([]GrepMatch, 0, maxResults)
	total := 0
	truncated := false
	for _, f := range sorted {
		if !GrepEligible(f) {
			continue
		}
		content, ok := read(f)
		if !ok || content == "" {
			continue
		}
		for _, m := range MatchLines(f, content, pattern, GrepSnippetMax) {
			total++
			if len(out) < maxResults {
				out = append(out, m)
			} else {
				truncated = true
			}
		}
	}
	return out, total, truncated
}
