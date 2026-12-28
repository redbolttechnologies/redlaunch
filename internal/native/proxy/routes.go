package proxy

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/native/store"
)

// Routes returns the routes of one application.
func (s *Service) Routes(ctx context.Context, applicationID int64) ([]store.Route, error) {
	all, err := s.config.Store.Routes(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(route store.Route) bool { return route.ApplicationID != applicationID }), nil
}

// SaveRoute adds a route, or changes the one with the same ID. ID, port, and
// application come from the caller, and everything else from the user.
func (s *Service) SaveRoute(ctx context.Context, route store.Route) error {
	host, err := ValidateDomain(route.Host)
	if err != nil {
		return err
	}
	if host == "" {
		return ErrDomainInvalid
	}
	route.Host = host
	for _, path := range []*string{&route.Path, &route.ServicePath} {
		if strings.TrimSpace(*path) == "" {
			*path = "/"
		}
		value, err := application.ValidateRoutingPath(*path)
		if err != nil {
			return ErrPathInvalid
		}
		// "/api" and "/api/" match the same requests.
		if value = strings.TrimRight(value, "/"); value == "" {
			value = "/"
		}
		*path = value
	}
	return s.change(ctx, func(c *configuration) error {
		if route.Host == c.domain {
			return ErrHostInUse
		}
		position := len(c.routes)
		for i, other := range c.routes {
			if other.ID == route.ID && route.ID != 0 {
				if other.ApplicationID != route.ApplicationID {
					return ErrRouteNotFound
				}
				position = i
			} else if other.Host == route.Host && other.Path == route.Path {
				return ErrHostInUse
			}
		}
		if position == len(c.routes) {
			if route.ID != 0 {
				return ErrRouteNotFound
			}
			c.routes = append(c.routes, route)
		}
		c.routes[position] = route
		return nil
	}, func(ctx context.Context) error { return s.config.Store.SaveRoute(ctx, route) })
}

// DeleteRoute removes one route of an application.
func (s *Service) DeleteRoute(ctx context.Context, applicationID, id int64) error {
	return s.change(ctx, func(c *configuration) error {
		before := len(c.routes)
		c.routes = slices.DeleteFunc(c.routes, func(route store.Route) bool { return route.ID == id && route.ApplicationID == applicationID })
		if len(c.routes) == before {
			return ErrRouteNotFound
		}
		return nil
	}, func(ctx context.Context) error { return s.config.Store.DeleteRoute(ctx, id) })
}

// RemoveApplication stops serving an application.
func (s *Service) RemoveApplication(ctx context.Context, applicationID int64) error {
	routes, err := s.Routes(ctx, applicationID)
	if err != nil || len(routes) == 0 {
		return err
	}
	return s.change(ctx, func(c *configuration) error {
		c.routes = slices.DeleteFunc(c.routes, func(route store.Route) bool { return route.ApplicationID == applicationID })
		return nil
	}, func(ctx context.Context) error { return s.config.Store.DeleteRoutes(ctx, applicationID) })
}

// Settings returns the settings of an application and the server's defaults.
// Application 0 means the defaults.
func (s *Service) Settings(ctx context.Context, applicationID int64) (own, defaults application.ProxySettings, err error) {
	settings, err := s.config.Store.ProxySettings(ctx)
	return settings[applicationID], settings[0], err
}

// SaveSettings replaces the settings of an application, or the defaults.
func (s *Service) SaveSettings(ctx context.Context, applicationID int64, settings application.ProxySettings) error {
	if err := settings.Validate(); err != nil {
		return err
	}
	// Caddy's package does not contain a Brotli encoder.
	if settings.Compression != nil && settings.Compression.Brotli {
		return fmt.Errorf("%w: Brotli is not available", application.ErrInvalidProxySettings)
	}
	return s.change(ctx, func(c *configuration) error {
		if c.settings == nil {
			c.settings = map[int64]application.ProxySettings{}
		}
		c.settings[applicationID] = settings
		return nil
	}, func(ctx context.Context) error { return s.config.Store.SaveProxySettings(ctx, applicationID, settings) })
}
