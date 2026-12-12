package fileversion

import "testing"

// The dispatch table of the fold must hold one planner for every kind of the
// normalized catalog, and no other kind.
func TestOperationDispatchCoversCatalog(t *testing.T) {
	catalog := CatalogKinds()
	if len(operationRecordPlanners) != len(catalog) {
		t.Fatalf("the dispatch table holds %d kinds, the catalog holds %d",
			len(operationRecordPlanners), len(catalog))
	}
	claimed := make(map[string]string)
	families := map[string]map[string]operationPlanner{
		"binding":  bindingRecordPlanners,
		"reserve":  reserveRecordPlanners,
		"capture":  captureRecordPlanners,
		"write":    captureWriteRecordPlanners,
		"run":      runRecordPlanners,
		"switch":   switchRecordPlanners,
		"relocate": switchRelocateRecordPlanners,
		"branch":   branchRecordPlanners,
		"outbox":   outboxRecordPlanners,
		"redirect": redirectRecordPlanners,
		"program":  programRecordPlanners,
		"load":     programLoadRecordPlanners,
	}
	for name, table := range families {
		for kind := range table {
			if other, exists := claimed[kind]; exists {
				t.Fatalf("the kind %q is claimed by the family %q and the family %q", kind, other, name)
			}
			claimed[kind] = name
		}
	}
	for _, kind := range catalog {
		planner, ok := operationRecordPlanners[kind.Kind]
		if !ok {
			t.Fatalf("the kind %q has no planner", kind.Kind)
		}
		if planner == nil {
			t.Fatalf("the kind %q has an empty planner", kind.Kind)
		}
		if kind.Ask.AskKind() != kind.Kind || kind.Out.OutKind() != kind.Kind {
			t.Fatalf("the kind %q names the ask %q and the result %q",
				kind.Kind, kind.Ask.AskKind(), kind.Out.OutKind())
		}
	}
}
