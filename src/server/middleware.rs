use std::borrow::Cow;
use std::time::{Instant, SystemTime, UNIX_EPOCH};

use bytes::Bytes;
use http::header::{
    ACCEPT_ENCODING, ACCEPT_RANGES, ACCESS_CONTROL_ALLOW_HEADERS, ACCESS_CONTROL_ALLOW_METHODS,
    ACCESS_CONTROL_ALLOW_ORIGIN, ALLOW, AUTHORIZATION, CACHE_CONTROL, CONTENT_ENCODING,
    CONTENT_LENGTH, CONTENT_RANGE, CONTENT_TYPE, ETAG, HeaderName, HeaderValue, IF_NONE_MATCH,
    LOCATION, VARY, WWW_AUTHENTICATE, X_CONTENT_TYPE_OPTIONS,
};
use http::{HeaderMap, Method, Request, Response, StatusCode};
use hyper::body::Incoming;
use percent_encoding::percent_decode_str;

use crate::auth::{self, BasicAuthResult, JwtResult, RequestTokens};
use crate::http_util;
use crate::redirects::{
    RedirectError, RedirectMatch, RedirectOptions, format_redirect_log_with_tokens,
};
use crate::server::Server;
use crate::server::body::{
    AccessLogMeta, GzipOutcome, LoggedBody, ResponseBody, StreamingGzipBody, status_text,
};

pub(super) const INDEX_FILES: &[&str] = &["index.html", "index.htm"];
const NO_STORE_CACHE_CONTROL: &str = "private, no-store";
const BASIC_AUTH_CACHE_CONTROL: &str = "private, no-cache";
const REDIRECT_NO_STORE_CACHE_CONTROL: &str = "no-store";

enum PreconditionStep {
    Proceed(AppResponse),
    Respond(AppResponse),
}

pub(crate) enum DeferredPreconditions {
    None,
    GzipFile { mod_time: Option<SystemTime> },
}

pub(crate) struct AppResponse {
    pub(crate) status: StatusCode,
    pub(crate) headers: HeaderMap,
    pub(crate) body: ResponseBody,
    pub(crate) deferred_preconditions: DeferredPreconditions,
    pub(crate) skip_etag: bool,
}

impl AppResponse {
    pub(crate) fn new(status: StatusCode, headers: HeaderMap, body: ResponseBody) -> Self {
        Self {
            status,
            headers,
            body,
            deferred_preconditions: DeferredPreconditions::None,
            skip_etag: false,
        }
    }
}

pub(crate) fn set_header_str(headers: &mut HeaderMap, name: HeaderName, value: &str) {
    if let Ok(val) = HeaderValue::from_str(value) {
        headers.insert(name, val);
    }
}

pub(crate) fn set_header_bytes(headers: &mut HeaderMap, name: HeaderName, value: &[u8]) {
    if let Ok(val) = HeaderValue::from_bytes(value) {
        headers.insert(name, val);
    }
}

pub(crate) fn set_content_length(headers: &mut HeaderMap, len: u64) {
    set_header_str(headers, CONTENT_LENGTH, &len.to_string());
}

pub(crate) fn text_response(status: StatusCode, body: &'static [u8]) -> AppResponse {
    let mut headers = HeaderMap::new();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    set_content_length(&mut headers, body.len() as u64);
    AppResponse::new(
        status,
        headers,
        ResponseBody::Bytes(Bytes::from_static(body)),
    )
}

pub(crate) fn go_http_error(status: StatusCode, message: &str) -> AppResponse {
    let mut headers = HeaderMap::new();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    headers.insert(X_CONTENT_TYPE_OPTIONS, HeaderValue::from_static("nosniff"));
    let body = Bytes::from(format!("{message}\n"));
    set_content_length(&mut headers, body.len() as u64);
    AppResponse::new(status, headers, ResponseBody::Bytes(body))
}

pub(crate) fn collapse_leading_slashes(target: &str) -> String {
    let (path, query) = match target.find('?') {
        Some(idx) => (&target[..idx], &target[idx..]),
        None => (target, ""),
    };
    let trimmed = path.trim_start_matches(['/', '\\']);
    let mut out = String::with_capacity(target.len() + 1);
    out.push('/');
    for ch in trimmed.chars() {
        match ch {
            '\\' => out.push_str("%5C"),
            '\t' => out.push_str("%09"),
            '\n' => out.push_str("%0A"),
            '\r' => out.push_str("%0D"),
            _ => out.push(ch),
        }
    }
    out.push_str(query);
    out
}

pub(crate) fn has_dot_segment_for_platform(path: &str, windows: bool) -> bool {
    if windows {
        path.split(['/', '\\']).any(|seg| seg == "." || seg == "..")
    } else {
        path.split('/').any(|seg| seg == "." || seg == "..")
    }
}

fn has_dot_segment(path: &str) -> bool {
    has_dot_segment_for_platform(path, cfg!(windows))
}

fn is_same_site_redirect(destination: &str) -> bool {
    destination.starts_with('/')
        && !destination.starts_with("//")
        && !destination.starts_with("/\\")
}

fn escape_redirect_html(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for ch in input.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(ch),
        }
    }
    out
}

fn hex_escape_non_ascii(input: &str) -> Cow<'_, str> {
    if input.is_ascii() {
        return Cow::Borrowed(input);
    }
    const UPPER_HEX: &[u8; 16] = b"0123456789ABCDEF";
    let mut out = String::with_capacity(input.len() + 6);
    for &b in input.as_bytes() {
        if b >= 0x80 {
            out.push('%');
            out.push(UPPER_HEX[(b >> 4) as usize] as char);
            out.push(UPPER_HEX[(b & 0x0f) as usize] as char);
        } else {
            out.push(b as char);
        }
    }
    Cow::Owned(out)
}

pub(crate) fn redirect_response(
    method: &Method,
    status: StatusCode,
    location: &str,
) -> AppResponse {
    let encoded_location = hex_escape_non_ascii(location);
    let Ok(loc_value) = HeaderValue::from_str(&encoded_location) else {
        return go_http_error(
            StatusCode::INTERNAL_SERVER_ERROR,
            "invalid redirect location header",
        );
    };

    let mut headers = HeaderMap::new();
    headers.insert(LOCATION, loc_value);
    if method == Method::GET {
        let escaped = escape_redirect_html(&encoded_location);
        let body = Bytes::from(format!(
            "<a href=\"{escaped}\">{}</a>.\n\n",
            status_text(status)
        ));
        headers.insert(
            CONTENT_TYPE,
            HeaderValue::from_static("text/html; charset=utf-8"),
        );
        set_content_length(&mut headers, body.len() as u64);
        AppResponse::new(status, headers, ResponseBody::Bytes(body))
    } else {
        AppResponse::new(status, headers, ResponseBody::Empty)
    }
}

fn combined_header_values(headers: &HeaderMap, name: HeaderName) -> Option<Cow<'_, str>> {
    let mut iter = headers.get_all(name).iter();
    let first = iter.next()?.to_str().ok()?;
    let Some(second) = iter.next() else {
        return Some(Cow::Borrowed(first));
    };
    let second = second.to_str().ok()?;
    let mut combined = String::with_capacity(first.len() + 2 + second.len());
    combined.push_str(first);
    combined.push_str(", ");
    combined.push_str(second);
    for val in iter {
        let s = val.to_str().ok()?;
        combined.push_str(", ");
        combined.push_str(s);
    }
    Some(Cow::Owned(combined))
}

pub(crate) fn combined_accept_encoding(headers: &HeaderMap) -> Option<Cow<'_, str>> {
    let mut iter = headers
        .get_all(ACCEPT_ENCODING)
        .iter()
        .filter_map(|v| v.to_str().ok());
    let first = iter.next()?;
    let Some(second) = iter.next() else {
        return Some(Cow::Borrowed(first));
    };
    let mut combined = String::with_capacity(first.len() + 2 + second.len());
    combined.push_str(first);
    combined.push_str(", ");
    combined.push_str(second);
    for val in iter {
        combined.push_str(", ");
        combined.push_str(val);
    }
    Some(Cow::Owned(combined))
}

pub(crate) fn ensure_vary_accept_encoding(headers: &mut HeaderMap) {
    let already_present = headers
        .get_all(VARY)
        .iter()
        .filter_map(|v| v.to_str().ok())
        .flat_map(|s| s.split(','))
        .any(|tok| tok.trim().eq_ignore_ascii_case("accept-encoding"));
    if !already_present {
        headers.append(VARY, HeaderValue::from_static("Accept-Encoding"));
    }
}

fn unix_now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_secs() as i64)
        .unwrap_or(0)
}

fn build_response(
    mut app: AppResponse,
    method: &Method,
    meta: AccessLogMeta,
) -> Response<LoggedBody> {
    app.headers
        .entry(X_CONTENT_TYPE_OPTIONS)
        .or_insert(HeaderValue::from_static("nosniff"));
    if method == Method::HEAD {
        app.body = ResponseBody::Empty;
    }
    let body = LoggedBody::new(app.body, meta);
    let mut resp = Response::new(body);
    *resp.status_mut() = app.status;
    *resp.headers_mut() = app.headers;
    resp
}

impl Server {
    pub(crate) async fn handle_request(&self, req: Request<Incoming>) -> Response<LoggedBody> {
        let start = Instant::now();
        let method = req.method().clone();
        let version = req.version();
        let raw_path = req.uri().path().to_owned();
        let raw_query = req.uri().query().map(str::to_owned);
        let raw_uri = req
            .uri()
            .path_and_query()
            .map_or_else(|| raw_path.clone(), |pq| pq.as_str().to_owned());

        let auth_header = req
            .headers()
            .get(AUTHORIZATION)
            .map(|v| String::from_utf8_lossy(v.as_bytes()));
        let tokens = RequestTokens::from_request(auth_header.as_deref(), raw_query.as_deref());
        let log_url = tokens.hide_url_in(&raw_uri);
        let decoded_path = percent_decode_str(&raw_path).decode_utf8_lossy();

        let app = if method != Method::GET && method != Method::HEAD {
            let mut resp = text_response(StatusCode::METHOD_NOT_ALLOWED, b"405 method not allowed");
            resp.headers
                .insert(ALLOW, HeaderValue::from_static("GET, HEAD"));
            resp
        } else if has_dot_segment(&decoded_path) {
            // Reject `.` and `..` before auth and redirects so protected custom 404 pages stay hidden.
            go_http_error(StatusCode::NOT_FOUND, "404 not found")
        } else {
            self.run_etag_layer(
                &req,
                &method,
                &raw_path,
                raw_query.as_deref(),
                &raw_uri,
                &tokens,
            )
            .await
        };

        let meta = AccessLogMeta {
            method: method.clone(),
            url: log_url,
            version,
            status: app.status,
            start,
            logger: self.inner.logger.clone(),
        };
        build_response(app, &method, meta)
    }

    fn maybe_set_no_store(&self, headers: &mut HeaderMap) {
        if self.jwt_enabled() {
            headers.insert(
                CACHE_CONTROL,
                HeaderValue::from_static(NO_STORE_CACHE_CONTROL),
            );
        }
    }

    fn maybe_set_auth_cache_control(&self, headers: &mut HeaderMap) {
        if self.jwt_enabled() {
            headers.insert(
                CACHE_CONTROL,
                HeaderValue::from_static(NO_STORE_CACHE_CONTROL),
            );
        } else if self.inner.config.is_basic_auth_enabled() {
            headers.insert(
                CACHE_CONTROL,
                HeaderValue::from_static(BASIC_AUTH_CACHE_CONTROL),
            );
        }
    }

    pub(crate) fn maybe_set_token_redirect_no_store(
        &self,
        headers: &mut HeaderMap,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) {
        if self.jwt_enabled() && (!tokens.is_empty() || auth::url_has_token_param(raw_uri)) {
            headers.insert(
                CACHE_CONTROL,
                HeaderValue::from_static(REDIRECT_NO_STORE_CACHE_CONTROL),
            );
        }
    }

    fn maybe_set_cors(&self, headers: &mut HeaderMap) {
        if self.inner.config.cors_enabled {
            headers.insert(ACCESS_CONTROL_ALLOW_ORIGIN, HeaderValue::from_static("*"));
            headers.insert(
                ACCESS_CONTROL_ALLOW_METHODS,
                HeaderValue::from_static("GET, HEAD"),
            );
            headers.insert(
                ACCESS_CONTROL_ALLOW_HEADERS,
                HeaderValue::from_static("Content-Type"),
            );
        }
    }

    fn gzip_precondition_failed_response(&self) -> AppResponse {
        let mut resp = go_http_error(StatusCode::PRECONDITION_FAILED, "412 precondition failed");
        self.maybe_set_auth_cache_control(&mut resp.headers);
        self.maybe_set_cors(&mut resp.headers);
        ensure_vary_accept_encoding(&mut resp.headers);
        resp
    }

    fn resolve_deferred_gzip_preconditions(
        &self,
        req_headers: &HeaderMap,
        mut resp: AppResponse,
        deferred: DeferredPreconditions,
        wire_etag: Option<&str>,
    ) -> PreconditionStep {
        let DeferredPreconditions::GzipFile { mod_time } = deferred else {
            return PreconditionStep::Proceed(resp);
        };
        match http_util::evaluate_preconditions(req_headers, wire_etag, mod_time, true) {
            http_util::PreconditionOutcome::PreconditionFailed412 => {
                PreconditionStep::Respond(self.gzip_precondition_failed_response())
            }
            http_util::PreconditionOutcome::NotModified304 => {
                apply_not_modified(&mut resp);
                PreconditionStep::Respond(resp)
            }
            http_util::PreconditionOutcome::Proceed => PreconditionStep::Proceed(resp),
        }
    }

    async fn run_etag_layer(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let mut resp = self
            .run_gzip_layer(req, method, raw_path, raw_query, raw_uri, tokens)
            .await;

        if self.inner.config.etag_disabled
            || resp.skip_etag
            || !resp.status.is_success()
            || resp.status == StatusCode::PARTIAL_CONTENT
            || resp.headers.contains_key(ETAG)
            || self.inner.config.etag_max_size_bytes <= 0
        {
            return resp;
        }

        let Ok(max_size) = usize::try_from(self.inner.config.etag_max_size_bytes) else {
            return resp;
        };
        let Some(len) = resp.body.exact_len() else {
            return resp;
        };
        if len == 0 || len > max_size as u64 {
            return resp;
        }

        let body = std::mem::replace(&mut resp.body, ResponseBody::Empty);
        let bytes = match body.collect_bytes().await {
            Ok(bytes) => bytes,
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("unable to read response body: {err}")));
                let mut err_resp = go_http_error(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "internal error reading response body",
                );
                self.maybe_set_auth_cache_control(&mut err_resp.headers);
                return err_resp;
            }
        };

        if let Some(etag) = http_util::compute_strong_etag_within_limit(&bytes, max_size) {
            set_header_str(&mut resp.headers, ETAG, &etag);
            let if_none_match = combined_header_values(req.headers(), IF_NONE_MATCH);
            if http_util::outer_etag_matches(if_none_match.as_deref(), &etag) {
                apply_not_modified(&mut resp);
                return resp;
            }
        }

        resp.body = ResponseBody::Bytes(bytes);
        resp
    }

    async fn run_gzip_layer(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let resp = self
            .run_cors_layer(req, method, raw_path, raw_query, raw_uri, tokens)
            .await;
        self.apply_gzip_layer(req.headers(), method, resp, tokens)
            .await
    }

    pub(crate) async fn apply_gzip_layer(
        &self,
        req_headers: &HeaderMap,
        method: &Method,
        mut resp: AppResponse,
        tokens: &RequestTokens,
    ) -> AppResponse {
        if !self.inner.config.gzip_enabled {
            return resp;
        }

        ensure_vary_accept_encoding(&mut resp.headers);

        let accept_enc = combined_accept_encoding(req_headers);
        if !http_util::accepts_gzip(accept_enc.as_deref()) {
            return resp;
        }

        let content_type = resp.headers.get(CONTENT_TYPE).and_then(|v| v.to_str().ok());
        let has_content_encoding = resp.headers.contains_key(CONTENT_ENCODING);
        let has_content_range = resp.headers.contains_key(CONTENT_RANGE);
        let raw_len = resp.body.exact_len();
        let body_len = raw_len.map_or(usize::MAX, |n| usize::try_from(n).unwrap_or(usize::MAX));
        let is_head = method == Method::HEAD;

        if !http_util::should_gzip_response(
            &Method::GET,
            resp.status,
            content_type,
            has_content_encoding,
            has_content_range,
            body_len,
        ) {
            return resp;
        }

        let etag_max_size =
            (!self.inner.config.etag_disabled && !resp.skip_etag && resp.status.is_success())
                .then(|| usize::try_from(self.inner.config.etag_max_size_bytes).ok())
                .flatten()
                .filter(|&max| max > 0);

        let deferred = std::mem::replace(
            &mut resp.deferred_preconditions,
            DeferredPreconditions::None,
        );
        let body = std::mem::replace(&mut resp.body, ResponseBody::Empty);
        resp.headers
            .insert(CONTENT_ENCODING, HeaderValue::from_static("gzip"));
        resp.headers.remove(ACCEPT_RANGES);
        resp.headers.remove(ETAG);

        let Some(max_size) = etag_max_size else {
            let mut resp =
                match self.resolve_deferred_gzip_preconditions(req_headers, resp, deferred, None) {
                    PreconditionStep::Proceed(resp) => resp,
                    PreconditionStep::Respond(early) => return early,
                };
            resp.headers.remove(CONTENT_LENGTH);
            if !is_head {
                resp.body = ResponseBody::Gzip(Box::new(StreamingGzipBody::new(body)));
            }
            return resp;
        };

        match StreamingGzipBody::buffer_up_to(body, max_size).await {
            Ok(GzipOutcome::Buffered(compressed)) => {
                set_content_length(&mut resp.headers, compressed.len() as u64);
                let wire_etag = http_util::compute_strong_etag_within_limit(&compressed, max_size);
                if let Some(etag) = wire_etag.as_deref() {
                    set_header_str(&mut resp.headers, ETAG, etag);
                }
                let mut resp = match deferred {
                    DeferredPreconditions::GzipFile { .. } => {
                        match self.resolve_deferred_gzip_preconditions(
                            req_headers,
                            resp,
                            deferred,
                            wire_etag.as_deref(),
                        ) {
                            PreconditionStep::Proceed(resp) => resp,
                            PreconditionStep::Respond(early) => return early,
                        }
                    }
                    DeferredPreconditions::None => {
                        if let Some(etag) = wire_etag.as_deref() {
                            let if_none_match = combined_header_values(req_headers, IF_NONE_MATCH);
                            if http_util::outer_etag_matches(if_none_match.as_deref(), etag) {
                                apply_not_modified(&mut resp);
                                return resp;
                            }
                        }
                        resp
                    }
                };
                if is_head {
                    resp.body = ResponseBody::Empty;
                } else {
                    resp.body = ResponseBody::Bytes(compressed);
                }
                resp
            }
            Ok(GzipOutcome::Streaming(stream_body)) => {
                let mut resp = match self.resolve_deferred_gzip_preconditions(
                    req_headers,
                    resp,
                    deferred,
                    None,
                ) {
                    PreconditionStep::Proceed(resp) => resp,
                    PreconditionStep::Respond(early) => return early,
                };
                resp.headers.remove(CONTENT_LENGTH);
                if !is_head {
                    resp.body = ResponseBody::Gzip(stream_body);
                }
                resp
            }
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("gzip compression failed: {err}")));
                let mut err_resp = go_http_error(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    "internal error compressing response",
                );
                self.maybe_set_auth_cache_control(&mut err_resp.headers);
                err_resp
            }
        }
    }

    async fn run_cors_layer(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let mut resp = self
            .run_redirects_layer(req, method, raw_path, raw_query, raw_uri, tokens)
            .await;
        self.maybe_set_cors(&mut resp.headers);
        resp
    }

    async fn run_redirects_layer(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let decoded_path = percent_decode_str(raw_path).decode_utf8_lossy();
        if !self.inner.file_filter.is_path_filtered(&decoded_path) {
            if let Some(engine) = &self.inner.redirects {
                let match_result = if self.inner.redirects_reserve_token_param {
                    engine
                        .dereference_with_options(
                            raw_uri,
                            RedirectOptions {
                                reserve_token_param: true,
                            },
                        )
                        .and_then(|(destination, status_code)| {
                            let query_tokens = tokens.with_raw_query(raw_query.unwrap_or(""));
                            let token_involved = !query_tokens.is_empty()
                                || auth::url_has_token_param(raw_uri)
                                || auth::url_has_token_param(&destination);
                            if !is_same_site_redirect(&destination)
                                && (query_tokens.has_skipped_tokens()
                                    || query_tokens.contains_browser_reassembled(&destination)
                                    || auth::url_has_token_param(&destination))
                            {
                                return Err(RedirectError::NoMatchingRule);
                            }
                            Ok(RedirectMatch {
                                destination,
                                status_code,
                                token_involved,
                            })
                        })
                } else {
                    engine.dereference_with_tokens(raw_uri, tokens)
                };
                match match_result {
                    Ok(matched) => {
                        let status =
                            StatusCode::from_u16(matched.status_code).unwrap_or(StatusCode::FOUND);
                        self.inner.logger.log(&format_redirect_log_with_tokens(
                            raw_uri,
                            &matched.destination,
                            matched.status_code,
                            tokens,
                        ));
                        let mut resp = redirect_response(method, status, &matched.destination);
                        if matched.token_involved {
                            resp.headers.insert(
                                CACHE_CONTROL,
                                HeaderValue::from_static(REDIRECT_NO_STORE_CACHE_CONTROL),
                            );
                        }
                        return resp;
                    }
                    Err(RedirectError::NoMatchingRule) => {}
                    Err(err) => {
                        self.log_warning(tokens.hide_in(&format!("redirect error: {err}")));
                        let mut resp = go_http_error(
                            StatusCode::INTERNAL_SERVER_ERROR,
                            "internal server error",
                        );
                        self.maybe_set_no_store(&mut resp.headers);
                        return resp;
                    }
                }
            }

            for index in INDEX_FILES {
                if let Some(prefix) = raw_path.strip_suffix(index) {
                    let target = if prefix.is_empty() {
                        "/".to_owned()
                    } else {
                        collapse_leading_slashes(prefix)
                    };
                    let mut resp =
                        redirect_response(method, StatusCode::MOVED_PERMANENTLY, &target);
                    self.maybe_set_token_redirect_no_store(&mut resp.headers, raw_uri, tokens);
                    return resp;
                }
            }
        }

        self.route_dispatch(req, method, raw_path, raw_query, raw_uri, tokens)
            .await
    }

    pub(crate) async fn run_auth_then_serve(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let auth_header = req
            .headers()
            .get(AUTHORIZATION)
            .map(|v| String::from_utf8_lossy(v.as_bytes()));
        let auth_header = auth_header.as_deref();

        if self.inner.config.is_basic_auth_enabled()
            && let BasicAuthResult::Unauthorized {
                www_authenticate, ..
            } = auth::check_basic_auth(
                auth_header,
                &self.inner.config.username,
                &self.inner.config.password,
            )
        {
            let mut headers = HeaderMap::new();
            headers.insert(WWW_AUTHENTICATE, HeaderValue::from_static(www_authenticate));
            headers.insert(
                CACHE_CONTROL,
                HeaderValue::from_static(BASIC_AUTH_CACHE_CONTROL),
            );
            set_content_length(&mut headers, 0);
            return AppResponse::new(StatusCode::UNAUTHORIZED, headers, ResponseBody::Empty);
        }

        let decoded_url_path = percent_decode_str(raw_path).decode_utf8_lossy();
        if self.jwt_enabled() {
            match auth::validate_jwt_hs256(
                auth_header,
                raw_query,
                &decoded_url_path,
                &self.inner.config.jwt_signing_key,
                self.inner.config.validate_timed_jwt,
                unix_now(),
            ) {
                JwtResult::Unauthorized { warning, .. } => {
                    if let Some(msg) = warning {
                        self.log_warning(tokens.hide_in(&msg));
                    }
                    let mut resp = go_http_error(StatusCode::UNAUTHORIZED, "unauthorized");
                    self.maybe_set_no_store(&mut resp.headers);
                    return resp;
                }
                JwtResult::Authorized { log_message } => {
                    if let Some(msg) = log_message {
                        self.inner
                            .logger
                            .log(&auth::sanitize_log_text(&tokens.hide_in(&msg)));
                    }
                }
            }
        }

        let mut resp = if self.inner.file_filter.is_path_filtered(&decoded_url_path) {
            if self.has_custom_not_found_page() {
                self.serve_custom_not_found(req.headers(), method, tokens)
                    .await
            } else {
                go_http_error(StatusCode::NOT_FOUND, "404 not found")
            }
        } else {
            self.show_or_render(raw_path, raw_query, raw_uri, req.headers(), method, tokens)
                .await
        };
        self.maybe_set_auth_cache_control(&mut resp.headers);
        resp
    }
}

fn apply_not_modified(resp: &mut AppResponse) {
    resp.status = StatusCode::NOT_MODIFIED;
    resp.headers.remove(CONTENT_TYPE);
    resp.headers.remove(CONTENT_LENGTH);
    resp.headers.remove(ACCEPT_RANGES);
    resp.body = ResponseBody::Empty;
}
