//! Retry scheduling helpers (`docs/sync-protocol.md` §5 and §12).
//!
//! The engine itself runs exactly one cycle per [`crate::sync::SyncEngine::sync_once`]
//! call; scheduling (debounce, periodic timer, exponential backoff with
//! jitter, immediate re-run when pushes were deferred) belongs to the caller
//! (the UI worker thread or the CLI). This module provides the shared backoff
//! schedule and an optional convenience wrapper that retries retryable errors
//! with a bounded attempt budget.

use std::time::Duration;

use crate::error::{Error, Result};

/// Base delay of the exponential backoff schedule (1s, 2s, 4s, ...).
pub const RETRY_BASE_DELAY: Duration = Duration::from_secs(1);
/// Upper bound for a single backoff delay.
pub const RETRY_MAX_DELAY: Duration = Duration::from_secs(60);
/// Default maximum number of attempts for [`RetryPolicy::default`].
pub const DEFAULT_MAX_ATTEMPTS: u32 = 6;

/// Delay before the next attempt after `attempt` consecutive failures
/// (1-based: after failure 1 → 1s, 2 → 2s, 4 → 8s, ... capped at 60s).
///
/// Sequence: 1s, 2s, 4s, 8s, 16s, 32s, 60s, 60s, ...
pub fn backoff_delay(attempt: u32) -> Duration {
    let shift = attempt.saturating_sub(1).min(6);
    let secs = 1u64 << shift;
    Duration::from_secs(secs).min(RETRY_MAX_DELAY)
}

/// Backoff with additive jitter: `jitter` must be in `[0, 1]` and scales an
/// extra 0–25% of the base delay (deterministic for tests; callers pass a
/// random value in production). Values outside the range are clamped.
pub fn backoff_delay_with_jitter(attempt: u32, jitter: f64) -> Duration {
    let base = backoff_delay(attempt);
    let frac = if jitter.is_finite() {
        jitter.clamp(0.0, 1.0)
    } else {
        0.0
    };
    let extra_ms = (base.as_secs_f64() * 0.25 * frac * 1000.0) as u64;
    base + Duration::from_millis(extra_ms)
}

/// Bounded retry budget for automatic sync retries.
#[derive(Debug, Clone, Copy, PartialEq)]
pub struct RetryPolicy {
    /// Total number of attempts (>= 1). Default: 6.
    pub max_attempts: u32,
    /// Multiplicative jitter fraction in `[0, 1]` added to backoff delays.
    /// `0.0` keeps delays deterministic.
    pub jitter: f64,
}

impl Default for RetryPolicy {
    fn default() -> Self {
        RetryPolicy {
            max_attempts: DEFAULT_MAX_ATTEMPTS,
            jitter: 0.0,
        }
    }
}

impl RetryPolicy {
    pub fn new(max_attempts: u32) -> Self {
        RetryPolicy {
            max_attempts: max_attempts.max(1),
            jitter: 0.0,
        }
    }

    pub fn with_jitter(mut self, jitter: f64) -> Self {
        self.jitter = if jitter.is_finite() {
            jitter.clamp(0.0, 1.0)
        } else {
            0.0
        };
        self
    }

    /// Delay after `attempt` failures, honoring a server `Retry-After` when
    /// the error carries one.
    pub fn delay_for(&self, attempt: u32, error: &Error) -> Duration {
        match error.retry_after() {
            Some(retry_after) => retry_after,
            None => backoff_delay_with_jitter(attempt, self.jitter),
        }
    }

    /// Whether another attempt is allowed after `attempts_done` attempts
    /// failed with `error`.
    pub fn should_retry(&self, attempts_done: u32, error: &Error) -> bool {
        error.is_retryable() && attempts_done < self.max_attempts
    }
}

/// Run `op` with retries according to `policy`, sleeping via `sleep` between
/// attempts. `sleep` is injected so tests never wait on the wall clock.
pub fn with_retry<T>(
    policy: &RetryPolicy,
    sleep: &mut dyn FnMut(Duration),
    mut op: impl FnMut() -> Result<T>,
) -> Result<T> {
    let mut attempt: u32 = 0;
    loop {
        attempt += 1;
        match op() {
            Ok(value) => return Ok(value),
            Err(err) => {
                if policy.should_retry(attempt, &err) {
                    sleep(policy.delay_for(attempt, &err));
                } else {
                    return Err(err);
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_schedule_matches_protocol() {
        let secs: Vec<u64> = (1..=9).map(|a| backoff_delay(a).as_secs()).collect();
        assert_eq!(secs, vec![1, 2, 4, 8, 16, 32, 60, 60, 60]);
        assert_eq!(backoff_delay(0), Duration::from_secs(1));
        assert_eq!(backoff_delay(100), Duration::from_secs(60));
    }

    #[test]
    fn jitter_is_bounded_and_monotonic_in_fraction() {
        assert_eq!(backoff_delay_with_jitter(3, 0.0), Duration::from_secs(4));
        let half = backoff_delay_with_jitter(3, 0.5);
        assert!(half > Duration::from_secs(4) && half <= Duration::from_millis(4500));
        assert_eq!(
            backoff_delay_with_jitter(3, 1.0),
            Duration::from_millis(5000)
        );
        // Out-of-range / non-finite values are clamped safely.
        assert_eq!(
            backoff_delay_with_jitter(3, 5.0),
            Duration::from_millis(5000)
        );
        assert_eq!(backoff_delay_with_jitter(3, -1.0), Duration::from_secs(4));
        assert_eq!(
            backoff_delay_with_jitter(3, f64::NAN),
            Duration::from_secs(4)
        );
    }

    #[test]
    fn policy_retries_only_retryable_errors_and_honours_retry_after() {
        let policy = RetryPolicy::default();
        let net = Error::Network("offline".into());
        assert!(policy.should_retry(1, &net));
        assert!(!policy.should_retry(policy.max_attempts, &net));
        assert_eq!(policy.delay_for(1, &net), Duration::from_secs(1));
        assert_eq!(policy.delay_for(3, &net), Duration::from_secs(4));

        let auth = Error::Auth {
            message: "bad token".into(),
        };
        assert!(!policy.should_retry(1, &auth));

        let validation = Error::Server {
            status: 400,
            code: "validation_failed".into(),
            message: "bad".into(),
            retry_after: None,
        };
        assert!(!policy.should_retry(1, &validation));

        let limited = Error::RateLimited {
            retry_after: Some(Duration::from_secs(9)),
        };
        assert!(policy.should_retry(1, &limited));
        assert_eq!(policy.delay_for(1, &limited), Duration::from_secs(9));
    }

    #[test]
    fn with_retry_stops_on_success_or_non_retryable() {
        let policy = RetryPolicy::new(4);
        let mut sleeps: Vec<Duration> = Vec::new();
        let mut calls = 0;
        let out: Result<u32> = with_retry(&policy, &mut |d| sleeps.push(d), || {
            calls += 1;
            if calls < 3 {
                Err(Error::Network("flaky".into()))
            } else {
                Ok(42)
            }
        });
        assert_eq!(out.expect("ok"), 42);
        assert_eq!(calls, 3);
        assert_eq!(sleeps, vec![Duration::from_secs(1), Duration::from_secs(2)]);

        let mut calls = 0;
        let mut sleeps: Vec<Duration> = Vec::new();
        let out: Result<u32> = with_retry(&policy, &mut |d| sleeps.push(d), || {
            calls += 1;
            Err(Error::Auth {
                message: "bad".into(),
            })
        });
        assert!(out.is_err());
        assert_eq!(calls, 1);
        assert!(sleeps.is_empty());

        // Budget exhaustion: exactly max_attempts calls, max_attempts-1 sleeps.
        let mut calls = 0;
        let mut sleeps: Vec<Duration> = Vec::new();
        let out: Result<u32> = with_retry(&policy, &mut |d| sleeps.push(d), || {
            calls += 1;
            Err(Error::Server {
                status: 503,
                code: "service_unavailable".into(),
                message: "down".into(),
                retry_after: None,
            })
        });
        assert!(out.is_err());
        assert_eq!(calls, 4);
        assert_eq!(sleeps.len(), 3);
    }
}
