package proxy

import (
	"errors"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/store"
)

func newRouteService(t *testing.T) (*Service, *fakeRunner, store.Application, store.Application) {
	t.Helper()
	service, runner, database := newService(t)
	install(t, service, "panel.example.com")
	shop, err := database.CreateApplication(t.Context(), store.Application{Name: "shop", Type: "service", Port: 20000})
	if err != nil {
		t.Fatal(err)
	}
	docs, err := database.CreateApplication(t.Context(), store.Application{Name: "docs", Type: "static", Port: 20001})
	if err != nil {
		t.Fatal(err)
	}
	return service, runner, shop, docs
}

func TestRoutes(t *testing.T) {
	service, runner, shop, docs := newRouteService(t)
	ctx := t.Context()
	save := func(id, app int64, port int, host, path, servicePath string) error {
		return service.SaveRoute(ctx, store.Route{ID: id, ApplicationID: app, Port: port, Host: host, Path: path, ServicePath: servicePath})
	}
	if err := save(0, shop.ID, shop.Port, " Shop.Example.com ", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := save(0, docs.ID, docs.Port, "shop.example.com", "/docs/", "/"); err != nil {
		t.Fatal(err)
	}
	config := readConfig(t, service)
	for _, want := range []string{"shop.example.com {", "127.0.0.1:20000", "127.0.0.1:20001", "/docs", "panel.example.com {"} {
		if !strings.Contains(config, want) {
			t.Errorf("configuration lacks %q:\n%s", want, config)
		}
	}
	routes, err := service.Routes(ctx, docs.ID)
	if err != nil || len(routes) != 1 || routes[0].Path != "/docs" || routes[0].Port != docs.Port {
		t.Fatalf("routes = %+v, %v", routes, err)
	}
	id := routes[0].ID

	for name, test := range map[string]struct {
		id, app   int64
		host      string
		path      string
		servePath string
		want      error
	}{
		"panel domain":      {0, docs.ID, "panel.example.com", "/x", "/", ErrHostInUse},
		"duplicate":         {0, shop.ID, "shop.example.com", "/docs", "/", ErrHostInUse},
		"moved onto other":  {id, docs.ID, "shop.example.com", "/", "/", ErrHostInUse},
		"other application": {id, shop.ID, "x.example.com", "/", "/", ErrRouteNotFound},
		"missing":           {99, shop.ID, "x.example.com", "/", "/", ErrRouteNotFound},
		"no host":           {0, shop.ID, "", "/", "/", ErrDomainInvalid},
		"wildcard":          {0, shop.ID, "*.example.com", "/", "/", ErrDomainInvalid},
		"host injection":    {0, shop.ID, "x.example.com {\nrespond hi\n}", "/", "/", ErrDomainInvalid},
		"path injection":    {0, shop.ID, "x.example.com", "/a\n}\nrespond hi", "/", ErrPathInvalid},
		"placeholder":       {0, shop.ID, "x.example.com", "/{env.HOME}", "/", ErrPathInvalid},
		"service path":      {0, shop.ID, "x.example.com", "/", "/a b", ErrPathInvalid},
		"relative path":     {0, shop.ID, "x.example.com", "a", "/", ErrPathInvalid},
	} {
		if err := save(test.id, test.app, 20000, test.host, test.path, test.servePath); !errors.Is(err, test.want) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if err := service.SetDomain(ctx, "shop.example.com"); !errors.Is(err, ErrHostInUse) {
		t.Errorf("the panel took an application's domain: %v", err)
	}
	if err := service.DeleteRoute(ctx, shop.ID, id); !errors.Is(err, ErrRouteNotFound) {
		t.Errorf("deleted another application's route: %v", err)
	}
	if readConfig(t, service) != config {
		t.Error("a refused change altered the configuration")
	}

	for _, command := range []string{"runuser", "systemctl reload"} {
		runner.fail[command] = errors.New("rejected")
		if save(id, docs.ID, docs.Port, "docs.example.com", "/", "/") == nil || service.DeleteRoute(ctx, docs.ID, id) == nil || service.RemoveApplication(ctx, docs.ID) == nil {
			t.Errorf("%s failure was ignored", command)
		}
		delete(runner.fail, command)
		if routes, _ := service.Routes(ctx, docs.ID); readConfig(t, service) != config || len(routes) != 1 || routes[0].Host != "shop.example.com" {
			t.Errorf("%s failure left a changed state", command)
		}
	}
	if err := save(id, docs.ID, docs.Port, "docs.example.com", "/", "/"); err != nil {
		t.Fatal(err)
	}
	if err := service.RemoveApplication(ctx, shop.ID); err != nil {
		t.Fatal(err)
	}
	if config := readConfig(t, service); strings.Contains(config, "shop.example.com") || !strings.Contains(config, "docs.example.com {") {
		t.Errorf("configuration after removal:\n%s", config)
	}
}

func TestProxySettings(t *testing.T) {
	service, runner, shop, _ := newRouteService(t)
	ctx := t.Context()
	if err := service.SaveRoute(ctx, store.Route{ApplicationID: shop.ID, Port: shop.Port, Host: "shop.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := service.SaveSettings(ctx, 0, application.ProxySettings{Compression: &application.ProxyCompression{Gzip: true, MinimumLength: 700}}); err != nil {
		t.Fatal(err)
	}
	cache := "no-store"
	if err := service.SaveSettings(ctx, shop.ID, application.ProxySettings{CacheControl: &cache}); err != nil {
		t.Fatal(err)
	}
	config := readConfig(t, service)
	if !strings.Contains(config, "700") || !strings.Contains(config, "no-store") {
		t.Fatalf("settings are missing:\n%s", config)
	}
	own, defaults, err := service.Settings(ctx, shop.ID)
	if err != nil || own.Compression != nil || *own.CacheControl != "no-store" || defaults.Compression.MinimumLength != 700 {
		t.Fatalf("settings = %+v, %+v, %v", own, defaults, err)
	}
	injected := "x\"\n}\nrespond hi"
	for name, settings := range map[string]application.ProxySettings{
		"brotli":    {Compression: &application.ProxyCompression{Brotli: true}},
		"injection": {CacheControl: &injected},
	} {
		if err := service.SaveSettings(ctx, shop.ID, settings); !errors.Is(err, application.ErrInvalidProxySettings) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	runner.fail["systemctl reload"] = errors.New("rejected")
	if service.SaveSettings(ctx, shop.ID, application.ProxySettings{}) == nil {
		t.Error("a failed reload was ignored")
	}
	delete(runner.fail, "systemctl reload")
	if own, _, _ := service.Settings(ctx, shop.ID); own.CacheControl == nil || readConfig(t, service) != config {
		t.Error("a failed reload changed the settings")
	}
}

func TestRecoverAppliesSavedConfiguration(t *testing.T) {
	service, runner, shop, _ := newRouteService(t)
	if err := service.config.Store.SaveRoute(t.Context(), store.Route{ApplicationID: shop.ID, Host: "shop.example.com", Path: "/", ServicePath: "/"}); err != nil {
		t.Fatal(err)
	}
	before := runner.called("systemctl reload")
	for range 2 {
		if err := service.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(readConfig(t, service), "shop.example.com {") || runner.called("systemctl reload") != before+1 {
		t.Fatalf("calls = %q", runner.calls)
	}
}
