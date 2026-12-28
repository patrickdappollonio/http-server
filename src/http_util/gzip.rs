use std::io::{self, Write};

use flate2::Compression;
use flate2::write::GzEncoder;
use http::{Method, StatusCode};

/// Minimum response body length in bytes required before applying gzip compression.
pub const DEFAULT_GZIP_MIN_SIZE: usize = 1024;

const SKIP_PREFIXES: &[&str] = &["video/", "audio/", "image/jp"];
const SKIP_SUBSTRINGS: &[&str] = &[
    "compress", "zip", "snappy", "lzma", "xz", "zstd", "brotli", "stuffit",
];

fn parse_qvalue(raw: &str) -> Option<u16> {
    let trimmed = raw.trim_matches([' ', '\t']);
    if let Some(frac) = trimmed.strip_prefix("0.") {
        if frac.is_empty() || frac.len() > 3 || !frac.bytes().all(|b| b.is_ascii_digit()) {
            return None;
        }
        let mut value = 0u16;
        for &b in frac.as_bytes() {
            value = value * 10 + u16::from(b - b'0');
        }
        for _ in frac.len()..3 {
            value *= 10;
        }
        return Some(value);
    }
    if let Some(frac) = trimmed.strip_prefix("1.") {
        if frac.is_empty() || frac.len() > 3 || !frac.bytes().all(|b| b == b'0') {
            return None;
        }
        return Some(1000);
    }
    match trimmed {
        "0" => Some(0),
        "1" => Some(1000),
        _ => None,
    }
}

/// Reports whether an `Accept-Encoding` header permits gzip without wildcard matching.
#[must_use]
pub fn accepts_gzip(accept_encoding: Option<&str>) -> bool {
    let Some(header) = accept_encoding else {
        return false;
    };

    let mut saw_positive = false;
    let mut saw_zero = false;

    for item in header.split(',') {
        let mut parts = item.split(';');
        let coding = parts.next().unwrap_or("").trim_matches([' ', '\t']);
        if !coding.eq_ignore_ascii_case("gzip") {
            continue;
        }

        let mut quality: Option<u16> = None;
        let mut invalid_q = false;
        for param in parts {
            let Some((key, val)) = param.split_once('=') else {
                continue;
            };
            if key.trim_matches([' ', '\t']).eq_ignore_ascii_case("q") {
                if quality.is_some() {
                    invalid_q = true;
                    break;
                }
                match parse_qvalue(val) {
                    Some(q) => quality = Some(q),
                    None => {
                        invalid_q = true;
                        break;
                    }
                }
            }
        }

        if invalid_q {
            continue;
        }
        if quality.unwrap_or(1000) == 0 {
            saw_zero = true;
        } else {
            saw_positive = true;
        }
    }

    saw_positive && !saw_zero
}

/// Reports whether `content_type` is eligible for gzip compression under `gzhttp` skip rules.
#[must_use]
pub fn is_compressible_content_type(content_type: Option<&str>) -> bool {
    let Some(raw) = content_type else {
        return true;
    };
    let media_type = raw
        .split(';')
        .next()
        .unwrap_or(raw)
        .trim_matches([' ', '\t'])
        .to_ascii_lowercase();
    if media_type.is_empty() {
        return true;
    }

    !SKIP_PREFIXES.iter().any(|p| media_type.starts_with(p))
        && !SKIP_SUBSTRINGS.iter().any(|s| media_type.contains(s))
}

/// Reports whether a response with the given metadata should be gzip-compressed.
#[must_use]
pub fn should_gzip_response(
    method: &Method,
    status: StatusCode,
    content_type: Option<&str>,
    has_content_encoding: bool,
    has_content_range: bool,
    body_len: usize,
) -> bool {
    if method == Method::HEAD
        || status.is_informational()
        || matches!(
            status,
            StatusCode::NO_CONTENT | StatusCode::NOT_MODIFIED | StatusCode::PARTIAL_CONTENT
        )
        || has_content_encoding
        || has_content_range
        || body_len < DEFAULT_GZIP_MIN_SIZE
    {
        return false;
    }

    is_compressible_content_type(content_type)
}

/// Compresses `data` into a single deterministic gzip member with no trailing bytes.
///
/// # Errors
///
/// Returns an [`io::Error`] if the underlying encoder fails to write or finalize.
pub fn gzip_compress(data: &[u8]) -> io::Result<Vec<u8>> {
    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder.write_all(data)?;
    encoder.finish()
}

#[cfg(test)]
mod tests {
    use std::io::Read;

    use flate2::bufread::GzDecoder;

    use super::*;

    #[test]
    fn accepts_gzip_respects_quality_and_rejects_wildcard() {
        assert!(!accepts_gzip(None));
        assert!(!accepts_gzip(Some("")));
        assert!(!accepts_gzip(Some("deflate, br")));
        assert!(!accepts_gzip(Some("*")));
        assert!(!accepts_gzip(Some("*, deflate")));
        assert!(!accepts_gzip(Some("gzip;q=0")));
        assert!(!accepts_gzip(Some("gzip;q=0.000")));
        assert!(!accepts_gzip(Some("gzip;q=0.0, *;q=1")));
        assert!(!accepts_gzip(Some("gzip;q=invalid")));
        assert!(!accepts_gzip(Some("gzip;q=1.5")));
        assert!(!accepts_gzip(Some("gzip;q=-0.5")));
        assert!(!accepts_gzip(Some("x-gzip")));

        assert!(accepts_gzip(Some("gzip")));
        assert!(accepts_gzip(Some("GZIP")));
        assert!(accepts_gzip(Some("deflate, GZip; q=0.8, br")));
        assert!(accepts_gzip(Some("gzip;q=1.0")));
        assert!(accepts_gzip(Some("gzip;level=5;q=0.25")));
    }

    #[test]
    fn accepts_gzip_enforces_strict_qvalue_grammar_and_rejects_duplicate_q() {
        for valid in [
            "gzip;q=1",
            "gzip;q=1.0",
            "gzip;q=1.00",
            "gzip;q=1.000",
            "gzip;q=0.1",
            "gzip;q=0.01",
            "gzip;q=0.001",
            "gzip;q=0.999",
        ] {
            assert!(accepts_gzip(Some(valid)), "expected accept for {valid:?}");
        }

        for rejected in [
            "gzip;q=0.1234",
            "gzip;q=1.0000",
            "gzip;q=1.001",
            "gzip;q=1e-1",
            "gzip;q=1e-999",
            "gzip;q=.5",
            "gzip;q=1.",
            "gzip;q=0.",
            "gzip;q=00",
            "gzip;q=01",
            "gzip;q=0;q=1",
            "gzip;q=1;q=0",
            "gzip;q=1;q=1",
            "gzip;q=0;Q=1",
        ] {
            assert!(
                !accepts_gzip(Some(rejected)),
                "expected reject for {rejected:?}"
            );
        }

        // 1e-999 must be treated as invalid (ignored), not underflowed to q=0.
        assert!(
            accepts_gzip(Some("gzip;q=0.5, gzip;q=1e-999")),
            "malformed q=1e-999 must not act as q=0 override"
        );
    }

    #[test]
    fn compressible_content_types_match_gzhttp_skip_rules() {
        assert!(is_compressible_content_type(None));
        assert!(is_compressible_content_type(Some("")));
        assert!(is_compressible_content_type(Some(
            "text/html; charset=utf-8"
        )));
        assert!(is_compressible_content_type(Some("application/json")));
        assert!(is_compressible_content_type(Some("image/svg+xml")));
        assert!(is_compressible_content_type(Some("image/png")));

        for skipped in [
            "video/mp4",
            "VIDEO/webm",
            "audio/mpeg",
            "image/jpeg",
            "image/jp2",
            "application/x-compressed",
            "application/zip",
            "application/gzip",
            "application/x-snappy",
            "application/x-lzma",
            "application/x-xz",
            "application/zstd",
            "application/x-brotli",
            "application/x-stuffit",
        ] {
            assert!(
                !is_compressible_content_type(Some(skipped)),
                "expected skip for {skipped}"
            );
        }
    }

    #[test]
    fn should_gzip_response_enforces_method_status_headers_size_and_type() {
        assert!(should_gzip_response(
            &Method::GET,
            StatusCode::OK,
            Some("text/plain"),
            false,
            false,
            DEFAULT_GZIP_MIN_SIZE,
        ));
        assert!(!should_gzip_response(
            &Method::HEAD,
            StatusCode::OK,
            Some("text/plain"),
            false,
            false,
            DEFAULT_GZIP_MIN_SIZE,
        ));
        for status in [
            StatusCode::CONTINUE,
            StatusCode::SWITCHING_PROTOCOLS,
            StatusCode::NO_CONTENT,
            StatusCode::PARTIAL_CONTENT,
            StatusCode::NOT_MODIFIED,
        ] {
            assert!(
                !should_gzip_response(
                    &Method::GET,
                    status,
                    Some("text/plain"),
                    false,
                    false,
                    DEFAULT_GZIP_MIN_SIZE,
                ),
                "expected skip for status {status}"
            );
        }
        assert!(!should_gzip_response(
            &Method::GET,
            StatusCode::OK,
            Some("text/plain"),
            true,
            false,
            DEFAULT_GZIP_MIN_SIZE,
        ));
        assert!(!should_gzip_response(
            &Method::GET,
            StatusCode::OK,
            Some("text/plain"),
            false,
            true,
            DEFAULT_GZIP_MIN_SIZE,
        ));
        assert!(!should_gzip_response(
            &Method::GET,
            StatusCode::OK,
            Some("text/plain"),
            false,
            false,
            DEFAULT_GZIP_MIN_SIZE - 1,
        ));
        assert!(!should_gzip_response(
            &Method::GET,
            StatusCode::OK,
            Some("video/mp4"),
            false,
            false,
            DEFAULT_GZIP_MIN_SIZE * 4,
        ));
    }

    #[test]
    fn gzip_compress_produces_single_deterministic_member() {
        let input = "hello gzip world! ".repeat(100);
        let compressed_a = gzip_compress(input.as_bytes()).unwrap();
        let compressed_b = gzip_compress(input.as_bytes()).unwrap();
        assert_eq!(compressed_a, compressed_b);
        assert!(compressed_a.len() < input.len());

        let mut decoder = GzDecoder::new(&compressed_a[..]);
        let mut decoded = Vec::new();
        decoder.read_to_end(&mut decoded).unwrap();
        assert_eq!(decoded, input.as_bytes());

        // Single member ends exactly at the end of the compressed buffer (zero trailing bytes).
        assert!(
            decoder.get_ref().is_empty(),
            "unexpected trailing bytes: {}",
            decoder.get_ref().len()
        );
    }
}
