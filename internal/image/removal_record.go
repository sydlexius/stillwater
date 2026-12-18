package image

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"
)

// FanartRemovalLedger records the local fanart deletions Stillwater performs
// and clears them when the bytes come back (*pushledger.Ledger satisfies it).
type FanartRemovalLedger interface {
	RecordRemoval(ctx context.Context, artistID, contentHash string, size int64) error
	ClearRemoval(ctx context.Context, artistID, contentHash string) error
}

// removalRecordTimeout bounds the pre-delete read and the post-unlink check
// plus ledger write (the latter on a context detached from the request). A
// variable so a test can lower it.
var removalRecordTimeout = 5 * time.Second

// RemovalBudget bounds the total time one batch of removals may spend hashing
// and recording. Once exhausted the remaining files are still DELETED, just
// not recorded: a missing record is the safe side (#3175 S2c fix F3).
type RemovalBudget struct {
	deadline time.Time
}

// NewRemovalBudget returns a budget that expires after d.
func NewRemovalBudget(d time.Duration) *RemovalBudget {
	return &RemovalBudget{deadline: time.Now().Add(d)}
}

// Exhausted reports whether the budget's deadline has passed.
func (b *RemovalBudget) Exhausted() bool {
	return b != nil && time.Now().After(b.deadline)
}

// bind derives a context that also ends at the budget's deadline, so one slow
// read cannot overrun it (fix N2). A nil budget leaves ctx unchanged.
func (b *RemovalBudget) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	if b == nil {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, b.deadline)
}

// FanartRemovalRecorder is the ONE shared helper that unlinks a local fanart
// file and records the removal. A nil receiver is a plain remove.
type FanartRemovalRecorder struct {
	logger  *slog.Logger
	nilOnce sync.Once
	ledger  FanartRemovalLedger
}

// NewFanartRemovalRecorder returns a recorder logging through logger (nil
// means the default logger).
func NewFanartRemovalRecorder(logger *slog.Logger) *FanartRemovalRecorder {
	if logger == nil {
		logger = slog.Default()
	}
	return &FanartRemovalRecorder{logger: logger}
}

// LedgerWired reports whether a ledger is set (boot-wiring tests).
func (r *FanartRemovalRecorder) LedgerWired() bool {
	return r != nil && r.ledger != nil
}

// SetLedger wires the removal store; until then deletions are unrecorded and
// the first use logs an error.
func (r *FanartRemovalRecorder) SetLedger(l FanartRemovalLedger) {
	r.ledger = l
}

// RemoveFanartRecorded unlinks path through remove and, after a successful
// unlink, records the removal of its exact bytes unless another local image
// under dir still holds them. The ordering is load-bearing:
//
//  1. Hash the file BEFORE the unlink (bounded read, ended by the budget's
//     deadline): the bytes are all that identifies it afterwards.
//  2. remove(path). A failed unlink returns its error and records nothing.
//  3. Check the remaining images (HeldLocally, size first); if any holds the
//     same bytes, skip the record: that is not a removal.
//  4. Record on a context detached from ctx with a short bound, so a request
//     canceled after the delete cannot lose the record.
//
// An exhausted budget still deletes but reads and records nothing. A failed
// hash, listing or record warns and never fails the delete.
func (r *FanartRemovalRecorder) RemoveFanartRecorded(ctx context.Context, dir, artistID, path string, remove func(string) error, budget *RemovalBudget) error {
	if remove == nil {
		remove = os.Remove
	}
	if r == nil || budget.Exhausted() {
		return remove(path)
	}
	// Bounded even without a budget (a stalled mount must not hold the unlink),
	// then ended earlier by the budget's deadline.
	readCtx, cancelRead := context.WithTimeout(ctx, removalRecordTimeout)
	readCtx, cancelBudget := budget.bind(readCtx)
	data, err := removalReadFile(readCtx, path)
	cancelBudget()
	cancelRead()
	if err != nil {
		// A missing file (an alternate-extension probe) is nothing to record;
		// anything else warns, and the delete proceeds without a record.
		if !errors.Is(err, fs.ErrNotExist) {
			r.logger.Warn("not recording fanart removal: could not hash the file before deleting it",
				slog.String("artist_id", artistID), slog.String("path", path), slog.String("error", err.Error()))
		}
		return remove(path)
	}
	if err := remove(path); err != nil {
		return err
	}
	r.recordRemovalIfBytesGone(ctx, dir, artistID, data, budget)
	return nil
}

// recordRemovalIfBytesGone records the removed bytes unless a remaining local
// image still holds them, on a detached, bounded context.
func (r *FanartRemovalRecorder) recordRemovalIfBytesGone(ctx context.Context, dir, artistID string, data []byte, budget *RemovalBudget) {
	if budget.Exhausted() {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalRecordTimeout)
	defer cancel()

	hash := ContentHash(data)
	// The survivor checks also end at the budget's deadline; the ledger calls
	// stay on rctx.
	hctx, cancelHeld := budget.bind(rctx)
	defer cancelHeld()
	stillLocal := func() (bool, error) {
		held, _, err := HeldLocally(hctx, dir, []HashSize{{Size: int64(len(data)), Hash: hash}}, false)
		return len(held) == 1 && held[0], err
	}
	local, err := stillLocal()
	if err != nil {
		r.logger.Warn("not recording fanart removal: could not check the remaining files",
			slog.String("artist_id", artistID), slog.String("error", err.Error()))
		return
	}
	if local {
		// The bytes are still local: removing one copy is not a removal.
		return
	}
	if budget.Exhausted() {
		return
	}
	if r.ledger == nil {
		r.nilOnce.Do(func() {
			r.logger.Error("fanart removal ledger not wired; local fanart deletions are not being recorded")
		})
		return
	}
	if err := r.ledger.RecordRemoval(rctx, artistID, hash, int64(len(data))); err != nil {
		r.logger.Warn("recording fanart removal; the delete itself succeeded",
			slog.String("artist_id", artistID), slog.String("error", err.Error()))
		return
	}
	// A restore may have put the bytes back between the check and the write
	// (clearing a record that did not exist yet): withdraw a stale record, which
	// could later delete a server image. Cross-package locks cannot cover this.
	// Any doubt means no record, so a re-check that cannot run withdraws it too.
	local, err = stillLocal()
	if err != nil {
		r.logger.Warn("fanart removal could not be re-verified; withdrawing the record",
			slog.String("artist_id", artistID), slog.String("error", err.Error()))
	}
	if local || err != nil {
		// A fresh bound: rctx may be what just ran out.
		wctx, cancelWithdraw := context.WithTimeout(context.WithoutCancel(ctx), removalRecordTimeout)
		defer cancelWithdraw()
		if err := r.ledger.ClearRemoval(wctx, artistID, hash); err != nil {
			r.logger.Warn("withdrawing a removal record",
				slog.String("artist_id", artistID), slog.String("error", err.Error()))
		}
	}
}

// ClearFanartRemoval drops the removal record for the given bytes, for paths
// that return them to disk without writing the artist_images registry (the
// phash restore, a push repair, an undo restore). Detached and bounded; a
// failure only leaves the record until a later pass clears it.
func (r *FanartRemovalRecorder) ClearFanartRemoval(ctx context.Context, artistID, contentHash string) {
	if r == nil {
		return
	}
	if r.ledger == nil {
		r.nilOnce.Do(func() {
			r.logger.Error("fanart removal ledger not wired; restored bytes keep their removal record")
		})
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removalRecordTimeout)
	defer cancel()
	if err := r.ledger.ClearRemoval(cctx, artistID, contentHash); err != nil {
		r.logger.Warn("clearing fanart removal record",
			slog.String("artist_id", artistID), slog.String("error", err.Error()))
	}
}
