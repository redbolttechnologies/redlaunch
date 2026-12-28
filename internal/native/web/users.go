package web

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"redlaunch/internal/application"
	"redlaunch/internal/auth"
)

// Users manages the accounts that may sign in.
type Users interface {
	List(context.Context) ([]application.UserAccount, error)
	Create(ctx context.Context, email, password string) error
	ChangePassword(ctx context.Context, id int64, password string) error
	Delete(ctx context.Context, id int64) error
}

// userDialog is the user form that is open when the page loads.
type userDialog struct {
	// Action is "create", "password", "delete", or empty.
	Action string
	ID     int64
	Email  string
	Error  string
}

// requestedUserDialog opens a user form without JavaScript.
func (h *Handler) requestedUserDialog(r *http.Request) userDialog {
	action := r.URL.Query().Get("user_action")
	switch action {
	case "create":
		return userDialog{Action: action}
	case "password", "delete":
		id, _ := strconv.ParseInt(r.URL.Query().Get("user_id"), 10, 64)
		if email := h.userEmail(r.Context(), id); email != "" {
			return userDialog{Action: action, ID: id, Email: email}
		}
	}
	return userDialog{}
}

func (h *Handler) userEmail(ctx context.Context, id int64) string {
	accounts, err := h.users.List(ctx)
	if err != nil {
		return ""
	}
	for _, account := range accounts {
		if account.ID == id {
			return account.Email
		}
	}
	return ""
}

func (h *Handler) createUser(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	dialog := userDialog{Action: "create", Email: r.PostForm.Get("email")}
	password, err := confirmedPassword(r)
	if err == nil {
		err = h.users.Create(r.Context(), dialog.Email, password)
	}
	h.finishUserChange(w, r, dialog, "user", err)
}

func (h *Handler) changePassword(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
	password, err := confirmedPassword(r)
	if err == nil {
		err = h.users.ChangePassword(r.Context(), id, password)
	}
	h.finishUserChange(w, r, userDialog{Action: "password", ID: id}, "password", err)
}

func (h *Handler) deleteUser(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	id, _ := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
	h.finishUserChange(w, r, userDialog{Action: "delete", ID: id}, "deleted", h.users.Delete(r.Context(), id))
}

var errPasswordConfirmation = errors.New("the passwords do not match")

func confirmedPassword(r *http.Request) (string, error) {
	password := r.PostForm.Get("password")
	if password != r.PostForm.Get("password_confirmation") {
		return "", errPasswordConfirmation
	}
	return password, nil
}

func (h *Handler) finishUserChange(w http.ResponseWriter, r *http.Request, dialog userDialog, notice string, err error) {
	if err == nil {
		http.Redirect(w, r, "/settings?saved="+notice, http.StatusSeeOther)
		return
	}
	switch {
	case errors.Is(err, errPasswordConfirmation):
		dialog.Error = "The passwords do not match."
	case errors.Is(err, auth.ErrPasswordInvalid):
		dialog.Error = "Use a password of 8–128 characters without line breaks."
	case errors.Is(err, application.ErrEmailRequired), errors.Is(err, application.ErrEmailTooLong), errors.Is(err, application.ErrEmailInvalid):
		dialog.Error = "Enter a valid email address."
	case errors.Is(err, application.ErrUserExists):
		dialog.Error = "A user with this email address already exists."
	case errors.Is(err, application.ErrLastUser):
		dialog.Error = "The last user cannot be deleted."
	case errors.Is(err, application.ErrUserNotFound):
		dialog.Error = "This user no longer exists."
	default:
		h.fail(w, "change user", err)
		return
	}
	if dialog.Email == "" {
		dialog.Email = h.userEmail(r.Context(), dialog.ID)
	}
	domain, err := h.proxy.Domain(r.Context())
	if err != nil {
		h.fail(w, "read panel domain", err)
		return
	}
	h.writeSettings(w, r, http.StatusBadRequest, page{Domain: domain, UserDialog: dialog})
}
