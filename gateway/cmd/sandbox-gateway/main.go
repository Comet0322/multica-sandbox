// Command sandbox-gateway serves agents in locked sandboxes an LLM with the
// key of the member behind their task, read from a table an administrator
// keeps, git on the repositories of their task's project, and an MCP for
// merge requests and CI status. Settings in README.md.
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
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
	"sandbox-gateway/sandbox"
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

// openKeys opens the administrator's key table the settings name.
func openKeys(ctx context.Context, env func(string) string) (*keys.Source, error) {
	dbURL, err := secretFile(env, "GATEWAY_KEYS_DATABASE_URL_FILE")
	if err != nil {
		return nil, err
	}
	t := keys.Table{Name: env("GATEWAY_KEYS_TABLE"), EmailColumn: env("GATEWAY_KEYS_EMAIL_COLUMN"), KeyColumn: env("GATEWAY_KEYS_KEY_COLUMN")}
	if t.Name == "" {
		t.Name = "llm_key"
	}
	if t.EmailColumn == "" {
		t.EmailColumn = "email"
	}
	if t.KeyColumn == "" {
		t.KeyColumn = "key"
	}
	return keys.Open(ctx, dbURL, t)
}

func upstream(env func(string) string, name string) (*url.URL, error) {
	s := env(name)
	if s == "" {
		return nil, fmt.Errorf("%s is required", name)
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s must be an http(s) URL, got %q", name, s)
	}
	return u, nil
}

// forgeSettings reads the GitLab settings; a nil URL means none is set.
func forgeSettings(env func(string) string) (base *url.URL, ticket, repoHost string, err error) {
	if env("GATEWAY_GITLAB_URL") == "" {
		return nil, "", "", nil
	}
	if base, err = upstream(env, "GATEWAY_GITLAB_URL"); err != nil {
		return nil, "", "", err
	}
	if ticket, err = secretFile(env, "GATEWAY_GITLAB_TOKEN_FILE"); err != nil {
		return nil, "", "", err
	}
	repoHost = env("GATEWAY_GITLAB_REPO_HOST")
	if repoHost == "" {
		repoHost = base.Hostname()
	}
	return base, ticket, repoHost, nil
}

// taskSource is where the facts of a token's task come from.
type taskSource interface {
	TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error)
}

// resolverSettings reads the sandbox service's resolve settings; nil when
// GATEWAY_SANDBOX_RESOLVE_URL is unset, which leaves tokens unbound to an
// address.
func resolverSettings(env func(string) string) (*sandbox.Resolver, error) {
	if env("GATEWAY_SANDBOX_RESOLVE_URL") == "" {
		return nil, nil
	}
	u, err := upstream(env, "GATEWAY_SANDBOX_RESOLVE_URL")
	if err != nil {
		return nil, err
	}
	key, err := secretFile(env, "GATEWAY_SANDBOX_RESOLVER_KEY_FILE")
	if err != nil {
		return nil, err
	}
	r := &sandbox.Resolver{URL: strings.TrimRight(u.String(), "/"), Key: key, Client: env("GATEWAY_SANDBOX_CLIENT"),
		Namespaces: strings.FieldsFunc(env("GATEWAY_SANDBOX_NAMESPACES"), func(r rune) bool { return r == ',' || r == ' ' }),
		HTTP:       &http.Client{Timeout: 5 * time.Second}}
	if r.Client == "" || len(r.Namespaces) == 0 {
		return nil, fmt.Errorf("GATEWAY_SANDBOX_CLIENT and GATEWAY_SANDBOX_NAMESPACES are required with GATEWAY_SANDBOX_RESOLVE_URL")
	}
	return r, nil
}

func serve(ctx context.Context, env func(string) string, stdout, stderr io.Writer) error {
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	audit := slog.New(slog.NewJSONHandler(stdout, nil))
	listen := env("GATEWAY_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:8080"
	}
	llmUpstream, err := upstream(env, "GATEWAY_LLM_UPSTREAM")
	if err != nil {
		return err
	}
	forgeURL, forgeTicket, repoHost, err := forgeSettings(env)
	if err != nil {
		return err
	}
	ciConfig := strings.FieldsFunc(env("GATEWAY_GITLAB_CI_CONFIG_PROJECTS"), func(r rune) bool { return r == ',' || r == ' ' })
	users, err := forge.ParseUserMatch(env("GATEWAY_GITLAB_USER_MATCH"))
	if err != nil {
		return err
	}
	multicaApp := env("GATEWAY_MULTICA_APP_URL")
	if multicaApp != "" {
		if _, err := upstream(env, "GATEWAY_MULTICA_APP_URL"); err != nil {
			return err
		}
	}
	resolver, err := resolverSettings(env)
	if err != nil {
		return err
	}
	multicaURL, err := secretFile(env, "GATEWAY_MULTICA_DATABASE_URL_FILE")
	if err != nil {
		return err
	}
	db, err := multica.Open(ctx, multicaURL)
	if err != nil {
		return err
	}
	defer db.Close()
	var tasks taskSource = db
	bind := func(h http.Handler) http.Handler { return h }
	if resolver != nil {
		tasks, bind = sandbox.Bound{Tasks: db, Log: log}, resolver.Bind
		log.Info("task tokens bound to their sandbox", "resolve", resolver.URL, "client", resolver.Client, "namespaces", resolver.Namespaces)
	}
	keyTable, err := openKeys(ctx, env)
	if err != nil {
		return err
	}
	defer keyTable.Close()

	mux := http.NewServeMux()
	mux.Handle(llm.Prefix+"/", bind(llm.New(llm.Config{
		Tasks:    tasks,
		Keys:     keyTable,
		Upstream: llmUpstream,
		Audit:    audit,
		Log:      log,
	})))
	if forgeURL != nil {
		gitlab := forge.New(forge.Config{Base: forgeURL, Ticket: forgeTicket, Users: users, CIConfigProjects: ciConfig})
		mux.Handle("/git/", bind(git.New(git.Config{
			Tasks: tasks, Targets: gitlab, Forge: forgeURL, Ticket: forgeTicket, RepoHost: repoHost, Audit: audit, Log: log,
		})))
		mux.Handle("/mcp", bind(mcp.New(mcp.Config{
			Tasks: tasks, Forge: gitlab, RepoHost: repoHost, MulticaURL: multicaApp, Audit: audit, Log: log,
		})))
		log.Info("serving git and MCP", "gitlab", forgeURL.String(), "repo_host", repoHost, "ci_config_projects", ciConfig, "users", users.String())
	} else {
		log.Info("GATEWAY_GITLAB_URL is unset: no git, no MCP")
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok\n") })
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("serving", "listen", listen, "llm_upstream", llmUpstream.String())
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shutdown)
}
