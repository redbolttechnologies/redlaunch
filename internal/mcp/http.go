package mcp

import (
	"errors"
	"net/http"
	"time"

	"redlaunch/internal/mcprpc"
)

// NewRemote reuses the stdio tool catalog with an in-process machine API
// transport. The caller must authenticate and authorize the credential and
// resource before serving a request. No network transport is used.
func NewRemote(token string, management bool, transport http.RoundTripper) (*Server, error) {
	if transport == nil {
		return nil, errors.New("remote MCP requires a machine API transport")
	}
	client := &apiClient{baseURL: "http://redlaunch.internal", token: token,
		http: &http.Client{Transport: transport, Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	s := &Server{}
	if management {
		s.management, s.allowManage = client, true
	} else {
		s.client, s.allowRun = client, true
	}
	return s, nil
}

// ServeHTTP answers one message of a remote client.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	mcprpc.HTTP{
		Name: "redlaunch", Resources: true, Timeout: 30 * time.Second, Handle: s.handle,
		Instructions: "This connection is limited to its approved resource. Read the integration guides before changing this server. Never echo credentials. Poll asynchronous jobs; inspect failed or lost jobs before retrying mutations.",
	}.ServeHTTP(w, r)
}
