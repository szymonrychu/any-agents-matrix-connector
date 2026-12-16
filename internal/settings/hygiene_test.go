package settings_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The configuration lives behind internal/settings. Nothing else may name its tables, or call the
// queries of internal/store that read or write them, so that the Kubernetes version of the
// package can take their place without another change.
var (
	tableNames = regexp.MustCompile(`\b(access_rules|room_settings|agent_permissions)\b|\b(FROM|INTO|UPDATE|JOIN)\s+settings\b`)
	storeCalls = regexp.MustCompile(`\bstore\.(Rules|AddRule|DeleteRule|SetRulePreamble|RoomSettingsFor|SetRoomSettings|AllRoomSettings|` +
		`RoomSettingsVersion|GetSettings|SetSettings|AgentPermission|AllAgentPermissions|SetAgentPermission|EffectiveAgent|ErrRuleExists)\b`)
)

func TestOnlySettingsAndStoreNameTheConfigurationTables(t *testing.T) {
	root := filepath.Join("..", "..")
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir() && (rel == ".git" || rel == "internal/settings" || rel == "internal/store"):
			return fs.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go"):
			return nil
		}
		text, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for n, line := range strings.Split(string(text), "\n") {
			if tableNames.MatchString(line) || storeCalls.MatchString(line) {
				found = append(found, rel+":"+strconv.Itoa(n+1)+": "+strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Errorf("these lines name the configuration tables outside internal/settings and internal/store:\n%s", strings.Join(found, "\n"))
	}
}
