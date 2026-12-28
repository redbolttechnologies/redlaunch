package web

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/proxy"
	"redlaunch/internal/native/store"
	"redlaunch/internal/proxyform"
)

// proxySettingsPage edits the settings of one application, or the defaults.
type proxySettingsPage struct {
	// Application is empty for the defaults.
	Application string
	Categories  []proxyform.Category
	BackURL     string
}

func (h *Handler) saveRoute(w http.ResponseWriter, r *http.Request) {
	h.changeRoute(w, r, "route", func(a apps.Overview, route store.Route) error {
		return h.proxy.SaveRoute(r.Context(), route)
	})
}

func (h *Handler) deleteRoute(w http.ResponseWriter, r *http.Request) {
	h.changeRoute(w, r, "delete-route", func(a apps.Overview, route store.Route) error {
		return h.proxy.DeleteRoute(r.Context(), a.ID, route.ID)
	})
}

func (h *Handler) changeRoute(w http.ResponseWriter, r *http.Request, action string, change func(apps.Overview, store.Route) error) {
	if !h.validForm(w, r) {
		return
	}
	a, err := h.applications.Get(r.Context(), r.PathValue("name"))
	if errors.Is(err, store.ErrApplicationNotFound) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		h.fail(w, "read application", err)
		return
	}
	form := r.PostForm
	route := store.Route{ApplicationID: a.ID, Port: a.Port, Host: form.Get("host"), Path: form.Get("path"), ServicePath: form.Get("service_path")}
	if form.Has("route_id") {
		if route.ID, err = strconv.ParseInt(form.Get("route_id"), 10, 64); err != nil || route.ID < 1 {
			http.Error(w, "The request was invalid.", http.StatusBadRequest)
			return
		}
	}
	if err := change(a, route); err != nil {
		status, message := h.routeError(err)
		h.writeApplication(w, r, status, page{}, applicationPage{Tab: "domains", Dialog: &applicationDialog{Action: action, Route: route, Error: message}})
		return
	}
	done := "route"
	if action == "delete-route" {
		done = "unrouted"
	}
	http.Redirect(w, r, applicationURL(a.Name, "domains", done), http.StatusSeeOther)
}

func (h *Handler) routeError(err error) (int, string) {
	switch {
	case errors.Is(err, proxy.ErrDomainInvalid):
		return http.StatusBadRequest, "Enter a full domain name such as www.example.com."
	case errors.Is(err, proxy.ErrPathInvalid):
		return http.StatusBadRequest, "Paths start with a slash and cannot contain spaces, quotes, braces, backslashes, or #."
	case errors.Is(err, proxy.ErrHostInUse):
		return http.StatusBadRequest, "This domain and path are already used by an application or the panel."
	case errors.Is(err, proxy.ErrRouteNotFound):
		return http.StatusBadRequest, "This domain was already removed."
	default:
		h.logger.Error("change route", "error", err)
		return http.StatusBadGateway, proxyRejected
	}
}

const proxyRejected = "Caddy did not accept the change. The previous configuration is still active."

// proxyTarget returns the application of a request, or a zero value for the
// server's defaults.
func (h *Handler) proxyTarget(w http.ResponseWriter, r *http.Request) (apps.Overview, bool) {
	name := r.PathValue("name")
	if name == "" {
		return apps.Overview{}, true
	}
	a, err := h.applications.Get(r.Context(), name)
	if errors.Is(err, store.ErrApplicationNotFound) {
		http.NotFound(w, r)
		return a, false
	} else if err != nil {
		h.fail(w, "read application", err)
		return a, false
	}
	return a, true
}

func (h *Handler) proxySettings(w http.ResponseWriter, r *http.Request) {
	a, ok := h.proxyTarget(w, r)
	if !ok {
		return
	}
	own, defaults, err := h.proxy.Settings(r.Context(), a.ID)
	if err != nil {
		h.fail(w, "read proxy settings", err)
		return
	}
	h.writeProxySettings(w, r, http.StatusOK, a, proxyform.Categories(own, defaults), "")
}

func (h *Handler) saveProxySettings(w http.ResponseWriter, r *http.Request) {
	if !h.validForm(w, r) {
		return
	}
	a, ok := h.proxyTarget(w, r)
	if !ok {
		return
	}
	settings, err := proxyform.Parse(r.PostForm)
	if err == nil {
		err = h.proxy.SaveSettings(r.Context(), a.ID, settings)
	}
	if err != nil {
		status, message := h.proxySettingsError(err)
		h.writeProxySettings(w, r, status, a, proxyform.Submitted(settings, application.ProxySettings{}, r.PostForm), message)
		return
	}
	target := "/settings?" + url.Values{"saved": {"proxy"}}.Encode()
	if a.Name != "" {
		target = applicationURL(a.Name, "domains", "proxy")
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (h *Handler) proxySettingsError(err error) (int, string) {
	if errors.Is(err, application.ErrInvalidProxySettings) {
		return http.StatusBadRequest, "Some values are not valid. Check them and try again."
	}
	h.logger.Error("save proxy settings", "error", err)
	return http.StatusBadGateway, proxyRejected
}

func (h *Handler) writeProxySettings(w http.ResponseWriter, r *http.Request, status int, a apps.Overview, categories []proxyform.Category, message string) {
	for i := range categories {
		// Caddy's package does not contain a Brotli encoder.
		categories[i].Fields = slices.DeleteFunc(categories[i].Fields, func(field proxyform.Field) bool { return field.Name == "brotli" })
	}
	data := page{Title: "Proxy settings", Active: "settings", Error: message, ProxySettings: &proxySettingsPage{Application: a.Name, Categories: categories, BackURL: "/settings"}}
	if a.Name != "" {
		data.Active, data.ProxySettings.BackURL = "applications", applicationURL(a.Name, "domains", "")
	}
	h.writePage(w, r, status, "proxy-settings.html", data)
}
