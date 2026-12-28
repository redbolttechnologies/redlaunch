package web

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"

	"redlaunch/internal/native/apps"
)

const (
	uploadTimeout = 30 * time.Minute
	// deployTimeout is added for unpacking and for starting the application.
	deployTimeout = 15 * time.Minute

	maxUploadFields    = 100
	maxUploadFieldSize = 1 << 20
)

// deploymentProblems are shown after a deployment that did change something.
var deploymentProblems = map[string]string{
	"not-running":     "The files were deployed, but the application does not keep running. Check its logs, variables, and start command. It is started again every few seconds until you stop it.",
	"restored":        "The new version does not keep running, so the previous one was restored and is running again. The logs show why the new one stopped.",
	"restore-stopped": "The new version does not keep running, and neither does the previous one, which was restored. Check the logs, variables, and start command.",
	"not-deployed":    "The application was created, but the zip could not be deployed. Check the panel log, then upload it again.",
}

// deploymentProblem returns the key of a failure that did change something.
func deploymentProblem(err error) string {
	switch {
	case errors.Is(err, apps.ErrRestored):
		return "restored"
	case errors.Is(err, apps.ErrRestoredStopped):
		return "restore-stopped"
	case errors.Is(err, apps.ErrStopped):
		return "not-running"
	}
	return ""
}

func allowUpload(w http.ResponseWriter) {
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(uploadTimeout))
	_ = controller.SetWriteDeadline(time.Now().Add(uploadTimeout + deployTimeout))
}

// uploadForm reads and checks a form. It returns the zip in the field
// "archive", or nil if none was chosen. The zip is not read yet, so it must be
// the last field of the form.
func (h *Handler) uploadForm(w http.ResponseWriter, r *http.Request) (io.Reader, bool) {
	if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "multipart/form-data" {
		return nil, h.validForm(w, r)
	}
	allowUpload(w)
	r.Body = http.MaxBytesReader(w, r.Body, apps.MaxArchiveSize+2*maxUploadFieldSize)
	form, archive, err := readUploadForm(r)
	if err != nil {
		http.Error(w, "The request was invalid.", http.StatusBadRequest)
		return nil, false
	}
	r.Form, r.PostForm = form, form
	if !h.sessions.ValidCSRF(r) {
		http.Error(w, "This page expired. Refresh it and try again.", http.StatusForbidden)
		return nil, false
	}
	return archive, true
}

func readUploadForm(r *http.Request) (url.Values, io.Reader, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, nil, err
	}
	form, left := url.Values{}, int64(maxUploadFieldSize)
	for range maxUploadFields {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			return form, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		if part.FormName() == "archive" {
			// Browsers send an empty name when no file was chosen.
			if part.FileName() == "" {
				continue
			}
			return form, part, nil
		}
		value, err := io.ReadAll(io.LimitReader(part, left+1))
		if err != nil {
			return nil, nil, err
		}
		if left -= int64(len(value)); left < 0 {
			return nil, nil, errors.New("the form is too large")
		}
		form.Add(part.FormName(), string(value))
	}
	return nil, nil, errors.New("the form has too many fields")
}

// isScripted reports a request of upload.js, which expects JSON.
func isScripted(r *http.Request) bool {
	return r.Header.Get("X-Requested-With") == "XMLHttpRequest"
}

func finishUpload(w http.ResponseWriter, r *http.Request, location string) {
	if isScripted(r) {
		writeAPI(w, http.StatusOK, "location", location)
		return
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

// refuseUpload reports a failure that changed nothing.
func refuseUpload(w http.ResponseWriter, r *http.Request, archive io.Reader, status int, message string, render func()) {
	if archive != nil {
		// Browsers show the answer only after they have sent everything.
		_, _ = io.Copy(io.Discard, archive)
	}
	if isScripted(r) {
		writeAPI(w, status, "error", message)
		return
	}
	render()
}

func deployedNotice(result apps.Deployment) string {
	if result.RemovedFolder != "" {
		return "deployed-folder"
	}
	return "deployed"
}

// deployApplication deploys a zip from the application's page.
func (h *Handler) deployApplication(w http.ResponseWriter, r *http.Request) {
	archive, ok := h.uploadForm(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	var result apps.Deployment
	err := error(&apps.InputError{Message: "Choose a zip file."})
	if archive != nil {
		result, err = h.applications.Deploy(r.Context(), name, archive)
	}
	if err == nil {
		h.logger.Info("application deployed", "application", name)
		finishUpload(w, r, applicationURL(name, "overview", deployedNotice(result)))
		return
	}
	if problem := deploymentProblem(err); problem != "" {
		h.logger.Warn("deploy application", "application", name, "error", err)
		finishUpload(w, r, applicationURL(name, "logs", problem))
		return
	}
	status, message := h.applicationError(err)
	refuseUpload(w, r, archive, status, message, func() {
		h.writeApplication(w, r, status, page{Error: message}, applicationPage{Tab: "deploy"})
	})
}

// deployThroughAPI deploys the zip in the request body.
func (h *Handler) deployThroughAPI(w http.ResponseWriter, r *http.Request) {
	token, a, ok := h.tokenApplication(w, r)
	if !ok {
		return
	}
	if !token.CanDeploy {
		writeAPI(w, http.StatusForbidden, "error", "This API token cannot deploy. Create one with the permission to deploy and restart.")
		return
	}
	allowUpload(w)
	result, err := h.applications.Deploy(r.Context(), a.Name, r.Body)
	if problem := deploymentProblem(err); problem != "" {
		h.logger.Warn("deploy application", "application", a.Name, "token_id", token.ID, "error", err)
		writeAPI(w, http.StatusConflict, "error", deploymentProblems[problem])
		return
	}
	if err != nil {
		status, message := h.applicationError(err)
		writeAPI(w, status, "error", message)
		return
	}
	h.logger.Info("application deployed through the API", "application", a.Name, "token_id", token.ID)
	answer := map[string]string{"status": "running"}
	if a.Type == apps.TypeStatic {
		answer["status"] = "static"
	}
	if result.RemovedFolder != "" {
		answer["removed_folder"] = result.RemovedFolder
	}
	writeAPIValues(w, http.StatusOK, answer)
}

// createDeployed adds an application with its first release.
func (h *Handler) createDeployed(w http.ResponseWriter, r *http.Request, form applicationForm, archive io.Reader) {
	created, result, err := h.applications.CreateFrom(r.Context(), form.Name, form.Type, form.Input, archive)
	switch problem := deploymentProblem(err); {
	case err == nil:
		h.logger.Info("application created and deployed", "application", created.Name)
		finishUpload(w, r, applicationURL(created.Name, "overview", deployedNotice(result)))
	case created.Name == "":
		status, message := h.applicationError(err)
		refuseUpload(w, r, archive, status, message, func() { h.writeNewApplication(w, r, status, form, message) })
	case problem != "":
		h.logger.Warn("deploy new application", "application", created.Name, "error", err)
		finishUpload(w, r, applicationURL(created.Name, "logs", problem))
	default:
		h.logger.Error("deploy new application", "application", created.Name, "error", err)
		finishUpload(w, r, applicationURL(created.Name, "deploy", "not-deployed"))
	}
}
