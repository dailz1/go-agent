//go:build linux

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/writer/internal/manuscript"
)

func testAutoDelivery(t *testing.T, binary string) {
	source := t.TempDir()
	deliver := t.TempDir()
	ignoredSource := filepath.Join(t.TempDir(), "missing-default")
	ignoredOut := filepath.Join(t.TempDir(), "unused-default")
	const aFile, bFile = "alpha.txt", "beta.txt"
	const aText, bText = "Alpha source\n", "Beta source\n"
	writeFixture(t, filepath.Join(source, aFile), aText)
	writeFixture(t, filepath.Join(source, bFile), bText)
	a := manuscript.EvidenceID(aFile, "1", strings.TrimSpace(aText))
	b := manuscript.EvidenceID(bFile, "1", strings.TrimSpace(bText))
	outline := fmt.Sprintf(
		"## questions\n- Why?\n\n## first First\n论点: Explain\n承接: Open\n证据: %s, %s\n\n"+
			"## second Second\n论点: Compare\n承接: Extend\n证据: %s\n\n## glossary\n",
		a,
		b,
		a,
	)
	marker := func(id string) string { return "[e:" + id + "]" }
	readStep := func(file string) wireStep {
		return toolStep(fastModel, "read_excerpt", map[string]any{"path": file, "start": 1, "end": 1}, nil)
	}
	addStep := func(file, text string) wireStep {
		hash := sha256.Sum256([]byte(file + "\x00" + text))
		doc := fmt.Sprintf("doc-%x", hash[:16])
		return toolStep(fastModel, "evidence_add", map[string]any{"doc_id": doc, "start": 1, "end": 1},
			func(req wireRequest) error {
				if !strings.Contains(req.content("tool"), doc) {
					return fmt.Errorf("local excerpt did not produce document %s", doc)
				}
				return nil
			})
	}
	const codeExample = "`[e:literal-example]`"
	first := "Beta " + marker(b) + " then Alpha " + marker(a) + ". " + codeExample
	second := "Alpha again " + marker(a) + "."
	endpoint := wireServer(t,
		readStep(aFile), addStep(aFile, aText), readStep(bFile), addStep(bFile, bText),
		outlineStep(outline, nil),
		sectionStep("first", first, nil),
		sectionStep("second", second, nil),
		reviewStep("Beta [1] then Alpha [2]."),
		reviewStep("Manual Alpha [1] then Beta [2]."),
	)
	f := fixtureCLI(t, binary, fileConfig{Providers: modelConfig(endpoint), Source: ignoredSource, Out: ignoredOut})
	slug := f.newArticle("交付试验", "--source", source, "--out", deliver)
	result, diag := f.run(1, "run", slug, "--auto")
	if result != "" {
		t.Fatalf("missing audience output: %q", result)
	}
	requireContains(t, diag, "--audience")
	result, diag = f.run(0, "run", slug, "--auto", "--audience", "New engineers")
	requireContains(t, result, "\tdone")
	requireContains(t, diag, "approved", "section committed: first", "section committed: second", "review 1: pass=true")
	article := filepath.Join(deliver, slug, "article.md")
	private := manuscript.ArticleDir(f.root, slug)
	f.requireFile(manuscript.EvidencePath(f.root, slug))
	f.requireFile(filepath.Join(private, "review.json"))
	entries, err := os.ReadDir(filepath.Dir(article))
	if err != nil || len(entries) != 1 {
		t.Fatalf("delivery tree = %v, %v; want only article.md", entries, err)
	}
	raw := f.requireFile(article)
	requireContains(t, raw, "title: \"交付试验\"", "draft: true", "Beta [1] then Alpha [2].",
		"Alpha again [2].", codeExample, "| 1 | beta.txt |", "| 2 | alpha.txt |")
	writeFixture(t, manuscript.SectionPath(f.root, slug, "first"),
		"Manual Alpha "+marker(a)+" then Beta "+marker(b)+". "+codeExample)
	status, _ := f.run(0, "status", slug)
	requireContains(t, status, "stage: needs_review", "files_changed", "review: 1/3 last_pass=true")
	if got := f.requireFile(article); got != raw {
		t.Fatal("status overwrote the prior deliverable")
	}
	result, diag = f.run(0, "run", slug)
	requireContains(t, result, "\tdone")
	requireContains(t, diag, "review 2: pass=true")
	requireContains(t, f.requireFile(article), "Manual Alpha [1] then Beta [2].", "Alpha again [1].",
		"| 1 | alpha.txt |", "| 2 | beta.txt |", codeExample)
}
