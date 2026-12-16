package config

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	userID         = regexp.MustCompile(`^@[^:\s]+:\S+$`)
	facebookID     = regexp.MustCompile(`^[0-9]+$`)
	serviceAccount = regexp.MustCompile(`^system:serviceaccount:[^:\s]+:[^:\s]+$`)
)

// checks holds the rules that go beyond the type of a field. Each returns the value in its
// normal form, or the problem; the problem never repeats the value.
var checks = map[string]func(value string) (clean, problem string){
	"MATRIX_HOMESERVER_URL":          baseURL,
	"MATRIX_BRIDGE_PROVISIONING_URL": baseURL,
	"KAGENT_URL":                     baseURL,
	"TOOLS_PUBLIC_URL":               baseURL,
	"PAGE_PUBLIC_URL": func(v string) (string, string) {
		clean, problem := baseURL(v)
		return clean + "/", problem
	},
	// An issuer is compared with the one in the token, so it stays as it is.
	"PAGE_OIDC_ISSUER": func(v string) (string, string) {
		_, problem := baseURL(v)
		return v, problem
	},
	"MATRIX_USER_ID":         matching("must be a Matrix user id (@name:server)", userID),
	"MATRIX_SELF_IDENTITIES": listOf("must be Matrix user ids (@name:server)", userID),
	"MATRIX_BRIDGE_BOTS":     listOf("must be Matrix user ids (@name:server)", userID),
	"MATRIX_ANONYMIZE_ADMINS": listOf("must be Matrix user ids (@name:server) or numeric Facebook ids",
		userID, facebookID),
	"MATRIX_PUPPET_PATTERN": func(v string) (string, string) {
		re, err := regexp.Compile(v)
		if err != nil || re.SubexpIndex("id") < 0 {
			return v, `must be a regular expression with a group named "id"`
		}
		return `\A(?:` + v + `)\z`, "" // Identity.FacebookID needs a match of the whole text
	},
	"API_CALLERS": listOf("must be ServiceAccount subjects (system:serviceaccount:namespace:name)", serviceAccount),
	"API_ALERT_LINK_PREFIX": func(v string) (string, string) {
		clean, problem := baseURL(v)
		return clean + "/", problem // a prefix that ends in a slash cannot match another host
	},
	"MATRIX_LOG_LEVEL": func(v string) (string, string) {
		// The old connector was written in Python and used these names.
		switch v = strings.ToUpper(v); v {
		case "WARNING":
			v = "WARN"
		case "CRITICAL":
			v = "ERROR"
		}
		return oneOf("DEBUG", "INFO", "WARN", "ERROR")(v)
	},
}

func baseURL(v string) (string, string) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return v, "must be an http or https URL"
	}
	return strings.TrimRight(v, "/"), ""
}

func oneOf(allowed ...string) func(string) (string, string) {
	return func(v string) (string, string) {
		if !slices.Contains(allowed, v) {
			return v, "must be one of " + strings.Join(allowed, ", ")
		}
		return v, ""
	}
}

// matching wants the whole value to match one of the patterns.
func matching(problem string, patterns ...*regexp.Regexp) func(string) (string, string) {
	return func(v string) (string, string) {
		if !slices.ContainsFunc(patterns, func(p *regexp.Regexp) bool { return p.MatchString(v) }) {
			return v, problem
		}
		return v, ""
	}
}

// listOf checks each item of a comma separated list and drops blanks.
func listOf(problem string, patterns ...*regexp.Regexp) func(string) (string, string) {
	check := matching(problem, patterns...)
	return func(v string) (string, string) {
		var items []string
		for item := range strings.SplitSeq(v, ",") {
			if item = strings.TrimSpace(item); item == "" {
				continue
			}
			if _, problem := check(item); problem != "" {
				return v, problem
			}
			items = append(items, item)
		}
		return strings.Join(items, ","), ""
	}
}

// seconds turns the plain number of a *_SECONDS variable into a duration.
func seconds(v string) (string, string) {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return v, "must be a number of seconds"
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + "s", ""
}
