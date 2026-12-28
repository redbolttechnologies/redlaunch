package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"redlaunch/internal/application"
	"redlaunch/internal/native/job"
	"redlaunch/internal/native/update"
	"redlaunch/internal/version"
)

// Updater replaces the panel's own program.
type Updater interface {
	Check(context.Context) (update.Status, error)
	Start(version string) error
	Progress() (update.Progress, bool, error)
}

func (h *Handler) checkUpdate(w http.ResponseWriter, r *http.Request) {
	data := page{Version: version.Current(), CSRFToken: h.sessions.CSRFToken(w, r)}
	status, err := h.updater.Check(r.Context())
	if err != nil {
		h.logger.Warn("check for updates", "error", err)
		data.UpdateError = updateError(err)
	} else {
		data.Release = &status
	}
	h.write(w, http.StatusOK, "settings-update", data)
}

func (h *Handler) startUpdate(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	if err := h.updater.Start(r.PostForm.Get("version")); err != nil && !errors.Is(err, update.ErrRunning) {
		domain, domainErr := h.proxy.Domain(r.Context())
		if domainErr != nil {
			h.fail(w, "read panel domain", domainErr)
			return
		}
		h.writeSettings(w, r, http.StatusBadRequest, page{Domain: domain, UpdateError: updateError(err)})
		return
	}
	http.Redirect(w, r, "/settings/update", http.StatusSeeOther)
}

func (h *Handler) updateProgressPage(w http.ResponseWriter, r *http.Request) {
	progress, err := h.updateProgress()
	if err != nil {
		h.fail(w, "read update progress", err)
		return
	}
	if progress == nil {
		http.Redirect(w, r, "/settings", http.StatusSeeOther)
		return
	}
	domain, err := h.proxy.Domain(r.Context())
	if err != nil {
		h.fail(w, "read panel domain", err)
		return
	}
	h.writeSettings(w, r, http.StatusOK, page{Domain: domain, Progress: progress})
}

func (h *Handler) updateStatus(w http.ResponseWriter, r *http.Request) {
	progress, err := h.updateProgress()
	if err != nil {
		h.fail(w, "read update progress", err)
		return
	}
	if progress == nil {
		http.NotFound(w, r)
		return
	}
	h.write(w, http.StatusOK, "progress", progress)
}

func (h *Handler) updateProgress() (*progress, error) {
	current, ok, err := h.updater.Progress()
	if err != nil || !ok {
		return nil, err
	}
	download, install := "active", "remaining"
	if current.Downloaded {
		download, install = "complete", "active"
	}
	result := &progress{
		State: "running", Title: "Updating to " + current.To,
		RetryMessage: "The panel is restarting. This page reconnects automatically.",
		Content:      ".settings-page", CloseURL: "/settings", StatusURL: "/settings/update/status",
	}
	switch current.State {
	case "running":
	case "complete":
		result.State, result.Title, install = "complete", "Updated to "+current.To, "complete"
	default:
		result.State, result.Title = "failed", "Update failed"
		result.Error = current.Reason
		switch {
		case !current.Downloaded:
			download = "failed"
			result.ErrorTitle = fmt.Sprintf("Nothing was changed. The panel still runs %s.", current.From)
		case current.State == "rolled_back":
			install = "failed"
			result.ErrorTitle = fmt.Sprintf("%s did not start, so %s was restored.", current.To, current.From)
		default:
			install = "failed"
			result.ErrorTitle = fmt.Sprintf("%s did not start, and restoring %s also failed.", current.To, current.From)
		}
	}
	result.Stages = []job.Stage{
		{Label: "Download and verify the release", State: download},
		{Label: "Restart with the new version", State: install},
	}
	return result, nil
}

func updateError(err error) string {
	switch {
	case errors.Is(err, update.ErrDevelopmentBuild):
		return "Development builds cannot be updated."
	case errors.Is(err, application.ErrReleaseIncompatible):
		return "This release cannot be installed from the panel. Follow its release notes."
	default:
		return "Release information is unavailable. Try again later."
	}
}
