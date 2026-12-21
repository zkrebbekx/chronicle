package chronicle

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// MemStore is an in-memory [Store], and the reference implementation of the
// storage contract. It is the store to test against and a reasonable choice
// for callers who want bitemporal semantics without a database, but it holds
// the entire log in memory and never evicts, so it is not a durability story.
//
// It is safe for concurrent use, and writes are indivisible: a reader either
// sees the whole of a write — every supersession and every insertion — or none
// of it.
//
// Records are deep-copied on the way in and on the way out. A caller cannot
// reach into the log by holding on to the Data slice or Meta map it passed to
// [Log.Put], and cannot corrupt it by mutating a record it read back.
type MemStore struct {
	mu      sync.RWMutex
	recs    []Record
	byID    map[RecordID]int
	byEntry map[entityKey][]int
	tombs   map[entityKey][]Tombstone
	holds   []Hold
	holdIdx map[string]int
	closed  bool
}

type entityKey struct {
	kind, entityID string
}

// NewMemStore returns an empty in-memory store.
func NewMemStore() *MemStore {
	return &MemStore{
		byID:    make(map[RecordID]int),
		byEntry: make(map[entityKey][]int),
		tombs:   make(map[entityKey][]Tombstone),
		holdIdx: make(map[string]int),
	}
}

// Len returns the number of records held, including superseded ones. Intended
// for tests and diagnostics.
func (s *MemStore) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.recs)
}

// Close releases the store's contents. Subsequent operations report
// [ErrClosed]. Closing twice is not an error.
func (s *MemStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.recs = nil
	s.byID = nil
	s.byEntry = nil
	s.tombs = nil
	s.holds = nil
	s.holdIdx = nil
	return nil
}

// Apply implements [Store]. Reading the current records, planning against
// them, and applying the plan all happen under one lock, so no reader can
// observe the moment between closing the old records and inserting the new
// ones — which is the moment at which an entity's valid-time coverage would
// appear to have a hole in it — and no second writer can plan against a
// pre-state this write is in the middle of replacing.
//
// MemStore accepts the log's proposed transaction instant and returns it
// unchanged. It can: a MemStore has exactly one [Log] writing to it, so that
// log's ratchet is authoritative. A store shared between processes must assign
// transaction time itself.
//
// Because the proposal is adopted verbatim, a zero one is refused with
// [ErrZeroTxTime] rather than stamped: a zero TxFrom would read as "always
// believed" and a zero TxTo as "still current", either of which corrupts the
// transaction axis silently.
func (s *MemStore) Apply(ctx context.Context, req ApplyRequest) (time.Time, error) {
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}
	if req.Plan == nil {
		return time.Time{}, errNoPlan
	}
	txAt := req.TxAt.UTC()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return time.Time{}, ErrClosed
	}
	if txAt.IsZero() {
		return time.Time{}, fmt.Errorf("chronicle: MemStore adopts the proposed transaction instant and so cannot accept a zero one: %w", ErrZeroTxTime)
	}

	w, err := req.Plan(s.currentLocked(req.Entity, req.Valid), txAt)
	if err != nil {
		return time.Time{}, err
	}
	supersede := s.supersedeLocked
	if len(w.Insert) > 0 {
		supersede = s.supersedeSplitLocked
	}
	if err := supersede(w.Supersede, txAt); err != nil {
		return time.Time{}, err
	}
	if err := s.insertLocked(w.Insert, txAt); err != nil {
		return time.Time{}, err
	}
	return txAt, nil
}

// errNoPlan is returned by [MemStore.Apply] for a request without a Plan.
var errNoPlan = errors.New("chronicle: ApplyRequest needs a Plan")

// Get implements [Store]. Where the log's non-overlap invariant holds at most
// one record can match; if several somehow do, the earliest in chronicle's
// total order is returned, so the result is deterministic either way.
func (s *MemStore) Get(ctx context.Context, q GetQuery) (*Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, ErrClosed
	}

	var best *Record
	for _, idx := range s.byEntry[entityKey{kind: q.Kind, entityID: q.EntityID}] {
		r := s.recs[idx]
		if !r.Valid().Contains(q.ValidAt) || !r.Tx().Contains(q.TxAt) {
			continue
		}
		if best == nil || CompareRecords(r, *best) < 0 {
			clone := r.Clone()
			best = &clone
		}
	}
	if best == nil {
		return nil, &NotFoundError{Kind: q.Kind, EntityID: q.EntityID, As: As{ValidAt: q.ValidAt, TxAt: q.TxAt}}
	}
	return best, nil
}

// Query implements [Store].
//
// The scan is linear over the candidate set, narrowed by the entity index when
// the query names one. That is the right shape for a reference implementation
// and the wrong shape for a large log; a SQL store pushes the same predicates,
// the same ordering and the same keyset resumption into the database.
func (s *MemStore) Query(ctx context.Context, q Query) ([]Record, Cursor, error) {
	if err := ctx.Err(); err != nil {
		return nil, NoCursor, err
	}
	if err := q.Validate(); err != nil {
		return nil, NoCursor, err
	}

	var key CursorKey
	haveCursor := !q.After.IsZero()
	if haveCursor {
		k, err := DecodeCursor(q.After)
		if err != nil {
			return nil, NoCursor, err
		}
		key = k
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, NoCursor, ErrClosed
	}

	// Matching and sorting work on shallow copies, which share Data and Meta
	// with the stored records and so cost nothing to carry around. Only the
	// records that survive the limit are deep-copied, so paging a large log
	// at a small page size does not clone the whole result set per page.
	var matched []Record
	candidates := s.candidatesLocked(q)
	for i := range candidates {
		r := &candidates[i]
		if !q.Matches(*r) {
			continue
		}
		if haveCursor && !key.After(*r, q.Descending) {
			continue
		}
		matched = append(matched, *r)
	}

	slices.SortFunc(matched, func(a, b Record) int {
		if q.Descending {
			return CompareRecords(b, a)
		}
		return CompareRecords(a, b)
	})

	// A cursor is returned only when records were actually withheld. Callers
	// therefore terminate on an empty cursor without needing a trailing empty
	// page.
	truncated := q.Limit > 0 && len(matched) > q.Limit
	if truncated {
		matched = matched[:q.Limit]
	}

	out := cloneRecords(matched)
	if truncated {
		return out, EncodeCursor(out[len(out)-1]), nil
	}
	return out, NoCursor, nil
}

// currentLocked returns deep copies of the entity's current records whose
// valid interval overlaps valid, in chronicle's total order.
//
// A zero entity means the write was not planned from existing state, and the
// planner gets nothing rather than the whole log — see [ApplyRequest.Entity].
func (s *MemStore) currentLocked(ref EntityRef, valid Interval) []Record {
	if ref.Kind == "" && ref.EntityID == "" {
		return nil
	}
	var out []Record
	for _, idx := range s.byEntry[entityKey{kind: ref.Kind, entityID: ref.EntityID}] {
		r := s.recs[idx]
		if !r.IsCurrent() {
			continue
		}
		if !valid.IsAlways() && !r.Valid().Overlaps(valid) {
			continue
		}
		out = append(out, r.Clone())
	}
	slices.SortFunc(out, CompareRecords)
	return out
}

// insertLocked adds records, stamping each with the write's transaction
// instant. The stamp is not negotiable: transaction time is the store's to
// assign, and honouring an incoming TxFrom would give callers a way to say when
// the log appears to have learned something.
func (s *MemStore) insertLocked(recs []Record, txFrom time.Time) error {
	if s.closed {
		return ErrClosed
	}
	for i := range recs {
		r := &recs[i]
		if _, exists := s.byID[r.ID]; exists {
			// Re-inserting an existing ID would duplicate history, and
			// overwriting is not an option for an append-only log, so this
			// keeps the original and moves on.
			continue
		}
		clone := r.Clone()
		clone.TxFrom = txFrom
		s.recs = append(s.recs, clone)
		idx := len(s.recs) - 1
		s.byID[clone.ID] = idx
		key := entityKey{kind: clone.Kind, entityID: clone.EntityID}
		s.byEntry[key] = append(s.byEntry[key], idx)
	}
	return nil
}

// supersedeLocked closes the named records' transaction intervals. It never
// rewrites a timestamp already assigned, which is what makes a retried write
// safe: a supersession on its own is idempotent.
func (s *MemStore) supersedeLocked(ids []RecordID, txTo time.Time) error {
	if err := s.checkSupersedeLocked(txTo); err != nil {
		return err
	}
	s.closeLocked(ids, txTo)
	return nil
}

// supersedeSplitLocked is supersedeLocked for a write that also inserts
// records, and so is one half of a split. Finding a target already closed then
// means the split was planned against a pre-state that has since moved, and
// applying the other half would leave the entity's timeline overlapping. That
// is [ErrConflict], not a no-op.
//
// Validation runs over every target before anything is mutated, because the
// contract on [ErrConflict] is that nothing was applied. A single pass that
// closed records as it went would, on finding a stale target late in the list,
// leave the earlier ones already closed — half a write, observable to every
// reader from then on.
func (s *MemStore) supersedeSplitLocked(ids []RecordID, txTo time.Time) error {
	if err := s.checkSupersedeLocked(txTo); err != nil {
		return err
	}
	for _, id := range ids {
		idx, ok := s.byID[id]
		if !ok {
			return conflictf("record %s no longer exists", id)
		}
		if !s.recs[idx].TxTo.IsZero() {
			return conflictf("record %s was already superseded", id)
		}
	}
	s.closeLocked(ids, txTo)
	return nil
}

func (s *MemStore) checkSupersedeLocked(txTo time.Time) error {
	if s.closed {
		return ErrClosed
	}
	if txTo.IsZero() {
		return fmt.Errorf("chronicle: supersession with a zero transaction instant would leave records reading as current: %w", ErrZeroTxTime)
	}
	return nil
}

// closeLocked sets TxTo on every named record that is still open.
func (s *MemStore) closeLocked(ids []RecordID, txTo time.Time) {
	for _, id := range ids {
		idx, ok := s.byID[id]
		if !ok || !s.recs[idx].TxTo.IsZero() {
			continue
		}
		s.recs[idx].TxTo = txTo.UTC()
	}
}

// candidatesLocked narrows the scan using the per-entity index when the query
// pins an entity, and otherwise returns everything.
func (s *MemStore) candidatesLocked(q Query) []Record {
	if q.Kind == "" || q.EntityID == "" {
		return s.recs
	}
	idxs := s.byEntry[entityKey{kind: q.Kind, entityID: q.EntityID}]
	out := make([]Record, 0, len(idxs))
	for _, i := range idxs {
		out = append(out, s.recs[i])
	}
	return out
}

// Compile-time assertion that MemStore satisfies the storage contract.
var _ Store = (*MemStore)(nil)
