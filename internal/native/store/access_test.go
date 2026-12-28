package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"redlaunch/internal/application"
)

func TestDeletingAnApplicationRemovesItsAccess(t *testing.T) {
	database, ctx := open(t, filepath.Join(t.TempDir(), "panel.db")), t.Context()
	shop, err := database.CreateApplication(ctx, Application{Name: "shop", Type: "service", Port: 20000})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateSSHKey(ctx, SSHKey{ApplicationID: shop.ID, Name: "ci", PublicKey: "k", Fingerprint: "f"}); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(time.Hour)
	limited := application.APIToken{DisplayName: "ci", Prefix: "rlr_1", ApplicationID: shop.ID, Scope: application.APITokenScopeRun, CanDeploy: true, ExpiresAt: &expires, CreatedAt: time.Now()}
	if _, err := database.CreateAPIToken(ctx, limited, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateAPIToken(ctx, application.APIToken{DisplayName: "all", Prefix: "rlr_2", Scope: application.APITokenScopeManage, CreatedAt: time.Now()}, []byte("two")); err != nil {
		t.Fatal(err)
	}
	// Without its application, a limited token must not become server-wide.
	limited.ApplicationID = 0
	if _, err := database.CreateAPIToken(ctx, limited, []byte("three")); err == nil {
		t.Fatal("a limited token without an application was saved")
	}
	if token, err := database.GetAPITokenByHash(ctx, []byte("one")); err != nil || token.ApplicationID != shop.ID || !token.CanDeploy || !token.ExpiresAt.Equal(expires) {
		t.Fatalf("token = %+v, %v", token, err)
	}
	if err := database.SaveRoute(ctx, Route{ApplicationID: shop.ID, Host: "a.example.com", Path: "/", ServicePath: "/"}); err != nil {
		t.Fatal(err)
	}
	if err := database.SaveProxySettings(ctx, shop.ID, application.ProxySettings{}); err != nil {
		t.Fatal(err)
	}
	if err := database.DeleteApplication(ctx, shop.ID); err != nil {
		t.Fatal(err)
	}
	keys, _ := database.SSHKeys(ctx, shop.ID)
	routes, _ := database.Routes(ctx)
	settings, _ := database.ProxySettings(ctx)
	if _, err := database.GetAPITokenByHash(ctx, []byte("one")); !errors.Is(err, application.ErrAPITokenNotFound) || len(keys)+len(routes)+len(settings) != 0 {
		t.Fatalf("left over: %v, %v, %v, %v", keys, routes, settings, err)
	}
	if tokens, err := database.ListAPITokens(ctx); err != nil || len(tokens) != 1 || tokens[0].DisplayName != "all" {
		t.Fatalf("tokens = %+v, %v", tokens, err)
	}
}

func TestTokensSurviveTheMCPMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.db")
	old, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, migration := range migrations[:6] {
		if _, err := old.Exec(migration); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := old.Exec(`INSERT INTO api_tokens (id, display_name, prefix, token_hash, scope, created_at, expires_at) VALUES (7, 'all', 'rlr_2', 'two', 'manage', '2026-01-02T03:04:05Z', '2027-01-02T03:04:05Z');
		PRAGMA user_version = 6`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	tokens, err := open(t, path).ListAPITokens(t.Context())
	if err != nil || len(tokens) != 1 || tokens[0].ID != 7 || tokens[0].ExpiresAt == nil || tokens[0].LastUsedAt != nil || tokens[0].CanDeploy {
		t.Fatalf("tokens = %+v, %v", tokens, err)
	}
}

func TestMCPConnections(t *testing.T) {
	database, ctx := open(t, filepath.Join(t.TempDir(), "panel.db")), t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	if err := database.CreateOAuthClient(ctx, application.OAuthClient{ID: "client", Name: "Assistant", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	issue := application.OAuthGrantIssue{
		Grant: application.OAuthGrant{ClientID: "client", DisplayName: "Assistant", Resource: "https://panel.example.com/mcp/read", Scope: application.APITokenScopeRead,
			RefreshTokenHash: []byte("refresh"), CreatedAt: now, RefreshIdleExpiresAt: now.Add(time.Hour), AbsoluteExpiresAt: now.Add(2 * time.Hour)},
		Access: application.APIToken{DisplayName: "Assistant", Prefix: "rlr_1", Scope: application.APITokenScopeRead, CreatedAt: now}, AccessHash: []byte("access"),
	}
	grant, access, err := database.CreateOAuthGrant(ctx, issue)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.TouchAPITokenLastUsed(ctx, access.ID, now); err != nil {
		t.Fatal(err)
	}
	rotation := application.OAuthGrantRotation{GrantID: grant.ID, ExpectedRefreshHash: []byte("refresh"), Access: issue.Access, AccessHash: []byte("access 2"), RefreshHash: []byte("refresh 2"), RotatedAt: now, RefreshIdleExpiresAt: now.Add(time.Hour)}
	if _, err := database.RotateOAuthGrant(ctx, rotation); err != nil {
		t.Fatal(err)
	}
	connections, err := database.ListOAuthConnections(ctx)
	if err != nil || len(connections) != 1 || connections[0].LastUsedAt == nil || !connections[0].LastUsedAt.Equal(now) {
		t.Fatalf("connections = %+v, %v", connections, err)
	}
	if tokens, err := database.ListAPITokens(ctx); err != nil || len(tokens) != 0 {
		t.Fatalf("access tokens are listed: %+v, %v", tokens, err)
	}
	if err := database.RevokeOAuthGrant(ctx, grant.ID); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{"access", "access 2"} {
		if _, err := database.GetAPITokenByHash(ctx, []byte(hash)); !errors.Is(err, application.ErrAPITokenNotFound) {
			t.Fatalf("%s token: %v", hash, err)
		}
	}
}
