package translator

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-playground/locales"
	"github.com/go-playground/locales/en"
	"github.com/go-playground/locales/zh"
	ut "github.com/go-playground/universal-translator"
)

// Translator 翻译
type Translator struct {
	locales.Translator
	Trans ut.Translator
}

// T 普通翻译
func (t *Translator) T(key interface{}, params ...string) string {

	s, err := t.Trans.T(key, params...)
	if err != nil {
		log.Printf("issue translating key: '%v' error: '%s'", key, err)
	}
	return s
}

// Trans is the catalog of site pages: the site theme's wording wins.
var Trans *ut.UniversalTranslator

// AdminTrans is the catalog of admin pages: the admin theme's wording wins.
// Site and admin themes reuse key names with different meanings ("next" is
// the next article on the site and the next page in the admin); a single
// catalog let the site theme rewrite the admin.
var AdminTrans *ut.UniversalTranslator

type transEntry struct {
	Locale string `json:"locale"`
	Key    string `json:"key"`
	Trans  string `json:"trans"`
}

var localesList = []string{"en", "zh"}

// Init loads the default catalogs.
func Init() {
	Reload("", "")
}

// catalogsMu guards Trans and AdminTrans once requests are served: a theme
// switch replaced them while requests read them.
var catalogsMu sync.RWMutex

// Reload builds both catalogs from the base, admin and site translations.
func Reload(siteTheme, adminTheme string) {
	Publish(Build(siteTheme, adminTheme))
}

// Build returns the site and admin catalogs of two themes without
// publishing them.
func Build(siteTheme, adminTheme string) (site, admin *ut.UniversalTranslator) {
	if adminTheme == "" {
		adminTheme = "default"
	}
	base := "resource/translation"
	adminDir := fmt.Sprintf("resource/themes/admin/%s/translations", adminTheme)
	siteDir := fmt.Sprintf("resource/themes/site/%s/translations", siteTheme)
	return buildCatalog(base, adminDir, siteDir), buildCatalog(base, siteDir, adminDir)
}

// Publish makes site and admin the catalogs requests use.
func Publish(site, admin *ut.UniversalTranslator) {
	catalogsMu.Lock()
	defer catalogsMu.Unlock()
	Trans, AdminTrans = site, admin
}

// Catalogs returns the site and admin catalogs in use.
func Catalogs() (site, admin *ut.UniversalTranslator) {
	catalogsMu.RLock()
	defer catalogsMu.RUnlock()
	return Trans, AdminTrans
}

// buildCatalog merges translation directories in order; a later directory
// wins for a key that more than one defines.
func buildCatalog(dirs ...string) *ut.UniversalTranslator {
	enLoc := en.New()
	catalog := ut.New(enLoc, enLoc, zh.New())
	merged := make(map[string]map[string]string)
	for _, l := range localesList {
		merged[l] = make(map[string]string)
	}
	for _, dir := range dirs {
		for _, l := range localesList {
			path := filepath.Join(dir, l+".json")
			if _, err := os.Stat(path); err != nil {
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				log.Printf("failed to read translation file %s: %v", path, err)
				continue
			}
			var entries []transEntry
			if err := json.Unmarshal(data, &entries); err != nil {
				log.Printf("failed to unmarshal translation file %s: %v", path, err)
				continue
			}
			for _, e := range entries {
				loc := e.Locale
				if loc == "" {
					loc = l
				}
				if _, ok := merged[loc]; ok {
					merged[loc][e.Key] = e.Trans
				}
			}
		}
	}
	for locale, keys := range merged {
		t, _ := catalog.GetTranslator(locale)
		for key, trans := range keys {
			// Solitudes translations are plain strings with {0} placeholders.
			_ = t.Add(key, trans, true)
		}
	}
	if err := catalog.VerifyTranslations(); err != nil {
		log.Printf("failed to verify translations: %v", err)
	}
	return catalog
}
