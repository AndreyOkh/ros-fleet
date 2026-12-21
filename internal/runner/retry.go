package runner

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
	"github.com/AndreyOkh/ros-fleet/internal/gitrepo"
	"github.com/AndreyOkh/ros-fleet/internal/storage"
	"github.com/AndreyOkh/ros-fleet/internal/zabbix"
)

type retryEntry struct {
	attempts    int
	maxAttempts int
	nextRetryAt time.Time
}

func (r *Runner) effectiveRetryInterval(cfg config.Config) time.Duration {
	if r.retryIntervalOverride > 0 {
		return r.retryIntervalOverride
	}
	return cfg.Retry.GetInterval()
}

func (r *Runner) signalRetryLoop() {
	select {
	case r.retryWakeCh <- struct{}{}:
	default:
	}
}

func (r *Runner) scheduleRetry(name string, cfg config.Config) {
	maxAttempts := cfg.Retry.GetMaxAttempts()
	if maxAttempts <= 0 {
		return
	}

	nextAt := time.Now().Add(r.effectiveRetryInterval(cfg))
	r.retryMu.Lock()
	r.retryQueue[name] = &retryEntry{
		attempts:    0,
		maxAttempts: maxAttempts,
		nextRetryAt: nextAt,
	}
	r.retryMu.Unlock()

	r.signalRetryLoop()
	r.logger.Info("Scheduled periodic retry for failed router backup",
		slog.String("router", name),
		slog.Int("max_attempts", maxAttempts),
		slog.Time("next_retry_at", nextAt),
	)
}

func (r *Runner) clearRetry(name string) {
	r.retryMu.Lock()
	delete(r.retryQueue, name)
	r.retryMu.Unlock()
}

// PendingRetries returns the number of routers currently queued for periodic retry.
func (r *Runner) PendingRetries() int {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()
	return len(r.retryQueue)
}

// RetrySnapshots returns a snapshot of pending retry entries keyed by router name.
func (r *Runner) RetrySnapshots() map[string]zabbix.RetryInfo {
	r.retryMu.Lock()
	defer r.retryMu.Unlock()

	if len(r.retryQueue) == 0 {
		return nil
	}
	res := make(map[string]zabbix.RetryInfo, len(r.retryQueue))
	for name, entry := range r.retryQueue {
		res[name] = zabbix.RetryInfo{
			Pending:  true,
			Attempts: entry.attempts,
		}
	}
	return res
}

// StartRetryLoop periodically retries routers whose backups failed until they succeed,
// exhaust retry attempts, or ctx is cancelled.
func (r *Runner) StartRetryLoop(ctx context.Context) {
	for {
		r.retryMu.Lock()
		var earliest time.Time
		for _, entry := range r.retryQueue {
			if earliest.IsZero() || entry.nextRetryAt.Before(earliest) {
				earliest = entry.nextRetryAt
			}
		}
		r.retryMu.Unlock()

		if earliest.IsZero() {
			select {
			case <-ctx.Done():
				return
			case <-r.retryWakeCh:
				continue
			}
		}

		if wait := time.Until(earliest); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-r.retryWakeCh:
				timer.Stop()
				continue
			case <-timer.C:
			}
		}

		if r.IsRunning() {
			busyWait := 10 * time.Second
			if r.retryIntervalOverride > 0 && r.retryIntervalOverride < busyWait {
				busyWait = r.retryIntervalOverride
			}
			timer := time.NewTimer(busyWait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				continue
			}
		}

		r.processDueRetries(ctx)
	}
}

func (r *Runner) processDueRetries(ctx context.Context) {
	now := time.Now()
	var dueNames []string

	r.retryMu.Lock()
	for name, entry := range r.retryQueue {
		if !now.Before(entry.nextRetryAt) {
			dueNames = append(dueNames, name)
		}
	}
	r.retryMu.Unlock()

	if len(dueNames) == 0 {
		return
	}

	cfg := r.cfgMgr.Get()
	if cfg.Retry.GetMaxAttempts() <= 0 {
		r.retryMu.Lock()
		clear(r.retryQueue)
		r.retryMu.Unlock()
		return
	}

	enabledRouters := make(map[string]config.EffectiveRouterConfig, len(cfg.Routers))
	for _, rc := range cfg.Routers {
		if rc.IsEnabled() {
			enabledRouters[rc.Name] = rc.Effective(cfg.Defaults)
		}
	}

	var toRun []config.EffectiveRouterConfig
	r.retryMu.Lock()
	for _, name := range dueNames {
		if eff, ok := enabledRouters[name]; ok {
			toRun = append(toRun, eff)
		} else {
			delete(r.retryQueue, name)
		}
	}
	r.retryMu.Unlock()

	if len(toRun) == 0 {
		return
	}

	r.mu.Lock()
	r.storage = storage.New(cfg.BinaryBackupDir, cfg.ExportDir)
	repo := gitrepo.New(cfg.ExportDir, cfg.Git, r.logger)
	r.gitRepo = repo
	r.mu.Unlock()

	if cfg.Git.Enabled {
		if err := repo.EnsureRepo(ctx); err != nil {
			r.logger.Warn("Failed to ensure Git repository before retry", slog.Any("error", err))
		}
	}

	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var anySuccessMu sync.Mutex
	anySuccess := false

	for _, effRouter := range toRun {
		select {
		case <-ctx.Done():
			return
		case sem <- struct{}{}:
		}

		wg.Add(1)
		go func(eff config.EffectiveRouterConfig) {
			defer func() {
				<-sem
				wg.Done()
			}()

			rep := r.backupFn(ctx, eff, cfg)
			if ctx.Err() != nil {
				return
			}

			r.retryMu.Lock()
			entry, exists := r.retryQueue[eff.Name]
			if !exists {
				r.retryMu.Unlock()
				return
			}

			if rep.Success {
				delete(r.retryQueue, eff.Name)
				r.retryMu.Unlock()

				anySuccessMu.Lock()
				anySuccess = true
				anySuccessMu.Unlock()

				r.logger.Info("Router backup retry succeeded",
					slog.String("router", eff.Name),
					slog.Int("attempt", entry.attempts+1),
				)
				return
			}

			entry.attempts++
			if entry.attempts >= entry.maxAttempts {
				delete(r.retryQueue, eff.Name)
				r.retryMu.Unlock()
				r.logger.Warn("Router backup retries exhausted",
					slog.String("router", eff.Name),
					slog.Int("attempts", entry.attempts),
					slog.Any("error", rep.Err),
				)
				return
			}

			nextAt := time.Now().Add(r.effectiveRetryInterval(cfg))
			entry.nextRetryAt = nextAt
			attemptNum := entry.attempts
			maxAttempts := entry.maxAttempts
			r.retryMu.Unlock()

			r.logger.Warn("Router backup retry failed, rescheduling",
				slog.String("router", eff.Name),
				slog.Int("attempt", attemptNum),
				slog.Int("max_attempts", maxAttempts),
				slog.Time("next_retry_at", nextAt),
				slog.Any("error", rep.Err),
			)
		}(effRouter)
	}

	wg.Wait()

	if anySuccess && cfg.Git.Enabled && ctx.Err() == nil {
		if _, gitErr := repo.CommitAndPush(ctx); gitErr != nil {
			r.logger.Warn("Git commit/push after retry encountered error", slog.Any("error", gitErr))
		}
	}

	if ctx.Err() == nil {
		r.pushZabbixMetrics(ctx, cfg, r.IsRunning())
	}
}
