package pagination

import (
	"errors"
	"fmt"
	"strconv"

	"gorm.io/gorm"
)

const MaxPage = 1000

var ErrInvalidPage = errors.New("invalid page number")

func Parse(raw string) (int, error) {
	if raw == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxPage {
		return 0, ErrInvalidPage
	}
	return n, nil
}

// Param 分页参数
type Param struct {
	DB      *gorm.DB
	Page    int
	Limit   int
	OrderBy []string
	ShowSQL bool
}

// Paginator 分页返回结果
type Paginator struct {
	TotalRecord int         `json:"total_record"`
	TotalPage   int         `json:"total_page"`
	Offset      int         `json:"offset"`
	Limit       int         `json:"limit"`
	Page        int         `json:"page"`
	PrevPage    int         `json:"prev_page"`
	NextPage    int         `json:"next_page"`
	Records     interface{} `json:"records"`
}

// Paginate 分页查询
func Paging(p *Param, result interface{}) (*Paginator, error) {
	db := p.DB
	if p.ShowSQL {
		db = db.Debug()
	}

	// 设置默认值
	if p.Page == 0 {
		p.Page = 1
	}
	if p.Limit == 0 {
		p.Limit = 10
	}
	if p.Page < 1 || p.Page > MaxPage || p.Limit < 1 || p.Limit > 100 {
		return nil, ErrInvalidPage
	}

	// 添加排序
	if len(p.OrderBy) > 0 {
		for _, order := range p.OrderBy {
			db = db.Order(order)
		}
	}

	// 计算总记录数
	var count int64
	if err := db.Session(&gorm.Session{}).Model(result).Count(&count).Error; err != nil {
		return nil, fmt.Errorf("count page: %w", err)
	}

	pg := NewPaginator(p.Page, p.Limit, int(count), result)
	if err := db.Limit(pg.Limit).Offset(pg.Offset).Find(result).Error; err != nil {
		return nil, fmt.Errorf("query page: %w", err)
	}
	return pg, nil
}

// NewPaginator builds the same navigation metadata for a window fetched by
// a custom query, including pages located by the rank of a specific record.
func NewPaginator(page, limit, total int, records interface{}) *Paginator {
	totalPage := 1
	if total > 0 && limit > 0 {
		totalPage += (total - 1) / limit
	}

	// 计算上一页和下一页
	prevPage := page
	if page > 1 {
		prevPage = page - 1
	}

	nextPage := page
	if page < totalPage && page < MaxPage {
		nextPage = page + 1
	}

	return &Paginator{
		TotalRecord: total,
		TotalPage:   totalPage,
		Offset:      (page - 1) * limit,
		Limit:       limit,
		Page:        page,
		PrevPage:    prevPage,
		NextPage:    nextPage,
		Records:     records,
	}
}
