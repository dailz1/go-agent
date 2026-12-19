package searchmcp

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func TestSearchSummaryDoesNotBecomeEvidence(t *testing.T) {
	cap := &memoryCapture{}
	tools := memoryTools(t, Config{FetchTools: []string{"web_fetch"}}, cap, newFakeSearch().server)
	result, err := named(t, tools, "web_search").Execute(t.Context(), json.RawMessage(`{"query":"Go"}`))
	if err != nil || result.IsError() || !strings.Contains(result.Content, "search only") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if len(cap.docs) != 0 {
		t.Fatal("search summaries entered the document store")
	}
}

func TestFailedFetchRecordsReasonAndQueryWithoutCapture(t *testing.T) {
	for _, tc := range []struct {
		name   string
		url    string
		reason Reason
	}{
		{name: "unknown URL", url: "https://source.test/missing", reason: RemoteFailed},
		{name: "unparseable page", url: "https://source.test/invalid", reason: InvalidDocument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			records := []Failure{}
			cfg := Config{
				FetchTools: []string{"web_fetch"},
				RecordFailure: func(f Failure) error {
					records = append(records, f)
					return nil
				},
			}
			cap := &memoryCapture{}
			tools := memoryTools(t, cfg, cap, newFakeSearch().server)
			args := json.RawMessage(`{"url":"` + tc.url + `"}`)
			result, err := named(t, tools, "web_fetch").Execute(t.Context(), args)
			if err != nil || !result.IsError() {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			var failure Failure
			if err := json.Unmarshal(result.Data, &failure); err != nil {
				t.Fatal(err)
			}
			if failure.Reason != tc.reason || failure.Arguments != string(args) ||
				len(records) != 1 || records[0] != failure || len(cap.docs) != 0 {
				t.Fatalf("failure=%+v records=%+v captures=%v", failure, records, cap.docs)
			}
		})
	}
}

func TestCaptureAndFailurePersistenceErrorsPropagate(t *testing.T) {
	diskErr := errors.New("disk full")
	for _, tc := range []struct {
		name string
		cfg  Config
		cap  *memoryCapture
		url  string
	}{
		{
			name: "document storage", cfg: Config{FetchTools: []string{"web_fetch"}},
			cap: &memoryCapture{err: diskErr}, url: pageURL,
		},
		{
			name: "failure storage",
			cfg:  Config{RecordFailure: func(Failure) error { return diskErr }},
			cap:  &memoryCapture{}, url: "https://source.test/missing",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tools := memoryTools(t, tc.cfg, tc.cap, newFakeSearch().server)
			result, err := named(t, tools, "web_fetch").Execute(t.Context(), json.RawMessage(`{"url":"`+tc.url+`"}`))
			if !errors.Is(err, diskErr) || result != nil || len(tc.cap.docs) != 0 {
				t.Fatalf("result=%+v err=%v docs=%v", result, err, tc.cap.docs)
			}
		})
	}
}

func TestDocumentResponseValidation(t *testing.T) {
	body, _ := json.Marshal(document{URL: pageURL, Text: "hello\r\nworld"})
	for _, tc := range []struct {
		name    string
		content string
		want    string
	}{
		{name: "text JSON", content: string(body), want: "hello\nworld"},
		{name: "SDK duplicate structured content", content: string(body) + "\n" + string(body), want: "hello\nworld"},
		{name: "missing URL", content: `{"text":"hello"}`},
		{name: "empty text", content: `{"url":"` + pageURL + `","text":""}`},
		{name: "conflicting structured result", content: string(body) + ` {"url":"https://other.test/","text":"other"}`},
		{name: "trailing garbage", content: string(body) + " garbage"},
		{name: "oversize", content: `{"url":"` + pageURL + `","text":"` + strings.Repeat("x", MaxDocumentBytes+1) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := parseDocument(tc.content)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted invalid document: %+v", doc)
				}
				return
			}
			if err != nil || doc.Text != tc.want || doc.URL != pageURL {
				t.Fatalf("document=%+v err=%v", doc, err)
			}
		})
	}
}

type bookCapture struct {
	book *manuscript.Book
	id   string
}

func (c *bookCapture) StoreCleaned(_ string, source, text string) error {
	var err error
	c.id, _, err = c.book.Add(manuscript.Evidence{
		Kind: manuscript.SourceWeb, Source: source, Locator: "2",
		Excerpt: strings.Split(text, "\n")[1], CollectedAt: time.Unix(1700000000, 0).UTC(),
	})
	return err
}

func TestCaptureFeedsRealEvidenceBook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "evidence.json")
	book, err := manuscript.LoadBook(path)
	if err != nil {
		t.Fatal(err)
	}
	cap := &bookCapture{book: book}
	tools := memoryTools(t, Config{FetchTools: []string{"web_fetch"}}, cap, newFakeSearch().server)
	for range 2 {
		if _, err := named(t, tools, "web_fetch").Execute(t.Context(), json.RawMessage(`{"url":"`+pageURL+`"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if book.Len() != 1 || cap.id != manuscript.EvidenceID(pageURL, "2", "second") {
		t.Fatalf("evidence count=%d id=%q", book.Len(), cap.id)
	}
	if err := book.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := manuscript.LoadBook(path)
	if err != nil {
		t.Fatal(err)
	}
	record, ok := loaded.Get(cap.id)
	if !ok || record.Excerpt != "second" || record.Locator != "2" {
		t.Fatalf("persisted evidence=%+v found=%v", record, ok)
	}
}

func TestBoundTextPreservesUTF8(t *testing.T) {
	t.Parallel()
	got := boundText("资料资料", 7)
	if got != "资料" || !utf8.ValidString(got) {
		t.Fatalf("bounded text=%q", got)
	}
}
