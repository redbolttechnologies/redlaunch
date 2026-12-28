package store

import (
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
	limited := application.APIToken{DisplayName: "ci", Prefix: "rlr_1", ApplicationID: shop.ID, Scope: application.APITokenScopeRun, ExpiresAt: &expires, CreatedAt: time.Now()}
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
	if token, err := database.GetAPITokenByHash(ctx, []byte("one")); err != nil || token.ApplicationID != shop.ID || !token.ExpiresAt.Equal(expires) {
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
