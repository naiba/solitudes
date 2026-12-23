package router

import (
	"net/url"

	"gorm.io/gorm"

	"github.com/naiba/solitudes/internal/model"
	"github.com/naiba/solitudes/pkg/siteurl"
)

func redirectRevision(path string) (string, uint, bool) {
	slug, version, ok := articleLinkParts(path)
	return slug, version, ok && version != 0
}

// Only automatic aliases identify an article. A manual redirect may lead
// anywhere and cannot claim its destination's history or Webmentions.
func renamedArticle(db *gorm.DB, slug string) (*model.Article, error) {
	owner := db.Model(&model.RedirectRule{}).Select("article_id").Where("source_path=? AND article_id IS NOT NULL", siteurl.ArticlePath(slug))
	var article model.Article
	result := db.Where("id IN (?)", owner).Limit(1).Find(&article)
	if result.Error != nil || result.RowsAffected == 0 {
		return nil, result.Error
	}
	return &article, nil
}

func articleRevisionRedirect(db *gorm.DB, path string, viewer *model.Account, checkAccess bool) (string, error) {
	slug, version, ok := redirectRevision(path)
	if !ok {
		return "", nil
	}
	var article model.Article
	result := db.Select("id", "slug", "version", "visibility", "author_id").Where("slug = ?", slug).Limit(1).Find(&article)
	if result.Error != nil {
		return "", result.Error
	}
	if result.RowsAffected == 0 {
		renamed, err := renamedArticle(db, slug)
		if err != nil || renamed == nil {
			return "", err
		}
		if checkAccess && !renamed.CanRead(viewer) {
			return "", gorm.ErrRecordNotFound
		}
		if exists, err := articleVersionExists(db, renamed, version); err != nil || !exists {
			return "", err
		}
		return siteurl.ArticleVersionPath(renamed.Slug, version), nil
	}
	if article.Version != version {
		return "", nil
	}
	if checkAccess && !article.CanRead(viewer) {
		return "", gorm.ErrRecordNotFound
	}
	return normalizedRedirectURL(siteurl.ArticlePath(article.Slug), false)
}

// Validate every source after a mutation, not just the new rule's downstream.
// Extending a valid chain must not silently push existing upstream URLs beyond
// the runtime hop limit. Bulk reads keep this admin-only check linear in graph
// size instead of issuing one SQL query per hop per source.
func validateRedirectGraph(tx *gorm.DB) error {
	var rules []model.RedirectRule
	if err := tx.Find(&rules).Error; err != nil {
		return err
	}
	if len(rules) == 0 {
		return nil
	}
	var ids, slugs []string
	for _, rule := range rules {
		if rule.ArticleID != nil {
			ids = append(ids, *rule.ArticleID)
			continue
		}
		target, err := url.Parse(rule.TargetPath)
		if err != nil {
			return err
		}
		if slug, _, ok := redirectRevision(canonicalPath(target.EscapedPath())); ok {
			slugs = append(slugs, slug)
		}
	}
	var articles []model.Article
	if len(ids) > 0 || len(slugs) > 0 {
		if err := tx.Select("id", "slug", "version").Where("id IN ? OR slug IN ?", ids, slugs).Find(&articles).Error; err != nil {
			return err
		}
	}
	byID, bySlug := make(map[string]model.Article), make(map[string]model.Article)
	for _, article := range articles {
		byID[article.ID] = article
		bySlug[article.Slug] = article
	}
	edges := make(map[string]string, len(rules))
	aliases := make(map[string]model.Article)
	for _, rule := range rules {
		if redirectSystemPath(rule.SourcePath) {
			continue
		}
		target := rule.TargetPath
		if rule.ArticleID != nil {
			article, ok := byID[*rule.ArticleID]
			if !ok {
				return gorm.ErrRecordNotFound
			}
			target = siteurl.ArticlePath(article.Slug)
			aliases[rule.SourcePath] = article
		}
		normalized, err := normalizedRedirectURL(target, false)
		if err != nil {
			return err
		}
		parsed, err := url.Parse(normalized)
		if err != nil {
			return err
		}
		edges[rule.SourcePath] = parsed.EscapedPath()
	}
	// Follow implicit edges as we visit them. A renamed current edition
	// can add two successive hops, either of which a manual rule may override.
	next := func(path string) string {
		if target, ok := edges[path]; ok {
			return target
		}
		slug, version, ok := redirectRevision(path)
		if !ok {
			return ""
		}
		if article, live := bySlug[slug]; live {
			if article.Version == version {
				return siteurl.ArticlePath(slug)
			}
		} else if owner, renamed := aliases[siteurl.ArticlePath(slug)]; renamed && version <= owner.Version {
			return siteurl.ArticleVersionPath(owner.Slug, version)
		}
		return ""
	}
	depths := make(map[string]int, len(edges))
	visiting := make(map[string]bool, len(edges))
	var visit func(string, int) (int, error)
	visit = func(source string, stackDepth int) (int, error) {
		if redirectSystemPath(source) {
			return 0, nil
		}
		target := next(source)
		if target == "" {
			return 0, nil
		}
		if visiting[source] {
			return 0, newHTTPError(409, "redirect cycle detected")
		}
		if depth, ok := depths[source]; ok {
			return depth, nil
		}
		if stackDepth >= maxRedirectHops {
			return 0, newHTTPError(409, "redirect chain exceeds limit")
		}
		visiting[source] = true
		depth, err := visit(target, stackDepth+1)
		if err != nil {
			return 0, err
		}
		visiting[source] = false
		depth++
		if depth > maxRedirectHops {
			return 0, newHTTPError(409, "redirect chain exceeds limit")
		}
		depths[source] = depth
		return depth, nil
	}
	for source := range edges {
		if _, err := visit(source, 0); err != nil {
			return err
		}
	}
	return nil
}
