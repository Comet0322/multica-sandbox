package main

import (
	"fmt"
	"io"
	"runtime/debug"
)

// version and commit are set at build time:
//
//	go build -ldflags "-X main.version=v0.1.0 -X main.commit=abc1234" ./cmd/sandbox-manager
//
// A build without them says "dev", and takes the commit from the VCS stamp Go
// embeds when it builds from a checkout.
var (
	version = "dev"
	commit  = ""
)

// buildCommit is the commit the binary was built from, "unknown" when neither
// the build nor Go's VCS stamp says.
func buildCommit() string {
	if commit != "" {
		return commit
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				return s.Value[:min(len(s.Value), 7)]
			}
		}
	}
	return "unknown"
}

// versionLine is what `sandbox-manager -version` prints.
func versionLine() string {
	return fmt.Sprintf("sandbox-manager %s (commit %s)", version, buildCommit())
}

// printVersion answers a lone -version, --version or version argument. The
// manager is configured by environment alone, so these are the only
// arguments it knows.
func printVersion(w io.Writer, args []string) bool {
	if len(args) != 1 {
		return false
	}
	switch args[0] {
	case "-version", "--version", "version":
		fmt.Fprintln(w, versionLine())
		return true
	}
	return false
}
