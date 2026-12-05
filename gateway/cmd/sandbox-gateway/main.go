// Command sandbox-gateway serves agents in locked sandboxes an LLM with the
// key of the member behind their task, git on the repositories of their
// task's project, and an MCP for merge requests and CI status; it keeps the
// members' LLM keys.
//
//	sandbox-gateway                                   serve (settings in README.md)
//	sandbox-gateway key set -email E -provider P -key-file F
//	sandbox-gateway key delete -email E -provider P
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"sandbox-gateway/forge"
	"sandbox-gateway/git"
	"sandbox-gateway/keys"
	"sandbox-gateway/llm"
	"sandbox-gateway/mcp"
	"sandbox-gateway/multica"
	"sandbox-gateway/policy"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox-gateway:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, env func(string) string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "key" {
		return keyCommand(ctx, args[1:], env, stdout)
	}
	if len(args) > 0 {
		return fmt.Errorf("unknown command %q", args[0])
	}
	return serve(ctx, env, stdout, stderr)
}

// secretFile reads the file the setting name names, trimmed.
func secretFile(env func(string) string, name string) (string, error) {
	path := env(name)
	if path == "" {
		return "", fmt.Errorf("%s is required", name)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s: the file is empty", name)
	}
	return s, nil
}

func openKeys(ctx context.Context, env func(string) string) (*keys.Store, error) {
	dbURL, err := secretFile(env, "GATEWAY_DATABASE_URL_FILE")
	if err != nil {
		return nil, err
	}
	sealB64, err := secretFile(env, "GATEWAY_SEAL_KEY_FILE")
	if err != nil {
		return nil, err
	}
	seal, err := base64.StdEncoding.DecodeString(sealB64)
	if err != nil || len(seal) != 32 {
		return nil, errors.New("GATEWAY_SEAL_KEY_FILE must hold 32 bytes in base64 (openssl rand -base64 32)")
	}
	return keys.Open(ctx, dbURL, seal)
}

func upstream(env func(string) string, name, fallback string) (*url.URL, error) {
	s := env(name)
	if s == "" {
		s = fallback
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s must be an http(s) URL, got %q", name, s)
	}
	return u, nil
}

// forgeSettings reads the GitLab settings; a nil URL means none is set.
func forgeSettings(env func(string) string) (base *url.URL, token, repoHost string, err error) {
	if env("GATEWAY_GITLAB_URL") == "" {
		return nil, "", "", nil
	}
	if base, err = upstream(env, "GATEWAY_GITLAB_URL", ""); err != nil {
		return nil, "", "", err
	}
	if token, err = secretFile(env, "GATEWAY_GITLAB_TOKEN_FILE"); err != nil {
		return nil, "", "", err
	}
	repoHost = env("GATEWAY_GITLAB_REPO_HOST")
	if repoHost == "" {
		repoHost = base.Hostname()
	}
	return base, token, repoHost, nil
}

func serve(ctx context.Context, env func(string) string, stdout, stderr io.Writer) error {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	audit := slog.New(slog.NewJSONHandler(stdout, nil))
	listen := env("GATEWAY_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	anthropic, err := upstream(env, "GATEWAY_ANTHROPIC_UPSTREAM", "https://api.anthropic.com")
	if err != nil {
		return err
	}
	openai, err := upstream(env, "GATEWAY_OPENAI_UPSTREAM", "https://api.openai.com")
	if err != nil {
		return err
	}
	forgeURL, forgeToken, repoHost, err := forgeSettings(env)
	if err != nil {
		return err
	}
	multicaURL, err := secretFile(env, "GATEWAY_MULTICA_DATABASE_URL_FILE")
	if err != nil {
		return err
	}
	tasks, err := multica.Open(ctx, multicaURL)
	if err != nil {
		return err
	}
	defer tasks.Close()
	store, err := openKeys(ctx, env)
	if err != nil {
		return err
	}
	defer store.Close()

	mux := http.NewServeMux()
	mux.Handle("/llm/", llm.New(llm.Config{
		Tasks:     tasks,
		Keys:      store,
		Upstreams: map[policy.Provider]*url.URL{policy.Anthropic: anthropic, policy.OpenAI: openai},
		Audit:     audit,
		Log:       log,
	}))
	if forgeURL != nil {
		mux.Handle("/git/", git.New(git.Config{
			Tasks: tasks, Forge: forgeURL, Token: forgeToken, RepoHost: repoHost, Audit: audit, Log: log,
		}))
		mux.Handle("/mcp", mcp.New(mcp.Config{
			Tasks: tasks, Forge: forge.New(forgeURL, forgeToken, nil), RepoHost: repoHost, Audit: audit, Log: log,
		}))
		log.Info("serving git and MCP", "gitlab", forgeURL.String(), "repo_host", repoHost)
	} else {
		log.Info("GATEWAY_GITLAB_URL is unset: no git, no MCP")
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("serving", "listen", listen, "anthropic", anthropic.String(), "openai", openai.String())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}

func keyCommand(ctx context.Context, args []string, env func(string) string, stdout io.Writer) error {
	if len(args) == 0 || (args[0] != "set" && args[0] != "delete") {
		return errors.New("usage: key set -email E -provider P -key-file F | key delete -email E -provider P")
	}
	fs := flag.NewFlagSet("key "+args[0], flag.ContinueOnError)
	email := fs.String("email", "", "the member's email in Multica")
	provider := fs.String("provider", "", "anthropic or openai")
	keyFile := fs.String("key-file", "", "the file that holds the key (set only)")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	p := policy.Provider(*provider)
	if !slices.Contains(policy.Providers, p) {
		return fmt.Errorf("-provider must be one of %v", policy.Providers)
	}
	if !strings.Contains(*email, "@") {
		return errors.New("-email is required")
	}
	var key string
	if args[0] == "set" {
		if *keyFile == "" {
			return errors.New("-key-file is required: a key is never taken from the command line")
		}
		b, err := os.ReadFile(*keyFile)
		if err != nil {
			return err
		}
		if key = strings.TrimSpace(string(b)); key == "" {
			return fmt.Errorf("%s is empty", *keyFile)
		}
	}
	store, err := openKeys(ctx, env)
	if err != nil {
		return err
	}
	defer store.Close()
	if args[0] == "set" {
		if err := store.Set(ctx, *email, p, key); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "set the %s key of %s\n", p, *email)
		return nil
	}
	found, err := store.Delete(ctx, *email, p)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%s has no %s key", *email, p)
	}
	fmt.Fprintf(stdout, "deleted the %s key of %s\n", p, *email)
	return nil
}
