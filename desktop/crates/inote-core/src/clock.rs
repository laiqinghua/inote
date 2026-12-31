//! Injectable clock used for local timestamps, conflict-copy titles and
//! `last_sync_at` fallbacks. Server timestamps are always preferred when the
//! server provides them; the clock is never used for conflict resolution.

use std::sync::Mutex;

use chrono::{DateTime, Duration, Local, LocalResult, NaiveDateTime, TimeZone, Utc};

/// Server-compatible UTC timestamp format: RFC 3339 with milliseconds, `Z`.
pub fn format_utc(dt: DateTime<Utc>) -> String {
    dt.format("%Y-%m-%dT%H:%M:%S%.3fZ").to_string()
}

/// A source of "now" for local operations.
pub trait Clock: Send + Sync {
    /// Current time in the local time zone (used for conflict-copy titles).
    fn now(&self) -> DateTime<Local>;

    /// Current time rendered in the canonical server UTC timestamp format.
    fn now_utc_string(&self) -> String {
        format_utc(self.now().with_timezone(&Utc))
    }
}

/// Wall-clock implementation backed by the operating system.
#[derive(Debug, Clone, Copy, Default)]
pub struct SystemClock;

impl SystemClock {
    pub fn new() -> Self {
        SystemClock
    }
}

impl Clock for SystemClock {
    fn now(&self) -> DateTime<Local> {
        Local::now()
    }
}

/// Deterministic, manually controlled clock. Cheap to clone-share via `Arc`.
#[derive(Debug)]
pub struct ManualClock {
    now: Mutex<DateTime<Local>>,
}

impl ManualClock {
    pub fn new(at: DateTime<Local>) -> Self {
        ManualClock {
            now: Mutex::new(at),
        }
    }

    /// Build from a naive local date-time. Ambiguous local times (DST fall
    /// back) resolve to the earliest instant.
    pub fn from_naive(naive: NaiveDateTime) -> Result<Self, crate::Error> {
        let at = match Local.from_local_datetime(&naive) {
            LocalResult::Single(dt) => dt,
            LocalResult::Ambiguous(dt, _) => dt,
            LocalResult::None => {
                return Err(crate::Error::Config(format!(
                    "invalid local date-time: {naive}"
                )))
            }
        };
        Ok(Self::new(at))
    }

    /// Build from seconds since the Unix epoch, expressed in local time.
    pub fn from_unix_seconds(secs: i64) -> Result<Self, crate::Error> {
        let utc = DateTime::<Utc>::from_timestamp(secs, 0)
            .ok_or_else(|| crate::Error::Config(format!("invalid unix timestamp: {secs}")))?;
        Ok(Self::new(utc.with_timezone(&Local)))
    }

    /// Replace the current time.
    pub fn set(&self, at: DateTime<Local>) {
        let mut guard = self.now.lock().unwrap_or_else(|e| e.into_inner());
        *guard = at;
    }

    /// Move the current time forward (negative values move it backwards).
    pub fn advance(&self, by: Duration) {
        let mut guard = self.now.lock().unwrap_or_else(|e| e.into_inner());
        *guard += by;
    }
}

impl Clock for ManualClock {
    fn now(&self) -> DateTime<Local> {
        *self.now.lock().unwrap_or_else(|e| e.into_inner())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn manual_clock_advances_and_formats_utc() {
        let clock = ManualClock::from_unix_seconds(1_795_000_000).expect("clock");
        let first = clock.now_utc_string();
        // format_utc of the same instant matches the default trait method.
        let first_utc = format_utc(clock.now().with_timezone(&Utc));
        clock.advance(Duration::seconds(90));
        let second = clock.now_utc_string();
        assert_ne!(first, second);
        assert!(first.ends_with(".000Z"), "canonical format: {first}");
        assert_eq!(first.len(), 24);
        assert!(first.contains('T'));
        assert_eq!(first_utc, first);
    }

    #[test]
    fn manual_clock_from_naive_local_time() {
        let naive = chrono::NaiveDate::from_ymd_opt(2026, 12, 30)
            .and_then(|d| d.and_hms_opt(8, 5, 0))
            .expect("naive");
        let clock = ManualClock::from_naive(naive).expect("clock");
        assert_eq!(
            clock.now().format("%Y-%m-%d %H:%M").to_string(),
            "2026-12-30 08:05"
        );
    }
}
