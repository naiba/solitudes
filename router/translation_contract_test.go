package router

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// Validate both directions: references must exist, and definitions must have a
// consumer. Dynamic keys are enumerated explicitly, never guessed by prefix.
func TestTranslationCatalogContracts(t *testing.T) {
	t.Run("backend", func(t *testing.T) {
		used := map[string]bool{"access_editors": true, "access_private": true}
		for _, root := range []string{"../router", "../internal", "../pkg", "../cmd"} {
			err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
					return nil
				}
				file, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
				if err != nil {
					return err
				}
				ast.Inspect(file, func(node ast.Node) bool {
					call, ok := node.(*ast.CallExpr)
					if !ok || len(call.Args) == 0 {
						return true
					}
					// tr.T(key, ...) and translatedOr(request, key, fallback).
					keyArg := -1
					if selector, ok := call.Fun.(*ast.SelectorExpr); ok && selector.Sel.Name == "T" {
						keyArg = 0
					} else if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "translatedOr" && len(call.Args) > 1 {
						keyArg = 1
					}
					if keyArg < 0 {
						return true
					}
					if literal, ok := call.Args[keyArg].(*ast.BasicLit); ok && literal.Kind == token.STRING {
						key, err := strconv.Unquote(literal.Value)
						if err != nil {
							t.Fatal(err)
						}
						used[key] = true
					}
					return true
				})
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		checkTranslationCatalog(t, "../resource/translation", used)
	})

	pattern := regexp.MustCompile(`\.T\s+"([^"]+)"`)
	for _, kind := range []string{"site", "admin"} {
		roots, err := filepath.Glob(filepath.Join("..", "resource", "themes", kind, "*", "metadata.json"))
		if err != nil || len(roots) == 0 {
			t.Fatalf("list %s themes: %v", kind, err)
		}
		for _, metadata := range roots {
			root := filepath.Dir(metadata)
			t.Run(kind+"/"+filepath.Base(root), func(t *testing.T) {
				used := map[string]bool{}
				err := filepath.WalkDir(filepath.Join(root, "templates"), func(path string, entry fs.DirEntry, err error) error {
					if err != nil {
						return err
					}
					if entry.IsDir() || !strings.HasSuffix(path, ".html") {
						return nil
					}
					body, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					for _, match := range pattern.FindAllSubmatch(body, -1) {
						used[string(match[1])] = true
					}
					if strings.Contains(string(body), ".Tr.T .Action") {
						for _, key := range auditActionNames {
							used[key] = true
						}
					}
					// Batch buttons: the actions each list names.
					for _, match := range batchActionsPattern.FindAllSubmatch(body, -1) {
						for _, action := range strings.Split(string(match[1]), ",") {
							used["batch_"+action] = true
						}
					}
					// Delivery problems: every reason deliveryReason can give.
					if strings.Contains(string(body), ".T .Reason") {
						for _, status := range []int{0, 400, 401, 403, 404, 410, 413, 422, 429, 500} {
							used[deliveryReason(status)] = true
						}
					}
					// Image cache: every kind of failure the fetcher records.
					if strings.Contains(string(body), `print "image_failure_"`) {
						for _, kind := range imageFailureKinds(t) {
							used["image_failure_"+kind] = true
						}
					}
					if strings.Contains(string(body), `printf "visibility_%s"`) {
						for _, level := range []string{"public", "members", "editors", "private"} {
							used["visibility_"+level] = true
						}
					}
					if strings.Contains(string(body), `print "member_following_state_"`) {
						for _, state := range []string{"active", "pending", "refused", "failing"} {
							used["member_following_state_"+state] = true
						}
					}
					if strings.Contains(string(body), ".Tr.T .Title") && filepath.Base(path) == "public_preview.html" {
						for _, m := range remoteInteractionCounts(&model.RemotePost{}) {
							used["original_"+m.key] = true
						}
					}
					// Following pages: every status message a form can pass back.
					if strings.Contains(string(body), ".Tr.T .Data.notice") {
						for _, key := range followingNoticeKeys {
							used[key] = true
						}
					}
					// Profile forms: every reason a save that failed shows.
					if strings.Contains(string(body), ".Data.profile_notice") {
						notices := memberProfileNotices
						if filepath.Base(path) == "user_detail.html" {
							notices = adminProfileNotices
						}
						for _, key := range notices {
							used[key] = true
						}
					}
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				checkTranslationCatalog(t, filepath.Join(root, "translations"), used)
			})
		}
	}
}

var batchActionsPattern = regexp.MustCompile(`"admin/batch_bar" \(dict [^)]*"actions" "([a-z,]+)"`)

// imageFailureKinds reads the kinds fetchProxiedImage records, so a new kind
// without a translation fails here.
func imageFailureKinds(t *testing.T) []string {
	t.Helper()
	source, err := os.ReadFile("image_proxy.go")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, match := range regexp.MustCompile(`fail\("([a-z]+)"`).FindAllSubmatch(source, -1) {
		kinds = append(kinds, string(match[1]))
	}
	if len(kinds) == 0 {
		t.Fatal("no image failure kinds found")
	}
	return kinds
}

func checkTranslationCatalog(t *testing.T, root string, used map[string]bool) {
	t.Helper()
	for _, locale := range []string{"en", "zh"} {
		body, err := os.ReadFile(filepath.Join(root, locale+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var entries []struct{ Locale, Key, Trans string }
		if err := json.Unmarshal(body, &entries); err != nil {
			t.Fatal(err)
		}
		defined := map[string]bool{}
		for _, entry := range entries {
			if defined[entry.Key] {
				t.Errorf("%s: duplicate key %q", locale, entry.Key)
			}
			defined[entry.Key] = true
			if entry.Locale != locale || strings.TrimSpace(entry.Trans) == "" {
				t.Errorf("%s: invalid locale or empty translation for %q", locale, entry.Key)
			}
			if !used[entry.Key] {
				t.Errorf("%s: unused translation %q", locale, entry.Key)
			}
		}
		for key := range used {
			if !defined[key] {
				t.Errorf("%s: missing translation %q", locale, key)
			}
		}
	}
}
