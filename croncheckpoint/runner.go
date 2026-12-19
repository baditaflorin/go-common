package croncheckpoint

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultBatchSize   = 100
	DefaultStopDrain   = 30 * time.Second
	DefaultSaveTimeout = 5 * time.Second
)

// StopReason describes why RunBatched exited.
type StopReason string

const (
	StopCompleted   StopReason = "completed"
	StopSignal      StopReason = "signal"
	StopContext     StopReason = "context"
	StopMaxBatches  StopReason = "max_batches"
	StopMaxDuration StopReason = "max_duration"
)

// RunConfig controls RunBatched execution and graceful shutdown draining.
type RunConfig struct {
	// JobName uniquely identifies the checkpoint row (required).
	JobName string
	// BatchSize is passed as limit to nextBatchFn. Defaults to 100.
	BatchSize int
	// StopDrain is the grace period allowed for an in-flight batch to finish and
	// commit its checkpoint after SIGINT/SIGTERM arrives. Defaults to 30s.
	StopDrain time.Duration
	// SaveTimeout bounds each checkpoint Save call (using context.WithoutCancel
	// during signal drain so the final batch checkpoint commits cleanly).
	// Defaults to 5s.
	SaveTimeout time.Duration
	// MaxBatches optionally caps the number of batches processed in one run.
	// Zero means unlimited (run until work is done).
	MaxBatches int
	// MaxDuration optionally time-boxes one run. Zero means unlimited.
	MaxDuration time.Duration
	// Signals lists OS signals that trigger graceful drain.
	// Defaults to SIGINT and SIGTERM unless DisableSignals is true.
	Signals []os.Signal
	// DisableSignals disables automatic os/signal registration.
	DisableSignals bool
	// SignalCh optionally supplies an external signal channel (primarily for tests).
	SignalCh <-chan os.Signal
	// Now overrides the wall clock for deterministic tests.
	Now func() time.Time
}

// Batch is returned by nextBatchFn for one atomic unit of work.
type Batch[T any] struct {
	Items []T
	// NextCursorID, if non-zero (or when HasNextCursorID is true), updates
	// State.CursorID after processBatchFn succeeds.
	NextCursorID    int64
	HasNextCursorID bool
	// NextCursorKey, if non-empty (or when HasNextCursorKey is true), updates
	// State.CursorKey after processBatchFn succeeds.
	NextCursorKey    string
	HasNextCursorKey bool
	// Done signals that this is the final batch; the runner commits its
	// checkpoint and exits cleanly with Completed=true.
	Done bool
}

// RunResult summarizes a RunBatched invocation.
type RunResult struct {
	State      State
	Batches    int
	Processed  int64
	Completed  bool
	StopReason StopReason
}

// NextBatchFunc fetches the next batch of items starting after state.
// Returning an empty Items slice signals that all work is done.
type NextBatchFunc[T any] func(ctx context.Context, state State, limit int) (Batch[T], error)

// ProcessBatchFunc processes one batch of items. It may update state.Metadata
// or cursor fields before returning nil; if it returns an error, the batch
// checkpoint is NOT saved so the next run resumes safely from the previous batch.
type ProcessBatchFunc[T any] func(ctx context.Context, items []T, state *State) error

// RunBatched executes a restart-safe batched cron loop:
//  1. Loads the durable checkpoint for cfg.JobName.
//  2. Fetches and processes small atomic batches, committing the checkpoint after
//     each successful batch.
//  3. On SIGINT/SIGTERM, allows the in-flight batch up to StopDrain (default 30s)
//     to finish, commits its checkpoint, and returns cleanly with StopSignal.
//  4. Exits cleanly with Completed=true when work is done.
func RunBatched[T any](
	ctx context.Context,
	store Store,
	cfg RunConfig,
	nextBatchFn NextBatchFunc[T],
	processBatchFn ProcessBatchFunc[T],
) (RunResult, error) {
	if store == nil {
		return RunResult{}, errors.New("croncheckpoint: nil store")
	}
	if nextBatchFn == nil {
		return RunResult{}, errors.New("croncheckpoint: nil nextBatchFn")
	}
	if processBatchFn == nil {
		return RunResult{}, errors.New("croncheckpoint: nil processBatchFn")
	}
	jobName := strings.TrimSpace(cfg.JobName)
	if jobName == "" {
		return RunResult{}, errors.New("croncheckpoint: empty job_name")
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}
	stopDrain := cfg.StopDrain
	if stopDrain <= 0 {
		stopDrain = DefaultStopDrain
	}
	saveTimeout := cfg.SaveTimeout
	if saveTimeout <= 0 {
		saveTimeout = DefaultSaveTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	state, found, err := store.Load(ctx, jobName)
	if err != nil {
		return RunResult{}, err
	}
	if !found {
		state = State{JobName: jobName}
	}

	sigCh := cfg.SignalCh
	var ownedSigCh chan os.Signal
	if sigCh == nil && !cfg.DisableSignals {
		sigs := cfg.Signals
		if len(sigs) == 0 {
			sigs = []os.Signal{os.Interrupt, syscall.SIGTERM}
		}
		ownedSigCh = make(chan os.Signal, 1)
		signal.Notify(ownedSigCh, sigs...)
		defer signal.Stop(ownedSigCh)
		sigCh = ownedSigCh
	}

	startedAt := nowFn()
	res := RunResult{State: state.Clone()}
	signalReceived := false

	checkSignal := func() bool {
		if signalReceived {
			return true
		}
		if sigCh == nil {
			return false
		}
		select {
		case <-sigCh:
			signalReceived = true
			return true
		default:
			return false
		}
	}

	for {
		if checkSignal() {
			res.StopReason = StopSignal
			res.State = state.Clone()
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			res.StopReason = StopContext
			res.State = state.Clone()
			return res, err
		}
		if cfg.MaxBatches > 0 && res.Batches >= cfg.MaxBatches {
			res.StopReason = StopMaxBatches
			res.State = state.Clone()
			return res, nil
		}
		if cfg.MaxDuration > 0 && nowFn().Sub(startedAt) >= cfg.MaxDuration {
			res.StopReason = StopMaxDuration
			res.State = state.Clone()
			return res, nil
		}

		batch, err := nextBatchFn(ctx, state.Clone(), batchSize)
		if err != nil {
			res.State = state.Clone()
			return res, err
		}
		if len(batch.Items) == 0 {
			res.Completed = true
			res.StopReason = StopCompleted
			res.State = state.Clone()
			return res, nil
		}

		// Process the batch while watching for SIGINT/SIGTERM so we can grant
		// up to StopDrain for the in-flight batch to finish cleanly.
		nextState := state.Clone()
		batchCtx, cancelBatch := context.WithCancel(ctx)
		doneCh := make(chan error, 1)
		go func() {
			doneCh <- processBatchFn(batchCtx, batch.Items, &nextState)
		}()

		var procErr error
		select {
		case procErr = <-doneCh:
			cancelBatch()
		case <-sigCh:
			signalReceived = true
			drainTimer := time.NewTimer(stopDrain)
			select {
			case procErr = <-doneCh:
				drainTimer.Stop()
				cancelBatch()
			case <-drainTimer.C:
				cancelBatch()
				<-doneCh
				res.StopReason = StopSignal
				res.State = state.Clone()
				return res, context.DeadlineExceeded
			}
		}

		if procErr != nil {
			res.State = state.Clone()
			return res, procErr
		}

		// Advance cursor and processed count, then atomically commit checkpoint.
		if batch.HasNextCursorID || batch.NextCursorID != 0 {
			nextState.CursorID = batch.NextCursorID
		}
		if batch.HasNextCursorKey || batch.NextCursorKey != "" {
			nextState.CursorKey = batch.NextCursorKey
		}
		nextState.JobName = jobName
		nextState.ProcessedTotal += int64(len(batch.Items))

		saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
		saveErr := store.Save(saveCtx, nextState)
		cancelSave()
		if saveErr != nil {
			res.State = state.Clone()
			return res, saveErr
		}

		state = nextState
		res.Batches++
		res.Processed += int64(len(batch.Items))
		res.State = state.Clone()

		if batch.Done {
			res.Completed = true
			res.StopReason = StopCompleted
			return res, nil
		}
		if signalReceived {
			res.StopReason = StopSignal
			return res, nil
		}
	}
}
