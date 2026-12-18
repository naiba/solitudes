package router

import (
	"net/http"

	"gorm.io/gorm"

	"github.com/naiba/solitudes"
	"github.com/naiba/solitudes/internal/model"
)

func pagedTags(writer http.ResponseWriter, httpRequest *http.Request, articles *gorm.DB) (viewData, error) {
	page, err := listPage(queryValue(httpRequest, "page"))
	if err != nil {
		return nil, err
	}
	type tagCount struct {
		Tag   string
		Count int
		Total int64
	}
	var rows []tagCount
	grouped := articles.Model(&model.Article{}).Select("count(*) AS count, unnest(articles.tags) AS tag").Group("tag")
	// The page and the number of tags in one pass: counted separately, every
	// article's tags were unnested and grouped twice per view.
	err = solitudes.System.DB.Table("(?) AS tag_counts", grouped).Select("tag, count, count(*) OVER () AS total").
		Order("count DESC, tag ASC").Limit(51).Offset((page - 1) * 50).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var total int64
	if len(rows) > 0 {
		total = rows[0].Total
	} else if page > 1 {
		// Past the last page no row carries the total.
		if err := solitudes.System.DB.Table("(?) AS tag_counts", grouped).Count(&total).Error; err != nil {
			return nil, err
		}
	}
	if len(rows) > 50 {
		rows = rows[:50]
	}
	tags, counts := make([]string, 0, len(rows)), make([]int, 0, len(rows))
	for _, row := range rows {
		tags = append(tags, row.Tag)
		counts = append(counts, row.Count)
	}
	return viewData{"tags": tags, "counts": counts, "navigation": countedNavigation(writer, httpRequest, "page", page, total, 50, ""), "noindex": page > 1}, nil
}
