package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
)

// Applications manages services and static sites.
type Applications interface {
	List(context.Context) ([]apps.Overview, error)
	Get(ctx context.Context, name string) (apps.Overview, error)
	Create(ctx context.Context, name, kind string, input apps.Input) (store.Application, error)
	CreateFrom(ctx context.Context, name, kind string, input apps.Input, archive io.Reader) (store.Application, apps.Deployment, error)
	Deploy(ctx context.Context, name string, archive io.Reader) (apps.Deployment, error)
	Update(ctx context.Context, name string, input apps.Input) error
	Delete(ctx context.Context, name string, deleteFiles bool) error
	Restart(ctx context.Context, name string) error
	Stop(ctx context.Context, name string) error
	Environment(ctx context.Context, name string) (apps.Environment, error)
	SetVariable(ctx context.Context, name string, secret bool, original, key, value string) error
	DeleteVariable(ctx context.Context, name string, secret bool, key string) error
	Sandbox(context.Context) (apps.Sandbox, error)
	Logs(ctx context.Context, name string) ([]string, error)
	RedactedLogs(ctx context.Context, name string) ([]string, error)
	WriteLogs(ctx context.Context, name string, output io.Writer) error
	SSHKeys(ctx context.Context, name string) ([]store.SSHKey, error)
	CreateSSHKey(ctx context.Context, name, label string) (apps.NewSSHKey, error)
	RevokeSSHKey(ctx context.Context, name string, id int64) error
	HostKeys() ([]application.SSHHostKey, error)
}

// applicationForm contains the submitted or saved settings.
type applicationForm struct {
	Name string
	Type string
	apps.Input
	// Runtimes are the installed runtimes that can be selected.
	Runtimes []runtimes.Overview
}

// Selected reports whether a runtime version is chosen.
func (f applicationForm) Selected(runtime, line string) bool {
	return f.Runtime == runtime && f.Line == line
}

// applicationPage is the state of the page of one application.
type applicationPage struct {
	apps.Overview
	Tab         string
	Environment apps.Environment
	Dialog      *applicationDialog
	Form        applicationForm
	Routes      []store.Route
	Logs        []string
}

// applicationDialog is the dialog that is open on an application's page.
type applicationDialog struct {
	// Action is "variable", "delete-variable", "route", "delete-route", or
	// "delete".
	Action string
	Route  store.Route
	Secret bool
	// Original is the current name of an edited variable.
	Original, Key, Value string
	Error                string
}

// tabLink and variableLink are the arguments of small partial templates.
type tabLink struct {
	ID, Label string
	Selected  bool
}

type variableLink struct{ Application, Tab, Name string }

var applicationNotices = map[string]string{
	"created":         "The application was created. Upload its files to finish.",
	"saved":           "The settings were saved.",
	"started":         "The application is running.",
	"stopped":         "The application was stopped. It stays stopped after a reboot.",
	"deployed":        "The files were deployed.",
	"deployed-folder": "The files were deployed. The zip contained a single folder, so its contents were placed directly in the application's directory.",
	"variable":        "The environment was changed.",
	"route":           "The domains were changed. Caddy requests a certificate as soon as the DNS record points to this server.",
	"unrouted":        "The domain was removed.",
	"proxy":           "The proxy settings were saved.",
	"deleted":         "The application was deleted.",
	"kept":            "The application was deleted. Its files were kept and belong to root.",
}

func (h *Handler) applicationsPage(w http.ResponseWriter, r *http.Request) {
	h.writeApplications(w, r, http.StatusOK, page{Notice: applicationNotices[r.URL.Query().Get("done")]})
}

func (h *Handler) writeApplications(w http.ResponseWriter, r *http.Request, status int, data page) {
	data.Title, data.Active = "Applications", "applications"
	var err error
	if data.Applications, err = h.applications.List(r.Context()); err != nil {
		h.fail(w, "list applications", err)
		return
	}
	if data.Sandbox, err = h.applications.Sandbox(r.Context()); err != nil {
		h.logger.Error("test the sandbox", "error", err)
		data.Error = "Services cannot be isolated on this server, so new services cannot be created. Check the panel log."
	}
	h.writePage(w, r, status, "applications.html", data)
}

func (h *Handler) newApplication(w http.ResponseWriter, r *http.Request) {
	form := applicationForm{Type: apps.TypeService}
	if r.URL.Query().Get("type") == apps.TypeStatic {
		form.Type = apps.TypeStatic
	}
	h.writeNewApplication(w, r, http.StatusOK, form, "")
}

func (h *Handler) writeNewApplication(w http.ResponseWriter, r *http.Request, status int, form applicationForm, message string) {
	var err error
	if form.Runtimes, err = h.runtimes.List(r.Context()); err != nil {
		h.fail(w, "list runtimes", err)
		return
	}
	h.writePage(w, r, status, "application-new.html", page{Title: "New application", Active: "applications", Error: message, ApplicationForm: form})
}

func (h *Handler) createApplication(w http.ResponseWriter, r *http.Request) {
	archive, ok := h.uploadForm(w, r)
	if !ok {
		return
	}
	form := applicationForm{Name: r.PostForm.Get("name"), Type: r.PostForm.Get("type"), Input: applicationInput(r)}
	if archive != nil {
		h.createDeployed(w, r, form, archive)
		return
	}
	created, err := h.applications.Create(r.Context(), form.Name, form.Type, form.Input)
	if err != nil {
		status, message := h.applicationError(err)
		refuseUpload(w, r, nil, status, message, func() { h.writeNewApplication(w, r, status, form, message) })
		return
	}
	finishUpload(w, r, applicationURL(created.Name, "overview", "created"))
}

func applicationInput(r *http.Request) apps.Input {
	runtime, line, _ := strings.Cut(r.PostForm.Get("runtime"), "/")
	return apps.Input{Command: r.PostForm.Get("command"), Runtime: runtime, Line: line, Fallback: r.PostForm.Get("fallback") == "yes"}
}

func applicationURL(name, tab, done string) string {
	query := url.Values{"tab": {tab}}
	if done != "" {
		query.Set("done", done)
	}
	return "/applications/" + url.PathEscape(name) + "?" + query.Encode()
}

func (h *Handler) applicationPage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	view := applicationPage{Tab: query.Get("tab")}
	secret, key := view.Tab == "secrets", query.Get("name")
	switch query.Get("action") {
	case "route", "delete-route":
		id, _ := strconv.ParseInt(query.Get("id"), 10, 64)
		view.Dialog = &applicationDialog{Action: query.Get("action"), Route: store.Route{ID: id, Path: "/", ServicePath: "/"}}
	case "delete":
		view.Dialog = &applicationDialog{Action: "delete"}
	case "add":
		view.Dialog = &applicationDialog{Action: "variable", Secret: secret}
	case "edit":
		view.Dialog = &applicationDialog{Action: "variable", Secret: secret, Original: key, Key: key}
	case "delete-variable":
		view.Dialog = &applicationDialog{Action: "delete-variable", Secret: secret, Key: key}
	}
	h.writeApplication(w, r, http.StatusOK, page{Notice: applicationNotices[query.Get("done")], Error: deploymentProblems[query.Get("done")], Access: requestedAccess(r)}, view)
}

func (h *Handler) writeApplication(w http.ResponseWriter, r *http.Request, status int, data page, view applicationPage) {
	name := r.PathValue("name")
	var err error
	if view.Overview, err = h.applications.Get(r.Context(), name); errors.Is(err, store.ErrApplicationNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		h.fail(w, "read application", err)
		return
	}
	if view.Environment, err = h.applications.Environment(r.Context(), name); err != nil {
		h.fail(w, "read environment", err)
		return
	}
	if view.Form.Type == "" {
		view.Form = applicationForm{Type: view.Type, Input: apps.Input{Command: view.Command, Runtime: view.Runtime, Line: view.Line, Fallback: view.Fallback}}
	}
	if view.Form.Runtimes, err = h.runtimes.List(r.Context()); err != nil {
		h.fail(w, "list runtimes", err)
		return
	}
	if dialog := view.Dialog; dialog != nil && dialog.Original != "" && dialog.Error == "" && !dialog.Secret {
		for _, variable := range view.Environment.Variables {
			if variable.Name == dialog.Original {
				dialog.Value = variable.Value
			}
		}
	}
	if view.Routes, err = h.proxy.Routes(r.Context(), view.ID); err != nil {
		h.fail(w, "read routes", err)
		return
	}
	if dialog := view.Dialog; dialog != nil && dialog.Route.ID != 0 && dialog.Error == "" {
		position := slices.IndexFunc(view.Routes, func(route store.Route) bool { return route.ID == dialog.Route.ID })
		if position < 0 {
			view.Dialog = nil
		} else {
			dialog.Route = view.Routes[position]
		}
	}
	if data.Access, err = h.loadAccess(r.Context(), data.Access, view.Overview); err != nil {
		h.fail(w, "read SSH keys and API tokens", err)
		return
	}
	tabs := []string{"overview", "domains", "deploy", "settings"}
	if view.Type == apps.TypeService {
		tabs = append(tabs, "variables", "secrets", "logs")
		if view.Logs, err = h.applications.Logs(r.Context(), name); err != nil {
			h.logger.Error("read application logs", "error", err)
			view.Logs = []string{"The logs could not be read. Check the panel log."}
		}
	}
	if !slices.Contains(tabs, view.Tab) {
		view.Tab = "overview"
	}
	data.Title, data.Active, data.Application = view.Name, "applications", &view
	h.writePage(w, r, status, "application.html", data)
}

func (h *Handler) updateApplication(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	input := applicationInput(r)
	if err := h.applications.Update(r.Context(), r.PathValue("name"), input); err != nil {
		status, message := h.applicationError(err)
		current, _ := h.applications.Get(r.Context(), r.PathValue("name"))
		h.writeApplication(w, r, status, page{Error: message}, applicationPage{Tab: "settings", Form: applicationForm{Type: current.Type, Input: input}})
		return
	}
	http.Redirect(w, r, applicationURL(r.PathValue("name"), "settings", "saved"), http.StatusSeeOther)
}

func (h *Handler) restartApplication(w http.ResponseWriter, r *http.Request) {
	h.controlApplication(w, r, h.applications.Restart, "started")
}

func (h *Handler) stopApplication(w http.ResponseWriter, r *http.Request) {
	h.controlApplication(w, r, h.applications.Stop, "stopped")
}

func (h *Handler) controlApplication(w http.ResponseWriter, r *http.Request, change func(context.Context, string) error, done string) {
	if !h.validForm(w, r) {
		return
	}
	if err := change(r.Context(), r.PathValue("name")); err != nil {
		status, message := h.applicationError(err)
		// The logs usually tell why a start failed.
		h.writeApplication(w, r, status, page{Error: message}, applicationPage{Tab: "logs"})
		return
	}
	http.Redirect(w, r, applicationURL(r.PathValue("name"), "overview", done), http.StatusSeeOther)
}

func (h *Handler) deleteApplication(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	deleteFiles := r.PostForm.Get("files") == "delete"
	if err := h.applications.Delete(r.Context(), r.PathValue("name"), deleteFiles); err != nil {
		status, message := h.applicationError(err)
		h.writeApplication(w, r, status, page{Error: message}, applicationPage{Tab: "settings"})
		return
	}
	done := "kept"
	if deleteFiles {
		done = "deleted"
	}
	http.Redirect(w, r, "/applications?done="+done, http.StatusSeeOther)
}

func (h *Handler) setVariable(w http.ResponseWriter, r *http.Request) {
	h.changeVariable(w, r, func(name string, dialog *applicationDialog) error {
		dialog.Action = "variable"
		return h.applications.SetVariable(r.Context(), name, dialog.Secret, dialog.Original, dialog.Key, dialog.Value)
	})
}

func (h *Handler) deleteVariable(w http.ResponseWriter, r *http.Request) {
	h.changeVariable(w, r, func(name string, dialog *applicationDialog) error {
		dialog.Action = "delete-variable"
		return h.applications.DeleteVariable(r.Context(), name, dialog.Secret, dialog.Key)
	})
}

func (h *Handler) changeVariable(w http.ResponseWriter, r *http.Request, change func(string, *applicationDialog) error) {
	if !h.validForm(w, r) {
		return
	}
	form, name, tab := r.PostForm, r.PathValue("name"), "variables"
	dialog := &applicationDialog{Secret: form.Get("kind") == "secret", Original: form.Get("original"), Key: form.Get("key"), Value: form.Get("value")}
	if dialog.Secret {
		tab = "secrets"
	}
	if err := change(name, dialog); err != nil {
		var status int
		status, dialog.Error = h.applicationError(err)
		if dialog.Secret {
			// The browser gets no secret back, not even the one it sent.
			dialog.Value = ""
		}
		h.writeApplication(w, r, status, page{}, applicationPage{Tab: tab, Dialog: dialog})
		return
	}
	http.Redirect(w, r, applicationURL(name, tab, "variable"), http.StatusSeeOther)
}

func (h *Handler) applicationError(err error) (int, string) {
	var input *apps.InputError
	switch {
	case errors.As(err, &input):
		return http.StatusBadRequest, input.Message
	case errors.Is(err, store.ErrApplicationNotFound):
		return http.StatusNotFound, "This application does not exist anymore."
	case errors.Is(err, apps.ErrDeploying):
		return http.StatusConflict, "This application is already being deployed. Try again when that has finished."
	case errors.Is(err, apps.ErrUpload):
		return http.StatusBadRequest, "The upload was interrupted. Nothing was changed."
	case errors.Is(err, apps.ErrStopped):
		h.logger.Warn("start application", "error", err)
		return http.StatusConflict, "The application was started but does not keep running. Check that its files are uploaded and that the start command is correct. It is started again every few seconds until you stop it."
	default:
		h.logger.Error("change application", "error", err)
		return http.StatusInternalServerError, "The change failed. Check the panel log."
	}
}

func (h *Handler) downloadLogs(w http.ResponseWriter, r *http.Request) {
	a, err := h.applications.Get(r.Context(), r.PathValue("name"))
	if err != nil || a.Type != apps.TypeService {
		http.NotFound(w, r)
		return
	}
	// A large journal takes longer than other responses may.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(10 * time.Minute))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", `attachment; filename="`+a.Name+`.log"`)
	if err := h.applications.WriteLogs(r.Context(), a.Name, w); err != nil && r.Context().Err() == nil {
		h.logger.Error("download application logs", "error", err)
	}
}

// restartRuntimeApplications restarts the running applications that still use
// an older build of a runtime.
func (h *Handler) restartRuntimeApplications(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	all, err := h.applications.List(r.Context())
	if err != nil {
		h.fail(w, "list applications", err)
		return
	}
	var failed []string
	for _, a := range all {
		if a.Runtime != r.PostForm.Get("runtime") || a.Line != r.PostForm.Get("line") || !a.NeedsRestart {
			continue
		}
		if err := h.applications.Restart(r.Context(), a.Name); err != nil {
			h.logger.Warn("restart application", "application", a.Name, "error", err)
			failed = append(failed, a.Name)
		}
	}
	if len(failed) > 0 {
		h.writeRuntimes(w, r, http.StatusConflict, page{Error: "These applications do not keep running after the restart: " + strings.Join(failed, ", ") + "."}, "", "")
		return
	}
	http.Redirect(w, r, "/runtimes?done=restarted", http.StatusSeeOther)
}
