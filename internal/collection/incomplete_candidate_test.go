package collection

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/overmindv/task-hunter/internal/parser/domain"
	"github.com/overmindv/task-hunter/internal/parser/source/leetcode"
)

func TestWebsiteCandidatePreservesMissingStatementAndAttribution(t *testing.T) {
	t.Parallel()
	const url = "https://leetcode.com/problems/example-problem"

	for _, tc := range []struct {
		name      string
		paidField string
		accepted  bool
	}{
		{
			name:      "public",
			paidField: ",\"isPaidOnly\":false",
			accepted:  true,
		},
		{
			name:      "paid",
			paidField: ",\"isPaidOnly\":true",
		},
		{
			name: "unverified access",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &http.Client{
				Transport: statementResponse(tc.paidField),
			}
			adapter := leetcode.NewCollector(domain.SourceLeetCode, client).WithMinInterval(time.Millisecond)
			t.Cleanup(func() { _ = adapter.Close() })
			reader := &DirectWebsiteReader{
				leetcode: adapter,
			}
			worker := NewWorker(nil, nil, reader, nil, "test", time.Second, time.Minute)
			candidates, _, err := worker.collectWebsite(t.Context(), Job{
				ID:                uuid.New(),
				MaxItemsPerSource: 1,
			}, JobSource{
				SourceID: sourceLeetCode,
				URL:      url,
			})
			if !tc.accepted {
				if err == nil || len(candidates) != 0 {
					t.Fatal("нельзя импортировать недоступную задачу")
				}

				return
			}
			if err != nil || len(candidates) != 1 {
				t.Fatalf("ожидался кандидат, получено %d: %v", len(candidates), err)
			}
			candidate := candidates[0]
			if candidate.Statement != "" || candidate.SourceURL != url || candidate.ExternalID != url ||
				candidate.SourceName != "LeetCode" || candidate.SourceHash != domain.GenerateSourceHash(domain.SourceLeetCode, url, nil) {
				t.Fatalf("неполное условие или атрибуция потеряны: %+v", candidate)
			}
		})
	}
}

type statementResponse string

func (s statementResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.String() != "https://leetcode.com/graphql" {
		return nil, fmt.Errorf("unexpected fixture request")
	}
	body := `{"data":{"question":{"questionId":"1","title":"Example Problem","titleSlug":"example-problem","difficulty":"Easy","content":null` + string(s) + `}}}`

	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}
