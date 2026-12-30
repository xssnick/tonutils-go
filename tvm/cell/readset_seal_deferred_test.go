package cell

import "testing"

// Seal can end a recording window before a deferred Flush runs. The
// pending cells must be released immediately and must never be published.
func TestReadSetSealDiscardsDeferredRecording(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"small", 3},
		{"large", 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := BeginCell().EndCell()
			root := BeginCell().MustStoreRef(child).EndCell()
			rs := NewReadSet(root)
			var single, batch int
			rs.SetRecordCallback(func(*Cell) { single++ })
			rs.SetRecordManyCallback(func(cells []*Cell) { batch += len(cells) })
			traced := rs.Root()
			traced.MustBeginParse()
			if _, ok := rs.Prunable(child.HashKey()); !ok {
				t.Fatal("missing initial read frontier")
			}

			pending := make([]*Cell, tc.n)
			rs.BeginDeferredRecording()
			for i := range pending {
				pending[i] = BeginCell().MustStoreUInt(uint64(i), 8).EndCell()
				rs.RecordUnbilled(pending[i])
			}
			// Promote all but the last cell and repeat one billed read.
			rs.RecordMany(pending[:tc.n-1])
			rs.Record(pending[0])
			if rs.Size() != 1 || single != 1 || batch != tc.n-1 {
				t.Fatalf("before seal: size %d, single %d, batched %d", rs.Size(), single, batch)
			}

			rs.Seal()
			if rs.deferred.Load() != nil {
				t.Error("Seal retained the pending buffer")
			}
			rs.Seal()
			rs.FlushDeferredRecording()
			rs.FlushDeferredRecording()
			traced.MustBeginParse()
			rs.RecordMany(pending)
			rs.RecordUnbilled(child)
			if !rs.Sealed() || !rs.Inert() || rs.Source() != nil || rs.ChildTrace(0) != nil {
				t.Error("sealed recorder still has a source or propagates a trace")
			}
			if rs.Size() != 0 || len(rs.Cells()) != 0 || len(rs.Hashes()) != 0 {
				t.Error("late flush repopulated a sealed recorder")
			}
			for _, c := range append(pending, root, child) {
				if _, ok := rs.Contains(c.HashKey()); ok {
					t.Fatalf("sealed recorder still contains %x", c.HashKey())
				}
				if _, ok := rs.Prunable(c.HashKey()); ok {
					t.Fatalf("sealed recorder still knows %x", c.HashKey())
				}
			}
			if rs.referenced.table.Load() != nil {
				t.Error("Prunable reallocated the released frontier")
			}
			rs.BeginDeferredRecording()
			if rs.deferred.Load() != nil {
				t.Error("reopened a sealed recorder")
			}
			if single != 1 || batch != tc.n-1 {
				t.Fatalf("callbacks replayed after seal: single %d, batched %d", single, batch)
			}
		})
	}
}
