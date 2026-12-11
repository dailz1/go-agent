package fileversion

import (
	"fmt"
	"testing"
)

func BenchmarkCommitTree10k(b *testing.B) {
	files := make(map[string]Entry, 10_000)
	for i := range 10_000 {
		files[fmt.Sprintf("file-%05d", i)] = Entry{Size: uint64(i), Mode: 0644}
	}
	root, store := buildTestTree(b, files)
	read := treeReader(store.read)
	var objs treeObjects
	var err error
	for b.Loop() {
		_, objs, err = read.set(root, "file-05000", Entry{Size: 1, Mode: 0644})
		if err != nil {
			b.Fatal(err)
		}
	}
	bytes := 0
	for _, raw := range objs {
		bytes += len(raw)
	}
	b.ReportMetric(float64(len(objs)), "new-dir-objects/op")
	b.ReportMetric(float64(bytes), "new-dir-bytes/op")
}
