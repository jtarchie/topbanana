package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v5"

	"github.com/jtarchie/topbanana/internal/agent"
	"github.com/jtarchie/topbanana/internal/model"
	"github.com/jtarchie/topbanana/internal/snapshot"
	"github.com/jtarchie/topbanana/internal/textedit"
)

// This file owns asset uploads: the shared store-an-image core behind the web
// /upload handler and the MCP upload-ticket handler, content-type sniffing +
// allowlisting, best-effort vision captioning, and safe asset naming.
// Extracted from server.go.

const (
	maxUploadBytes  = 5 << 20 // 5 MiB
	uploadAssetsDir = "assets"
)

// wasmContentType is what browsers require before WebAssembly.instantiateStreaming will compile a response.
const wasmContentType = "application/wasm"

// allowedAssetTypes maps sniffed MIME types to a stable file extension we'll
// store under. Keep this restrictive: images the agent embeds via <img>, plus
// WebAssembly, whose magic number sniffs as reliably as an image's. Text
// assets are admitted separately, by extension (see uploadKind).
var allowedAssetTypes = map[string]string{
	wasmContentType: ".wasm",
	"image/jpeg":    ".jpg",
	"image/png":     ".png",
	"image/gif":     ".gif",
	"image/webp":    ".webp",
	"image/svg+xml": ".svg",
}

type uploadResponse struct {
	Path        string `json:"path"`
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	Size        int    `json:"size"`
	Alt         string `json:"alt,omitempty"`
	Description string `json:"description,omitempty"`
}

// captionTimeout caps how long the upload handler waits on the vision call
// before giving up and storing the asset without metadata. Local models can
// be slow; we'd rather have a usable upload than a hung POST.
const captionTimeout = 90 * time.Second

// storeUploadedAsset is the shared core behind the web /upload handler and the
// MCP upload-ticket handler (mcp_uploads.go). Given the already-read bytes and
// the client's suggested filename, it sniffs + allowlists the content type
// (the extension is forced from the sniff, never trusted), derives a safe
// assets/ path, best-effort captions, snapshots, and writes. Returns an
// echo.HTTPError carrying the right 4xx/5xx status for both callers to surface.
func (s *Server) storeUploadedAsset(ctx context.Context, slug, email, filename string, body []byte) (uploadResponse, error) {
	contentType, ext, ok := uploadKind(filename, body)
	if !ok {
		return uploadResponse{}, echo.NewHTTPError(http.StatusUnsupportedMediaType, fmt.Sprintf("unsupported type %q (allowed: jpeg, png, gif, webp, wasm, and text files named %s)", contentType, textedit.TextAssetExtList()))
	}

	name, err := safeAssetName(filename, ext)
	if err != nil {
		return uploadResponse{}, echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	relPath := uploadAssetsDir + "/" + name

	// Caption synchronously so the UI can show the suggested alt-text right
	// next to the upload, and so the agent's first list_assets call already
	// has the metadata. Failures here are non-fatal — the upload still lands.
	// Images only: a vision model has nothing to say about a script or a wasm module.
	var caption agent.Caption
	if strings.HasPrefix(contentType, "image/") {
		var captionErr error
		caption, captionErr = s.captionUpload(ctx, email, body, contentType)
		if captionErr != nil {
			slog.Warn("upload.caption_failed", "slug", slug, "path", relPath, "err", captionErr)
		}
	}

	metadata := map[string]string{}
	if caption.Alt != "" {
		metadata["alt"] = caption.Alt
	}
	if caption.Description != "" {
		metadata["description"] = caption.Description
	}

	// Access was checked before a client-paced body and a slow caption; a collaborator removed meanwhile must not commit.
	if s.auth != nil {
		_, authErr := s.authorizeSlugOwner(ctx, email, slug)
		if authErr != nil {
			return uploadResponse{}, notFound()
		}
	}

	s.snapshotBefore(ctx, slug, snapshot.ReasonUpload)

	err = s.store.Write(ctx, slug, relPath, string(body), contentType, metadata)
	if err != nil {
		return uploadResponse{}, httpErr(http.StatusInternalServerError, "store asset", err)
	}

	slog.Info("upload.done", "slug", slug, "path", relPath, "type", contentType, "size", len(body), "captioned", caption.Alt != "")
	return uploadResponse{
		Path:        relPath,
		URL:         fmt.Sprintf("http://%s.%s:%s/%s", slug, s.domain, s.port, relPath),
		ContentType: contentType,
		Size:        len(body),
		Alt:         caption.Alt,
		Description: caption.Description,
	}, nil
}

// uploadKind decides what an upload is stored as, or refuses it. Binary types
// are identified by sniffing the bytes and the extension is forced from the
// sniff, never trusted. Text has no magic number, so there the extension is
// the only signal: the same extensions write_file accepts, and only for a body
// that is actually text. That is no wider than write_file itself; the ticket
// exists for text because a bundler's 150 KB script should not have to travel
// as a tool argument. Returns the sniffed type on refusal, for the error.
func uploadKind(filename string, body []byte) (contentType, ext string, ok bool) {
	contentType = strings.SplitN(http.DetectContentType(body), ";", 2)[0]
	if ext, ok = allowedAssetTypes[contentType]; ok {
		return contentType, ext, true
	}
	ext = strings.ToLower(path.Ext(filename))
	if !textedit.IsTextAsset(uploadAssetsDir+"/x"+ext) || !utf8.Valid(body) || bytes.IndexByte(body, 0) >= 0 {
		return contentType, "", false
	}
	return textedit.ContentTypeFor(ext), ext, true
}

// captionUpload runs the vision sub-agent under a bounded deadline so a slow
// or unresponsive model can't hold the upload request open. The returned
// caption is zero-valued on failure; callers must tolerate that.
func (s *Server) captionUpload(ctx context.Context, email string, body []byte, contentType string) (agent.Caption, error) {
	// An admin may pin a user's vision model; the operator default would send their image to a model they were moved off.
	var tiers model.TierMap
	if s.auth != nil {
		u, err := s.auth.Users.LookupCached(ctx, email)
		if err != nil {
			return agent.Caption{}, fmt.Errorf("load uploader: %w", err)
		}
		tiers = s.effectiveTiersFor(u)
	}
	cctx, cancel := context.WithTimeout(ctx, captionTimeout)
	defer cancel()
	// Resolve the vision-tier model through the build service so captioning
	// shares the same per-model client cache and tier-fallback rules as the
	// rest of the app: an empty LLM_VISION_MODEL falls back to the author
	// model (LLM_MODEL), exactly like the editor/utility tiers. A missing
	// factory (tests) or unresolvable tier yields an error, which the caller
	// logs as a warning — the upload still succeeds without alt-text.
	llm, _, err := s.build.LLMForTier(cctx, tiers, model.TierVision)
	if err != nil {
		return agent.Caption{}, fmt.Errorf("resolve vision model: %w", err)
	}
	caption, err := agent.CaptionAsset(cctx, llm, body, contentType)
	if err != nil {
		return caption, fmt.Errorf("caption asset: %w", err)
	}
	return caption, nil
}

// safeAssetName produces a filesystem-safe filename derived from the
// upload's basename, forcing the extension to match the sniffed content
// type. Shares sanitizeStem with attachment names: anything outside
// [a-z0-9_-] collapses to a dash and empty stems become "asset".
func safeAssetName(original, ext string) (string, error) {
	stem := sanitizeStem(strings.TrimSuffix(path.Base(original), path.Ext(original)))
	if len(stem) > 60 {
		stem = strings.Trim(stem[:60], "-")
		if stem == "" {
			stem = "asset"
		}
	}
	return stem + ext, nil
}
