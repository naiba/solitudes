package router

import (
	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

// The upload and image cache limits are settings (Config.Limits); these read
// the running configuration, with the defaults where none is loaded.
func currentLimits() *model.Config {
	if solitudes.System == nil || solitudes.System.Config() == nil {
		return &model.Config{}
	}
	return solitudes.System.Config()
}

func uploadLimitBytes() int64 { return currentLimits().UploadLimitBytes() }

// uploadRequestLimitBytes bounds a whole upload request: one file of the
// maximum size plus the multipart framing around it.
func uploadRequestLimitBytes() int64 { return uploadLimitBytes() + 1<<20 }

func remoteImageLimitBytes() int64 { return int64(currentLimits().RemoteImageLimitMB()) << 20 }

// imageCacheLimitBytes is a variable so tests can hold the cache to a few
// bytes.
var imageCacheLimitBytes = func() int64 { return int64(currentLimits().ImageCacheLimitMB()) << 20 }
