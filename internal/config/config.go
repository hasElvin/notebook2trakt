// Package config loads settings from environment variables, optionally
// seeded from a local .env file. Real environment variables always win over
// values in the .env file.
package config

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Defaults for optional settings.
const (
	DefaultListenAddr  = "0.0.0.0:8080"
	DefaultDataDir     = "./data"
	DefaultRedirectURI = "http://localhost:8080/auth/callback"
	DefaultTraktAPIURL = "https://api.trakt.tv"
	// Trakt serves every OAuth route (authorize, token, device) from a
	// separate host; all other API calls go to api.trakt.tv.
	DefaultTraktAuthURL = "https://auth.trakt.tv"
)

// Config holds all runtime settings.
type Config struct {
	TraktClientID     string
	TraktClientSecret string // optional: PKCE apps have none
	TraktRedirectURI  string
	TraktAPIURL       string // override for tests / staging
	TraktAuthURL      string // override for tests / staging

	GeminiAPIKey   string
	GeminiModel    string
	GeminiThinking string // thinking level for Gemini 3 models

	ListenAddr  string
	DataDir     string
	AppPassword string
}

// Load reads the .env file at envPath (if it exists) into the process
// environment without overriding variables that are already set, then builds
// a Config from the environment. A missing .env file is not an error.
func Load(envPath string) (*Config, error) {
	if envPath != "" {
		if err := LoadDotEnv(envPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("load %s: %w", envPath, err)
		}
	}
	c := &Config{
		TraktClientID:     env("TRAKT_CLIENT_ID", ""),
		TraktClientSecret: env("TRAKT_CLIENT_SECRET", ""),
		TraktRedirectURI:  env("TRAKT_REDIRECT_URI", DefaultRedirectURI),
		TraktAPIURL:       strings.TrimRight(env("TRAKT_API_URL", DefaultTraktAPIURL), "/"),
		TraktAuthURL:      strings.TrimRight(env("TRAKT_AUTH_URL", DefaultTraktAuthURL), "/"),
		GeminiAPIKey:      env("GEMINI_API_KEY", ""),
		GeminiModel:       env("GEMINI_MODEL", ""),
		GeminiThinking:    env("GEMINI_THINKING", ""),
		ListenAddr:        env("LISTEN_ADDR", DefaultListenAddr),
		DataDir:           env("DATA_DIR", DefaultDataDir),
		AppPassword:       env("APP_PASSWORD", ""),
	}
	return c, nil
}

// RequireTrakt reports which Trakt settings are missing, if any.
func (c *Config) RequireTrakt() error {
	if c.TraktClientID == "" {
		return errors.New("TRAKT_CLIENT_ID is not set (add it to .env)")
	}
	if c.TraktRedirectURI == "" {
		return errors.New("TRAKT_REDIRECT_URI is not set (add it to .env)")
	}
	return nil
}

// RequireGemini reports whether the Gemini API key is missing.
func (c *Config) RequireGemini() error {
	if c.GeminiAPIKey == "" {
		return errors.New("GEMINI_API_KEY is not set (add it to .env)")
	}
	return nil
}

// TokenPath is where the Trakt OAuth token is stored.
func (c *Config) TokenPath() string {
	return filepath.Join(c.DataDir, "trakt_token.json")
}

// DBPath is the SQLite database file.
func (c *Config) DBPath() string { return filepath.Join(c.DataDir, "n2t.db") }

// PhotoDir holds uploaded page photos.
func (c *Config) PhotoDir() string { return filepath.Join(c.DataDir, "pages") }

// EnsureDataDir creates DATA_DIR with owner-only permissions.
func (c *Config) EnsureDataDir() error {
	return os.MkdirAll(c.DataDir, 0o700)
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// LoadDotEnv parses a simple KEY=VALUE file and sets variables that are not
// already present in the environment. Supports comments (#), blank lines,
// an optional "export " prefix, and single or double quoted values.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	vals, err := parseDotEnv(bufio.NewScanner(f))
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for k, v := range vals {
		if _, exists := os.LookupEnv(k); exists {
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return nil
}

func parseDotEnv(sc *bufio.Scanner) (map[string]string, error) {
	out := map[string]string{}
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		key = strings.TrimSpace(key)
		if key == "" {
			return nil, fmt.Errorf("line %d: empty key", lineNo)
		}
		val = strings.TrimSpace(val)
		switch {
		case len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0]:
			val = val[1 : len(val)-1]
		default:
			// Strip trailing inline comment for unquoted values: KEY=abc # note
			if i := strings.Index(val, " #"); i >= 0 {
				val = strings.TrimSpace(val[:i])
			}
		}
		out[key] = val
	}
	return out, sc.Err()
}
