package codemode

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dailz1/go-agent/tool"
)

func TestDiscoveryCatalogCountWidths(t *testing.T) {
	profile := NewGojaExecutor().Profile()
	docs := APIDocument{Instructions: gojaDiscoveryInstructions}
	catalog := make([]DiscoveryTool, 11)
	for i := range catalog {
		catalog[i] = DiscoveryTool{Name: fmt.Sprintf("t%02d", i), Declaration: "// 甲😀"}
	}
	for _, tc := range []struct {
		version   string
		n, listed int
	}{
		{"gen-9", 9, 1}, {"gen-9", 10, 1}, {"gen-10", 10, 1},
		{"gen-9", 11, 1}, {"gen-9", 11, 9}, {"gen-9", 11, 10},
	} {
		t.Run(fmt.Sprintf("%s/%d/%d", tc.version, tc.n, tc.listed), func(t *testing.T) {
			m := &CodeMode{}
			var head strings.Builder
			m.writeDescriptionPreamble(&head, profile)
			line := fmt.Sprintf("Catalog %s. Tools exposed: %d (%d listed, %d omitted). Use searchTools(query) or listTools() to find tools; use describeTool(name) for full declarations.\n",
				tc.version, tc.n, tc.listed, tc.n-tc.listed)
			units := strings.Repeat("// 甲😀\n", tc.listed)
			want := head.String() + line + docs.Instructions + "\n" + units
			m.cfg.descriptionBudget = utf8.RuneCountInString(want)
			got, decl, err := m.assembleDiscoveryDescription(tc.version, profile, docs, catalog[:tc.n])
			if err != nil || decl != units || got != want {
				t.Fatalf("count widths for %s/%d/%d: declarations=%q err=%v", tc.version, tc.n, tc.listed, decl, err)
			}
		})
	}
	_, _, err := verifyDiscoveryDescription("甲😀", "", 0, 3)
	var budget *descriptionBudgetError
	if err == nil || errors.As(err, &budget) || !strings.Contains(err.Error(), "description assembly counted 2 runes, expected 3") {
		t.Fatalf("assembly discrepancy = %v", err)
	}
}

func TestDiscoveryDeclarationNotes(t *testing.T) {
	src := tool.NewRegistry()
	for _, tc := range []struct {
		name       string
		note, diag bool
	}{{"diag", false, true}, {"mixed", true, true}, {"note", true, false}} {
		entry := diagnosticDiscoveryTool(tc.name, tc.diag)
		entry.info.Description = "Purpose"
		if tc.note {
			entry.info.Parameters.Properties["count"] = tool.Param("integer", "")
		}
		src.MustRegister(entry)
	}
	ref := discoveryFixture(t, src, Config{DescriptionBudget: 8000})
	gen := ref.owned.gen
	if len(gen.docs.Diagnostics) != 2 || !strings.Contains(gen.description, "2 schema constructs are degraded across exposed tools") {
		t.Fatal("notes incorrectly counted in diagnostics summary")
	}
	for i, entry := range gen.discovery {
		unit, err := NewGojaExecutor().RenderAPI(gen.tools[i : i+1])
		if err != nil {
			t.Fatal(err)
		}
		merged := append(append([]string(nil), unit.Notes...), unit.Diagnostics...)
		want := unit.Declarations + "Declaration notes: " + strings.Join(merged, "; ") + ".\n"
		if entry.Declaration != unit.Declarations || strings.Join(entry.Notes, "; ") != strings.Join(merged, "; ") ||
			!strings.Contains(gen.docs.Declarations, want) {
			t.Fatalf("%s: declarations or notes mismatch", entry.Name)
		}
	}
	head := utf8.RuneCountInString(gen.description) - utf8.RuneCountInString(gen.docs.Declarations)
	m := discoveryFixture(t, src, Config{DescriptionBudget: head})
	if !strings.Contains(m.ToolInfo().Description, "0 listed, 3 omitted") {
		t.Fatal("expected all declarations omitted")
	}
	for _, wrapper := range []*runCodeTool{ref.owned, m.owned} {
		for i, entry := range gen.discovery {
			assertDiscoveryDetail(t, wrapper, gen.tools[i], entry.Description)
		}
	}
	if got := discoveryDeclaration(DiscoveryTool{Declaration: "signature", Notes: []string{"A", "B"}}); got != "signature\nDeclaration notes: A; B.\n" {
		t.Fatalf("inline-only suffix: %q", got)
	}
}

func assertDiscoveryDetail(t *testing.T, wrapper *runCodeTool, desc ToolDescriptor, purpose string) {
	t.Helper()
	desc.Description = purpose
	unit, err := NewGojaExecutor().RenderAPI([]ToolDescriptor{desc})
	if err != nil {
		t.Fatal(err)
	}
	notes := append(slices.Clone(unit.Notes), unit.Diagnostics...)
	result := runScript(t, wrapper, `return describeTool(`+strconv.Quote(desc.Name)+`);`)
	var detail DiscoveryTool
	if result.IsError() || json.Unmarshal([]byte(result.Content), &detail) != nil ||
		detail.Name != desc.Name || detail.Description != purpose || detail.Declaration != unit.Declarations ||
		detail.Notes == nil || !slices.Equal(detail.Notes, notes) {
		t.Fatalf("%s: singleton detail differs from renderer or full purpose", desc.Name)
	}
}

func TestDiscoveryLongDeclarationDoesNotBlockShort(t *testing.T) {
	for _, order := range [][]string{{"alpha", "zeta"}, {"zeta", "alpha"}} {
		src := tool.NewRegistry()
		for _, name := range order {
			desc := "short purpose"
			if name == "alpha" {
				desc = strings.Repeat("长", 9000)
			}
			src.MustRegister(&refreshTestTool{name: name, description: desc})
		}
		m := discoveryFixture(t, src, Config{})
		if !strings.Contains(m.ToolInfo().Description, "1 listed, 1 omitted") ||
			!strings.Contains(m.owned.gen.docs.Declarations, `tools["zeta"]`) ||
			strings.Contains(m.owned.gen.docs.Declarations, `tools["alpha"]`) {
			t.Fatal("a long declaration blocked a later short declaration")
		}
	}
	src := tool.NewRegistry()
	src.MustRegister(&refreshTestTool{name: "middle", description: strings.Repeat("甲", 4500)})
	legacy := &discoveryStaticEmbed{Executor: NewGojaExecutor()}
	m := discoveryFixture(t, src, Config{}, WithExecutor(legacy))
	n := utf8.RuneCountInString(m.ToolInfo().Description)
	if n <= 4096 || n > DefaultDescriptionBudget {
		t.Fatalf("legacy test fixture length = %d", n)
	}
	_, err := Connect(t.Context(), src, tool.NewRegistry(), Config{DescriptionBudget: 4096}, WithExecutor(legacy))
	var budget *descriptionBudgetError
	if !errors.As(err, &budget) || budget.headOnly || budget.needed != int64(n) {
		t.Fatalf("legacy explicit budget should fail: %v", err)
	}
	if err := src.Replace(&refreshTestTool{name: "middle", description: strings.Repeat("甲", 9000)}); err != nil {
		t.Fatal(err)
	}
	_, err = Connect(t.Context(), src, tool.NewRegistry(), Config{}, WithExecutor(legacy))
	if !errors.As(err, &budget) || budget.headOnly || budget.limit != DefaultDescriptionBudget {
		t.Fatalf("legacy default overflow should fail: %v", err)
	}
}
