use std::borrow::Cow;
use std::time::SystemTime;

use http::{HeaderMap, header};
use sha1::{Digest, Sha1};

/// Outcome of evaluating HTTP conditional request headers for a resource.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PreconditionOutcome {
    /// Preconditions passed; continue serving the request normally.
    Proceed,
    /// Resource has not changed (HTTP 304 Not Modified).
    NotModified304,
    /// A precondition failed (HTTP 412 Precondition Failed).
    PreconditionFailed412,
}

enum HeaderValueState<'a> {
    Absent,
    Invalid,
    Present(Cow<'a, str>),
}

fn scan_etag(input: &str) -> Option<(&str, &str)> {
    let trimmed = input.trim_start_matches([' ', '\t']);
    let bytes = trimmed.as_bytes();
    let start = if bytes.starts_with(b"W/") { 2 } else { 0 };
    if bytes.get(start) != Some(&b'"') {
        return None;
    }

    for (idx, &byte) in bytes.iter().enumerate().skip(start + 1) {
        match byte {
            0x21 | 0x23..=0x7E | 0x80..=0xFF => {}
            b'"' => return Some((&trimmed[..=idx], &trimmed[idx + 1..])),
            _ => return None,
        }
    }
    None
}

fn etag_strong_pair(candidate: &str, etag: &str) -> bool {
    !candidate.is_empty() && candidate == etag && candidate.starts_with('"')
}

fn etag_weak_pair(candidate: &str, etag: &str) -> bool {
    let a = candidate.strip_prefix("W/").unwrap_or(candidate);
    let b = etag.strip_prefix("W/").unwrap_or(etag);
    !a.is_empty() && a.starts_with('"') && a == b
}

fn etag_list_matches(header: &str, etag: &str, cmp: fn(&str, &str) -> bool) -> bool {
    let mut buf = header.trim_matches([' ', '\t']);
    if buf == "*" {
        return true;
    }

    let mut matched = false;
    while !buf.is_empty() {
        buf = buf.trim_start_matches([' ', '\t']);
        if let Some(rest) = buf.strip_prefix(',') {
            buf = rest;
            continue;
        }
        if buf.is_empty() {
            break;
        }
        let Some((candidate, rest)) = scan_etag(buf) else {
            return false;
        };
        let rest = rest.trim_start_matches([' ', '\t']);
        let next = if rest.is_empty() {
            ""
        } else if let Some(after_comma) = rest.strip_prefix(',') {
            after_comma
        } else {
            return false;
        };
        if cmp(candidate, etag) {
            matched = true;
        }
        buf = next;
    }
    matched
}

fn combined_header(headers: &HeaderMap, name: header::HeaderName) -> HeaderValueState<'_> {
    let mut iter = headers.get_all(name).iter();
    let Some(first) = iter.next() else {
        return HeaderValueState::Absent;
    };
    let Ok(first_str) = first.to_str() else {
        return HeaderValueState::Invalid;
    };

    let Some(second) = iter.next() else {
        return if first_str.trim_matches([' ', '\t']).is_empty() {
            HeaderValueState::Absent
        } else {
            HeaderValueState::Present(Cow::Borrowed(first_str))
        };
    };

    let Ok(second_str) = second.to_str() else {
        return HeaderValueState::Invalid;
    };
    let mut combined = String::with_capacity(first_str.len() + 2 + second_str.len());
    combined.push_str(first_str);
    combined.push_str(", ");
    combined.push_str(second_str);

    for value in iter {
        let Ok(s) = value.to_str() else {
            return HeaderValueState::Invalid;
        };
        combined.push_str(", ");
        combined.push_str(s);
    }

    HeaderValueState::Present(Cow::Owned(combined))
}

fn parse_http_date_header(headers: &HeaderMap, name: header::HeaderName) -> Option<SystemTime> {
    let raw = headers.get(name)?.to_str().ok()?;
    httpdate::parse_http_date(raw.trim_matches([' ', '\t'])).ok()
}

fn is_zero_mod_time(time: SystemTime) -> bool {
    time == SystemTime::UNIX_EPOCH
}

fn truncate_to_seconds(time: SystemTime) -> i64 {
    match time.duration_since(SystemTime::UNIX_EPOCH) {
        Ok(d) => i64::try_from(d.as_secs()).unwrap_or(i64::MAX),
        Err(err) => {
            let d = err.duration();
            let secs = i64::try_from(d.as_secs()).unwrap_or(i64::MAX);
            if d.subsec_nanos() > 0 {
                secs.saturating_neg().saturating_sub(1)
            } else {
                secs.saturating_neg()
            }
        }
    }
}

/// Computes a strong quoted lowercase SHA-1 ETag.
#[must_use]
pub fn compute_strong_etag(bytes: &[u8]) -> String {
    let digest = Sha1::digest(bytes);
    format!("\"{}\"", hex::encode(digest))
}

/// Computes a strong ETag when `bytes` is non-empty and within `max_size`.
#[must_use]
pub fn compute_strong_etag_within_limit(bytes: &[u8], max_size: usize) -> Option<String> {
    if bytes.is_empty() || bytes.len() > max_size {
        return None;
    }
    Some(compute_strong_etag(bytes))
}

/// Evaluates an `If-None-Match` value against `etag` using RFC 9110 weak comparison.
#[must_use]
pub fn outer_etag_matches(if_none_match: Option<&str>, etag: &str) -> bool {
    matches!(if_none_match, Some(value) if !value.is_empty() && etag_weak_matches(value, etag))
}

/// Evaluates an ETag list header using RFC 9110 weak comparison (supports `W/` and `*`).
#[must_use]
pub fn etag_weak_matches(header: &str, etag: &str) -> bool {
    etag_list_matches(header, etag, etag_weak_pair)
}

/// Evaluates an ETag list header using RFC 9110 strong comparison (rejects `W/`, supports `*`).
#[must_use]
pub fn etag_strong_matches(header: &str, etag: &str) -> bool {
    etag_list_matches(header, etag, etag_strong_pair)
}

/// Evaluates RFC 9110 conditional preconditions matching Go `net/http.checkPreconditions`.
#[must_use]
pub fn evaluate_preconditions(
    headers: &HeaderMap,
    etag: Option<&str>,
    mod_time: Option<SystemTime>,
    is_get_or_head: bool,
) -> PreconditionOutcome {
    let etag_str = etag.unwrap_or("");
    let mod_secs = mod_time
        .filter(|t| !is_zero_mod_time(*t))
        .map(truncate_to_seconds);

    match combined_header(headers, header::IF_MATCH) {
        HeaderValueState::Present(value) => {
            if !etag_strong_matches(&value, etag_str) {
                return PreconditionOutcome::PreconditionFailed412;
            }
        }
        HeaderValueState::Invalid => return PreconditionOutcome::PreconditionFailed412,
        HeaderValueState::Absent => {
            if let (Some(mt), Some(ius)) = (
                mod_secs,
                parse_http_date_header(headers, header::IF_UNMODIFIED_SINCE),
            ) && mt > truncate_to_seconds(ius)
            {
                return PreconditionOutcome::PreconditionFailed412;
            }
        }
    }

    match combined_header(headers, header::IF_NONE_MATCH) {
        HeaderValueState::Present(value) => {
            if etag_weak_matches(&value, etag_str) {
                return if is_get_or_head {
                    PreconditionOutcome::NotModified304
                } else {
                    PreconditionOutcome::PreconditionFailed412
                };
            }
        }
        HeaderValueState::Invalid => {}
        HeaderValueState::Absent => {
            if is_get_or_head
                && let (Some(mt), Some(ims)) = (
                    mod_secs,
                    parse_http_date_header(headers, header::IF_MODIFIED_SINCE),
                )
                && mt <= truncate_to_seconds(ims)
            {
                return PreconditionOutcome::NotModified304;
            }
        }
    }

    PreconditionOutcome::Proceed
}

/// Reports whether a `Range` request may be honored under an `If-Range` validator.
#[must_use]
pub fn evaluate_if_range(
    if_range: Option<&str>,
    etag: Option<&str>,
    mod_time: Option<SystemTime>,
) -> bool {
    let Some(raw) = if_range else {
        return true;
    };
    let trimmed = raw.trim_matches([' ', '\t']);
    if trimmed.is_empty() {
        return true;
    }

    if trimmed.starts_with('"') || trimmed.starts_with("W/") {
        return scan_etag(trimmed).is_some_and(|(tag, rest)| {
            rest.trim_matches([' ', '\t']).is_empty() && etag_strong_pair(tag, etag.unwrap_or(""))
        });
    }

    let Some(mt) = mod_time.filter(|t| !is_zero_mod_time(*t)) else {
        return false;
    };
    let Ok(parsed) = httpdate::parse_http_date(trimmed) else {
        return false;
    };
    truncate_to_seconds(parsed) == truncate_to_seconds(mt)
}

#[cfg(test)]
mod tests {
    use std::time::Duration;

    use http::{HeaderValue, header};

    use super::*;

    fn headers_with(pairs: &[(header::HeaderName, &str)]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, val) in pairs {
            map.append(name.clone(), HeaderValue::from_str(val).unwrap());
        }
        map
    }

    #[test]
    fn etag_under_limit_if_none_match_and_over_limit_cases() {
        // SHA-1("hello world") = 2aae6c35c94fcfb415dbe95f408b9ce91ee846ed
        let hello_etag = compute_strong_etag(b"hello world");
        assert_eq!(hello_etag, "\"2aae6c35c94fcfb415dbe95f408b9ce91ee846ed\"");

        // RFC 9110 weak comparison for outer If-None-Match (supports W/, lists, and '*').
        assert!(outer_etag_matches(Some(&hello_etag), &hello_etag));
        assert!(outer_etag_matches(Some("*"), &hello_etag));
        assert!(outer_etag_matches(
            Some(&format!("W/{hello_etag}")),
            &hello_etag
        ));
        assert!(outer_etag_matches(
            Some(&format!("\"other\", {hello_etag}")),
            &hello_etag
        ));
        assert!(outer_etag_matches(
            Some(&format!("\"other\", W/{hello_etag}")),
            &hello_etag
        ));
        assert!(!outer_etag_matches(None, &hello_etag));
        assert!(!outer_etag_matches(Some(""), &hello_etag));
        assert!(!outer_etag_matches(Some("\"other\""), &hello_etag));
        assert!(!outer_etag_matches(Some("not-an-etag"), &hello_etag));

        // Mirrors TestEtag_UnderLimitSetsHeader and TestEtag_OverLimitNoHeader body limits.
        let under = b"hello world";
        assert_eq!(
            compute_strong_etag_within_limit(under, 64).as_deref(),
            Some(hello_etag.as_str())
        );
        assert_eq!(
            compute_strong_etag_within_limit(under, under.len()).as_deref(),
            Some(hello_etag.as_str())
        );
        assert_eq!(
            compute_strong_etag_within_limit(under, under.len() - 1),
            None
        );
        assert_eq!(compute_strong_etag_within_limit(b"", 64), None);
        assert_eq!(compute_strong_etag_within_limit(b"", 0), None);
        assert_eq!(compute_strong_etag_within_limit(&[b'a'; 20], 10), None);
    }

    #[test]
    fn etag_strong_and_weak_list_matching() {
        let strong = "\"abc\"";
        let weak = "W/\"abc\"";

        assert!(etag_strong_matches("\"abc\"", strong));
        assert!(etag_strong_matches("\"x\", \"abc\", \"y\"", strong));
        assert!(etag_strong_matches("*", strong));
        assert!(etag_strong_matches(" * ", strong));
        assert!(!etag_strong_matches(weak, strong));
        assert!(!etag_strong_matches(strong, weak));
        assert!(!etag_strong_matches(weak, weak));
        assert!(!etag_strong_matches("\"def\"", strong));
        assert!(!etag_strong_matches("not-a-tag", strong));

        assert!(etag_weak_matches(strong, strong));
        assert!(etag_weak_matches(weak, strong));
        assert!(etag_weak_matches(strong, weak));
        assert!(etag_weak_matches(weak, weak));
        assert!(etag_weak_matches("\"x\", W/\"abc\", \"y\"", strong));
        assert!(etag_weak_matches("*", strong));
        assert!(!etag_weak_matches("\"def\"", strong));
        assert!(!etag_weak_matches("", strong));
    }

    #[test]
    fn etag_list_rejects_missing_commas_trailing_junk_and_crlf() {
        let strong = "\"abc\"";

        for malformed in [
            "\"other\" \"abc\"",
            "\"abc\" \"other\"",
            "\"abc\" garbage",
            "\"abc\", garbage",
            "\r\n\"abc\"",
            "\"abc\"\r\n",
            "\"other\",\r\n\"abc\"",
            "*\r\n",
            "\"abc\", *",
        ] {
            assert!(
                !etag_strong_matches(malformed, strong),
                "strong match should reject {malformed:?}"
            );
            assert!(
                !etag_weak_matches(malformed, strong),
                "weak match should reject {malformed:?}"
            );
        }
    }

    #[test]
    fn evaluate_preconditions_matrix() {
        let etag = "\"abc\"";
        let base = SystemTime::UNIX_EPOCH + Duration::new(1_700_000_000, 500_000_000);
        let base_http = httpdate::fmt_http_date(base);
        let older_http = httpdate::fmt_http_date(base - Duration::from_secs(10));
        let newer_http = httpdate::fmt_http_date(base + Duration::from_secs(10));

        // If-Match strong passes, weak or mismatch returns 412, '*' matches existing resource.
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MATCH, "\"abc\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MATCH, "W/\"abc\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::PreconditionFailed412
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MATCH, "\"other\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::PreconditionFailed412
        );
        assert_eq!(
            evaluate_preconditions(&headers_with(&[(header::IF_MATCH, "*")]), None, None, true,),
            PreconditionOutcome::Proceed
        );

        // If-Unmodified-Since: 1s precision; ignored when If-Match present or mod_time is epoch.
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_UNMODIFIED_SINCE, &base_http)]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_UNMODIFIED_SINCE, &older_http)]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::PreconditionFailed412
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[
                    (header::IF_MATCH, "\"abc\""),
                    (header::IF_UNMODIFIED_SINCE, &older_http),
                ]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_UNMODIFIED_SINCE, &older_http)]),
                Some(etag),
                Some(SystemTime::UNIX_EPOCH),
                true,
            ),
            PreconditionOutcome::Proceed
        );

        // If-None-Match: weak match, list, '*' -> 304 for GET/HEAD, 412 otherwise.
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_NONE_MATCH, "W/\"abc\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_NONE_MATCH, "\"x\", \"abc\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_NONE_MATCH, "*")]),
                Some(etag),
                Some(base),
                false,
            ),
            PreconditionOutcome::PreconditionFailed412
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_NONE_MATCH, "\"xyz\"")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );

        // If-Modified-Since: 1s precision; ignored when If-None-Match present or non-GET/HEAD.
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, &base_http)]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, &newer_http)]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, &older_http)]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[
                    (header::IF_NONE_MATCH, "\"other\""),
                    (header::IF_MODIFIED_SINCE, &newer_http),
                ]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, &newer_http)]),
                Some(etag),
                Some(base),
                false,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, &newer_http)]),
                Some(etag),
                Some(SystemTime::UNIX_EPOCH),
                true,
            ),
            PreconditionOutcome::Proceed
        );
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_MODIFIED_SINCE, "not-a-date")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::Proceed
        );

        // Multiple If-None-Match header lines are combined as a comma-separated list.
        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[
                    (header::IF_NONE_MATCH, "\"first\""),
                    (header::IF_NONE_MATCH, "W/\"abc\""),
                ]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );
    }

    #[test]
    fn evaluate_preconditions_multi_line_empty_comma_wildcard_get_and_invalid_utf8() {
        let etag = "\"abc\"";
        let base = SystemTime::UNIX_EPOCH + Duration::new(1_700_000_000, 500_000_000);
        let older_http = httpdate::fmt_http_date(base - Duration::from_secs(10));
        let newer_http = httpdate::fmt_http_date(base + Duration::from_secs(10));

        assert_eq!(
            evaluate_preconditions(
                &headers_with(&[(header::IF_NONE_MATCH, "*")]),
                Some(etag),
                Some(base),
                true,
            ),
            PreconditionOutcome::NotModified304
        );

        // Invalid UTF-8 If-Match fails with 412 Precondition Failed.
        let mut invalid_if_match = HeaderMap::new();
        invalid_if_match.append(header::IF_MATCH, HeaderValue::from_bytes(b"\xff").unwrap());
        assert_eq!(
            evaluate_preconditions(&invalid_if_match, Some(etag), Some(base), true),
            PreconditionOutcome::PreconditionFailed412
        );

        // Single comma or duplicate empty/comma If-None-Match headers are Present and must
        // suppress If-Modified-Since evaluation.
        for inm_values in [vec![","], vec!["", ""], vec![",", ","], vec![" ", "\t"]] {
            let mut headers = HeaderMap::new();
            for val in &inm_values {
                headers.append(header::IF_NONE_MATCH, HeaderValue::from_str(val).unwrap());
            }
            headers.append(
                header::IF_MODIFIED_SINCE,
                HeaderValue::from_str(&newer_http).unwrap(),
            );
            assert_eq!(
                evaluate_preconditions(&headers, Some(etag), Some(base), true),
                PreconditionOutcome::Proceed,
                "If-None-Match {inm_values:?} must not fall through to If-Modified-Since"
            );
        }

        // Single comma or duplicate empty/comma If-Match headers are Present and must fail 412
        // instead of falling through to If-Unmodified-Since.
        for im_values in [vec![","], vec!["", ""], vec![",", ","], vec![" ", "\t"]] {
            let mut headers = HeaderMap::new();
            for val in &im_values {
                headers.append(header::IF_MATCH, HeaderValue::from_str(val).unwrap());
            }
            headers.append(
                header::IF_UNMODIFIED_SINCE,
                HeaderValue::from_str(&older_http).unwrap(),
            );
            assert_eq!(
                evaluate_preconditions(&headers, Some(etag), Some(base), true),
                PreconditionOutcome::PreconditionFailed412,
                "If-Match {im_values:?} must fail with 412"
            );
            // Even when If-Unmodified-Since would pass, Present non-matching If-Match fails 412.
            let mut headers_newer = HeaderMap::new();
            for val in &im_values {
                headers_newer.append(header::IF_MATCH, HeaderValue::from_str(val).unwrap());
            }
            headers_newer.append(
                header::IF_UNMODIFIED_SINCE,
                HeaderValue::from_str(&newer_http).unwrap(),
            );
            assert_eq!(
                evaluate_preconditions(&headers_newer, Some(etag), Some(base), true),
                PreconditionOutcome::PreconditionFailed412,
                "If-Match {im_values:?} must not fall through to passing If-Unmodified-Since"
            );
        }
    }

    #[test]
    fn evaluate_if_range_strong_weak_and_http_date() {
        let etag = "\"abc\"";
        let base = SystemTime::UNIX_EPOCH + Duration::new(1_700_000_000, 750_000_000);
        let base_http = httpdate::fmt_http_date(base);
        let other_http = httpdate::fmt_http_date(base - Duration::from_secs(1));

        assert!(evaluate_if_range(None, Some(etag), Some(base)));
        assert!(evaluate_if_range(Some(""), Some(etag), Some(base)));
        assert!(evaluate_if_range(Some("\"abc\""), Some(etag), Some(base)));
        assert!(!evaluate_if_range(
            Some("W/\"abc\""),
            Some(etag),
            Some(base)
        ));
        assert!(!evaluate_if_range(Some("\"xyz\""), Some(etag), Some(base)));
        assert!(!evaluate_if_range(Some("\"abc\""), None, Some(base)));
        assert!(!evaluate_if_range(
            Some("\"abc\", \"def\""),
            Some(etag),
            Some(base)
        ));
        assert!(evaluate_if_range(Some(&base_http), Some(etag), Some(base)));
        assert!(!evaluate_if_range(
            Some(&other_http),
            Some(etag),
            Some(base)
        ));
        assert!(!evaluate_if_range(Some(&base_http), Some(etag), None));
        assert!(!evaluate_if_range(
            Some(&base_http),
            Some(etag),
            Some(SystemTime::UNIX_EPOCH)
        ));
        assert!(!evaluate_if_range(Some("invalid"), Some(etag), Some(base)));
    }
}
