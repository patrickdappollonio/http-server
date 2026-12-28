use std::collections::BTreeSet;
use std::ffi::{OsStr, OsString};
use std::fs;
use std::io::{self, SeekFrom, Write as _};
use std::path::{Path, PathBuf};
use std::time::SystemTime;

use bytes::Bytes;
use chrono::{DateTime, Local};
use http::header::{
    ACCEPT_RANGES, CACHE_CONTROL, CONTENT_DISPOSITION, CONTENT_RANGE, CONTENT_TYPE, ETAG, IF_MATCH,
    IF_RANGE, LAST_MODIFIED, RANGE,
};
use http::{HeaderMap, Method, Request, StatusCode};
use hyper::body::Incoming;
use percent_encoding::percent_decode_str;
use sha1::{Digest, Sha1};
use tokio::fs::File;
use tokio::io::{AsyncReadExt, AsyncSeekExt};

use crate::assets;
use crate::auth::{self, RequestTokens};
use crate::charset::SNIFF_LEN;
use crate::common;
use crate::ctype;
use crate::fileutil;
use crate::http_util::{
    ByteRange, PathResolveError, PreconditionOutcome, RangeResult, accepts_gzip, evaluate_if_range,
    evaluate_preconditions, format_content_range, format_unsatisfiable_content_range,
    generate_multipart_boundary, multipart_closing_boundary, multipart_content_length,
    multipart_content_type, multipart_part_header, parse_ranges, should_gzip_response,
};
use crate::markdown::{self, ALLOWED_INDEX_FILES};
use crate::renderer::{self, FileEntry, RenderConfig, RenderError};
use crate::server::Server;
use crate::server::body::{FileRangeBody, MultipartFileBody, ResponseBody};
use crate::server::middleware::{
    AppResponse, DeferredPreconditions, INDEX_FILES, collapse_leading_slashes,
    combined_accept_encoding, go_http_error, redirect_response, set_content_length,
    set_header_bytes, set_header_str, text_response,
};
use crate::sort;
use crate::templates::{PageContext, encode_url_path_bytes, render_page};

const STATIC_ASSET_CACHE_CONTROL: &str = "public, max-age=31536000";
const MAX_MARKDOWN_READ_BYTES: u64 = 16 * 1024 * 1024;
const ETAG_HASH_CHUNK_SIZE: usize = 64 * 1024;

impl Server {
    pub(crate) async fn route_dispatch(
        &self,
        req: &Request<Incoming>,
        method: &Method,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        tokens: &RequestTokens,
    ) -> AppResponse {
        if raw_path == self.inner.health_path {
            return text_response(StatusCode::OK, b"OK");
        }

        if raw_path == self.inner.assets_url_prefix {
            return redirect_response(
                method,
                StatusCode::MOVED_PERMANENTLY,
                &self.inner.assets_url_prefix_slash,
            );
        }

        if let Some(rel) = raw_path.strip_prefix(&self.inner.assets_url_prefix_slash) {
            return self.serve_assets(rel, method, req.headers());
        }

        if self.inner.path_prefix != "/" {
            if raw_path == "/" {
                return redirect_response(method, StatusCode::FOUND, &self.inner.path_prefix);
            }
            if raw_path == self.inner.path_prefix_no_slash {
                return redirect_response(
                    method,
                    StatusCode::MOVED_PERMANENTLY,
                    &self.inner.path_prefix,
                );
            }
        }

        if raw_path.starts_with(&self.inner.path_prefix) {
            return self
                .run_auth_then_serve(req, method, raw_path, raw_query, raw_uri, tokens)
                .await;
        }

        go_http_error(StatusCode::NOT_FOUND, "404 page not found")
    }

    fn serve_assets(
        &self,
        rel_encoded: &str,
        method: &Method,
        req_headers: &HeaderMap,
    ) -> AppResponse {
        let mut resp = self.serve_assets_inner(rel_encoded, method, req_headers);
        set_header_str(&mut resp.headers, CACHE_CONTROL, STATIC_ASSET_CACHE_CONTROL);
        resp
    }

    fn serve_assets_inner(
        &self,
        rel_encoded: &str,
        method: &Method,
        req_headers: &HeaderMap,
    ) -> AppResponse {
        let Ok(decoded) = percent_decode_str(rel_encoded).decode_utf8() else {
            return go_http_error(StatusCode::NOT_FOUND, "404 page not found");
        };
        let rel = decoded.as_ref();
        if rel.contains('\0') || rel.split('/').any(|seg| seg == "..") {
            return go_http_error(StatusCode::NOT_FOUND, "404 page not found");
        }

        if rel.is_empty() || rel.ends_with('/') {
            return embedded_dir_listing(rel);
        }

        if let Some(data) = assets::get(rel) {
            let ct = asset_content_type(rel, &data);
            return serve_bytes(method, data.as_ref(), ct.as_deref(), req_headers);
        }

        if embedded_dir_exists(rel) {
            let target = format!("{}{rel}/", self.inner.assets_url_prefix_slash);
            return redirect_response(method, StatusCode::MOVED_PERMANENTLY, &target);
        }

        go_http_error(StatusCode::NOT_FOUND, "404 page not found")
    }

    pub(crate) fn has_custom_not_found_page(&self) -> bool {
        !self.inner.config.custom_not_found_page.is_empty()
    }

    pub(crate) async fn serve_custom_not_found(
        &self,
        req_headers: &HeaderMap,
        method: &Method,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let status = StatusCode::from_u16(
            u16::try_from(self.inner.config.custom_not_found_status_code).unwrap_or(0),
        )
        .ok()
        .filter(|s| s.as_u16() != 0)
        .unwrap_or(StatusCode::NOT_FOUND);
        let root = self.inner.root_path.clone();
        let page = PathBuf::from(&self.inner.config.custom_not_found_page);
        let filter = self.inner.file_filter.clone();
        let open_res =
            tokio::task::spawn_blocking(move || filter.open_custom_not_found(&root, &page)).await;
        let (std_file, meta, _resolved) = match open_res {
            Ok(Ok(opened)) => opened,
            Ok(Err(err)) => {
                self.log_warning(tokens.hide_in(&format!(
                    "unable to open custom 404 page {:?}: {err}",
                    self.inner.config.custom_not_found_page
                )));
                return go_http_error(StatusCode::NOT_FOUND, "404 not found");
            }
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("custom 404 task failed: {err}")));
                return go_http_error(StatusCode::NOT_FOUND, "404 not found");
            }
        };
        let custom_path = Path::new(&self.inner.config.custom_not_found_page);
        self.serve_file(
            Some(status),
            File::from_std(std_file),
            meta,
            custom_path,
            req_headers,
            method,
            tokens,
        )
        .await
    }

    pub(crate) async fn show_or_render(
        &self,
        raw_path: &str,
        raw_query: Option<&str>,
        raw_uri: &str,
        req_headers: &HeaderMap,
        method: &Method,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let rel_encoded = raw_path
            .strip_prefix(&self.inner.path_prefix)
            .unwrap_or(raw_path);
        let rel_bytes = percent_decode_str(rel_encoded).collect::<Vec<u8>>();

        let root_for_resolve = self.inner.root_path.clone();
        let rel_for_resolve = rel_bytes.clone();
        let filter_for_resolve = self.inner.file_filter.clone();
        let resolve_res = tokio::task::spawn_blocking(move || {
            let outcome =
                filter_for_resolve.open_contained_bytes(&root_for_resolve, &rel_for_resolve);
            let attempted = outcome
                .is_err()
                .then(|| display_attempted_path(&root_for_resolve, &rel_for_resolve));
            (outcome, attempted)
        })
        .await;

        let (outcome, attempted) = match resolve_res {
            Ok(pair) => pair,
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("path resolution task failed: {err}")));
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to stat directory -- see application logs for more information",
                );
            }
        };

        let (std_file, meta, resolved) = match outcome {
            Ok(opened) => opened,
            Err(err @ (PathResolveError::Escape | PathResolveError::Forbidden)) => {
                let attempted = attempted.unwrap_or_default();
                self.log_warning(
                    tokens.hide_in(&format!("refused access to path {attempted}: {err}")),
                );
                if self.has_custom_not_found_page() {
                    return self
                        .serve_custom_not_found(req_headers, method, tokens)
                        .await;
                }
                return text_response(StatusCode::NOT_FOUND, b"404 not found");
            }
            Err(PathResolveError::NotFound) => {
                let attempted = attempted.unwrap_or_default();
                self.log_warning(tokens.hide_in(&format!(
                    "attempted to access non-existent path: {attempted}"
                )));
                if self.has_custom_not_found_page() {
                    return self
                        .serve_custom_not_found(req_headers, method, tokens)
                        .await;
                }
                return text_response(StatusCode::NOT_FOUND, b"404 not found");
            }
            Err(PathResolveError::Io(err)) if err.kind() == io::ErrorKind::InvalidInput => {
                let attempted = attempted.unwrap_or_default();
                self.log_warning(
                    tokens.hide_in(&format!("unable to open file {attempted:?}: {err}")),
                );
                return go_http_error(StatusCode::INTERNAL_SERVER_ERROR, "internal server error");
            }
            Err(PathResolveError::Io(err)) => {
                let attempted = attempted.unwrap_or_default();
                self.log_warning(
                    tokens.hide_in(&format!("unable to stat directory {attempted:?}: {err}")),
                );
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to stat directory -- see application logs for more information",
                );
            }
        };

        if meta.is_dir() {
            if !raw_path.ends_with('/') {
                let target = collapse_leading_slashes(&format!("{raw_path}/"));
                let mut resp = redirect_response(method, StatusCode::MOVED_PERMANENTLY, &target);
                self.maybe_set_token_redirect_no_store(&mut resp.headers, raw_uri, tokens);
                return resp;
            }
            return self
                .walk(
                    std_file,
                    &resolved,
                    &rel_bytes,
                    raw_path,
                    raw_query,
                    req_headers,
                    method,
                    tokens,
                )
                .await;
        }

        let requested_path = build_requested_path(&self.inner.root_path, &rel_bytes);
        let file = File::from_std(std_file);
        if !self.inner.config.disable_markdown
            && let Some(req_name) = requested_filename(&rel_bytes)
            && is_markdown_path(Path::new(&req_name))
        {
            let base = req_name.to_str().unwrap_or("");
            if self.inner.config.full_markdown_render || ALLOWED_INDEX_FILES.contains(&base) {
                return self
                    .serve_markdown(
                        file,
                        meta,
                        &requested_path,
                        raw_path,
                        req_headers,
                        method,
                        tokens,
                    )
                    .await;
            }
        }

        self.serve_file(
            None,
            file,
            meta,
            &requested_path,
            req_headers,
            method,
            tokens,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn walk(
        &self,
        dir_file: fs::File,
        dir_path: &Path,
        rel_bytes: &[u8],
        raw_path: &str,
        raw_query: Option<&str>,
        req_headers: &HeaderMap,
        method: &Method,
        tokens: &RequestTokens,
    ) -> AppResponse {
        for index in INDEX_FILES {
            if self.inner.file_filter.is_filtered(index) {
                continue;
            }
            let index_rel = join_rel_bytes(rel_bytes, index.as_bytes());
            match self.open_contained_blocking(index_rel).await {
                Ok(Ok((std_file, meta, _canon))) => {
                    if meta.is_dir() {
                        continue;
                    }
                    if !meta.is_file() {
                        let attempted = dir_path.join(index);
                        self.log_warning(tokens.hide_in(&format!(
                            "refused access to index path {attempted:?}: not a regular file"
                        )));
                        if self.has_custom_not_found_page() {
                            return self
                                .serve_custom_not_found(req_headers, method, tokens)
                                .await;
                        }
                        return text_response(StatusCode::NOT_FOUND, b"404 not found");
                    }
                    let req_path = build_requested_path(
                        &self.inner.root_path,
                        &join_rel_bytes(rel_bytes, index.as_bytes()),
                    );
                    return self
                        .serve_file(
                            None,
                            File::from_std(std_file),
                            meta,
                            &req_path,
                            req_headers,
                            method,
                            tokens,
                        )
                        .await;
                }
                Ok(Err(PathResolveError::NotFound)) => {}
                Ok(Err(err @ (PathResolveError::Escape | PathResolveError::Forbidden))) => {
                    let attempted = dir_path.join(index);
                    self.log_warning(tokens.hide_in(&format!(
                        "refused access to path {}: {err}",
                        attempted.display()
                    )));
                    if self.has_custom_not_found_page() {
                        return self
                            .serve_custom_not_found(req_headers, method, tokens)
                            .await;
                    }
                    return text_response(StatusCode::NOT_FOUND, b"404 not found");
                }
                Ok(Err(PathResolveError::Io(err))) => {
                    let attempted = dir_path.join(index);
                    self.log_warning(
                        tokens.hide_in(&format!("unable to open file {attempted:?}: {err}")),
                    );
                    return text_response(
                        StatusCode::INTERNAL_SERVER_ERROR,
                        b"unable to open file -- see application logs for more information",
                    );
                }
                Err(err) => {
                    self.log_warning(
                        tokens.hide_in(&format!("index resolution task failed: {err}")),
                    );
                    return text_response(
                        StatusCode::INTERNAL_SERVER_ERROR,
                        b"unable to open file -- see application logs for more information",
                    );
                }
            }
        }

        if self.inner.config.disable_directory_list {
            return text_response(StatusCode::NOT_FOUND, b"404 not found");
        }

        let scan_root = self.inner.root_path.clone();
        let rel_for_scan = rel_bytes.to_vec();
        let filter = self.inner.file_filter.clone();
        let read_res = tokio::task::spawn_blocking(move || {
            read_filtered_dir_entries(dir_file, &scan_root, &rel_for_scan, &filter)
        })
        .await;

        let mut entries = match read_res {
            Ok(Ok(entries)) => entries,
            Ok(Err(DirReadError::Open(err))) if err.kind() == io::ErrorKind::NotFound => {
                self.log_warning(tokens.hide_in(&format!(
                    "attempted to access non-existent path: {}",
                    dir_path.display()
                )));
                return text_response(StatusCode::NOT_FOUND, b"404 not found");
            }
            Ok(Err(DirReadError::Open(err))) => {
                self.log_warning(
                    tokens.hide_in(&format!("unable to open directory {dir_path:?}: {err}")),
                );
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to open directory -- see application logs for more information",
                );
            }
            Ok(Err(DirReadError::Read(err))) => {
                self.log_warning(
                    tokens.hide_in(&format!("unable to read directory {dir_path:?}: {err}")),
                );
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to read directory -- see application logs for more information",
                );
            }
            Ok(Err(DirReadError::Stat(name, err))) => {
                self.log_warning(tokens.hide_in(&format!("unable to stat file {name:?}: {err}")));
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to stat file -- see application logs for more information",
                );
            }
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("directory listing task failed: {err}")));
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to read directory -- see application logs for more information",
                );
            }
        };

        sort::sort_folders_first(&mut entries, |e| (e.is_dir, e.name.as_str()));

        let decoded_bytes: Vec<u8> = percent_decode_str(raw_path).collect();
        let current_bytes = clean_dir_url_bytes(&decoded_bytes);
        let parent_bytes = parent_url_bytes(self.inner.path_prefix.as_bytes(), &current_bytes);
        let current_path = String::from_utf8_lossy(&current_bytes).into_owned();
        let parent = String::from_utf8_lossy(&parent_bytes).into_owned();
        if let Some(output_name) = raw_query.and_then(|q| auth::query_param(q, "output"))
            && !output_name.is_empty()
            && !output_name.eq_ignore_ascii_case("html")
        {
            return self.render_alt_output(&output_name, &current_path, &parent, &entries, tokens);
        }

        let markdown_content = if !self.inner.config.disable_markdown {
            match self
                .find_and_render_readme(rel_bytes, &entries, tokens)
                .await
            {
                Ok(html) => html,
                Err(err) => {
                    self.log_warning(
                        tokens.hide_in(&format!("unable to generate markdown: {err}")),
                    );
                    return text_response(
                        StatusCode::INTERNAL_SERVER_ERROR,
                        b"unable to generate markdown for current directory -- see application logs for more information",
                    );
                }
            }
        } else {
            String::new()
        };

        let raw_current_path = std::str::from_utf8(&current_bytes)
            .err()
            .map(|_| current_bytes.clone());
        let ctx = PageContext {
            version: self.inner.config.version.clone(),
            page_title: self.inner.config.page_title.clone(),
            directory_root_path: self.inner.path_prefix.clone(),
            current_path,
            raw_current_path,
            asset_prefix: self.inner.assets_url_prefix.clone(),
            custom_css: self.inner.config.custom_css_url(),
            banner_html: self.inner.banner_html.clone(),
            is_root: self.inner.path_prefix.as_bytes() == current_bytes.as_slice(),
            up_directory: encode_url_path_bytes(&parent_bytes),
            files: entries,
            should_render_files: !self.inner.config.hide_files_in_markdown,
            hide_links: self.inner.config.hide_links,
            disable_markdown: self.inner.config.disable_markdown,
            markdown_before_dir: self.inner.config.markdown_before_dir,
            markdown_content,
        };
        html_response(render_page(&ctx))
    }

    fn render_alt_output(
        &self,
        output_name: &str,
        current_path: &str,
        parent_path: &str,
        entries: &[FileEntry],
        tokens: &RequestTokens,
    ) -> AppResponse {
        let format = match renderer::parse_format(output_name) {
            Ok(fmt) => fmt,
            Err(RenderError::UnsupportedFormat(_)) => {
                self.log_warning(tokens.hide_in(&format!(
                    "unsupported output format: unsupported output format: {output_name}"
                )));
                let msg = format!(
                    "unsupported output format: {output_name:?} (supported formats: html, {})",
                    renderer::supported_formats_string()
                );
                let mut headers = HeaderMap::new();
                headers.insert(
                    CONTENT_TYPE,
                    http::HeaderValue::from_static("text/plain; charset=utf-8"),
                );
                let body = Bytes::from(msg);
                set_content_length(&mut headers, body.len() as u64);
                return AppResponse::new(
                    StatusCode::BAD_REQUEST,
                    headers,
                    ResponseBody::Bytes(body),
                );
            }
            Err(err) => {
                self.log_warning(
                    tokens.hide_in(&format!("error rendering directory listing: {err}")),
                );
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"error rendering directory listing -- see application logs for more information",
                );
            }
        };

        let render_cfg = RenderConfig {
            current_path: current_path.to_owned(),
            parent_path: parent_path.to_owned(),
        };
        match renderer::render(format, &render_cfg, entries) {
            Ok(rendered) => {
                let mut headers = HeaderMap::new();
                set_header_str(&mut headers, CONTENT_TYPE, rendered.content_type);
                set_content_length(&mut headers, rendered.body.len() as u64);
                AppResponse::new(
                    StatusCode::OK,
                    headers,
                    ResponseBody::Bytes(Bytes::from(rendered.body)),
                )
            }
            Err(err) => {
                self.log_warning(
                    tokens.hide_in(&format!("error rendering directory listing: {err}")),
                );
                text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"error rendering directory listing -- see application logs for more information",
                )
            }
        }
    }

    async fn find_and_render_readme(
        &self,
        rel_bytes: &[u8],
        entries: &[FileEntry],
        tokens: &RequestTokens,
    ) -> io::Result<String> {
        let mut found: Option<(File, fs::Metadata, PathBuf)> = None;
        for entry in entries {
            if entry.is_dir || !ALLOWED_INDEX_FILES.contains(&entry.name.as_str()) {
                continue;
            }
            let cand_rel = join_rel_bytes(rel_bytes, entry.name.as_bytes());
            match self.open_contained_blocking(cand_rel).await {
                Ok(Ok((std_file, meta, path))) if meta.is_file() => {
                    found = Some((File::from_std(std_file), meta, path));
                    break;
                }
                Ok(Ok(_)) => continue,
                Ok(Err(
                    PathResolveError::NotFound
                    | PathResolveError::Escape
                    | PathResolveError::Forbidden,
                )) => {
                    continue;
                }
                Ok(Err(PathResolveError::Io(err))) => return Err(err),
                Err(err) => return Err(io::Error::other(err)),
            }
        }

        let Some((file, meta, path)) = found else {
            return Ok(String::new());
        };
        let Some(raw) = read_open_regular_file(file, &meta, MAX_MARKDOWN_READ_BYTES).await? else {
            self.log_warning(tokens.hide_in(&format!(
                "markdown README exceeds {MAX_MARKDOWN_READ_BYTES} bytes limit, skipping inline render: {path:?}"
            )));
            return Ok(String::new());
        };
        let text = String::from_utf8_lossy(&raw);
        Ok(markdown::render_markdown_with_options(
            &text,
            &self.inner.mermaid_asset_url,
            self.inner.config.markdown_allow_html,
        ))
    }

    #[allow(clippy::too_many_arguments)]
    async fn serve_markdown(
        &self,
        mut file: File,
        meta: fs::Metadata,
        requested_path: &Path,
        raw_path: &str,
        req_headers: &HeaderMap,
        method: &Method,
        tokens: &RequestTokens,
    ) -> AppResponse {
        let raw = match read_open_regular_file_ref(&mut file, &meta, MAX_MARKDOWN_READ_BYTES).await
        {
            Ok(Some(raw)) => raw,
            Ok(None) => {
                self.log_warning(tokens.hide_in(&format!(
                    "markdown file exceeds {MAX_MARKDOWN_READ_BYTES} bytes limit, serving as plain file: {requested_path:?}"
                )));
                return self
                    .serve_file(
                        None,
                        file,
                        meta,
                        requested_path,
                        req_headers,
                        method,
                        tokens,
                    )
                    .await;
            }
            Err(err) => {
                self.log_warning(tokens.hide_in(&format!("unable to generate markdown: {err}")));
                return text_response(
                    StatusCode::INTERNAL_SERVER_ERROR,
                    b"unable to generate markdown for current directory -- see application logs for more information",
                );
            }
        };
        let text = String::from_utf8_lossy(&raw);
        let markdown_content = markdown::render_markdown_with_options(
            &text,
            &self.inner.mermaid_asset_url,
            self.inner.config.markdown_allow_html,
        );
        let decoded_bytes: Vec<u8> = percent_decode_str(raw_path).collect();
        let current_bytes = common::posix_path_join_bytes(&[&decoded_bytes]);
        let parent_bytes = parent_url_bytes(self.inner.path_prefix.as_bytes(), &current_bytes);
        let current_path = String::from_utf8_lossy(&current_bytes).into_owned();
        let raw_current_path = std::str::from_utf8(&current_bytes)
            .err()
            .map(|_| current_bytes.clone());

        let ctx = PageContext {
            version: self.inner.config.version.clone(),
            page_title: self.inner.config.page_title.clone(),
            directory_root_path: self.inner.path_prefix.clone(),
            current_path,
            raw_current_path,
            asset_prefix: self.inner.assets_url_prefix.clone(),
            custom_css: self.inner.config.custom_css_url(),
            banner_html: self.inner.banner_html.clone(),
            is_root: self.inner.path_prefix.as_bytes() == current_bytes.as_slice(),
            up_directory: encode_url_path_bytes(&parent_bytes),
            files: Vec::new(),
            should_render_files: false,
            hide_links: self.inner.config.hide_links,
            disable_markdown: false,
            markdown_before_dir: self.inner.config.markdown_before_dir,
            markdown_content,
        };
        html_response(render_page(&ctx))
    }

    #[allow(clippy::too_many_arguments)]
    async fn serve_file(
        &self,
        status_override: Option<StatusCode>,
        mut file: File,
        meta: fs::Metadata,
        location: &Path,
        req_headers: &HeaderMap,
        method: &Method,
        tokens: &RequestTokens,
    ) -> AppResponse {
        if let Err(err) = file.seek(SeekFrom::Start(0)).await {
            self.log_warning(tokens.hide_in(&format!("unable to seek file {location:?}: {err}")));
            return go_http_error(StatusCode::INTERNAL_SERVER_ERROR, "internal server error");
        }
        let size = meta.len();
        let size_i64 = i64::try_from(size).unwrap_or(i64::MAX);
        let mod_time = meta
            .modified()
            .ok()
            .filter(|t| *t != SystemTime::UNIX_EPOCH);

        let mut sample = [0_u8; SNIFF_LEN];
        let mut filled = 0;
        while filled < sample.len() {
            match file.read(&mut sample[filled..]).await {
                Ok(0) => break,
                Ok(n) => filled += n,
                Err(err) => {
                    self.log_warning(
                        tokens.hide_in(&format!("unable to read file {location:?}: {err}")),
                    );
                    return go_http_error(
                        StatusCode::INTERNAL_SERVER_ERROR,
                        "internal server error",
                    );
                }
            }
        }

        let location_str = location.to_string_lossy();
        let content_type = ctype::content_type_for_file(&location_str, &sample[..filled])
            .unwrap_or_else(|| ctype::detect_content_type(&sample[..filled]).to_owned());

        let mut headers = HeaderMap::new();
        set_header_str(&mut headers, CONTENT_TYPE, &content_type);
        if fileutil::should_force_download(
            &location_str,
            &self.inner.config.force_download_extensions,
            &self.inner.config.skip_force_download_files,
        ) {
            let filename = location.file_name().unwrap_or_default();
            let disposition = format_content_disposition(filename);
            set_header_bytes(&mut headers, CONTENT_DISPOSITION, &disposition);
        }
        if let Some(mt) = mod_time {
            set_header_str(&mut headers, LAST_MODIFIED, &httpdate::fmt_http_date(mt));
        }
        headers.insert(ACCEPT_RANGES, http::HeaderValue::from_static("bytes"));

        let max_etag_size =
            (!self.inner.config.etag_disabled && status_override.is_none() && size > 0)
                .then(|| u64::try_from(self.inner.config.etag_max_size_bytes).ok())
                .flatten()
                .filter(|&max| max > 0 && size <= max);
        let file_etag = if let Some(max_size) = max_etag_size {
            match hash_file_etag(&mut file, &sample[..filled], max_size).await {
                Ok(etag) => etag,
                Err(err) => {
                    self.log_warning(
                        tokens.hide_in(&format!("unable to read file {location:?}: {err}")),
                    );
                    return go_http_error(
                        StatusCode::INTERNAL_SERVER_ERROR,
                        "internal server error",
                    );
                }
            }
        } else {
            None
        };
        if let Some(etag) = file_etag.as_deref() {
            set_header_str(&mut headers, ETAG, etag);
        }

        let gzip_eligible = status_override.is_none()
            && self.inner.config.gzip_enabled
            && accepts_gzip(combined_accept_encoding(req_headers).as_deref())
            && should_gzip_response(
                &Method::GET,
                StatusCode::OK,
                Some(content_type.as_str()),
                false,
                false,
                usize::try_from(size).unwrap_or(usize::MAX),
            );
        let defer_if_match = gzip_eligible
            && req_headers.contains_key(IF_MATCH)
            && !has_effective_range(
                method,
                req_headers,
                file_etag.as_deref(),
                mod_time,
                size_i64,
            );

        let decision = if status_override.is_some() || defer_if_match {
            ServeDecision::Full
        } else {
            check_preconditions_and_range(
                method,
                req_headers,
                file_etag.as_deref(),
                mod_time,
                size_i64,
            )
        };
        match decision {
            ServeDecision::NotModified => {
                headers.remove(CONTENT_TYPE);
                headers.remove(ACCEPT_RANGES);
                AppResponse::new(StatusCode::NOT_MODIFIED, headers, ResponseBody::Empty)
            }
            ServeDecision::PreconditionFailed => {
                go_http_error(StatusCode::PRECONDITION_FAILED, "412 precondition failed")
            }
            ServeDecision::Unsatisfiable => {
                let mut err_resp = go_http_error(
                    StatusCode::RANGE_NOT_SATISFIABLE,
                    "416 range not satisfiable",
                );
                set_header_str(
                    &mut err_resp.headers,
                    CONTENT_RANGE,
                    &format_unsatisfiable_content_range(size_i64),
                );
                err_resp
            }
            ServeDecision::SingleRange(range) => {
                set_header_str(
                    &mut headers,
                    CONTENT_RANGE,
                    &format_content_range(range, size_i64),
                );
                set_content_length(&mut headers, range.length as u64);
                let body =
                    match FileRangeBody::new(file, range.start as u64, range.length as u64).await {
                        Ok(body) => ResponseBody::FileRange(body),
                        Err(err) => {
                            self.log_warning(
                                tokens.hide_in(&format!("unable to seek file {location:?}: {err}")),
                            );
                            return go_http_error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "internal server error",
                            );
                        }
                    };
                AppResponse::new(StatusCode::PARTIAL_CONTENT, headers, body)
            }
            ServeDecision::MultiRange(ranges) => {
                let boundary = generate_multipart_boundary();
                let part_ct = content_type;
                let total_len = multipart_content_length(&ranges, &part_ct, size_i64, &boundary);
                set_header_str(
                    &mut headers,
                    CONTENT_TYPE,
                    &multipart_content_type(&boundary),
                );
                set_content_length(&mut headers, total_len);
                let body =
                    MultipartFileBody::new(file, ranges, part_ct, size_i64, boundary, total_len);
                AppResponse::new(
                    StatusCode::PARTIAL_CONTENT,
                    headers,
                    ResponseBody::Multipart(body),
                )
            }
            ServeDecision::Full => {
                set_content_length(&mut headers, size);
                let body = if size == 0 {
                    ResponseBody::Empty
                } else {
                    match FileRangeBody::new(file, 0, size).await {
                        Ok(body) => ResponseBody::FileRange(body),
                        Err(err) => {
                            self.log_warning(
                                tokens.hide_in(&format!("unable to seek file {location:?}: {err}")),
                            );
                            return go_http_error(
                                StatusCode::INTERNAL_SERVER_ERROR,
                                "internal server error",
                            );
                        }
                    }
                };
                let mut resp =
                    AppResponse::new(status_override.unwrap_or(StatusCode::OK), headers, body);
                resp.skip_etag = status_override.is_some();
                if defer_if_match {
                    resp.deferred_preconditions = DeferredPreconditions::GzipFile { mod_time };
                }
                resp
            }
        }
    }

    async fn open_contained_blocking(
        &self,
        rel_bytes: Vec<u8>,
    ) -> Result<Result<(fs::File, fs::Metadata, PathBuf), PathResolveError>, tokio::task::JoinError>
    {
        let root = self.inner.root_path.clone();
        let filter = self.inner.file_filter.clone();
        tokio::task::spawn_blocking(move || filter.open_contained_bytes(&root, &rel_bytes)).await
    }
}

pub(crate) enum DirReadError {
    Open(io::Error),
    Read(io::Error),
    Stat(String, io::Error),
}

#[cfg(unix)]
fn clear_errno() {
    #[cfg(any(
        target_os = "linux",
        target_os = "dragonfly",
        target_os = "hurd",
        target_os = "redox",
        target_os = "emscripten",
    ))]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::__errno_location() = 0;
    }
    #[cfg(any(
        target_os = "macos",
        target_os = "ios",
        target_os = "tvos",
        target_os = "watchos",
        target_os = "visionos",
        target_os = "freebsd",
    ))]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::__error() = 0;
    }
    #[cfg(any(
        target_os = "android",
        target_os = "openbsd",
        target_os = "netbsd",
        target_os = "cygwin",
        target_os = "nuttx",
    ))]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::__errno() = 0;
    }
    #[cfg(any(target_os = "solaris", target_os = "illumos"))]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::___errno() = 0;
    }
    #[cfg(target_os = "aix")]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::_Errno() = 0;
    }
    #[cfg(target_os = "haiku")]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::_errnop() = 0;
    }
    #[cfg(target_os = "nto")]
    // SAFETY: returns a valid thread-local errno pointer.
    unsafe {
        *libc::__get_errno_ptr() = 0;
    }
    #[cfg(not(any(
        target_os = "linux",
        target_os = "dragonfly",
        target_os = "hurd",
        target_os = "redox",
        target_os = "emscripten",
        target_os = "macos",
        target_os = "ios",
        target_os = "tvos",
        target_os = "watchos",
        target_os = "visionos",
        target_os = "freebsd",
        target_os = "android",
        target_os = "openbsd",
        target_os = "netbsd",
        target_os = "cygwin",
        target_os = "nuttx",
        target_os = "solaris",
        target_os = "illumos",
        target_os = "aix",
        target_os = "haiku",
        target_os = "nto",
    )))]
    compile_error!("clear_errno is not implemented for this Unix target");
}

#[cfg(unix)]
#[allow(clippy::unnecessary_cast)]
fn stat_mtime_secs(st: &libc::stat) -> i64 {
    #[cfg(any(
        target_os = "hurd",
        target_os = "aix",
        target_os = "nto",
        target_os = "nuttx",
    ))]
    {
        st.st_mtim.tv_sec as i64
    }
    #[cfg(not(any(
        target_os = "hurd",
        target_os = "aix",
        target_os = "nto",
        target_os = "nuttx",
    )))]
    {
        st.st_mtime as i64
    }
}

#[cfg(unix)]
#[allow(clippy::unnecessary_cast)]
fn stat_mtime_nsec(st: &libc::stat) -> i64 {
    #[cfg(target_os = "netbsd")]
    {
        st.st_mtimensec as i64
    }
    #[cfg(any(
        target_os = "hurd",
        target_os = "aix",
        target_os = "nto",
        target_os = "nuttx",
    ))]
    {
        st.st_mtim.tv_nsec as i64
    }
    #[cfg(not(any(
        target_os = "netbsd",
        target_os = "hurd",
        target_os = "aix",
        target_os = "nto",
        target_os = "nuttx",
    )))]
    {
        st.st_mtime_nsec as i64
    }
}

pub(crate) fn read_filtered_dir_entries(
    dir_file: fs::File,
    root: &Path,
    rel_bytes: &[u8],
    filter: &crate::http_util::FileFilter,
) -> Result<Vec<FileEntry>, DirReadError> {
    #[cfg(unix)]
    {
        use std::ffi::CStr;
        use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd};
        use std::os::unix::ffi::OsStrExt;

        let readable = {
            #[cfg(any(target_os = "linux", target_os = "android"))]
            {
                use std::ffi::CString;

                let proc_path = format!("/proc/self/fd/{}", dir_file.as_raw_fd());
                let c_path = CString::new(proc_path)
                    .map_err(|_| DirReadError::Open(io::Error::from_raw_os_error(libc::EINVAL)))?;
                let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;
                // SAFETY: `c_path` is a valid NUL-terminated path referencing an open dir fd.
                let fd = unsafe { libc::open(c_path.as_ptr(), flags) };
                if fd < 0 {
                    return Err(DirReadError::Open(io::Error::last_os_error()));
                }
                // SAFETY: `fd` is a newly opened directory descriptor.
                unsafe { fs::File::from_raw_fd(fd) }
            }
            #[cfg(not(any(target_os = "linux", target_os = "android")))]
            {
                let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;
                // SAFETY: `dir_file` is an open directory fd and "." is NUL-terminated.
                let fd = unsafe { libc::openat(dir_file.as_raw_fd(), c".".as_ptr(), flags) };
                if fd < 0 {
                    return Err(DirReadError::Open(io::Error::last_os_error()));
                }
                // SAFETY: `fd` is a newly opened directory descriptor.
                unsafe { fs::File::from_raw_fd(fd) }
            }
        };
        let _keep_orig = dir_file;
        let dir_fd = readable.as_raw_fd();
        let raw_fd = readable.into_raw_fd();
        // SAFETY: `raw_fd` is a valid open readable directory fd whose ownership transfers to `fdopendir`.
        let dir_ptr = unsafe { libc::fdopendir(raw_fd) };
        if dir_ptr.is_null() {
            let err = io::Error::last_os_error();
            // SAFETY: `fdopendir` failed, so `raw_fd` is still owned by us.
            unsafe { libc::close(raw_fd) };
            return Err(DirReadError::Open(err));
        }

        struct DirGuard(*mut libc::DIR);
        impl Drop for DirGuard {
            fn drop(&mut self) {
                // SAFETY: `self.0` is a valid `DIR*` returned by `fdopendir`.
                unsafe { libc::closedir(self.0) };
            }
        }
        let guard = DirGuard(dir_ptr);
        let mut entries = Vec::new();

        loop {
            // Clear errno before readdir so NULL distinguishes EOF from error.
            clear_errno();
            // SAFETY: `guard.0` is an active `DIR*`.
            let dirent = unsafe { libc::readdir(guard.0) };
            if dirent.is_null() {
                let err = io::Error::last_os_error();
                if err.raw_os_error().unwrap_or(0) != 0 {
                    return Err(DirReadError::Read(err));
                }
                break;
            }
            // SAFETY: `dirent` is non-null and `d_name` is NUL-terminated.
            let c_name = unsafe { CStr::from_ptr((*dirent).d_name.as_ptr()) };
            let name_bytes = c_name.to_bytes();
            if name_bytes == b"." || name_bytes == b".." {
                continue;
            }

            let os_name = OsStr::from_bytes(name_bytes);
            let name = os_name.to_string_lossy().into_owned();
            if filter.is_filtered(&name) {
                continue;
            }

            let mut stat = std::mem::MaybeUninit::<libc::stat>::uninit();
            // SAFETY: `dir_fd` is open (owned by `guard.0`), `c_name` is NUL-terminated, `stat` is writable.
            let rc = unsafe {
                libc::fstatat(
                    dir_fd,
                    c_name.as_ptr(),
                    stat.as_mut_ptr(),
                    libc::AT_SYMLINK_NOFOLLOW,
                )
            };
            if rc != 0 {
                let err = io::Error::last_os_error();
                if err.kind() == io::ErrorKind::NotFound {
                    continue;
                }
                return Err(DirReadError::Stat(name, err));
            }
            // SAFETY: `fstatat` succeeded and initialized `stat`.
            let st = unsafe { stat.assume_init() };
            #[allow(clippy::unnecessary_cast, clippy::useless_conversion)]
            let (dev, ino, is_dir, is_file, is_symlink) = {
                let mode = u32::from(st.st_mode);
                let file_type = mode & u32::from(libc::S_IFMT);
                let dev = st.st_dev as u64;
                let ino = st.st_ino as u64;
                let is_dir = file_type == u32::from(libc::S_IFDIR);
                let is_file = file_type == u32::from(libc::S_IFREG);
                let is_symlink = file_type == u32::from(libc::S_IFLNK);
                (dev, ino, is_dir, is_file, is_symlink)
            };
            if filter.is_hidden_identity(dev, ino) {
                continue;
            }

            if is_symlink {
                let cand_rel = join_rel_bytes(rel_bytes, name_bytes);
                if filter.open_contained_bytes(root, &cand_rel).is_err() {
                    continue;
                }
            } else if is_file {
                #[allow(clippy::unnecessary_cast)]
                let nlink = st.st_nlink as u64;
                if nlink > 1 {
                    let cand_rel = join_rel_bytes(rel_bytes, name_bytes);
                    if filter.open_contained_bytes(root, &cand_rel).is_err() {
                        continue;
                    }
                }
            } else if !is_dir {
                continue;
            }

            let raw_name = non_utf8_raw_name(os_name);
            let mtime_secs = stat_mtime_secs(&st);
            let mtime_nsec = stat_mtime_nsec(&st).clamp(0, 999_999_999) as u32;
            let modified = if mtime_secs >= 0 {
                SystemTime::UNIX_EPOCH
                    .checked_add(std::time::Duration::new(mtime_secs as u64, mtime_nsec))
                    .unwrap_or(SystemTime::UNIX_EPOCH)
            } else {
                SystemTime::UNIX_EPOCH
                    .checked_sub(std::time::Duration::from_secs(mtime_secs.unsigned_abs()))
                    .and_then(|t| {
                        t.checked_add(std::time::Duration::from_nanos(u64::from(mtime_nsec)))
                    })
                    .unwrap_or(SystemTime::UNIX_EPOCH)
            };
            let local_dt: DateTime<Local> = modified.into();
            let mod_time_tz = common::local_tz_abbr(local_dt.timestamp());
            #[allow(clippy::useless_conversion)]
            let size = i64::try_from(st.st_size).unwrap_or(i64::MAX);
            entries.push(FileEntry {
                name,
                raw_name,
                size,
                is_dir,
                mod_time: local_dt.fixed_offset(),
                mod_time_tz,
            });
        }
        Ok(entries)
    }

    #[cfg(not(unix))]
    {
        let _ = (dir_file, filter);
        let dir_path = build_requested_path(root, rel_bytes);
        let reader = fs::read_dir(&dir_path).map_err(DirReadError::Open)?;
        let mut entries = Vec::new();
        for item in reader {
            let entry = item.map_err(DirReadError::Read)?;
            let os_name = entry.file_name();
            let name = os_name.to_string_lossy().into_owned();
            if filter.is_filtered(&name) {
                continue;
            }
            let meta = match fs::symlink_metadata(entry.path()) {
                Ok(meta) => meta,
                Err(err) if err.kind() == io::ErrorKind::NotFound => continue,
                Err(err) => return Err(DirReadError::Stat(name, err)),
            };
            if !meta.is_file() && !meta.is_dir() {
                continue;
            }
            let modified = meta.modified().unwrap_or(SystemTime::UNIX_EPOCH);
            let local_dt: DateTime<Local> = modified.into();
            let mod_time_tz = common::local_tz_abbr(local_dt.timestamp());
            entries.push(FileEntry {
                name,
                raw_name: None,
                size: i64::try_from(meta.len()).unwrap_or(i64::MAX),
                is_dir: meta.is_dir(),
                mod_time: local_dt.fixed_offset(),
                mod_time_tz,
            });
        }
        Ok(entries)
    }
}

fn join_rel_bytes(dir_rel: &[u8], name: &[u8]) -> Vec<u8> {
    let mut trimmed = dir_rel;
    while let Some(rest) = trimmed.strip_prefix(b"/") {
        trimmed = rest;
    }
    while let Some(rest) = trimmed.strip_suffix(b"/") {
        trimmed = rest;
    }
    if trimmed.is_empty() {
        return name.to_vec();
    }
    let mut out = Vec::with_capacity(trimmed.len() + 1 + name.len());
    out.extend_from_slice(trimmed);
    out.push(b'/');
    out.extend_from_slice(name);
    out
}

fn build_requested_path(root: &Path, rel_bytes: &[u8]) -> PathBuf {
    let mut out = root.to_path_buf();
    for seg in rel_bytes.split(|&b| b == b'/').filter(|s| !s.is_empty()) {
        #[cfg(unix)]
        {
            use std::os::unix::ffi::OsStrExt;
            out.push(OsStr::from_bytes(seg));
        }
        #[cfg(not(unix))]
        {
            out.push(String::from_utf8_lossy(seg).as_ref());
        }
    }
    out
}

enum ServeDecision {
    NotModified,
    PreconditionFailed,
    Unsatisfiable,
    SingleRange(ByteRange),
    MultiRange(Vec<ByteRange>),
    Full,
}

fn has_effective_range(
    method: &Method,
    req_headers: &HeaderMap,
    etag: Option<&str>,
    mod_time: Option<SystemTime>,
    size: i64,
) -> bool {
    if method == Method::HEAD {
        return false;
    }
    let Some(range_hdr) = req_headers.get(RANGE).and_then(|v| v.to_str().ok()) else {
        return false;
    };
    let if_range = req_headers.get(IF_RANGE).and_then(|v| v.to_str().ok());
    evaluate_if_range(if_range, etag, mod_time)
        && !matches!(
            parse_ranges(range_hdr, size),
            RangeResult::None | RangeResult::Invalid
        )
}

fn check_preconditions_and_range(
    method: &Method,
    req_headers: &HeaderMap,
    etag: Option<&str>,
    mod_time: Option<SystemTime>,
    size: i64,
) -> ServeDecision {
    match evaluate_preconditions(req_headers, etag, mod_time, true) {
        PreconditionOutcome::NotModified304 => return ServeDecision::NotModified,
        PreconditionOutcome::PreconditionFailed412 => return ServeDecision::PreconditionFailed,
        PreconditionOutcome::Proceed => {}
    }

    if method == Method::HEAD {
        return ServeDecision::Full;
    }

    let Some(range_hdr) = req_headers.get(RANGE).and_then(|v| v.to_str().ok()) else {
        return ServeDecision::Full;
    };
    let if_range = req_headers.get(IF_RANGE).and_then(|v| v.to_str().ok());
    if !evaluate_if_range(if_range, etag, mod_time) {
        return ServeDecision::Full;
    }

    match parse_ranges(range_hdr, size) {
        RangeResult::None | RangeResult::Invalid => ServeDecision::Full,
        RangeResult::Unsatisfiable => ServeDecision::Unsatisfiable,
        RangeResult::Ranges(ranges) if ranges.len() == 1 => ServeDecision::SingleRange(ranges[0]),
        RangeResult::Ranges(ranges) => ServeDecision::MultiRange(ranges),
    }
}

fn serve_bytes(
    method: &Method,
    data: &[u8],
    content_type: Option<&str>,
    req_headers: &HeaderMap,
) -> AppResponse {
    let size = data.len();
    let size_i64 = i64::try_from(size).unwrap_or(i64::MAX);
    let mut headers = HeaderMap::new();
    if let Some(ct) = content_type {
        set_header_str(&mut headers, CONTENT_TYPE, ct);
    }
    headers.insert(ACCEPT_RANGES, http::HeaderValue::from_static("bytes"));

    match check_preconditions_and_range(method, req_headers, None, None, size_i64) {
        ServeDecision::NotModified => {
            headers.remove(CONTENT_TYPE);
            headers.remove(ACCEPT_RANGES);
            AppResponse::new(StatusCode::NOT_MODIFIED, headers, ResponseBody::Empty)
        }
        ServeDecision::PreconditionFailed => {
            go_http_error(StatusCode::PRECONDITION_FAILED, "412 precondition failed")
        }
        ServeDecision::Unsatisfiable => {
            let mut err_resp = go_http_error(
                StatusCode::RANGE_NOT_SATISFIABLE,
                "416 range not satisfiable",
            );
            set_header_str(
                &mut err_resp.headers,
                CONTENT_RANGE,
                &format_unsatisfiable_content_range(size_i64),
            );
            err_resp
        }
        ServeDecision::SingleRange(range) => {
            let start = range.start as usize;
            let end = start + range.length as usize;
            set_header_str(
                &mut headers,
                CONTENT_RANGE,
                &format_content_range(range, size_i64),
            );
            set_content_length(&mut headers, range.length as u64);
            AppResponse::new(
                StatusCode::PARTIAL_CONTENT,
                headers,
                ResponseBody::Bytes(Bytes::copy_from_slice(&data[start..end])),
            )
        }
        ServeDecision::MultiRange(ranges) => {
            let boundary = generate_multipart_boundary();
            let part_ct = content_type.unwrap_or("");
            let total_len = multipart_content_length(&ranges, part_ct, size_i64, &boundary);
            let mut out = Vec::with_capacity(usize::try_from(total_len).unwrap_or(0));
            for (idx, &range) in ranges.iter().enumerate() {
                let header = multipart_part_header(&boundary, part_ct, range, size_i64, idx);
                out.extend_from_slice(header.as_bytes());
                let start = range.start as usize;
                let end = start + range.length as usize;
                out.extend_from_slice(&data[start..end]);
            }
            out.extend_from_slice(multipart_closing_boundary(&boundary).as_bytes());
            set_header_str(
                &mut headers,
                CONTENT_TYPE,
                &multipart_content_type(&boundary),
            );
            set_content_length(&mut headers, out.len() as u64);
            AppResponse::new(
                StatusCode::PARTIAL_CONTENT,
                headers,
                ResponseBody::Bytes(Bytes::from(out)),
            )
        }
        ServeDecision::Full => {
            set_content_length(&mut headers, size as u64);
            AppResponse::new(
                StatusCode::OK,
                headers,
                if size == 0 {
                    ResponseBody::Empty
                } else {
                    ResponseBody::Bytes(Bytes::copy_from_slice(data))
                },
            )
        }
    }
}

fn asset_content_type(rel_path: &str, data: &[u8]) -> Option<String> {
    let base = assets::content_type(rel_path).unwrap_or_else(|| ctype::detect_content_type(data));
    let lower = rel_path.to_ascii_lowercase();
    if (lower.ends_with(".css") || lower.ends_with(".js")) && !base.contains("charset=") {
        Some(format!("{base}; charset=utf-8"))
    } else {
        Some(base.to_owned())
    }
}

fn embedded_dir_exists(dir: &str) -> bool {
    let prefix = format!("{}/", dir.trim_end_matches('/'));
    assets::paths().any(|path| path.starts_with(&prefix))
}

fn embedded_dir_listing(prefix: &str) -> AppResponse {
    let mut entries = BTreeSet::new();
    for path in assets::paths() {
        let Some(rest) = path.strip_prefix(prefix) else {
            continue;
        };
        if rest.is_empty() {
            continue;
        }
        match rest.split_once('/') {
            Some((dir, _)) => {
                entries.insert(format!("{dir}/"));
            }
            None => {
                entries.insert(rest.to_owned());
            }
        }
    }
    if entries.is_empty() {
        return go_http_error(StatusCode::NOT_FOUND, "404 page not found");
    }

    let mut html = String::from(
        "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n",
    );
    for entry in entries {
        let escaped = escape_listing_html(&entry);
        let href = common::escape_path_segment(entry.trim_end_matches('/'));
        let suffix = if entry.ends_with('/') { "/" } else { "" };
        html.push_str(&format!("<a href=\"{href}{suffix}\">{escaped}</a>\n"));
    }
    html.push_str("</pre>\n");
    html_response(html)
}

fn escape_listing_html(input: &str) -> String {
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

fn html_response(html: String) -> AppResponse {
    let mut headers = HeaderMap::new();
    headers.insert(
        CONTENT_TYPE,
        http::HeaderValue::from_static("text/html; charset=utf-8"),
    );
    let body = Bytes::from(html);
    set_content_length(&mut headers, body.len() as u64);
    AppResponse::new(StatusCode::OK, headers, ResponseBody::Bytes(body))
}

fn is_markdown_path(path: &Path) -> bool {
    path.extension()
        .and_then(|ext| ext.to_str())
        .is_some_and(|ext| ext.eq_ignore_ascii_case("md") || ext.eq_ignore_ascii_case("markdown"))
}

async fn hash_file_etag(
    file: &mut File,
    initial: &[u8],
    max_size: u64,
) -> io::Result<Option<String>> {
    let mut hasher = Sha1::new();
    hasher.update(initial);
    let mut total = initial.len() as u64;
    if total > max_size {
        return Ok(None);
    }

    let mut buf = vec![0_u8; ETAG_HASH_CHUNK_SIZE];
    loop {
        let n = file.read(&mut buf).await?;
        if n == 0 {
            break;
        }
        total = total.saturating_add(n as u64);
        if total > max_size {
            return Ok(None);
        }
        hasher.update(&buf[..n]);
    }

    if total == 0 {
        return Ok(None);
    }
    Ok(Some(format!("\"{}\"", hex::encode(hasher.finalize()))))
}

async fn read_open_regular_file(
    mut file: File,
    meta: &fs::Metadata,
    max_bytes: u64,
) -> io::Result<Option<Vec<u8>>> {
    read_open_regular_file_ref(&mut file, meta, max_bytes).await
}

async fn read_open_regular_file_ref(
    file: &mut File,
    meta: &fs::Metadata,
    max_bytes: u64,
) -> io::Result<Option<Vec<u8>>> {
    if meta.len() > max_bytes {
        return Ok(None);
    }
    file.seek(SeekFrom::Start(0)).await?;
    let mut buf = Vec::new();
    (&mut *file)
        .take(max_bytes.saturating_add(1))
        .read_to_end(&mut buf)
        .await?;
    if buf.len() as u64 > max_bytes {
        return Ok(None);
    }
    Ok(Some(buf))
}

fn format_content_disposition(filename: &OsStr) -> Vec<u8> {
    #[cfg(unix)]
    let raw_bytes: &[u8] = {
        use std::os::unix::ffi::OsStrExt;
        filename.as_bytes()
    };
    #[cfg(not(unix))]
    let owned_bytes;
    #[cfg(not(unix))]
    let raw_bytes: &[u8] = {
        owned_bytes = filename.to_string_lossy().into_owned();
        owned_bytes.as_bytes()
    };

    let mut out = Vec::with_capacity(b"attachment; filename=\"\"".len() + raw_bytes.len());
    out.extend_from_slice(b"attachment; filename=\"");
    for chunk in raw_bytes.utf8_chunks() {
        for ch in chunk.valid().chars() {
            match ch {
                '"' => out.extend_from_slice(b"\\\""),
                '\\' => out.extend_from_slice(b"\\\\"),
                '\n' => out.extend_from_slice(b"\\n"),
                '\r' => out.extend_from_slice(b"\\r"),
                '\t' => out.extend_from_slice(b"\\t"),
                c if c.is_ascii_control() => {
                    let _ = write!(out, "\\x{:02x}", c as u8);
                }
                c => {
                    let mut buf = [0_u8; 4];
                    out.extend_from_slice(c.encode_utf8(&mut buf).as_bytes());
                }
            }
        }
        for &b in chunk.invalid() {
            let _ = write!(out, "\\x{b:02x}");
        }
    }
    out.push(b'"');
    out
}

fn requested_filename(rel_bytes: &[u8]) -> Option<OsString> {
    let cleaned = common::posix_path_join_bytes(&[rel_bytes]);
    let last = cleaned.rsplit(|&b| b == b'/').next()?;
    if last.is_empty() || last == b"." || last == b".." {
        return None;
    }
    #[cfg(unix)]
    {
        use std::os::unix::ffi::OsStrExt;
        Some(OsStr::from_bytes(last).to_os_string())
    }
    #[cfg(not(unix))]
    {
        Some(OsString::from(String::from_utf8_lossy(last).into_owned()))
    }
}

fn clean_dir_url_bytes(path: &[u8]) -> Vec<u8> {
    let mut cleaned = common::posix_path_join_bytes(&[path]);
    if cleaned.is_empty() || cleaned == b"/" {
        b"/".to_vec()
    } else {
        cleaned.push(b'/');
        cleaned
    }
}

fn parent_url_bytes(base: &[u8], loc: &[u8]) -> Vec<u8> {
    let clean_base = common::posix_path_join_bytes(&[base]);
    let clean_loc = common::posix_path_join_bytes(&[loc]);
    if clean_loc.is_empty() || clean_loc == clean_base {
        return Vec::new();
    }
    let Some(pos) = clean_loc.iter().rposition(|&b| b == b'/') else {
        return b"/".to_vec();
    };
    if pos == 0 {
        return b"/".to_vec();
    }
    let mut out = clean_loc[..pos].to_vec();
    out.push(b'/');
    out
}

#[cfg(test)]
pub(crate) fn parent_url(base: &str, loc: &str) -> String {
    let bytes = parent_url_bytes(base.as_bytes(), loc.as_bytes());
    String::from_utf8_lossy(&bytes).into_owned()
}

fn non_utf8_raw_name(os_name: &std::ffi::OsStr) -> Option<Vec<u8>> {
    #[cfg(unix)]
    {
        use std::os::unix::ffi::OsStrExt;
        let bytes = os_name.as_bytes();
        std::str::from_utf8(bytes).err().map(|_| bytes.to_vec())
    }
    #[cfg(not(unix))]
    {
        let _ = os_name;
        None
    }
}

fn display_attempted_path(root: &Path, rel_bytes: &[u8]) -> String {
    let rel = String::from_utf8_lossy(rel_bytes);
    let trimmed = rel.trim_start_matches('/');
    let base = fs::canonicalize(root).unwrap_or_else(|_| root.to_path_buf());
    if trimmed.is_empty() {
        base.display().to_string()
    } else {
        base.join(trimmed).display().to_string()
    }
}
