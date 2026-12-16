package fileversion

// The tests of the bounded queries of the versions.
//
// The tests read through the real workspace: a real repository, a real
// registered copy and a real line of versions.

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// TestListVersionsPagesTheLineOnce checks that the pages of a listing
// cover the line of versions exactly once.
//
// A page that repeated a version or skipped one would leave the model
// with a wrong picture of the line.
func TestListVersionsPagesTheLineOnce(t *testing.T) {
	f := newWorkspaceFixture(t)
	parent := f.node
	for i := range 3 {
		result := commitNode(t, f.store, fmt.Sprintf("op:query:%d", i), NodeRequest{
			Line: f.line, Parent: parent,
			Changes: []Change{blobChange("a.txt", fmt.Sprintf("body %d", i), 0o644)},
		})
		parent = result.ID
	}
	page, err := f.workspace.ListVersions(t.Context(), VersionQuery{Line: f.line, Limit: 2})
	requireOK(t, err)
	if len(page.Versions) != 2 {
		t.Fatalf("the page holds %d versions, want 2", len(page.Versions))
	}
	if !page.HasMore {
		t.Fatal("the page reports no further version, want more")
	}
	// A version committed after the first page does not move the pages
	// that follow it: the cursor names a position in the order of the
	// versions and not the moment the query ran.
	commitNode(t, f.store, "op:query:after", NodeRequest{
		Line: f.line, Parent: parent,
		Changes: []Change{blobChange("a.txt", "after", 0o644)},
	})
	seen := map[NodeID]bool{}
	for _, version := range page.Versions {
		seen[version.Node] = true
	}
	cursor := page.NextCursor
	for {
		next, err := f.workspace.ListVersions(t.Context(), VersionQuery{Line: f.line, Cursor: cursor, Limit: 2})
		requireOK(t, err)
		if len(next.Versions) > 2 {
			t.Fatalf("the page holds %d versions, want at most 2", len(next.Versions))
		}
		for _, version := range next.Versions {
			if seen[version.Node] {
				t.Fatalf("the version %v is on two pages", version.Node)
			}
			seen[version.Node] = true
		}
		if !next.HasMore {
			break
		}
		cursor = next.NextCursor
	}
	// The five versions of the line are on the pages, and the version
	// committed after the first page is not among them.
	if len(seen) != 5 {
		t.Fatalf("the pages hold %d versions, want 5", len(seen))
	}
}

// TestListVersionsRefusesTheLimitsAndTheCursors checks the refusals of
// a listing.
func TestListVersionsRefusesTheLimitsAndTheCursors(t *testing.T) {
	f := newWorkspaceFixture(t)
	if _, err := f.workspace.ListVersions(t.Context(),
		VersionQuery{Line: f.line, Limit: MaxQueryVersions + 1}); !errors.Is(err, ErrQueryLimit) {
		t.Fatalf("a limit above the bound returned %v, want ErrQueryLimit", err)
	}
	if _, err := f.workspace.ListVersions(t.Context(),
		VersionQuery{Line: f.line, Limit: -1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a negative limit returned %v, want ErrInvalid", err)
	}
	if _, err := f.workspace.ListVersions(t.Context(),
		VersionQuery{Line: f.line, Cursor: "garbage"}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("a cursor that names no page returned %v, want ErrInvalidCursor", err)
	}
	other := fmt.Sprintf("fv1:%d:1", f.line+100)
	if _, err := f.workspace.ListVersions(t.Context(),
		VersionQuery{Line: f.line, Cursor: other}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("a cursor of another line returned %v, want ErrInvalidCursor", err)
	}
	if _, err := f.workspace.ListVersions(t.Context(),
		VersionQuery{Line: f.line + 100}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a line that does not exist returned %v, want ErrNotFound", err)
	}
}

// TestReadVersionUsesDecodeLimit checks that an old version stays
// readable after the admission limit fell.
//
// The admission limit bounds what a commit may admit. It does not bound
// what a read may return: an object that was admitted under a higher
// limit is read with the absolute decode cap of the storage core, so a
// version committed before the limit fell stays readable.
func TestReadVersionUsesDecodeLimit(t *testing.T) {
	f := newWorkspaceFixture(t)
	body := bytes.Repeat([]byte("0123456789abcdef"), 4096)
	result := commitNode(t, f.store, "op:query:big", NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []Change{{
			Path: "big.txt", Src: Source{Data: body}, Hash: contentHash(body), Mode: 0o644,
		}},
	})
	requireOK(t, f.store.SetLimits(t.Context(), Limits{Quota: -1, MaxBlob: 1024}))
	// The handle that reads the old version is opened after the limit
	// fell, so it holds the lower limit itself.
	workspace, err := OpenWorkspace(t.Context(), WorkspaceConfig{
		RepositoryPath:   f.repo,
		RootRegistryPath: f.registryPath,
		WorkspacePath:    f.root,
		Project:          operationProject,
		StoreNamespace:   "ns",
		ThreadID:         "th-1",
	})
	requireOK(t, err)
	t.Cleanup(func() { _ = workspace.Close() })
	content, err := workspace.ReadVersion(t.Context(), VersionRead{Node: result.ID, Path: "big.txt"})
	requireOK(t, err)
	if !bytes.Equal(content.Data, body) {
		t.Fatalf("the read returned %d bytes, want the %d bytes of the version",
			len(content.Data), len(body))
	}
	if content.Truncated {
		t.Fatal("the read reports a truncated content, want the whole content")
	}
}

// TestReadVersionWindowsTheContentAndHoldsTheBinaryApart checks the
// window of a read and the binary files.
func TestReadVersionWindowsTheContentAndHoldsTheBinaryApart(t *testing.T) {
	f := newWorkspaceFixture(t)
	body := []byte("0123456789")
	binary := []byte{0x00, 0x01, 0x02, 0x00}
	result := commitNode(t, f.store, "op:query:window", NodeRequest{
		Line: f.line, Parent: f.node,
		Changes: []Change{
			{Path: "text.txt", Src: Source{Data: body}, Hash: contentHash(body), Mode: 0o644},
			{Path: "binary.bin", Src: Source{Data: binary}, Hash: contentHash(binary), Mode: 0o644},
		},
	})
	content, err := f.workspace.ReadVersion(t.Context(), VersionRead{
		Node: result.ID, Path: "text.txt", Offset: 2, Limit: 4,
	})
	requireOK(t, err)
	if string(content.Data) != "2345" {
		t.Fatalf("the window holds %q, want %q", content.Data, "2345")
	}
	if !content.Truncated {
		t.Fatal("the window reports no truncation, want a truncated content")
	}
	if content.NextOffset != 6 {
		t.Fatalf("the resume position is %d, want 6", content.NextOffset)
	}
	if content.Size != uint64(len(body)) {
		t.Fatalf("the size is %d, want %d", content.Size, len(body))
	}
	// A binary file never enters the model context.
	raw, err := f.workspace.ReadVersion(t.Context(), VersionRead{Node: result.ID, Path: "binary.bin"})
	requireOK(t, err)
	if !raw.Binary {
		t.Fatal("the binary file is not reported as binary")
	}
	if len(raw.Data) != 0 {
		t.Fatalf("the binary file returned %d bytes, want none", len(raw.Data))
	}
	if _, err := f.workspace.ReadVersion(t.Context(),
		VersionRead{Node: result.ID, Path: "missing.txt"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a path the version does not carry returned %v, want ErrNotFound", err)
	}
	if _, err := f.workspace.ReadVersion(t.Context(),
		VersionRead{Node: result.ID, Path: "text.txt", Limit: MaxQueryReadBytes + 1}); !errors.Is(err, ErrQueryLimit) {
		t.Fatalf("a byte limit above the bound returned %v, want ErrQueryLimit", err)
	}
}

// TestShortIDRoundTrip checks that a short status resolves into the
// identity it names.
//
// The line is built from the identity, and the resolution of the line
// names the same identity again: the codes are checked, so a line that
// does not check names nothing.
func TestShortIDRoundTrip(t *testing.T) {
	f := newWorkspaceFixture(t)
	identity := ShortIdentity{Copy: 1, Generation: 1, Line: f.line, Node: f.node}
	code, err := EncodeShortEnvironment(identity)
	requireOK(t, err)
	resolved, err := f.workspace.ResolveIDs(t.Context(), code)
	requireOK(t, err)
	if resolved.Copy != "copy-1" {
		t.Fatalf("the code names the copy %q, want copy-1", resolved.Copy)
	}
	if resolved.Generation != identity.Generation || resolved.Line != identity.Line ||
		resolved.Node != identity.Node {
		t.Fatalf("the code names %+v, want %+v", resolved, identity)
	}
	if resolved.Status != code {
		t.Fatalf("the canonical status is %q, want %q", resolved.Status, code)
	}
	if resolved.LineName == "" {
		t.Fatal("the resolution carries no name of the line")
	}
	// A line that does not check names nothing.
	if _, err := f.workspace.ResolveIDs(t.Context(), "000000/000000/000000/000000"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a line that does not check returned %v, want ErrInvalid", err)
	}
	if _, err := f.workspace.ResolveIDs(t.Context(), "short"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a line that names no segments returned %v, want ErrInvalid", err)
	}
}

// TestVersionOperationResolvesNoticeCode checks that a notice code
// names the operation it was rendered for.
//
// The notice of an operation carries its lookup code, and the lookup
// code resolves back into the operation: the model reads the code and
// asks for the operation behind it.
func TestVersionOperationResolvesNoticeCode(t *testing.T) {
	f := newWorkspaceFixture(t)
	code := NoticeCode(operationProject, OperationID("op:copy"))
	operation, err := f.workspace.OperationByNotice(t.Context(), code)
	requireOK(t, err)
	if operation != "op:copy" {
		t.Fatalf("the code names the operation %q, want op:copy", operation)
	}
	status, err := f.workspace.Operation(t.Context(), operation)
	requireOK(t, err)
	if len(status.Kinds) == 0 {
		t.Fatal("the operation carries no kind")
	}
	if status.Seq == 0 {
		t.Fatal("the operation carries no sequence number")
	}
	// A code of another project names no operation of this one.
	other := NoticeCode("another-project", OperationID("op:copy"))
	if _, err := f.workspace.OperationByNotice(t.Context(), other); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the code of another project returned %v, want ErrNotFound", err)
	}
	// A text that is no lookup code names nothing.
	if _, err := f.workspace.OperationByNotice(t.Context(), "not-a-code"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a text that is no code returned %v, want ErrInvalid", err)
	}
	if _, err := f.workspace.Operation(t.Context(), "op:nothing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an operation the log does not hold returned %v, want ErrNotFound", err)
	}
}
