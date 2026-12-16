package fileversion

import (
	"testing"
)

func TestCommitNode_InvalidUTF8PathIsErrInvalid(t *testing.T) {
	s := logRepo(t, osFS{})
	_, err := s.CommitNode(t.Context(), "op:utf8", NodeRequest{
		NewLine: "main",
		Changes: []Change{{Path: "bad\xffname.txt", Delete: true}},
	})
	requireError(t, err, ErrInvalid)
	if publishedObjects(t, s) != 0 {
		t.Fatal("the rejected request published an object")
	}
	if len(logBytes(t, s)) != 0 {
		t.Fatal("the rejected request appended a record")
	}
}

func TestCommitNode_DirectoryDeleteRejected(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("dir/note.txt", "hello", 0o644)},
	})
	published := publishedObjects(t, s)
	_, err := s.CommitNode(t.Context(), "op:dir", NodeRequest{
		Line:    first.Line,
		Parent:  first.ID,
		Changes: []Change{{Path: "dir", Delete: true}},
	})
	requireError(t, err, ErrInvalid)
	if publishedObjects(t, s) != published {
		t.Fatal("the rejected deletion published an object")
	}
	manifest, err := s.Manifest(t.Context(), first.ID)
	requireOK(t, err)
	if len(manifest) != 1 || manifest[0].Path != "dir/note.txt" {
		t.Fatalf("manifest = %+v, want the directory and its file", manifest)
	}
}

func TestCommitNode_RejectsInvalidRequest(t *testing.T) {
	s := logRepo(t, osFS{})
	first := commitNode(t, s, "op:1", NodeRequest{
		NewLine: "main",
		Changes: []Change{blobChange("a.txt", "one", 0o644)},
	})
	other := contentHash([]byte("other"))
	long := make([]rune, 300)
	for i := range long {
		long[i] = 'x'
	}
	cases := []struct {
		name    string
		request NodeRequest
		want    error
	}{
		{"both line selectors", NodeRequest{Line: first.Line, NewLine: "other", Parent: first.ID}, ErrInvalid},
		{"no line selector", NodeRequest{Parent: first.ID}, ErrInvalid},
		{"control character in name", NodeRequest{NewLine: "bad\nname", Parent: first.ID}, ErrInvalid},
		{"taken line name", NodeRequest{NewLine: "main", Parent: first.ID}, ErrLineNameTaken},
		{"parent zero with nodes", NodeRequest{NewLine: "other"}, ErrInvalid},
		{"unknown line", NodeRequest{Line: 99, Parent: first.ID}, ErrNotFound},
		{"parent is not the head", NodeRequest{Line: first.Line, Parent: 99}, ErrLineAdvanced},
		{"unknown parent on a new line", NodeRequest{NewLine: "other", Parent: 99}, ErrNotFound},
		{"empty path", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "", Delete: true}}}, ErrInvalid},
		{"empty segment", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "a//b", Delete: true}}}, ErrInvalid},
		{"dot segment", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "a/./b", Delete: true}}}, ErrInvalid},
		{"double dot segment", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "a/../b", Delete: true}}}, ErrInvalid},
		{"trailing slash", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "a/", Delete: true}}}, ErrInvalid},
		{"NUL in path", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{{Path: "a\x00b", Delete: true}}}, ErrInvalid},
		{"duplicate path", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{
			blobChange("a.txt", "one", 0o644), blobChange("a.txt", "two", 0o644),
		}}, ErrInvalid},
		{"deletion with source", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{
			{Path: "a.txt", Delete: true, Src: Source{Data: []byte("x")}},
		}}, ErrInvalid},
		{"change without source", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{
			{Path: "a.txt", Hash: other},
		}}, ErrInvalid},
		{"content hash mismatch", NodeRequest{Line: first.Line, Parent: first.ID, Changes: []Change{
			{Path: "a.txt", Src: Source{Data: []byte("payload")}, Hash: other},
		}}, ErrInvalid},
		{"description too long", NodeRequest{Line: first.Line, Parent: first.ID, Desc: Description{By: ByUser, Text: string(long)}}, ErrDescriptionTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := publishedObjects(t, s)
			_, err := s.CommitNode(t.Context(), "op:invalid", tc.request)
			requireError(t, err, tc.want)
			if publishedObjects(t, s) != before {
				t.Fatal("rejected request published an object")
			}
		})
	}
}
