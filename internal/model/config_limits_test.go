package model

import "testing"

func TestLimitsDefaultWhenUnsetAndStayInRange(t *testing.T) {
	var config Config
	if config.UploadLimitMB() != DefaultUploadMB || config.RemoteImageLimitMB() != DefaultRemoteImageMB || config.ImageCacheLimitMB() != DefaultImageCacheMB {
		t.Fatalf("defaults: %d %d %d", config.UploadLimitMB(), config.RemoteImageLimitMB(), config.ImageCacheLimitMB())
	}
	if config.UploadLimitBytes() != DefaultUploadMB<<20 {
		t.Fatalf("upload bytes %d", config.UploadLimitBytes())
	}
	if err := config.ValidateLimits(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	for _, tc := range []struct {
		name                  string
		upload, remote, cache int
		ok                    bool
	}{
		{"smallest", 1, 1, MinImageCacheMB, true},
		{"largest", MaxUploadMB, MaxRemoteImageMB, MaxImageCacheMB, true},
		{"upload too large", MaxUploadMB + 1, 5, 512, false},
		{"remote image too large", 50, MaxRemoteImageMB + 1, 512, false},
		{"cache too small", 50, 5, MinImageCacheMB - 1, false},
		{"cache too large", 50, 5, MaxImageCacheMB + 1, false},
		{"cache smaller than one image", 50, 40, 20, false},
	} {
		config.Limits.UploadMB, config.Limits.RemoteImageMB, config.Limits.ImageCacheMB = tc.upload, tc.remote, tc.cache
		if err := config.ValidateLimits(); (err == nil) != tc.ok {
			t.Errorf("%s: ValidateLimits() = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

// A value written into the configuration file by hand is never checked by
// the settings page; the limits in force stay within the allowed range.
func TestHandWrittenLimitsAreHeldInRange(t *testing.T) {
	var config Config
	config.Limits.UploadMB, config.Limits.RemoteImageMB, config.Limits.ImageCacheMB = 100000, 900, 1
	if config.UploadLimitMB() != MaxUploadMB || config.RemoteImageLimitMB() != MaxRemoteImageMB || config.ImageCacheLimitMB() != MaxRemoteImageMB {
		t.Fatalf("limits in force: %d %d %d", config.UploadLimitMB(), config.RemoteImageLimitMB(), config.ImageCacheLimitMB())
	}
	if config.ValidateLimits() == nil {
		t.Fatal("the settings page must still refuse the values as entered")
	}
	config.Limits.ImageCacheMB = MaxImageCacheMB * 2
	if config.ImageCacheLimitMB() != MaxImageCacheMB {
		t.Fatalf("cache limit in force: %d", config.ImageCacheLimitMB())
	}
}
