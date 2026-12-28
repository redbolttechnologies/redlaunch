package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/store"
)

// Tokens manages the credentials for the panel's API.
type Tokens interface {
	List(context.Context) ([]application.APIToken, error)
	Create(context.Context, application.APITokenInput) (application.APITokenSetup, error)
	Revoke(ctx context.Context, id int64) error
	Authenticate(ctx context.Context, token string) (application.APIToken, error)
}

// access describes who can deploy an application, or the whole server.
type access struct {
	// Application is empty for the server-wide tokens.
	Application string
	User        string
	Static      bool
	Keys        []store.SSHKey
	HostKeys    []application.SSHHostKey
	Tokens      []application.APIToken
	// Host is the server's public name, and Address the panel's local one.
	Host, Address string
	// Public means that the panel can be reached at Host.
	Public bool
	Dialog *accessDialog
	// NewKey and NewToken were just created. They are shown only once.
	NewKey   *apps.NewSSHKey
	NewToken string
}

// accessDialog is the dialog that is open when the page loads.
type accessDialog struct {
	// Action is "key", "revoke-key", "token", or "revoke-token".
	Action               string
	ID                   int64
	Name, Expires, Error string
	// Permission of a new token is "restart" or "deploy".
	Permission string
}

// Path is the start of the addresses that change the access.
func (a access) Path() string {
	if a.Application == "" {
		return "/settings"
	}
	return "/applications/" + url.PathEscape(a.Application)
}

// Link returns the page, with a dialog if an action is given.
func (a access) Link(action string, id int64) string {
	query := url.Values{}
	if a.Application != "" {
		query.Set("tab", "deploy")
	}
	if action != "" {
		query.Set("action", action)
	}
	if id != 0 {
		query.Set("id", strconv.FormatInt(id, 10))
	}
	if len(query) == 0 {
		return a.Path()
	}
	return a.Path() + "?" + query.Encode()
}

// Lifetimes are the choices for a new token, in days.
func (access) Lifetimes() []string { return []string{"90", "30", "180", "365", "never"} }

// UploadCommand replaces the application's files with the directory dist.
func (a access) UploadCommand() string {
	return "rsync -rlpt --delete --chmod=D755,Fu=rwX,Fgo=rX ./dist/ " + a.User + "@" + a.Host + ":app/"
}

// RestartCommand passes the token on standard input, because every user of a
// server can see the arguments of running programs.
func (a access) RestartCommand() string {
	if a.Static {
		return ""
	}
	return "printf 'header = \"Authorization: Bearer %s\"' \"$REDLAUNCH_TOKEN\" |\n  ssh " + a.User + "@" + a.Host +
		" 'curl -sS --fail-with-body -K - -X POST http://" + a.Address + "/api/v1/applications/" + a.Application + "/restart'"
}

// DeployCommand uploads a zip. It is empty while the panel has no domain,
// because the API can then be reached only from the server.
func (a access) DeployCommand() string {
	if !a.Public {
		return ""
	}
	return "printf 'header = \"Authorization: Bearer %s\"' \"$REDLAUNCH_TOKEN\" |\n  curl -sS --fail-with-body -K - -X POST -T app.zip https://" + a.Host + "/api/v1/applications/" + a.Application + "/deploy"
}

// requestedAccess opens a dialog without JavaScript.
func requestedAccess(r *http.Request) *access {
	switch action := r.URL.Query().Get("action"); action {
	case "key", "token", "revoke-key", "revoke-token":
		id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
		return &access{Dialog: &accessDialog{Action: action, ID: id}}
	}
	return nil
}

// loadAccess completes the view of an application, or of the server when no
// application is given.
func (h *Handler) loadAccess(ctx context.Context, view *access, a apps.Overview) (*access, error) {
	if view == nil {
		view = &access{}
	}
	view.Address = h.panelAddress
	domain, err := h.proxy.Domain(ctx)
	if err != nil {
		return nil, err
	}
	if view.Host, view.Public = domain, domain != ""; domain == "" {
		view.Host = "YOUR_SERVER"
	}
	tokens, err := h.tokens.List(ctx)
	if err != nil {
		return nil, err
	}
	view.Tokens = slices.DeleteFunc(tokens, func(token application.APIToken) bool { return token.ApplicationID != a.ID })
	if a.Name != "" {
		view.Application, view.User, view.Static = a.Name, a.User(), a.Type == apps.TypeStatic
		if view.Keys, err = h.applications.SSHKeys(ctx, a.Name); err != nil {
			return nil, err
		}
		if view.HostKeys, err = h.applications.HostKeys(); err != nil {
			return nil, err
		}
	}
	if view.Dialog == nil {
		return view, nil
	}
	found := true
	switch view.Dialog.Action {
	case "revoke-key":
		position := slices.IndexFunc(view.Keys, func(key store.SSHKey) bool { return key.ID == view.Dialog.ID })
		if found = position >= 0; found {
			view.Dialog.Name = view.Keys[position].Name
		}
	case "revoke-token":
		position := slices.IndexFunc(view.Tokens, func(token application.APIToken) bool { return token.ID == view.Dialog.ID })
		if found = position >= 0; found {
			view.Dialog.Name = view.Tokens[position].DisplayName
		}
	case "key":
		found = a.Name != ""
	}
	if !found {
		view.Dialog = nil
	}
	return view, nil
}

func (h *Handler) createKey(w http.ResponseWriter, r *http.Request) {
	h.changeAccess(w, r, "key", func(a apps.Overview, dialog *accessDialog, result *access) (err error) {
		key, err := h.applications.CreateSSHKey(r.Context(), a.Name, dialog.Name)
		result.NewKey = &key
		return err
	})
}

func (h *Handler) revokeKey(w http.ResponseWriter, r *http.Request) {
	h.changeAccess(w, r, "revoke-key", func(a apps.Overview, dialog *accessDialog, _ *access) error {
		return h.applications.RevokeSSHKey(r.Context(), a.Name, dialog.ID)
	})
}

func (h *Handler) createToken(w http.ResponseWriter, r *http.Request) {
	h.changeAccess(w, r, "token", func(a apps.Overview, dialog *accessDialog, result *access) error {
		input := application.APITokenInput{Scope: application.APITokenScopeManage, DisplayName: dialog.Name, CanDeploy: dialog.Permission == "deploy"}
		if a.Name != "" {
			input.Scope, input.ApplicationID = application.APITokenScopeRun, a.ID
		}
		if dialog.Expires != "never" {
			days, err := strconv.Atoi(dialog.Expires)
			if err != nil || days < 1 {
				return application.ErrAPITokenExpiryInvalid
			}
			input.ExpiresInDays = days
		}
		setup, err := h.tokens.Create(r.Context(), input)
		result.NewToken = setup.Plaintext
		return err
	})
}

func (h *Handler) revokeToken(w http.ResponseWriter, r *http.Request) {
	h.changeAccess(w, r, "revoke-token", func(a apps.Overview, dialog *accessDialog, _ *access) error {
		tokens, err := h.tokens.List(r.Context())
		if err != nil {
			return err
		}
		for _, token := range tokens {
			if token.ID == dialog.ID && token.ApplicationID == a.ID {
				return h.tokens.Revoke(r.Context(), token.ID)
			}
		}
		return application.ErrAPITokenNotFound
	})
}

// changeAccess runs a change and shows the page again, with a new secret or an
// error.
func (h *Handler) changeAccess(w http.ResponseWriter, r *http.Request, action string, change func(apps.Overview, *accessDialog, *access) error) {
	if !h.validForm(w, r) {
		return
	}
	a, ok := h.proxyTarget(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
	dialog := &accessDialog{Action: action, ID: id, Name: r.PostForm.Get("label"), Expires: r.PostForm.Get("expires"), Permission: r.PostForm.Get("permission")}
	view, status := &access{}, http.StatusCreated
	err := change(a, dialog, view)
	switch {
	case err == nil && (action == "key" || action == "token"):
	case err == nil, errors.Is(err, application.ErrSSHKeyNotFound), errors.Is(err, application.ErrAPITokenNotFound):
		// Somebody else may have revoked it already.
		view.Application = a.Name
		http.Redirect(w, r, view.Link("", 0), http.StatusSeeOther)
		return
	default:
		var input *apps.InputError
		status = http.StatusBadRequest
		switch {
		case errors.As(err, &input):
			dialog.Error = input.Message
		case errors.Is(err, application.ErrAPITokenDisplayNameRequired), errors.Is(err, application.ErrAPITokenDisplayNameTooLong), errors.Is(err, application.ErrAPITokenDisplayNameInvalid):
			dialog.Error = "Enter a token name of up to 100 characters."
		case errors.Is(err, application.ErrAPITokenExpiryInvalid):
			dialog.Error = "Select when the token expires."
		default:
			h.logger.Error("change access", "error", err)
			status, dialog.Error = http.StatusInternalServerError, "The change could not be made. Check the panel log."
			if action == "key" {
				dialog.Error = "The key could not be created. Check that the package openssh-server is installed, and see the panel log."
			}
		}
		view = &access{Dialog: dialog}
	}
	if a.Name != "" {
		h.writeApplication(w, r, status, page{Access: view}, applicationPage{Tab: "deploy"})
		return
	}
	domain, err := h.proxy.Domain(r.Context())
	if err != nil {
		h.fail(w, "read panel domain", err)
		return
	}
	h.writeSettings(w, r, status, page{Domain: domain, Access: view})
}
