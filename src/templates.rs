//! HTML page template rendering for directory listings and Markdown pages.

use std::fmt::Write as _;

use crate::common::{
    default_str, escape_path_segment_bytes, format_pretty_time, humansize, posix_path_join,
    posix_path_join_bytes,
};
use crate::icons::icon_for_file;
use crate::renderer::FileEntry;

const DEFAULT_PAGE_TITLE: &str = "HTTP File Server";

/// Template context for directory listing and rendered Markdown pages.
#[derive(Debug, Clone, Default)]
pub struct PageContext {
    /// Server version emitted in the generator meta tag.
    pub version: String,
    /// Custom page title; empty falls back to `"HTTP File Server"`.
    pub page_title: String,
    /// Href for the navbar title link.
    pub directory_root_path: String,
    /// Current request URL path used to build entry links.
    pub current_path: String,
    /// Raw decoded URL path bytes when the current path contains non-UTF-8 segments.
    pub raw_current_path: Option<Vec<u8>>,
    /// URL prefix for embedded assets (e.g. `"/_/abc123/assets"`).
    pub asset_prefix: String,
    /// Optional custom stylesheet URL.
    pub custom_css: String,
    /// Pre-rendered inline banner HTML.
    pub banner_html: String,
    /// Whether the current directory is the configured root.
    pub is_root: bool,
    /// Parent directory link target shown in the `..` row when not root.
    pub up_directory: String,
    /// Directory entries to list.
    pub files: Vec<FileEntry>,
    /// Whether the file table card should be rendered.
    pub should_render_files: bool,
    /// Whether GitHub/container/footer links are hidden.
    pub hide_links: bool,
    /// Whether Markdown rendering and `gfm.css` are disabled.
    pub disable_markdown: bool,
    /// Whether rendered Markdown appears above the file listing card.
    pub markdown_before_dir: bool,
    /// Pre-rendered Markdown HTML content.
    pub markdown_content: String,
}

/// Renders the full HTML document for a directory listing or Markdown page.
#[must_use]
pub fn render_page(ctx: &PageContext) -> String {
    let title = escape_html(default_str(
        DEFAULT_PAGE_TITLE,
        Some(ctx.page_title.as_str()),
    ));
    let version = escape_html(&ctx.version);
    let style_css = asset_url(&ctx.asset_prefix, "style.css");
    let roboto_css = asset_url(&ctx.asset_prefix, "roboto-font.css");
    let fa_css = asset_url(&ctx.asset_prefix, "fontawesome-6.2.0.css");
    let icon_svg = asset_url(&ctx.asset_prefix, "file-server.svg");
    let code_js = asset_url(&ctx.asset_prefix, "code.js");

    let mut out = String::with_capacity(2048);
    let _ = write!(
        out,
        concat!(
            "<!doctype html>\n\n",
            "<html lang=\"en\">\n",
            "<head>\n",
            "  <meta charset=\"utf-8\">\n",
            "  <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n",
            "  <meta name=\"generator\" content=\"github.com/patrickdappollonio/http-server {version}\">\n",
            "  <meta name=\"theme-color\" content=\"#3f51b5\">\n",
            "  <title>{title}</title>\n",
            "  <link rel=\"stylesheet\" href=\"{style_css}\">\n",
            "  <link rel=\"stylesheet\" href=\"{roboto_css}\">\n",
            "  <link rel=\"stylesheet\" href=\"{fa_css}\">\n",
            "  <link rel=\"icon\" type=\"image/svg+xml\" href=\"{icon_svg}\">\n",
        ),
        version = version,
        title = title,
        style_css = style_css,
        roboto_css = roboto_css,
        fa_css = fa_css,
        icon_svg = icon_svg,
    );

    if !ctx.disable_markdown {
        let gfm_css = asset_url(&ctx.asset_prefix, "gfm.css");
        let _ = writeln!(out, "  <link rel=\"stylesheet\" href=\"{gfm_css}\">");
    }

    let comment_css = format!("{:?}", ctx.custom_css)
        .replace("-->", "--&gt;")
        .replace("--!>", "--!&gt;");
    let _ = writeln!(out, "  <!-- custom css: {comment_css} -->");
    if !ctx.custom_css.is_empty() {
        let custom_css = escape_html(&ctx.custom_css);
        let _ = writeln!(out, "  <link rel=\"stylesheet\" href=\"{custom_css}\">");
    }

    out.push_str("</head>\n\n\n<body>\n\n");
    render_header(&mut out, ctx, &title);
    render_listing(&mut out, ctx);
    render_footer(&mut out, ctx);
    let _ = writeln!(out, "<script src=\"{code_js}\"></script>\n</body>\n</html>");
    out
}

fn asset_url(asset_prefix: &str, name: &str) -> String {
    escape_html(&posix_path_join([asset_prefix, name]))
}

fn render_header(out: &mut String, ctx: &PageContext, escaped_title: &str) {
    let root_href = escape_html(&ctx.directory_root_path);
    let _ = write!(
        out,
        concat!(
            "<header>\n",
            "  <div class=\"container\">\n",
            "    <nav>\n",
            "      <a class=\"page-title\" href=\"{root_href}\">{escaped_title}</a>\n",
        ),
        root_href = root_href,
        escaped_title = escaped_title,
    );
    if !ctx.hide_links {
        out.push_str(concat!(
            "      <ul>\n",
            "        <li>\n",
            "          <a href=\"https://github.com/patrickdappollonio/http-server\" rel=\"noopener\" target=\"_blank\"><i class=\"fab fa-github\"></i> Github Repo</a>\n",
            "        </li>\n",
            "        <li>\n",
            "          <a href=\"https://ghcr.io/patrickdappollonio/docker-http-server\" rel=\"noopener\" target=\"_blank\"><i class=\"fab fa-docker\"></i> Container Image</a>\n",
            "        </li>\n",
            "      </ul>\n",
        ));
    }
    out.push_str("    </nav>\n  </div>\n</header>\n");

    if !ctx.banner_html.is_empty() {
        let _ = write!(
            out,
            "\n<section id=\"banner\">\n  <div class=\"container\">\n    {}\n  </div>\n</section>\n",
            ctx.banner_html
        );
    }
}

fn render_listing(out: &mut String, ctx: &PageContext) {
    out.push_str("\n<section id=\"directory-listing\">\n  <div class=\"container\">\n");
    if ctx.markdown_before_dir && !ctx.markdown_content.is_empty() {
        render_markdown_card(out, &ctx.markdown_content);
    }

    if ctx.should_render_files {
        out.push_str(concat!(
            "    <div class=\"card-large\">\n",
            "      <ul class=\"files\">\n",
            "        <li>\n",
            "          <span class=\"files-heading\">\n",
            "            <span class=\"name\"><strong>Name</strong></span>\n",
            "            <span class=\"size\"><strong>Size</strong></span>\n",
            "            <span class=\"date\"><strong>Modified</strong></span>\n",
            "          </span>\n",
            "        </li>\n",
        ));

        if !ctx.is_root {
            let up = escape_html(&ctx.up_directory);
            let _ = write!(
                out,
                concat!(
                    "        <li class=\"file\">\n",
                    "          <a href=\"{up}\">\n",
                    "            <span class=\"name\"><i class=\"fas fa-level-up-alt\"></i> ..</span>\n",
                    "            <span class=\"size\"></span>\n",
                    "            <span class=\"date\"></span>\n",
                    "          </a>\n",
                    "        </li>\n",
                ),
                up = up,
            );
        }

        for file in &ctx.files {
            let href = escape_html(&entry_href(
                &ctx.current_path,
                ctx.raw_current_path.as_deref(),
                file,
            ));
            let name = escape_html(&file.name);
            let icon = icon_for_file(file.is_dir, &file.name);
            let size = if file.is_dir {
                "-".to_owned()
            } else {
                humansize(file.size)
            };
            let date = escape_html(&format_entry_date(file));
            let _ = write!(
                out,
                concat!(
                    "        <li class=\"file\">\n",
                    "          <a href=\"{href}\" data-name=\"{name}\">\n",
                    "            <span class=\"name\"><i class=\"{icon}\"></i> {name}</span>\n",
                    "            <span class=\"size\">{size}</span>\n",
                    "            <span class=\"date\">{date}</span>\n",
                    "          </a>\n",
                    "        </li>\n",
                ),
                href = href,
                name = name,
                icon = icon,
                size = size,
                date = date,
            );
        }

        if ctx.files.is_empty() {
            out.push_str(concat!(
                "        <li class=\"file\">\n",
                "          <div class=\"no-files\">Directory is empty.</div>\n",
                "        </li>\n",
            ));
        }

        out.push_str("      </ul>\n    </div>\n");
    }

    if !ctx.markdown_before_dir && !ctx.markdown_content.is_empty() {
        render_markdown_card(out, &ctx.markdown_content);
    }

    out.push_str("  </div>\n</section>\n");
}

fn format_entry_date(file: &FileEntry) -> String {
    match file.mod_time_tz.as_deref() {
        Some(tz) if !tz.is_empty() => {
            format!("{} {tz}", file.mod_time.format("%b %-d, %Y %-I:%M%P"))
        }
        _ => format_pretty_time(&file.mod_time),
    }
}

fn render_markdown_card(out: &mut String, markdown_html: &str) {
    let _ = writeln!(
        out,
        concat!(
            "    <div class=\"card-large\">\n",
            "      <div class=\"markdown-body\">{markdown_html}</div>\n",
            "    </div>",
        ),
        markdown_html = markdown_html,
    );
}

fn render_footer(out: &mut String, ctx: &PageContext) {
    if ctx.hide_links {
        out.push('\n');
        return;
    }
    out.push_str(concat!(
        "\n<footer>\n",
        "  <div class=\"container\">\n",
        "    <p>\n",
        "      Powered by <a href=\"https://github.com/patrickdappollonio/http-server\" target=\"_blank\" rel=\"noopener\"><code>http-server</code></a>\n",
        "      by <a href=\"https://www.patrickdap.com/?ref=http-server\" target=\"_blank\" rel=\"noopener\">Patrick D'appollonio</a>.\n",
        "      Icons by <a href=\"https://fontawesome.com/\" target=\"_blank\" rel=\"nofollow noopener\">FontAwesome</a>.\n",
        "    </p>\n",
        "  </div>\n",
        "</footer>\n\n",
    ));
}

pub(crate) fn encode_url_path_bytes(path: &[u8]) -> String {
    path.split(|&b| b == b'/')
        .map(escape_path_segment_bytes)
        .collect::<Vec<_>>()
        .join("/")
}

fn entry_href(current_path: &str, raw_current_path: Option<&[u8]>, file: &FileEntry) -> String {
    let base = raw_current_path.unwrap_or(current_path.as_bytes());
    let name = file.raw_name.as_deref().unwrap_or(file.name.as_bytes());
    let joined = posix_path_join_bytes(&[base, name]);
    let mut encoded = encode_url_path_bytes(&joined);
    if file.is_dir {
        encoded.push('/');
    }
    encoded
}

fn escape_html(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for ch in input.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(ch),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use chrono::{FixedOffset, TimeZone, Utc};

    use super::*;

    fn base_context() -> PageContext {
        let ts = Utc
            .with_ymd_and_hms(2023, 1, 2, 15, 4, 5)
            .unwrap()
            .fixed_offset();
        PageContext {
            version: "2.10.3".to_owned(),
            page_title: String::new(),
            directory_root_path: "/".to_owned(),
            current_path: "/docs/".to_owned(),
            raw_current_path: None,
            asset_prefix: "/_/v1/assets".to_owned(),
            custom_css: String::new(),
            banner_html: String::new(),
            is_root: false,
            up_directory: "/".to_owned(),
            files: vec![
                FileEntry {
                    name: "sub dir".to_owned(),
                    raw_name: None,
                    size: 0,
                    is_dir: true,
                    mod_time: ts,
                    mod_time_tz: None,
                },
                FileEntry {
                    name: "track#1.md".to_owned(),
                    raw_name: None,
                    size: 1536,
                    is_dir: false,
                    mod_time: ts,
                    mod_time_tz: None,
                },
            ],
            should_render_files: true,
            hide_links: false,
            disable_markdown: false,
            markdown_before_dir: false,
            markdown_content: String::new(),
        }
    }

    #[test]
    fn renders_directory_listing_structure_icons_sizes_dates_and_urls() {
        let html = render_page(&base_context());
        assert!(html.contains(
            "<meta name=\"generator\" content=\"github.com/patrickdappollonio/http-server 2.10.3\">"
        ));
        assert!(html.contains("<title>HTTP File Server</title>"));
        assert!(html.contains("<link rel=\"stylesheet\" href=\"/_/v1/assets/style.css\">"));
        assert!(html.contains("<link rel=\"stylesheet\" href=\"/_/v1/assets/gfm.css\">"));
        assert!(html.contains("<!-- custom css: \"\" -->"));
        assert!(html.contains("https://github.com/patrickdappollonio/http-server"));
        assert!(html.contains("<footer>"));
        assert!(html.contains("<a href=\"/\">"));
        assert!(html.contains("<i class=\"fas fa-level-up-alt\"></i> .."));
        assert!(html.contains("<a href=\"/docs/sub%20dir/\" data-name=\"sub dir\">"));
        assert!(html.contains("<i class=\"fas fa-folder\"></i> sub dir"));
        assert!(html.contains("<span class=\"size\">-</span>"));
        assert!(html.contains("<a href=\"/docs/track%231.md\" data-name=\"track#1.md\">"));
        assert!(html.contains("<i class=\"fab fa-markdown\"></i> track#1.md"));
        assert!(html.contains("<span class=\"size\">1.5 KB</span>"));
        assert!(html.contains("<span class=\"date\">Jan 2, 2023 3:04pm +0000</span>"));
        assert!(html.contains("<script src=\"/_/v1/assets/code.js\"></script>"));
        assert!(html.contains("\n  <meta charset=\"utf-8\">\n"));
        assert!(html.contains("\n          <a href=\"/docs/sub%20dir/\" data-name=\"sub dir\">\n"));
        assert!(html.contains("\n  <div class=\"container\">\n    <p>\n"));
    }

    #[test]
    fn empty_dir_and_root_hide_parent_row() {
        let mut ctx = base_context();
        ctx.is_root = true;
        ctx.files.clear();
        let html = render_page(&ctx);
        assert!(
            !html.contains("fa-level-up-alt"),
            "root must omit .. row: {html}"
        );
        assert!(html.contains("<div class=\"no-files\">Directory is empty.</div>"));
    }

    #[test]
    fn markdown_before_and_after_dir_and_hide_files() {
        let mut ctx = base_context();
        ctx.markdown_content = "<p>Hello MD</p>".to_owned();
        ctx.markdown_before_dir = true;
        let before = render_page(&ctx);
        let md_pos = before
            .find("<div class=\"markdown-body\"><p>Hello MD</p></div>")
            .unwrap();
        let files_pos = before.find("<ul class=\"files\">").unwrap();
        assert!(md_pos < files_pos, "markdown should precede file list");

        ctx.markdown_before_dir = false;
        let after = render_page(&ctx);
        let md_pos = after
            .find("<div class=\"markdown-body\"><p>Hello MD</p></div>")
            .unwrap();
        let files_pos = after.find("<ul class=\"files\">").unwrap();
        assert!(files_pos < md_pos, "markdown should follow file list");

        ctx.should_render_files = false;
        let hidden = render_page(&ctx);
        assert!(
            !hidden.contains("<ul class=\"files\">"),
            "files should be hidden"
        );
        assert!(hidden.contains("<div class=\"markdown-body\"><p>Hello MD</p></div>"));
    }

    #[test]
    fn disable_markdown_hide_links_custom_css_and_banner() {
        let mut ctx = base_context();
        ctx.disable_markdown = true;
        ctx.hide_links = true;
        ctx.custom_css = "/custom.css".to_owned();
        ctx.banner_html = "<strong>Notice</strong>".to_owned();
        ctx.page_title = "My <Files>".to_owned();

        let html = render_page(&ctx);
        assert!(
            !html.contains("gfm.css"),
            "gfm.css must be omitted when disabled: {html}"
        );
        assert!(
            !html.contains("Container Image"),
            "header links must be hidden: {html}"
        );
        assert!(!html.contains("<footer>"), "footer must be hidden: {html}");
        assert!(html.contains("<!-- custom css: \"/custom.css\" -->"));
        assert!(html.contains("<link rel=\"stylesheet\" href=\"/custom.css\">"));
        assert!(html.contains("<section id=\"banner\">"));
        assert!(html.contains("<strong>Notice</strong>"));
        assert!(html.contains("<title>My &lt;Files&gt;</title>"));
    }

    #[test]
    fn escapes_html_in_names_and_percent_encodes_raw_non_utf8_href() {
        let mut ctx = base_context();
        ctx.files = vec![
            FileEntry {
                name: "<script>\"x\"</script>".to_owned(),
                raw_name: None,
                size: 5,
                is_dir: false,
                mod_time: ctx.files[0].mod_time,
                mod_time_tz: None,
            },
            FileEntry {
                name: "bad\u{fffd}file.txt".to_owned(),
                raw_name: Some(b"bad\xff\xfefile.txt".to_vec()),
                size: 7,
                is_dir: false,
                mod_time: ctx.files[0].mod_time,
                mod_time_tz: None,
            },
        ];
        let html = render_page(&ctx);
        assert!(html.contains("data-name=\"&lt;script&gt;&quot;x&quot;&lt;/script&gt;\""));
        assert!(!html.contains("<script>\"x\"</script>"));
        assert!(html.contains("href=\"/docs/bad%FF%FEfile.txt\""));

        ctx.current_path = "/bad\u{fffd}dir/".to_owned();
        ctx.raw_current_path = Some(b"/bad\xffdir/".to_vec());
        ctx.files = vec![
            FileEntry {
                name: "hello.txt".to_owned(),
                raw_name: None,
                size: 5,
                is_dir: false,
                mod_time: ctx.files[0].mod_time,
                mod_time_tz: None,
            },
            FileEntry {
                name: "sub".to_owned(),
                raw_name: None,
                size: 0,
                is_dir: true,
                mod_time: ctx.files[0].mod_time,
                mod_time_tz: None,
            },
            FileEntry {
                name: "raw\u{fffd}.bin".to_owned(),
                raw_name: Some(b"raw\xfe.bin".to_vec()),
                size: 3,
                is_dir: false,
                mod_time: ctx.files[0].mod_time,
                mod_time_tz: None,
            },
        ];
        let raw_dir_html = render_page(&ctx);
        assert!(raw_dir_html.contains("href=\"/bad%FFdir/hello.txt\""));
        assert!(raw_dir_html.contains("href=\"/bad%FFdir/sub/\""));
        assert!(raw_dir_html.contains("href=\"/bad%FFdir/raw%FE.bin\""));
        assert!(!raw_dir_html.contains("%EF%BF%BD"));
    }

    #[test]
    fn custom_css_comment_neutralizes_html5_comment_close() {
        let mut ctx = base_context();
        ctx.custom_css = "a-->b--!><script>alert(1)</script>".to_owned();
        let html = render_page(&ctx);
        let comment_line = html
            .lines()
            .find(|line| line.contains("<!-- custom css:"))
            .expect("missing custom css comment line");
        assert!(
            !comment_line.contains("a-->") && !comment_line.contains("b--!>"),
            "comment terminator must be neutralized: {comment_line}"
        );
        assert!(
            comment_line.contains("--&gt;") && comment_line.contains("--!&gt;"),
            "expected escaped comment terminators: {comment_line}"
        );
    }

    #[test]
    fn file_entry_mod_time_tz_formats_named_timezones_and_falls_back_when_none() {
        let mut ctx = base_context();
        let utc_ts = Utc
            .with_ymd_and_hms(2023, 1, 2, 15, 4, 5)
            .unwrap()
            .fixed_offset();
        let est_ts = FixedOffset::west_opt(5 * 3600)
            .unwrap()
            .with_ymd_and_hms(2023, 1, 2, 10, 4, 5)
            .unwrap();
        ctx.files = vec![
            FileEntry {
                name: "utc.txt".to_owned(),
                raw_name: None,
                size: 1,
                is_dir: false,
                mod_time: utc_ts,
                mod_time_tz: Some("UTC".to_owned()),
            },
            FileEntry {
                name: "est.txt".to_owned(),
                raw_name: None,
                size: 1,
                is_dir: false,
                mod_time: est_ts,
                mod_time_tz: Some("EST".to_owned()),
            },
            FileEntry {
                name: "fallback.txt".to_owned(),
                raw_name: None,
                size: 1,
                is_dir: false,
                mod_time: utc_ts,
                mod_time_tz: None,
            },
        ];
        let html = render_page(&ctx);
        assert!(
            html.contains("<span class=\"date\">Jan 2, 2023 3:04pm UTC</span>"),
            "expected UTC date: {html}"
        );
        assert!(
            html.contains("<span class=\"date\">Jan 2, 2023 10:04am EST</span>"),
            "expected EST date: {html}"
        );
        assert!(
            html.contains("<span class=\"date\">Jan 2, 2023 3:04pm +0000</span>"),
            "expected fallback offset date: {html}"
        );
    }
}
