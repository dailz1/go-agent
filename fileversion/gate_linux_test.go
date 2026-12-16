//go:build linux

package fileversion

import "testing"

func TestGate_SharedReadersCoexistAndExclusiveIsBusy(t *testing.T) {
	a := createLockTestStore(t)
	b := openLockTestStore(t, a.root)
	func() {
		first, err := a.gateShared()
		requireOK(t, err)
		defer first()
		second, err := b.gateShared()
		requireOK(t, err)
		defer second()
		requireGateBusy(t, a)
	}()
	exclusive, err := a.gateExclusiveNB()
	requireOK(t, err)
	defer exclusive()
	release, err := b.gateShared()
	if release != nil {
		release()
	}
	requireError(t, err, ErrBusy)
}

func TestGate_DescriptorsAreIndependent(t *testing.T) {
	s := createLockTestStore(t)
	probe := openLockTestStore(t, s.root)
	func() {
		first, err := s.gateShared()
		requireOK(t, err)
		second, err := s.gateShared()
		if err != nil {
			first()
			t.Fatal(err)
		}
		defer second()
		first()
		requireGateBusy(t, probe)
	}()
	exclusive, err := probe.gateExclusiveNB()
	requireOK(t, err)
	exclusive()
}

func requireGateBusy(t *testing.T, s *Store) {
	t.Helper()
	release, err := s.gateExclusiveNB()
	if release != nil {
		release()
	}
	requireError(t, err, ErrBusy)
}
