package media

import (
	"regexp"
	"strings"
)

const safeNameMax = 128

var (
	pathSeparators = regexp.MustCompile(`[/\\]`)
	unsafeChars    = regexp.MustCompile(`[^A-Za-z0-9._-]`)
	mxcPath        = regexp.MustCompile(`\A[A-Za-z0-9_-]+\z`)
)

// SafeName is the last part of a path, limited to [A-Za-z0-9._-], without leading dots, at most
// 128 characters with a short extension kept; "file" when nothing is left.
func SafeName(path string) string {
	parts := pathSeparators.Split(path, -1)
	name := unsafeChars.ReplaceAllString(parts[len(parts)-1], "_")
	name = strings.TrimLeft(name, ".")
	if len(name) > safeNameMax {
		suffix := ""
		if dot := strings.LastIndexByte(name, '.'); dot >= 0 && len(name)-dot-1 < 16 {
			suffix = name[dot:]
		}
		name = name[:safeNameMax-len(suffix)] + suffix
	}
	if name == "" {
		return "file"
	}
	return name
}

// ParseMXC splits an mxc:// address on the homeserver of server into server and media id.
func ParseMXC(url, server string) (srv, id string, ok bool) {
	rest, found := strings.CutPrefix(url, "mxc://")
	if !found {
		return "", "", false
	}
	host, id, found := strings.Cut(rest, "/")
	if !found || host != server || !mxcPath.MatchString(id) {
		return "", "", false
	}
	return host, id, true
}
