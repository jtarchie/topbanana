package server

import (
	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"

	"github.com/jtarchie/topbanana/internal/portable"
)

// sitesController is the heart of the admin UI: everything you do to a site you
// own. It spans creation (build), the app list, the workspace + manage views,
// the text/theme editors, settings, history, data, files, export/import,
// remix, transfer, and clarify. Handlers live in their topic files
// (workspace.go, manage.go, theme_studio.go, …) but hang off this controller;
// shared helpers (render, startBuild, snapshotBefore, siteURL, the registry,
// …) stay on the embedded *Server.
type sitesController struct{ *Server }

// register mounts the site-management routes. g is the requireUser admin group;
// owns is the per-slug ownership gate applied to every route keyed by :slug.
// build and apps are account-wide (no :slug) so they skip owns.
func (s *sitesController) register(g *echo.Group, owns echo.MiddlewareFunc) {
	// owner is the stricter gate for the three routes a collaborator must not
	// reach — deleting the site, handing it to someone else, and editing who
	// else can work on it. It stacks on top of owns, which has already proven
	// the caller has access at all.
	owner := s.requireSlugOwner

	// Body caps: the larger envelope covers prompt POSTs that also carry
	// multipart markdown attachments; the smaller one bounds plain prompt
	// bodies. Import has its own archive-sized cap.
	promptBodyCap := middleware.BodyLimit(maxPromptBodyBytes)
	promptWithAttachmentsBodyCap := middleware.BodyLimit(maxPromptBodyWithAttachmentsBytes)

	g.POST("/build", s.buildHandler, promptWithAttachmentsBodyCap)
	g.GET("/apps", s.appsHandler)

	g.GET("/workspace/:slug", s.canvasHandler, owns)
	// The canvas shipped at /v2/workspace before it became the workspace.
	// One redirect keeps those bookmarks alive; no ownership gate, since a
	// redirect to a gated URL reveals nothing the gate wouldn't.
	g.GET("/v2/workspace/:slug", s.redirectToWorkspace)
	g.POST("/text/:slug", s.textEditHandler, owns, promptBodyCap)
	g.GET("/overview/:slug", s.overviewHandler, owns)
	g.GET("/manage/:slug", s.manageHandler, owns)
	g.POST("/manage/:slug/links", s.checkLinksHandler, owns)
	g.GET("/inbox/:slug", s.inboxHandler, owns)
	g.GET("/edit/:slug", s.redirectToWorkspace, owns)
	g.POST("/edit/:slug", s.editSubmitHandler, owns, promptWithAttachmentsBodyCap)
	g.POST("/apps/:slug/lint", s.relintHandler, owns)
	g.GET("/edit/:slug/theme", s.redirectToWorkspace, owns)
	g.POST("/edit/:slug/theme", s.themeStudioApplyHandler, owns)
	g.GET("/export/:slug", s.exportHandler, owns)
	g.POST("/import", s.importHandler, middleware.BodyLimit(portable.MaxArchiveBytes+(64*1024)))
	g.DELETE("/files/:slug", s.deleteFileHandler, owns)
	g.PATCH("/files/:slug", s.renameFileHandler, owns)
	g.GET("/settings/:slug", s.redirectToManage, owns)
	g.POST("/settings/:slug", s.settingsSubmitHandler, owns)
	g.DELETE("/apps/:slug", s.settingsDeleteHandler, owns, owner)
	g.POST("/apps/:slug/remix", s.remixHandler, owns)
	g.POST("/apps/:slug/transfer", s.transferAppHandler, owns, owner)
	g.POST("/apps/:slug/collaborators", s.addCollaboratorHandler, owns, owner)
	g.DELETE("/apps/:slug/collaborators", s.removeCollaboratorHandler, owns, owner)
	g.GET("/runs/:slug", s.runsFeedHandler, owns)
	g.GET("/history/:slug", s.redirectToWorkspace, owns)
	g.PUT("/history/:slug", s.historyRestoreHandler, owns)
	g.DELETE("/history/:slug", s.historyDeleteHandler, owns)
	g.GET("/data/:slug", s.dataHandler, owns)
	g.DELETE("/data/:slug", s.deleteSubmissionHandler, owns)
	g.GET("/files/:slug", s.filesHandler, owns)
	g.POST("/clarify/:slug", s.clarifyHandler, owns, promptBodyCap)
}
