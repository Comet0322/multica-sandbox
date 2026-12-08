package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sandbox-manager/internal/core"
	"sandbox-manager/internal/manager"
	"sandbox-manager/internal/multica"
	"sandbox-manager/internal/policy"
	"sandbox-manager/internal/store"
)

func envLookup(env map[string]string) func(string) string {
	return func(k string) string { return env[k] }
}

// testdata is the absolute path of a file in testdata/, as file settings
// must be.
func testdata(name string) string {
	p, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		panic(err)
	}
	return p
}

func baseEnv() map[string]string {
	return map[string]string{
		"SANDBOX_POOL_TOKEN":       "mul_pat_pool",
		"MULTICA_SERVER_URL":       "http://multica:8080",
		"SANDBOX_POD_TEMPLATE":     testdata("pod.yaml"),
		"KUBECONFIG":               testdata("kubeconfig"),
		"SANDBOX_DATABASE_URL":     "postgres://manager@db/record",
		"SANDBOX_PAYLOAD_KEY_FILE": testdata("payload-key"),
	}
}

// nopStore is a dispatch record that keeps nothing, for a manager that is
// never restarted, and a leadership no other replica wants.
type nopStore struct{}

func (nopStore) Load(context.Context) (core.Record, error)                  { return core.Record{}, nil }
func (nopStore) Write(context.Context, []core.PodRow, []core.TaskRow) error { return nil }
func (nopStore) PruneLoop(context.Context)                                  {}
func (nopStore) Close()                                                     {}
func (nopStore) Acquire(context.Context, time.Duration, map[string]string) (int64, bool, error) {
	return 1, true, nil
}
func (nopStore) Renew(context.Context, time.Duration) (bool, error) { return true, nil }
func (nopStore) Release(context.Context) error                      { return nil }
func (nopStore) Leader(context.Context) (string, map[string]string, error) {
	return "", nil, nil
}

// withoutDatabase has runManager open a nopStore instead of the database,
// until the test ends.
func withoutDatabase(t *testing.T) {
	open := openStore
	openStore = func(context.Context, store.Config) (recordStore, error) { return nopStore{}, nil }
	t.Cleanup(func() { openStore = open })
}

// A replica is named by SANDBOX_MANAGER_REPLICA, else by its hostname (the
// pod's name in Kubernetes).
func TestLoadSettingsNamesTheReplica(t *testing.T) {
	env := baseEnv()
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if host, _ := os.Hostname(); s.replica != host {
		t.Fatalf("replica = %q, want the hostname %q", s.replica, host)
	}
	env["SANDBOX_MANAGER_REPLICA"] = " manager-b "
	if s, err = loadSettings(envLookup(env)); err != nil || s.replica != "manager-b" {
		t.Fatalf("replica = %q, %v; want manager-b", s.replica, err)
	}
}

// The other replicas reach a listener where it listens, or, when it listens
// on every interface, at SANDBOX_MANAGER_REPLICA_HOST, else the hostname.
func TestReplicasReachAListenerAtItsHost(t *testing.T) {
	env := baseEnv()
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if host, _ := os.Hostname(); s.replicaHost != host {
		t.Fatalf("replica host = %q, want the hostname %q", s.replicaHost, host)
	}
	env["SANDBOX_MANAGER_REPLICA_HOST"] = "10.0.0.5"
	if s, err = loadSettings(envLookup(env)); err != nil || s.replicaHost != "10.0.0.5" {
		t.Fatalf("replica host = %q, %v; want 10.0.0.5", s.replicaHost, err)
	}
	for listen, want := range map[string]string{":0": "10.0.0.5:", "127.0.0.1:0": "127.0.0.1:"} {
		ln, err := net.Listen("tcp", listen)
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		if got := reachedAt(ln, s.replicaHost); got != want+port {
			t.Errorf("a listener on %s is reached at %s, want %s", listen, got, want+port)
		}
		ln.Close()
	}
}

func TestLoadSettingsReadsHoldIdleAndAudit(t *testing.T) {
	env := baseEnv()
	env["SANDBOX_HOLD_TIMEOUT"] = "5m"
	env["SANDBOX_HOLD_LINGER"] = "2m"
	env["SANDBOX_POD_MAX_IDLE"] = "6h"
	env["SANDBOX_AUDIT_FILE"] = "/var/log/audit.jsonl"
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	c := s.config
	if c.HoldTimeout != 5*time.Minute || c.HoldLinger != 2*time.Minute || c.PodMaxIdle != 6*time.Hour || s.auditFile != "/var/log/audit.jsonl" {
		t.Fatalf("unexpected settings: %+v", s)
	}
}

// The settings of the GitOps pool are ignored with a warning, so an old
// deployment still starts.
func TestLoadSettingsWarnsOfRemovedSettings(t *testing.T) {
	env := baseEnv()
	for _, name := range removedSettings {
		env[name] = "1"
	}
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatalf("an old setting stopped the manager: %v", err)
	}
	if len(s.warnings) != len(removedSettings) {
		t.Fatalf("warnings %q, want one per removed setting", s.warnings)
	}
	for i, name := range removedSettings {
		if s.warnings[i] != name+" is no longer used and is ignored" {
			t.Errorf("warning %q does not name %s", s.warnings[i], name)
		}
	}
	if s, _ := loadSettings(envLookup(baseEnv())); len(s.warnings) != 0 {
		t.Fatalf("warnings with no removed setting: %q", s.warnings)
	}
}

func TestLoadSettingsDefaultsToAHold(t *testing.T) {
	env := baseEnv()
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	if s.config.HoldTimeout != manager.DefaultHoldTimeout {
		t.Fatalf("unset: hold %v", s.config.HoldTimeout)
	}
	env["SANDBOX_HOLD_TIMEOUT"] = "0"
	if s, err = loadSettings(envLookup(env)); err != nil || s.config.HoldTimeout != 0 {
		t.Fatalf("0 must hold nothing: %v, %v", s.config.HoldTimeout, err)
	}
}

// A stopped replica drains for 5 seconds unless SANDBOX_MANAGER_DRAIN says
// otherwise; 0 closes its listeners as soon as it handed over.
func TestLoadSettingsReadsTheDrain(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 5 * time.Second, "20s": 20 * time.Second, "0": 0} {
		env := baseEnv()
		env["SANDBOX_MANAGER_DRAIN"] = v
		if s, err := loadSettings(envLookup(env)); err != nil || s.drain != want {
			t.Errorf("SANDBOX_MANAGER_DRAIN=%q: drain %v, %v; want %v", v, s.drain, err, want)
		}
	}
}

func TestLoadSettingsReadsTheRuntimeKindsAndTheirNames(t *testing.T) {
	for v, want := range map[string][]policy.Kind{
		"":             {policy.KindPool},
		"pool":         {policy.KindPool},
		"clean":        {policy.KindClean},
		"pool,clean":   {policy.KindPool, policy.KindClean},
		" Clean, pool": {policy.KindClean, policy.KindPool},
	} {
		env := baseEnv()
		env["SANDBOX_RUNTIMES"] = v
		s, err := loadSettings(envLookup(env))
		if err != nil || !slices.Equal(s.config.Runtimes, want) {
			t.Fatalf("%q: %v, %v; want %v", v, s.config.Runtimes, err, want)
		}
	}
	for _, v := range []string{"pool,pool", "dirty"} {
		env := baseEnv()
		env["SANDBOX_RUNTIMES"] = v
		if _, err := loadSettings(envLookup(env)); err == nil {
			t.Fatalf("%q was accepted", v)
		}
	}
	env := baseEnv()
	env["SANDBOX_MANAGER_CLEAN_NAME"] = "Clean Sandbox"
	env["SANDBOX_MANAGER_CLEAN_DEVICE_NAME"] = "clean pods"
	s, err := loadSettings(envLookup(env))
	if err != nil || s.config.Clean != (multica.Machine{Name: "Clean Sandbox", DeviceName: "clean pods"}) {
		t.Fatalf("clean names: %+v, %v", s.config.Clean, err)
	}
}

func TestLoadSettingsReadsTheDaemonIdentity(t *testing.T) {
	env := baseEnv()
	s, err := loadSettings(envLookup(env))
	if err != nil || s.config.DaemonID != "" {
		t.Fatalf("unset: %q, %v; want it left to derivation", s.config.DaemonID, err)
	}
	env["SANDBOX_MANAGER_DAEMON_ID"] = " example-sandbox-prod "
	if s, err = loadSettings(envLookup(env)); err != nil || s.config.DaemonID != "example-sandbox-prod" {
		t.Fatalf("set: %q, %v", s.config.DaemonID, err)
	}
}

// The manager handles no git or LLM credentials, so every setting
// it still reads must be enough to start it.
func TestManagerStartsWithEveryRemainingSetting(t *testing.T) {
	up := newFakeMultica(t, testWorkspaceA)
	env := map[string]string{
		"SANDBOX_POD_TEMPLATE":            testdata("pod.yaml"),
		"KUBECONFIG":                      testdata("kubeconfig"),
		"SANDBOX_NAMESPACE":               "sandbox-test",
		"SANDBOX_MAX_PODS":                "6",
		"SANDBOX_WARM_PODS":               "1",
		"SANDBOX_POD_START_TIMEOUT":       "2m",
		"SANDBOX_POD_MAX_IDLE":            "12h",
		"SANDBOX_RUNTIMES":                "pool,clean",
		"SANDBOX_MANAGER_CLEAN_NAME":      "Clean Sandbox",
		"MULTICA_SERVER_URL":              up.URL,
		"SANDBOX_POOL_TOKEN":              "mul_pat_pool",
		"SANDBOX_MANAGER_LISTEN":          "127.0.0.1:0",
		"SANDBOX_POOL_ADMIN_LISTEN":       "127.0.0.1:0",
		"SANDBOX_AUDIT_FILE":              "-",
		"SANDBOX_POOL_QUOTA":              "6",
		"SANDBOX_POOL_SYNC_INTERVAL":      "45s",
		"SANDBOX_POOL_RUNTIME_VISIBILITY": "public",
		"SANDBOX_MANAGER_NAME":            "Managed Sandbox",
		"SANDBOX_PROVIDERS":               "claude,codex",
		"SANDBOX_POOL_WAKE_INTERVAL":      "2s",
		"SANDBOX_HOLD_TIMEOUT":            "5m",
		"SANDBOX_POOL_RECONCILE_INTERVAL": "1m",
		"SANDBOX_MODELS":                  "claude=claude-sonnet-4-6,claude-opus-4-7;codex=gpt-5.2",
		"SANDBOX_DATABASE_URL":            "postgres://manager@db/record",
		"SANDBOX_PAYLOAD_KEY_FILE":        testdata("payload-key"),
	}
	s, err := loadSettings(envLookup(env))
	if err != nil || len(s.warnings) != 0 {
		t.Fatalf("a remaining setting was refused: %v %q", err, s.warnings)
	}
	if s.databaseURL != "postgres://manager@db/record" || len(s.payloadKey) != 32 {
		t.Fatalf("database settings = %q and a %d-byte key", s.databaseURL, len(s.payloadKey))
	}
	// The pod tokens' HMAC key is one of its own, not the payloads' AES key.
	if len(s.config.TicketKey) != 32 || bytes.Equal(s.config.TicketKey, s.payloadKey) {
		t.Fatalf("pod token key: %d bytes, the payload key %v; want 32 bytes of its own", len(s.config.TicketKey), bytes.Equal(s.config.TicketKey, s.payloadKey))
	}
	s.config.Store = nopStore{}
	pool, err := manager.New(s.config, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("the pool refused the settings: %v", err)
	}
	if _, err := pool.Sync(context.Background()); err != nil {
		t.Fatalf("first workspace listing: %v", err)
	}
}

func TestLoadSettingsRefusesBadSettings(t *testing.T) {
	cases := map[string]struct {
		set  map[string]string
		want string
	}{
		"bad duration":      {map[string]string{"SANDBOX_HOLD_TIMEOUT": "soon"}, "SANDBOX_HOLD_TIMEOUT"},
		"negative duration": {map[string]string{"SANDBOX_POD_MAX_IDLE": "-1m"}, "SANDBOX_POD_MAX_IDLE"},
		"bad drain":         {map[string]string{"SANDBOX_MANAGER_DRAIN": "a while"}, "SANDBOX_MANAGER_DRAIN"},
		"bad pod count":     {map[string]string{"SANDBOX_MAX_PODS": "-2"}, "SANDBOX_MAX_PODS"},
		"no pod template":   {map[string]string{"SANDBOX_POD_TEMPLATE": ""}, "SANDBOX_POD_TEMPLATE is required"},
		"bad models":        {map[string]string{"SANDBOX_MODELS": "claude"}, "SANDBOX_MODELS"},
		"no database":       {map[string]string{"SANDBOX_DATABASE_URL": ""}, "SANDBOX_DATABASE_URL or SANDBOX_DATABASE_URL_FILE is required"},
		"no payload key":    {map[string]string{"SANDBOX_PAYLOAD_KEY_FILE": ""}, "SANDBOX_PAYLOAD_KEY_FILE is required"},
		"short key":         {map[string]string{"SANDBOX_PAYLOAD_KEY_FILE": testdata("pod.yaml")}, "SANDBOX_PAYLOAD_KEY_FILE"},
		"missing key file":  {map[string]string{"SANDBOX_PAYLOAD_KEY_FILE": testdata("no-such-key")}, "SANDBOX_PAYLOAD_KEY_FILE: cannot read"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := baseEnv()
			for k, v := range tc.set {
				env[k] = v
			}
			_, err := loadSettings(envLookup(env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestStartupRejectsSettingsThePoolRefuses(t *testing.T) {
	env := baseEnv()
	env["MULTICA_SERVER_URL"] = "ftp://nope"
	s, err := loadSettings(envLookup(env))
	if err != nil {
		t.Fatal(err)
	}
	s.podListen, s.adminListen = "127.0.0.1:0", "127.0.0.1:0"
	withoutDatabase(t)
	err = runManager(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), s)
	if err == nil || !strings.Contains(err.Error(), "Multica URL") {
		t.Fatalf("a bad Multica URL must stop startup, got %v", err)
	}
}
