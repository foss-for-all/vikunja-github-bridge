package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The shipped example must stay loadable: it is the only starting point a
// deployment has (DoD).
func TestLoadExample(t *testing.T) {
	c, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatalf("load example: %v", err)
	}
	if c.Listen != "0.0.0.0:8088" {
		t.Errorf("listen = %q, want a wildcard bind so the container is reachable", c.Listen)
	}
	if c.DBPath != "/data/ghvk.db" {
		t.Errorf("db_path = %q, want /data/ghvk.db", c.DBPath)
	}
	if c.Debounce.D().Seconds() != 10 {
		t.Errorf("debounce = %v, want 10s", c.Debounce.D())
	}
	owner, name := c.Mappings[0].Split()
	if owner != "example-org" || name != "example-repo" {
		t.Errorf("repo split = %q/%q", owner, name)
	}
}

const base = `
listen: "0.0.0.0:8088"
db_path: "/data/ghvk.db"
log_level: "info"
debounce: "10s"
reconcile_interval: "15m"
reconcile_lookback: "5m"
queue_max: 10000
github:
  api_base: "https://api.github.com"
  token_env: "T"
  webhook_secret_env: "S"
  bot_login: "bot"
vikunja:
  api_base: "http://vikunja:3456/api/v1"
  token_env: "VT"
  webhook_secret_env: "VS"
  bot_username: "gh-bridge"
mappings:
  - repo: "o/r"
    project_id: 1
    buckets:
      todo: { id: 1, label: "" }
      done: { id: 4, label: "" }
    default_bucket: "todo"
`

func loadString(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestLoadRejects(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		// A silently ignored typo is only discovered in production (SPEC 5).
		{"unknown key", base + "\nunknown_key: 1\n", "unknown_key"},
		{"bad duration", strings.Replace(base, `debounce: "10s"`, `debounce: "ten"`, 1), "duration"},
		{"bad repo", strings.Replace(base, `repo: "o/r"`, `repo: "no-slash"`, 1), "owner/name"},
		{"default bucket missing", strings.Replace(base, `default_bucket: "todo"`, `default_bucket: "backlog"`, 1), "not in buckets"},
		{"no done bucket", strings.Replace(base, "      done: { id: 4, label: \"\" }\n", "", 1), `"done"`},
		{"bad log level", strings.Replace(base, `log_level: "info"`, `log_level: "verbose"`, 1), "log_level"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadString(t, tc.yaml)
			if err == nil {
				t.Fatal("want error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestDuplicateMappings(t *testing.T) {
	dup := base + `
  - repo: "o/r"
    project_id: 1
    buckets:
      todo: { id: 9, label: "" }
      done: { id: 10, label: "" }
    default_bucket: "todo"
`
	_, err := loadString(t, dup)
	if err == nil {
		t.Fatal("want error for duplicate repo and project_id")
	}
	for _, want := range []string{`repo "o/r" is duplicated`, "project_id 1 is duplicated"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestDuplicateBucketIDs(t *testing.T) {
	_, err := loadString(t, strings.Replace(base, "done: { id: 4", "done: { id: 1", 1))
	if err == nil || !strings.Contains(err.Error(), "share id 1") {
		t.Fatalf("want duplicate bucket id error, got %v", err)
	}
}

// Every missing variable is reported at once so one restart fixes them all.
func TestResolveSecretsReportsAllMissing(t *testing.T) {
	c, err := loadString(t, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("T", "tok")
	t.Setenv("S", "")
	_, err = ResolveSecrets(c)
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{"S", "VT", "VS"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "tok") {
		t.Error("secret value leaked into the error")
	}

	t.Setenv("S", "s")
	t.Setenv("VT", "vt")
	t.Setenv("VS", "vs")
	got, err := ResolveSecrets(c)
	if err != nil {
		t.Fatal(err)
	}
	if got.GitHubToken != "tok" || got.VikunjaWebhook != "vs" {
		t.Errorf("resolved secrets are wrong: %+v", got)
	}
}

// Split must not panic on a Config that never went through Validate.
func TestSplitOnMalformedRepo(t *testing.T) {
	for _, repo := range []string{"", "no-slash", "/leading", "trailing/"} {
		owner, name := Mapping{Repo: repo}.Split()
		_ = owner
		_ = name
	}
}
