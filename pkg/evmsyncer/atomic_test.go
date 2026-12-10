package evmsyncer

import "testing"

func TestAtomicRepairCommand(t *testing.T) {
	if got := AtomicRepairCommand(42, false); got != "./icicle atomic-backfill --from 42 --to 43" {
		t.Errorf("decode: %q", got)
	}
	if got := AtomicRepairCommand(42, true); got != "./icicle atomic-backfill --from 42 --to 43 --apply" {
		t.Errorf("apply: %q", got)
	}
}
