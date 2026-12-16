package host

// The tests of the model-facing query tools.
//
// The tests drive the tools of a real session: a real repository, a
// real registered copy and a real line of versions.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/dailz1/go-agent/fileversion"
	"github.com/dailz1/go-agent/tool"
)

// cursorOf reads the cursor a listing result carries.
var cursorOf = regexp.MustCompile(`next cursor "([^"]+)"`)

// queryToolOf returns the tool of the name.
func queryToolOf(t *testing.T, tools []tool.Tool, name string) tool.Tool {
	t.Helper()
	for _, handle := range tools {
		if handle.Info().Name == name {
			return handle
		}
	}
	t.Fatalf("the query tools hold no %q", name)
	return nil
}

// versionLines reads the versions a listing result carries.
func versionLines(result *tool.ToolResult) []string {
	var out []string
	for _, line := range strings.Split(result.Content, "\n") {
		if len(line) > 1 && line[0] == 'v' && line[1] >= '0' && line[1] <= '9' {
			out = append(out, line)
		}
	}
	return out
}

// commitQueryVersion commits one version on the line of the fixture.
func commitQueryVersion(t *testing.T, f *runFixture, op string, parent fileversion.NodeID,
	content string) fileversion.NodeResult {
	t.Helper()
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	return qaCommitNode(t, t.Context(), handle, op, fileversion.NodeRequest{
		Line:   f.line,
		Parent: parent,
		Changes: []fileversion.Change{{
			Path: "a.txt", Src: fileversion.Source{Data: []byte(content)},
		}},
	})
}

// TestQueryToolsBoundedAndPaginated checks that a listing of the tools
// holds one bounded page and that its pages cover the line once.
//
// A listing that returned more than the limit would fill the context of
// the model, and a listing whose pages repeated or skipped a version
// would leave the model with a wrong picture of the line.
func TestQueryToolsBoundedAndPaginated(t *testing.T) {
	f := newRunFixture(t)
	parent := f.node
	for i := range 3 {
		result := commitQueryVersion(t, f, fmt.Sprintf("tools:node:%d", i), parent, fmt.Sprintf("body %d", i))
		parent = result.ID
	}
	tools := NewQueryTools(f.session, DefaultQueryLimits())
	listing := queryToolOf(t, tools, queryListToolName)

	result, err := listing.Execute(t.Context(), json.RawMessage(`{"limit":1}`))
	if err != nil {
		t.Fatalf("the listing failed: %v", err)
	}
	if result.IsError() {
		t.Fatalf("the listing was refused: %s", result.Content)
	}
	versions := versionLines(result)
	if len(versions) != 1 {
		t.Fatalf("the listing holds %d versions, want 1", len(versions))
	}
	match := cursorOf.FindStringSubmatch(result.Content)
	if match == nil {
		t.Fatalf("the listing carries no cursor: %s", result.Content)
	}
	// The next page continues where the first one ended.
	next, err := listing.Execute(t.Context(), json.RawMessage(`{"limit":1,"cursor":`+strconv.Quote(match[1])+`}`))
	if err != nil {
		t.Fatalf("the second listing failed: %v", err)
	}
	if next.IsError() {
		t.Fatalf("the second listing was refused: %s", next.Content)
	}
	following := versionLines(next)
	if len(following) != 1 {
		t.Fatalf("the second page holds %d versions, want 1", len(following))
	}
	if following[0] == versions[0] {
		t.Fatalf("the version %q is on two pages", versions[0])
	}
	// A limit above the bound is a refusal the model reads.
	over, err := listing.Execute(t.Context(), json.RawMessage(`{"limit":100000}`))
	if err != nil {
		t.Fatalf("the listing above the bound failed: %v", err)
	}
	if !over.IsError() {
		t.Fatalf("the listing above the bound returned %q, want a refusal", over.Content)
	}
	// A cursor that names no page is a refusal the model reads.
	broken, err := listing.Execute(t.Context(), json.RawMessage(`{"cursor":"garbage"}`))
	if err != nil {
		t.Fatalf("the listing with a broken cursor failed: %v", err)
	}
	if !broken.IsError() {
		t.Fatalf("the listing with a broken cursor returned %q, want a refusal", broken.Content)
	}
}

// TestSoftVersusHardToolFailures checks the boundary of the failures of
// the tools.
//
// A request the model can correct is a soft result it reads, and a
// failure of the version layer is a hard error: a log that does not
// read is not a fact the model may work with.
func TestSoftVersusHardToolFailures(t *testing.T) {
	f := newRunFixture(t)
	tools := NewQueryTools(f.session, DefaultQueryLimits())
	reading := queryToolOf(t, tools, queryReadToolName)

	// A path no version carries is a soft result.
	missing, err := reading.Execute(t.Context(), json.RawMessage(`{"node":"v1","path":"missing.txt"}`))
	if err != nil {
		t.Fatalf("the read of a missing path failed: %v", err)
	}
	if !missing.IsError() {
		t.Fatalf("the read of a missing path returned %q, want a refusal", missing.Content)
	}
	// A version that is no number is a soft result.
	broken, err := reading.Execute(t.Context(), json.RawMessage(`{"node":"abc","path":"a.txt"}`))
	if err != nil {
		t.Fatalf("the read of a broken version failed: %v", err)
	}
	if !broken.IsError() {
		t.Fatalf("the read of a broken version returned %q, want a refusal", broken.Content)
	}
	// A failure of the version layer is a hard error: the object of the
	// version is gone, and a read that cannot find it is not a request
	// the model may correct.
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	manifest, err := handle.Manifest(t.Context(), f.node)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	var digest string
	for _, entry := range manifest {
		if entry.Path == "a.txt" {
			digest = entry.Hash.String()
		}
	}
	if digest == "" {
		t.Fatal("the version carries no a.txt")
	}
	object := filepath.Join(f.repo, "objects", digest[:2], digest[2:])
	if err := os.Remove(object); err != nil {
		t.Fatalf("remove the object: %v", err)
	}
	hard, err := reading.Execute(t.Context(), json.RawMessage(`{"node":"v1","path":"a.txt"}`))
	if err == nil {
		t.Fatalf("the read of a missing object returned %q, want a hard error", hard.Content)
	}
	if !errors.Is(err, fileversion.ErrObjectMissing) {
		t.Fatalf("the read of a missing object returned %v, want ErrObjectMissing", err)
	}
}

// TestQueryPathsEscaped checks that the untrusted text of a result is
// escaped.
//
// A description and a path of the project are the words of somebody
// else, and a line break in them would break the lines of the result.
func TestQueryPathsEscaped(t *testing.T) {
	f := newRunFixture(t)
	handle, err := fileversion.Open(t.Context(), f.repo)
	if err != nil {
		t.Fatalf("fileversion.Open: %v", err)
	}
	defer handle.Close()
	qaCommitNode(t, t.Context(), handle, "tools:node:origin", fileversion.NodeRequest{
		Line:   f.line,
		Parent: f.node,
		Origin: fileversion.Origin{From: f.node, Paths: []string{"dir/evil\nname.txt"}},
		Desc:   fileversion.Description{By: fileversion.ByUser, Text: "first\nsecond"},
		Changes: []fileversion.Change{{
			Path: "a.txt", Src: fileversion.Source{Data: []byte("one")},
		}},
	})
	tools := NewQueryTools(f.session, DefaultQueryLimits())
	listing := queryToolOf(t, tools, queryListToolName)
	result, err := listing.Execute(t.Context(), json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("the listing failed: %v", err)
	}
	if result.IsError() {
		t.Fatalf("the listing was refused: %s", result.Content)
	}
	if !strings.Contains(result.Content, `dir/evil\nname.txt`) {
		t.Fatalf("the listing does not escape the path: %s", result.Content)
	}
	if strings.Contains(result.Content, "dir/evil\nname.txt") {
		t.Fatalf("the listing holds an unescaped path: %s", result.Content)
	}
	if !strings.Contains(result.Content, `first\nsecond`) {
		t.Fatalf("the listing does not escape the description: %s", result.Content)
	}
}

// TestVersionOperationToolResolvesNoticeCode checks that the tool
// resolves the lookup code of a rendered notice.
//
// The notice of an operation carries its lookup code, and the model
// reads the code back to ask for the operation behind it.
func TestVersionOperationToolResolvesNoticeCode(t *testing.T) {
	f := newRunFixture(t)
	tools := NewQueryTools(f.session, DefaultQueryLimits())
	operation := queryToolOf(t, tools, queryOperationToolName)
	code := fileversion.NoticeCode("proj-1", fileversion.OperationID("run:copy"))
	result, err := operation.Execute(t.Context(), json.RawMessage(`{"operation":`+strconv.Quote(code)+`}`))
	if err != nil {
		t.Fatalf("the operation query failed: %v", err)
	}
	if result.IsError() {
		t.Fatalf("the operation query was refused: %s", result.Content)
	}
	if !strings.Contains(result.Content, "run:copy") {
		t.Fatalf("the operation query does not name the operation: %s", result.Content)
	}
	// The operation number itself names the same operation.
	direct, err := operation.Execute(t.Context(), json.RawMessage(`{"operation":"run:copy"}`))
	if err != nil {
		t.Fatalf("the operation query failed: %v", err)
	}
	if direct.IsError() {
		t.Fatalf("the operation query was refused: %s", direct.Content)
	}
	if !strings.Contains(direct.Content, "run:copy") {
		t.Fatalf("the operation query does not name the operation: %s", direct.Content)
	}
}
