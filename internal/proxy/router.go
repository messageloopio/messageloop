package proxy

import (
	"errors"
	"strings"
	"sync"

	"github.com/gobwas/glob"
)

// ErrNoProxyFound is returned when no matching proxy is found for a channel/method.
var ErrNoProxyFound = errors.New("no proxy found for channel/method")

// Router matches RPC requests to their configured proxies based on channel and method patterns.
type Router struct {
	mu     sync.RWMutex
	routes []*route
	byName map[string]Proxy
}

// route represents a single routing rule.
type route struct {
	proxy          Proxy
	channelMatcher *glob.Pattern
	methodMatcher  *glob.Pattern
	// specificity counts the wildcards in the raw patterns (lower = more
	// specific). Match no longer returns the FIRST hit: a broad
	// channel:"*", method:"*" route registered before the specific ones
	// used to shadow $authenticate and every subscribe/publish ACL
	// (P1-15); ties resolve to registration order, preserving the old
	// first-match behavior among equally specific rules.
	specificity int
}

// patternSpecificity counts gobwas/glob wildcard tokens in the raw pattern:
// 0 = fully literal (most specific), 1 per "*" / "?" / super-wildcard.
func patternSpecificity(pattern string) int {
	return strings.Count(pattern, "*") + strings.Count(pattern, "?") + strings.Count(pattern, "{")
}

// NewRouter creates a new empty Router.
func NewRouter() *Router {
	return &Router{
		routes: make([]*route, 0),
		byName: make(map[string]Proxy),
	}
}

// registerName indexes the proxy under its own Name() so ByName can resolve it
// without glob semantics. First registration wins; the empty name is ignored.
func (r *Router) registerName(p Proxy) {
	name := p.Name()
	if name == "" {
		return
	}
	if _, exists := r.byName[name]; !exists {
		r.byName[name] = p
	}
}

// Add adds a new route to the router. Routes are evaluated in the order they were added.
// The first matching route is returned.
func (r *Router) Add(proxy Proxy, channelPattern, methodPattern string) error {
	channelGlob, err := glob.Compile(channelPattern)
	if err != nil {
		return err
	}

	methodGlob, err := glob.Compile(methodPattern)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.routes = append(r.routes, &route{
		proxy:          proxy,
		channelMatcher: channelGlob,
		methodMatcher:  methodGlob,
		specificity:    patternSpecificity(channelPattern) + patternSpecificity(methodPattern),
	})
	r.registerName(proxy)

	return nil
}

// Match finds the proxy that matches the given channel and method.
// Returns nil if no match is found. Among all matching routes the MOST
// SPECIFIC wins (fewest wildcards across the channel and method patterns);
// equally specific routes resolve in registration order. First-match used
// to win instead, so a broad `channel: "*", method: "*"` route registered
// ahead of the specific ones shadowed $authenticate and every
// subscribe/publish ACL (P1-15) — the config example ships exactly such a
// broad route.
func (r *Router) Match(channel, method string) Proxy {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var best *route
	for _, rt := range r.routes {
		if !rt.channelMatcher.Match(channel) || !rt.methodMatcher.Match(method) {
			continue
		}
		if best == nil || rt.specificity < best.specificity {
			best = rt
		}
	}
	if best == nil {
		return nil
	}
	return best.proxy
}

// ByName returns the proxy registered under the given name, or nil when no
// such name is registered. Unlike Match this involves no glob semantics: a
// proxy is resolvable by name even when it carries no routes, so an explicit
// assignment (api_auth) cannot be shadowed by an earlier broad pattern or
// silently dropped for being route-less.
func (r *Router) ByName(name string) Proxy {
	if name == "" {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.byName[name]
}

// AddFromConfig adds routes from a ProxyConfig. All patterns are compiled
// before any route is committed, so a failure leaves the router unchanged
// instead of half-initialized.
func (r *Router) AddFromConfig(proxy Proxy, cfg *ProxyConfig) error {
	type compiledRoute struct {
		channel        *glob.Pattern
		method         *glob.Pattern
		channelPattern string
		methodPattern  string
	}
	compiled := make([]compiledRoute, 0, len(cfg.Routes))
	for _, routeCfg := range cfg.Routes {
		channelGlob, err := glob.Compile(routeCfg.Channel)
		if err != nil {
			return err
		}
		methodGlob, err := glob.Compile(routeCfg.Method)
		if err != nil {
			return err
		}
		compiled = append(compiled, compiledRoute{
			channel:        channelGlob,
			method:         methodGlob,
			channelPattern: routeCfg.Channel,
			methodPattern:  routeCfg.Method,
		})
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cr := range compiled {
		r.routes = append(r.routes, &route{
			proxy:          proxy,
			channelMatcher: cr.channel,
			methodMatcher:  cr.method,
		})
	}
	r.registerName(proxy)
	return nil
}

// Close closes all proxies registered in the router. One proxy compiles to
// several routes (channel/method patterns), so identity is checked by
// pointer equality: the same backing connection is closed exactly once
// (P1-14 dedup) and Close is idempotent via the router's closed routes.
func (r *Router) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	var (
		closeErrs []error
		closed    []Proxy
	)
	for _, rt := range r.routes {
		duplicate := false
		for _, prev := range closed {
			if prev == rt.proxy {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		closed = append(closed, rt.proxy)
		if err := rt.proxy.Close(); err != nil {
			closeErrs = append(closeErrs, err)
		}
	}

	r.routes = nil
	r.byName = nil
	return errors.Join(closeErrs...)
}
