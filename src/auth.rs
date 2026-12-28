//! HTTP Basic authentication, HS256 JWT validation, and query redaction.

use std::borrow::Cow;
use std::cmp::Ordering;
use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fmt::Write as _;
use std::sync::OnceLock;

use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
};
use hmac_sha256::HMAC;
use percent_encoding::{percent_decode_str, percent_encode_byte};
use serde_json::{Map, Value};
use subtle::ConstantTimeEq;

const BASIC_SCHEME: &str = "Basic ";
const BEARER_SCHEME: &str = "Bearer";
const BEARER_PREFIX: &str = "Bearer ";
const HS256_ALG: &str = "HS256";
const REDACTED_VALUE: &str = "REDACTED";
/// Caps total token value bytes indexed per request to bound trie memory.
const MAX_TOKEN_SEARCH_BYTES: usize = 64 * 1024;
/// Caps total raw query bytes decoded while collecting candidate `token` params.
const MAX_TOKEN_QUERY_DECODE_BYTES: usize = MAX_TOKEN_SEARCH_BYTES * 3;
/// Caps JWT token length accepted by HS256 verification before base64/HMAC work.
const MAX_JWT_TOKEN_BYTES: usize = 64 * 1024;
/// Allows limited surrounding whitespace around a max-sized Bearer token.
const MAX_JWT_HEADER_BYTES: usize = MAX_JWT_TOKEN_BYTES + 1024;

/// Query parameter name that can carry a request's JWT token.
pub const TOKEN_PARAM: &str = "token";

/// Challenge value returned in `WWW-Authenticate` on Basic Auth failure.
pub const BASIC_AUTH_CHALLENGE: &str = "Basic realm=\"http-server\"";

/// HTTP 401 Unauthorized status code.
pub const HTTP_UNAUTHORIZED: u16 = 401;

/// Outcome of validating an HTTP Basic `Authorization` header.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BasicAuthResult {
    /// Credentials matched.
    Authorized,
    /// Credentials were missing, malformed, or did not match.
    Unauthorized {
        status_code: u16,
        www_authenticate: &'static str,
    },
}

impl BasicAuthResult {
    /// Reports whether authentication succeeded.
    #[must_use]
    pub fn is_authorized(&self) -> bool {
        matches!(self, Self::Authorized)
    }
}

/// Outcome of validating an HS256 JWT token.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum JwtResult {
    /// Token signature and applicable claims were valid.
    Authorized { log_message: Option<String> },
    /// Token was missing, malformed, improperly signed, or failed claim checks.
    Unauthorized {
        status_code: u16,
        warning: Option<String>,
    },
}

impl JwtResult {
    /// Reports whether authentication succeeded.
    #[must_use]
    pub fn is_authorized(&self) -> bool {
        matches!(self, Self::Authorized { .. })
    }
}

fn unauthorized_basic() -> BasicAuthResult {
    BasicAuthResult::Unauthorized {
        status_code: HTTP_UNAUTHORIZED,
        www_authenticate: BASIC_AUTH_CHALLENGE,
    }
}

fn unauthorized_jwt(warning: Option<String>) -> JwtResult {
    JwtResult::Unauthorized {
        status_code: HTTP_UNAUTHORIZED,
        warning,
    }
}

/// Validates an HTTP Basic `Authorization` header in constant time.
#[must_use]
pub fn check_basic_auth(
    auth_header: Option<&str>,
    username: &str,
    password: &str,
) -> BasicAuthResult {
    let Some(header) = auth_header else {
        return unauthorized_basic();
    };
    let Some(prefix) = header.get(..BASIC_SCHEME.len()) else {
        return unauthorized_basic();
    };
    if !prefix.eq_ignore_ascii_case(BASIC_SCHEME) {
        return unauthorized_basic();
    }

    let Ok(decoded_bytes) = STANDARD.decode(&header[BASIC_SCHEME.len()..]) else {
        return unauthorized_basic();
    };
    let Ok(decoded) = String::from_utf8(decoded_bytes) else {
        return unauthorized_basic();
    };
    let Some((given_user, given_pass)) = decoded.split_once(':') else {
        return unauthorized_basic();
    };

    // Bitwise `&` avoids short-circuiting so both credential checks execute.
    let user_ok = given_user.as_bytes().ct_eq(username.as_bytes());
    let pass_ok = given_pass.as_bytes().ct_eq(password.as_bytes());
    if bool::from(user_ok & pass_ok) {
        BasicAuthResult::Authorized
    } else {
        unauthorized_basic()
    }
}

#[derive(Debug, Clone, Copy)]
struct Span {
    start: usize,
    end: usize,
}

#[derive(Debug, Clone, Copy)]
struct TokenNode {
    byte: u8,
    child: u32,
    sibling: u32,
    fallback: u32,
    longest: u32,
}

/// JWT-shaped tokens extracted from a request's `Authorization` header and `token` query params.
///
/// Indexed token bytes are capped at 64 KiB; skipped candidates set [`Self::has_skipped_tokens`]
/// without decoding them.
#[derive(Debug, Clone, Default)]
pub struct RequestTokens {
    values: Vec<String>,
    has_skipped_tokens: bool,
    trie: OnceLock<Vec<TokenNode>>,
}

impl RequestTokens {
    /// Extracts bounded JWT-shaped tokens from `auth_header` (case-insensitive `Bearer` prefix)
    /// and raw query `token` parameters.
    #[must_use]
    pub fn from_request(auth_header: Option<&str>, raw_query: Option<&str>) -> Self {
        let mut tokens = Self::default();
        let mut used_bytes = 0usize;
        let mut seen = BTreeSet::new();

        if let Some(header) = auth_header {
            let trimmed = authorization_token_for_redaction(header).trim();
            if !trimmed.is_empty() {
                if trimmed.len() > MAX_TOKEN_SEARCH_BYTES {
                    tokens.has_skipped_tokens = true;
                } else if has_token_shape(trimmed) {
                    used_bytes += trimmed.len();
                    seen.insert(trimmed.to_owned());
                }
            }
        }

        if let Some(query) = raw_query {
            let mut decoded_bytes_remaining = MAX_TOKEN_QUERY_DECODE_BYTES;
            for pair in query.split('&') {
                if pair.is_empty() || !is_token_param(pair) {
                    continue;
                }
                let (_, raw_val) = pair.split_once('=').unwrap_or((pair, ""));
                if raw_val.is_empty() {
                    continue;
                }
                let search_remaining = MAX_TOKEN_SEARCH_BYTES.saturating_sub(used_bytes);
                if search_remaining == 0 || decoded_bytes_remaining == 0 {
                    tokens.has_skipped_tokens = true;
                    break;
                }
                if raw_val.len() > decoded_bytes_remaining
                    || raw_val.len() > search_remaining.saturating_mul(3)
                    || (!raw_val.contains('%') && raw_val.len() > search_remaining)
                {
                    tokens.has_skipped_tokens = true;
                    continue;
                }
                if !has_valid_percent_escapes(raw_val) {
                    continue;
                }
                decoded_bytes_remaining -= raw_val.len();
                let unescaped = go_query_unescape(raw_val);
                let trimmed = unescaped.trim();
                if trimmed.is_empty() {
                    continue;
                }
                if trimmed.len() > search_remaining {
                    tokens.has_skipped_tokens = true;
                    continue;
                }
                if seen.contains(trimmed) {
                    continue;
                }
                if has_token_shape(trimmed) {
                    used_bytes += trimmed.len();
                    seen.insert(trimmed.to_owned());
                }
            }
        }

        tokens.values = seen.into_iter().collect();
        tokens
    }

    /// Reports whether any candidate token exceeded the 64 KiB cap and was skipped.
    #[must_use]
    pub fn has_skipped_tokens(&self) -> bool {
        self.has_skipped_tokens
    }

    /// Reports whether no tokens were captured and none were skipped.
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.values.is_empty() && !self.has_skipped_tokens
    }

    /// Reports whether `text` contains any captured token, raw or percent-encoded.
    #[must_use]
    pub fn contains_token(&self, text: &str) -> bool {
        if self.values.is_empty() || text.is_empty() {
            return false;
        }
        let trie = self.trie();
        if trie_find_any(trie, text.as_bytes()) {
            return true;
        }
        let (decoded, _) = decode_fully(text.as_bytes());
        decoded != text.as_bytes() && trie_find_any(trie, &decoded)
    }

    pub(crate) fn with_raw_query(&self, raw_query: &str) -> Cow<'_, Self> {
        if raw_query.is_empty()
            || self.has_skipped_tokens
            || !raw_query.split('&').any(is_token_param)
        {
            return Cow::Borrowed(self);
        }
        let extra = Self::from_request(None, Some(raw_query));
        if !extra.has_skipped_tokens
            && extra
                .values
                .iter()
                .all(|v| self.values.binary_search(v).is_ok())
        {
            return Cow::Borrowed(self);
        }

        let mut used_bytes: usize = self.values.iter().map(String::len).sum();
        let mut seen: BTreeSet<String> = self.values.iter().cloned().collect();
        let mut has_skipped = self.has_skipped_tokens || extra.has_skipped_tokens;
        for value in extra.values {
            if seen.contains(&value) {
                continue;
            }
            if value.len() > MAX_TOKEN_SEARCH_BYTES.saturating_sub(used_bytes) {
                has_skipped = true;
                continue;
            }
            used_bytes += value.len();
            seen.insert(value);
        }
        Cow::Owned(Self {
            values: seen.into_iter().collect(),
            has_skipped_tokens: has_skipped,
            trie: OnceLock::new(),
        })
    }

    pub(crate) fn contains_browser_reassembled(&self, text: &str) -> bool {
        if self.has_skipped_tokens {
            return true;
        }
        if self.values.is_empty() || text.is_empty() {
            return false;
        }
        let trie = self.trie();
        if trie_find_any(trie, text.as_bytes()) {
            return true;
        }
        if !text
            .bytes()
            .any(|b| matches!(b, b'\t' | b'\n' | b'\r' | b'%' | b'+'))
        {
            return false;
        }
        let normalized = decode_and_strip_fully(text.as_bytes());
        trie_find_any(trie, &normalized)
    }

    /// Replaces occurrences of captured tokens (raw or percent-encoded) in `text` with `REDACTED`.
    #[must_use]
    pub fn hide_in(&self, text: &str) -> String {
        let spans = self.token_spans(text);
        replace_spans(text, &spans)
    }

    /// Redacts `token` query values and captured token copies in `raw_url` while keeping
    /// path and query handling separate and encoding `"` as `%22`.
    #[must_use]
    pub fn hide_url_in(&self, raw_url: &str) -> String {
        let (base, fragment) = match raw_url.split_once('#') {
            Some((b, f)) => (b, Some(f)),
            None => (raw_url, None),
        };
        let (path, query) = match base.split_once('?') {
            Some((p, q)) => (p, Some(q)),
            None => (base, None),
        };

        let mut out = self.hide_in(path);
        if let Some(q) = query {
            out.push('?');
            if self.has_skipped_tokens && !q.is_empty() {
                out.push_str(REDACTED_VALUE);
            } else {
                let mut spans = token_param_spans(q);
                spans.extend(self.token_spans(q));
                out.push_str(&replace_spans(q, &spans));
            }
        }
        if let Some(frag) = fragment {
            out.push('#');
            if self.has_skipped_tokens && !frag.is_empty() {
                out.push_str(REDACTED_VALUE);
            } else {
                out.push_str(&self.hide_in(frag));
            }
        }

        if out.contains('"') {
            out.replace('"', "%22")
        } else {
            out
        }
    }

    fn trie(&self) -> &[TokenNode] {
        self.trie.get_or_init(|| build_trie(&self.values))
    }

    fn token_spans(&self, text: &str) -> Vec<Span> {
        if self.values.is_empty() || text.is_empty() {
            return Vec::new();
        }
        let trie = self.trie();
        let mut spans = trie_find_spans(trie, text.as_bytes());
        let (decoded, positions) = decode_fully(text.as_bytes());
        if decoded != text.as_bytes() {
            for found in trie_find_spans(trie, &decoded) {
                spans.push(Span {
                    start: positions[found.start],
                    end: positions[found.end],
                });
            }
        }
        spans
    }
}

/// Reports whether `value` has the shape of a signed JWT: three non-empty unpadded
/// base64url segments whose header is a JSON object with a non-empty string `"alg"`.
#[must_use]
pub fn has_token_shape(value: &str) -> bool {
    let mut parts = value.split('.');
    let (Some(header_b64), Some(payload_b64), Some(sig_b64), None) =
        (parts.next(), parts.next(), parts.next(), parts.next())
    else {
        return false;
    };
    if !is_valid_base64url_no_pad(header_b64)
        || !is_valid_base64url_no_pad(payload_b64)
        || !is_valid_base64url_no_pad(sig_b64)
    {
        return false;
    }
    let Ok(header_bytes) = URL_SAFE_NO_PAD.decode(header_b64) else {
        return false;
    };
    let Ok(header) = serde_json::from_slice::<Value>(&header_bytes) else {
        return false;
    };
    header
        .as_object()
        .and_then(|obj| obj.get("alg"))
        .and_then(Value::as_str)
        .is_some_and(|alg| !alg.is_empty())
}

/// Reports whether a raw query `key=value` pair names the `token` parameter in any percent-encoding.
#[must_use]
pub fn is_token_param(pair: &str) -> bool {
    let (key, _) = pair.split_once('=').unwrap_or((pair, ""));
    if key.len() > TOKEN_PARAM.len() * 3 || !has_valid_percent_escapes(key) {
        return false;
    }
    if key == TOKEN_PARAM {
        return true;
    }
    if !key.contains('%') {
        return false;
    }
    go_query_unescape(key) == TOKEN_PARAM
}

/// Reports whether `raw_url` has any non-empty `token` query parameter in any percent-encoding.
#[must_use]
pub fn url_has_token_param(raw_url: &str) -> bool {
    let base = raw_url.split_once('#').map_or(raw_url, |(b, _)| b);
    let Some((_, query)) = base.split_once('?') else {
        return false;
    };
    !token_param_spans(query).is_empty()
}

fn authorization_token_for_redaction(header: &str) -> &str {
    let Some(scheme) = header.get(..BEARER_SCHEME.len()) else {
        return header;
    };
    if !scheme.eq_ignore_ascii_case(BEARER_SCHEME) {
        return header;
    }
    let rest = &header[BEARER_SCHEME.len()..];
    if rest.starts_with([' ', '\t']) {
        rest
    } else {
        header
    }
}

fn is_valid_base64url_no_pad(segment: &str) -> bool {
    let bytes = segment.as_bytes();
    if bytes.is_empty() || bytes.len() % 4 == 1 {
        return false;
    }
    if !bytes
        .iter()
        .all(|b| b.is_ascii_alphanumeric() || *b == b'-' || *b == b'_')
    {
        return false;
    }
    // Reject non-zero unused trailing bits to match unpadded base64url decoding.
    let last_val = base64url_value(bytes[bytes.len() - 1]);
    match bytes.len() % 4 {
        2 => (last_val & 0x0f) == 0,
        3 => (last_val & 0x03) == 0,
        _ => true,
    }
}

fn base64url_value(byte: u8) -> u8 {
    match byte {
        b'A'..=b'Z' => byte - b'A',
        b'a'..=b'z' => byte - b'a' + 26,
        b'0'..=b'9' => byte - b'0' + 52,
        b'-' => 62,
        b'_' => 63,
        _ => 0,
    }
}

fn token_param_spans(raw_query: &str) -> Vec<Span> {
    let mut spans = Vec::new();
    let mut start = 0usize;
    for pair in raw_query.split('&') {
        let end = start + pair.len();
        if let Some((_, value)) = pair.split_once('=')
            && !value.is_empty()
            && is_token_param(pair)
        {
            spans.push(Span {
                start: end - value.len(),
                end,
            });
        }
        start = end + 1;
    }
    spans
}

fn replace_spans(text: &str, spans: &[Span]) -> String {
    if spans.is_empty() {
        return text.to_owned();
    }
    let mut sorted = spans.to_vec();
    sorted.sort_unstable_by_key(|s| (s.start, s.end));
    let mut out = String::with_capacity(text.len());
    let mut shown = 0usize;
    for span in sorted {
        if span.start >= shown {
            out.push_str(&text[shown..span.start]);
            out.push_str(REDACTED_VALUE);
        }
        shown = shown.max(span.end);
    }
    out.push_str(&text[shown..]);
    out
}

fn decode_fully(input: &[u8]) -> (Vec<u8>, Vec<usize>) {
    let mut decoded = Vec::with_capacity(input.len());
    let mut positions = Vec::with_capacity(input.len() + 1);
    for (i, &raw) in input.iter().enumerate() {
        let byte = if raw == b'+' { b' ' } else { raw };
        decoded.push(byte);
        positions.push(i);
        // Re-check trailing bytes because a decoded byte can complete an outer escape.
        while decoded.len() >= 3 {
            let n = decoded.len() - 3;
            if decoded[n] != b'%' {
                break;
            }
            let (Some(hi), Some(lo)) = (hex_value(decoded[n + 1]), hex_value(decoded[n + 2]))
            else {
                break;
            };
            decoded.truncate(n);
            decoded.push((hi << 4) | lo);
            positions.truncate(n + 1);
        }
    }
    positions.push(input.len());
    (decoded, positions)
}

fn decode_and_strip_fully(input: &[u8]) -> Vec<u8> {
    let mut decoded = Vec::with_capacity(input.len());
    for &raw in input {
        let mut byte = if raw == b'+' { b' ' } else { raw };
        loop {
            if matches!(byte, b'\t' | b'\n' | b'\r') {
                break;
            }
            decoded.push(byte);
            if decoded.len() < 3 {
                break;
            }
            let n = decoded.len() - 3;
            if decoded[n] != b'%' {
                break;
            }
            let (Some(hi), Some(lo)) = (hex_value(decoded[n + 1]), hex_value(decoded[n + 2]))
            else {
                break;
            };
            decoded.truncate(n);
            byte = (hi << 4) | lo;
        }
    }
    decoded
}

fn hex_value(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

fn build_trie(values: &[String]) -> Vec<TokenNode> {
    let mut nodes = vec![TokenNode {
        byte: 0,
        child: 0,
        sibling: 0,
        fallback: 0,
        longest: 0,
    }];
    for token in values {
        let mut at = 0usize;
        for &b in token.as_bytes() {
            let next = trie_child(&nodes, at, b);
            if next == 0 {
                let new_idx = u32::try_from(nodes.len()).expect("token trie capped at 64 KiB");
                let sibling = nodes[at].child;
                nodes.push(TokenNode {
                    byte: b,
                    child: 0,
                    sibling,
                    fallback: 0,
                    longest: 0,
                });
                nodes[at].child = new_idx;
                at = new_idx as usize;
            } else {
                at = next;
            }
        }
        nodes[at].longest = u32::try_from(token.len()).expect("token length capped at 64 KiB");
    }

    let mut queue = VecDeque::new();
    queue.push_back(0usize);
    while let Some(at) = queue.pop_front() {
        let mut next = nodes[at].child as usize;
        while next != 0 {
            let ch = nodes[next].byte;
            let next_sibling = nodes[next].sibling as usize;
            if at != 0 {
                let parent_fallback = nodes[at].fallback as usize;
                let fb = trie_step(&nodes, parent_fallback, ch);
                nodes[next].fallback = u32::try_from(fb).expect("token trie capped at 64 KiB");
                let fb_longest = nodes[fb].longest;
                nodes[next].longest = nodes[next].longest.max(fb_longest);
            }
            queue.push_back(next);
            next = next_sibling;
        }
    }
    nodes
}

fn trie_child(nodes: &[TokenNode], at: usize, byte: u8) -> usize {
    let mut next = nodes[at].child as usize;
    while next != 0 {
        if nodes[next].byte == byte {
            return next;
        }
        next = nodes[next].sibling as usize;
    }
    0
}

fn trie_step(nodes: &[TokenNode], mut at: usize, byte: u8) -> usize {
    loop {
        let next = trie_child(nodes, at, byte);
        if next != 0 || at == 0 {
            return next;
        }
        at = nodes[at].fallback as usize;
    }
}

fn trie_find_any(nodes: &[TokenNode], text: &[u8]) -> bool {
    let mut at = 0usize;
    for &byte in text {
        at = trie_step(nodes, at, byte);
        if nodes[at].longest > 0 {
            return true;
        }
    }
    false
}

fn trie_find_spans(nodes: &[TokenNode], text: &[u8]) -> Vec<Span> {
    let mut spans = Vec::new();
    let mut at = 0usize;
    for (i, &byte) in text.iter().enumerate() {
        at = trie_step(nodes, at, byte);
        let len = nodes[at].longest as usize;
        if len > 0 {
            spans.push(Span {
                start: i + 1 - len,
                end: i + 1,
            });
        }
    }
    spans
}

fn format_quoted_log_url(
    url_path: &str,
    auth_header: Option<&str>,
    raw_query: Option<&str>,
) -> String {
    let tokens = RequestTokens::from_request(auth_header, raw_query);
    let hidden = tokens.hide_in(url_path).replace('"', "%22");
    sanitize_log_text(&hidden)
}

fn bounded_token_query_param(raw_query: &str) -> Option<Result<String, &'static str>> {
    for pair in raw_query.split('&') {
        if pair.is_empty() || !is_token_param(pair) {
            continue;
        }
        let (_, raw_val) = pair.split_once('=').unwrap_or((pair, ""));
        if raw_val.len() > MAX_TOKEN_QUERY_DECODE_BYTES
            || (!raw_val.contains('%') && raw_val.len() > MAX_JWT_TOKEN_BYTES)
        {
            return Some(Err("token is too large"));
        }
        return Some(Ok(go_query_unescape(raw_val)));
    }
    None
}

/// Validates an HS256 JWT from the `Authorization` header (with optional `Bearer ` prefix) or
/// the `token` query parameter; `url_path` is the decoded path only, with `raw_query` separate.
#[must_use]
pub fn validate_jwt_hs256(
    auth_header: Option<&str>,
    raw_query: Option<&str>,
    url_path: &str,
    signing_key: &str,
    validate_timed_jwt: bool,
    now_unix: i64,
) -> JwtResult {
    if auth_header.is_some_and(|h| h.len() > MAX_JWT_HEADER_BYTES) {
        let safe_url = format_quoted_log_url(url_path, auth_header, raw_query);
        return unauthorized_jwt(Some(format!(
            "error parsing token for URL \"{safe_url}\": token is too large"
        )));
    }
    let header_token = auth_header
        .map(|h| h.strip_prefix(BEARER_PREFIX).unwrap_or(h))
        .unwrap_or("");
    let query_token = if header_token.trim().is_empty() {
        match raw_query.and_then(bounded_token_query_param) {
            Some(Ok(val)) => val,
            Some(Err(err)) => {
                let safe_url = format_quoted_log_url(url_path, auth_header, raw_query);
                return unauthorized_jwt(Some(format!(
                    "error parsing token for URL \"{safe_url}\": {err}"
                )));
            }
            None => String::new(),
        }
    } else {
        String::new()
    };
    let token = first_non_empty([header_token, query_token.as_str()]);
    if token.is_empty() {
        return unauthorized_jwt(None);
    }
    if token.len() > MAX_JWT_TOKEN_BYTES {
        let safe_url = format_quoted_log_url(url_path, auth_header, raw_query);
        return unauthorized_jwt(Some(format!(
            "error parsing token for URL \"{safe_url}\": token is too large"
        )));
    }

    let claims = match parse_and_verify_hs256(token, signing_key, now_unix) {
        Ok(claims) => claims,
        Err(err) => {
            let safe_url = format_quoted_log_url(url_path, auth_header, raw_query);
            return unauthorized_jwt(Some(format!(
                "error parsing token for URL \"{safe_url}\": {err}"
            )));
        }
    };

    let safe_url = format_quoted_log_url(url_path, auth_header, raw_query);
    if validate_timed_jwt && let Some(warning) = validate_timed_claims(&claims, &safe_url, now_unix)
    {
        return unauthorized_jwt(Some(warning));
    }

    let log_message = build_auth_log_message(&claims, &safe_url);
    JwtResult::Authorized { log_message }
}

fn first_non_empty<'a>(candidates: impl IntoIterator<Item = &'a str>) -> &'a str {
    for candidate in candidates {
        let trimmed = candidate.trim();
        if !trimmed.is_empty() {
            return trimmed;
        }
    }
    ""
}

pub(crate) fn query_param(raw_query: &str, target: &str) -> Option<String> {
    for pair in raw_query.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (key, value) = pair.split_once('=').unwrap_or((pair, ""));
        if go_query_unescape(key) == target {
            return Some(go_query_unescape(value));
        }
    }
    None
}

fn verify_hs256_alg(header: &Value) -> Result<(), String> {
    let alg = header.get("alg");
    if alg.and_then(Value::as_str) == Some(HS256_ALG) {
        return Ok(());
    }
    let display = alg.map_or_else(|| "nil".to_owned(), ToString::to_string);
    Err(format!("unexpected signing method: {display}"))
}

fn parse_and_verify_hs256(
    token: &str,
    signing_key: &str,
    now_unix: i64,
) -> Result<Map<String, Value>, String> {
    let mut parts = token.split('.');
    let (Some(header_b64), Some(payload_b64), Some(sig_b64), None) =
        (parts.next(), parts.next(), parts.next(), parts.next())
    else {
        return Err("token is malformed: token contains an invalid number of segments".to_owned());
    };

    let header_bytes = URL_SAFE_NO_PAD
        .decode(header_b64)
        .map_err(|e| format!("token is malformed: could not base64 decode header: {e}"))?;
    let header: Value = serde_json::from_slice(&header_bytes)
        .map_err(|e| format!("token is malformed: could not JSON decode header: {e}"))?;
    if !header.is_object() {
        return Err("token is malformed: header is not a JSON object".to_owned());
    }
    verify_hs256_alg(&header)
        .map_err(|e| format!("token is unverifiable: error while executing keyfunc: {e}"))?;

    let sig_bytes = URL_SAFE_NO_PAD
        .decode(sig_b64)
        .map_err(|e| format!("token is malformed: could not base64 decode signature: {e}"))?;
    let signing_input = format!("{header_b64}.{payload_b64}");
    let expected_mac = HMAC::mac(signing_input.as_bytes(), signing_key.as_bytes());
    if !bool::from(sig_bytes.as_slice().ct_eq(&expected_mac)) {
        return Err("token signature is invalid: signature is invalid".to_owned());
    }

    let payload_bytes = URL_SAFE_NO_PAD
        .decode(payload_b64)
        .map_err(|e| format!("token is malformed: could not base64 decode claim: {e}"))?;
    let payload: Value = serde_json::from_slice(&payload_bytes)
        .map_err(|e| format!("token is malformed: could not JSON decode claim: {e}"))?;
    let Value::Object(claims) = payload else {
        return Err("token is malformed: claims payload is not a JSON object".to_owned());
    };

    if let Some(exp) = claims.get("exp") {
        let ord = compare_numeric_date(exp)
            .map_err(|e| format!("token has invalid claims: invalid type for claim: exp: {e}"))?(
            now_unix,
        );
        if matches!(ord, Ordering::Less | Ordering::Equal) {
            return Err("token has invalid claims: token is expired".to_owned());
        }
    }
    if let Some(nbf) = claims.get("nbf") {
        let ord = compare_numeric_date(nbf)
            .map_err(|e| format!("token has invalid claims: invalid type for claim: nbf: {e}"))?(
            now_unix,
        );
        if matches!(ord, Ordering::Greater) {
            return Err("token has invalid claims: token is not valid yet".to_owned());
        }
    }

    Ok(claims)
}

fn compare_numeric_date(val: &Value) -> Result<impl FnOnce(i64) -> Ordering, &'static str> {
    let Some(num) = val.as_number() else {
        return Err("claim is not a numeric date");
    };
    let int_val = num.as_i64();
    let over_i64_max = int_val.is_none() && num.as_u64().is_some();
    let float_val = if int_val.is_none() && !over_i64_max {
        let f = num.as_f64().ok_or("claim is not a finite numeric date")?;
        if !f.is_finite() {
            return Err("claim is not a finite numeric date");
        }
        Some(f)
    } else {
        None
    };

    Ok(move |now_unix: i64| {
        if let Some(i) = int_val {
            i.cmp(&now_unix)
        } else if over_i64_max {
            Ordering::Greater
        } else if let Some(f) = float_val {
            let now = now_unix as f64;
            if f < now {
                Ordering::Less
            } else if f > now {
                Ordering::Greater
            } else {
                Ordering::Equal
            }
        } else {
            Ordering::Equal
        }
    })
}

fn is_zero_numeric_date(val: &Value) -> bool {
    val.as_i64() == Some(0) || val.as_u64() == Some(0) || val.as_f64() == Some(0.0)
}

fn validate_timed_claims(
    claims: &Map<String, Value>,
    safe_url: &str,
    now_unix: i64,
) -> Option<String> {
    if !claims.contains_key("exp") {
        return Some(format!(
            "JWT token validation failed: missing 'exp' claim for url: {safe_url}"
        ));
    }

    let Some(iat) = claims.get("iat") else {
        return Some(format!(
            "JWT token validation failed: missing 'iat' claim for url: {safe_url}"
        ));
    };
    let cmp = match compare_numeric_date(iat) {
        Ok(cmp) => cmp,
        Err(err) => {
            return Some(format!(
                "JWT token validation failed: invalid 'iat' claim value for url: {safe_url}: {err}"
            ));
        }
    };
    if is_zero_numeric_date(iat) {
        return Some(format!(
            "JWT token validation failed: zero 'iat' claim for url: {safe_url}"
        ));
    }
    if matches!(cmp(now_unix), Ordering::Greater) {
        return Some(format!(
            "JWT token validation failed: token issued in the future for url: {safe_url}"
        ));
    }

    None
}

fn is_invisible_log_char(ch: char) -> bool {
    ch.is_control()
        || matches!(
            u32::from(ch),
            0x00AD
                | 0x034F
                | 0x0600..=0x0605
                | 0x061C
                | 0x06DD
                | 0x070F
                | 0x0890..=0x0891
                | 0x08E2
                | 0x115F..=0x1160
                | 0x17B4..=0x17B5
                | 0x180B..=0x180F
                | 0x200B..=0x200F
                | 0x2028..=0x202E
                | 0x2060..=0x206F
                | 0x3164
                | 0xE000..=0xF8FF
                | 0xFE00..=0xFE0F
                | 0xFEFF
                | 0xFFA0
                | 0xFFF0..=0xFFFB
                | 0x110BD
                | 0x110CD
                | 0x13430..=0x1343F
                | 0x1BCA0..=0x1BCA3
                | 0x1D173..=0x1D17A
                | 0xE0000..=0xE0FFF
                | 0xF0000..=0xFFFFD
                | 0x100000..=0x10FFFD
        )
}

/// Escapes control, invisible, default-ignorable, and variation-selector codepoints
/// and invalid UTF-8 bytes without double-escaping existing backslashes.
#[must_use]
pub fn sanitize_log_bytes(input: &[u8]) -> String {
    let mut out = String::with_capacity(input.len());
    for chunk in input.utf8_chunks() {
        for ch in chunk.valid().chars() {
            match ch {
                '\r' => out.push_str("\\r"),
                '\n' => out.push_str("\\n"),
                '\t' => out.push_str("\\t"),
                c if is_invisible_log_char(c) => {
                    let code = u32::from(c);
                    if code <= 0xff {
                        let _ = write!(out, "\\x{code:02x}");
                    } else {
                        let _ = write!(out, "\\u{{{code:x}}}");
                    }
                }
                c => out.push(c),
            }
        }
        for &byte in chunk.invalid() {
            let _ = write!(out, "\\x{byte:02x}");
        }
    }
    out
}

pub(crate) fn sanitize_log_text(input: &str) -> String {
    sanitize_log_bytes(input.as_bytes())
}

fn build_auth_log_message(claims: &Map<String, Value>, safe_url: &str) -> Option<String> {
    let sub = claims.get("sub").filter(|v| !v.is_null())?;
    let user = format_claim_value(sub);
    let mut msg = format!("JWT auth passed for url \"{safe_url}\": user: {user:?}");
    if let Some(iss) = claims.get("iss").filter(|v| !v.is_null()) {
        let issuer = format_claim_value(iss);
        msg.push_str(&format!(" (issuer: {issuer:?})"));
    }
    Some(msg)
}

fn format_claim_value(val: &Value) -> String {
    match val {
        Value::String(s) => s.clone(),
        other => other.to_string(),
    }
}

/// Redacts matching query keys to `REDACTED` and returns keys sorted like Go `url.Values.Encode`.
#[must_use]
pub fn redact_query_params(raw_query: &str, redacted_keys: &[&str]) -> String {
    let mut values: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for pair in raw_query.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (key, val) = pair.split_once('=').unwrap_or((pair, ""));
        values
            .entry(go_query_unescape(key))
            .or_default()
            .push(go_query_unescape(val));
    }
    if values.is_empty() {
        return String::new();
    }

    for &key in redacted_keys {
        if let Some(entry) = values.get_mut(key) {
            entry.clear();
            entry.push(REDACTED_VALUE.to_owned());
        }
    }

    let mut parts = Vec::new();
    for (key, vals) in &values {
        let encoded_key = go_query_escape(key);
        for val in vals {
            parts.push(format!("{encoded_key}={}", go_query_escape(val)));
        }
    }
    parts.join("&")
}

pub(crate) fn has_valid_percent_escapes(input: &str) -> bool {
    let bytes = input.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            let Some(&hi) = bytes.get(i + 1) else {
                return false;
            };
            let Some(&lo) = bytes.get(i + 2) else {
                return false;
            };
            if !hi.is_ascii_hexdigit() || !lo.is_ascii_hexdigit() {
                return false;
            }
            i += 3;
        } else {
            i += 1;
        }
    }
    true
}

pub(crate) fn go_query_unescape(input: &str) -> String {
    if !has_valid_percent_escapes(input) {
        return input.to_owned();
    }
    let plus_as_space = input.replace('+', " ");
    percent_decode_str(&plus_as_space)
        .decode_utf8_lossy()
        .into_owned()
}

pub(crate) fn go_query_escape(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for &b in input.as_bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(char::from(b));
            }
            b' ' => out.push('+'),
            _ => out.push_str(percent_encode_byte(b)),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use base64::{
        Engine,
        engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD},
    };
    use hmac_sha256::HMAC;
    use serde_json::{Value, json};

    use super::*;

    const NOW: i64 = 1_700_000_000;

    fn sign_jwt_with_alg(alg: &str, claims: &Value, key: &str) -> String {
        let header = json!({ "alg": alg, "typ": "JWT" });
        let header_b64 = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&header).unwrap());
        let payload_b64 = URL_SAFE_NO_PAD.encode(serde_json::to_vec(claims).unwrap());
        let signing_input = format!("{header_b64}.{payload_b64}");
        let sig = HMAC::mac(signing_input.as_bytes(), key.as_bytes());
        let sig_b64 = URL_SAFE_NO_PAD.encode(sig);
        format!("{signing_input}.{sig_b64}")
    }

    fn sign_hs256(claims: &Value, key: &str) -> String {
        sign_jwt_with_alg("HS256", claims, key)
    }

    fn basic_header(scheme: &str, creds: &str) -> String {
        format!("{scheme} {}", STANDARD.encode(creds.as_bytes()))
    }

    #[test]
    fn jwt_first_non_empty_matches_go() {
        let cases: &[(&[&str], &str)] = &[
            (&["   ", "\tfoo", "bar"], "foo"),
            (&["", "  ", ""], ""),
            (&["first", "second"], "first"),
        ];
        for (input, want) in cases {
            assert_eq!(
                first_non_empty(input.iter().copied()),
                *want,
                "input {input:?}"
            );
        }
    }

    #[test]
    fn jwt_sign_method_valid_hs256_matches_go() {
        let header = json!({ "alg": "HS256" });
        assert!(verify_hs256_alg(&header).is_ok());
    }

    #[test]
    fn jwt_sign_method_invalid_method_matches_go() {
        for alg in ["RS256", "HS384", "HS512", "none", "hs256"] {
            let header = json!({ "alg": alg });
            let err = verify_hs256_alg(&header).unwrap_err();
            assert!(
                err.contains("unexpected signing method"),
                "alg {alg}: got {err:?}"
            );
        }
        let missing = json!({});
        assert!(
            verify_hs256_alg(&missing)
                .unwrap_err()
                .contains("unexpected signing method")
        );
    }

    #[test]
    fn jwt_no_token_matches_go() {
        let got = validate_jwt_hs256(None, None, "/foo", "secret", false, NOW);
        assert_eq!(
            got,
            JwtResult::Unauthorized {
                status_code: 401,
                warning: None,
            }
        );

        let blank_query = validate_jwt_hs256(
            Some("Bearer   "),
            Some("token=  "),
            "/foo",
            "secret",
            false,
            NOW,
        );
        assert_eq!(
            blank_query,
            JwtResult::Unauthorized {
                status_code: 401,
                warning: None,
            }
        );
    }

    #[test]
    fn jwt_bad_signature_matches_go() {
        let token = sign_hs256(&json!({ "sub": "alice" }), "wrong");
        let auth = format!("Bearer {token}");
        let got = validate_jwt_hs256(Some(&auth), None, "/secure", "secret", false, NOW);
        match got {
            JwtResult::Unauthorized {
                status_code,
                warning,
            } => {
                assert_eq!(status_code, 401);
                let warn = warning.expect("expected warning on bad signature");
                assert!(warn.contains("/secure"), "warn: {warn}");
            }
            JwtResult::Authorized { .. } => panic!("expected unauthorized"),
        }
    }

    #[test]
    fn jwt_valid_token_no_timing_matches_go() {
        let token = sign_hs256(&json!({ "sub": "bob", "iss": "issuer" }), "secret");
        let auth = format!("Bearer {token}");
        let got = validate_jwt_hs256(Some(&auth), None, "/home", "secret", false, NOW);
        assert_eq!(
            got,
            JwtResult::Authorized {
                log_message: Some(
                    "JWT auth passed for url \"/home\": user: \"bob\" (issuer: \"issuer\")"
                        .to_owned()
                ),
            }
        );
    }

    #[test]
    fn jwt_expired_token_with_timing_matches_go() {
        let token = sign_hs256(
            &json!({
                "sub": "carol",
                "exp": NOW - 3600,
                "iat": NOW - 7200,
            }),
            "secret",
        );
        let auth = format!("Bearer {token}");
        let got = validate_jwt_hs256(Some(&auth), None, "/timed", "secret", true, NOW);
        match got {
            JwtResult::Unauthorized {
                status_code,
                warning,
            } => {
                assert_eq!(status_code, 401);
                let warn = warning.expect("expected warning for expired token");
                assert!(
                    warn.contains("token has invalid claims"),
                    "expected expired claims warning, got {warn:?}"
                );
            }
            JwtResult::Authorized { .. } => panic!("expected unauthorized"),
        }
    }

    #[test]
    fn jwt_sub_without_iss_and_without_sub_logging() {
        let sub_only = sign_hs256(&json!({ "sub": "dana" }), "secret");
        assert_eq!(
            validate_jwt_hs256(
                Some(&format!("Bearer {sub_only}")),
                None,
                "/p",
                "secret",
                false,
                NOW
            ),
            JwtResult::Authorized {
                log_message: Some("JWT auth passed for url \"/p\": user: \"dana\"".to_owned()),
            }
        );

        let no_sub = sign_hs256(&json!({ "iss": "issuer-only" }), "secret");
        assert_eq!(
            validate_jwt_hs256(
                Some(&format!("Bearer {no_sub}")),
                None,
                "/p",
                "secret",
                false,
                NOW
            ),
            JwtResult::Authorized { log_message: None }
        );
    }

    #[test]
    fn jwt_authorization_header_precedence_and_raw_token_match_go() {
        let valid = sign_hs256(&json!({ "sub": "eve" }), "secret");
        let query = format!("foo=1&token={valid}");

        // Raw JWT without "Bearer " prefix succeeds (matches Go strings.TrimPrefix).
        assert!(validate_jwt_hs256(Some(&valid), None, "/", "secret", false, NOW).is_authorized());

        // Case-sensitive "Bearer " prefix: lowercase "bearer " is not stripped and fails.
        let lower_bearer = format!("bearer {valid}");
        assert!(matches!(
            validate_jwt_hs256(Some(&lower_bearer), None, "/", "secret", false, NOW),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(_)
            }
        ));

        // Non-empty Authorization headers take precedence over ?token= and fail with 401.
        assert!(matches!(
            validate_jwt_hs256(
                Some("Basic dXNlcjpwYXNz"),
                Some(&query),
                "/",
                "secret",
                false,
                NOW
            ),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(_)
            }
        ));
        assert!(matches!(
            validate_jwt_hs256(Some(&lower_bearer), Some(&query), "/", "secret", false, NOW),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(_)
            }
        ));

        // Empty or whitespace-only header (including "Bearer   ") falls back to ?token=.
        assert!(
            validate_jwt_hs256(Some("Bearer   "), Some(&query), "/", "secret", false, NOW)
                .is_authorized()
        );
        assert!(
            validate_jwt_hs256(Some("   "), Some(&query), "/", "secret", false, NOW)
                .is_authorized()
        );

        let encoded_key_query = format!("%74oken={valid}");
        assert!(
            validate_jwt_hs256(None, Some(&encoded_key_query), "/", "secret", false, NOW)
                .is_authorized()
        );

        let padded_bearer = format!("Bearer   {valid}  ");
        assert!(
            validate_jwt_hs256(Some(&padded_bearer), None, "/", "secret", false, NOW)
                .is_authorized()
        );

        assert!(matches!(
            validate_jwt_hs256(
                Some("Bearer invalid.token.value"),
                Some(&query),
                "/",
                "secret",
                false,
                NOW
            ),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(_)
            }
        ));

        let empty_first_query = format!("token=&token={valid}");
        assert_eq!(
            validate_jwt_hs256(None, Some(&empty_first_query), "/", "secret", false, NOW),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: None,
            }
        );
    }

    #[test]
    fn jwt_rejects_malformed_and_disallowed_algorithms() {
        for bad_token in ["onlyone", "two.parts", "a.b.c.d", "!!!.!!!.!!!"] {
            let auth = format!("Bearer {bad_token}");
            assert!(
                matches!(
                    validate_jwt_hs256(Some(&auth), None, "/x", "secret", false, NOW),
                    JwtResult::Unauthorized {
                        status_code: 401,
                        warning: Some(_)
                    }
                ),
                "bad token {bad_token:?}"
            );
        }

        for alg in ["none", "HS384", "RS256"] {
            let tok = sign_jwt_with_alg(alg, &json!({ "sub": "x" }), "secret");
            let auth = format!("Bearer {tok}");
            assert!(
                matches!(
                    validate_jwt_hs256(Some(&auth), None, "/x", "secret", false, NOW),
                    JwtResult::Unauthorized {
                        status_code: 401,
                        warning: Some(_)
                    }
                ),
                "alg {alg:?}"
            );
        }

        let header_b64 = URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256","typ":"JWT"}"#);
        let payload_b64 = URL_SAFE_NO_PAD.encode(br#"["not","an","object"]"#);
        let input = format!("{header_b64}.{payload_b64}");
        let sig_b64 = URL_SAFE_NO_PAD.encode(HMAC::mac(input.as_bytes(), b"secret"));
        let non_object = format!("Bearer {input}.{sig_b64}");
        assert!(matches!(
            validate_jwt_hs256(Some(&non_object), None, "/x", "secret", false, NOW),
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(_)
            }
        ));
    }

    #[test]
    fn jwt_validates_exp_and_nbf_whenever_present() {
        let exp_zero = sign_hs256(&json!({ "exp": 0 }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {exp_zero}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let exp_exact_now = sign_hs256(&json!({ "exp": NOW }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {exp_exact_now}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let exp_frac_past = sign_hs256(&json!({ "exp": NOW as f64 - 0.5 }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {exp_frac_past}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let exp_frac_future = sign_hs256(&json!({ "exp": NOW as f64 + 0.5 }), "secret");
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {exp_frac_future}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let exp_bad_type = sign_hs256(&json!({ "exp": "tomorrow" }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {exp_bad_type}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let exp_null = sign_hs256(&json!({ "exp": null, "iat": NOW - 10 }), "secret");
        for timed in [false, true] {
            assert!(
                matches!(
                    validate_jwt_hs256(
                        Some(&format!("Bearer {exp_null}")),
                        None,
                        "/",
                        "secret",
                        timed,
                        NOW
                    ),
                    JwtResult::Unauthorized {
                        status_code: 401,
                        warning: Some(_)
                    }
                ),
                "exp: null with timed={timed}"
            );
        }

        let nbf_future = sign_hs256(&json!({ "nbf": NOW + 1 }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {nbf_future}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let nbf_frac_future = sign_hs256(&json!({ "nbf": NOW as f64 + 0.5 }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {nbf_frac_future}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let nbf_frac_past = sign_hs256(&json!({ "nbf": NOW as f64 - 0.5 }), "secret");
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {nbf_frac_past}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let nbf_exact_now = sign_hs256(&json!({ "nbf": NOW }), "secret");
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {nbf_exact_now}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let nbf_bad_type = sign_hs256(&json!({ "nbf": true }), "secret");
        assert!(
            !validate_jwt_hs256(
                Some(&format!("Bearer {nbf_bad_type}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );
    }

    #[test]
    fn jwt_timed_mode_requires_exp_and_valid_iat() {
        let missing_exp = sign_hs256(&json!({ "iat": NOW - 10 }), "secret");
        match validate_jwt_hs256(
            Some(&format!("Bearer {missing_exp}")),
            None,
            "/t",
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(w), ..
            } => {
                assert!(w.contains("missing 'exp' claim"), "warn: {w}");
            }
            other => panic!("unexpected: {other:?}"),
        }

        let missing_iat = sign_hs256(&json!({ "exp": NOW + 10 }), "secret");
        match validate_jwt_hs256(
            Some(&format!("Bearer {missing_iat}")),
            None,
            "/t",
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(w), ..
            } => {
                assert!(w.contains("missing 'iat' claim"), "warn: {w}");
            }
            other => panic!("unexpected: {other:?}"),
        }

        let future_iat = sign_hs256(&json!({ "exp": NOW + 100, "iat": NOW + 1 }), "secret");
        match validate_jwt_hs256(
            Some(&format!("Bearer {future_iat}")),
            None,
            "/t",
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(w), ..
            } => {
                assert!(w.contains("issued in the future"), "warn: {w}");
            }
            other => panic!("unexpected: {other:?}"),
        }

        let bad_iat = sign_hs256(&json!({ "exp": NOW + 100, "iat": "nope" }), "secret");
        match validate_jwt_hs256(
            Some(&format!("Bearer {bad_iat}")),
            None,
            "/t",
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(w), ..
            } => {
                assert!(w.contains("invalid 'iat' claim"), "warn: {w}");
            }
            other => panic!("unexpected: {other:?}"),
        }

        let valid_timed = sign_hs256(
            &json!({ "exp": NOW + 100, "iat": NOW, "sub": "u" }),
            "secret",
        );
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {valid_timed}")),
                None,
                "/t",
                "secret",
                true,
                NOW
            )
            .is_authorized()
        );

        let iat_frac_future = sign_hs256(
            &json!({ "exp": NOW + 100, "iat": NOW as f64 + 0.5 }),
            "secret",
        );
        match validate_jwt_hs256(
            Some(&format!("Bearer {iat_frac_future}")),
            None,
            "/t",
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(w), ..
            } => {
                assert!(w.contains("issued in the future"), "warn: {w}");
            }
            other => panic!("unexpected: {other:?}"),
        }

        let iat_frac_past = sign_hs256(
            &json!({ "exp": NOW + 100, "iat": NOW as f64 - 0.5 }),
            "secret",
        );
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {iat_frac_past}")),
                None,
                "/t",
                "secret",
                true,
                NOW
            )
            .is_authorized()
        );
    }

    #[test]
    fn basic_auth_edge_cases() {
        assert_eq!(
            check_basic_auth(
                Some(&basic_header("Basic", "alice:p@ss:word")),
                "alice",
                "p@ss:word"
            ),
            BasicAuthResult::Authorized
        );
        assert_eq!(
            check_basic_auth(
                Some(&basic_header("bAsIc", "alice:secret")),
                "alice",
                "secret"
            ),
            BasicAuthResult::Authorized
        );
        assert_eq!(
            check_basic_auth(
                Some(&basic_header("BASIC", "alice:secret")),
                "alice",
                "secret"
            ),
            BasicAuthResult::Authorized
        );

        let expected_err = BasicAuthResult::Unauthorized {
            status_code: 401,
            www_authenticate: "Basic realm=\"http-server\"",
        };
        assert_eq!(check_basic_auth(None, "alice", "secret"), expected_err);
        assert_eq!(
            check_basic_auth(Some("Bearer xyz"), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some("Basic not-valid-base64!!!"), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", "nocolon")), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(
                Some(&basic_header("Basic", "alice:wrong")),
                "alice",
                "secret"
            ),
            expected_err
        );
        assert_eq!(
            check_basic_auth(
                Some(&basic_header("Basic", "bob:secret")),
                "alice",
                "secret"
            ),
            expected_err
        );
        assert_eq!(
            check_basic_auth(
                Some(&format!("Basic {}", STANDARD.encode(b"\xff\xfe"))),
                "alice",
                "secret"
            ),
            expected_err
        );
        assert_eq!(
            check_basic_auth(
                Some(&format!(
                    "Basic {}",
                    STANDARD.encode("alice:secret1").trim_end_matches('=')
                )),
                "alice",
                "secret1"
            ),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some("Basic"), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(
                Some(&format!("Basic{}", STANDARD.encode("alice:secret"))),
                "alice",
                "secret"
            ),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some("Basic "), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", ":")), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", ":")), "", ""),
            BasicAuthResult::Authorized
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", "alice:")), "alice", ""),
            BasicAuthResult::Authorized
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", "alice:")), "alice", "secret"),
            expected_err
        );
        assert_eq!(
            check_basic_auth(Some(&basic_header("Basic", ":secret")), "", "secret"),
            BasicAuthResult::Authorized
        );
    }

    #[test]
    fn redact_query_params_matches_go_log_request() {
        assert_eq!(redact_query_params("", &["token"]), "");
        assert_eq!(redact_query_params("&&&", &["token"]), "");
        assert_eq!(
            redact_query_params("z=last&token=secret&a=first", &["token"]),
            "a=first&token=REDACTED&z=last"
        );
        assert_eq!(
            redact_query_params("token=one&token=two&foo=bar", &["token"]),
            "foo=bar&token=REDACTED"
        );
        assert_eq!(
            redact_query_params("%74oken=secret&foo=bar%20baz&tilde=~&star=*", &["token"]),
            "foo=bar+baz&star=%2A&tilde=~&token=REDACTED"
        );
        assert_eq!(
            redact_query_params("name&foo=bar", &["token"]),
            "foo=bar&name="
        );
    }

    #[test]
    fn jwt_warnings_escape_control_chars_and_newlines() {
        let evil_path = "/ok\r\n[INFO] forged\x1b[31m\x07\u{0085}end";
        let missing_exp = sign_hs256(&json!({ "iat": NOW - 10 }), "secret");
        let missing_iat = sign_hs256(&json!({ "exp": NOW + 10 }), "secret");
        let bad_iat = sign_hs256(&json!({ "exp": NOW + 100, "iat": "nope" }), "secret");
        let future_iat = sign_hs256(&json!({ "exp": NOW + 100, "iat": NOW + 1 }), "secret");

        for token in [missing_exp, missing_iat, bad_iat, future_iat] {
            match validate_jwt_hs256(
                Some(&format!("Bearer {token}")),
                None,
                evil_path,
                "secret",
                true,
                NOW,
            ) {
                JwtResult::Unauthorized {
                    warning: Some(warn),
                    ..
                } => {
                    assert!(
                        !warn.chars().any(char::is_control),
                        "warning leaked control characters: {warn:?}"
                    );
                    assert!(
                        warn.contains("\\r\\n"),
                        "warning should escape CRLF: {warn:?}"
                    );
                    assert!(
                        warn.contains("\\x1b"),
                        "warning should escape ESC: {warn:?}"
                    );
                }
                other => panic!("expected unauthorized with warning, got {other:?}"),
            }
        }
    }

    #[test]
    fn has_token_shape_validates_three_non_empty_base64url_segments_and_alg() {
        let valid = sign_hs256(&json!({ "sub": "alice" }), "secret");
        assert!(has_token_shape(&valid));
        assert!(has_token_shape(&sign_jwt_with_alg(
            "RS256",
            &json!({}),
            "k"
        )));

        let no_alg = format!(
            "{}.{}.{}",
            URL_SAFE_NO_PAD.encode(br#"{"typ":"JWT"}"#),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let empty_alg = format!(
            "{}.{}.{}",
            URL_SAFE_NO_PAD.encode(br#"{"alg":""}"#),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let non_json = format!(
            "{}.{}.{}",
            URL_SAFE_NO_PAD.encode(b"not-json"),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let non_canonical = format!(
            "{}.ab.{}",
            URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256"}"#),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let hdr_only = URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256"}"#);
        let empty_payload = format!("{hdr_only}..{}", URL_SAFE_NO_PAD.encode(b"sig"));
        let empty_sig = format!("{hdr_only}.{}.", URL_SAFE_NO_PAD.encode(b"{}"));
        let padded_hdr = format!(
            "{}==.{}.{}",
            URL_SAFE_NO_PAD.encode(br#"{"alg":"A"}"#),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let padded_payload = format!("{hdr_only}.e30=.{}", URL_SAFE_NO_PAD.encode(b"sig"));
        let padded_sig = format!("{hdr_only}.{}.YQ==", URL_SAFE_NO_PAD.encode(b"{}"));
        let array_hdr = format!(
            "{}.{}.{}",
            URL_SAFE_NO_PAD.encode(b"[]"),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );
        let non_string_alg = format!(
            "{}.{}.{}",
            URL_SAFE_NO_PAD.encode(br#"{"alg":123}"#),
            URL_SAFE_NO_PAD.encode(b"{}"),
            URL_SAFE_NO_PAD.encode(b"sig")
        );

        for invalid in [
            "",
            "onlyone",
            "two.parts",
            "a.b.c.d",
            "foo.bar.baz",
            "!!!.!!!.!!!",
            &no_alg,
            &empty_alg,
            &non_json,
            &non_canonical,
            &empty_payload,
            &empty_sig,
            &padded_hdr,
            &padded_payload,
            &padded_sig,
            &array_hdr,
            &non_string_alg,
        ] {
            assert!(!has_token_shape(invalid), "expected false for {invalid:?}");
        }
    }

    #[test]
    fn is_token_param_and_url_has_token_param_match_percent_encodings() {
        for yes in [
            "token=abc",
            "token=",
            "token",
            "%74oken=abc",
            "%74%6f%6b%65%6e=abc",
        ] {
            assert!(is_token_param(yes), "expected token param for {yes:?}");
        }
        let giant_key = format!("{}=val", "t".repeat(100));
        for no in [
            "",
            "tok=abc",
            "TOKEN=abc",
            "%2574oken=abc",
            "%ZZoken=abc",
            "t+oken=abc",
            &giant_key,
        ] {
            assert!(!is_token_param(no), "expected non-token param for {no:?}");
        }

        assert!(url_has_token_param("/a?foo=1&token=abc"));
        assert!(url_has_token_param("/a?%74oken=abc"));
        assert!(!url_has_token_param("/a?token="));
        assert!(!url_has_token_param("/a?token"));
        assert!(!url_has_token_param("/a#?token=abc"));
    }

    #[test]
    fn request_tokens_hides_copies_quotes_and_respects_case_insensitive_bearer() {
        let jwt = sign_hs256(&json!({ "sub": "alice" }), "secret");
        let jwt_b = sign_hs256(&json!({ "sub": "bob" }), "secret");

        let tokens = RequestTokens::from_request(
            Some(&format!("bEaReR {jwt}")),
            Some(&format!("%74oken={jwt_b}")),
        );
        assert!(!tokens.has_skipped_tokens());
        assert!(!tokens.is_empty());
        assert!(tokens.contains_token(&jwt));
        assert!(tokens.contains_token(&jwt_b));

        let tab_tokens = RequestTokens::from_request(Some(&format!("Bearer\t{jwt}")), None);
        assert!(tab_tokens.contains_token(&jwt));

        // Header auth validation itself stays case-sensitive on "Bearer ".
        assert!(
            !validate_jwt_hs256(
                Some(&format!("bEaReR {jwt}")),
                None,
                "/",
                "secret",
                false,
                NOW
            )
            .is_authorized()
        );

        let single_enc = jwt.replace('e', "%65");
        let double_enc = jwt.replace('e', "%2565");
        let nested_enc = format!("%25%36%35{}", &jwt[1..]);
        let path = format!("/p/{jwt}/{single_enc}/{double_enc}/{nested_enc}");
        assert_eq!(
            tokens.hide_in(&path),
            "/p/REDACTED/REDACTED/REDACTED/REDACTED"
        );

        let url = format!("/a\"{jwt}?z=2&%74oken=raw&copy={double_enc}&b={jwt_b}&a=\"1\"#f={jwt}");
        assert_eq!(
            tokens.hide_url_in(&url),
            "/a%22REDACTED?z=2&%74oken=REDACTED&copy=REDACTED&b=REDACTED&a=%221%22#f=REDACTED"
        );

        let rest = &jwt[1..];
        for split_escape in [
            format!("%25%0965{rest}"),
            format!("%6\t5{rest}"),
            format!("%252%09565{rest}"),
            format!("%25%0a65{rest}"),
            format!("%6\r\n5{rest}"),
        ] {
            assert!(
                tokens.contains_browser_reassembled(&split_escape),
                "split escape was not detected: {split_escape:?}"
            );
        }
    }

    #[test]
    fn request_tokens_caps_search_bytes_and_skips_giant_and_many_tokens() {
        let real = sign_hs256(&json!({ "sub": "real" }), "secret");
        let hdr = URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256"}"#);
        let giant_fake = format!("{hdr}.{}.{}", "A".repeat(500_000), "B".repeat(500_000));

        let giant_header_tokens = RequestTokens::from_request(
            Some(&format!("Bearer {giant_fake}")),
            Some(&format!("token={real}")),
        );
        assert!(giant_header_tokens.has_skipped_tokens());
        assert!(giant_header_tokens.contains_token(&real));
        assert_eq!(
            giant_header_tokens.hide_url_in(&format!("/p/{real}?foo=bar&token={giant_fake}")),
            "/p/REDACTED?REDACTED"
        );
        assert_eq!(giant_header_tokens.hide_url_in("/p?"), "/p?");
        assert_eq!(giant_header_tokens.hide_url_in("/p"), "/p");

        let giant_query = format!("token={giant_fake}&other=1");
        let giant_query_tokens = RequestTokens::from_request(None, Some(&giant_query));
        assert!(giant_query_tokens.has_skipped_tokens());
        assert_eq!(
            giant_query_tokens.hide_url_in(&format!("/p?{giant_query}#frag")),
            "/p?REDACTED#REDACTED"
        );

        // Many distinct tiny JWT-shaped tokens exceeding 64 KiB total are capped cleanly.
        let mut pairs = Vec::new();
        for i in 0..1_200 {
            let tok = sign_hs256(&json!({ "i": i }), "secret");
            pairs.push(format!("token={tok}"));
        }
        let many_query = pairs.join("&");
        let many_tokens = RequestTokens::from_request(None, Some(&many_query));
        assert!(many_tokens.has_skipped_tokens());
        let indexed_bytes: usize = many_tokens.values.iter().map(String::len).sum();
        assert!(
            indexed_bytes <= MAX_TOKEN_SEARCH_BYTES,
            "indexed bytes {indexed_bytes} exceeded 64 KiB cap"
        );
        assert_eq!(many_tokens.hide_url_in("/dir?a=1&b=2"), "/dir?REDACTED");

        // Many percent-encoded non-JWT token params hit the raw decode budget.
        let enc_chunk = "%61".repeat(400);
        let many_non_jwt = std::iter::repeat_n(format!("token={enc_chunk}"), 200)
            .collect::<Vec<_>>()
            .join("&");
        let decode_capped = RequestTokens::from_request(None, Some(&many_non_jwt));
        assert!(decode_capped.has_skipped_tokens());
    }

    #[test]
    fn jwt_rejects_zero_iat_in_timed_mode_and_bounds_oversized_inputs() {
        for zero_val in [json!(0), json!(0.0), json!(-0.0)] {
            let tok = sign_hs256(&json!({ "exp": NOW + 100, "iat": zero_val }), "secret");
            match validate_jwt_hs256(
                Some(&format!("Bearer {tok}")),
                None,
                "/t",
                "secret",
                true,
                NOW,
            ) {
                JwtResult::Unauthorized {
                    status_code: 401,
                    warning: Some(warn),
                } => {
                    assert!(warn.contains("zero 'iat' claim"), "warn: {warn:?}");
                }
                other => panic!("expected zero iat rejection for {zero_val}, got {other:?}"),
            }
        }

        let untimed_zero_iat = sign_hs256(&json!({ "sub": "alice", "iat": 0 }), "secret");
        assert!(
            validate_jwt_hs256(
                Some(&format!("Bearer {untimed_zero_iat}")),
                None,
                "/t",
                "secret",
                false,
                NOW,
            )
            .is_authorized()
        );

        let hdr = URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256"}"#);
        let giant_fake = format!("{hdr}.{}.{}", "A".repeat(500_000), "B".repeat(500_000));
        match validate_jwt_hs256(
            Some(&format!("Bearer {giant_fake}")),
            None,
            "/t",
            "secret",
            false,
            NOW,
        ) {
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(warn),
            } => {
                assert!(warn.contains("too large"), "warn: {warn:?}");
            }
            other => panic!("expected oversized header rejection, got {other:?}"),
        }

        match validate_jwt_hs256(
            None,
            Some(&format!("token={giant_fake}")),
            "/t",
            "secret",
            false,
            NOW,
        ) {
            JwtResult::Unauthorized {
                status_code: 401,
                warning: Some(warn),
            } => {
                assert!(warn.contains("too large"), "warn: {warn:?}");
            }
            other => panic!("expected oversized query token rejection, got {other:?}"),
        }
    }

    #[test]
    fn jwt_logs_hide_request_token_copies_and_quote_double_quotes() {
        let bad_tok = sign_hs256(&json!({ "sub": "alice" }), "wrong");
        let path_with_bad = format!("/a\"{bad_tok}/x");
        match validate_jwt_hs256(
            Some(&format!("Bearer {bad_tok}")),
            None,
            &path_with_bad,
            "secret",
            false,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(warn),
                ..
            } => {
                assert!(!warn.contains(&bad_tok), "token leaked in warning: {warn}");
                assert!(warn.contains("REDACTED"), "warn: {warn}");
                assert!(warn.contains("%22"), "quote not encoded: {warn}");
            }
            other => panic!("expected unauthorized with warning, got {other:?}"),
        }

        let valid = sign_hs256(&json!({ "sub": "alice", "exp": NOW + 100 }), "secret");
        let path_with_valid = format!("/u/{valid}");
        match validate_jwt_hs256(
            None,
            Some(&format!("token={valid}")),
            &path_with_valid,
            "secret",
            true,
            NOW,
        ) {
            JwtResult::Unauthorized {
                warning: Some(warn),
                ..
            } => {
                assert!(
                    !warn.contains(&valid),
                    "token leaked in timed warning: {warn}"
                );
                assert!(warn.contains("REDACTED"), "warn: {warn}");
            }
            other => panic!("expected unauthorized with warning, got {other:?}"),
        }

        let ok_tok = sign_hs256(&json!({ "sub": "alice" }), "secret");
        match validate_jwt_hs256(
            Some(&format!("Bearer {ok_tok}")),
            None,
            &format!("/ok/{ok_tok}\""),
            "secret",
            false,
            NOW,
        ) {
            JwtResult::Authorized {
                log_message: Some(msg),
            } => {
                assert!(!msg.contains(&ok_tok), "token leaked in auth log: {msg}");
                assert!(msg.contains("/ok/REDACTED%22"), "msg: {msg}");
            }
            other => panic!("expected authorized with log, got {other:?}"),
        }
    }

    #[test]
    fn sanitize_log_text_and_bytes_escape_invisible_unicode_and_invalid_utf8() {
        let invisible = "\u{00ad}\u{061c}\u{115f}\u{180e}\u{200b}\u{200e}\u{2028}\u{2029}\u{202e}\u{2060}\u{2066}\u{3164}\u{fe0f}\u{feff}\u{e0041}\u{e0100}";
        let escaped = sanitize_log_text(invisible);
        for needle in [
            "\\xad",
            "\\u{61c}",
            "\\u{115f}",
            "\\u{180e}",
            "\\u{200b}",
            "\\u{200e}",
            "\\u{2028}",
            "\\u{2029}",
            "\\u{202e}",
            "\\u{2060}",
            "\\u{2066}",
            "\\u{3164}",
            "\\u{fe0f}",
            "\\u{feff}",
            "\\u{e0041}",
            "\\u{e0100}",
        ] {
            assert!(escaped.contains(needle), "missing {needle} in {escaped:?}");
        }

        // Backslashes, spaces, NBSP, and visible scripts stay intact without double-escaping.
        let visible = "a\\b c\u{00a0}é 日本語 مرحبا 🎉";
        assert_eq!(sanitize_log_text(visible), visible);

        let raw = b"ok\xff\xfe\\done\n\xe2\x80\xaex";
        assert_eq!(sanitize_log_bytes(raw), "ok\\xff\\xfe\\done\\n\\u{202e}x");
    }
}
