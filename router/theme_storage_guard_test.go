package router

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Browser storage can be blocked (privacy settings, some private windows),
// and reading or writing it then throws: every use of it in the themes is
// guarded, on its line or in a try block opened just before. Unguarded,
// the admin list view switch stopped its script, and Folio's saved palette
// was never applied and its theme button did nothing.
func TestThemeStorageAccessIsGuarded(t *testing.T) {
	t.Chdir("..")
	err := filepath.WalkDir("resource/themes", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !(strings.HasSuffix(path, ".html") || strings.HasSuffix(path, ".js")) || strings.Contains(path, "/vendor/") {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lines := strings.Split(string(content), "\n")
		for index, line := range lines {
			if !strings.Contains(line, "localStorage.") && !strings.Contains(line, "sessionStorage.") {
				continue
			}
			guarded := strings.Contains(line, "try")
			for back := 1; back <= 2 && index-back >= 0 && !guarded; back++ {
				guarded = strings.HasSuffix(strings.TrimSpace(lines[index-back]), "try {")
			}
			if !guarded {
				t.Errorf("%s:%d uses browser storage unguarded: %s", path, index+1, strings.TrimSpace(line))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
