package service

import (
	"errors"

	"redlaunch/internal/application"
	"redlaunch/internal/oauth"
)

// OAuthService is the authorization server for MCP clients.
type OAuthService = oauth.Service

// NewOAuthService constructs the authorization server for the management
// endpoint and the application endpoints.
func NewOAuthService(repository oauth.Repository, applications oauth.Applications) (*OAuthService, error) {
	if applications == nil {
		return nil, errors.New("OAuth service dependencies are incomplete")
	}
	return oauth.New(repository, application.ParseOAuthResource, applications)
}
