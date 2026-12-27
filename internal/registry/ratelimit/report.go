package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	"github.com/nicholas-fedor/watchtower/internal/observability/logging"
)

const (
	delayExceedsWindow = "delay_exceeds_window"
	windowExpired      = "window_expired"
)

type retryLoggerKey struct{}

// WithRetryLogger scopes retry notices to a container without changing
// other messages from the registry client.
func WithRetryLogger(ctx context.Context, log *zerolog.Logger) context.Context {
	return context.WithValue(ctx, retryLoggerKey{}, log)
}

func retryLogger(ctx context.Context, fallback *zerolog.Logger) *zerolog.Logger {
	if log, ok := ctx.Value(retryLoggerKey{}).(*zerolog.Logger); ok {
		fallback = log
	}

	if fallback == nil {
		return nil
	}

	// Carry the initiating container's notification level to the hook
	// without adding a field to the log or the notification template.
	return new(fallback.With().Ctx(ctx).Logger())
}

// BackoffError preserves the last 429 and explains why retries stopped.
type BackoffError struct {
	Err     error
	Reason  string
	Retries int
	Elapsed time.Duration
	Window  time.Duration
}

// Error describes the failed request for notifications and session reports.
func (e *BackoffError) Error() string {
	unit := "retries"
	if e.Retries == 1 {
		unit = "retry"
	}

	reason := "the next delay exceeds the time left"
	if e.Reason == windowExpired {
		reason = "the window expired while waiting for the registry or a pull slot"
	}

	return fmt.Sprintf("HTTP 429: %s (%d %s in %s, backoff window %s). Registry retry window exhausted: %s. "+
		"If this persists, stagger pulls or check the registry quota", e.Err, e.Retries, unit, e.Elapsed, e.Window, reason)
}

// Unwrap keeps the registry error available to the caller.
func (e *BackoffError) Unwrap() error { return e.Err }

// FailureFields adds context to the existing container warning.
func FailureFields(err error) func(*zerolog.Event) {
	return func(event *zerolog.Event) {
		failure, ok := errors.AsType[*BackoffError](err)
		if !ok {
			return
		}

		event.Int("attempt", failure.Retries+1).Int("retries", failure.Retries).
			Str("elapsed", failure.Elapsed.String()).Str("backoff_window", failure.Window.String()).
			Str("stop_reason", failure.Reason)

		if limit, found := errors.AsType[*Error](err); found {
			event.Str("host", limit.Host).Dur("retry_after", limit.RetryAfter)

			if limit.Allowed > 0 && limit.AllowedWindow > 0 {
				event.Int("allowed", limit.Allowed).Str("allowed_window", limit.AllowedWindow.String())
			}
		}
	}
}

// logRetry reports the wait without sending a notification for each attempt.
func (w *retryWindow) logRetry(log *zerolog.Logger, host string, bucket bool) {
	if log != nil {
		log.Info().Str("notify", "no").Str("host", host).
			Int("attempt", w.retries+1).Int("retry", w.retries+1).
			Bool("token_bucket", bucket).Dur("retry_after", w.after).Dur("retry_delay", w.delay).
			Str("backoff_window", w.budget.String()).
			Msg("Registry request failed with HTTP 429. Retrying after delay")
	}
}

func (w *retryWindow) logRecovery(log *zerolog.Logger, host string) {
	if w.lastErr != nil && log != nil {
		log.Info().Str("host", host).Int("attempt", w.retries+1).Int("retries", w.retries).
			Str("elapsed", time.Since(w.first).Round(time.Millisecond).String()).
			Str("backoff_window", w.budget.String()).Msg(logging.RegistryBackoffRecovered)
	}
}

// failure keeps a canceled wait distinct from a request that ran out of time.
// The update check sends the container warning and the session report.
func (w *retryWindow) failure(log *zerolog.Logger, host string, err error) error {
	if w.lastErr == nil {
		return err
	}

	elapsed := time.Since(w.first).Round(time.Millisecond)
	if w.reason == "" {
		if log != nil {
			log.Info().Str("host", host).Str("notify", "no").Err(err).
				Int("retries", w.retries).Str("elapsed", elapsed.String()).
				Str("backoff_window", w.budget.String()).Msg("Registry backoff stopped before recovery")
		}

		return err
	}

	failure := &BackoffError{Err: err, Reason: w.reason, Retries: w.retries, Elapsed: elapsed, Window: w.budget}
	if log != nil {
		log.Info().Str("host", host).Str("notify", "no").Str("stop_reason", w.reason).
			Int("attempt", w.retries+1).Int("retries", w.retries).
			Dur("retry_after", w.after).Dur("retry_delay", w.delay).
			Str("elapsed", elapsed.String()).Str("backoff_window", w.budget.String()).
			Msg("Registry retry window exhausted")
	}

	return failure
}
