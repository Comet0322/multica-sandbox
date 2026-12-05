package main

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sandbox-gateway/internal/pgtest"
)

func TestKeyCommandRefusesBadArguments(t *testing.T) {
	env := func(string) string { return "" }
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no subcommand":   {[]string{"key"}, "usage"},
		"no key file":     {[]string{"key", "set", "-email", "a@b.c"}, "never taken from the command line"},
		"a key on argv":   {[]string{"key", "set", "-email", "a@b.c", "-key", "sk-litellm"}, "flag provided but not defined: -key"},
		"no email":        {[]string{"key", "delete"}, "-email is required"},
		"unknown command": {[]string{"serve-all"}, "unknown command"},
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), tc.args, env, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run(%q) = %v, want an error with %q", tc.args, err, tc.want)
			}
		})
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
	} {
		t.Run(name, func(t *testing.T) {
			err := run(t.Context(), nil, func(k string) string { return tc.env[k] }, &bytes.Buffer{}, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("serve = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestKeySetAndDelete(t *testing.T) {
	url, conn := pgtest.Schema(t)
	dir := t.TempDir()
	write := func(name, s string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	settings := map[string]string{
		"GATEWAY_DATABASE_URL_FILE": write("db-url", url+"\n"),
		"GATEWAY_SEAL_KEY_FILE":     write("seal", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))+"\n"),
	}
	env := func(k string) string { return settings[k] }
	keyFile := write("key", "sk-litellm-cmd\n")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"key", "set", "-email", "ana@example.com", "-key-file", keyFile}, env, &out, &out); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM llm_key WHERE email = 'ana@example.com'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("llm_key holds %d rows (%v)", n, err)
	}
	if err := run(t.Context(), []string{"key", "delete", "-email", "ana@example.com"}, env, &out, &out); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"key", "delete", "-email", "ana@example.com"}, env, &out, &out); err == nil {
		t.Error("deleting a key that is gone succeeded")
	}
	if strings.Contains(out.String(), "sk-litellm-cmd") {
		t.Errorf("the output carries the key: %s", out.String())
	}
}
