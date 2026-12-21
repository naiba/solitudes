package router

import (
	"regexp"

	"github.com/naiba/solitudes/internal/model"
)

// A compact outline counts exactly the headings it renders. Keep the full
// tree intact for other templates and the heading anchors in the article.
func tocThroughDepth(items []*model.ArticleTOC, depth int) []*model.ArticleTOC {
	if depth <= 0 {
		return nil
	}
	outline := make([]*model.ArticleTOC, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		heading := *item
		heading.SubTitles = tocThroughDepth(item.SubTitles, depth-1)
		outline = append(outline, &heading)
	}
	return outline
}

func tocHeadingCount(items []*model.ArticleTOC) int {
	count := 0
	for _, item := range items {
		if item != nil {
			count += 1 + tocHeadingCount(item.SubTitles)
		}
	}
	return count
}

// A heading that opens with its own number of order: "1. 工作台", "2) Setup",
// "1、安装", "一、背景", "（二）实现", "第三章". A number that is part of the
// wording is not one: "2000 年观测记录", "3D 打印", "1.2 版本更新".
var tocOwnNumber = regexp.MustCompile(`^\s*(?:\d{1,3}\s*[.．、)）](?:\s|\p{Han}|$)|[一二三四五六七八九十百]+\s*[、.．]|[（(]\s*[一二三四五六七八九十百\d]+\s*[)）]|第\s*[一二三四五六七八九十百\d]+\s*[章节節部篇回讲講课課卷])`)

// tocSelfNumbered reports whether the author numbered any heading by hand.
// The outline then leaves its own counters out: printing both read
// "2.1. 1. 工作台".
func tocSelfNumbered(items []*model.ArticleTOC) bool {
	for _, item := range items {
		if item != nil && (tocOwnNumber.MatchString(item.Title) || tocSelfNumbered(item.SubTitles)) {
			return true
		}
	}
	return false
}
