package handler

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"redlaunch/internal/application"
	"redlaunch/internal/proxyform"
)

type proxySettingsService interface {
	GetProxySettings(context.Context, int64) (application.ProxySettings, application.ProxySettings, error)
	SaveProxySettings(context.Context, int64, application.ProxySettings) error
}
type proxySettingsPageData struct {
	ApplicationID                                          int64
	ApplicationName, CSRFToken, Error, BackURL, FormAction string
	Categories                                             []proxyform.Category
}

func (h *Handler) proxySettingsPage(w http.ResponseWriter, r *http.Request) {
	manager, ok := h.applicationDetails.(proxySettingsService)
	if !ok {
		http.Error(w, "Proxy settings are not configured.", http.StatusServiceUnavailable)
		return
	}
	id := int64(0)
	data := proxySettingsPageData{BackURL: "/proxy", FormAction: r.URL.Path}
	returnURL := r.URL.Path
	if r.PathValue("id") != "" {
		var err error
		id, err = strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id < 1 {
			http.NotFound(w, r)
			return
		}
		item, err := h.applicationDetails.Get(r.Context(), id)
		if err != nil {
			if errors.Is(err, application.ErrNotFound) {
				http.NotFound(w, r)
			} else {
				http.Error(w, "The application could not be read.", 500)
			}
			return
		}
		data.ApplicationName = item.Name
		data.BackURL = "/applications/" + strconv.FormatInt(id, 10)
	}
	if id > 0 {
		returnURL = data.BackURL + "?tab=proxy"
		if r.Method == http.MethodGet {
			if jobID := r.URL.Query().Get("proxy_action_job"); jobID != "" {
				returnURL += "&proxy_action_job=" + url.QueryEscape(jobID)
			}
			http.Redirect(w, r, returnURL, http.StatusSeeOther)
			return
		}
	}
	data.ApplicationID = id
	p, global, err := manager.GetProxySettings(r.Context(), id)
	if err != nil {
		http.Error(w, "Proxy settings could not be read.", 500)
		return
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		if err := parseBoundedForm(w, r); err != nil {
			http.Error(w, "Invalid settings form.", 400)
			return
		}
		if !h.validRequestCSRF(r) {
			http.Error(w, "This settings page expired. Refresh and try again.", 403)
			return
		}
		submitted, err := proxyform.Parse(r.Form)
		if err != nil {
			status = http.StatusBadRequest
			data.Error = "Invalid proxy settings. Check the values and try again."
			data.Categories = proxyform.Submitted(submitted, global, r.Form)
		} else {
			job, created, err := h.proxyActionJobs.createUnique("settings")
			if err != nil || !created {
				http.Error(w, "Another proxy operation is already running. Try again shortly.", http.StatusConflict)
				return
			}
			job.mu.Lock()
			job.closeURL = returnURL
			job.mu.Unlock()
			if err := h.startTrackedJob("proxy-action", func(ctx context.Context) {
				if err := manager.SaveProxySettings(ctx, id, submitted); err != nil {
					job.fail(err)
					h.logger.Error("apply proxy settings", "application_id", id, "error", err)
					return
				}
				job.complete()
			}); err != nil {
				job.fail(err)
				http.Error(w, "The operation system is busy. Try again shortly.", http.StatusServiceUnavailable)
				return
			}
			separator := "?"
			if id > 0 {
				separator = "&"
			}
			http.Redirect(w, r, returnURL+separator+"proxy_action_job="+url.QueryEscape(job.id), http.StatusSeeOther)
			return
		}
	}
	if data.Categories == nil {
		data.Categories = proxyform.Categories(p, global)
	}
	if id > 0 {
		details, err := h.loadApplicationDetailsPageData(r.Context(), id)
		if err != nil {
			http.Error(w, "The application details could not be read.", http.StatusInternalServerError)
			return
		}
		details.ProxySettings = &data
		details.ProxyActive = true
		h.writeApplicationDetailsPage(w, r, status, details, nil, nil)
		return
	}
	data.CSRFToken = h.setCSRFCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	page := h.shellPageData(r)
	page.ActivePage = "proxy"
	if id > 0 {
		page.ActivePage = "applications"
	}
	page.ProxySettingsPage = &data
	page.ProxyActionToasts = h.proxyActionToastsForPage(r.URL.Query().Get("proxy_action_job"))
	h.writeTemplateStatus(w, "proxy-settings.html", page, status)
}

func managementProxySettingsResult(applicationID int64, settings, effective application.ProxySettings) map[string]any {
	result := map[string]any{
		"settings":  application.ProxySettingsInputFrom(settings),
		"effective": application.ProxySettingsInputFrom(effective),
	}
	if applicationID > 0 {
		result["application_id"] = applicationID
	}
	return result
}
