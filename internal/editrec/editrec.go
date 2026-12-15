// Package editrec captures per-edit transcripts: every agent tool call plus
// before/after snapshots of any file the agent mutated. Transcripts are
// flushed to S3 at `_edits/{slug}/{timestamp}-{logkey}.json` for forensic
// inspection from the Debug viewer.
//
// The live SSE event stream is ephemeral; once the browser tab closes there's
// no record of what the agent actually did. This package is that durable
// record.
package editrec

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jtarchie/topbanana/internal/compressutil"
	"github.com/jtarchie/topbanana/internal/events"
	"github.com/jtarchie/topbanana/internal/store"
)

// Prefix is the bucket-level prefix transcripts live under. Sits outside any
// user-slug namespace because slugs cannot start with `_` (validateSlug), so
// transcripts can never collide with a real site or be served by the
// subdomain proxy. Defined in the store keyspace registry (store.EditsPrefix)
// so every reserved area lives in one place.
const Prefix = store.EditsPrefix

// SummariesPrefix holds the slim per-run projections written beside each
// transcript. Readers that only need "what was asked, what happened" (the
// workspace run feed, the agent's history block) read these few hundred
// bytes instead of a full transcript carrying the system prompt and every
// file's before/after content — ReadRaw is uncached, so the difference is
// real S3 traffic on every feed load.
const SummariesPrefix = store.EditSummariesPrefix

// RunSummary is the projection: everything the feed and the history block
// render, nothing a /debug forensic read needs.
type RunSummary struct {
	Slug         string    `json:"slug"`
	LogKey       string    `json:"log_key"`
	StartedAt    time.Time `json:"started_at"`
	Prompt       string    `json:"prompt,omitempty"`
	Status       string    `json:"status,omitempty"`
	Files        []string  `json:"files"`
	FinalMessage string    `json:"final_message,omitempty"`
	SnapshotKey  string    `json:"snapshot_key,omitempty"`
}

// summaryKey mirrors a transcript key into the summaries prefix.
func summaryKey(transcriptKey string) string {
	return SummariesPrefix + strings.TrimPrefix(transcriptKey, Prefix)
}

// ReadSummary fetches the projection for a transcript key. A missing or
// unreadable summary returns ok=false — pre-projection transcripts have
// none, and callers fall back to the full read.
func ReadSummary(ctx context.Context, st *store.Store, transcriptKey string) (RunSummary, bool) {
	obj, err := st.ReadRaw(ctx, summaryKey(transcriptKey))
	if err != nil || obj == nil || obj.Content == "" {
		return RunSummary{}, false
	}
	var sum RunSummary
	err = json.Unmarshal([]byte(obj.Content), &sum)
	if err != nil {
		return RunSummary{}, false
	}
	return sum, true
}

const contentType = "application/json"

const (
	// MaxContentBytes caps each before/after content blob captured per file
	// mutation. A 256 KiB site cap × many ops would otherwise blow the
	// transcript JSON well past the per-edit budget; for anything bigger,
	// store head + tail plus sha256 + size only.
	MaxContentBytes = 64 * 1024
	// MaxTranscriptBytes is the hard upper bound on the marshaled transcript.
	// Anything larger is dropped with a warning rather than written, so a
	// runaway agent loop can't bloat the bucket.
	MaxTranscriptBytes = 1 << 20
)

// mutators is the set of tools the recorder snapshots before/after content
// for. All other tools (read_file, list_files, grep_files, list_assets,
// read_attachment, fetch_reference, list_functions, read_function) are
// recorded in the tool-call timeline but don't produce file-change entries.
var mutators = map[string]bool{
	"write_file":      true,
	"edit_file":       true,
	"replace_lines":   true,
	"insert_at_line":  true,
	"write_function":  true,
	"edit_function":   true,
	"delete_function": true,
}

// Transcript is the on-disk JSON shape. Versioned implicitly by additive,
// optional fields — older transcripts deserialize fine.
//
// Model + ReasoningEffort capture which LLM config produced this run.
// Useful when comparing two transcripts for "why did this build come out
// different from the last one?" — was it the model, the reasoning level,
// or something else entirely?
type Transcript struct {
	Slug            string    `json:"slug"`
	LogKey          string    `json:"log_key"`
	StartedAt       time.Time `json:"started_at"`
	FinishedAt      time.Time `json:"finished_at,omitempty"`
	Model           string    `json:"model,omitempty"`
	ReasoningEffort string    `json:"reasoning_effort,omitempty"`
	Template        string    `json:"template,omitempty"`
	UserPrompt      string    `json:"user_prompt,omitempty"`
	Page            string    `json:"page,omitempty"`
	// SystemPrompt is the assembled instruction (system prompt + functions
	// addendum + template addendum + skeleton/examples notices + build context)
	// the LLM saw on this run. Captured at recorder-creation time and stable
	// across lint-fix retries, since the inputs (template, attachments, build
	// context) don't change mid-build.
	SystemPrompt string `json:"system_prompt,omitempty"`
	// SelectionLen is retained on the struct (with omitempty) for backward
	// compatibility with transcripts written before the selection-edit feature
	// was retired. Nothing in the codebase sets it anymore; readers can still
	// surface it on old transcripts.
	SelectionLen int    `json:"selection_len,omitempty"`
	FinalStatus  string `json:"final_status,omitempty"`
	Error        string `json:"error,omitempty"`
	// FinalMessages holds the closing text of each agent pass that fed this
	// run (author, lint-fix retries, polish), in order. When a run completes
	// with zero FileChanges, this is the only record of why — the model's
	// final message is where it says what it did instead of editing.
	FinalMessages []string `json:"final_messages,omitempty"`
	// SnapshotKey names the pre-run snapshot taken at this run's start — the
	// exact state one-click Undo restores. Recorded by identity rather than
	// recovered by "newest snapshot" recency, which desyncs the moment a
	// newer run starts or an unrelated snapshot lands in between.
	SnapshotKey string       `json:"snapshot_key,omitempty"`
	Usage       Usage        `json:"usage,omitempty"`
	ToolCalls   []ToolCall   `json:"tool_calls"`
	FileChanges []FileChange `json:"file_changes"`
}

// Usage is the per-run token tally summed across every agent turn that fed
// this transcript — the initial author run plus any lint-fix retries. Mirrors
// agent.Usage as a stable on-disk shape (editrec is a persistence package and
// deliberately does not import the agent runtime). Cached vs Prompt is the
// signal that tells whether the cache-stable instruction prefix is being
// reused across builds.
type Usage struct {
	Prompt     int64 `json:"prompt_tokens,omitempty"`
	Cached     int64 `json:"cached_tokens,omitempty"`
	Candidates int64 `json:"candidates_tokens,omitempty"`
	Thoughts   int64 `json:"thoughts_tokens,omitempty"`
	ToolUse    int64 `json:"tool_use_tokens,omitempty"`
	Total      int64 `json:"total_tokens,omitempty"`
	Responses  int   `json:"responses,omitempty"`
}

// ToolCall is one start/done/error event in the agent run.
type ToolCall struct {
	Timestamp time.Time `json:"ts"`
	Tool      string    `json:"tool"`
	Phase     string    `json:"phase"`
	Path      string    `json:"path,omitempty"`
	Message   string    `json:"message,omitempty"`
}

// FileChange is one before/after pair for a single mutator invocation. Two
// calls to write_file on the same path produce two FileChange entries so the
// timeline preserves intermediate states (helpful when an agent loops).
type FileChange struct {
	Index           int    `json:"index"`
	ToolCallIndex   int    `json:"tool_call_index"`
	Tool            string `json:"tool"`
	Path            string `json:"path"`
	BeforeSize      int    `json:"before_size"`
	BeforeSHA256    string `json:"before_sha256,omitempty"`
	BeforeContent   string `json:"before_content,omitempty"`
	BeforeTruncated bool   `json:"before_truncated,omitempty"`
	AfterSize       int    `json:"after_size"`
	AfterSHA256     string `json:"after_sha256,omitempty"`
	AfterContent    string `json:"after_content,omitempty"`
	AfterTruncated  bool   `json:"after_truncated,omitempty"`
}

// Recorder accumulates a Transcript across one agent run. Wrap exposes a
// single emit callback that's safe to call from the runner's tool callbacks;
// internal state is mutex-guarded so parallel tool calls can't corrupt the
// transcript.
//
// pendingIdx is a per-path FIFO queue, not a single index. ADK dispatches
// each function call in its own goroutine and both OpenAI and Anthropic
// batch tool calls by default, so two edits to the same page are routinely
// in flight at once. Keyed by path alone, the second start overwrote the
// first, the first done consumed the survivor, and the second done found
// nothing and recorded nothing — two real edits collapsed into one
// FileChange pairing one call's before with another call's after. The queue
// keeps one slot per in-flight call so every edit lands in the transcript.
//
// ponytail: pairing is still positional, not by identity — with staggered
// completions a before can pair with the wrong call's after. Correct fix is
// a call id on events.Event, threaded from the tool closures; that touches
// every emitter, so it waits for a reason beyond transcript fidelity.
type Recorder struct {
	mu             sync.Mutex
	transcript     Transcript
	pendingBefores []pendingBefore
	pendingIdx     map[string][]int // path -> FIFO of indexes into pendingBefores
}

type pendingBefore struct {
	tool      string
	path      string
	content   string
	toolStart int
}

// New starts a recorder for one agent run.
func New(slug, logKey, userPrompt, page string) *Recorder {
	return &Recorder{
		transcript: Transcript{
			Slug:        slug,
			LogKey:      logKey,
			StartedAt:   time.Now().UTC(),
			UserPrompt:  userPrompt,
			Page:        page,
			ToolCalls:   []ToolCall{},
			FileChanges: []FileChange{},
		},
		pendingIdx: map[string][]int{},
	}
}

// SetModel stamps the recorder with the LLM model string and reasoning
// effort the run used. Separate from New so existing call sites (and the
// tests that don't care about the model) keep their current signature,
// and so the caller can attach the model info even when it isn't known
// at construction time.
func (r *Recorder) SetModel(model, reasoningEffort string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript.Model = model
	r.transcript.ReasoningEffort = reasoningEffort
}

// SetTemplate stamps the recorder with the site-template id this run used
// (e.g. "landing-page"). Separate from New so non-template callers and tests
// keep their signature, matching the SetModel pattern.
func (r *Recorder) SetTemplate(template string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript.Template = template
}

// SetSnapshotKey records the pre-run snapshot this run's Undo restores.
// Nil-safe like every setter — recording may be disabled.
func (r *Recorder) SetSnapshotKey(key string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript.SnapshotKey = key
}

// SetSystemPrompt stamps the recorder with the rendered system prompt — the
// full instruction string passed to llmagent.Config.Instruction. Stable for
// the whole build (template/attachments/build-context don't change across
// lint retries), so callers stamp it once when constructing the recorder.
func (r *Recorder) SetSystemPrompt(prompt string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript.SystemPrompt = prompt
}

// AddUsage folds one agent run's token tally into the transcript total. Called
// once per run (author plus each lint-fix retry), so the recorded figure is
// the full cost of producing the site, not just the last turn.
func (r *Recorder) AddUsage(u Usage) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript.Usage.Prompt += u.Prompt
	r.transcript.Usage.Cached += u.Cached
	r.transcript.Usage.Candidates += u.Candidates
	r.transcript.Usage.Thoughts += u.Thoughts
	r.transcript.Usage.ToolUse += u.ToolUse
	r.transcript.Usage.Total += u.Total
	r.transcript.Usage.Responses += u.Responses
}

// RecordEdit writes a single-change transcript for a direct (non-agent) file
// mutation — the MCP edit tools, which write to the store directly rather than
// driving the build agent. before/after are the file contents around the edit
// (before=="" for a create, after=="" for a delete), captured by the caller so
// no extra store reads happen here. Best-effort: a failed write is logged and
// swallowed by Finish, so recording never fails the edit that produced it.
func RecordEdit(ctx context.Context, st *store.Store, slug, logKey, tool, path, before, after string) {
	if st == nil {
		return
	}
	r := New(slug, logKey, "", path)
	r.transcript.ToolCalls = append(r.transcript.ToolCalls, ToolCall{
		Timestamp: time.Now().UTC(),
		Tool:      tool,
		Phase:     events.PhaseDone,
		Path:      path,
	})
	r.appendChange(pendingBefore{tool: tool, path: path, content: before}, after, 0)
	r.Finish(ctx, st, events.StatusCompleted, nil)
}

// Wrap returns an emit callback that records each event into the transcript
// (reading before/after content for mutator tools) and forwards every event
// to downstream. ctx and st are captured for the duration of the run; cancel
// the parent context to stop store reads.
func (r *Recorder) Wrap(ctx context.Context, st *store.Store, slug string, downstream func(events.Event)) func(events.Event) {
	return func(ev events.Event) {
		r.observe(ctx, st, slug, ev)
		if downstream != nil {
			downstream(ev)
		}
	}
}

func (r *Recorder) observe(ctx context.Context, st *store.Store, slug string, ev events.Event) {
	if ev.Type == events.TypeAgentText {
		text, _ := truncate(ev.Message)
		r.mu.Lock()
		r.transcript.FinalMessages = append(r.transcript.FinalMessages, text)
		r.mu.Unlock()
		return
	}
	if ev.Type != events.TypeTool {
		return
	}

	r.mu.Lock()
	tc := ToolCall{
		Timestamp: time.Now().UTC(),
		Tool:      ev.Tool,
		Phase:     ev.Phase,
		Path:      ev.Path,
		Message:   ev.Message,
	}
	r.transcript.ToolCalls = append(r.transcript.ToolCalls, tc)
	toolIdx := len(r.transcript.ToolCalls) - 1
	r.mu.Unlock()

	if !mutators[ev.Tool] || ev.Path == "" {
		return
	}

	switch ev.Phase {
	case events.PhaseStart:
		before := readContent(ctx, st, slug, ev.Path)
		r.mu.Lock()
		idx := len(r.pendingBefores)
		r.pendingBefores = append(r.pendingBefores, pendingBefore{
			tool:      ev.Tool,
			path:      ev.Path,
			content:   before,
			toolStart: toolIdx,
		})
		r.pendingIdx[ev.Path] = append(r.pendingIdx[ev.Path], idx)
		r.mu.Unlock()
	case events.PhaseDone:
		r.mu.Lock()
		idx, ok := r.popPending(ev.Path)
		if !ok {
			r.mu.Unlock()
			return
		}
		pre := r.pendingBefores[idx]
		r.mu.Unlock()

		after := readContent(ctx, st, slug, ev.Path)

		r.mu.Lock()
		r.appendChange(pre, after, toolIdx)
		r.mu.Unlock()
	case events.PhaseError:
		// Drop one queued slot, not the whole path: a concurrent sibling
		// edit to the same file may still be in flight and must keep its
		// before-content.
		r.mu.Lock()
		r.popPending(ev.Path)
		r.mu.Unlock()
	}
}

// popPending removes and returns the oldest queued pendingBefores index for
// path. Must be called with r.mu held. Reports false when nothing is queued,
// which happens whenever a done/error arrives without a matching start (a
// tool that emits only a terminal phase).
func (r *Recorder) popPending(path string) (int, bool) {
	queue := r.pendingIdx[path]
	if len(queue) == 0 {
		return 0, false
	}
	idx := queue[0]
	if len(queue) == 1 {
		delete(r.pendingIdx, path)
	} else {
		r.pendingIdx[path] = queue[1:]
	}
	return idx, true
}

func readContent(ctx context.Context, st *store.Store, slug, p string) string {
	obj, err := st.Read(ctx, slug, p)
	if err != nil {
		slog.Warn("editrec.read_failed", "slug", slug, "path", p, "err", err)
		return ""
	}
	if obj == nil {
		return ""
	}
	return obj.Content
}

// appendChange must be called with r.mu held.
func (r *Recorder) appendChange(pre pendingBefore, afterContent string, doneIdx int) {
	fc := FileChange{
		Index:         len(r.transcript.FileChanges),
		ToolCallIndex: doneIdx,
		Tool:          pre.tool,
		Path:          pre.path,
	}
	fc.BeforeSize = len(pre.content)
	if fc.BeforeSize > 0 {
		h := sha256.Sum256([]byte(pre.content))
		fc.BeforeSHA256 = hex.EncodeToString(h[:])
		fc.BeforeContent, fc.BeforeTruncated = truncate(pre.content)
	}
	fc.AfterSize = len(afterContent)
	if fc.AfterSize > 0 {
		h := sha256.Sum256([]byte(afterContent))
		fc.AfterSHA256 = hex.EncodeToString(h[:])
		fc.AfterContent, fc.AfterTruncated = truncate(afterContent)
	}
	r.transcript.FileChanges = append(r.transcript.FileChanges, fc)
}

// truncate returns at most MaxContentBytes by keeping a head and tail slice
// joined by a marker. Used when capturing very large files so the transcript
// stays bounded.
func truncate(s string) (string, bool) {
	if len(s) <= MaxContentBytes {
		return s, false
	}
	head := MaxContentBytes / 2
	tail := MaxContentBytes - head
	dropped := len(s) - MaxContentBytes
	var b strings.Builder
	b.Grow(MaxContentBytes + 64)
	b.WriteString(s[:head])
	fmt.Fprintf(&b, "\n\n... [truncated %d bytes] ...\n\n", dropped)
	b.WriteString(s[len(s)-tail:])
	return b.String(), true
}

// Finish marshals the transcript and writes it to S3. Best-effort: marshal
// or write failures are logged and swallowed — losing a transcript must not
// fail the build that produced it.
func (r *Recorder) Finish(ctx context.Context, st *store.Store, finalStatus string, finalErr error) {
	if r == nil || st == nil {
		return
	}
	r.mu.Lock()
	r.transcript.FinishedAt = time.Now().UTC()
	r.transcript.FinalStatus = finalStatus
	if finalErr != nil {
		r.transcript.Error = finalErr.Error()
	}
	slug := r.transcript.Slug
	logKey := r.transcript.LogKey
	startedAt := r.transcript.StartedAt
	body, err := json.Marshal(r.transcript)
	toolCount := len(r.transcript.ToolCalls)
	changeCount := len(r.transcript.FileChanges)
	sum := RunSummary{
		Slug:        slug,
		LogKey:      logKey,
		StartedAt:   startedAt,
		Prompt:      r.transcript.UserPrompt,
		Status:      finalStatus,
		Files:       ChangedPaths(r.transcript),
		SnapshotKey: r.transcript.SnapshotKey,
	}
	if n := len(r.transcript.FinalMessages); n > 0 {
		sum.FinalMessage = r.transcript.FinalMessages[n-1]
	}
	r.mu.Unlock()

	if err != nil {
		slog.Warn("editrec.marshal_failed", "slug", slug, "err", err)
		return
	}
	if len(body) > MaxTranscriptBytes {
		slog.Warn("editrec.too_large", "slug", slug, "bytes", len(body), "cap", MaxTranscriptBytes)
		return
	}
	// zstd the body before storing. Transcripts are write-once and JSON
	// (repeated keys, ASCII content snippets) compresses ~5-10x, which is the
	// dominant fraction of `_edits/` on the /system Storage breakdown. Read
	// sniffs zstd magic so pre-compression transcripts still load.
	stored, err := compressutil.Compress(body)
	if err != nil {
		slog.Warn("editrec.zstd_failed", "slug", slug, "err", err)
		return
	}
	key := Key(slug, startedAt, logKey)
	err = st.WriteRaw(ctx, key, string(stored), contentType, nil)
	if err != nil {
		slog.Warn("editrec.write_failed", "slug", slug, "key", key, "err", err)
		return
	}
	// The slim projection rides alongside, best-effort like everything here:
	// a missing summary just costs its readers a full-transcript fallback.
	sumBody, sumErr := json.Marshal(sum)
	if sumErr == nil {
		sumErr = st.WriteRaw(ctx, summaryKey(key), string(sumBody), contentType, nil)
	}
	if sumErr != nil {
		slog.Warn("editrec.summary_write_failed", "slug", slug, "key", key, "err", sumErr)
	}
	slog.Info("editrec.write", "slug", slug, "key", key, "tool_calls", toolCount, "file_changes", changeCount, "bytes", len(body), "stored_bytes", len(stored))
}

// keyTimeLayout is the timestamp segment of a transcript key. Nanosecond
// precision so rapid same-second edits (the MCP edit tools fire several per
// second, with no per-slug serialization) get distinct keys instead of
// silently overwriting one another. Contains no '-', so the {ts}-{logkey}
// split in parseKey is unaffected, and it sorts lexicographically.
const keyTimeLayout = "20060102T150405.000000000Z"

// keyTimeLayoutLegacy is the original second-resolution layout. parseKey still
// accepts it so transcripts written before the precision bump keep listing.
const keyTimeLayoutLegacy = "20060102T150405Z"

// Key returns the bucket key for a transcript with the given timestamp +
// log_key. The compact RFC3339 basic form sorts lexicographically.
func Key(slug string, startedAt time.Time, logKey string) string {
	return fmt.Sprintf("%s%s/%s-%s.json", Prefix, slug, startedAt.UTC().Format(keyTimeLayout), logKey)
}

// Summary projects the run's verdict out of a live recorder: the distinct
// paths actually changed so far, and the last final message. Nil-safe (a
// Service with recording disabled has no recorder), so callers can emit a
// result event unconditionally.
func (r *Recorder) Summary() (files []string, finalMessage string) {
	if r == nil {
		return nil, ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.transcript.FinalMessages); n > 0 {
		finalMessage = r.transcript.FinalMessages[n-1]
	}
	return ChangedPaths(r.transcript), finalMessage
}

// ChangedPaths returns the distinct paths a run actually changed — skipping
// no-op mutations — in first-changed order. The single definition of "this
// run changed that file": the edit-history block (which sorts and caps on
// top) and the MCP run_edit result both project through it.
func ChangedPaths(tr Transcript) []string {
	seen := make(map[string]bool, len(tr.FileChanges))
	paths := []string{}
	for _, fc := range tr.FileChanges {
		if fc.Path == "" || seen[fc.Path] || fc.BeforeSHA256 == fc.AfterSHA256 {
			continue
		}
		seen[fc.Path] = true
		paths = append(paths, fc.Path)
	}
	return paths
}

// Listing is the row data returned by List — just enough to render the
// transcripts table without paying for a full transcript Read per row.
type Listing struct {
	Key       string
	Timestamp time.Time
	LogKey    string
}

// List returns every transcript key for a slug, newest first.
func List(ctx context.Context, st *store.Store, slug string) ([]Listing, error) {
	if slug == "" {
		return nil, errors.New("editrec: slug is empty")
	}
	keys, err := st.ListPrefix(ctx, Prefix+slug+"/")
	if err != nil {
		return nil, fmt.Errorf("list transcripts %s: %w", slug, err)
	}
	out := make([]Listing, 0, len(keys))
	for _, k := range keys {
		ts, logKey := parseKey(k)
		out = append(out, Listing{Key: k, Timestamp: ts, LogKey: logKey})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Timestamp.After(out[j].Timestamp) })
	return out, nil
}

// Read fetches and decodes a single transcript by its full bucket key.
// Returns an empty Transcript (no error) for a missing key so the viewer
// can render a clean "not found" state.
func Read(ctx context.Context, st *store.Store, key string) (Transcript, error) {
	obj, err := st.ReadRaw(ctx, key)
	if err != nil {
		return Transcript{}, fmt.Errorf("read transcript %s: %w", key, err)
	}
	if obj == nil || obj.Content == "" {
		return Transcript{}, nil
	}
	payload, err := compressutil.MaybeDecompress([]byte(obj.Content), MaxTranscriptBytes)
	if err != nil {
		return Transcript{}, fmt.Errorf("decode transcript %s: %w", key, err)
	}
	var t Transcript
	err = json.Unmarshal(payload, &t)
	if err != nil {
		return Transcript{}, fmt.Errorf("decode transcript %s: %w", key, err)
	}
	return t, nil
}

// Delete removes a transcript by full bucket key. Caller is responsible for
// ensuring the key belongs to the slug they're acting on.
func Delete(ctx context.Context, st *store.Store, key string) error {
	if !strings.HasPrefix(key, Prefix) {
		return fmt.Errorf("editrec: refusing to delete non-transcript key %q", key)
	}
	err := st.DeleteRaw(ctx, key)
	if err != nil {
		return fmt.Errorf("delete transcript %s: %w", key, err)
	}
	_ = st.DeleteRaw(ctx, summaryKey(key)) // best-effort, same as Trim
	return nil
}

// DeleteSite sweeps both prefixes, because summaries outlive transcripts a failed Trim missed and a reused slug must inherit neither.
func DeleteSite(ctx context.Context, st *store.Store, slug string) error {
	for _, prefix := range []string{Prefix + slug + "/", SummariesPrefix + slug + "/"} {
		keys, err := st.ListPrefix(ctx, prefix)
		if err != nil {
			return fmt.Errorf("list %s: %w", prefix, err)
		}
		for _, k := range keys {
			err = st.DeleteRaw(ctx, k)
			if err != nil {
				return fmt.Errorf("delete %s: %w", k, err)
			}
		}
	}
	return nil
}

// Trim deletes the oldest transcripts beyond `keep`. Best-effort logging on
// individual failures; mirrors snapshot.trim semantics.
func Trim(ctx context.Context, st *store.Store, slug string, keep int) {
	if keep <= 0 {
		return
	}
	rows, err := List(ctx, st, slug)
	if err != nil {
		slog.Warn("editrec.trim_list_failed", "slug", slug, "err", err)
		return
	}
	if len(rows) <= keep {
		return
	}
	for _, victim := range rows[keep:] {
		err := st.DeleteRaw(ctx, victim.Key)
		if err != nil {
			slog.Warn("editrec.trim_delete_failed", "slug", slug, "key", victim.Key, "err", err)
			continue
		}
		// The summary lives and dies with its transcript. Best-effort: an
		// orphaned summary is a few hundred stale bytes, not a correctness
		// problem, since readers list transcripts and only then ask for it.
		_ = st.DeleteRaw(ctx, summaryKey(victim.Key))
		slog.Info("editrec.trim", "slug", slug, "key", victim.Key)
	}
}

// parseKey extracts the started_at timestamp and log_key from a transcript
// bucket key. Best-effort: an unparseable key returns zero time so it still
// shows up in listings but sinks to the bottom.
func parseKey(key string) (time.Time, string) {
	base := path.Base(key)
	name := strings.TrimSuffix(base, ".json")
	// Format: {ts}-{logkey}
	idx := strings.IndexByte(name, '-')
	if idx <= 0 {
		return time.Time{}, name
	}
	// Newer keys carry a nanosecond timestamp; older ones are second-resolution.
	ts, err := time.Parse(keyTimeLayout, name[:idx])
	if err != nil {
		ts, err = time.Parse(keyTimeLayoutLegacy, name[:idx])
	}
	if err != nil {
		return time.Time{}, name[idx+1:]
	}
	return ts, name[idx+1:]
}
