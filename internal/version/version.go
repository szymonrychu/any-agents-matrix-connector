// Package version holds build info, injected at link time by goreleaser or
// `go build -ldflags`, with defaults taken from runtime/debug.ReadBuildInfo.
package version

import "runtime/debug"

// Set via -ldflags "-X github.com/szymonrychu/any-agents-matrix-connector/internal/version.Version=...".
var (
	Version = ""
	Commit  = ""
	Date    = ""
)

func init() {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		fill("dev", "unknown", "unknown")
		return
	}
	v, c, d := "", "", ""
	if bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		v = bi.Main.Version
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			c = s.Value
		case "vcs.time":
			d = s.Value
		}
	}
	fill(v, c, d)
}

// fill sets any field that was not injected, falling back to the defaults.
func fill(v, c, d string) {
	if Version == "" {
		Version = orDefault(v, "dev")
	}
	if Commit == "" {
		Commit = orDefault(c, "unknown")
	}
	if Date == "" {
		Date = orDefault(d, "unknown")
	}
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}
