//! Shared formatting, size parsing, URL canonicalization, and default helpers.

use std::fmt;

use chrono::{DateTime, FixedOffset, Offset, TimeZone};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_encode};
use thiserror::Error;

const SYMBOLS: &[&str] = &["B", "KB", "MB", "GB", "TB", "PB", "EB"];

// Matches Go's net/url encodePathSegment: unreserved plus $ & + : = @.
const GO_PATH_SEGMENT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~')
    .remove(b'$')
    .remove(b'&')
    .remove(b'+')
    .remove(b':')
    .remove(b'=')
    .remove(b'@');

/// Error returned when parsing a human-readable byte size string.
#[derive(Debug, Clone, PartialEq, Eq, Error)]
pub enum SizeError {
    /// Input contained only whitespace.
    #[error("empty size string")]
    Empty,
    /// Input did not begin with ASCII digits.
    #[error("no numeric value found")]
    NoNumericValue,
    /// Numeric prefix could not be parsed as `i64`.
    #[error("invalid number: {0}")]
    InvalidNumber(#[from] std::num::ParseIntError),
    /// Trailing unit suffix was not one of `""`, `B`, `K`, `M`, or `G`.
    #[error("invalid size suffix: {0}")]
    InvalidSuffix(String),
    /// Scaled byte count exceeded `i64::MAX`.
    #[error("size overflow")]
    Overflow,
}

/// Converts a byte count to a human-readable string matching Go `Humansize`.
#[must_use]
pub fn humansize(bytes: i64) -> String {
    if bytes < 10 {
        return format!("{bytes}B");
    }

    let exp = ((bytes as f64).ln() / 1024_f64.ln()).floor();
    let idx = (exp.max(0.0) as usize).min(SYMBOLS.len() - 1);
    let size = (bytes as f64) / 1024_f64.powi(idx as i32);

    if size < 10.0 {
        format!("{size:.1} {}", SYMBOLS[idx])
    } else {
        format!("{size:.0} {}", SYMBOLS[idx])
    }
}

/// Parses a human-readable size string (`""`, `B`, `K`, `M`, `G`) into bytes.
///
/// # Errors
///
/// Returns [`SizeError`] if the string is empty, lacks leading digits, has an
/// unsupported suffix, or overflows `i64`.
pub fn parse_size(s: &str) -> Result<i64, SizeError> {
    let trimmed = s.trim();
    if trimmed.is_empty() {
        return Err(SizeError::Empty);
    }

    let digit_end = trimmed.bytes().take_while(u8::is_ascii_digit).count();
    if digit_end == 0 {
        return Err(SizeError::NoNumericValue);
    }

    let num: i64 = trimmed[..digit_end].parse()?;
    let suffix = trimmed[digit_end..].trim().to_ascii_uppercase();

    let multiplier: i64 = match suffix.as_str() {
        "" | "B" => 1,
        "K" => 1024,
        "M" => 1024 * 1024,
        "G" => 1024 * 1024 * 1024,
        _ => return Err(SizeError::InvalidSuffix(suffix)),
    };

    num.checked_mul(multiplier).ok_or(SizeError::Overflow)
}

#[cfg(unix)]
fn unix_local_tz_abbr(timestamp: i64) -> Option<String> {
    use std::ffi::CStr;

    let time = libc::time_t::try_from(timestamp).ok()?;
    let mut tm = std::mem::MaybeUninit::<libc::tm>::zeroed();
    // SAFETY: `time` and `tm` are valid pointers for `localtime_r`; after a non-null return,
    // `tm_zone` is copied immediately into an owned `String` (sound while `TZ` is unchanged).
    let abbr = unsafe {
        if libc::localtime_r(&time, tm.as_mut_ptr()).is_null() {
            return None;
        }
        let tm = tm.assume_init();
        if tm.tm_zone.is_null() {
            return None;
        }
        CStr::from_ptr(tm.tm_zone).to_str().ok()?.to_owned()
    };
    (!abbr.is_empty()).then_some(abbr)
}

/// Returns the local timezone abbreviation for a Unix timestamp when available.
#[must_use]
pub fn local_tz_abbr(timestamp: i64) -> Option<String> {
    #[cfg(unix)]
    {
        unix_local_tz_abbr(timestamp)
    }
    #[cfg(not(unix))]
    {
        let _ = timestamp;
        None
    }
}

fn format_offset_hhmm(offset: FixedOffset) -> String {
    let total_secs = offset.local_minus_utc();
    let sign = if total_secs < 0 { '-' } else { '+' };
    let abs_secs = total_secs.unsigned_abs();
    let hours = abs_secs / 3600;
    let mins = (abs_secs % 3600) / 60;
    format!("{sign}{hours:02}{mins:02}")
}

fn timezone_label<Tz: TimeZone + 'static>(dt: &DateTime<Tz>) -> String
where
    Tz::Offset: fmt::Display,
{
    #[cfg(unix)]
    if std::any::TypeId::of::<Tz>() == std::any::TypeId::of::<chrono::Local>()
        && let Some(abbr) = unix_local_tz_abbr(dt.timestamp())
    {
        return abbr;
    }

    let displayed = dt.offset().to_string();
    if displayed.starts_with(['+', '-']) {
        format_offset_hhmm(dt.offset().fix())
    } else {
        displayed
    }
}

/// Formats `dt` using Go's `time.RFC1123` layout (`"Mon, 02 Jan 2006 15:04:05 MST"`).
#[must_use]
pub fn format_rfc1123<Tz: TimeZone + 'static>(dt: &DateTime<Tz>) -> String
where
    Tz::Offset: fmt::Display,
{
    format!(
        "{} {}",
        dt.format("%a, %d %b %Y %H:%M:%S"),
        timezone_label(dt)
    )
}

/// Formats `dt` using `"Jan 2, 2006 3:04pm MST"`.
#[must_use]
pub fn format_pretty_time<Tz: TimeZone + 'static>(dt: &DateTime<Tz>) -> String
where
    Tz::Offset: fmt::Display,
{
    format!(
        "{} {}",
        dt.format("%b %-d, %Y %-I:%M%P"),
        timezone_label(dt)
    )
}

/// Percent-encodes raw path segment bytes identically to Go's `url.PathEscape`.
#[must_use]
pub fn escape_path_segment_bytes(segment: &[u8]) -> String {
    percent_encode(segment, GO_PATH_SEGMENT).to_string()
}

/// Percent-encodes a UTF-8 path segment identically to Go's `url.PathEscape`.
#[must_use]
pub fn escape_path_segment(segment: &str) -> String {
    escape_path_segment_bytes(segment.as_bytes())
}

fn posix_path_clean_bytes(path: &[u8]) -> Vec<u8> {
    if path.is_empty() {
        return b".".to_vec();
    }

    let rooted = path.starts_with(b"/");
    let mut stack: Vec<&[u8]> = Vec::new();
    for seg in path.split(|&b| b == b'/') {
        match seg {
            b"" | b"." => {}
            b".." => {
                if stack.last().is_some_and(|&top| top != b"..") {
                    stack.pop();
                } else if !rooted {
                    stack.push(b"..");
                }
            }
            _ => stack.push(seg),
        }
    }

    let mut cleaned = Vec::with_capacity(path.len());
    if rooted {
        cleaned.push(b'/');
    }
    for (idx, seg) in stack.iter().enumerate() {
        if idx > 0 {
            cleaned.push(b'/');
        }
        cleaned.extend_from_slice(seg);
    }

    if cleaned.is_empty() {
        b".".to_vec()
    } else {
        cleaned
    }
}

pub(crate) fn posix_path_join_bytes(segments: &[&[u8]]) -> Vec<u8> {
    let mut joined = Vec::new();
    for &seg in segments {
        if !joined.is_empty() || !seg.is_empty() {
            if !joined.is_empty() {
                joined.push(b'/');
            }
            joined.extend_from_slice(seg);
        }
    }

    if joined.is_empty() {
        Vec::new()
    } else {
        posix_path_clean_bytes(&joined)
    }
}

fn posix_path_clean(path: &str) -> String {
    String::from_utf8(posix_path_clean_bytes(path.as_bytes()))
        .expect("cleaning valid UTF-8 on ASCII separators preserves UTF-8")
}

/// Joins slash-separated POSIX path segments identically to Go's `path.Join`.
#[must_use]
pub fn posix_path_join<I, S>(segments: I) -> String
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let mut joined = String::new();
    for seg in segments {
        let s = seg.as_ref();
        if !joined.is_empty() || !s.is_empty() {
            if !joined.is_empty() {
                joined.push('/');
            }
            joined.push_str(s);
        }
    }

    if joined.is_empty() {
        String::new()
    } else {
        posix_path_clean(&joined)
    }
}

/// Builds a canonical URL path from POSIX segments, escaping each segment.
#[must_use]
pub fn canonical_url<I, S>(is_dir: bool, segments: I) -> String
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let joined = posix_path_join(segments);
    let mut encoded = joined
        .split('/')
        .map(escape_path_segment)
        .collect::<Vec<_>>()
        .join("/");

    if is_dir {
        encoded.push('/');
    }
    encoded
}

/// Returns `given` when `Some` and non-empty, otherwise `default`.
#[must_use]
pub fn default_str<'a>(default: &'a str, given: Option<&'a str>) -> &'a str {
    match given {
        Some(s) if !s.is_empty() => s,
        _ => default,
    }
}

#[cfg(test)]
mod tests {
    use chrono::{FixedOffset, Local, TimeZone, Utc};

    use super::*;

    #[test]
    fn canonical_url_matches_go_utils_test() {
        let cases: &[(&str, bool, &[&str], &str)] = &[
            (
                "simple file",
                false,
                &["/files", "readme.txt"],
                "/files/readme.txt",
            ),
            (
                "simple directory",
                true,
                &["/files", "subdir"],
                "/files/subdir/",
            ),
            (
                "pound sign in filename",
                false,
                &["/files", "track#1.mp3"],
                "/files/track%231.mp3",
            ),
            (
                "pound sign in directory",
                true,
                &["/files", "C# Projects"],
                "/files/C%23%20Projects/",
            ),
            (
                "space in filename",
                false,
                &["/files", "my file.txt"],
                "/files/my%20file.txt",
            ),
            (
                "question mark in filename",
                false,
                &["/files", "what?.txt"],
                "/files/what%3F.txt",
            ),
            (
                "percent in filename",
                false,
                &["/files", "100%.txt"],
                "/files/100%25.txt",
            ),
            (
                "multiple special chars",
                false,
                &["/docs", "file #2 (copy).txt"],
                "/docs/file%20%232%20%28copy%29.txt",
            ),
            (
                "nested path with pound",
                false,
                &["/music", "artist#name", "track#1.mp3"],
                "/music/artist%23name/track%231.mp3",
            ),
            (
                "root directory file",
                false,
                &["/", "file.txt"],
                "/file.txt",
            ),
            ("single segment file", false, &["file.txt"], "file.txt"),
            (
                "no special chars",
                false,
                &["/path", "to", "file.txt"],
                "/path/to/file.txt",
            ),
        ];

        for (name, is_dir, parts, expect) in cases {
            let got = canonical_url(*is_dir, *parts);
            assert_eq!(got, *expect, "case: {name}");
        }
    }

    #[test]
    fn canonical_url_and_escape_edge_cases() {
        assert_eq!(escape_path_segment("a$b&c+d:e=f@g"), "a$b&c+d:e=f@g");
        assert_eq!(escape_path_segment("a,b;c?d/e"), "a%2Cb%3Bc%3Fd%2Fe");
        assert_eq!(
            escape_path_segment_bytes(b"bad\xFF\xFEname.txt"),
            "bad%FF%FEname.txt"
        );
        assert_eq!(canonical_url(false, [""; 0]), "");
        assert_eq!(canonical_url(false, ["", ""]), "");
        assert_eq!(canonical_url(false, ["/a/b", "../c"]), "/a/c");
    }

    #[test]
    fn humansize_edge_cases_and_rounding() {
        assert_eq!(humansize(-1), "-1B");
        assert_eq!(humansize(0), "0B");
        assert_eq!(humansize(9), "9B");
        assert_eq!(humansize(10), "10 B");
        assert_eq!(humansize(1023), "1023 B");
        assert_eq!(humansize(1024), "1.0 KB");
        assert_eq!(humansize(1536), "1.5 KB");
        assert_eq!(humansize(10 * 1024), "10 KB");
        assert_eq!(humansize(10 * 1024 + 512), "10 KB");
        assert_eq!(humansize(11 * 1024 + 512), "12 KB");
        assert_eq!(humansize(1280), "1.2 KB");
        assert_eq!(humansize(1024 * 1024), "1.0 MB");
        assert_eq!(humansize(1024 * 1024 * 1024), "1.0 GB");
        assert_eq!(humansize(1024_i64.pow(4)), "1.0 TB");
        assert_eq!(humansize(1024_i64.pow(5)), "1.0 PB");
        assert_eq!(humansize(1024_i64.pow(6)), "1.0 EB");
        assert_eq!(humansize(i64::MAX), "8.0 EB");
    }

    #[test]
    fn parse_size_cases_and_errors() {
        assert_eq!(parse_size("0"), Ok(0));
        assert_eq!(parse_size(" 42 "), Ok(42));
        assert_eq!(parse_size("10b"), Ok(10));
        assert_eq!(parse_size("10B"), Ok(10));
        assert_eq!(parse_size("2k"), Ok(2048));
        assert_eq!(parse_size("2 K"), Ok(2048));
        assert_eq!(parse_size("5M"), Ok(5 * 1024 * 1024));
        assert_eq!(parse_size("3g"), Ok(3 * 1024 * 1024 * 1024));

        assert_eq!(parse_size(""), Err(SizeError::Empty));
        assert_eq!(parse_size("   "), Err(SizeError::Empty));
        assert_eq!(parse_size("M"), Err(SizeError::NoNumericValue));
        assert_eq!(parse_size("-10M"), Err(SizeError::NoNumericValue));
        assert_eq!(
            parse_size("10T"),
            Err(SizeError::InvalidSuffix("T".to_owned()))
        );
        assert_eq!(
            parse_size("99999999999999999999"),
            Err(SizeError::InvalidNumber(
                "99999999999999999999".parse::<i64>().unwrap_err()
            ))
        );
        assert_eq!(parse_size("9000000000G"), Err(SizeError::Overflow));
    }

    #[test]
    fn time_formatting_matches_go() {
        let dt = Utc.with_ymd_and_hms(2006, 1, 2, 15, 4, 5).unwrap();
        assert_eq!(format_rfc1123(&dt), "Mon, 02 Jan 2006 15:04:05 UTC");
        assert_eq!(format_pretty_time(&dt), "Jan 2, 2006 3:04pm UTC");

        let midnight = Utc.with_ymd_and_hms(2024, 11, 5, 0, 5, 0).unwrap();
        assert_eq!(format_pretty_time(&midnight), "Nov 5, 2024 12:05am UTC");

        let est_fixed = FixedOffset::west_opt(5 * 3600)
            .unwrap()
            .with_ymd_and_hms(2006, 1, 2, 10, 4, 5)
            .unwrap();
        assert_eq!(
            format_rfc1123(&est_fixed),
            "Mon, 02 Jan 2006 10:04:05 -0500"
        );
        assert_eq!(format_pretty_time(&est_fixed), "Jan 2, 2006 10:04am -0500");

        let ist_fixed = FixedOffset::east_opt(5 * 3600 + 30 * 60)
            .unwrap()
            .with_ymd_and_hms(2006, 1, 2, 20, 34, 5)
            .unwrap();
        assert_eq!(
            format_rfc1123(&ist_fixed),
            "Mon, 02 Jan 2006 20:34:05 +0530"
        );
        assert_eq!(format_pretty_time(&ist_fixed), "Jan 2, 2006 8:34pm +0530");

        let zero_fixed = FixedOffset::east_opt(0)
            .unwrap()
            .with_ymd_and_hms(2006, 1, 2, 15, 4, 5)
            .unwrap();
        assert_eq!(
            format_rfc1123(&zero_fixed),
            "Mon, 02 Jan 2006 15:04:05 +0000"
        );
        assert_eq!(format_pretty_time(&zero_fixed), "Jan 2, 2006 3:04pm +0000");

        // Unix compares Local timestamps against `date -d`; non-Unix checks `[+-]HHMM` against the offset.
        for (y, m, d, h) in [(2024, 1, 15, 17), (2024, 7, 15, 16)] {
            let local_dt = Utc
                .with_ymd_and_hms(y, m, d, h, 0, 0)
                .unwrap()
                .with_timezone(&Local);
            let rfc = format_rfc1123(&local_dt);
            let pretty = format_pretty_time(&local_dt);
            let rfc_zone = rfc.rsplit(' ').next().unwrap();
            let pretty_zone = pretty.rsplit(' ').next().unwrap();
            assert_eq!(
                rfc_zone, pretty_zone,
                "zone mismatch: {rfc:?} vs {pretty:?}"
            );
            assert!(
                !rfc_zone.contains(':'),
                "expected zone abbreviation without colon, got {rfc_zone:?} in {rfc:?}"
            );
            assert!(!rfc_zone.is_empty(), "empty zone in {rfc:?}");
            #[cfg(unix)]
            if let Ok(output) = std::process::Command::new("date")
                .args(["-d", &format!("@{}", local_dt.timestamp()), "+%Z"])
                .output()
                && output.status.success()
            {
                let os_zone = String::from_utf8_lossy(&output.stdout).trim().to_owned();
                if !os_zone.is_empty() {
                    assert_eq!(rfc_zone, os_zone, "local RFC1123 {rfc:?}");
                    assert_eq!(pretty_zone, os_zone, "local pretty {pretty:?}");
                }
            }
            #[cfg(not(unix))]
            {
                let total_secs = local_dt.offset().fix().local_minus_utc();
                let bytes = rfc_zone.as_bytes();
                let expected_sign = if total_secs < 0 { b'-' } else { b'+' };
                assert!(
                    bytes.len() == 5
                        && bytes[0] == expected_sign
                        && bytes[1..].iter().all(u8::is_ascii_digit),
                    "expected [+-]HHMM offset, got {rfc_zone:?} in {rfc:?}"
                );
                let hours: i32 = rfc_zone[1..3].parse().unwrap();
                let mins: i32 = rfc_zone[3..5].parse().unwrap();
                let sign = if bytes[0] == b'-' { -1 } else { 1 };
                let parsed_secs = sign * (hours * 3600 + mins * 60);
                assert!(
                    hours < 24 && mins < 60 && parsed_secs == total_secs,
                    "offset {rfc_zone:?} ({parsed_secs}s) != {total_secs}s in {rfc:?}"
                );
            }
        }
    }

    #[test]
    fn default_str_behavior() {
        assert_eq!(default_str("fallback", None), "fallback");
        assert_eq!(default_str("fallback", Some("")), "fallback");
        assert_eq!(default_str("fallback", Some("value")), "value");
    }
}
