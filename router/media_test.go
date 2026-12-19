package router

import (
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMediaDeletionRejectsInvalidNamesWithoutChangingFiles(t *testing.T) {
	app, db := redirectTestApplication(t)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("data/upload/subdir", 0755); err != nil {
		t.Fatal(err)
	}
	files := []string{"data/upload/photo.jpg", "data/photo.jpg", "data/upload/subdir/photo.jpg"}
	for _, file := range files {
		if err := os.WriteFile(file, []byte(file), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"", "../photo.jpg", "subdir/photo.jpg", "subdir/../photo.jpg", `..\photo.jpg`, "photo.jpg\x00", ".", ".."} {
		status, _, _ := redirectRequest(t, app, "DELETE", "/admin/media?name="+url.QueryEscape(name), "", "admin")
		if status != 400 {
			t.Errorf("deleting %q returned %d", name, status)
		}
	}
	if status, _, _ := redirectRequest(t, app, "DELETE", "/admin/media?name=missing.jpg", "", "admin"); status != 404 {
		t.Errorf("missing media returned %d", status)
	}
	for _, file := range files {
		if data, err := os.ReadFile(file); err != nil || string(data) != file {
			t.Errorf("changed %q: %v", file, err)
		}
	}
	var count int64
	if err := db.Table("audit_events").Where("action=? AND outcome=?", "media.delete", "success").Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("rejected deletions recorded as successful: %d %v", count, err)
	}
}

func TestValidateMediaFilename(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantErr     bool
		wantClean   string
		description string
	}{
		{"empty", "", true, "", "reject empty filename"},
		{"valid", "test.jpg", false, "test.jpg", "accept valid filename"},
		{"traversal_single", "../etc/passwd", true, "", "block ../ traversal"},
		{"traversal_double", "../../etc/passwd", true, "", "block ../../ traversal"},
		{"subdirectory", "subdir/file.jpg", true, "", "block subdirectory"},
		{"absolute", "/etc/passwd", true, "", "block absolute path"},
		{"normalized_traversal", "nested/../test.jpg", true, "", "block normalized traversal"},
		{"backslash", `..\secret`, true, "", "block Windows separators"},
		{"nul", "image\x00.jpg", true, "", "block NUL bytes"},
		{"dot", ".", true, "", "block single dot"},
		{"dotdot", "..", true, "", "block double dot"},
		{"hidden", ".htaccess", false, ".htaccess", "accept hidden files"},
		{"with_spaces", "my file.jpg", false, "my file.jpg", "accept spaces"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := validateMediaFilename(tt.input)
			if tt.wantErr {
				assert.Error(t, err, tt.description)
				assert.Empty(t, got, tt.description)
			} else {
				assert.NoError(t, err, tt.description)
				assert.Equal(t, tt.wantClean, got)
			}
		})
	}
}
