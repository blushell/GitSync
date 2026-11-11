// Package config loads gitsync settings from config.json.
//
// Lookup order (first file found wins):
//  1. $GITSYNC_CONFIG
//  2. config.json next to the gitsync executable (the GitSync repo itself)
//  3. <user config dir>/gitsync/config.json  (%AppData%\gitsync on Windows)
//
// The OPENROUTER_API_KEY environment variable always overrides api_key.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const DefaultStyle = `Use the Conventional Commits format: "type(scope): subject".
- type is one of: feat, fix, refactor, perf, docs, style, test, build, ci, chore.
- scope is optional: a short lowercase name of the area touched (e.g. auth, api, ui). Omit it if unclear.
- subject: imperative mood ("add", not "added"), lowercase first word, no trailing period, max 72 characters.
- For anything beyond a trivial change, add a blank line and then a body of 1-4 short bullet points ("- ") that explain what changed and why.
- No emojis. No markdown headings. Do not mention file names unless it adds clarity.`

type Config struct {
	APIKey string `json:"api_key"`
	// Models are tried in order. "openrouter/free" lets OpenRouter pick any available free model.
	Models []string `json:"models"`
	// When every model in Models fails, look up the current list of ":free" models and try a few.
	AutoDiscoverFreeModels bool `json:"auto_discover_free_models"`
	// Free-text instructions describing how commit messages should look.
	Style string `json:"style"`
	// Max characters of diff sent for a single file / for the whole request.
	MaxFileChars  int `json:"max_file_chars"`
	MaxTotalChars int `json:"max_total_chars"`
	// Files that are never sent to the model AND never committed (secrets).
	NeverSend []string `json:"never_send"`
	// Exceptions to NeverSend (e.g. .env.example).
	AllowSend []string `json:"allow_send"`
	// Files that are committed, but only summarized (name + line counts) for the model.
	SummarizeOnly []string `json:"summarize_only"`
	// Max number of commits the model may split changes into.
	MaxCommits int `json:"max_commits"`
	// Remote to push to. Empty = "origin", or the first remote.
	Remote         string `json:"remote"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	// How many models to ask at the same time; the first good answer wins.
	// Each one counts against OpenRouter's free daily request limit.
	Parallel int `json:"parallel"`
	// Reasoning effort for thinking models: "none", "minimal", "low", "medium", "high", or "default".
	ReasoningEffort string `json:"reasoning_effort"`
	// Save raw model replies to <temp>/gitsync-debug.log.
	Debug bool `json:"debug,omitempty"`

	// Path of the file this config was loaded from ("" if defaults only).
	Path string `json:"-"`
}

func Default() Config {
	return Config{
		Models:                 []string{"openrouter/free"},
		AutoDiscoverFreeModels: true,
		Style:                  DefaultStyle,
		MaxFileChars:           6000,
		MaxTotalChars:          40000,
		NeverSend: []string{
			".env", ".env.*", "*.env", "*.pem", "*.key", "*.p12", "*.pfx", "*.jks", "*.keystore",
			"id_rsa*", "id_ed25519*", "id_ecdsa*", ".npmrc", ".pypirc", ".netrc", "_netrc",
			"credentials.json", "*credentials*.json", "secrets.*", "*.secret", "*.tfstate", "*.tfstate.*",
		},
		AllowSend: []string{".env.example", ".env.sample", ".env.template", "*.env.example"},
		SummarizeOnly: []string{
			"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "bun.lockb", "go.sum", "Cargo.lock",
			"poetry.lock", "Pipfile.lock", "uv.lock", "composer.lock", "Gemfile.lock", "packages.lock.json",
			"*.min.js", "*.min.css", "*.map", "*.snap", "*.svg",
			"dist/", "build/", "out/", "bin/", "obj/", "node_modules/", "vendor/", ".next/", "coverage/",
			"*.designer.cs", "*.g.cs", "*.pb.go", "*_generated.*",
		},
		MaxCommits:      5,
		Parallel:        2,
		ReasoningEffort: "minimal",
		TimeoutSeconds:  120,
	}
}

// Candidates returns the config file locations in lookup order.
func Candidates() []string {
	var out []string
	if p := os.Getenv("GITSYNC_CONFIG"); p != "" {
		out = append(out, p)
	}
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		out = append(out, filepath.Join(filepath.Dir(exe), "config.json"))
	}
	if dir, err := os.UserConfigDir(); err == nil {
		out = append(out, filepath.Join(dir, "gitsync", "config.json"))
	}
	return out
}

func Load() (Config, error) {
	cfg := Default()
	for _, p := range Candidates() {
		data, err := os.ReadFile(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return cfg, fmt.Errorf("reading %s: %w", p, err)
		}
		// Unmarshal over the defaults so omitted keys keep their default values.
		if err := json.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing %s: %w", p, err)
		}
		cfg.Path = p
		break
	}
	if k := os.Getenv("OPENROUTER_API_KEY"); k != "" {
		cfg.APIKey = k
	}
	if len(cfg.Models) == 0 {
		cfg.Models = []string{"openrouter/free"}
	}
	if cfg.Style == "" {
		cfg.Style = DefaultStyle
	}
	if cfg.MaxFileChars <= 0 {
		cfg.MaxFileChars = 6000
	}
	if cfg.MaxTotalChars <= 0 {
		cfg.MaxTotalChars = 40000
	}
	if cfg.MaxCommits <= 0 {
		cfg.MaxCommits = 5
	}
	if cfg.Parallel <= 0 {
		cfg.Parallel = 1
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = 90
	}
	return cfg, nil
}

// WriteDefault writes a default config to path, refusing to overwrite.
func WriteDefault(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	}
	cfg := Default()
	cfg.APIKey = ""
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}
