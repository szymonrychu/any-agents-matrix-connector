package config

import (
	"net/url"
	"strings"
)

// checks holds the rules that go beyond the type of a field. Each returns the value in its
// normal form, or the problem; the problem never repeats the value.
var checks = map[string]func(value string) (clean, problem string){
	"OPERATOR_URL": baseURL,
	"FILES_URL":    baseURL,
	"NAMESPACES":   list,
}

func baseURL(v string) (string, string) {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return v, "must be an http or https URL"
	}
	return strings.TrimRight(v, "/"), ""
}

// list drops the blank items of a comma separated list.
func list(v string) (string, string) {
	var items []string
	for item := range strings.SplitSeq(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	if len(items) == 0 {
		return "", missing
	}
	return strings.Join(items, ","), ""
}
