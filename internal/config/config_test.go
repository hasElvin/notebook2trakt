package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseDotEnv(t *testing.T) {
	in := `
# comment
TRAKT_CLIENT_ID=abc123
export GEMINI_MODEL="gemini-flash"
QUOTED='single quoted # not a comment'
INLINE=value # trailing comment
EMPTY=
SPACES =  padded
`
	got, err := parseDotEnv(bufio.NewScanner(strings.NewReader(in)))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"TRAKT_CLIENT_ID": "abc123",
		"GEMINI_MODEL":    "gemini-flash",
		"QUOTED":          "single quoted # not a comment",
		"INLINE":          "value",
		"EMPTY":           "",
		"SPACES":          "padded",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d keys, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestParseDotEnvInvalid(t *testing.T) {
	if _, err := parseDotEnv(bufio.NewScanner(strings.NewReader("NOEQUALS"))); err == nil {
		t.Fatal("expected error for line without '='")
	}
}

func TestLoadEnvOverridesDotEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	content := "TRAKT_CLIENT_ID=from-file\nGEMINI_API_KEY=file-key\nDATA_DIR=/tmp/x\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// t.Setenv restores values after the test; LoadDotEnv's os.Setenv calls
	// for keys registered here are restored as well.
	t.Setenv("TRAKT_CLIENT_ID", "from-env")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("DATA_DIR", "")
	_ = os.Unsetenv("GEMINI_API_KEY")
	_ = os.Unsetenv("DATA_DIR")

	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.TraktClientID != "from-env" {
		t.Errorf("TraktClientID = %q, want env value", c.TraktClientID)
	}
	if c.GeminiAPIKey != "file-key" {
		t.Errorf("GeminiAPIKey = %q, want file value", c.GeminiAPIKey)
	}
	if c.TraktAPIURL != DefaultTraktAPIURL || c.TraktAuthURL != DefaultTraktAuthURL {
		t.Errorf("unexpected default URLs: %q %q", c.TraktAPIURL, c.TraktAuthURL)
	}
	if c.TokenPath() != filepath.Join("/tmp/x", "trakt_token.json") {
		t.Errorf("TokenPath = %q", c.TokenPath())
	}
}

func TestLoadMissingFileIsOK(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.env")); err != nil {
		t.Fatalf("missing .env should not fail: %v", err)
	}
}

func TestRequireTrakt(t *testing.T) {
	c := &Config{TraktRedirectURI: DefaultRedirectURI}
	if err := c.RequireTrakt(); err == nil {
		t.Fatal("expected error without client id")
	}
	c.TraktClientID = "id"
	if err := c.RequireTrakt(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}
