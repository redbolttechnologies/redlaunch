package service

import "redlaunch/internal/apitokens"

// APITokenService manages operator-issued machine credentials.
type APITokenService = apitokens.Service

// APITokenRepository is the persistence the token service needs.
type APITokenRepository = apitokens.Repository

// APITokenApplicationCatalog finds the application a token is limited to.
type APITokenApplicationCatalog = apitokens.Applications

// NewAPITokenService constructs the operator-managed API token service.
func NewAPITokenService(repository APITokenRepository, applications APITokenApplicationCatalog) (*APITokenService, error) {
	return apitokens.New(repository, applications)
}
