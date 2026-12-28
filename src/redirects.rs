//! Netlify-style plain-text redirection rule parser and matching engine.

use std::borrow::Cow;
use std::collections::{BTreeMap, BTreeSet};
use std::fs::{File, OpenOptions};
use std::io::{self, Read};
use std::path::Path;
use std::str::FromStr;

use percent_encoding::{percent_decode_str, percent_encode_byte};
use thiserror::Error;
use url::Url;

use crate::auth::{
    RequestTokens, TOKEN_PARAM, go_query_escape, go_query_unescape, has_valid_percent_escapes,
    is_token_param, sanitize_log_text, url_has_token_param,
};

/// Unix device and inode identity of an opened redirects file.
#[cfg(unix)]
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct FileIdentity {
    pub dev: u64,
    pub ino: u64,
}

/// Parsed redirect engine paired with its open source file handle.
#[derive(Debug)]
pub struct LoadedRedirects {
    pub engine: RedirectEngine,
    pub file: File,
    #[cfg(unix)]
    pub identity: FileIdentity,
}

/// Result of matching a redirect rule against a request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RedirectMatch {
    /// Redirect `Location` target.
    pub destination: String,
    /// HTTP redirect status code (`301` or `302`).
    pub status_code: u16,
    /// Whether the request or destination carried or withheld a JWT token.
    pub token_involved: bool,
}

/// Options controlling redirect matching and query forwarding.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RedirectOptions {
    /// Prevents rules from capturing or forwarding the `token` query parameter.
    pub reserve_token_param: bool,
}

/// Errors produced when loading, parsing, or evaluating redirect rules.
#[derive(Debug, Error)]
pub enum RedirectError {
    /// No rule matched the requested URI.
    #[error("no matching rule")]
    NoMatchingRule,
    /// A rule line could not be parsed or failed validation.
    #[error("{0}")]
    ParseError(String),
    /// The request URI was empty or malformed.
    #[error("{0}")]
    InvalidRequestUri(String),
    /// Reading or validating the redirects file failed.
    #[error("io error: {0}")]
    IoError(#[from] io::Error),
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum PathSegment {
    Literal(String),
    Param(String),
    WildcardSplat,
    ColonSplat,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum QueryMatcher {
    Literal(String),
    Param(String),
}

/// A single parsed redirect rule; equality compares rule semantics and ignores source line numbers.
#[derive(Debug, Clone, Eq)]
pub struct RedirectRule {
    from_path: String,
    from_segments: Vec<PathSegment>,
    from_params: BTreeMap<String, QueryMatcher>,
    touches_token_param: bool,
    to: String,
    status_code: u16,
    keep_query_params: bool,
    line: usize,
}

impl PartialEq for RedirectRule {
    fn eq(&self, other: &Self) -> bool {
        let Self {
            from_path,
            from_segments,
            from_params,
            touches_token_param,
            to,
            status_code,
            keep_query_params,
            line: _,
        } = self;
        *from_path == other.from_path
            && *from_segments == other.from_segments
            && *from_params == other.from_params
            && *touches_token_param == other.touches_token_param
            && *to == other.to
            && *status_code == other.status_code
            && *keep_query_params == other.keep_query_params
    }
}

impl RedirectRule {
    /// Returns the unescaped source path pattern.
    #[must_use]
    pub fn from_path(&self) -> &str {
        &self.from_path
    }

    /// Returns the destination template.
    #[must_use]
    pub fn to(&self) -> &str {
        &self.to
    }

    /// Returns the HTTP redirect status code (`301` or `302`).
    #[must_use]
    pub fn status_code(&self) -> u16 {
        self.status_code
    }

    /// Reports whether unmatched request query parameters are kept (`?!`).
    #[must_use]
    pub fn keep_query_params(&self) -> bool {
        self.keep_query_params
    }

    fn matches(
        &self,
        request_path: &str,
        request_raw_query: &str,
        options: RedirectOptions,
    ) -> Option<BTreeMap<String, String>> {
        if options.reserve_token_param && self.touches_token_param {
            return None;
        }

        let mut params = BTreeMap::new();
        if !match_path(&self.from_segments, request_path, &mut params) {
            return None;
        }

        if !self.from_params.is_empty() {
            let request_query = parse_query_map(request_raw_query);
            if !match_query_params(&self.from_params, &request_query, &mut params) {
                return None;
            }
        }

        Some(params)
    }

    fn stays_on_site(&self) -> bool {
        self.to.starts_with('/') && !self.to.starts_with("//") && !self.to.starts_with("/\\")
    }

    fn captures_token(&self) -> bool {
        matches!(
            self.from_params.get(TOKEN_PARAM),
            Some(QueryMatcher::Param(_))
        )
    }

    fn destination_without_tokens(
        &self,
        params: &mut BTreeMap<String, String>,
        raw_query: &str,
        tokens: &RequestTokens,
        options: RedirectOptions,
    ) -> (String, bool) {
        if tokens.has_skipped_tokens() {
            let had_values = !params.is_empty() || !raw_query.is_empty();
            for value in params.values_mut() {
                value.clear();
            }
            return (self.build_destination(params, "", options), had_values);
        }

        let mut withheld = false;
        for value in params.values_mut() {
            if tokens.contains_browser_reassembled(value) {
                value.clear();
                withheld = true;
            }
        }

        let mut kept_pairs = Vec::new();
        if !raw_query.is_empty() {
            for pair in raw_query.split('&') {
                if is_token_param(pair) {
                    if pair.split_once('=').is_some_and(|(_, v)| !v.is_empty()) {
                        withheld = true;
                    }
                } else if tokens.contains_browser_reassembled(pair) {
                    withheld = true;
                } else {
                    kept_pairs.push(pair);
                }
            }
        }
        let filtered_query = kept_pairs.join("&");

        let destination = self.build_destination(params, &filtered_query, options);
        if !tokens.contains_browser_reassembled(&destination) {
            return (destination, withheld);
        }

        // Separate values that carried no token alone can form one when joined.
        for value in params.values_mut() {
            value.clear();
        }
        (self.build_destination(params, "", options), true)
    }

    fn build_destination(
        &self,
        params: &BTreeMap<String, String>,
        request_raw_query: &str,
        options: RedirectOptions,
    ) -> String {
        let mut destination = replace_placeholders(&self.to, params);

        if self.keep_query_params {
            destination = append_kept_query_params(self, &destination, request_raw_query, options);
        }

        destination = sanitize_redirect_target(&destination);

        if self.stays_on_site() && destination.starts_with("//") {
            destination = format!("/{}", destination.trim_start_matches('/'));
        }

        destination
    }

    fn excluded_query_keys(&self, dest_query_params: &[(String, String)]) -> BTreeSet<String> {
        let mut keys = BTreeSet::new();
        for key in self.from_params.keys() {
            keys.insert(key.clone());
        }
        for segment in &self.from_segments {
            match segment {
                PathSegment::Param(name) => {
                    keys.insert(name.clone());
                }
                PathSegment::ColonSplat => {
                    keys.insert("splat".to_owned());
                }
                PathSegment::Literal(_) | PathSegment::WildcardSplat => {}
            }
        }
        for (key, _) in dest_query_params {
            keys.insert(key.clone());
        }
        keys
    }
}

/// Ordered collection of parsed redirect rules (first match wins).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RedirectEngine {
    rules: Vec<RedirectRule>,
    keep_token_on_site: bool,
}

impl RedirectEngine {
    /// Parses plain-text redirect rules from `content`.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::ParseError`] if any rule line is malformed.
    #[expect(
        clippy::should_implement_trait,
        reason = "exposes inherent RedirectEngine::from_str alongside FromStr"
    )]
    pub fn from_str(content: &str) -> Result<Self, RedirectError> {
        let rules = parse_redirect_rules(content)?;
        Ok(Self {
            rules,
            keep_token_on_site: false,
        })
    }

    /// Reads and parses redirect rules from a regular file, opening non-blocking on Unix.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::IoError`] if the path cannot be opened or is not a regular file,
    /// or [`RedirectError::ParseError`] if the file content is invalid.
    pub fn from_file(path: impl AsRef<Path>) -> Result<Self, RedirectError> {
        Self::from_file_with_handle(path).map(|loaded| loaded.engine)
    }

    /// Reads and parses redirect rules while keeping the source file handle open and recording
    /// its Unix `(dev, ino)` identity to prevent inode reuse.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::IoError`] if the path cannot be opened or is not a regular file,
    /// or [`RedirectError::ParseError`] if the file content is invalid.
    pub fn from_file_with_handle(path: impl AsRef<Path>) -> Result<LoadedRedirects, RedirectError> {
        let path = path.as_ref();
        let display = path.display();
        let wrap_io = |err: io::Error| {
            RedirectError::IoError(io::Error::new(
                err.kind(),
                format!("redirection error on file \"{display}\": {err}"),
            ))
        };

        let mut options = OpenOptions::new();
        options.read(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.custom_flags(libc::O_NONBLOCK);
        }

        const NOT_REGULAR_MSG: &str = "redirects path is not a regular file";
        #[cfg(unix)]
        let mut file = options.open(path).map_err(wrap_io)?;
        #[cfg(not(unix))]
        let mut file = options
            .open(path)
            .map_err(|err| normalize_non_unix_dir_open_error(path, err, NOT_REGULAR_MSG))
            .map_err(wrap_io)?;
        let metadata = file.metadata().map_err(wrap_io)?;
        if !metadata.is_file() {
            return Err(wrap_io(io::Error::new(
                io::ErrorKind::InvalidInput,
                NOT_REGULAR_MSG,
            )));
        }
        #[cfg(unix)]
        let identity = {
            use std::os::unix::fs::MetadataExt;
            FileIdentity {
                dev: metadata.dev(),
                ino: metadata.ino(),
            }
        };

        let mut content = String::new();
        file.read_to_string(&mut content).map_err(wrap_io)?;
        let engine = Self::from_str(&content).map_err(|err| match err {
            RedirectError::ParseError(msg) => {
                RedirectError::ParseError(format!("redirection error on file \"{display}\": {msg}"))
            }
            other => other,
        })?;
        Ok(LoadedRedirects {
            engine,
            file,
            #[cfg(unix)]
            identity,
        })
    }

    /// Enables JWT token protection for off-site redirects after verifying no rule captures
    /// the `token` query parameter while targeting an off-site or relative destination.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::ParseError`] if any rule captures `token` and leaves the site.
    pub fn keep_token_on_site(&mut self) -> Result<(), RedirectError> {
        for rule in &self.rules {
            if rule.captures_token() && !rule.stays_on_site() {
                return Err(RedirectError::ParseError(format!(
                    "redirect rule on line {} captures the {TOKEN_PARAM:?} parameter, which carries the visitor's JWT token, and sends the visitor off this site: remove the capture or use a destination that starts with a single \"/\"",
                    rule.line
                )));
            }
        }
        self.keep_token_on_site = true;
        Ok(())
    }

    /// Returns the number of loaded rules.
    #[must_use]
    pub fn len(&self) -> usize {
        self.rules.len()
    }

    /// Reports whether no rules are loaded.
    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.rules.is_empty()
    }

    /// Resolves `request_uri` to `(destination, status_code)` using default options.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::InvalidRequestUri`] or [`RedirectError::NoMatchingRule`].
    pub fn dereference_destination(
        &self,
        request_uri: &str,
    ) -> Result<(String, u16), RedirectError> {
        self.dereference_with_options(request_uri, RedirectOptions::default())
    }

    /// Resolves `request_uri` to `(destination, status_code)` using `options`.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::InvalidRequestUri`] or [`RedirectError::NoMatchingRule`].
    pub fn dereference_with_options(
        &self,
        request_uri: &str,
        options: RedirectOptions,
    ) -> Result<(String, u16), RedirectError> {
        let matched = self.dereference_inner(request_uri, options, None)?;
        Ok((matched.destination, matched.status_code))
    }

    /// Resolves `request_uri` against the rules while accounting for extracted request `tokens`.
    ///
    /// # Errors
    ///
    /// Returns [`RedirectError::InvalidRequestUri`] or [`RedirectError::NoMatchingRule`].
    pub fn dereference_with_tokens(
        &self,
        request_uri: &str,
        tokens: &RequestTokens,
    ) -> Result<RedirectMatch, RedirectError> {
        self.dereference_inner(request_uri, RedirectOptions::default(), Some(tokens))
    }

    fn dereference_inner(
        &self,
        request_uri: &str,
        options: RedirectOptions,
        tokens: Option<&RequestTokens>,
    ) -> Result<RedirectMatch, RedirectError> {
        let (path, raw_query) = parse_request_uri(request_uri)?;
        let effective_options = if self.keep_token_on_site {
            RedirectOptions {
                reserve_token_param: false,
            }
        } else {
            options
        };

        for rule in &self.rules {
            if let Some(mut params) = rule.matches(&path, &raw_query, effective_options) {
                let (destination, withheld, has_tokens) =
                    if self.keep_token_on_site && !rule.stays_on_site() {
                        let effective_tokens = match tokens {
                            Some(t) => t.with_raw_query(&raw_query),
                            None => Cow::Owned(RequestTokens::from_request(None, Some(&raw_query))),
                        };
                        let (dest, withheld) = rule.destination_without_tokens(
                            &mut params,
                            &raw_query,
                            &effective_tokens,
                            effective_options,
                        );
                        (dest, withheld, !effective_tokens.is_empty())
                    } else {
                        (
                            rule.build_destination(&params, &raw_query, effective_options),
                            false,
                            tokens.is_some_and(|t| !t.is_empty()),
                        )
                    };
                let token_involved = withheld
                    || has_tokens
                    || url_has_token_param(request_uri)
                    || url_has_token_param(&destination);
                return Ok(RedirectMatch {
                    destination,
                    status_code: rule.status_code,
                    token_involved,
                });
            }
        }

        Err(RedirectError::NoMatchingRule)
    }
}

impl FromStr for RedirectEngine {
    type Err = RedirectError;

    fn from_str(content: &str) -> Result<Self, Self::Err> {
        Self::from_str(content)
    }
}

/// Formats a redirect log line, hiding `token` values and query token copies,
/// encoding `"` as `%22`, and escaping invisible and control characters.
#[must_use]
pub fn format_redirect_log(from: &str, to: &str, status_code: u16) -> String {
    let query = from
        .split_once('#')
        .map_or(from, |(base, _)| base)
        .split_once('?')
        .map(|(_, q)| q);
    let tokens = RequestTokens::from_request(None, query);
    format_redirect_log_with_tokens(from, to, status_code, &tokens)
}

/// Formats a redirect log line using pre-extracted request `tokens` so header
/// and query JWT copies are hidden in both endpoints.
#[must_use]
pub fn format_redirect_log_with_tokens(
    from: &str,
    to: &str,
    status_code: u16,
    tokens: &RequestTokens,
) -> String {
    let safe_from = sanitize_log_text(&tokens.hide_url_in(from));
    let safe_to = sanitize_log_text(&tokens.hide_url_in(to));
    format!("REDIR \"{safe_from}\" -> \"{safe_to}\" (status: {status_code})")
}

fn parse_redirect_rules(content: &str) -> Result<Vec<RedirectRule>, RedirectError> {
    let mut rules = Vec::new();
    for (idx, raw_line) in content.split('\n').enumerate() {
        let line_num = idx + 1;
        let trimmed = raw_line.trim();
        if trimmed.is_empty() || trimmed.starts_with('#') {
            continue;
        }
        let line = match trimmed.find('#') {
            Some(pos) => &trimmed[..pos],
            None => trimmed,
        };

        let parts: Vec<&str> = line.split_whitespace().collect();
        if parts.len() != 3 {
            return Err(RedirectError::ParseError(format!(
                "invalid redirect rule on line {line_num}: {line:?}"
            )));
        }

        let (mut from, to, status_str) = (parts[0], parts[1], parts[2]);
        let status_code = parse_status_code(status_str, line_num)?;

        let keep_query_params = if let Some(stripped) = from.strip_suffix("?!") {
            from = stripped;
            true
        } else {
            false
        };

        let (raw_from_path, from_params) = match from.split_once('?') {
            Some((path, query_str)) => (path, parse_rule_query_params(query_str)),
            None => (from, BTreeMap::new()),
        };

        let from_segments = parse_pattern_segments(raw_from_path, line_num)?;
        let from_path = format_segments(&from_segments);
        let touches_token_param = from_params.contains_key(TOKEN_PARAM);

        rules.push(RedirectRule {
            from_path,
            from_segments,
            from_params,
            touches_token_param,
            to: to.to_owned(),
            status_code,
            keep_query_params,
            line: line_num,
        });
    }
    Ok(rules)
}

fn parse_status_code(status_str: &str, line_num: usize) -> Result<u16, RedirectError> {
    if status_str.eq_ignore_ascii_case("permanent") {
        Ok(301)
    } else if status_str.eq_ignore_ascii_case("temporary") {
        Ok(302)
    } else {
        Err(RedirectError::ParseError(format!(
            "invalid status code on line {line_num}: unsupported redirection status: {status_str:?}"
        )))
    }
}

fn parse_rule_query_params(query_str: &str) -> BTreeMap<String, QueryMatcher> {
    let mut params = BTreeMap::new();
    for pair in query_str.split('&') {
        if pair.is_empty() {
            continue;
        }
        let (raw_key, raw_value) = pair.split_once('=').unwrap_or((pair, ""));
        let key = go_query_unescape(&unescape_colons_to_string(raw_key));
        let value_tokens = scan_escaped_colons(raw_value);
        let matcher = if value_tokens.first() == Some(&(b':', false)) {
            let name = tokens_to_string(&value_tokens[1..]);
            QueryMatcher::Param(name)
        } else {
            QueryMatcher::Literal(tokens_to_string(&value_tokens))
        };
        params.insert(key, matcher);
    }
    params
}

fn scan_escaped_colons(input: &str) -> Vec<(u8, bool)> {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'\\' && i + 1 < bytes.len() {
            match bytes[i + 1] {
                b':' => {
                    out.push((b':', true));
                    i += 2;
                    continue;
                }
                b'\\' => {
                    out.push((b'\\', true));
                    i += 2;
                    continue;
                }
                _ => {}
            }
        }
        out.push((bytes[i], false));
        i += 1;
    }
    out
}

fn tokens_to_string(tokens: &[(u8, bool)]) -> String {
    let bytes: Vec<u8> = tokens.iter().map(|&(b, _)| b).collect();
    String::from_utf8_lossy(&bytes).into_owned()
}

fn unescape_colons_to_string(input: &str) -> String {
    tokens_to_string(&scan_escaped_colons(input))
}

fn parse_pattern_segments(
    raw_from_path: &str,
    line_num: usize,
) -> Result<Vec<PathSegment>, RedirectError> {
    let bytes = raw_from_path.as_bytes();
    let mut raw_segments: Vec<Vec<(u8, bool)>> = Vec::new();
    let mut current: Vec<(u8, bool)> = Vec::new();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'\\' {
            if i + 1 < bytes.len() {
                current.push((bytes[i + 1], true));
            }
            i += 2;
            continue;
        }
        if bytes[i] == b'/' {
            raw_segments.push(current);
            current = Vec::new();
        } else {
            current.push((bytes[i], false));
        }
        i += 1;
    }
    raw_segments.push(current);

    let last_idx = raw_segments.len() - 1;
    let mut segments = Vec::with_capacity(raw_segments.len());
    for (idx, seg) in raw_segments.iter().enumerate() {
        if seg.len() == 1 && seg[0] == (b'*', false) {
            if idx != last_idx {
                return Err(RedirectError::ParseError(format!(
                    "invalid use of wildcard on line {line_num}: \"*\" can only be used at the end of a path"
                )));
            }
            segments.push(PathSegment::WildcardSplat);
            continue;
        }

        let is_param = seg.first() == Some(&(b':', false));
        let check_start = usize::from(is_param);
        if seg[check_start..].contains(&(b':', false)) {
            let display = tokens_to_string(seg);
            return Err(RedirectError::ParseError(format!(
                "invalid use of \":\" in segment {display:?} on line {line_num}: \":\" can only be used at the beginning of a path section"
            )));
        }

        if is_param {
            let name = tokens_to_string(&seg[1..]);
            if name == "splat" {
                if idx != last_idx {
                    return Err(RedirectError::ParseError(format!(
                        "invalid use of \":splat\" on line {line_num}: \":splat\" can only be used at the end of a path"
                    )));
                }
                segments.push(PathSegment::ColonSplat);
            } else {
                segments.push(PathSegment::Param(name));
            }
        } else {
            segments.push(PathSegment::Literal(tokens_to_string(seg)));
        }
    }

    Ok(segments)
}

fn format_segments(segments: &[PathSegment]) -> String {
    segments
        .iter()
        .map(|seg| match seg {
            PathSegment::Literal(s) => s.clone(),
            PathSegment::Param(name) => format!(":{name}"),
            PathSegment::WildcardSplat => "*".to_owned(),
            PathSegment::ColonSplat => ":splat".to_owned(),
        })
        .collect::<Vec<_>>()
        .join("/")
}

fn parse_request_uri(request_uri: &str) -> Result<(String, String), RedirectError> {
    if request_uri.is_empty() || request_uri.bytes().any(|b| b < 0x20 || b == 0x7f) {
        return Err(RedirectError::InvalidRequestUri(format!(
            "invalid request URI {request_uri:?}"
        )));
    }

    if request_uri.starts_with('/') {
        let without_fragment = request_uri
            .split_once('#')
            .map_or(request_uri, |(before, _)| before);
        let (raw_path, raw_query) = without_fragment
            .split_once('?')
            .unwrap_or((without_fragment, ""));
        if !has_valid_percent_escapes(raw_path) {
            return Err(RedirectError::InvalidRequestUri(format!(
                "invalid request URI {request_uri:?}: invalid percent-encoding"
            )));
        }
        let decoded_path = percent_decode_str(raw_path)
            .decode_utf8_lossy()
            .into_owned();
        return Ok((decoded_path, raw_query.to_owned()));
    }

    let parsed = Url::parse(request_uri).map_err(|e| {
        RedirectError::InvalidRequestUri(format!("invalid request URI {request_uri:?}: {e}"))
    })?;
    if !has_valid_percent_escapes(parsed.path()) {
        return Err(RedirectError::InvalidRequestUri(format!(
            "invalid request URI {request_uri:?}: invalid percent-encoding"
        )));
    }
    let decoded_path = percent_decode_str(parsed.path())
        .decode_utf8_lossy()
        .into_owned();
    let raw_query = parsed.query().unwrap_or("").to_owned();
    Ok((decoded_path, raw_query))
}

fn match_path(
    pattern_segments: &[PathSegment],
    request_path: &str,
    params: &mut BTreeMap<String, String>,
) -> bool {
    // Split on '/' directly so literal backslashes decoded from %5C are preserved for target sanitization.
    let path_segments: Vec<&str> = request_path.split('/').collect();
    for (idx, pattern_seg) in pattern_segments.iter().enumerate() {
        let Some(&path_seg) = path_segments.get(idx) else {
            return false;
        };
        match pattern_seg {
            PathSegment::WildcardSplat | PathSegment::ColonSplat => {
                params.insert("splat".to_owned(), path_segments[idx..].join("/"));
                return true;
            }
            PathSegment::Param(name) => {
                if path_seg.is_empty() {
                    return false;
                }
                params.insert(name.clone(), path_seg.to_owned());
            }
            PathSegment::Literal(expected) => {
                if path_seg != expected {
                    return false;
                }
            }
        }
    }
    pattern_segments.len() == path_segments.len()
}

fn parse_query_map(raw_query: &str) -> BTreeMap<String, Vec<String>> {
    let mut map: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for pair in raw_query.split('&') {
        if pair.is_empty() || pair.contains(';') {
            continue;
        }
        let (key, val) = pair.split_once('=').unwrap_or((pair, ""));
        if !has_valid_percent_escapes(key) || !has_valid_percent_escapes(val) {
            continue;
        }
        map.entry(go_query_unescape(key))
            .or_default()
            .push(go_query_unescape(val));
    }
    map
}

fn match_query_params(
    rule_params: &BTreeMap<String, QueryMatcher>,
    request_query: &BTreeMap<String, Vec<String>>,
    params: &mut BTreeMap<String, String>,
) -> bool {
    for (key, matcher) in rule_params {
        let Some(first_value) = request_query.get(key).and_then(|vals| vals.first()) else {
            return false;
        };
        match matcher {
            QueryMatcher::Param(name) => {
                params.insert(name.clone(), first_value.clone());
            }
            QueryMatcher::Literal(expected) => {
                if first_value != expected {
                    return false;
                }
            }
        }
    }
    true
}

#[derive(Clone, Copy)]
enum PlaceholderEncoding {
    Raw,
    PathSegment,
    QueryValue,
}

fn replace_placeholders(template: &str, params: &BTreeMap<String, String>) -> String {
    let (no_frag, fragment) = match template.split_once('#') {
        Some((base, frag)) => (base, Some(frag)),
        None => (template, None),
    };
    let (path_tpl, query_tpl) = match no_frag.split_once('?') {
        Some((path, query)) => (path, Some(query)),
        None => (no_frag, None),
    };

    let mut out = replace_placeholders_segment(path_tpl, params, PlaceholderEncoding::PathSegment);
    if let Some(query) = query_tpl {
        out.push('?');
        out.push_str(&replace_placeholders_segment(
            query,
            params,
            PlaceholderEncoding::QueryValue,
        ));
    }
    if let Some(frag) = fragment {
        out.push('#');
        out.push_str(&replace_placeholders_segment(
            frag,
            params,
            PlaceholderEncoding::Raw,
        ));
    }
    out
}

fn replace_placeholders_segment(
    template: &str,
    params: &BTreeMap<String, String>,
    encoding: PlaceholderEncoding,
) -> String {
    let push_value = |out: &mut String, value: &str| match encoding {
        PlaceholderEncoding::Raw => out.push_str(value),
        PlaceholderEncoding::PathSegment => {
            for ch in value.chars() {
                match ch {
                    '?' => out.push_str("%3F"),
                    '#' => out.push_str("%23"),
                    _ => out.push(ch),
                }
            }
        }
        PlaceholderEncoding::QueryValue => out.push_str(&go_query_escape(value)),
    };

    let mut out = String::with_capacity(template.len());
    let mut i = 0;
    while i < template.len() {
        let rest = &template[i..];
        if let Some(splat) = params.get("splat")
            && rest.starts_with('*')
        {
            push_value(&mut out, splat);
            i += 1;
            continue;
        }
        if let Some(after_colon) = rest.strip_prefix(':') {
            // Pick the longest matching key so prefix-sharing params (e.g. :id and :id2) do not collide.
            let best = params
                .iter()
                .filter(|(key, _)| !key.is_empty() && after_colon.starts_with(key.as_str()))
                .max_by_key(|(key, _)| key.len());
            if let Some((key, value)) = best {
                push_value(&mut out, value);
                i += 1 + key.len();
                continue;
            }
        }
        let Some(ch) = rest.chars().next() else {
            break;
        };
        out.push(ch);
        i += ch.len_utf8();
    }
    out
}

fn append_kept_query_params(
    rule: &RedirectRule,
    destination: &str,
    request_raw_query: &str,
    options: RedirectOptions,
) -> String {
    let (dest_no_frag, fragment) = match destination.split_once('#') {
        Some((base, frag)) => (base, Some(frag)),
        None => (destination, None),
    };
    let (dest_path, dest_raw_query) = dest_no_frag.split_once('?').unwrap_or((dest_no_frag, ""));

    let mut combined = parse_query_params_preserve_order(dest_raw_query);
    let excluded = rule.excluded_query_keys(&combined);

    for (key, value) in parse_query_params_preserve_order(request_raw_query) {
        if excluded.contains(&key) {
            continue;
        }
        if options.reserve_token_param && key == TOKEN_PARAM {
            continue;
        }
        combined.push((key, value));
    }

    let encoded_query = encode_query_params(&combined);
    let mut out = if encoded_query.is_empty() {
        dest_path.to_owned()
    } else {
        format!("{dest_path}?{encoded_query}")
    };
    if let Some(frag) = fragment {
        out.push('#');
        out.push_str(frag);
    }
    out
}

fn parse_query_params_preserve_order(raw_query: &str) -> Vec<(String, String)> {
    if raw_query.is_empty() {
        return Vec::new();
    }
    let mut params = Vec::new();
    for pair in raw_query.split('&') {
        if pair.is_empty() || pair.contains(';') {
            continue;
        }
        let (key, val) = pair.split_once('=').unwrap_or((pair, ""));
        params.push((go_query_unescape(key), go_query_unescape(val)));
    }
    params
}

fn encode_query_params(params: &[(String, String)]) -> String {
    let mut parts = Vec::with_capacity(params.len());
    for (key, value) in params {
        parts.push(format!(
            "{}={}",
            go_query_escape(key),
            go_query_escape(value)
        ));
    }
    parts.join("&")
}

fn sanitize_redirect_target(target: &str) -> String {
    let mut out = String::with_capacity(target.len());
    for ch in target.chars() {
        if let Ok(byte) = u8::try_from(ch)
            && (byte.is_ascii_control() || byte == b'\\')
        {
            out.push_str(percent_encode_byte(byte));
        } else {
            out.push(ch);
        }
    }
    out
}

#[cfg(any(not(unix), test))]
fn normalize_non_unix_dir_open_error(
    path: &Path,
    err: io::Error,
    not_regular_msg: &'static str,
) -> io::Error {
    if matches!(
        err.kind(),
        io::ErrorKind::PermissionDenied | io::ErrorKind::IsADirectory
    ) && std::fs::metadata(path).is_ok_and(|meta| meta.is_dir())
    {
        return io::Error::new(io::ErrorKind::InvalidInput, not_regular_msg);
    }
    err
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn redirection_engine_matches_all_go_cases() {
        struct Case {
            name: &'static str,
            rules: &'static str,
            visited_path: &'static str,
            expect_no_match: bool,
            expect_status: u16,
            expect_location: &'static str,
            expect_error: bool,
        }

        let cases = [
            Case {
                name: "empty content",
                rules: "",
                visited_path: "/",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
            Case {
                name: "simple rule - permanent",
                rules: "/old /new permanent",
                visited_path: "/old",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "simple rule - temporary",
                rules: "/old /new temporary",
                visited_path: "/old",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "simple rule - no match",
                rules: "/old /new temporary",
                visited_path: "/something",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
            Case {
                name: "simple rule - with comment",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old /new temporary",
                visited_path: "/old",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "simple rule - inline comment",
                rules: "/old /new temporary # This is a comment",
                visited_path: "/old",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "simple rule - with deleting query parameters",
                rules: "/old /new temporary",
                visited_path: "/old?foo=bar",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "simple rule - keep query parameters during redirect - temporary",
                rules: "/old?! /new temporary",
                visited_path: "/old?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new?name=foo",
                expect_error: false,
            },
            Case {
                name: "on the root - keep query parameters during redirect - permanent",
                rules: "/?! /api/v1 permanent",
                visited_path: "/?name=foo",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "/api/v1?name=foo",
                expect_error: false,
            },
            Case {
                name: "invalid rule - completely invalid",
                rules: "this is an invalid rule",
                visited_path: "/",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "invalid rule - only one parameter",
                rules: "/old",
                visited_path: "/",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "invalid rule - missing status code",
                rules: "/old /new",
                visited_path: "/",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "invalid rule - invalid status code",
                rules: "/old /new invalid",
                visited_path: "/",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "invalid rule - too many parameters",
                rules: "/old /new temporary extra",
                visited_path: "/",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "multiple rules - first one matches",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old /new temporary\n\t\t\t\t\t\t\t/old2 /new2 temporary",
                visited_path: "/old",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new",
                expect_error: false,
            },
            Case {
                name: "multiple rules - second one matches",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old /new temporary\n\t\t\t\t\t\t\t/old2 /new2 temporary",
                visited_path: "/old2",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new2",
                expect_error: false,
            },
            Case {
                name: "multiple rules - no match",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old /new temporary\n\t\t\t\t\t\t\t/old2 /new2 temporary",
                visited_path: "/something",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
            Case {
                name: "multiple rules - first one matches, keep query parameters",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old?! /new temporary\n\t\t\t\t\t\t\t/old2 /new2 temporary",
                visited_path: "/old?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new?name=foo",
                expect_error: false,
            },
            Case {
                name: "multiple rules - second one matches, keep query parameters",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old /new temporary\n\t\t\t\t\t\t\t/old2?! /new2 temporary",
                visited_path: "/old2?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/new2?name=foo",
                expect_error: false,
            },
            Case {
                name: "multiple rules - no match, keep query parameters",
                rules: "# This is a comment\n\t\t\t\t\t\t\t/old?! /new temporary\n\t\t\t\t\t\t\t/old2 /new2 temporary",
                visited_path: "/something?name=foo",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
            Case {
                name: "single rule - include one parameter",
                rules: "/posts/:id /posts?id=:id temporary",
                visited_path: "/posts/123",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?id=123",
                expect_error: false,
            },
            Case {
                name: "single rule - include multiple parameters",
                rules: "/posts/:id/comments/:comment /posts?id=:id&comment=:comment temporary",
                visited_path: "/posts/123/comments/456",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?id=123&comment=456",
                expect_error: false,
            },
            Case {
                name: "single rule - include multiple parameters, keep query parameters",
                rules: "/posts/:id/comments/:comment?! /posts?id=:id&comment=:comment temporary",
                visited_path: "/posts/123/comments/456?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?id=123&comment=456&name=foo",
                expect_error: false,
            },
            Case {
                name: "single rule - include multiple parameters, keep query parameters, overwrite repeated parameters",
                rules: "/posts/:id?! /posts?id=:id temporary",
                visited_path: "/posts/123?id=456",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?id=123",
                expect_error: false,
            },
            Case {
                name: "single rule - from querystring to path parameters",
                rules: "/posts?id=:id /posts/:id temporary",
                visited_path: "/posts?id=123",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/123",
                expect_error: false,
            },
            Case {
                name: "single rule - from querystring to path parameters, keep query parameters",
                rules: "/posts?id=:id?! /posts/:id temporary",
                visited_path: "/posts?id=123&name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/123?name=foo",
                expect_error: false,
            },
            Case {
                name: "single rule - from querystring to path parameters, keep query parameters, overwrite repeated parameters",
                rules: "/posts?id=:id?! /posts/:id temporary",
                visited_path: "/posts?id=123&id=456",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/123",
                expect_error: false,
            },
            Case {
                name: "single rule - query parameters, incomplete request url",
                rules: "/posts?id=:id /posts temporary",
                visited_path: "/posts",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
            Case {
                name: "splat",
                rules: "/posts/* /posts temporary",
                visited_path: "/posts/123",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts",
                expect_error: false,
            },
            Case {
                name: "splat - alternate form",
                rules: "/posts/:splat /posts temporary",
                visited_path: "/posts/123/456",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts",
                expect_error: false,
            },
            Case {
                name: "splat - alternate form - use the splat parameter",
                rules: "/posts/:splat /articles/:splat temporary",
                visited_path: "/posts/123/456",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/articles/123/456",
                expect_error: false,
            },
            Case {
                name: "splat - keep query parameters",
                rules: "/posts/*?! /posts temporary",
                visited_path: "/posts/123?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?name=foo",
                expect_error: false,
            },
            Case {
                name: "query param just key",
                rules: "/posts?! /posts temporary",
                visited_path: "/posts?name",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?name=",
                expect_error: false,
            },
            Case {
                name: "query param just key after previous key",
                rules: "/posts?! /posts temporary",
                visited_path: "/posts?name&foo=bar",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts?name=&foo=bar",
                expect_error: false,
            },
            Case {
                name: "weird query parameters",
                rules: "/posts?! /posts-alt temporary",
                visited_path: "/posts?&&&",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts-alt",
                expect_error: false,
            },
            Case {
                name: "query and splat",
                rules: "/posts/*?! /posts/example temporary",
                visited_path: "/posts/technology/2024/12/22/hello-world?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/example?name=foo",
                expect_error: false,
            },
            Case {
                name: "query and splat - alternate form",
                rules: "/posts/:splat?! /posts/example/:splat temporary",
                visited_path: "/posts/technology/2024/12/22/hello-world?name=foo",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/example/technology/2024/12/22/hello-world?name=foo",
                expect_error: false,
            },
            Case {
                name: "splat parameter used not at the end",
                rules: "/:splat/foo/bar /posts/:splat temporary",
                visited_path: "/hello/foo/bar",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "splat wildcard used not at the end",
                rules: "/foo/*/bar /posts temporary",
                visited_path: "/foo/123/bar",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "redirect to absolute url",
                rules: "/articles/:id https://www.example.com/blog/articles/:id permanent",
                visited_path: "/articles/123",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles/123",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - keep query parameters",
                rules: "/articles/:id?! https://www.example.com/blog/articles/:id permanent",
                visited_path: "/articles/123?name=foo",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles/123?name=foo",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - overwrite repeated parameters",
                rules: "/articles/:id?! https://www.example.com/blog/articles/:id permanent",
                visited_path: "/articles/123?id=456",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles/123",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - use splat wildcard",
                rules: "/articles/* https://www.example.com/blog/articles permanent",
                visited_path: "/articles/123/456",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - use splat wildcard - keep query parameters",
                rules: "/articles/*?! https://www.example.com/blog/articles permanent",
                visited_path: "/articles/123/456?name=foo",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles?name=foo",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - use splat parameter",
                rules: "/articles/:splat https://www.example.com/blog/articles/:splat permanent",
                visited_path: "/articles/123/456",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles/123/456",
                expect_error: false,
            },
            Case {
                name: "redirect to absolute url - use splat parameter - keep query parameters",
                rules: "/articles/:splat?! https://www.example.com/blog/articles/:splat permanent",
                visited_path: "/articles/123/456?name=foo",
                expect_no_match: false,
                expect_status: 301,
                expect_location: "https://www.example.com/blog/articles/123/456?name=foo",
                expect_error: false,
            },
            Case {
                name: "escaped colon in path parameter",
                rules: r"/:id/foo\:bar /posts/:id temporary",
                visited_path: "/123/foo:bar",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/123",
                expect_error: false,
            },
            Case {
                name: "escaped colon in querystring parameter",
                rules: r"/:id?name=foo\:bar /posts/:id temporary",
                visited_path: "/123?name=foo:bar",
                expect_no_match: false,
                expect_status: 302,
                expect_location: "/posts/123",
                expect_error: false,
            },
            Case {
                name: "unescaped parameter within text",
                rules: "/foo:id/foo/* /foo:id/foo temporary",
                visited_path: "/foo123/foo/bar",
                expect_no_match: false,
                expect_status: 0,
                expect_location: "",
                expect_error: true,
            },
            Case {
                name: "path parameter empty - should not redirect",
                rules: "\n              /docs/:name /docs/:name/overview permanent\n              /docs/:name/ /docs/:name/overview/ permanent",
                visited_path: "/docs/",
                expect_no_match: true,
                expect_status: 0,
                expect_location: "",
                expect_error: false,
            },
        ];

        for case in cases {
            let parsed = RedirectEngine::from_str(case.rules);
            if case.expect_error {
                assert!(
                    matches!(parsed, Err(RedirectError::ParseError(_))),
                    "case {:?}: expected ParseError, got {parsed:?}",
                    case.name
                );
                continue;
            }
            let engine =
                parsed.unwrap_or_else(|e| panic!("case {:?}: unexpected error {e}", case.name));
            let res = engine.dereference_destination(case.visited_path);
            if case.expect_no_match {
                assert!(
                    matches!(res, Err(RedirectError::NoMatchingRule)),
                    "case {:?}: expected NoMatchingRule, got {res:?}",
                    case.name
                );
            } else {
                let (loc, status) =
                    res.unwrap_or_else(|e| panic!("case {:?}: unexpected error {e}", case.name));
                assert_eq!(status, case.expect_status, "case {:?}", case.name);
                assert_eq!(loc, case.expect_location, "case {:?}", case.name);
            }
        }
    }

    #[test]
    fn parse_errors_report_accurate_one_based_line_numbers() {
        let err = RedirectEngine::from_str("# header\n/foo:id/bar /dest temporary").unwrap_err();
        let msg = err.to_string();
        assert!(msg.contains("on line 2"), "got: {msg}");

        let err_single = RedirectEngine::from_str("/foo:id/bar /dest temporary").unwrap_err();
        assert!(
            err_single.to_string().contains("on line 1"),
            "got: {err_single}"
        );

        let err_splat = RedirectEngine::from_str("\n\n/a/*/b /dest temporary").unwrap_err();
        assert!(
            err_splat.to_string().contains("on line 3"),
            "got: {err_splat}"
        );
    }

    #[test]
    fn placeholder_replacement_avoids_prefix_collision_and_double_expansion() {
        let engine =
            RedirectEngine::from_str("/items/:id/:id2 /out?a=:id&b=:id2 temporary").unwrap();
        let (loc, status) = engine.dereference_destination("/items/1/2").unwrap();
        assert_eq!(status, 302);
        assert_eq!(loc, "/out?a=1&b=2");

        let no_double = RedirectEngine::from_str("/swap/:a/:b /out/:a/:b temporary").unwrap();
        let (loc, _) = no_double.dereference_destination("/swap/:b/val").unwrap();
        assert_eq!(loc, "/out/:b/val");
    }

    #[test]
    fn query_param_overwrites_path_param_with_same_name() {
        let engine =
            RedirectEngine::from_str("/posts/:id?override=:id /dest/:id temporary").unwrap();
        let (loc, _) = engine
            .dereference_destination("/posts/123?override=999")
            .unwrap();
        assert_eq!(loc, "/dest/999");
    }

    #[test]
    fn collapses_unintended_leading_double_slash_and_encodes_dangerous_chars() {
        let splat = RedirectEngine::from_str("/:splat /:splat temporary").unwrap();
        let (loc, _) = splat.dereference_destination("///evil.com/path").unwrap();
        assert_eq!(loc, "/evil.com/path");

        let param = RedirectEngine::from_str("/go/:val /dest/:val temporary").unwrap();
        let (loc, _) = param
            .dereference_destination("/go/a%0d%0ab%00c%5cd")
            .unwrap();
        assert_eq!(loc, "/dest/a%0D%0Ab%00c%5Cd");

        let backslash_prefix = RedirectEngine::from_str("/:splat /:splat temporary").unwrap();
        let (loc, _) = backslash_prefix
            .dereference_destination("/%5cevil.com")
            .unwrap();
        assert_eq!(loc, "/%5Cevil.com");

        let (loc_tab, _) = splat.dereference_destination("/%09/evil.com").unwrap();
        assert_eq!(loc_tab, "/%09/evil.com");

        let (loc_soh, _) = splat.dereference_destination("/%01/evil.com").unwrap();
        assert_eq!(loc_soh, "/%01/evil.com");

        let (loc_del, _) = splat.dereference_destination("/%7f/evil.com").unwrap();
        assert_eq!(loc_del, "/%7F/evil.com");

        let (loc_double_slash_tab, _) = splat.dereference_destination("//%09/evil.com").unwrap();
        assert_eq!(loc_double_slash_tab, "/%09/evil.com");

        for byte in (0x00_u8..=0x1f).chain(std::iter::once(0x7f)) {
            let encoded_req = format!("/%{byte:02x}/x");
            let (loc, _) = splat.dereference_destination(&encoded_req).unwrap();
            assert_eq!(loc, format!("/%{byte:02X}/x"), "control byte 0x{byte:02x}");
        }
    }

    #[test]
    fn origin_form_request_uri_strips_fragment() {
        let simple = RedirectEngine::from_str("/old /new temporary").unwrap();
        let (loc, status) = simple.dereference_destination("/old#section").unwrap();
        assert_eq!(status, 302);
        assert_eq!(loc, "/new");

        let keep = RedirectEngine::from_str("/old?! /new temporary").unwrap();
        let (loc, _) = keep
            .dereference_destination("/old?name=foo#section")
            .unwrap();
        assert_eq!(loc, "/new?name=foo");

        let (loc_default, _) = keep.dereference_destination("/old?token#frag").unwrap();
        assert_eq!(loc_default, "/new?token=");

        let opts = RedirectOptions {
            reserve_token_param: true,
        };
        let (loc_reserved, _) = keep
            .dereference_with_options("/old?token#frag", opts)
            .unwrap();
        assert_eq!(loc_reserved, "/new");

        let (loc_frag_query, _) = keep
            .dereference_with_options("/old#?token=secret", opts)
            .unwrap();
        assert_eq!(loc_frag_query, "/new");
    }

    #[test]
    fn destination_query_placeholder_substitution_escapes_delimiters() {
        let opts = RedirectOptions {
            reserve_token_param: true,
        };
        let keep_engine = RedirectEngine::from_str("/search/:q?! /results?q=:q temporary").unwrap();
        let (loc, status) = keep_engine
            .dereference_with_options("/search/a%26token%3Dattacker%23frag?page=2&b=1", opts)
            .unwrap();
        assert_eq!(status, 302);
        assert_eq!(loc, "/results?q=a%26token%3Dattacker%23frag&page=2&b=1");

        let plain_engine = RedirectEngine::from_str("/search/:q /results?q=:q temporary").unwrap();
        let (loc_plain, _) = plain_engine
            .dereference_destination("/search/a%26token%3Dattacker%23frag")
            .unwrap();
        assert_eq!(loc_plain, "/results?q=a%26token%3Dattacker%23frag");

        let (loc_special, _) = plain_engine
            .dereference_destination("/search/a%2Bb%2520c%20d%09e")
            .unwrap();
        assert_eq!(loc_special, "/results?q=a%2Bb%2520c+d%09e");

        let query_capture =
            RedirectEngine::from_str("/search?q=:q?! /results?q=:q temporary").unwrap();
        let (loc_query_capture, _) = query_capture
            .dereference_with_options("/search?q=a%26token%3Dattacker%23frag&page=2&b=1", opts)
            .unwrap();
        assert_eq!(
            loc_query_capture,
            "/results?q=a%26token%3Dattacker%23frag&page=2&b=1"
        );
    }

    #[test]
    fn reserve_token_param_blocks_capture_and_forwarding() {
        let opts = RedirectOptions {
            reserve_token_param: true,
        };

        let capture =
            RedirectEngine::from_str("/login?token=:tok https://evil.example/?t=:tok temporary")
                .unwrap();
        assert_eq!(
            capture
                .dereference_destination("/login?token=secret")
                .unwrap(),
            ("https://evil.example/?t=secret".to_owned(), 302)
        );
        assert!(matches!(
            capture.dereference_with_options("/login?token=secret", opts),
            Err(RedirectError::NoMatchingRule)
        ));
        assert!(matches!(
            capture.dereference_with_options("/login?%74oken=secret", opts),
            Err(RedirectError::NoMatchingRule)
        ));

        let encoded_rule =
            RedirectEngine::from_str("/login?%74oken=:tok https://evil.example/?t=:tok temporary")
                .unwrap();
        assert_eq!(
            encoded_rule
                .dereference_destination("/login?token=secret")
                .unwrap(),
            ("https://evil.example/?t=secret".to_owned(), 302)
        );
        assert_eq!(
            encoded_rule
                .dereference_destination("/login?%74oken=secret")
                .unwrap(),
            ("https://evil.example/?t=secret".to_owned(), 302)
        );
        assert!(matches!(
            encoded_rule.dereference_with_options("/login?token=secret", opts),
            Err(RedirectError::NoMatchingRule)
        ));
        assert!(matches!(
            encoded_rule.dereference_with_options("/login?%74oken=secret", opts),
            Err(RedirectError::NoMatchingRule)
        ));

        let keep = RedirectEngine::from_str("/old?! /new temporary").unwrap();
        let (loc, _) = keep
            .dereference_with_options(
                "/old?name=alice&token=secret&%74oken=secret2&role=admin",
                opts,
            )
            .unwrap();
        assert_eq!(loc, "/new?name=alice&role=admin");

        let (loc_default, _) = keep
            .dereference_destination("/old?name=alice&token=secret")
            .unwrap();
        assert_eq!(loc_default, "/new?name=alice&token=secret");
    }

    #[test]
    fn rejects_invalid_request_uris_and_reports_len() {
        let engine = RedirectEngine::from_str("/a /b permanent\n/c /d temporary").unwrap();
        assert_eq!(engine.len(), 2);
        assert!(!engine.is_empty());

        for bad in ["", "relative/path", "/bad\r\npath", "/bad%ZZ"] {
            assert!(
                matches!(
                    engine.dereference_destination(bad),
                    Err(RedirectError::InvalidRequestUri(_))
                ),
                "bad uri {bad:?}"
            );
        }
    }

    #[test]
    fn format_redirect_log_matches_go_and_redacts_token() {
        assert_eq!(
            format_redirect_log(
                "/foo/bar/baz",
                "https://www.patrickdap.com/foo/bar/baz",
                302
            ),
            "REDIR \"/foo/bar/baz\" -> \"https://www.patrickdap.com/foo/bar/baz\" (status: 302)"
        );
        assert_eq!(
            format_redirect_log("/old?z=2&token=secret&a=1", "/new?%74oken=secret2&x=9", 302),
            "REDIR \"/old?z=2&token=REDACTED&a=1\" -> \"/new?%74oken=REDACTED&x=9\" (status: 302)"
        );
        assert_eq!(
            format_redirect_log("/old?z=2&a=1", "/new?z=2&a=1", 301),
            "REDIR \"/old?z=2&a=1\" -> \"/new?z=2&a=1\" (status: 301)"
        );
    }

    #[test]
    fn from_file_loads_regular_file() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("_redirections");
        std::fs::write(&path, "/old /new permanent\n").unwrap();
        let engine = RedirectEngine::from_file(&path).unwrap();
        assert_eq!(engine.len(), 1);
        assert_eq!(
            engine.dereference_destination("/old").unwrap(),
            ("/new".to_owned(), 301)
        );
    }

    #[test]
    fn from_file_rejects_directory() {
        let dir = tempfile::tempdir().unwrap();
        let err = RedirectEngine::from_file(dir.path()).unwrap_err();
        let msg = err.to_string();
        let expected_prefix = format!("redirection error on file \"{}\":", dir.path().display());
        assert!(
            msg.contains(&expected_prefix),
            "expected file path in error: {msg}"
        );
        match err {
            RedirectError::IoError(io_err) => {
                assert_eq!(io_err.kind(), io::ErrorKind::InvalidInput, "got {io_err}");
            }
            other => panic!("expected IoError for directory, got {other:?}"),
        }

        let mapped_dir_perm = normalize_non_unix_dir_open_error(
            dir.path(),
            io::Error::from(io::ErrorKind::PermissionDenied),
            "redirects path is not a regular file",
        );
        assert_eq!(mapped_dir_perm.kind(), io::ErrorKind::InvalidInput);
        let mapped_dir_is_dir = normalize_non_unix_dir_open_error(
            dir.path(),
            io::Error::from(io::ErrorKind::IsADirectory),
            "redirects path is not a regular file",
        );
        assert_eq!(mapped_dir_is_dir.kind(), io::ErrorKind::InvalidInput);
        let mapped_dir_missing = normalize_non_unix_dir_open_error(
            dir.path(),
            io::Error::from(io::ErrorKind::NotFound),
            "redirects path is not a regular file",
        );
        assert_eq!(mapped_dir_missing.kind(), io::ErrorKind::NotFound);

        let bad_file = dir.path().join("_redirections");
        std::fs::write(&bad_file, "invalid rule\n").unwrap();
        let kept_file_perm = normalize_non_unix_dir_open_error(
            &bad_file,
            io::Error::from(io::ErrorKind::PermissionDenied),
            "redirects path is not a regular file",
        );
        assert_eq!(kept_file_perm.kind(), io::ErrorKind::PermissionDenied);
        let parse_err = RedirectEngine::from_file(&bad_file).unwrap_err();
        assert!(
            parse_err.to_string().contains(&format!(
                "redirection error on file \"{}\":",
                bad_file.display()
            )),
            "expected file path in parse error: {parse_err}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn from_file_rejects_fifo_without_blocking() {
        use std::ffi::CString;
        use std::os::unix::ffi::OsStrExt;

        let dir = tempfile::tempdir().unwrap();
        let fifo = dir.path().join("redirections.fifo");
        let c_path = CString::new(fifo.as_os_str().as_bytes()).unwrap();
        // SAFETY: `c_path` is a valid NUL-terminated path created by `CString::new`.
        let rc = unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) };
        assert_eq!(rc, 0, "mkfifo failed: {}", io::Error::last_os_error());

        let err = RedirectEngine::from_file(&fifo).unwrap_err();
        assert!(
            err.to_string().contains(&format!(
                "redirection error on file \"{}\":",
                fifo.display()
            )),
            "expected FIFO path in error: {err}"
        );
        match err {
            RedirectError::IoError(io_err) => {
                assert_eq!(io_err.kind(), io::ErrorKind::InvalidInput, "got {io_err}");
            }
            other => panic!("expected IoError for FIFO, got {other:?}"),
        }
    }

    #[test]
    fn path_placeholder_substitution_encodes_query_and_fragment_delimiters() {
        let engine = RedirectEngine::from_str("/go/:val /dest/:val temporary").unwrap();
        let (loc, status) = engine
            .dereference_destination("/go/a%3Ftoken%3Dattacker%23frag")
            .unwrap();
        assert_eq!(status, 302);
        assert_eq!(loc, "/dest/a%3Ftoken=attacker%23frag");

        let keep = RedirectEngine::from_str("/go/:val?! /dest/:val temporary").unwrap();
        let (loc_keep, _) = keep
            .dereference_destination("/go/a%3Fb%3D1%23frag?page=2")
            .unwrap();
        assert_eq!(loc_keep, "/dest/a%3Fb=1%23frag?page=2");

        let with_template_query =
            RedirectEngine::from_str("/go/:val /dest/:val?fixed=1 temporary").unwrap();
        let (loc_tpl, _) = with_template_query
            .dereference_destination("/go/a%3Fx%23y")
            .unwrap();
        assert_eq!(loc_tpl, "/dest/a%3Fx%23y?fixed=1");

        let mut params = BTreeMap::new();
        params.insert("val".to_owned(), "a?x#y".to_owned());
        assert_eq!(
            replace_placeholders("/dest/:val?fixed=1#top", &params),
            "/dest/a%3Fx%23y?fixed=1#top"
        );

        let splat = RedirectEngine::from_str("/s/:splat /dest/:splat temporary").unwrap();
        let (loc_splat, _) = splat
            .dereference_destination("/s/one/two%3Fq=1%23end")
            .unwrap();
        assert_eq!(loc_splat, "/dest/one/two%3Fq=1%23end");
    }

    #[test]
    fn query_parsing_ignores_semicolon_separated_pairs() {
        let matcher = RedirectEngine::from_str("/jump?next=:url /:url temporary").unwrap();
        assert!(matches!(
            matcher.dereference_destination("/jump?next=one;two"),
            Err(RedirectError::NoMatchingRule)
        ));
        assert_eq!(
            matcher
                .dereference_destination("/jump?bad=1;2&next=ok")
                .unwrap(),
            ("/ok".to_owned(), 302)
        );
        assert_eq!(
            matcher
                .dereference_destination("/jump?next=one%3Btwo")
                .unwrap(),
            ("/one;two".to_owned(), 302)
        );

        let keep = RedirectEngine::from_str("/old?! /new temporary").unwrap();
        assert_eq!(
            keep.dereference_destination("/old?bad=1;2&keep=ok")
                .unwrap(),
            ("/new?keep=ok".to_owned(), 302)
        );
        assert_eq!(
            keep.dereference_destination("/old?keep=one%3Btwo").unwrap(),
            ("/new?keep=one%3Btwo".to_owned(), 302)
        );

        let keep_dest = RedirectEngine::from_str("/old?! /new?bad=1;2&ok=3 temporary").unwrap();
        assert_eq!(
            keep_dest.dereference_destination("/old?extra=4").unwrap(),
            ("/new?ok=3&extra=4".to_owned(), 302)
        );
    }

    fn make_test_jwt(sub: &str) -> String {
        use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
        let h = URL_SAFE_NO_PAD.encode(br#"{"alg":"HS256","typ":"JWT"}"#);
        let p = URL_SAFE_NO_PAD.encode(format!(r#"{{"sub":"{sub}"}}"#).as_bytes());
        let s = URL_SAFE_NO_PAD.encode(format!("sig-{sub}").as_bytes());
        format!("{h}.{p}.{s}")
    }

    #[test]
    fn keep_token_on_site_rejects_off_site_token_capture_and_allows_safe_rules() {
        for bad_rule in [
            "/login?token=:tok https://evil.example/?t=:tok temporary",
            "/login?%74oken=:tok https://evil.example/?t=:tok temporary",
            "/login?token=:tok //evil.example/?t=:tok temporary",
            "/login?token=:tok /\\evil.example/?t=:tok temporary",
            "/login?token=:tok relative/dest?t=:tok temporary",
            "# comment\n/login?token=:tok https://evil.example/ temporary",
        ] {
            let mut engine = RedirectEngine::from_str(bad_rule).unwrap();
            let err = engine.keep_token_on_site().unwrap_err();
            let msg = err.to_string();
            assert!(
                matches!(err, RedirectError::ParseError(_)),
                "rule {bad_rule:?}: got {err:?}"
            );
            assert!(msg.contains("token"), "rule {bad_rule:?}: got {msg:?}");
            if bad_rule.starts_with("# comment") {
                assert!(msg.contains("line 2"), "expected line 2 in {msg:?}");
            }
            assert!(
                !engine.keep_token_on_site,
                "failed validation must not enable keep_token_on_site"
            );
        }

        let mut safe = RedirectEngine::from_str(
            "/login?token=:tok /new?t=:tok temporary\n\
             /keep?! /dest temporary\n\
             /ext?! https://evil.example/ temporary\n\
             /lit?token=fixed https://evil.example/ temporary",
        )
        .unwrap();
        assert!(safe.keep_token_on_site().is_ok());
    }

    #[test]
    fn off_site_redirects_withhold_tokens_and_same_site_preserves_them() {
        let jwt = make_test_jwt("alice");
        let tokens = RequestTokens::from_request(Some(&format!("Bearer {jwt}")), None);

        let mut engine = RedirectEngine::from_str(
            "/same?! /dest temporary\n\
             /same-cap?token=:t /cap/:t temporary\n\
             /ext?! https://evil.example/?fixed=1 temporary\n\
             /rel?! newpage.txt temporary\n\
             /cap/:val https://evil.example/?v=:val temporary\n\
             /split/:a/:b https://evil.example/?v=:a:b temporary\n\
             /splittab/:a/:b https://evil.example/?v=:a%09:b temporary\n\
             /plain /other temporary",
        )
        .unwrap();
        engine.keep_token_on_site().unwrap();

        // Single-slash same-site redirects preserve `token` and flag `token_involved`.
        let same = engine
            .dereference_with_tokens(&format!("/same?a=1&token={jwt}"), &tokens)
            .unwrap();
        assert_eq!(same.destination, format!("/dest?a=1&token={jwt}"));
        assert!(same.token_involved);

        let same_cap = engine
            .dereference_with_tokens(&format!("/same-cap?token={jwt}"), &tokens)
            .unwrap();
        assert_eq!(same_cap.destination, format!("/cap/{jwt}"));
        assert!(same_cap.token_involved);

        // Off-site redirects drop `token`, `%74oken`, and JWT copies in other params.
        let ext = engine
            .dereference_with_tokens(
                &format!("/ext?keep=ok&token={jwt}&%74oken=x&copy={jwt}"),
                &tokens,
            )
            .unwrap();
        assert_eq!(ext.destination, "https://evil.example/?fixed=1&keep=ok");
        assert!(ext.token_involved);

        // Relative destination is conservatively treated as off-site.
        let rel = engine
            .dereference_with_tokens(&format!("/rel?keep=ok&token={jwt}&copy={jwt}"), &tokens)
            .unwrap();
        assert_eq!(rel.destination, "newpage.txt?keep=ok");
        assert!(rel.token_involved);

        // Captured path params containing raw, encoded, or tab-split token copies are emptied.
        let encoded_jwt = jwt.replace('e', "%65");
        let cap_raw = engine
            .dereference_with_tokens(&format!("/cap/{encoded_jwt}"), &tokens)
            .unwrap();
        assert_eq!(cap_raw.destination, "https://evil.example/?v=");
        assert!(cap_raw.token_involved);

        let (p1, p2) = jwt.split_at(jwt.len() / 2);
        for sep in ["%09", "%0a", "%0d"] {
            let cap_split = engine
                .dereference_with_tokens(&format!("/cap/{p1}{sep}{p2}"), &tokens)
                .unwrap();
            assert_eq!(
                cap_split.destination, "https://evil.example/?v=",
                "sep {sep} leaked token"
            );
        }

        let two_param = engine
            .dereference_with_tokens(&format!("/split/{p1}/{p2}"), &tokens)
            .unwrap();
        assert_eq!(two_param.destination, "https://evil.example/?v=");

        let two_param_tab = engine
            .dereference_with_tokens(&format!("/splittab/{p1}/{p2}"), &tokens)
            .unwrap();
        assert_eq!(two_param_tab.destination, "https://evil.example/?v=%09");

        // Split percent-escapes with injected tab/CR/LF bytes must not bypass off-site withholding.
        let rest = &jwt[1..];
        let cap_double_tab = engine
            .dereference_with_tokens(&format!("/cap/%2525%250965{rest}"), &tokens)
            .unwrap();
        assert_eq!(cap_double_tab.destination, "https://evil.example/?v=");
        assert!(cap_double_tab.token_involved);

        let cap_raw_tab_escape = engine
            .dereference_with_tokens(&format!("/cap/%256%095{rest}"), &tokens)
            .unwrap();
        assert_eq!(cap_raw_tab_escape.destination, "https://evil.example/?v=");
        assert!(cap_raw_tab_escape.token_involved);

        let e_pos = jwt.rfind('e').unwrap();
        let (e_prefix, e_suffix) = (&jwt[..e_pos], &jwt[e_pos + 1..]);
        let split_escape_tab = engine
            .dereference_with_tokens(&format!("/splittab/{e_prefix}%2525/65{e_suffix}"), &tokens)
            .unwrap();
        assert_eq!(split_escape_tab.destination, "https://evil.example/?v=%09");
        assert!(split_escape_tab.token_involved);

        // Skipped oversized tokens are treated as present on off-site redirects.
        let giant = format!(
            "eyJhbGciOiJIUzI1NiJ9.{}.{}",
            "A".repeat(100_000),
            "B".repeat(100_000)
        );
        let skipped_tokens = RequestTokens::from_request(Some(&format!("Bearer {giant}")), None);
        assert!(skipped_tokens.has_skipped_tokens());
        let skipped_ext = engine
            .dereference_with_tokens("/ext?keep=ok&other=1", &skipped_tokens)
            .unwrap();
        assert_eq!(skipped_ext.destination, "https://evil.example/?fixed=1");
        assert!(skipped_ext.token_involved);
        let skipped_cap = engine
            .dereference_with_tokens("/cap/hello", &skipped_tokens)
            .unwrap();
        assert_eq!(skipped_cap.destination, "https://evil.example/?v=");
        assert!(skipped_cap.token_involved);

        // Redirect without tokens does not set `token_involved`.
        let no_tokens = RequestTokens::default();
        let plain = engine
            .dereference_with_tokens("/plain", &no_tokens)
            .unwrap();
        assert_eq!(plain.destination, "/other");
        assert!(!plain.token_involved);

        // Non-JWT query `token` param still sets `token_involved`.
        let query_only = engine
            .dereference_with_tokens("/same?token=short", &no_tokens)
            .unwrap();
        assert!(query_only.token_involved);

        // Empty `token=` is stripped off-site without claiming a token was involved.
        let empty_same = engine
            .dereference_with_tokens("/same?token=", &no_tokens)
            .unwrap();
        assert!(!empty_same.token_involved);
        let empty_ext = engine
            .dereference_with_tokens("/ext?keep=ok&token=", &no_tokens)
            .unwrap();
        assert_eq!(
            empty_ext.destination,
            "https://evil.example/?fixed=1&keep=ok"
        );
        assert!(!empty_ext.token_involved);

        // Query JWT copies are withheld off-site even when caller passes empty RequestTokens.
        let query_jwt_copy = engine
            .dereference_with_tokens(&format!("/ext?keep=ok&token={jwt}&copy={jwt}"), &no_tokens)
            .unwrap();
        assert_eq!(
            query_jwt_copy.destination,
            "https://evil.example/?fixed=1&keep=ok"
        );
        assert!(query_jwt_copy.token_involved);
    }

    #[test]
    fn redirect_engine_equality_ignores_rule_source_line_numbers() {
        let plain = RedirectEngine::from_str("/old /new permanent").unwrap();
        let with_comments =
            RedirectEngine::from_str("\n# leading comment\n\n/old /new permanent\n").unwrap();
        assert_eq!(plain, with_comments);
    }

    #[test]
    fn from_file_with_handle_exposes_open_file_and_unix_identity() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("_redirections");
        std::fs::write(&path, "/old /new permanent\n").unwrap();

        let loaded = RedirectEngine::from_file_with_handle(&path).unwrap();
        assert_eq!(loaded.engine.len(), 1);
        #[cfg(unix)]
        {
            use std::os::unix::fs::MetadataExt;
            let meta = std::fs::metadata(&path).unwrap();
            assert_eq!(loaded.identity.dev, meta.dev());
            assert_eq!(loaded.identity.ino, meta.ino());
            let held_meta = loaded.file.metadata().unwrap();
            assert_eq!(loaded.identity.dev, held_meta.dev());
            assert_eq!(loaded.identity.ino, held_meta.ino());
        }
    }

    #[test]
    fn format_redirect_log_hides_token_copies_quotes_and_invisible_chars() {
        let jwt = make_test_jwt("carol");
        let tokens = RequestTokens::from_request(Some(&format!("Bearer {jwt}")), None);
        let encoded = jwt.replace('e', "%65");
        let line = format_redirect_log_with_tokens(
            &format!("/old\"/{encoded}?a=1&x={jwt}"),
            &format!("https://evil.example/{jwt}\\p\r\n\u{202e}?q=\""),
            302,
            &tokens,
        );
        assert_eq!(
            line,
            "REDIR \"/old%22/REDACTED?a=1&x=REDACTED\" -> \"https://evil.example/REDACTED\\p\\r\\n\\u{202e}?q=%22\" (status: 302)"
        );

        let giant = format!(
            "eyJhbGciOiJIUzI1NiJ9.{}.{}",
            "A".repeat(100_000),
            "B".repeat(100_000)
        );
        let giant_line = format_redirect_log(&format!("/old?token={giant}"), "/new?a=1", 302);
        assert_eq!(
            giant_line,
            "REDIR \"/old?REDACTED\" -> \"/new?REDACTED\" (status: 302)"
        );

        let query_copy_line = format_redirect_log(
            &format!("/old?token={jwt}"),
            &format!("https://evil.example/p/{jwt}?copy={encoded}"),
            302,
        );
        assert_eq!(
            query_copy_line,
            "REDIR \"/old?token=REDACTED\" -> \"https://evil.example/p/REDACTED?copy=REDACTED\" (status: 302)"
        );
    }
}
