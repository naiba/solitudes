package model

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"

	"github.com/naiba/solitudes/internal/theme"
)

// 定义自定义错误
var (
	ErrInvalidSiteTheme  = errors.New("invalid site theme")
	ErrInvalidAdminTheme = errors.New("invalid admin theme")
)

// Config 系统配置
type Config struct {
	Debug bool

	EnableTrustedProxyCheck bool
	TrustedProxies          []string
	ProxyHeader             string

	TGBotToken             string
	TGChatID               string
	SystemEmailDisabled    bool `yaml:"system_email_disabled,omitempty"`
	SystemTelegramDisabled bool `yaml:"system_telegram_disabled,omitempty"`

	Database     string
	DatabasePool DatabasePoolConfig `yaml:"database_pool"`
	// Zero retains detailed audit events indefinitely; positive values opt in
	// to irreversible detail deletion, preserving compact lifetime login counts.
	AuditRetentionDays int `yaml:"audit_retention_days"`
	Akismet            string
	Auth               struct {
		GitHub struct {
			ClientID     string `yaml:"client_id"`
			ClientSecret string `yaml:"client_secret"`
		} `yaml:"github"`
		Google struct {
			ClientID     string `yaml:"client_id"`
			ClientSecret string `yaml:"client_secret"`
		} `yaml:"google"`
		OIDC struct {
			Issuer       string `yaml:"issuer"`
			ClientID     string `yaml:"client_id"`
			ClientSecret string `yaml:"client_secret"`
		} `yaml:"oidc"`
		WebAuthn struct {
			RPID   string `yaml:"rp_id"`
			Origin string `yaml:"origin"`
		} `yaml:"webauthn"`
	} `yaml:"auth"`
	Email struct {
		Host string
		Port int
		User string
		Pass string
		SSL  bool
	}
	Site struct {
		SpaceName     string
		SpaceDesc     string
		SpaceKeywords string
		Domain        string
		Theme         string
		ThemeConfig   map[string]interface{} `yaml:"theme_config"`
	}

	// Both federation protocols are enabled by default and can be
	// disabled independently for the entire site.
	Federation struct {
		ActivityPubDisabled bool `yaml:"activitypub_disabled"`
		WebmentionDisabled  bool `yaml:"webmention_disabled"`
	} `yaml:"federation"`

	// Egress is the proxy every request to another server goes through, so
	// the server's own address is never revealed. Empty: the site contacts
	// no other server at all; it never falls back to a direct connection.
	Egress struct {
		Proxy string `yaml:"proxy"`
	} `yaml:"egress"`

	// Limits bound uploaded files and the cache of remote images, in MB.
	// Zero (not set) means the default.
	Limits struct {
		UploadMB      int `yaml:"upload_mb"`
		RemoteImageMB int `yaml:"remote_image_mb"`
		ImageCacheMB  int `yaml:"image_cache_mb"`
	} `yaml:"limits"`

	Admin struct {
		Theme string
	}

	ConfigFilePath string `yaml:"-"`
}

// createConfigTemporaryFile is replaced in tests to make writing fail.
var createConfigTemporaryFile = os.CreateTemp

// Clone returns a copy that shares nothing changeable with c. The running
// configuration is read by every request; settings are changed on a clone,
// which then replaces it whole.
func (c *Config) Clone() *Config {
	clone := *c
	clone.TrustedProxies = append([]string(nil), c.TrustedProxies...)
	if c.Site.ThemeConfig != nil {
		clone.Site.ThemeConfig, _ = cloneSettingValue(c.Site.ThemeConfig).(map[string]interface{})
	}
	return &clone
}

// cloneSettingValue copies the maps and lists of a value read from YAML.
func cloneSettingValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		copied := make(map[string]interface{}, len(typed))
		for key, item := range typed {
			copied[key] = cloneSettingValue(item)
		}
		return copied
	case []interface{}:
		copied := make([]interface{}, len(typed))
		for i, item := range typed {
			copied[i] = cloneSettingValue(item)
		}
		return copied
	default:
		return value
	}
}

// Save ..
func (c *Config) Save() error {
	b, err := yaml.Marshal(&c)
	if err != nil {
		return err
	}
	// Write the new content to a sibling file and rename it into place. The
	// file holds the database DSN and every secret: writing in place truncates
	// it first, and a crash in between leaves a config the site cannot start
	// from.
	temporary, err := createConfigTemporaryFile(filepath.Dir(c.ConfigFilePath), ".conf-*.yml.tmp")
	if err != nil {
		return c.saveInPlace(b)
	}
	temporaryPath := temporary.Name()
	_, writeErr := temporary.Write(b)
	if writeErr == nil {
		writeErr = temporary.Chmod(0600)
	}
	if writeErr == nil {
		writeErr = temporary.Sync()
	}
	if closeErr := temporary.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		// 新内容没能完整写下来（磁盘满、I/O 错误）时必须直接报错，不能回退到
		// 原地覆盖：原地写会先把原文件截断，同样写不进去，留下一个空配置。
		_ = os.Remove(temporaryPath)
		return writeErr
	}
	if err := os.Rename(temporaryPath, c.ConfigFilePath); err != nil {
		_ = os.Remove(temporaryPath)
		// A config file bind-mounted on its own (a common container setup)
		// cannot be renamed over. Keep those installations able to save.
		return c.saveInPlace(b)
	}
	return nil
}

func (c *Config) saveInPlace(content []byte) error {
	if err := os.Chmod(c.ConfigFilePath, 0600); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(c.ConfigFilePath, content, os.FileMode(0600)); err != nil {
		return err
	}
	return os.Chmod(c.ConfigFilePath, 0600)
}

// ApplyThemeFallback ensures configured themes exist in the available list.
func ApplyThemeFallback(cfg *Config, defaultSiteTheme, defaultAdminTheme string, availableSite, availableAdmin map[string]bool) {
	if cfg == nil {
		return
	}
	if defaultSiteTheme != "" {
		if !availableSite[cfg.Site.Theme] {
			cfg.Site.Theme = defaultSiteTheme
		}
	}
	if defaultAdminTheme != "" {
		if !availableAdmin[cfg.Admin.Theme] {
			cfg.Admin.Theme = defaultAdminTheme
		}
	}
}

// ValidateThemeConfigStartup 启动时校验主题配置，只记录日志不返回错误
func ValidateThemeConfigStartup(cfg *Config, availableThemes *theme.ThemeList) {
	if err := validateThemeConfigInternal(cfg, availableThemes); err != nil {
		log.Printf("Theme config validation warning: %v", err)
	}
}

// ValidateThemeConfig 校验主题配置是否合法，遇到错误时返回错误
func ValidateThemeConfig(cfg *Config, availableThemes *theme.ThemeList) error {
	return validateThemeConfigInternal(cfg, availableThemes)
}

// validateThemeConfigInternal 内部验证逻辑
func validateThemeConfigInternal(cfg *Config, availableThemes *theme.ThemeList) error {
	// If Site.Theme is not empty, check if it exists in available site themes
	if cfg.Site.Theme != "" {
		found := false
		for _, t := range availableThemes.Site {
			if t.ID == cfg.Site.Theme {
				found = true
				break
			}
		}
		if !found {
			return ErrInvalidSiteTheme
		}
	}

	// If Admin.Theme is not empty, check if it exists in available admin themes
	if cfg.Admin.Theme != "" {
		found := false
		for _, t := range availableThemes.Admin {
			if t.ID == cfg.Admin.Theme {
				found = true
				break
			}
		}
		if !found {
			return ErrInvalidAdminTheme
		}
	}

	// 校验 ThemeConfig 中的键是否满足主题 metadata 中定义的配置
	if cfg.Site.Theme == "" || cfg.Site.ThemeConfig == nil {
		return nil
	}

	// 找到当前激活的主题
	var activeThemeMeta theme.ThemeMeta
	found := false
	for _, t := range availableThemes.Site {
		if t.ID == cfg.Site.Theme {
			activeThemeMeta = t
			found = true
			break
		}
	}
	if !found {
		return ErrInvalidSiteTheme
	}

	// 如果主题没有定义配置，允许任何配置
	if activeThemeMeta.Config == nil {
		return nil
	}

	// 检查 metadata 中定义的必需键是否都在 ThemeConfig 中存在
	for requiredKey := range activeThemeMeta.Config {
		if _, exists := cfg.Site.ThemeConfig[requiredKey]; !exists {
			return fmt.Errorf("missing required theme config key: %s (defined in theme metadata)", requiredKey)
		}
	}

	// ThemeConfig 可以包含额外的未知键，不需要检查

	return nil
}

// SyncThemeConfig 同步主题配置，将 metadata.config 中定义但 ThemeConfig 中缺失的键添加进去
func SyncThemeConfig(cfg *Config, availableThemes *theme.ThemeList) {
	if cfg.Site.Theme == "" {
		return
	}

	// 找到当前激活的主题
	var activeThemeMeta theme.ThemeMeta
	found := false
	for _, t := range availableThemes.Site {
		if t.ID == cfg.Site.Theme {
			activeThemeMeta = t
			found = true
			break
		}
	}
	if !found || activeThemeMeta.Config == nil {
		return
	}

	// 初始化 ThemeConfig（如果为 nil）
	if cfg.Site.ThemeConfig == nil {
		cfg.Site.ThemeConfig = make(map[string]interface{})
	}

	// 只添加缺失的键，不修改已存在的键
	for requiredKey, defaultValue := range activeThemeMeta.Config {
		if _, exists := cfg.Site.ThemeConfig[requiredKey]; !exists {
			cfg.Site.ThemeConfig[requiredKey] = defaultValue
		}
	}
}
