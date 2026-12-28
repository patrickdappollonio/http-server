//! Directory listing renderers for JSON, terminal, and plain-list outputs.

use chrono::{DateTime, FixedOffset, SecondsFormat};
use serde::Serialize;
use thiserror::Error;

use crate::common::posix_path_join;

const JSON_CONTENT_TYPE: &str = "application/json";
const TEXT_CONTENT_TYPE: &str = "text/plain; charset=utf-8";
const SUPPORTED_FORMATS: &[&str] = &["json", "terminal", "plain-list"];
const TERMINAL_PADDING: usize = 2;

/// Supported output formats for directory listings.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum OutputFormat {
    /// HTML directory listing rendered via [`crate::templates`].
    Html,
    /// JSON listing with `application/json` content type.
    Json,
    /// Tab-aligned plain-text table matching Go's `text/tabwriter`.
    Terminal,
    /// Newline-delimited list of entry names with trailing `/` on directories.
    PlainList,
}

/// Directory entry metadata consumed by renderers and HTML templates.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FileEntry {
    /// Lossy UTF-8 display name of the entry.
    pub name: String,
    /// Original raw filename bytes when non-UTF-8 Unix names must be preserved.
    pub raw_name: Option<Vec<u8>>,
    /// Entry size in bytes.
    pub size: i64,
    /// Whether the entry is a directory.
    pub is_dir: bool,
    /// Last modification timestamp with offset.
    pub mod_time: DateTime<FixedOffset>,
    /// Optional timezone abbreviation (e.g. `"UTC"`, `"EST"`) for HTML pretty dates.
    pub mod_time_tz: Option<String>,
}

/// Directory context passed to non-HTML renderers.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct RenderConfig {
    /// Request URL path of the directory being listed.
    pub current_path: String,
    /// Request URL path of the parent directory, or empty at root.
    pub parent_path: String,
}

/// Rendered response content type and raw body bytes.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RenderedOutput {
    /// HTTP `Content-Type` header value.
    pub content_type: &'static str,
    /// Serialized output bytes.
    pub body: Vec<u8>,
}

/// Errors returned when parsing or rendering directory output formats.
#[derive(Debug, Error)]
pub enum RenderError {
    /// Requested output format name is not supported by `?output=`.
    #[error("unsupported output format: {0}")]
    UnsupportedFormat(String),
    /// HTML output must be rendered through [`crate::templates::render_page`].
    #[error("HTML format is handled separately")]
    HtmlHandledSeparately,
    /// JSON serialization failed.
    #[error("encoding JSON response: {0}")]
    JsonEncode(#[from] serde_json::Error),
}

#[derive(Serialize)]
struct JsonFileInfo {
    name: String,
    size: i64,
    is_directory: bool,
    mod_time: String,
    path: String,
}

#[derive(Serialize)]
struct JsonResponse<'a> {
    current_path: &'a str,
    parent_path: &'a str,
    files: Vec<JsonFileInfo>,
}

/// Returns the non-HTML output format identifiers supported by [`parse_format`].
#[must_use]
pub const fn supported_formats() -> &'static [&'static str] {
    SUPPORTED_FORMATS
}

/// Returns the comma-separated string of supported non-HTML format identifiers.
#[must_use]
pub fn supported_formats_string() -> String {
    SUPPORTED_FORMATS.join(", ")
}

/// Parses a query `output` parameter into an [`OutputFormat`].
///
/// An empty string selects [`OutputFormat::Html`]; literal `"html"` is rejected
/// to match Go's `renderer.ParseFormat`.
///
/// # Errors
///
/// Returns [`RenderError::UnsupportedFormat`] for any unrecognized format name.
pub fn parse_format(format: &str) -> Result<OutputFormat, RenderError> {
    match format {
        "" => Ok(OutputFormat::Html),
        "json" => Ok(OutputFormat::Json),
        "terminal" => Ok(OutputFormat::Terminal),
        "plain-list" => Ok(OutputFormat::PlainList),
        other => Err(RenderError::UnsupportedFormat(other.to_owned())),
    }
}

/// Renders `files` in the requested non-HTML output format.
///
/// # Errors
///
/// Returns [`RenderError::HtmlHandledSeparately`] for [`OutputFormat::Html`],
/// or [`RenderError::JsonEncode`] if JSON serialization fails.
pub fn render(
    format: OutputFormat,
    config: &RenderConfig,
    files: &[FileEntry],
) -> Result<RenderedOutput, RenderError> {
    match format {
        OutputFormat::Html => Err(RenderError::HtmlHandledSeparately),
        OutputFormat::Json => render_json(config, files),
        OutputFormat::PlainList => Ok(render_plain_list(files)),
        OutputFormat::Terminal => Ok(render_terminal(config, files)),
    }
}

fn escape_json_html(json: &str) -> Vec<u8> {
    let mut out = Vec::with_capacity(json.len() + 1);
    let mut buf = [0_u8; 4];
    for ch in json.chars() {
        match ch {
            '<' => out.extend_from_slice(br"\u003c"),
            '>' => out.extend_from_slice(br"\u003e"),
            '&' => out.extend_from_slice(br"\u0026"),
            '\u{2028}' => out.extend_from_slice(br"\u2028"),
            '\u{2029}' => out.extend_from_slice(br"\u2029"),
            _ => out.extend_from_slice(ch.encode_utf8(&mut buf).as_bytes()),
        }
    }
    out.push(b'\n');
    out
}

fn render_json(config: &RenderConfig, files: &[FileEntry]) -> Result<RenderedOutput, RenderError> {
    let mut items = Vec::with_capacity(files.len());
    for file in files {
        let mut path = posix_path_join([config.current_path.as_str(), file.name.as_str()]);
        if file.is_dir && !path.ends_with('/') {
            path.push('/');
        }
        items.push(JsonFileInfo {
            name: file.name.clone(),
            size: file.size,
            is_directory: file.is_dir,
            mod_time: file.mod_time.to_rfc3339_opts(SecondsFormat::Secs, true),
            path,
        });
    }

    let response = JsonResponse {
        current_path: &config.current_path,
        parent_path: &config.parent_path,
        files: items,
    };
    let encoded = serde_json::to_string(&response)?;
    Ok(RenderedOutput {
        content_type: JSON_CONTENT_TYPE,
        body: escape_json_html(&encoded),
    })
}

fn entry_name_bytes(file: &FileEntry) -> &[u8] {
    file.raw_name.as_deref().unwrap_or(file.name.as_bytes())
}

fn render_plain_list(files: &[FileEntry]) -> RenderedOutput {
    let mut body = Vec::new();
    for file in files {
        body.extend_from_slice(entry_name_bytes(file));
        if file.is_dir {
            body.push(b'/');
        }
        body.push(b'\n');
    }
    RenderedOutput {
        content_type: TEXT_CONTENT_TYPE,
        body,
    }
}

// Matches Go's utf8.RuneCount by counting each invalid byte as width 1.
fn utf8_rune_count(bytes: &[u8]) -> usize {
    bytes
        .utf8_chunks()
        .map(|chunk| chunk.valid().chars().count() + chunk.invalid().len())
        .sum()
}

fn render_terminal(config: &RenderConfig, files: &[FileEntry]) -> RenderedOutput {
    let mut body = Vec::new();
    body.extend_from_slice(b"Current directory: ");
    body.extend_from_slice(config.current_path.as_bytes());
    body.push(b'\n');
    if !config.parent_path.is_empty() {
        body.extend_from_slice(b"Parent directory: ");
        body.extend_from_slice(config.parent_path.as_bytes());
        body.push(b'\n');
    }
    body.push(b'\n');

    let mut rows: Vec<[Vec<u8>; 4]> = Vec::with_capacity(files.len() + 2);
    rows.push([
        b"Type".to_vec(),
        b"Name".to_vec(),
        b"Size".to_vec(),
        b"Modified".to_vec(),
    ]);
    rows.push([
        b"----".to_vec(),
        b"----".to_vec(),
        b"----".to_vec(),
        b"--------".to_vec(),
    ]);
    for file in files {
        let kind: &[u8] = if file.is_dir { b"DIR" } else { b"FILE" };
        let mod_time = file.mod_time.to_rfc3339_opts(SecondsFormat::Secs, true);
        rows.push([
            kind.to_vec(),
            entry_name_bytes(file).to_vec(),
            file.size.to_string().into_bytes(),
            mod_time.into_bytes(),
        ]);
    }

    let mut col_widths = [0_usize; 3];
    for row in &rows {
        for (col, width) in col_widths.iter_mut().enumerate() {
            *width = (*width).max(utf8_rune_count(&row[col]));
        }
    }

    for row in &rows {
        for (col, &max_w) in col_widths.iter().enumerate() {
            body.extend_from_slice(&row[col]);
            let pad = (max_w - utf8_rune_count(&row[col])) + TERMINAL_PADDING;
            body.extend(std::iter::repeat_n(b' ', pad));
        }
        body.extend_from_slice(&row[3]);
        body.push(b'\n');
    }

    RenderedOutput {
        content_type: TEXT_CONTENT_TYPE,
        body,
    }
}

#[cfg(test)]
mod tests {
    use chrono::{FixedOffset, TimeZone, Utc};
    use serde::Deserialize;

    use super::*;

    fn fixed_utc() -> DateTime<FixedOffset> {
        Utc.with_ymd_and_hms(2023, 1, 2, 3, 4, 5)
            .unwrap()
            .fixed_offset()
    }

    fn sample_files() -> Vec<FileEntry> {
        let ts = fixed_utc();
        vec![
            FileEntry {
                name: "file1.txt".to_owned(),
                raw_name: None,
                size: 100,
                is_dir: false,
                mod_time: ts,
                mod_time_tz: None,
            },
            FileEntry {
                name: "dir1".to_owned(),
                raw_name: None,
                size: 0,
                is_dir: true,
                mod_time: ts,
                mod_time_tz: None,
            },
        ]
    }

    fn sample_config() -> RenderConfig {
        RenderConfig {
            current_path: "/path/to/dir".to_owned(),
            parent_path: "/path/to".to_owned(),
        }
    }

    #[test]
    fn supported_formats_matches_go() {
        assert_eq!(supported_formats(), &["json", "terminal", "plain-list"]);
        assert_eq!(supported_formats_string(), "json, terminal, plain-list");
    }

    #[test]
    fn parse_format_matches_go() {
        assert_eq!(parse_format("").unwrap(), OutputFormat::Html);
        assert_eq!(parse_format("json").unwrap(), OutputFormat::Json);
        assert_eq!(parse_format("terminal").unwrap(), OutputFormat::Terminal);
        assert_eq!(parse_format("plain-list").unwrap(), OutputFormat::PlainList);

        let err = parse_format("html").unwrap_err();
        assert!(matches!(err, RenderError::UnsupportedFormat(ref s) if s == "html"));
        assert_eq!(err.to_string(), "unsupported output format: html");

        let err = parse_format("invalid").unwrap_err();
        assert!(matches!(err, RenderError::UnsupportedFormat(ref s) if s == "invalid"));
        assert_eq!(err.to_string(), "unsupported output format: invalid");
    }

    #[test]
    fn render_html_returns_handled_separately() {
        let err = render(OutputFormat::Html, &sample_config(), &sample_files()).unwrap_err();
        assert!(matches!(err, RenderError::HtmlHandledSeparately));
        assert_eq!(err.to_string(), "HTML format is handled separately");
    }

    #[test]
    fn render_json_matches_go_structure_and_escaping() {
        #[derive(Deserialize)]
        struct Resp {
            current_path: String,
            parent_path: String,
            files: Vec<Item>,
        }
        #[derive(Deserialize)]
        struct Item {
            name: String,
            size: i64,
            is_directory: bool,
            mod_time: String,
            path: String,
        }

        let out = render(OutputFormat::Json, &sample_config(), &sample_files()).unwrap();
        assert_eq!(out.content_type, "application/json");
        assert!(out.body.ends_with(b"\n"), "missing trailing newline");

        let resp: Resp = serde_json::from_slice(&out.body).unwrap();
        assert_eq!(resp.current_path, "/path/to/dir");
        assert_eq!(resp.parent_path, "/path/to");
        assert_eq!(resp.files.len(), 2);

        assert_eq!(resp.files[0].name, "file1.txt");
        assert_eq!(resp.files[0].size, 100);
        assert!(!resp.files[0].is_directory);
        assert_eq!(resp.files[0].mod_time, "2023-01-02T03:04:05Z");
        assert_eq!(resp.files[0].path, "/path/to/dir/file1.txt");

        assert_eq!(resp.files[1].name, "dir1");
        assert_eq!(resp.files[1].size, 0);
        assert!(resp.files[1].is_directory);
        assert_eq!(resp.files[1].mod_time, "2023-01-02T03:04:05Z");
        assert_eq!(resp.files[1].path, "/path/to/dir/dir1/");

        // Empty list must serialize as [] rather than null.
        let empty = render(OutputFormat::Json, &sample_config(), &[]).unwrap();
        assert_eq!(
            String::from_utf8(empty.body).unwrap(),
            "{\"current_path\":\"/path/to/dir\",\"parent_path\":\"/path/to\",\"files\":[]}\n"
        );

        // Go's encoding/json escapes <, >, and & as \u003c, \u003e, \u0026.
        let special = [FileEntry {
            name: "a<b>&c.txt".to_owned(),
            raw_name: None,
            size: 1,
            is_dir: false,
            mod_time: FixedOffset::east_opt(5 * 3600 + 30 * 60)
                .unwrap()
                .with_ymd_and_hms(2023, 1, 2, 8, 34, 5)
                .unwrap(),
            mod_time_tz: None,
        }];
        let out = render(
            OutputFormat::Json,
            &RenderConfig {
                current_path: "/a&b".to_owned(),
                parent_path: "/".to_owned(),
            },
            &special,
        )
        .unwrap();
        let text = String::from_utf8(out.body).unwrap();
        assert!(text.contains("\\u003c"), "expected escaped '<': {text}");
        assert!(text.contains("\\u003e"), "expected escaped '>': {text}");
        assert!(text.contains("\\u0026"), "expected escaped '&': {text}");
        assert!(
            text.contains("2023-01-02T08:34:05+05:30"),
            "expected RFC3339 offset: {text}"
        );
    }

    #[test]
    fn render_plain_list_matches_go_and_preserves_raw_bytes() {
        let out = render(OutputFormat::PlainList, &sample_config(), &sample_files()).unwrap();
        assert_eq!(out.content_type, "text/plain; charset=utf-8");
        assert_eq!(out.body, b"file1.txt\ndir1/\n");

        let raw_files = [
            FileEntry {
                name: "bad\u{fffd}name.txt".to_owned(),
                raw_name: Some(b"bad\xffname.txt".to_vec()),
                size: 12,
                is_dir: false,
                mod_time: fixed_utc(),
                mod_time_tz: None,
            },
            FileEntry {
                name: "raw\u{fffd}dir".to_owned(),
                raw_name: Some(b"raw\xfedir".to_vec()),
                size: 0,
                is_dir: true,
                mod_time: fixed_utc(),
                mod_time_tz: None,
            },
        ];
        let out = render(OutputFormat::PlainList, &sample_config(), &raw_files).unwrap();
        assert_eq!(out.body, b"bad\xffname.txt\nraw\xfedir/\n");
    }

    #[test]
    fn render_terminal_matches_go_tabwriter() {
        let out = render(OutputFormat::Terminal, &sample_config(), &sample_files()).unwrap();
        assert_eq!(out.content_type, "text/plain; charset=utf-8");
        let expected = "\
Current directory: /path/to/dir
Parent directory: /path/to

Type  Name       Size  Modified
----  ----       ----  --------
FILE  file1.txt  100   2023-01-02T03:04:05Z
DIR   dir1       0     2023-01-02T03:04:05Z
";
        assert_eq!(String::from_utf8(out.body).unwrap(), expected);

        // Root directory omits the Parent directory line.
        let root_out = render(
            OutputFormat::Terminal,
            &RenderConfig {
                current_path: "/".to_owned(),
                parent_path: String::new(),
            },
            &[],
        )
        .unwrap();
        let expected_root = "\
Current directory: /

Type  Name  Size  Modified
----  ----  ----  --------
";
        assert_eq!(String::from_utf8(root_out.body).unwrap(), expected_root);

        // Go's text/tabwriter aligns by UTF-8 rune count, not byte length.
        let unicode_files = [
            FileEntry {
                name: "café".to_owned(),
                raw_name: None,
                size: 12,
                is_dir: false,
                mod_time: fixed_utc(),
                mod_time_tz: None,
            },
            FileEntry {
                name: "ab".to_owned(),
                raw_name: None,
                size: 12345,
                is_dir: false,
                mod_time: fixed_utc(),
                mod_time_tz: None,
            },
        ];
        let uni_out = render(OutputFormat::Terminal, &sample_config(), &unicode_files).unwrap();
        let expected_uni = "\
Current directory: /path/to/dir
Parent directory: /path/to

Type  Name  Size   Modified
----  ----  ----   --------
FILE  café  12     2023-01-02T03:04:05Z
FILE  ab    12345  2023-01-02T03:04:05Z
";
        assert_eq!(String::from_utf8(uni_out.body).unwrap(), expected_uni);

        // Raw non-UTF-8 bytes stay intact and count invalid bytes like Go's utf8.RuneCount.
        let raw_files = [FileEntry {
            name: "a\u{fffd}\u{fffd}b".to_owned(),
            raw_name: Some(b"a\xff\xfeb".to_vec()),
            size: 1,
            is_dir: false,
            mod_time: fixed_utc(),
            mod_time_tz: None,
        }];
        let raw_out = render(OutputFormat::Terminal, &sample_config(), &raw_files).unwrap();
        let mut expected_raw = Vec::new();
        expected_raw.extend_from_slice(
            b"Current directory: /path/to/dir\nParent directory: /path/to\n\n\
Type  Name  Size  Modified\n\
----  ----  ----  --------\n\
FILE  a\xff\xfeb  1     2023-01-02T03:04:05Z\n",
        );
        assert_eq!(raw_out.body, expected_raw);
    }

    #[test]
    fn render_json_escapes_unicode_line_and_paragraph_separators() {
        #[derive(Deserialize)]
        struct Resp {
            files: Vec<Item>,
        }
        #[derive(Deserialize)]
        struct Item {
            name: String,
        }

        let files = [FileEntry {
            name: "line\u{2028}para\u{2029}.txt".to_owned(),
            raw_name: None,
            size: 3,
            is_dir: false,
            mod_time: fixed_utc(),
            mod_time_tz: None,
        }];
        let out = render(OutputFormat::Json, &sample_config(), &files).unwrap();
        let text = String::from_utf8(out.body.clone()).unwrap();
        assert!(text.contains("\\u2028"), "expected escaped U+2028: {text}");
        assert!(text.contains("\\u2029"), "expected escaped U+2029: {text}");
        assert!(
            !text.contains('\u{2028}') && !text.contains('\u{2029}'),
            "raw U+2028/U+2029 must not appear unescaped: {text}"
        );
        let parsed: Resp = serde_json::from_slice(&out.body).unwrap();
        assert_eq!(parsed.files[0].name, "line\u{2028}para\u{2029}.txt");
    }
}
