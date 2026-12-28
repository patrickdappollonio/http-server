use std::fs::File;
use std::io::Read;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::SystemTime;

use sha2::{Digest, Sha256};

/// Maximum number of byte ranges accepted before falling back to a full response.
pub const MAX_BYTE_RANGES: usize = 200;

const MULTIPART_BOUNDARY_BYTES: usize = 30;
static BOUNDARY_COUNTER: AtomicU64 = AtomicU64::new(0);

/// A validated half-open byte span within a representation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ByteRange {
    pub start: i64,
    pub length: i64,
}

impl ByteRange {
    /// Returns the inclusive end offset; valid only when `length > 0`.
    #[must_use]
    pub fn end(self) -> i64 {
        self.start + self.length - 1
    }
}

/// Outcome of parsing an HTTP `Range` header against a known resource size.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum RangeResult {
    /// No `Range` header or an empty range set was supplied.
    None,
    /// One or more satisfiable byte ranges within the DoS limits.
    Ranges(Vec<ByteRange>),
    /// Syntax was valid, but no range overlapped the resource (HTTP 416).
    Unsatisfiable,
    /// Header was malformed or exceeded DoS limits and should be ignored.
    Invalid,
}

fn parse_nonneg_i64(raw: &str) -> Option<i64> {
    if raw.is_empty() || !raw.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    raw.parse::<i64>().ok()
}

/// Parses an RFC 9110 `Range: bytes=...` header for a resource of `size` bytes.
///
/// Returns [`RangeResult::Invalid`] when the header is malformed, exceeds
/// [`MAX_BYTE_RANGES`], or has a summed byte length larger than `size`.
#[must_use]
pub fn parse_ranges(header: &str, size: i64) -> RangeResult {
    if header.is_empty() {
        return RangeResult::None;
    }
    let Some(spec) = header.strip_prefix("bytes=") else {
        return RangeResult::Invalid;
    };

    let mut ranges = Vec::new();
    let mut no_overlap = false;
    let mut total_bytes: i64 = 0;

    for part in spec.split(',') {
        let part = part.trim_matches([' ', '\t']);
        if part.is_empty() {
            continue;
        }
        let Some((start_str, end_str)) = part.split_once('-') else {
            return RangeResult::Invalid;
        };

        let range = if start_str.is_empty() {
            let Some(suffix) = parse_nonneg_i64(end_str) else {
                return RangeResult::Invalid;
            };
            if suffix == 0 || size <= 0 {
                no_overlap = true;
                continue;
            }
            let length = suffix.min(size);
            ByteRange {
                start: size - length,
                length,
            }
        } else {
            let Some(start) = parse_nonneg_i64(start_str) else {
                return RangeResult::Invalid;
            };
            let end_opt = if end_str.is_empty() {
                None
            } else {
                let Some(end) = parse_nonneg_i64(end_str) else {
                    return RangeResult::Invalid;
                };
                if start > end {
                    return RangeResult::Invalid;
                }
                Some(end)
            };
            if size <= 0 || start >= size {
                no_overlap = true;
                continue;
            }
            let end = end_opt.map_or(size - 1, |e| e.min(size - 1));
            ByteRange {
                start,
                length: end - start + 1,
            }
        };

        ranges.push(range);
        if ranges.len() > MAX_BYTE_RANGES {
            return RangeResult::Invalid;
        }
        let Some(next_total) = total_bytes.checked_add(range.length) else {
            return RangeResult::Invalid;
        };
        if next_total > size {
            return RangeResult::Invalid;
        }
        total_bytes = next_total;
    }

    if ranges.is_empty() {
        if no_overlap {
            RangeResult::Unsatisfiable
        } else {
            RangeResult::None
        }
    } else {
        RangeResult::Ranges(ranges)
    }
}

/// Formats `bytes <start>-<end>/<size>` for a 206 Partial Content response.
#[must_use]
pub fn format_content_range(range: ByteRange, size: i64) -> String {
    format!("bytes {}-{}/{size}", range.start, range.end())
}

/// Formats `bytes */<size>` for a 416 Range Not Satisfiable response.
#[must_use]
pub fn format_unsatisfiable_content_range(size: i64) -> String {
    format!("bytes */{size}")
}

/// Generates a random 60-character lowercase hex multipart boundary.
#[must_use]
pub fn generate_multipart_boundary() -> String {
    let mut seed = [0u8; MULTIPART_BOUNDARY_BYTES];
    if File::open("/dev/urandom")
        .and_then(|mut file| file.read_exact(&mut seed))
        .is_err()
    {
        let mut hasher = Sha256::new();
        let now = SystemTime::now()
            .duration_since(SystemTime::UNIX_EPOCH)
            .unwrap_or_default();
        hasher.update(now.as_nanos().to_le_bytes());
        hasher.update(std::process::id().to_le_bytes());
        hasher.update(
            BOUNDARY_COUNTER
                .fetch_add(1, Ordering::Relaxed)
                .to_le_bytes(),
        );
        let digest = hasher.finalize();
        seed.copy_from_slice(&digest[..MULTIPART_BOUNDARY_BYTES]);
    }
    multipart_boundary_from_seed(seed)
}

/// Encodes a fixed 30-byte seed as a 60-character lowercase hex boundary.
#[must_use]
pub fn multipart_boundary_from_seed(seed: [u8; 30]) -> String {
    hex::encode(seed)
}

/// Formats the `Content-Type` header value for a `multipart/byteranges` response.
#[must_use]
pub fn multipart_content_type(boundary: &str) -> String {
    format!("multipart/byteranges; boundary={boundary}")
}

/// Formats the framing header that precedes one part's payload bytes.
///
/// Omits the leading `\r\n` when `part_index == 0` and the `Content-Type` line when `content_type` is empty.
#[must_use]
pub fn multipart_part_header(
    boundary: &str,
    content_type: &str,
    range: ByteRange,
    total_size: i64,
    part_index: usize,
) -> String {
    let leading = if part_index == 0 { "" } else { "\r\n" };
    let content_range = format_content_range(range, total_size);
    if content_type.is_empty() {
        format!("{leading}--{boundary}\r\nContent-Range: {content_range}\r\n\r\n")
    } else {
        format!(
            "{leading}--{boundary}\r\nContent-Type: {content_type}\r\nContent-Range: {content_range}\r\n\r\n"
        )
    }
}

/// Formats the closing delimiter that terminates a `multipart/byteranges` body.
#[must_use]
pub fn multipart_closing_boundary(boundary: &str) -> String {
    format!("\r\n--{boundary}--\r\n")
}

/// Computes the exact byte length of the framed `multipart/byteranges` payload.
#[must_use]
pub fn multipart_content_length(
    ranges: &[ByteRange],
    content_type: &str,
    total_size: i64,
    boundary: &str,
) -> u64 {
    if ranges.is_empty() {
        return 0;
    }
    let mut total = multipart_closing_boundary(boundary).len() as u64;
    for (idx, &range) in ranges.iter().enumerate() {
        let header_len =
            multipart_part_header(boundary, content_type, range, total_size, idx).len() as u64;
        let body_len = u64::try_from(range.length).unwrap_or(0);
        total = total.saturating_add(header_len).saturating_add(body_len);
    }
    total
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_ranges_valid_forms_and_clipping() {
        assert_eq!(parse_ranges("", 100), RangeResult::None);
        assert_eq!(parse_ranges("bytes=", 100), RangeResult::None);
        assert_eq!(parse_ranges("bytes= , ", 100), RangeResult::None);
        assert_eq!(
            parse_ranges("bytes=0-9", 100),
            RangeResult::Ranges(vec![ByteRange {
                start: 0,
                length: 10
            }])
        );
        assert_eq!(
            parse_ranges("bytes=4096-", 5000),
            RangeResult::Ranges(vec![ByteRange {
                start: 4096,
                length: 904
            }])
        );
        assert_eq!(
            parse_ranges("bytes=-500", 5000),
            RangeResult::Ranges(vec![ByteRange {
                start: 4500,
                length: 500
            }])
        );
        assert_eq!(
            parse_ranges("bytes=-50000", 5000),
            RangeResult::Ranges(vec![ByteRange {
                start: 0,
                length: 5000
            }])
        );
        assert_eq!(
            parse_ranges("bytes=90-500", 100),
            RangeResult::Ranges(vec![ByteRange {
                start: 90,
                length: 10
            }])
        );
        assert_eq!(
            parse_ranges("bytes=0-4, 5-9", 10),
            RangeResult::Ranges(vec![
                ByteRange {
                    start: 0,
                    length: 5
                },
                ByteRange {
                    start: 5,
                    length: 5
                },
            ])
        );
        assert_eq!(
            parse_ranges("bytes=200-300, 1-2", 10),
            RangeResult::Ranges(vec![ByteRange {
                start: 1,
                length: 2
            }])
        );
        assert_eq!(
            parse_ranges("bytes= 0 - 3 , 6 - 7 ", 10),
            RangeResult::Invalid,
            "RFC 9110 forbids whitespace around hyphen inside a byte-range-spec"
        );
        assert_eq!(
            parse_ranges("bytes= 0-3 , 6-7 ", 10),
            RangeResult::Ranges(vec![
                ByteRange {
                    start: 0,
                    length: 4
                },
                ByteRange {
                    start: 6,
                    length: 2
                },
            ])
        );
        assert_eq!(
            parse_ranges(&format!("bytes=0-{}", i64::MAX), 10),
            RangeResult::Ranges(vec![ByteRange {
                start: 0,
                length: 10
            }])
        );
        assert_eq!(
            parse_ranges(&format!("bytes=-{}", i64::MAX), 10),
            RangeResult::Ranges(vec![ByteRange {
                start: 0,
                length: 10
            }])
        );
    }

    #[test]
    fn parse_ranges_unsatisfiable_invalid_and_dos_guards() {
        assert_eq!(parse_ranges("bytes=-0", 100), RangeResult::Unsatisfiable);
        assert_eq!(parse_ranges("bytes=100-", 100), RangeResult::Unsatisfiable);
        assert_eq!(
            parse_ranges("bytes=100-150", 100),
            RangeResult::Unsatisfiable
        );
        assert_eq!(parse_ranges("bytes=0-0", 0), RangeResult::Unsatisfiable);
        assert_eq!(parse_ranges("bytes=-500", 0), RangeResult::Unsatisfiable);

        assert_eq!(parse_ranges("items=0-5", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=0", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=-", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=10-5", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=200-100", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=--5", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=0--5", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=+0-5", 100), RangeResult::Invalid);
        assert_eq!(parse_ranges("bytes=0-+5", 100), RangeResult::Invalid);
        assert_eq!(
            parse_ranges("bytes=99999999999999999999-1", 100),
            RangeResult::Invalid
        );
        assert_eq!(
            parse_ranges("bytes=0-99999999999999999999", 100),
            RangeResult::Invalid
        );
        assert_eq!(
            parse_ranges("bytes=-99999999999999999999", 100),
            RangeResult::Invalid
        );
        assert_eq!(parse_ranges("bytes=0-1, bad", 100), RangeResult::Invalid);

        // Overlapping sum exceeding total size is ignored (200 full response) per Go net/http.
        assert_eq!(parse_ranges("bytes=0-5, 0-5", 10), RangeResult::Invalid);

        // Exactly MAX_BYTE_RANGES non-overlapping 1-byte ranges succeed; one more is rejected.
        let exactly_max = (0..MAX_BYTE_RANGES)
            .map(|i| format!("{0}-{0}", i * 2))
            .collect::<Vec<_>>()
            .join(",");
        match parse_ranges(
            &format!("bytes={exactly_max}"),
            (MAX_BYTE_RANGES * 2) as i64,
        ) {
            RangeResult::Ranges(ranges) => assert_eq!(ranges.len(), MAX_BYTE_RANGES),
            other => panic!("expected {MAX_BYTE_RANGES} ranges, got {other:?}"),
        }

        let over_max = (0..=MAX_BYTE_RANGES)
            .map(|i| format!("{0}-{0}", i * 2))
            .collect::<Vec<_>>()
            .join(",");
        assert_eq!(
            parse_ranges(
                &format!("bytes={over_max}"),
                ((MAX_BYTE_RANGES + 1) * 2) as i64
            ),
            RangeResult::Invalid
        );
    }

    #[test]
    fn content_range_and_multipart_framing_match_exact_length() {
        let r1 = ByteRange {
            start: 0,
            length: 5,
        };
        let r2 = ByteRange {
            start: 7,
            length: 5,
        };
        assert_eq!(r1.end(), 4);
        assert_eq!(format_content_range(r1, 12), "bytes 0-4/12");
        assert_eq!(format_unsatisfiable_content_range(12), "bytes */12");

        let random_b = generate_multipart_boundary();
        assert_eq!(random_b.len(), 60, "boundary {random_b:?}");
        assert!(
            random_b
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b)),
            "boundary must be lowercase hex: {random_b:?}"
        );
        assert_ne!(random_b, generate_multipart_boundary());

        let seed = [0xab; 30];
        let boundary = multipart_boundary_from_seed(seed);
        assert_eq!(boundary, "ab".repeat(30));
        assert_eq!(
            multipart_content_type(&boundary),
            format!("multipart/byteranges; boundary={boundary}")
        );

        let body = b"hello, world";
        let ranges = [r1, r2];
        let mut framed = Vec::new();
        for (idx, range) in ranges.iter().copied().enumerate() {
            framed.extend_from_slice(
                multipart_part_header(&boundary, "text/plain", range, body.len() as i64, idx)
                    .as_bytes(),
            );
            let start = range.start as usize;
            let end = start + range.length as usize;
            framed.extend_from_slice(&body[start..end]);
        }
        framed.extend_from_slice(multipart_closing_boundary(&boundary).as_bytes());

        let expected = format!(
            "--{boundary}\r\nContent-Type: text/plain\r\nContent-Range: bytes 0-4/12\r\n\r\nhello\
             \r\n--{boundary}\r\nContent-Type: text/plain\r\nContent-Range: bytes 7-11/12\r\n\r\nworld\
             \r\n--{boundary}--\r\n"
        );
        assert_eq!(String::from_utf8(framed.clone()).unwrap(), expected);
        assert_eq!(
            multipart_content_length(&ranges, "text/plain", body.len() as i64, &boundary),
            framed.len() as u64
        );
    }

    #[test]
    fn multipart_framing_empty_ranges_and_empty_content_type() {
        let boundary = multipart_boundary_from_seed([0xcd; 30]);
        let r1 = ByteRange {
            start: 0,
            length: 5,
        };
        let r2 = ByteRange {
            start: 7,
            length: 5,
        };

        assert_eq!(
            multipart_content_length(&[], "text/plain", 12, &boundary),
            0,
            "empty ranges must have zero content length"
        );

        let first = multipart_part_header(&boundary, "", r1, 12, 0);
        assert_eq!(
            first,
            format!("--{boundary}\r\nContent-Range: bytes 0-4/12\r\n\r\n")
        );

        let second = multipart_part_header(&boundary, "", r2, 12, 1);
        assert_eq!(
            second,
            format!("\r\n--{boundary}\r\nContent-Range: bytes 7-11/12\r\n\r\n")
        );

        let body = b"hello, world";
        let ranges = [r1, r2];
        let mut framed = Vec::new();
        for (idx, range) in ranges.iter().copied().enumerate() {
            framed.extend_from_slice(
                multipart_part_header(&boundary, "", range, body.len() as i64, idx).as_bytes(),
            );
            let start = range.start as usize;
            let end = start + range.length as usize;
            framed.extend_from_slice(&body[start..end]);
        }
        framed.extend_from_slice(multipart_closing_boundary(&boundary).as_bytes());
        assert_eq!(
            multipart_content_length(&ranges, "", body.len() as i64, &boundary),
            framed.len() as u64
        );
    }
}
