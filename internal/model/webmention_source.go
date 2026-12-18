package model

import (
	"crypto/sha256"
	"fmt"
	"net/url"

	"github.com/naiba/solitudes/pkg/webmention"
	"gorm.io/gorm"
)

func webmentionSourceKey(source, actor string) string {
	if actor == "" {
		if u, err := url.Parse(source); err == nil {
			return webmention.DocumentKey(u)
		}
	}
	return source
}

// Activity IDs retain their fragments. A document can have several activities.
func WebmentionSourceDigest(source, actor string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(webmentionSourceKey(source, actor))))
}

func (w *Webmention) BeforeCreate(_ *gorm.DB) error {
	w.SourceDigest = WebmentionSourceDigest(w.Source, w.RemoteActorID)
	return nil
}
