package json

import (
	"log/slog"
	"sync/atomic"
	"time"
)

// Close closes the processor and cleans up resources. This method is idempotent and thread-safe.
// After Close is called, all operations on the processor will return ErrProcessorClosed.
//
// RETURN VALUE: Close returns nil both on a fully reclaimed shutdown, and on the closeOperationTimeout path —
// when in-flight operations exceed the timeout, the processor enters CloseTimedOut,
// and the last draining operation finishes the deferred teardown,
// but the caller cannot distinguish the two by the return value alone (IsClosed() is true either way).
//
// IMPORTANT: Always call Close() to release resources:
//
//	processor, err := json.New()
//	if err != nil {
//	 return err
//	}
//	defer processor.Close()
func (p *Processor) Close() (err error) {
	if p == nil {
		return nil
	}
	// SAFETY: callers commonly `defer processor.Close()` ; a panic inside cleanup must not crash
	// the caller's process. Mirror the shutdown-sweep and asyncCloseProcessor guards.
	//
	// LEAK GUARD: Go's sync.Once marks the once consumed even when f panics, so without the
	// recovery below a first Close that panics would leave cache cleanup goroutines and the
	// validator alive forever while every later Close() no-ops with nil. On panic, adopt the
	// CloseTimedOut protocol: flip the state so endGovernedOp's deferred-teardown trigger fires
	// when the last in-flight op drains, and finish the teardown immediately when nothing is
	// in flight. (releaseProcessorResources is safe to re-enter: cache.Close and
	// securityValidator.Close are both idempotent, the hook release is an idempotent
	// nil-assignment, and the final state store is atomic. A panic mid-teardown leaves
	// a partially released CloseTimedOut processor — an acceptable degraded state,
	// since IsClosed already rejects every new operation.)
	defer func() {
		if r := recover(); r != nil {
			atomic.StoreInt32(&p.state, processorStateCloseTimedOut)
			if atomic.LoadInt64(&p.activeOps) == 0 {
				p.finishDeferredTeardown()
			}
			err = recoverInternalPanic("Close", r)
		}
	}()
	p.cleanupOnce.Do(func() {
		// Mark as closing so new operations fail fast via checkClosed().
		atomic.StoreInt32(&p.state, processorStateClosing)

		// Wait for in-flight operations to finish (bounded by closeOperationTimeout). The drain
		// polls the atomic activeOps counter (incremented by beginGovernedOp), not
		// the concurrency semaphore. If the drain timed out, in-flight operations are STILL
		// running. Do NOT tear down the cache or security validator: those ops may concurrently
		// read/write them (getCachedResult/setCachedResult), and tearing them down mid-flight
		// races. Leave resources intact and mark CloseTimedOut so new ops are rejected
		// (IsClosed() returns true) while the in-flight ones finish against undisturbed state.
		if !p.waitForActiveOps(closeOperationTimeout) {
			atomic.StoreInt32(&p.state, processorStateCloseTimedOut)
			// If the last in-flight op raced this store and finished
			// between the timeout and the state write, no endGovernedOp will
			// fire the deferred teardown below — finish it here. (Mirrors
			// beginGovernedOp's double-check pattern.)
			if atomic.LoadInt64(&p.activeOps) == 0 {
				p.finishDeferredTeardown()
			}
			return
		}

		// All in-flight operations have drained — safe to release resources.
		p.releaseProcessorResources()
	})

	return nil
}

// finishDeferredTeardown runs the resource release exactly once after a CloseTimedOut drain,
// from whichever side observes idle first: the last in-flight operation's endGovernedOp, or Close's post-timeout recheck.
func (p *Processor) finishDeferredTeardown() {
	p.deferredTeardownOnce.Do(func() {
		p.releaseProcessorResources()
	})
}

// releaseProcessorResources tears down the processor's own resources.
// It may only run once every in-flight operation has completed (see Close).
func (p *Processor) releaseProcessorResources() {
	// Safely close cache: cancels cleanup goroutines. Close does NOT eagerly clear entries —
	// cached data is released with the processor object itself, and the CloseTimedOut path must
	// stay able to read a cache that in-flight ops may still touch.
	if p.cache != nil {
		p.cache.Close()
	}

	// Close security validator to release its cache
	if p.securityValidator != nil {
		p.securityValidator.Close()
	}

	// Release hook references to allow GC of captured closures
	p.hooksMu.Lock()
	p.hooks = nil
	p.hasHooks.Store(false)
	p.hooksMu.Unlock()

	// NOTE: Global caches (the config-processor cache, the compiled-path cache) are NOT
	// cleared here because they are shared across ALL processor instances. Clearing them
	// in individual Close() would invalidate caches for other active processors.
	// Use ShutdownGlobalProcessor() for complete cleanup at application shutdown.

	// Resources fully released.
	atomic.StoreInt32(&p.state, processorStateClosed)
}

// waitForActiveOps blocks until all in-flight operations (registered via beginGovernedOp) have completed,
// or the timeout elapses. Returns true if all operations finished before the deadline.
// Close() uses this to drain work without contending with the concurrency semaphore.
func (p *Processor) waitForActiveOps(timeout time.Duration) bool {
	if atomic.LoadInt64(&p.activeOps) <= 0 {
		return true
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		if atomic.LoadInt64(&p.activeOps) <= 0 {
			return true
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			return atomic.LoadInt64(&p.activeOps) <= 0
		}
	}
}

// IsClosed returns true if the processor has been closed or close timed out.
// In both states the processor should not accept new operations.
//
// The closing (drain) state also reports true: checkClosed rejects new operations during that window,
// so reporting false here would let the config-processor registry hand out a processor, one whose every call fails.
func (p *Processor) IsClosed() bool {
	if p == nil {
		return true
	}
	return atomic.LoadInt32(&p.state) != processorStateActive
}

// AddHook adds an operation hook to the processor; hooks run before and after each operation,
// and multiple hooks execute in order (Before) and reverse order (After).
//
// Example:
//
//	type LoggingHook struct{}
//	func (h *LoggingHook) Before(ctx json.HookContext) error {
//	 log.Printf("before %s", ctx.Operation)
//	 return nil
//	}
//	func (h *LoggingHook) After(ctx json.HookContext, result any, err error) (any, error) {
//	 log.Printf("after %s", ctx.Operation)
//	 return result, err
//	}
//
//	processor, err := json.New()
//	if err != nil {
//	 return err
//	}
//	defer processor.Close()
//	processor.AddHook(&LoggingHook{})
func (p *Processor) AddHook(hook Hook) {
	if p == nil || hook == nil {
		// A nil hook would panic on every subsequent operation (the per-operation
		// recover net converts the nil-interface call into a permanent, misleading
		// "hook panicked" failure) — ignore it, mirroring SetGlobalProcessor(nil)'s
		// documented no-op. RESIDUAL: a TYPED-nil hook ((*MyHook)(nil)) passes this
		// untyped-nil check and keeps the old behavior — the recover nets contain it
		// (executeBefore errors the op, executeAfter logs), and a blanket typed-nil
		// reject would break nil-receiver-tolerant hooks (the house NIL SAFETY
		// convention), so it is disclosed rather than guarded.
		return
	}
	// Lifecycle guard: a hook stored after Close can never fire (every operation rejects
	// at beginGovernedOp with ErrProcessorClosed before the hook tail, and releaseProcessorResources
	// nils p.hooks) — silently keeping it made the "hook registered" state a lie. The
	// unsynchronized check is race-free in effect: a concurrent Close either wins before the
	// lock (the stored hook is then dropped by releaseProcessorResources, same as before) or
	// loses (the hook stays live on a still-open processor).
	if err := p.checkClosed(); err != nil {
		return
	}
	p.hooksMu.Lock()
	newHooks := make([]Hook, len(p.hooks)+1)
	copy(newHooks, p.hooks)
	newHooks[len(p.hooks)] = hook
	p.hooks = newHooks
	// Set the gate under the lock so any reader that observes hasHooks==true
	// also observes the populated p.hooks slice (happens-before via the mutex).
	p.hasHooks.Store(true)
	p.hooksMu.Unlock()
}

// snapshotHooks returns the processor's current hooks as a hookChain that is safe to iterate after the lock is released.
// AddHook and Close both replace p.hooks with a freshly allocated slice (never appending into the existing backing array),
// so the slice header captured here keeps pointing at an array that will never be mutated for the rest of the operation's lifetime.
//
// This is the read-side counterpart to AddHook: operations call it once near their entry to decide whether hooks are present,
// then run executeBefore / executeAfter against the stable snapshot.
//
// PERFORMANCE: The common case is a processor with no hooks registered.
// The hasHooks atomic gate lets that case return nil with a single atomic load — no mutex —
// so concurrent operations never contend on hooksMu. The lock is only taken when hooks are actually present.
// See hasHooks field comment.
func (p *Processor) snapshotHooks() hookChain {
	if p == nil || !p.hasHooks.Load() {
		return nil
	}
	p.hooksMu.Lock()
	hc := hookChain(p.hooks)
	p.hooksMu.Unlock()
	return hc
}

// delegateForPerCallParser builds a one-shot processor for a per-call Config.CustomPathParser. The path-parsing funnels read the PROCESSOR-level parser only,
// so a parser arriving solely through a call's cfg would be ignored;
// delegating the whole operation to a processor built from that cfg honors it with the same semantics the package-level API already guarantees via its cache bypass.
// Returns (nil, nil) when no delegation is needed.
// Callers own the returned processor's Close (safe and immediate: it never has in-flight ops of its own).
//
// COST: the delegation path is deliberately cold —
// each delegated call pays a full processor construction (New: 40+ field Config clone, CacheManager shard allocation, securityValidator, recursiveProcessor, ID formatting) plus a Close.
// Per-call-cfg CustomPathParser users should prefer a processor built once with the parser baked in (New(cfg)) for hot paths.
func (p *Processor) delegateForPerCallParser(options *Config) (*Processor, error) {
	if options == nil || options.CustomPathParser == nil || p.config.CustomPathParser != nil {
		return nil, nil
	}
	// New deep-copies options itself, so no Clone here — a manual one would
	// duplicate the cold-path copy.
	q, err := New(*options)
	if err != nil {
		return nil, err
	}
	// The delegated operation runs entirely on q, whose hook chain holds only
	// the cfg's Hooks. Merge p's hooks ahead of the cfg's,
	// mirroring hooksForOptions' order; q is a private one-shot, so writing
	// its fields directly under the lock is safe.
	if ph := p.snapshotHooks(); len(ph) > 0 {
		q.hooksMu.Lock()
		merged := make(hookChain, 0, len(ph)+len(q.hooks))
		merged = append(merged, ph...)
		merged = append(merged, q.hooks...)
		q.hooks = merged
		q.hasHooks.Store(len(merged) > 0)
		q.hooksMu.Unlock()
	}
	return q, nil
}

// hooksForOptions returns the hook chain for an operation: the processor's installed hooks plus any hooks supplied through the per-call Config.
//
// cfg.Hooks always take effect via New (they are installed as processor hooks),
// so package-level calls built from cfg run them. Honoring per-call hooks here makes both layers behave identically.
func (p *Processor) hooksForOptions(options *Config) hookChain {
	hc := p.snapshotHooks()
	if options == nil || len(options.Hooks) == 0 {
		return hc
	}
	merged := make(hookChain, 0, len(hc)+len(options.Hooks))
	merged = append(merged, hc...)
	merged = append(merged, options.Hooks...)
	return merged
}

// GetConfig returns a copy of the processor configuration
func (p *Processor) GetConfig() Config {
	if p == nil {
		return Config{}
	}
	return *p.config.Clone()
}

// SetLogger sets a custom structured logger for the processor.
// COUPLING DISCLOSURE: per-operation logging (operation traces and the >100ms slow-operation
// Warn) rides the metrics epilogue, so it fires only when Config.EnableMetrics is true
// (default false) — with metrics off, a custom logger sees error-path logs only.
func (p *Processor) SetLogger(logger *slog.Logger) {
	if p == nil {
		return
	}
	if logger != nil {
		p.logger.Store(logger.With("component", "json-processor"))
	} else {
		p.logger.Store(slog.Default().With("component", "json-processor"))
	}
}

// getLogger safely retrieves the current logger (thread-safe). Returns slog.Default() when called on a nil Processor.
func (p *Processor) getLogger() *slog.Logger {
	if p == nil {
		return slog.Default().With("component", "json-processor")
	}
	if l, ok := p.logger.Load().(*slog.Logger); ok {
		return l
	}
	return slog.Default().With("component", "json-processor")
}

// checkClosed returns an error if the processor is closed or closing.
// Returns ErrProcessorClosed when called on a nil Processor to prevent nil-pointer panics on every public method that delegates here.
func (p *Processor) checkClosed() error {
	if p == nil {
		return &JsonsError{Op: "check_closed", Message: "processor is nil", Err: ErrProcessorClosed}
	}
	state := atomic.LoadInt32(&p.state)
	if state != processorStateActive {
		msg := "processor is closed"
		if state == processorStateClosing {
			msg = "processor is closing"
		}
		return &JsonsError{Op: "check_closed", Message: msg, Err: ErrProcessorClosed}
	}
	return nil
}
