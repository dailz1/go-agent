package manuscript

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Metadata is the supported draft frontmatter.
type Metadata struct {
	Title, Slug, Date string
	Tags              []string
}

// SectionSource holds one approved section's identity and current bytes.
type SectionSource struct {
	ID, Title string
	Markdown  []byte
}

type Candidate struct {
	Markdown []byte
	Cited    []Evidence
}

const references = "\n## 引用\n\n"

var retainedMarker = regexp.MustCompile(`^\[e:([a-z0-9][a-z0-9-]*)\]`)

// ValidateSection checks every active evidence marker against its whitelist.
func ValidateSection(id string, raw []byte, allowed []string) error {
	ids := make(map[string]bool, len(allowed))
	for _, key := range allowed {
		ids[key] = true
	}
	_, err := rewriteMarkers(id, string(raw), func(key string) (string, bool) { return "", ids[key] })
	return err
}

// Render assigns citation numbers across sections in reading order.
func Render(meta Metadata, sections []SectionSource, book *Book) (Candidate, error) {
	var out strings.Builder
	title, _ := json.Marshal(meta.Title)
	tags, err := json.Marshal(append([]string{}, meta.Tags...))
	if err != nil {
		return Candidate{}, err
	}
	fmt.Fprintf(&out, "---\ntitle: %s\nslug: %s\ndate: %s\ntags: %s\ndraft: true\n---\n",
		title, meta.Slug, meta.Date, tags)
	number := map[string]int{}
	cited := []Evidence{}
	for _, section := range sections {
		text, err := rewriteMarkers(section.ID, string(section.Markdown), func(id string) (string, bool) {
			if n, ok := number[id]; ok {
				return fmt.Sprintf("[%d]", n), true
			}
			ev, ok := book.Get(id)
			if !ok {
				return "", false
			}
			cited = append(cited, ev)
			number[id] = len(cited)
			return fmt.Sprintf("[%d]", len(cited)), true
		})
		if err != nil {
			return Candidate{}, err
		}
		fmt.Fprintf(&out, "\n## %s\n\n%s\n", section.Title, strings.TrimRight(text, "\r\n"))
	}
	out.WriteString(citationTable(cited))
	return Candidate{Markdown: []byte(out.String()), Cited: cited}, nil
}

func citationTable(cited []Evidence) string {
	if len(cited) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(references + "| 编号 | 来源 | 行段 | 采集时间 |\n| --- | --- | --- | --- |\n")
	cell := strings.NewReplacer(`\`, `\\`, "|", `\|`, "\r", " ", "\n", " ")
	for i, ev := range cited {
		fmt.Fprintf(&b, "| %d | %s | %s | %s |\n",
			i+1, cell.Replace(ev.Source), cell.Replace(ev.Locator), ev.CollectedAt.UTC().Format(time.RFC3339Nano))
	}
	return b.String()
}

func rewriteMarkers(section, text string, cite func(string) (string, bool)) (string, error) {
	var out strings.Builder
	start := 0
	err := prose(text, func(i int) (int, error) {
		if !strings.HasPrefix(text[i:], "[e:") {
			return 1, nil
		}
		match := retainedMarker.FindStringSubmatch(text[i:])
		if match == nil {
			return 0, markerError(section, text, i, "malformed evidence marker")
		}
		next := i + len(match[0])
		if next < len(text) && strings.ContainsRune("([:", rune(text[next])) &&
			!strings.HasPrefix(text[next:], "[e:") {
			return 0, markerError(section, text, i, "unsupported evidence marker suffix")
		}
		tag, ok := cite(match[1])
		if !ok {
			return 0, markerError(section, text, i, fmt.Sprintf("unknown or unapproved evidence %q", match[1]))
		}
		out.WriteString(text[start:i])
		out.WriteString(tag)
		start = next
		return len(match[0]), nil
	})
	if err != nil {
		return "", err
	}
	out.WriteString(text[start:])
	return out.String(), nil
}

func markerError(section, text string, at int, msg string) error {
	line := strings.Count(text[:at], "\n") + 1
	col := at - strings.LastIndexByte(text[:at], '\n')
	return fmt.Errorf("section %s line %d byte %d: %s", section, line, col, msg)
}

// prose skips literal code (arbitrary matching backtick runs, or fenced
// blocks) and escaped characters. Visit returns the number of bytes consumed.
func prose(text string, visit func(int) (int, error)) error {
	var fence byte
	var width int
	for i := 0; i < len(text); {
		if i == 0 || text[i-1] == '\n' {
			end := strings.IndexByte(text[i:], '\n')
			if end < 0 {
				end = len(text) - i
			}
			line := text[i : i+end]
			left := strings.TrimLeft(line, " ")
			if len(left) != 0 && len(line)-len(left) <= 3 && strings.ContainsRune("`~", rune(left[0])) {
				mark, n := left[0], runLength(left)
				switch {
				case fence != 0 && fence == mark && n >= width && strings.TrimSpace(left[n:]) == "":
					fence = 0
					i += end + 1
					continue
				case fence == 0 && n >= 3 && (mark != '`' || !strings.Contains(left[n:], "`")):
					fence, width = mark, n
				}
			}
			if fence != 0 {
				i += end + 1
				continue
			}
		}
		switch text[i] {
		case '\\':
			if i+1 < len(text) && text[i+1] != '\n' {
				i += 2
				continue
			}
		case '`':
			n := runLength(text[i:])
			i += n
			if end := closingTicks(text[i:], n); end >= 0 {
				i += end
			}
			continue
		}
		n, err := visit(i)
		if err != nil {
			return err
		}
		i += n
	}
	return nil
}

func runLength(text string) int {
	n := 1
	for n < len(text) && text[n] == text[0] {
		n++
	}
	return n
}

func closingTicks(text string, width int) int {
	for pos := 0; pos < len(text); {
		delta := strings.IndexByte(text[pos:], '`')
		if delta < 0 {
			return -1
		}
		pos += delta
		n := runLength(text[pos:])
		pos += n
		if n == width {
			return pos
		}
	}
	return -1
}
