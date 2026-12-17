// Package config defines the configuration model, its defaults and its
// validation. It depends only on other leaf packages.
// Bundles own document merge and persistence; FragmentStore confines raw access
// to config.d without requiring valid YAML, keeping repair paths available.
// Storage never publishes runtime configuration or interprets subscriptions.
// Cooperative writers share Lock; external editors may still race publication.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/runui/oci-mirror-proxy/internal/ociapi"
	"github.com/runui/oci-mirror-proxy/internal/secret"
)

// SchemaVersion is the only configuration version this build understands.
const SchemaVersion = 1

// DefaultListen is the address the proxy binds to unless configured otherwise.
const DefaultListen = "127.0.0.1:24817"

const (
	dockerHubOrigin = "https://registry-1.docker.io"

	AuthNone  = "none"
	AuthBasic = "basic"
	AuthToken = "token"
)

const (
	defaultRaceDelay        = 500 * time.Millisecond
	defaultRaceParallel     = 3
	defaultBreakerThreshold = 3
	defaultBreakerCooldown  = 30 * time.Second
	defaultConnect          = 10 * time.Second
	defaultFirstByte        = 5 * time.Second
	defaultOverall          = 60 * time.Second
)

var upstreamIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// Config is the complete proxy configuration as stored in the config file.
type Config struct {
	Version    int                 `yaml:"version"`
	Listen     string              `yaml:"listen"`
	Advertise  string              `yaml:"advertise,omitempty"`
	LogLevel   string              `yaml:"log_level,omitempty"`
	Admin      Admin               `yaml:"admin,omitempty"`
	Registries map[string]Registry `yaml:"registries"`
}

// Admin holds settings for the local management socket.
type Admin struct {
	Socket string `yaml:"socket,omitempty"`
}

// Registry configures one registry alias: its upstreams and how requests reach them.
type Registry struct {
	// Origin is the official endpoint. dockerd falls back to it when the proxy fails.
	Origin    string     `yaml:"origin,omitempty"`
	Race      Race       `yaml:"race"`
	Breaker   Breaker    `yaml:"breaker"`
	Adaptive  Adaptive   `yaml:"adaptive,omitempty"`
	Upstreams []Upstream `yaml:"upstreams"`
}

// Adaptive controls throughput-aware blob failover.
type Adaptive struct {
	Enabled             bool          `yaml:"enabled"`
	Window              time.Duration `yaml:"window"`
	MinBytesPerSecond   int64         `yaml:"min_bytes_per_second"`
	ProbeTimeout        time.Duration `yaml:"probe_timeout"`
	MaxSwitches         int           `yaml:"max_switches"`
	MaxParallel         int           `yaml:"max_parallel"`
	ReprobeInterval     time.Duration `yaml:"reprobe_interval,omitempty"`
	StallTimeout        time.Duration `yaml:"stall_timeout,omitempty"`
	PreferFastUpstreams bool          `yaml:"prefer_fast_upstreams,omitempty"`
}

// Race controls hedged requests for a registry.
type Race struct {
	Enabled     bool          `yaml:"enabled"`
	Delay       time.Duration `yaml:"delay"`
	MaxParallel int           `yaml:"max_parallel"`
}

// Breaker controls when an upstream is taken out of rotation.
type Breaker struct {
	Threshold int           `yaml:"threshold"`
	Cooldown  time.Duration `yaml:"cooldown"`
}

// Upstream is one user-configured Registry v2 endpoint.
// It is comparable, so the runtime can detect unchanged definitions with ==.
type Upstream struct {
	ID       string   `yaml:"id,omitempty"` // Legacy label; URL is the upstream identity.
	URL      string   `yaml:"url"`
	Disabled bool     `yaml:"disabled,omitempty"`
	Timeouts Timeouts `yaml:"timeouts"`
	Auth     Auth     `yaml:"auth"`
	TLS      TLS      `yaml:"tls,omitempty"`
}

// Timeouts bounds one upstream attempt.
type Timeouts struct {
	// Connect limits establishing the connection: the TCP dial and the TLS handshake.
	Connect time.Duration `yaml:"connect"`
	// FirstByte limits the wait for response headers.
	FirstByte time.Duration `yaml:"first_byte"`
	// Overall limits a whole metadata request. Blob transfers are not bounded by it.
	Overall time.Duration `yaml:"overall"`
}

// Auth selects how requests to an upstream are authenticated.
type Auth struct {
	Type     string `yaml:"type"`
	Username string `yaml:"username,omitempty"`
	// Password is a secret reference such as env:NAME or file:/path, never a literal.
	Password string `yaml:"password,omitempty"`
}

// TLS holds per-upstream transport security options.
type TLS struct {
	CAFile             string `yaml:"ca_file,omitempty"`
	InsecureSkipVerify bool   `yaml:"insecure_skip_verify,omitempty"`
}

// Default returns a fresh configuration with the built-in defaults applied.
func Default() Config {
	c := Config{Registries: map[string]Registry{ociapi.DefaultAlias: {Race: Race{Enabled: true}, Adaptive: Adaptive{Enabled: true}}}}
	c.ApplyDefaults()
	return c
}

// ApplyDefaults fills every unset field with its default value.
func (c *Config) ApplyDefaults() {
	if c.Version == 0 {
		c.Version = SchemaVersion
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.Registries == nil {
		c.Registries = map[string]Registry{}
	}
	for alias, reg := range c.Registries {
		reg.applyDefaults(alias)
		c.Registries[alias] = reg
	}
}

func (r *Registry) applyDefaults(alias string) {
	if r.Adaptive.Window == 0 {
		r.Adaptive.Window = 10 * time.Second
	}
	if r.Adaptive.MinBytesPerSecond == 0 {
		r.Adaptive.MinBytesPerSecond = 256 * 1024
	}
	if r.Adaptive.ProbeTimeout == 0 {
		r.Adaptive.ProbeTimeout = 5 * time.Second
	}
	if r.Adaptive.MaxSwitches == 0 {
		r.Adaptive.MaxSwitches = 3
	}
	if r.Adaptive.MaxParallel == 0 {
		r.Adaptive.MaxParallel = 1
	}
	if r.Origin == "" {
		r.Origin = defaultOrigin(alias)
	}
	if r.Race.Delay == 0 {
		r.Race.Delay = defaultRaceDelay
	}
	if r.Race.MaxParallel == 0 {
		r.Race.MaxParallel = defaultRaceParallel
	}
	if r.Breaker.Threshold == 0 {
		r.Breaker.Threshold = defaultBreakerThreshold
	}
	if r.Breaker.Cooldown == 0 {
		r.Breaker.Cooldown = defaultBreakerCooldown
	}
	for i := range r.Upstreams {
		u := &r.Upstreams[i]
		if u.Timeouts.Connect == 0 {
			u.Timeouts.Connect = defaultConnect
		}
		if u.Timeouts.FirstByte == 0 {
			u.Timeouts.FirstByte = defaultFirstByte
		}
		if u.Timeouts.Overall == 0 {
			u.Timeouts.Overall = defaultOverall
		}
		if u.Auth.Type == "" {
			u.Auth.Type = AuthNone
		}
	}
}

func defaultOrigin(alias string) string {
	if alias == ociapi.DefaultAlias {
		return dockerHubOrigin
	}
	return "https://" + alias
}

// Validate reports every problem it finds, not just the first one.
func (c Config) Validate() error {
	var errs []error
	if _, err := c.LoggingLevel(); err != nil {
		errs = append(errs, err)
	}
	if c.Version != SchemaVersion {
		errs = append(errs, fmt.Errorf("unsupported config version %d (want %d)", c.Version, SchemaVersion))
	}
	errs = append(errs, validateListen("listen", c.Listen, false))
	if c.Advertise != "" {
		errs = append(errs, validateListen("advertise", c.Advertise, true))
	}
	for _, alias := range slices.Sorted(maps.Keys(c.Registries)) {
		errs = append(errs, validateRegistry(alias, c.Registries[alias]))
	}
	return errors.Join(errs...)
}

// LoggingLevel defaults to info without adding a field to generated configuration.
func (c Config) LoggingLevel() (slog.Level, error) {
	if c.LogLevel == "" {
		return slog.LevelInfo, nil
	}
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.LogLevel)); err != nil {
		return 0, fmt.Errorf("log_level: %w", err)
	}
	return level, nil
}

// ProxyURL returns the address dockerd should use to reach the proxy.
// Advertise wins. Otherwise the listen address is used, with wildcard hosts
// mapped to loopback, because a wildcard is not a connectable address.
func (c Config) ProxyURL() string {
	if c.Advertise != "" {
		return "http://" + c.Advertise
	}
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return "http://" + c.Listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Clone returns a deep copy, so callers can edit it without touching shared state.
func (c Config) Clone() Config {
	out := c
	out.Registries = make(map[string]Registry, len(c.Registries))
	for alias, reg := range c.Registries {
		reg.Upstreams = slices.Clone(reg.Upstreams)
		out.Registries[alias] = reg
	}
	return out
}

func validateRegistry(alias string, r Registry) error {
	var errs []error
	wrap := func(err error) error { return fmt.Errorf("registry %s: %w", alias, err) }
	if r.Adaptive.Enabled && (r.Adaptive.Window <= 0 || r.Adaptive.MinBytesPerSecond <= 0 || r.Adaptive.ProbeTimeout <= 0 || r.Adaptive.MaxSwitches < 1) {
		errs = append(errs, wrap(errors.New("adaptive window, min_bytes_per_second, probe_timeout and max_switches must be positive")))
	}
	if r.Adaptive.MaxParallel < 0 || r.Adaptive.ReprobeInterval < 0 || r.Adaptive.StallTimeout < 0 {
		errs = append(errs, wrap(errors.New("adaptive max_parallel, reprobe_interval and stall_timeout cannot be negative")))
	}

	if !ociapi.ValidAlias(alias) {
		errs = append(errs, wrap(fmt.Errorf("alias must be a host-like name without a port, and not %q", "v2")))
	}
	if err := validateBaseURL(r.Origin); err != nil {
		errs = append(errs, wrap(fmt.Errorf("origin: %w", err)))
	}
	if r.Race.Enabled {
		if r.Race.Delay <= 0 {
			errs = append(errs, wrap(errors.New("race.delay must be positive")))
		}
		if r.Race.MaxParallel < 2 {
			errs = append(errs, wrap(errors.New("race.max_parallel must be at least 2 when racing is enabled")))
		}
	}
	if r.Breaker.Threshold < 1 {
		errs = append(errs, wrap(errors.New("breaker.threshold must be at least 1")))
	}
	if r.Breaker.Cooldown <= 0 {
		errs = append(errs, wrap(errors.New("breaker.cooldown must be positive")))
	}

	seen := make(map[string]bool, len(r.Upstreams))
	for i, u := range r.Upstreams {
		if u.ID != "" && seen[u.ID] {
			errs = append(errs, wrap(fmt.Errorf("duplicate upstream id %q", u.ID)))
		}
		seen[u.ID] = true
		if err := validateUpstream(u); err != nil {
			errs = append(errs, wrap(fmt.Errorf("upstream #%d (%s): %w", i+1, u.ID, err)))
		}
	}
	return errors.Join(errs...)
}

func validateUpstream(u Upstream) error {
	var errs []error
	if u.ID != "" && !upstreamIDPattern.MatchString(u.ID) {
		errs = append(errs, fmt.Errorf("id %q must be 1-63 letters, digits, '-' or '_'", u.ID))
	}
	if err := validateBaseURL(u.URL); err != nil {
		errs = append(errs, fmt.Errorf("url: %w", err))
	}
	if u.Timeouts.Connect <= 0 {
		errs = append(errs, errors.New("timeouts.connect must be positive"))
	}
	if u.Timeouts.FirstByte <= 0 {
		errs = append(errs, errors.New("timeouts.first_byte must be positive"))
	}
	if u.Timeouts.Overall <= 0 {
		errs = append(errs, errors.New("timeouts.overall must be positive"))
	}
	if err := validateAuth(u.Auth); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func validateAuth(a Auth) error {
	switch a.Type {
	case AuthNone:
		if a.Username != "" || a.Password != "" {
			return errors.New("auth type none does not take credentials")
		}
	case AuthBasic:
		if a.Username == "" || a.Password == "" {
			return errors.New("auth type basic requires username and password")
		}
	case AuthToken:
		if a.Username == "" && a.Password != "" {
			return errors.New("auth type token needs a username when a password is set")
		}
		if a.Username != "" && a.Password == "" {
			return errors.New("auth type token needs a password when a username is set")
		}
	default:
		return fmt.Errorf("unknown auth type %q (want none, basic or token)", a.Type)
	}
	if a.Password != "" {
		if err := secret.ValidateRef(a.Password); err != nil {
			return fmt.Errorf("auth password: %w", err)
		}
	}
	return nil
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return fmt.Errorf("URL %q must use http or https", raw)
	case u.Host == "":
		return fmt.Errorf("URL %q has no host", raw)
	case u.User != nil:
		return fmt.Errorf("URL %q must not contain credentials; use auth settings", raw)
	case u.RawQuery != "" || u.Fragment != "":
		return fmt.Errorf("URL %q must not contain a query or fragment", raw)
	}
	return nil
}

// validateListen checks a host:port value. Advertise addresses must name a
// concrete host, because dockerd has to connect to them.
func validateListen(field, addr string, requireHost bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s %q: %w", field, addr, err)
	}
	if requireHost && host == "" {
		return fmt.Errorf("%s %q must include a concrete host", field, addr)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("%s %q: port must be between 1 and 65535", field, addr)
	}
	return nil
}
