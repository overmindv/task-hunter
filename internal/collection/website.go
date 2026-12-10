package collection

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/overmindv/task-hunter/internal/parser/domain"
	"github.com/overmindv/task-hunter/internal/parser/source"
	"github.com/overmindv/task-hunter/internal/parser/source/codeforces"
	"github.com/overmindv/task-hunter/internal/parser/source/coderun"
	"github.com/overmindv/task-hunter/internal/parser/source/leetcode"
)

// WebsiteBatch — задачи, полученные по одной ссылке, и опциональный problem-list,
// из которого они собраны (для ссылок вида /problem-list/{slug}).
// Partial означает, что источник отдал не весь набор: список длиннее страницы
// или часть задач не загрузилась.
type WebsiteBatch struct {
	RawTasks    []domain.RawTask
	ProblemList *ProblemListRef
	Partial     bool
}

// WebsiteReader загружает заранее проверенные канонические ссылки.
// Одна ссылка может вернуть несколько задач (leetcode problem-list).
type WebsiteReader interface {
	ReadURL(ctx context.Context, sourceID, rawURL string) (WebsiteBatch, error)
	Close()
}

// DirectWebsiteReader маршрутизирует ссылки в адаптеры известных сайтов.
type DirectWebsiteReader struct {
	codeforces *codeforces.Collector
	leetcode   *leetcode.Collector
	coderun    *coderun.Collector
}

// NewDirectWebsiteReader создаёт HTTP-адаптер с запретом перехода по redirect.
func NewDirectWebsiteReader(timeout time.Duration) *DirectWebsiteReader {
	return &DirectWebsiteReader{
		codeforces: codeforces.NewCollector(domain.SourceCodeforces, source.NewHTTPClient(timeout)),
		leetcode:   leetcode.NewCollector(domain.SourceLeetCode, source.NewHTTPClient(timeout)),
		coderun:    coderun.NewCollector(domain.SourceCodeRun, source.NewHTTPClient(timeout)),
	}
}

// WithCodeforcesReaderURL настраивает fallback для публичных страниц без доступного блока условия.
func (r *DirectWebsiteReader) WithCodeforcesReaderURL(rawURL string) *DirectWebsiteReader {
	r.codeforces.WithReaderURL(rawURL)

	return r
}

// ReadURL получает задачи по ссылке. Одиночная ссылка задачи возвращает один
// элемент, problem-list — все задачи списка и ссылку на сам список.
func (r *DirectWebsiteReader) ReadURL(ctx context.Context, sourceID, rawURL string) (WebsiteBatch, error) {
	switch sourceID {
	case sourceCodeforces:
		raw, err := r.codeforces.CollectURL(ctx, rawURL)
		if err != nil {
			return WebsiteBatch{}, err
		}

		return WebsiteBatch{
			RawTasks: []domain.RawTask{raw},
		}, nil
	case sourceLeetCode:
		if isLeetCodeProblemListURL(rawURL) {
			tasks, incomplete, err := r.leetcode.CollectProblemListURL(ctx, rawURL)
			if err != nil {
				return WebsiteBatch{}, err
			}

			return WebsiteBatch{
				RawTasks: tasks,
				Partial:  incomplete,
				ProblemList: &ProblemListRef{
					Name:      problemListName(rawURL),
					SourceID:  sourceID,
					SourceURL: rawURL,
				},
			}, nil
		}
		raw, err := r.leetcode.CollectURL(ctx, rawURL)
		if err != nil {
			return WebsiteBatch{}, err
		}

		return WebsiteBatch{
			RawTasks: []domain.RawTask{raw},
		}, nil
	case sourceCodeRun:
		raw, err := r.coderun.CollectURL(ctx, rawURL)
		if err != nil {
			return WebsiteBatch{}, err
		}

		return WebsiteBatch{
			RawTasks: []domain.RawTask{raw},
		}, nil
	default:
		return WebsiteBatch{}, fmt.Errorf("unsupported website source %q", sourceID)
	}
}

// Close останавливает rate limiter адаптеров.
func (r *DirectWebsiteReader) Close() {
	_ = r.codeforces.Close()
	_ = r.leetcode.Close()
	_ = r.coderun.Close()
}

// isLeetCodeProblemListURL проверяет каноническую ссылку leetcode problem-list.
func isLeetCodeProblemListURL(rawURL string) bool {
	return strings.HasPrefix(rawURL, "https://leetcode.com/problem-list/")
}

// problemListName выводит display-имя списка из slug до переименования админом.
func problemListName(rawURL string) string {
	return strings.Trim(strings.TrimPrefix(rawURL, "https://leetcode.com/problem-list/"), "/")
}
