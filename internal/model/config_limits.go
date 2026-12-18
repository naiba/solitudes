package model

import "fmt"

// Defaults and allowed ranges of Config.Limits, in MB.
const (
	DefaultUploadMB      = 50
	DefaultRemoteImageMB = 5
	DefaultImageCacheMB  = 512

	MaxUploadMB      = 1024
	MaxRemoteImageMB = 50
	MinImageCacheMB  = 16
	MaxImageCacheMB  = 100 * 1024
)

func limitOrDefault(value, fallback int) int {
	if value <= 0 {
		return fallback
	}
	return value
}

// The limits in force are held within the allowed range: the settings page
// checks what an administrator enters, but a value written into the
// configuration file by hand used to apply as written.
func limitInRange(value, low, high int) int { return min(max(value, low), high) }

// UploadLimitMB is the largest file an author may upload.
func (c *Config) UploadLimitMB() int {
	return limitInRange(limitOrDefault(c.Limits.UploadMB, DefaultUploadMB), 1, MaxUploadMB)
}

// RemoteImageLimitMB is the largest remote image the site fetches and caches.
func (c *Config) RemoteImageLimitMB() int {
	return limitInRange(limitOrDefault(c.Limits.RemoteImageMB, DefaultRemoteImageMB), 1, MaxRemoteImageMB)
}

// ImageCacheLimitMB is the space the remote image cache may use; above it
// the least recently viewed images are removed. It always holds one image.
func (c *Config) ImageCacheLimitMB() int {
	return limitInRange(limitOrDefault(c.Limits.ImageCacheMB, DefaultImageCacheMB), max(MinImageCacheMB, c.RemoteImageLimitMB()), MaxImageCacheMB)
}

// UploadLimitBytes is UploadLimitMB in bytes, for the editor and the server.
func (c *Config) UploadLimitBytes() int64 { return int64(c.UploadLimitMB()) << 20 }

// ValidateLimits checks the limits as entered, before they are held in range.
func (c *Config) ValidateLimits() error {
	upload := limitOrDefault(c.Limits.UploadMB, DefaultUploadMB)
	remote := limitOrDefault(c.Limits.RemoteImageMB, DefaultRemoteImageMB)
	cache := limitOrDefault(c.Limits.ImageCacheMB, DefaultImageCacheMB)
	switch {
	case upload < 1 || upload > MaxUploadMB:
		return fmt.Errorf("upload limit must be 1–%d MB", MaxUploadMB)
	case remote < 1 || remote > MaxRemoteImageMB:
		return fmt.Errorf("remote image limit must be 1–%d MB", MaxRemoteImageMB)
	case cache < MinImageCacheMB || cache > MaxImageCacheMB:
		return fmt.Errorf("image cache limit must be %d–%d MB", MinImageCacheMB, MaxImageCacheMB)
	case cache < remote:
		return fmt.Errorf("image cache limit must be at least the remote image limit")
	}
	return nil
}
