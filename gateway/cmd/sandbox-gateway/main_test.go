package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-gateway/internal/pgtest"
)

func TestRunRefusesACommand(t *testing.T) {
	// The key subcommand is gone: an administrator keeps the keys.
	for _, args := range [][]string{{"key", "set", "-email", "a@b.c"}, {"serve-all"}} {
		err := run(t.Context(), args, func(string) string { return "" }, &bytes.Buffer{}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Errorf("run(%q) = %v, want unknown command", args, err)
		}
	}
}

func TestServeRefusesBadSettings(t *testing.T) {
	llm := "http://litellm.example:4000"
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no LLM upstream":                  {map[string]string{}, "GATEWAY_LLM_UPSTREAM is required"},
		"an LLM upstream not http":         {map[string]string{"GATEWAY_LLM_UPSTREAM": "litellm:4000"}, "GATEWAY_LLM_UPSTREAM must be an http(s) URL"},
		"a GitLab URL without a token":     {map[string]string{"GATEWAY_LLM_UPSTREAM": llm, "GATEWAY_GITLAB_URL": "http://gitlab.example"}, "GATEWAY_GITLAB_TOKEN_FILE is required"},
		"a GitLab URL that is not http(s)": {map[string]string{"GATEWAY_LLM_UPSTREAM": llm, "GATEWAY_GITLAB_URL": "ssh://gitlab.example"}, "GATEWAY_GITLAB_URL must be an http(s) URL"},
		"a resolve URL without its key":    {map[string]string{"GATEWAY_LLM_UPSTREAM": llm, "GATEWAY_SANDBOX_RESOLVE_URL": "http://sandbox-service:8090"}, "GATEWAY_SANDBOX_RESOLVER_KEY_FILE is required"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), nil, func(k string) string { return tc.env[k] }, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("serve = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// The key table's settings: its connection is required, and a table the
// gateway cannot read stops it at start, naming the table.
func TestServeRefusesAKeyTableItCannotRead(t *testing.T) {
	url, _ := pgtest.Schema(t)
	dbURL := filepath.Join(t.TempDir(), "db-url")
	if err := os.WriteFile(dbURL, []byte(url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := map[string]string{"GATEWAY_LLM_UPSTREAM": "http://litellm.example:4000", "GATEWAY_MULTICA_DATABASE_URL_FILE": dbURL}
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"no key database": {map[string]string{}, "GATEWAY_KEYS_DATABASE_URL_FILE is required"},
		"no such table": {map[string]string{"GATEWAY_KEYS_DATABASE_URL_FILE": dbURL, "GATEWAY_KEYS_TABLE": "admin.member_keys"},
			"read the key table admin.member_keys (email, key)"},
	} {
		t.Run(name, func(t *testing.T) {
			env := func(k string) string {
				if v, ok := tc.env[k]; ok {
					return v
				}
				return base[k]
			}
			err := run(t.Context(), nil, env, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("serve = %v, want an error with %q", err, tc.want)
			}
		})
	}
}
