package manuscript

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	numberedCitation = regexp.MustCompile(`^\[([0-9]+)\]`)
	inlineLink       = regexp.MustCompile(`^\[[^\]\n]*\]\(([^()\s]+)\)`)
	referenceLink    = regexp.MustCompile(`^\[[^\]\n]+\](?:\[|:|\()`)
	heading          = regexp.MustCompile(`^#{1,6}[ \t]+(.+)$`)
)

// Preflight validates the exact delivery bytes and their approved citation map.
// For a human edit, a matching prefix of prior citations is allowed; a
// surviving citation must keep its original number and exact reference row.
func Preflight(raw []byte, slug, deliveryDir string, prior []Evidence) ([]Evidence, error) {
	body, err := frontmatter(string(raw), slug)
	if err != nil {
		return nil, err
	}
	tableAt := -1
	if err := prose(body, func(i int) (int, error) {
		if strings.HasPrefix(body[i:], references) {
			if tableAt >= 0 {
				return 0, errors.New("article has more than one citation table")
			}
			tableAt = i
		}
		return 1, nil
	}); err != nil {
		return nil, err
	}
	text, table := body, ""
	if tableAt >= 0 {
		text, table = body[:tableAt], body[tableAt:]
	}
	p := deliveryCheck{
		text: text, dir: deliveryDir, anchors: map[string]bool{}, seen: map[int]bool{},
	}
	if err := prose(text, p.visit); err != nil {
		return nil, err
	}
	for _, fragment := range p.fragments {
		if !p.anchors[fragment] {
			return nil, fmt.Errorf("article link target #%s is missing", fragment)
		}
	}
	if len(p.seen) > len(prior) {
		return nil, errors.New("article cites a number outside the approved citation map")
	}
	used := append([]Evidence{}, prior[:len(p.seen)]...)
	if table != citationTable(used) {
		return nil, errors.New("article citation table does not match the numbered evidence in its body")
	}
	return used, nil
}

func frontmatter(text, slug string) (string, error) {
	const fence = "---\n"
	if !strings.HasPrefix(text, fence) {
		return "", errors.New("article is missing draft frontmatter")
	}
	head, body, ok := strings.Cut(text[len(fence):], "\n"+fence)
	if !ok {
		return "", errors.New("article frontmatter is not closed")
	}
	fields := map[string]string{}
	for _, line := range strings.Split(head, "\n") {
		key, value, found := strings.Cut(line, ": ")
		if _, duplicate := fields[key]; !found || duplicate {
			return "", fmt.Errorf("invalid or duplicate article frontmatter field %q", key)
		}
		fields[key] = value
	}
	if len(fields) != 5 || fields["slug"] != slug || ValidSlug(slug) != nil || fields["draft"] != "true" {
		return "", errors.New("article frontmatter must contain title, slug, date, tags and draft: true")
	}
	title := fields["title"]
	if strings.HasPrefix(title, `"`) {
		if err := json.Unmarshal([]byte(title), &title); err != nil {
			return "", fmt.Errorf("parse article title: %w", err)
		}
	}
	if strings.TrimSpace(title) == "" {
		return "", errors.New("article title is empty")
	}
	if _, err := time.Parse(time.DateOnly, fields["date"]); err != nil {
		return "", fmt.Errorf("invalid article date: %w", err)
	}
	tags := []string{}
	if err := json.Unmarshal([]byte(fields["tags"]), &tags); err != nil || tags == nil {
		return "", errors.New("article tags must be an array of strings")
	}
	for _, tag := range tags {
		if strings.TrimSpace(tag) == "" {
			return "", errors.New("article contains an empty tag")
		}
	}
	return body, nil
}

type deliveryCheck struct {
	text, dir string
	anchors   map[string]bool
	fragments []string
	seen      map[int]bool
}

func (p *deliveryCheck) visit(i int) (int, error) {
	text := p.text[i:]
	if i == 0 || p.text[i-1] == '\n' {
		line, _, _ := strings.Cut(text, "\n")
		if match := heading.FindStringSubmatch(strings.TrimSpace(line)); match != nil {
			base := headingAnchor(match[1])
			key := base
			for suffix := 1; p.anchors[key]; suffix++ {
				key = fmt.Sprintf("%s-%d", base, suffix)
			}
			p.anchors[key] = true
		}
	}
	switch {
	case strings.HasPrefix(text, "[e:"):
		return 0, markerError("article", p.text, i, "unresolved evidence marker")
	case strings.HasPrefix(text, "[^"), strings.HasPrefix(text, "[@"):
		return 0, markerError("article", p.text, i, "unsupported citation syntax")
	case strings.HasPrefix(text, "<"):
		switch lower := strings.ToLower(text); {
		case strings.HasPrefix(lower, "<a "), strings.HasPrefix(lower, "<img "), strings.HasPrefix(lower, "<http"):
			return 0, markerError("article", p.text, i, "unsupported link syntax")
		}
	case strings.HasPrefix(text, "["):
		if match := inlineLink.FindStringSubmatch(text); match != nil {
			return len(match[0]), p.link(match[1])
		}
		if match := numberedCitation.FindStringSubmatch(text); match != nil {
			rest := text[len(match[0]):]
			if strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, ":") ||
				strings.HasPrefix(rest, "[") && !numberedCitation.MatchString(rest) {
				return 0, markerError("article", p.text, i, "unsupported citation suffix")
			}
			n, err := strconv.Atoi(match[1])
			if err != nil || n < 1 || strconv.Itoa(n) != match[1] || !p.seen[n] && n != len(p.seen)+1 {
				return 0, markerError("article", p.text, i, "citation numbering must follow first appearance")
			}
			p.seen[n] = true
			return len(match[0]), nil
		}
		if referenceLink.MatchString(text) {
			return 0, markerError("article", p.text, i, "unsupported link syntax")
		}
	}
	return 1, nil
}

func headingAnchor(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(strings.TrimRight(title, "#"))) {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	return b.String()
}

func (p *deliveryCheck) link(target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("invalid article link %q: %w", target, err)
	}
	if u.Scheme == "https" || u.Scheme == "http" {
		if u.Host != "" {
			return nil
		}
		return fmt.Errorf("invalid external article link %q", target)
	}
	if strings.HasPrefix(target, "#") && u.Fragment != "" {
		p.fragments = append(p.fragments, u.Fragment)
		return nil
	}
	local := filepath.IsLocal(u.Path) && u.Path != "." && !strings.Contains(u.Path, `\`)
	if !local || u.Scheme != "" || u.Host != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("unsupported or out-of-delivery article link %q", target)
	}
	root, err := os.OpenRoot(p.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Stat(u.Path)
	if err != nil {
		return fmt.Errorf("article link %q must identify a file inside delivery: %w", target, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("article link %q is not a regular file", target)
	}
	return nil
}
