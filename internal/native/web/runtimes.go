package web

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"redlaunch/internal/native/job"
	"redlaunch/internal/native/runtimes"
)

// Runtimes installs and tracks language runtimes.
type Runtimes interface {
	List(context.Context) ([]runtimes.Overview, error)
	Check(context.Context) error
	Install(ctx context.Context, runtime, line string) error
	RollBack(ctx context.Context, runtime, line string) error
	SetDefault(ctx context.Context, runtime, line string) error
	ClearDefault(ctx context.Context, runtime, line string) error
	Remove(ctx context.Context, runtime, line string) error
	Progress() (job.Progress, bool)
}

// runtimeRemoval is the version whose removal has to be confirmed.
type runtimeRemoval struct {
	Runtime string
	Name    string
	Line    string
	Default bool
}

// runtimeUsers describes the applications that use a version.
type runtimeUsers struct {
	Names []string
	// Outdated means a running application still uses the earlier build.
	Outdated bool
}

var runtimeNotices = map[string]string{
	"checked":   "The release information is up to date.",
	"rollback":  "The previous build is active again. Restart applications that still use the other build.",
	"default":   "The default version was changed. Sign in to the shell again if a command is not found.",
	"removed":   "The version was removed.",
	"restarted": "The applications were restarted.",
}

func (h *Handler) runtimesPage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	h.writeRuntimes(w, r, http.StatusOK, page{Notice: runtimeNotices[query.Get("done")]}, query.Get("remove"), query.Get("line"))
}

func (h *Handler) checkRuntimes(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	if err := h.runtimes.Check(r.Context()); err != nil {
		h.logger.Warn("check runtime releases", "error", err)
		h.writeRuntimes(w, r, http.StatusOK, page{Error: "Some release information could not be read. The previous information is still shown."}, "", "")
		return
	}
	http.Redirect(w, r, "/runtimes?done=checked", http.StatusSeeOther)
}

func (h *Handler) installRuntime(w http.ResponseWriter, r *http.Request) {
	h.changeRuntime(w, r, h.runtimes.Install, "/runtimes/progress")
}

func (h *Handler) rollBackRuntime(w http.ResponseWriter, r *http.Request) {
	h.changeRuntime(w, r, h.runtimes.RollBack, "/runtimes?done=rollback")
}

func (h *Handler) setDefaultRuntime(w http.ResponseWriter, r *http.Request) {
	h.changeRuntime(w, r, h.runtimes.SetDefault, "/runtimes?done=default")
}

func (h *Handler) clearDefaultRuntime(w http.ResponseWriter, r *http.Request) {
	h.changeRuntime(w, r, h.runtimes.ClearDefault, "/runtimes?done=default")
}

func (h *Handler) removeRuntime(w http.ResponseWriter, r *http.Request) {
	h.changeRuntime(w, r, h.runtimes.Remove, "/runtimes?done=removed")
}

func (h *Handler) changeRuntime(w http.ResponseWriter, r *http.Request, change func(ctx context.Context, runtime, line string) error, next string) {
	if !h.validForm(w, r) {
		return
	}
	err := change(r.Context(), r.PostForm.Get("runtime"), r.PostForm.Get("line"))
	if err == nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	status, message := h.runtimeError(err)
	h.writeRuntimes(w, r, status, page{Error: message}, "", "")
}

func (h *Handler) runtimeError(err error) (int, string) {
	status, message := http.StatusBadRequest, ""
	var exists *runtimes.CommandExistsError
	var inUse *runtimes.InUseError
	switch {
	case errors.Is(err, job.ErrRunning):
		status, message = http.StatusConflict, "Another runtime change is running. Try again when it has finished."
	case errors.Is(err, runtimes.ErrUnknown):
		message = "This version is not available. Check for updates and try again."
	case errors.Is(err, runtimes.ErrNotInstalled):
		message = "This version is not installed anymore."
	case errors.Is(err, runtimes.ErrUpToDate):
		message = "The newest build is already installed."
	case errors.Is(err, runtimes.ErrNoPrevious):
		message = "No previous build is available."
	case errors.As(err, &exists):
		message = "The default was not changed, because " + exists.Path + " already exists and was not created by Redlaunch Native."
	case errors.As(err, &inUse):
		status, message = http.StatusConflict, "The version was not removed, because applications use it: "+strings.Join(inUse.Applications, ", ")+". Select another version for them first."
	default:
		h.logger.Error("change runtime", "error", err)
		status, message = http.StatusInternalServerError, "The change failed. Check the panel log."
	}
	return status, message
}

func (h *Handler) runtimeProgressPage(w http.ResponseWriter, r *http.Request) {
	progress := h.runtimeProgress()
	if progress == nil {
		http.Redirect(w, r, "/runtimes", http.StatusSeeOther)
		return
	}
	h.writeRuntimes(w, r, http.StatusOK, page{Progress: progress}, "", "")
}

func (h *Handler) runtimeStatus(w http.ResponseWriter, r *http.Request) {
	progress := h.runtimeProgress()
	if progress == nil {
		http.NotFound(w, r)
		return
	}
	h.write(w, http.StatusOK, "progress", progress)
}

func (h *Handler) runtimeProgress() *progress {
	current, ok := h.runtimes.Progress()
	if !ok {
		return nil
	}
	result := &progress{
		State: current.State, Title: current.Title, Stages: current.Stages,
		RetryMessage: "The browser could not refresh the progress.",
		Content:      ".runtimes-page", CloseURL: "/runtimes", StatusURL: "/runtimes/progress/status",
	}
	if current.State == "failed" {
		result.ErrorTitle = "Nothing was changed. Versions that were already installed still work."
		result.Error = current.Err.Error()
	}
	return result
}

func (h *Handler) writeRuntimes(w http.ResponseWriter, r *http.Request, status int, data page, remove, line string) {
	data.Title, data.Active = "Runtimes", "runtimes"
	var err error
	if data.Runtimes, err = h.runtimes.List(r.Context()); err != nil {
		h.fail(w, "list runtimes", err)
		return
	}
	all, err := h.applications.List(r.Context())
	if err != nil {
		h.fail(w, "list applications", err)
		return
	}
	data.RuntimeUsers = map[string]runtimeUsers{}
	for _, a := range all {
		if a.Runtime != "" {
			users := data.RuntimeUsers[a.Runtime+"/"+a.Line]
			users.Names = append(users.Names, a.Name)
			users.Outdated = users.Outdated || a.NeedsRestart
			data.RuntimeUsers[a.Runtime+"/"+a.Line] = users
		}
	}
	for _, runtime := range data.Runtimes {
		for _, installed := range runtime.Installed {
			if runtime.ID == remove && installed.Line == line {
				data.Removal = &runtimeRemoval{Runtime: runtime.ID, Name: runtime.Name, Line: line, Default: installed.Default}
			}
		}
	}
	h.writePage(w, r, status, "runtimes.html", data)
}
