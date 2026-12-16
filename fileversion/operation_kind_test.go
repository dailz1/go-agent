package fileversion

import "testing"

// kindCase is one record kind of the catalog with the chain that reaches it.
type kindCase struct {
	// kind is the wire spelling of the record kind.
	kind string

	// op is the operation ID of the record.
	op string

	// build returns the ask and the result of the record.
	build func(t *testing.T, f *operationFixture) (RecordAsk, RecordOut)
}

// wrap turns a typed ask and a typed result into the interfaces of a record.
func wrap[A RecordAsk, O RecordOut](ask A, out O) (RecordAsk, RecordOut) { return ask, out }

// blobPtr returns the address of an object hash.
func blobPtr(hash string) *string { return &hash }

// TestEveryCatalogKindEncodesFoldsAndReopens appends every kind of the
// normalized catalog, folds the log and reopens the repository.
//
// A kind with a nullable field must not need the field: an absent field
// means an absent pin, never a crash. The cases that leave the paired image
// and the image of a boundary save out are the ones that guard this.
func TestEveryCatalogKindEncodesFoldsAndReopens(t *testing.T) {
	f := newNodeFixture(t)
	cases := append(append(append(captureKindCases(), switchKindCases()...), dirKindCases()...), programKindCases()...)
	for _, c := range cases {
		t.Run(c.kind, func(t *testing.T) {
			ask, out := c.build(t, f)
			appendRecord(t, f.store, c.op, ask, out)
		})
	}
	reopened := reopen(t, f)
	requireOK(t, reopened.withReadIndex(t.Context(), func(idx *index) error {
		for _, kind := range CatalogKinds() {
			if idx.ext.kinds[kind.Kind] == 0 {
				t.Errorf("the kind %q is not in the folded log", kind.Kind)
			}
		}
		return nil
	}))
}
