package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/zwhu/memlane/app/api"
	kitui "github.com/zwhu/memlane/kit/ui"
)

const (
	maxActiveListItems = 300
	knowledgeBatch     = 30
)

func EnforceSlidingWindowDir[T any](rows []T, trimFront bool) (kept, evicted []T) {
	if len(rows) <= maxActiveListItems {
		return rows, nil
	}
	if trimFront {
		drop := len(rows) - maxActiveListItems
		return slices.Clone(rows[drop:]), rows[:drop]
	}
	return slices.Clone(rows[:maxActiveListItems]), rows[maxActiveListItems:]
}

func ShouldSilentRefreshOnCatalogChange(scrollY float32, readingDetail, busy bool) bool {
	return scrollY <= 0 && !readingDetail && !busy
}

// BodyVersionChanged reports a catalog row with evidence of changed content.
func BodyVersionChanged(oldHash, newHash, oldUpdated, newUpdated string) bool {
	if oldHash != "" && newHash != "" && oldHash != newHash {
		return true
	}
	return oldUpdated != "" && newUpdated != "" && oldUpdated != newUpdated
}

// AppendDistinct de-duplicates a cursor page before adding it to active rows.
func AppendDistinct[T any](rows, extra []T, key func(T) string) []T {
	return append(rows, DistinctPageRows(rows, extra, key)...)
}

func DistinctPageRows[T any](rows, extra []T, key func(T) string) []T {
	seen := make(map[string]bool, len(rows)+len(extra))
	for _, item := range rows {
		seen[key(item)] = true
	}
	var distinct []T
	for _, item := range extra {
		if k := key(item); !seen[k] {
			seen[k] = true
			distinct = append(distinct, item)
		}
	}
	return distinct
}

type KnowledgeFilter struct {
	CategoryFilter string
	RecallFilter   map[string]bool
}

func SortByRecalls[T any](rows []T, byRecalls bool, key, date func(T) string, recalls func(T) int64) {
	sort.SliceStable(rows, func(i, j int) bool {
		if byRecalls {
			if x, y := recalls(rows[i]), recalls(rows[j]); x != y {
				return x > y
			}
		}
		if x, y := DateOrder(date(rows[i])), DateOrder(date(rows[j])); !x.Equal(y) {
			return x.After(y)
		}
		return key(rows[i]) < key(rows[j])
	})
}

func FilterKnowledge[T any](rows []T, filter KnowledgeFilter, id, category func(T) string) []T {
	if len(filter.RecallFilter) == 0 && filter.CategoryFilter == "" {
		return rows
	}
	filtered := make([]T, 0, len(rows))
	for _, row := range rows {
		if (len(filter.RecallFilter) == 0 || filter.RecallFilter[id(row)]) &&
			(filter.CategoryFilter == "" || filter.CategoryFilter == category(row)) {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

var lessonTypeLabels = map[string]string{
	"state": "项目状态", "pitfall": "踩坑经验", "convention": "项目约定",
	"location": "代码位置与关联", "change": "代码变更", "constraint": "约束条件", "other": "其他",
}

func BasisFields(direct bool, meta map[string]any) []ReadingField {
	if direct {
		return []ReadingField{{"保存方式", "直接保存"}}
	}
	value := func(key string) string {
		s, _ := meta[key].(string)
		return strings.TrimSpace(s)
	}
	kind := value("lesson_type")
	label := lessonTypeLabels[kind]
	if label == "" {
		label = "未记录"
		if kind != "" {
			label = "未识别分类（" + kind + "）"
		}
	}
	fields := []ReadingField{{"记录分类", label}}
	key := value("state_key")
	if kind == "state" && key == "test-baseline" {
		fields = append(fields, ReadingField{"分类规则", "测试基线：记录测试命令、通过数和失败数作为项目状态。"})
	} else if kind == "state" && strings.HasPrefix(key, "footprint:") && len(key) > len("footprint:") {
		fields = append(fields, ReadingField{"分类规则", "功能现状：记录该功能当前涉及的实现范围。"})
	}
	// Native distilled memories carry no accept-reason ledger; only show the
	// learning context when the engine actually recorded one.
	if why := value("why_learned"); why != "" {
		fields = append(fields, ReadingField{"学习情境", why})
	}
	return fields
}

func sourceCalendarDate(value string) (string, bool) {
	t, err := time.Parse("2006-01-02", value)
	return t.Format("2006-01-02"), err == nil && len(value) == 10
}

func DateOrder(value string) time.Time {
	if day, ok := sourceCalendarDate(value); ok {
		at, _ := time.Parse("2006-01-02", day)
		return at
	}
	at, _ := officialTime(value)
	return at
}

func KnowledgeDay(location *time.Location, created string, sourceDates ...string) (string, bool) {
	for _, value := range sourceDates {
		if day, ok := sourceCalendarDate(value); ok {
			return day, true
		}
	}
	if at, ok := officialTime(created); ok {
		if location == nil {
			location = time.Local
		}
		return at.In(location).Format("2006-01-02"), true
	}
	return "", false
}

func FetchKnowledgePage[T any](ctx context.Context, opts api.KnowledgePageOptions, fetch func(context.Context, api.KnowledgePageOptions) (T, error)) (T, error) {
	if opts.Limit <= 0 {
		opts.Limit = knowledgeBatch
	}
	return fetch(ctx, opts)
}

var ErrInvalidBody = errors.New("文档正文无效")

func ValidateBody(dataset, id, resultDataset, resultID string, body *string) error {
	match := func(a, b string) bool {
		return a != "" && b != "" && strings.EqualFold(strings.ReplaceAll(a, "-", ""), strings.ReplaceAll(b, "-", ""))
	}
	if body == nil || !match(dataset, resultDataset) || !match(id, resultID) {
		return fmt.Errorf("文档正文回执不完整: %w", ErrInvalidBody)
	}
	if !utf8.ValidString(*body) || strings.IndexByte(*body, 0) >= 0 {
		return fmt.Errorf("此文档不是 UTF-8 文本: %w", ErrInvalidBody)
	}
	return nil
}

func readingAPIStatus(err error, codes ...int) bool {
	var e *api.APIError
	if !errors.As(err, &e) {
		return false
	}
	for _, code := range codes {
		if e.Status == code {
			return true
		}
	}
	return false
}

// CopyBody returns the text eligible for the reader's copy action.
func CopyBody(body string, loaded, unavailable bool) (string, bool) {
	if !loaded || unavailable {
		return "", false
	}
	return body, true
}

func CatalogUpdateBanner(c *ui.Context, tokens *kitui.Tokens, renderRefresh func()) {
	ui.Row(c.Key("knowledge-new-catalog-banner")).FillWidth().Padding(kitui.Sp1, kitui.Sp4).
		Gap(kitui.Sp2).AlignItems(ui.Center).Background(tokens.AccentSofter).Shrink(0).Children(func() {
		ui.Text(c, "有新记忆可用").Font(kitui.FontUI).FontSize(kitui.FSCaption).FontWeight(500).TextColor(tokens.Text1).SingleLine()
		ui.Spacer(c)
		renderRefresh()
	})
}
