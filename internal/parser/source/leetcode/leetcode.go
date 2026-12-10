// Package leetcode реализует сбор задач с LeetCode через GraphQL API.
//
// LeetCode использует динамическую загрузку (React), поэтому напрямую
// парсить HTML-страницы невозможно. Используется публичный GraphQL-эндпоинт:
//
//	POST https://leetcode.com/graphql
//
// Запрос списка задач:
//
//	query problemsetQuestionList($limit: Int, $skip: Int) {
//	  problemsetQuestionList: questionList(
//	    categorySlug: "", limit: $limit, skip: $skip
//	  ) {
//	    total: totalNum
//	    questions: data {
//	      title titleSlug difficulty topicTags { name }
//	    }
//	  }
//	}
//
// Запрос деталей задачи:
//
//	query questionData($titleSlug: String!) {
//	  question(titleSlug: $titleSlug) {
//	    questionId title titleSlug difficulty content topicTags { name }
//	  }
//	}
//
// Запрос problem-list (набор задач по ссылке /problem-list/{slug}):
//
//	query favoriteQuestionList($favoriteSlug: String!) {
//	  favoriteQuestionList(favoriteSlug: $favoriteSlug) {
//	    hasMore
//	    questions { title titleSlug difficulty topicTags { name } }
//	  }
//	}
//
// Ответ приходит одним куском, но флаг hasMore показывает, что список длиннее
// выданной страницы: публичный API не принимает limit/skip, поэтому добрать
// остаток нельзя. Такой ответ и пропущенные детали помечаются как неполные,
// чтобы подборка не выглядела собранной целиком. Публичное имя списка
// (например, "Top 100 Liked Questions") без авторизации недоступно, поэтому
// display-имя выводит клиент из slug.
package leetcode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/overmindv/task-hunter/internal/parser/domain"
	"github.com/overmindv/task-hunter/internal/parser/source"
)

const (
	httpsScheme  = "https"
	twoSumTitle  = "Two Sum"
	leetcodeHost = "leetcode.com"
)

// httpClient — интерфейс HTTP-клиента для мокания в тестах.
type httpClient interface {
	Do(req *http.Request) (*http.Response, error)
}

// Collector собирает задачи с LeetCode.
const (
	maxScheduledProblems = 50
	maxFavoriteProblems  = 100
)

type Collector struct {
	id          domain.SourceID
	client      httpClient
	lastSlugs   map[string]struct{} // slug задачи для дедупликации
	rateLimiter *time.Ticker
	userAgent   string
	baseURL     string
	mu          sync.Mutex
}

// NewCollector создаёт коллектор LeetCode.
func NewCollector(id domain.SourceID, client httpClient) *Collector {
	return &Collector{
		id:          id,
		client:      client,
		lastSlugs:   make(map[string]struct{}),
		rateLimiter: time.NewTicker(3100 * time.Millisecond), // 3.1s > 3s requirement
		userAgent:   "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
		baseURL:     "https://leetcode.com",
	}
}

// WithMinInterval устанавливает минимальный интервал между запросами (для тестов).
func (c *Collector) WithMinInterval(d time.Duration) *Collector {
	c.rateLimiter.Stop()
	c.rateLimiter = time.NewTicker(d)

	return c
}

// WithUserAgent устанавливает User-Agent.
func (c *Collector) WithUserAgent(ua string) *Collector {
	c.userAgent = ua

	return c
}

// ID возвращает идентификатор источника.
func (c *Collector) ID() domain.SourceID {
	return c.id
}

// Connect для LeetCode — no-op (HTTP без постоянного соединения).
func (c *Collector) Connect(_ context.Context) error {
	return nil
}

// Close освобождает ресурсы.
func (c *Collector) Close() error {
	c.rateLimiter.Stop()

	return nil
}

// --- GraphQL types ---

type gqlRequest struct {
	Query     string `json:"query"`
	Variables any    `json:"variables,omitempty"`
}

type gqlProblemsetResponse struct {
	Data struct {
		ProblemsetQuestionList struct {
			Total     int              `json:"total"`
			Questions []lcProblemBrief `json:"questions"`
		} `json:"problemsetQuestionList"`
	} `json:"data"`
	Errors []gqlError `json:"errors,omitempty"`
}

type gqlQuestionResponse struct {
	Data struct {
		Question *lcQuestionDetail `json:"question"`
	} `json:"data"`
	Errors []gqlError `json:"errors,omitempty"`
}

type gqlFavoriteListResponse struct {
	Data struct {
		FavoriteQuestionList struct {
			HasMore   bool             `json:"hasMore"`
			Questions []lcProblemBrief `json:"questions"`
		} `json:"favoriteQuestionList"`
	} `json:"data"`
	Errors []gqlError `json:"errors,omitempty"`
}

type gqlError struct {
	Message string `json:"message"`
}

type lcProblemBrief struct {
	TitleSlug  string  `json:"titleSlug"`
	Title      string  `json:"title"`
	Difficulty string  `json:"difficulty"`
	TopicTags  []lcTag `json:"topicTags"`
}

type lcQuestionDetail struct {
	QuestionID       string  `json:"questionId"`
	Title            string  `json:"title"`
	TitleSlug        string  `json:"titleSlug"`
	Difficulty       string  `json:"difficulty"`
	Content          string  `json:"content"`
	PaidOnly         *bool   `json:"isPaidOnly"`
	TopicTags        []lcTag `json:"topicTags"`
	ExampleTestcases string  `json:"exampleTestcases"`
	SampleTestCase   string  `json:"sampleTestCase"`
}

type lcTag struct {
	Name string `json:"name"`
}

// --- GraphQL queries ---

const problemsetQuery = `query problemsetQuestionList($limit: Int, $skip: Int) {
  problemsetQuestionList: questionList(
    categorySlug: "", limit: $limit, skip: $skip
  ) {
    total: totalNum
    questions: data {
      title
      titleSlug
      difficulty
      topicTags { name }
    }
  }
}`

const questionQuery = `query questionData($titleSlug: String!) {
  question(titleSlug: $titleSlug) {
    questionId
    title
    titleSlug
    difficulty
    content
    isPaidOnly
    topicTags { name }
	exampleTestcases
	sampleTestCase
  }
}`

const favoriteListQuery = `query favoriteQuestionList($favoriteSlug: String!) {
  favoriteQuestionList(favoriteSlug: $favoriteSlug) {
    hasMore
    questions {
      title
      titleSlug
      difficulty
      topicTags { name }
    }
  }
}`

// --- Collect ---

// Collect собирает задачи с LeetCode.
func (c *Collector) Collect(ctx context.Context) ([]domain.RawTask, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// 1. Получаем список задач
	problems, err := c.fetchProblemset(ctx)
	if err != nil {
		return nil, fmt.Errorf("leetcode: fetch problemset: %w", err)
	}

	if len(problems) == 0 {
		slog.Debug("leetcode: no problems found")

		return nil, nil
	}

	slog.Debug("leetcode: fetched problems", "count", len(problems))

	// 2. Для каждой задачи загружаем детали
	var tasks []domain.RawTask
	for _, p := range problems {
		if ctx.Err() != nil {
			break
		}
		if _, seen := c.lastSlugs[p.TitleSlug]; seen {
			continue // уже обработали
		}

		detail, err := c.fetchQuestionDetail(ctx, p.TitleSlug)
		if err != nil {
			if errors.Is(err, source.ErrRateLimited) {
				break
			}
			slog.Warn("leetcode: failed to fetch question detail",
				"slug", p.TitleSlug, "error", err)

			continue
		}

		if !detail.isImportable(p.TitleSlug) {

			continue
		}

		rawTask := c.problemToRawTask(detail)
		tasks = append(tasks, rawTask)
		c.lastSlugs[p.TitleSlug] = struct{}{}
	}

	return tasks, nil
}

// CollectURL загружает одну задачу LeetCode по каноническому slug.
func (c *Collector) CollectURL(ctx context.Context, rawURL string) (domain.RawTask, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != httpsScheme || parsed.Hostname() != leetcodeHost {
		return domain.RawTask{}, fmt.Errorf("leetcode: invalid task URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 || parts[0] != "problems" || parts[1] == "" {
		return domain.RawTask{}, fmt.Errorf("leetcode: unsupported task URL")
	}
	detail, err := c.fetchQuestionDetail(ctx, parts[1])
	if err != nil {
		return domain.RawTask{}, fmt.Errorf("leetcode: fetch direct task: %w", err)
	}
	if !detail.isImportable(parts[1]) {
		return domain.RawTask{}, fmt.Errorf("leetcode: task content is unavailable")
	}

	return c.problemToRawTask(detail), nil
}

// CollectProblemListURL загружает задачи problem-list по каноническому slug.
// В отличие от CollectURL (одна задача) возвращает набор задач из списка.
// Признак incomplete означает, что список длиннее выданной страницы (hasMore)
// или часть задач не удалось загрузить: такой результат нельзя считать полным.
func (c *Collector) CollectProblemListURL(ctx context.Context, rawURL string) ([]domain.RawTask, bool, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != httpsScheme || parsed.Hostname() != leetcodeHost {
		return nil, false, fmt.Errorf("leetcode: invalid problem list URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 || parts[0] != "problem-list" || parts[1] == "" || !isSlug(parts[1]) {
		return nil, false, fmt.Errorf("leetcode: unsupported problem list URL")
	}

	problems, hasMore, err := c.fetchFavoriteList(ctx, parts[1])
	if err != nil {
		return nil, false, fmt.Errorf("leetcode: fetch problem list: %w", err)
	}

	// Детали каждой задачи тянем тем же rate-limited запросом, что и одну задачу.
	// Порядок списка сохраняется: tasks присваивает позицию по этому порядку.
	tasks := make([]domain.RawTask, 0, len(problems))
	skipped := 0
	for _, p := range problems {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		detail, err := c.fetchQuestionDetail(ctx, p.TitleSlug)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if errors.Is(err, source.ErrRateLimited) {
				return tasks, true, nil
			}
			skipped++

			continue
		}
		if !detail.isImportable(p.TitleSlug) {
			skipped++

			continue
		}
		tasks = append(tasks, c.problemToRawTask(detail))
	}

	incomplete := hasMore || skipped > 0
	if incomplete {
		slog.Warn("leetcode: problem list collected partially",
			"requested", len(problems), "collected", len(tasks),
			"skipped", skipped, "has_more", hasMore)
	}

	return tasks, incomplete, nil
}

// fetchFavoriteList получает набор задач leetcode problem-list через GraphQL.
// Второе значение — hasMore: список длиннее выданной страницы.
func (c *Collector) fetchFavoriteList(ctx context.Context, favoriteSlug string) ([]lcProblemBrief, bool, error) {
	if err := source.WaitRateLimit(ctx, c.rateLimiter); err != nil {
		return nil, false, err
	}

	body, err := c.doGQL(ctx, gqlRequest{
		Query: favoriteListQuery,
		Variables: map[string]string{
			"favoriteSlug": favoriteSlug,
		},
	})
	if err != nil {
		return nil, false, err
	}

	var resp gqlFavoriteListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, false, fmt.Errorf("parse favorite list response: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, false, fmt.Errorf("graphql errors: %v", resp.Errors)
	}

	list := resp.Data.FavoriteQuestionList

	return list.Questions[:min(len(list.Questions), maxFavoriteProblems)], list.HasMore || len(list.Questions) > maxFavoriteProblems, nil
}

// isSlug разрешает безопасные slug из букв, цифр, дефиса и подчёркивания.
func isSlug(value string) bool {
	if value == "" {
		return false
	}
	for _, symbol := range value {
		if (symbol < 'a' || symbol > 'z') && (symbol < 'A' || symbol > 'Z') && (symbol < '0' || symbol > '9') && symbol != '-' && symbol != '_' {
			return false
		}
	}

	return true
}

// fetchProblemset получает список задач через GraphQL.
func (c *Collector) fetchProblemset(ctx context.Context) ([]lcProblemBrief, error) {
	if err := source.WaitRateLimit(ctx, c.rateLimiter); err != nil {
		return nil, err
	}

	body, err := c.doGQL(ctx, gqlRequest{
		Query: problemsetQuery,
		Variables: map[string]int{
			"limit": maxScheduledProblems,
			"skip":  0,
		},
	})
	if err != nil {
		return nil, err
	}

	var resp gqlProblemsetResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse problemset response: %w", err)
	}

	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("graphql errors: %v", resp.Errors)
	}

	questions := resp.Data.ProblemsetQuestionList.Questions

	return questions[:min(len(questions), maxScheduledProblems)], nil
}

// fetchQuestionDetail получает детали задачи через GraphQL.
func (c *Collector) fetchQuestionDetail(ctx context.Context, titleSlug string) (*lcQuestionDetail, error) {
	if err := source.WaitRateLimit(ctx, c.rateLimiter); err != nil {
		return nil, err
	}

	body, err := c.doGQL(ctx, gqlRequest{
		Query: questionQuery,
		Variables: map[string]string{
			"titleSlug": titleSlug,
		},
	})
	if err != nil {
		return nil, err
	}

	var resp gqlQuestionResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse question response: %w", err)
	}

	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("graphql errors: %v", resp.Errors)
	}

	if resp.Data.Question == nil {
		return nil, fmt.Errorf("question not found: %s", titleSlug)
	}

	return resp.Data.Question, nil
}

// doGQL выполняет GraphQL-запрос.
func (c *Collector) doGQL(ctx context.Context, req gqlRequest) ([]byte, error) {
	reqBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/graphql", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Origin", c.baseURL)
	httpReq.Header.Set("User-Agent", c.userAgent)
	httpReq.Header.Set("Referer", c.baseURL+"/problemset/")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("access denied (403) — possible captcha or IP ban")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, err := source.ReadBody(resp.Body, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	return body, nil
}

// problemToRawTask преобразует lcQuestionDetail в RawTask.
// isImportable требует подтверждения публичного доступа, когда условия нет.
func (q *lcQuestionDetail) isImportable(expectedSlug string) bool {
	if q.TitleSlug != expectedSlug || strings.TrimSpace(q.Title) == "" ||
		(q.PaidOnly != nil && *q.PaidOnly) || DetectBlockingPage(q.Content) {
		return false
	}
	if strings.TrimSpace(q.Content) != "" {
		return true
	}

	return q.PaidOnly != nil && strings.TrimSpace(q.QuestionID) != ""
}

func (c *Collector) problemToRawTask(q *lcQuestionDetail) domain.RawTask {
	problemURL := fmt.Sprintf("%s/problems/%s", c.baseURL, q.TitleSlug)
	tags := make([]domain.Tag, len(q.TopicTags))
	for i, t := range q.TopicTags {
		tags[i] = domain.Tag(t.Name)
	}
	statement, examples, constraints := parseQuestionContent(q.Content)

	return domain.RawTask{
		Source: domain.Source{
			ID:   c.id,
			Name: "LeetCode",
			Type: domain.SourceTypeWebsite,
		},
		RawContent:  []byte(q.Content),
		SourceURL:   problemURL,
		RetrievedAt: time.Now(),
		Title:       q.Title,
		Statement:   statement,
		Examples:    examples,
		Constraints: constraints,
		Difficulty:  MapDifficulty(q.Difficulty),
		Tags:        tags,
	}
}

// parseQuestionContent извлекает условие, открытые примеры и ограничения из HTML LeetCode.
func parseQuestionContent(content string) (string, []domain.Example, []string) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(content))
	if err != nil {
		return strings.TrimSpace(content), nil, nil
	}

	examples := extractExamples(doc)

	constraints := make([]string, 0)
	doc.Find("ul").EachWithBreak(func(_ int, selection *goquery.Selection) bool {
		previous := strings.ToLower(cleanText(selection.Prev().Text()))
		if !strings.Contains(previous, "constraints") {
			return true
		}
		selection.Find("li").Each(func(_ int, item *goquery.Selection) {
			if value := cleanText(item.Text()); value != "" {
				constraints = append(constraints, value)
			}
		})

		return false
	})

	parts := make([]string, 0)
	doc.Find("body").Children().EachWithBreak(func(_ int, selection *goquery.Selection) bool {
		value := cleanText(selection.Text())
		lower := strings.ToLower(value)
		if strings.HasPrefix(lower, "example ") || lower == "constraints:" || lower == "constraints" {
			return false
		}
		if value != "" {
			parts = append(parts, value)
		}

		return true
	})

	return strings.Join(parts, "\n\n"), examples, constraints
}

const (
	exampleInputLabel       = "input:"
	exampleOutputLabel      = "output:"
	exampleExplanationLabel = "explanation:"
)

// extractExamples поддерживает блоки pre и новый формат с отдельными абзацами.
func extractExamples(doc *goquery.Document) []domain.Example {
	var examples []domain.Example
	var paragraphs strings.Builder
	flush := func() {
		if example, ok := parseExample(paragraphs.String()); ok {
			examples = append(examples, example)
		}
		paragraphs.Reset()
	}

	doc.Find("pre, body > *:not(pre)").Each(func(_ int, selection *goquery.Selection) {
		if selection.Is("pre") {
			flush()
			if example, ok := parseExample(selection.Text()); ok {
				examples = append(examples, example)
			}

			return
		}
		if !selection.Is("p") {
			flush()

			return
		}

		label := strings.ToLower(cleanText(selection.Children().First().Text()))
		switch label {
		case exampleInputLabel, exampleOutputLabel, exampleExplanationLabel:
			if label == exampleInputLabel {
				flush()
			}
			paragraphs.WriteString(cleanText(selection.Text()))
			paragraphs.WriteByte('\n')
		default:
			flush()
		}
	})
	flush()

	return examples
}

// parseExample разбирает один открытый блок Input/Output.
func parseExample(value string) (domain.Example, bool) {
	lower := strings.ToLower(value)
	inputIndex := strings.Index(lower, exampleInputLabel)
	outputIndex := strings.Index(lower, exampleOutputLabel)
	if inputIndex < 0 || outputIndex <= inputIndex {
		return domain.Example{}, false
	}
	input := value[inputIndex+len(exampleInputLabel) : outputIndex]
	output := value[outputIndex+len(exampleOutputLabel):]
	explanation := ""
	if explanationIndex := strings.Index(strings.ToLower(output), exampleExplanationLabel); explanationIndex >= 0 {
		explanation = output[explanationIndex+len(exampleExplanationLabel):]
		output = output[:explanationIndex]
	}

	return domain.Example{
		Input:       strings.TrimSpace(input),
		Output:      strings.TrimSpace(output),
		Explanation: strings.TrimSpace(explanation),
	}, strings.TrimSpace(input) != "" && strings.TrimSpace(output) != ""
}

// cleanText схлопывает служебные HTML-пробелы, сохраняя читаемый текст.
func cleanText(value string) string {
	value = strings.ReplaceAll(value, "\u00a0", " ")

	return strings.Join(strings.Fields(value), " ")
}

// MapDifficulty преобразует строковую сложность LeetCode в domain.Difficulty.
func MapDifficulty(d string) domain.Difficulty {
	switch strings.ToUpper(d) {
	case "EASY":
		return domain.DifficultyEasy
	case "MEDIUM":
		return domain.DifficultyMedium
	case "HARD":
		return domain.DifficultyHard
	default:
		return domain.DifficultyUnknown
	}
}

// DetectBlockingPage проверяет, является ли HTML страницей блокировки (капча, login wall).
func DetectBlockingPage(html string) bool {
	lower := strings.ToLower(html)

	return strings.Contains(lower, "captcha") ||
		strings.Contains(lower, "cf-browser-verification") ||
		strings.Contains(lower, "access denied") ||
		strings.Contains(lower, "please login")
}

// Compile-time check.
var _ source.Collector = (*Collector)(nil)
