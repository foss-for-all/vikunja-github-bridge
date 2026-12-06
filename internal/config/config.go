// Package config loads and validates the YAML configuration.
//
// Secrets never live in the file: it carries only environment variable names
// (SPEC 5). Resolution happens separately in ResolveSecrets so that a Config
// value is always safe to log.
package config

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration decodes YAML strings such as "10s" into a time.Duration.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return fmt.Errorf("expected a duration string such as \"10s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// D returns the underlying time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

type Config struct {
	Listen   string `yaml:"listen"`
	DBPath   string `yaml:"db_path"`
	LogLevel string `yaml:"log_level"`

	Debounce          Duration `yaml:"debounce"`
	ReconcileInterval Duration `yaml:"reconcile_interval"`
	ReconcileLookback Duration `yaml:"reconcile_lookback"`
	QueueMax          int      `yaml:"queue_max"`

	GitHub   GitHub    `yaml:"github"`
	Vikunja  Vikunja   `yaml:"vikunja"`
	Mappings []Mapping `yaml:"mappings"`
	Users    []User    `yaml:"users"`
}

type GitHub struct {
	APIBase          string `yaml:"api_base"`
	TokenEnv         string `yaml:"token_env"`
	WebhookSecretEnv string `yaml:"webhook_secret_env"`
	BotLogin         string `yaml:"bot_login"`
}

type Vikunja struct {
	APIBase          string `yaml:"api_base"`
	TokenEnv         string `yaml:"token_env"`
	WebhookSecretEnv string `yaml:"webhook_secret_env"`
	BotUsername      string `yaml:"bot_username"`
}

type Mapping struct {
	Repo      string `yaml:"repo"`
	ProjectID int64  `yaml:"project_id"`
	// Empty means autodetect at startup via the Vikunja API (SPEC 5).
	KanbanViewID int64 `yaml:"kanban_view_id"`

	Buckets       map[string]Bucket `yaml:"buckets"`
	DefaultBucket string            `yaml:"default_bucket"`
	Labels        map[string]int64  `yaml:"labels"`
}

type Bucket struct {
	ID int64 `yaml:"id"`
	// Empty label means the bucket carries no GitHub label.
	Label string `yaml:"label"`
}

type User struct {
	GitHub  string `yaml:"github"`
	Vikunja string `yaml:"vikunja"`
}

// Split returns the owner and name halves of Repo. Validate rejects a malformed
// value at startup, but a Config built in code has had no such pass, so this
// returns empty strings rather than slicing past the end.
func (m Mapping) Split() (owner, name string) {
	owner, name, _ = strings.Cut(m.Repo, "/")
	return owner, name
}

// Load reads and validates the config at path.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec := yaml.NewDecoder(f)
	// A typo in a key must fail at startup, not silently at runtime (SPEC 5).
	dec.KnownFields(true)

	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

var logLevels = map[string]bool{"debug": true, "info": true, "warn": true, "error": true}

func (c *Config) Validate() error {
	var errs []string
	bad := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if c.Listen == "" {
		bad("listen is required")
	}
	if c.DBPath == "" {
		bad("db_path is required")
	}
	if !logLevels[c.LogLevel] {
		bad("log_level %q must be one of debug, info, warn, error", c.LogLevel)
	}
	if c.Debounce <= 0 {
		bad("debounce must be positive")
	}
	if c.ReconcileInterval <= 0 {
		bad("reconcile_interval must be positive")
	}
	if c.ReconcileLookback <= 0 {
		bad("reconcile_lookback must be positive")
	}
	if c.QueueMax <= 0 {
		bad("queue_max must be positive")
	}

	for k, v := range map[string]string{
		"github.api_base":            c.GitHub.APIBase,
		"github.token_env":           c.GitHub.TokenEnv,
		"github.webhook_secret_env":  c.GitHub.WebhookSecretEnv,
		"github.bot_login":           c.GitHub.BotLogin,
		"vikunja.api_base":           c.Vikunja.APIBase,
		"vikunja.token_env":          c.Vikunja.TokenEnv,
		"vikunja.webhook_secret_env": c.Vikunja.WebhookSecretEnv,
		"vikunja.bot_username":       c.Vikunja.BotUsername,
	} {
		if v == "" {
			bad("%s is required", k)
		}
	}

	if len(c.Mappings) == 0 {
		bad("at least one mapping is required")
	}
	repos := map[string]bool{}
	projects := map[int64]bool{}
	for i, m := range c.Mappings {
		at := fmt.Sprintf("mappings[%d]", i)

		if strings.Count(m.Repo, "/") != 1 || strings.HasPrefix(m.Repo, "/") || strings.HasSuffix(m.Repo, "/") {
			bad("%s.repo %q must be owner/name", at, m.Repo)
		} else if repos[m.Repo] {
			bad("%s.repo %q is duplicated", at, m.Repo)
		} else {
			repos[m.Repo] = true
		}

		if m.ProjectID <= 0 {
			bad("%s.project_id is required", at)
		} else if projects[m.ProjectID] {
			bad("%s.project_id %d is duplicated", at, m.ProjectID)
		} else {
			projects[m.ProjectID] = true
		}

		if len(m.Buckets) == 0 {
			bad("%s.buckets is required", at)
		}
		ids := map[int64]string{}
		for _, name := range sortedKeys(m.Buckets) {
			b := m.Buckets[name]
			if b.ID <= 0 {
				bad("%s.buckets.%s.id is required", at, name)
				continue
			}
			if prev, ok := ids[b.ID]; ok {
				bad("%s.buckets.%s and .%s share id %d", at, prev, name, b.ID)
			}
			ids[b.ID] = name
		}
		if _, ok := m.Buckets["done"]; !ok {
			bad("%s.buckets must define \"done\"; it drives issue close", at)
		}
		if m.DefaultBucket == "" {
			bad("%s.default_bucket is required", at)
		} else if _, ok := m.Buckets[m.DefaultBucket]; !ok {
			bad("%s.default_bucket %q is not in buckets", at, m.DefaultBucket)
		}
		for _, name := range sortedKeys(m.Labels) {
			if m.Labels[name] <= 0 {
				bad("%s.labels.%s must be a positive vikunja label id", at, name)
			}
		}
	}

	// Only the GitHub side must be unique. Two GitHub accounts legitimately
	// map to one Vikunja user when the same person holds both.
	seen := map[string]bool{}
	for i, u := range c.Users {
		if u.GitHub == "" || u.Vikunja == "" {
			bad("users[%d] needs both github and vikunja", i)
			continue
		}
		if seen[u.GitHub] {
			bad("users[%d].github %q is duplicated", i, u.GitHub)
		}
		seen[u.GitHub] = true
	}

	if len(errs) > 0 {
		return fmt.Errorf("invalid config:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// Secrets holds resolved credentials. Never log or serialize this.
type Secrets struct {
	GitHubToken    string
	GitHubWebhook  string
	VikunjaToken   string
	VikunjaWebhook string
}

// ResolveSecrets reads every *_env variable, reporting all missing ones at once
// so a misconfigured deployment is fixed in a single pass.
func ResolveSecrets(c *Config) (*Secrets, error) {
	var missing []string
	get := func(name string) string {
		v, ok := os.LookupEnv(name)
		if !ok || v == "" {
			missing = append(missing, name)
		}
		return v
	}
	s := &Secrets{
		GitHubToken:    get(c.GitHub.TokenEnv),
		GitHubWebhook:  get(c.GitHub.WebhookSecretEnv),
		VikunjaToken:   get(c.Vikunja.TokenEnv),
		VikunjaWebhook: get(c.Vikunja.WebhookSecretEnv),
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	return s, nil
}
