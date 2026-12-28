//! Goldmark-compatible Markdown and inline banner rendering.

use std::collections::{HashMap, HashSet};
use std::fmt::Write as _;
use std::ops::Range;
use std::sync::LazyLock;

use pulldown_cmark::{Alignment, CodeBlockKind, Event, HeadingLevel, Options, Parser, Tag, TagEnd};
use regex::Regex;

/// Filenames automatically rendered in directory listings and as index markdown.
pub const ALLOWED_INDEX_FILES: &[&str] = &[
    "README.md",
    "README.markdown",
    "readme.md",
    "readme.markdown",
    "index.md",
    "index.markdown",
];

const NOTE_ICON_PATH: &str = r#"<path d="M0 8a8 8 0 1 1 16 0A8 8 0 0 1 0 8Zm8-6.5a6.5 6.5 0 1 0 0 13 6.5 6.5 0 0 0 0-13ZM6.5 7.75A.75.75 0 0 1 7.25 7h1a.75.75 0 0 1 .75.75v2.75h.25a.75.75 0 0 1 0 1.5h-2a.75.75 0 0 1 0-1.5h.25v-2h-.25a.75.75 0 0 1-.75-.75ZM8 6a1 1 0 1 1 0-2 1 1 0 0 1 0 2Z"></path>"#;
const TIP_ICON_PATH: &str = r#"<path d="M8 1.5c-2.363 0-4 1.69-4 3.75 0 .984.424 1.625.984 2.304l.214.253c.223.264.47.556.673.848.284.411.537.896.621 1.49a.75.75 0 0 1-1.484.211c-.04-.282-.163-.547-.37-.847a8.456 8.456 0 0 0-.542-.68c-.084-.1-.173-.205-.268-.32C3.201 7.75 2.5 6.766 2.5 5.25 2.5 2.31 4.863 0 8 0s5.5 2.31 5.5 5.25c0 1.516-.701 2.5-1.328 3.259-.095.115-.184.22-.268.319-.207.245-.383.453-.541.681-.208.3-.33.565-.37.847a.751.751 0 0 1-1.485-.212c.084-.593.337-1.078.621-1.489.203-.292.45-.584.673-.848.075-.088.147-.173.213-.253.561-.679.985-1.32.985-2.304 0-2.06-1.637-3.75-4-3.75ZM5.75 12h4.5a.75.75 0 0 1 0 1.5h-4.5a.75.75 0 0 1 0-1.5ZM6 15.25a.75.75 0 0 1 .75-.75h2.5a.75.75 0 0 1 0 1.5h-2.5a.75.75 0 0 1-.75-.75Z"></path>"#;
const IMPORTANT_ICON_PATH: &str = r#"<path d="M0 1.75C0 .784.784 0 1.75 0h12.5C15.216 0 16 .784 16 1.75v9.5A1.75 1.75 0 0 1 14.25 13H8.06l-2.573 2.573A1.458 1.458 0 0 1 3 14.543V13H1.75A1.75 1.75 0 0 1 0 11.25Zm1.75-.25a.25.25 0 0 0-.25.25v9.5c0 .138.112.25.25.25h2a.75.75 0 0 1 .75.75v2.19l2.72-2.72a.749.749 0 0 1 .53-.22h6.5a.25.25 0 0 0 .25-.25v-9.5a.25.25 0 0 0-.25-.25Zm7 2.25v2.5a.75.75 0 0 1-1.5 0v-2.5a.75.75 0 0 1 1.5 0ZM9 9a1 1 0 1 1-2 0 1 1 0 0 1 2 0Z"></path>"#;
const WARNING_ICON_PATH: &str = r#"<path d="M6.457 1.047c.659-1.234 2.427-1.234 3.086 0l6.082 11.378A1.75 1.75 0 0 1 14.082 15H1.918a1.75 1.75 0 0 1-1.543-2.575Zm1.763.707a.25.25 0 0 0-.44 0L1.698 13.132a.25.25 0 0 0 .22.368h12.164a.25.25 0 0 0 .22-.368Zm.53 3.996v2.5a.75.75 0 0 1-1.5 0v-2.5a.75.75 0 0 1 1.5 0ZM9 11a1 1 0 1 1-2 0 1 1 0 0 1 2 0Z"></path>"#;
const CAUTION_ICON_PATH: &str = r#"<path d="M4.47.22A.749.749 0 0 1 5 0h6c.199 0 .389.079.53.22l4.25 4.25c.141.14.22.331.22.53v6a.749.749 0 0 1-.22.53l-4.25 4.25A.749.749 0 0 1 11 16H5a.749.749 0 0 1-.53-.22L.22 11.53A.749.749 0 0 1 0 11V5c0-.199.079-.389.22-.53Zm.84 1.28L1.5 5.31v5.38l3.81 3.81h5.38l3.81-3.81V5.31L10.69 1.5ZM8 4a.75.75 0 0 1 .75.75v3.5a.75.75 0 0 1-1.5 0v-3.5A.75.75 0 0 1 8 4Zm0 8a1 1 0 1 1 0-2 1 1 0 0 1 0 2Z"></path>"#;

const LINKIFY_PATTERN: &str = r#"(?:https?://[^\s<>"]+|mailto:[^\s<>"]+@[^\s<>"]+)"#;
static LINKIFY_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(LINKIFY_PATTERN).expect("linkify regex is valid"));

const BANNER_SENTINEL: &str = "Z ";

type OffsetEvent<'a> = (Event<'a>, Range<usize>);

#[derive(Clone, Copy, PartialEq, Eq)]
enum ContainerKind {
    BlockQuote,
    Admonition,
    UnwrappedBlockQuote,
    Other,
}

#[derive(Clone, Copy)]
enum CodeKind {
    Mermaid,
    Normal,
}

struct ImageState {
    dest_url: String,
    title: String,
    alt: String,
}

struct HeadingState {
    level: u8,
    inner_html: String,
    plain_text: String,
}

struct RenderState<'a> {
    source: &'a str,
    allow_html: bool,
    heading_ids: HashSet<String>,
    has_mermaid: bool,
    footnote_defs: HashMap<String, Vec<OffsetEvent<'a>>>,
    footnote_order: Vec<String>,
    footnote_counts: HashMap<String, (usize, usize)>,
}

/// Renders full Markdown with raw HTML and dangerous URL schemes disabled.
#[must_use]
pub fn render_markdown(input: &str, mermaid_asset_url: &str) -> String {
    render_markdown_with_options(input, mermaid_asset_url, false)
}

/// Renders full Markdown with GFM, footnotes, definition lists, Mermaid, and admonitions.
#[must_use]
pub fn render_markdown_with_options(
    input: &str,
    mermaid_asset_url: &str,
    allow_html: bool,
) -> String {
    let options = Options::ENABLE_TABLES
        | Options::ENABLE_FOOTNOTES
        | Options::ENABLE_STRIKETHROUGH
        | Options::ENABLE_TASKLISTS
        | Options::ENABLE_DEFINITION_LIST;

    let events: Vec<OffsetEvent<'_>> = Parser::new_ext(input, options).into_offset_iter().collect();
    let mut state = RenderState {
        source: input,
        allow_html,
        heading_ids: HashSet::new(),
        has_mermaid: false,
        footnote_defs: HashMap::new(),
        footnote_order: Vec::new(),
        footnote_counts: HashMap::new(),
    };

    let mut out = String::with_capacity(input.len());
    render_event_slice(&events, &mut state, &mut out, true);

    let footnotes_html = if state.footnote_order.is_empty() {
        String::new()
    } else {
        let mut fn_out =
            String::from("<div class=\"footnotes\" role=\"doc-endnotes\">\n<hr>\n<ol>\n");
        let mut idx = 0;
        while idx < state.footnote_order.len() {
            let label = state.footnote_order[idx].clone();
            let num = idx + 1;
            let mut body = String::new();
            if let Some(def_events) = state.footnote_defs.remove(&label) {
                render_event_slice(&def_events, &mut state, &mut body, false);
            }
            let _ = writeln!(fn_out, "<li id=\"fn:{num}\">");
            let backref = format!(
                "&#160;<a href=\"#fnref:{num}\" class=\"footnote-backref\" role=\"doc-backlink\">&#x21a9;&#xfe0e;</a>"
            );
            if let Some(prefix) = body.strip_suffix("</p>\n") {
                fn_out.push_str(prefix);
                fn_out.push_str(&backref);
                fn_out.push_str("</p>\n");
            } else {
                fn_out.push_str(&body);
                fn_out.push_str(&backref);
                fn_out.push('\n');
            }
            fn_out.push_str("</li>\n");
            idx += 1;
        }
        fn_out.push_str("</ol>\n</div>\n");
        fn_out
    };

    if state.has_mermaid {
        let escaped_url = escape_html(mermaid_asset_url);
        let _ = write!(
            out,
            "<script src=\"{escaped_url}\"></script><script>mermaid.initialize({{startOnLoad: true}});</script>"
        );
    }

    out.push_str(&footnotes_html);
    out
}

/// Renders single-line inline banner Markdown without blocks, raw HTML, or dangerous URLs.
#[must_use]
pub fn render_banner_markdown(input: &str) -> String {
    let cleaned = input.replace(['\r', '\n'], "");
    if cleaned.bytes().all(|b| b.is_ascii_whitespace()) {
        return String::new();
    }

    // Prefixing a non-block sentinel keeps single-line input inside one paragraph so
    // leading '#', '-', '>', or fences remain literal text.
    let prefixed = format!("{BANNER_SENTINEL}{cleaned}");
    let mut out = String::with_capacity(cleaned.len());
    let mut skip_image_depth = 0_usize;

    for event in Parser::new_ext(&prefixed, Options::empty()) {
        if skip_image_depth > 0 {
            match event {
                Event::Start(Tag::Image { .. }) => skip_image_depth += 1,
                Event::End(TagEnd::Image) => skip_image_depth -= 1,
                _ => {}
            }
            continue;
        }

        match event {
            Event::Start(Tag::Paragraph) | Event::End(TagEnd::Paragraph) => {}
            Event::Start(Tag::Emphasis) => out.push_str("<em>"),
            Event::End(TagEnd::Emphasis) => out.push_str("</em>"),
            Event::Start(Tag::Strong) => out.push_str("<strong>"),
            Event::End(TagEnd::Strong) => out.push_str("</strong>"),
            Event::Start(Tag::Link {
                dest_url, title, ..
            }) => {
                out.push_str("<a href=\"");
                if !is_dangerous_url(&dest_url) {
                    push_escaped_href(&mut out, &dest_url);
                }
                out.push('"');
                if !title.is_empty() {
                    out.push_str(" title=\"");
                    push_escaped_html(&mut out, &title);
                    out.push('"');
                }
                out.push('>');
            }
            Event::End(TagEnd::Link) => out.push_str("</a>"),
            Event::Start(Tag::Image { .. }) => skip_image_depth = 1,
            Event::Code(code) => {
                out.push_str("<code>");
                push_escaped_html(&mut out, &code);
                out.push_str("</code>");
            }
            Event::Text(text) | Event::InlineHtml(text) | Event::Html(text) => {
                push_escaped_html(&mut out, &text);
            }
            Event::SoftBreak | Event::HardBreak => out.push(' '),
            _ => {}
        }
    }

    out.strip_prefix(BANNER_SENTINEL)
        .or_else(|| out.strip_prefix(BANNER_SENTINEL.trim_end()))
        .unwrap_or(&out)
        .to_owned()
}

struct AdmonitionStart<'a> {
    raw_type: &'a str,
    next_pos: usize,
    continues_paragraph: bool,
    skipped_inline_ends: Vec<TagEnd>,
}

fn detect_admonition_start<'a>(
    events: &[OffsetEvent<'a>],
    pos: usize,
    source: &'a str,
) -> Option<AdmonitionStart<'a>> {
    let (Event::Start(Tag::Paragraph), para_range) = events.get(pos + 1)? else {
        return None;
    };
    let (first_inline, first_range) = events.get(pos + 2)?;
    if matches!(first_inline, Event::End(TagEnd::Paragraph)) || first_range.start > para_range.end {
        return None;
    }

    let para_slice = &source[first_range.start..para_range.end];
    let first_line = para_slice.split('\n').next().unwrap_or(para_slice);
    let trimmed = first_line.strip_suffix('\r').unwrap_or(first_line).trim();
    let after_prefix = trimmed.strip_prefix("[!")?;
    let end_bracket = after_prefix.find(']')?;
    let raw_type = &after_prefix[..end_bracket];

    let mut skipped_inline_ends = Vec::new();
    let mut cur = pos + 2;
    while cur < events.len() {
        match &events[cur].0 {
            Event::End(TagEnd::Paragraph) => {
                return Some(AdmonitionStart {
                    raw_type,
                    next_pos: cur + 1,
                    continues_paragraph: false,
                    skipped_inline_ends,
                });
            }
            Event::SoftBreak | Event::HardBreak => {
                if matches!(
                    events.get(cur + 1),
                    Some((Event::End(TagEnd::Paragraph), _))
                ) {
                    return Some(AdmonitionStart {
                        raw_type,
                        next_pos: cur + 2,
                        continues_paragraph: false,
                        skipped_inline_ends,
                    });
                }
                return Some(AdmonitionStart {
                    raw_type,
                    next_pos: cur + 1,
                    continues_paragraph: true,
                    skipped_inline_ends,
                });
            }
            Event::Start(tag) => skipped_inline_ends.push(tag.to_end()),
            Event::End(end_tag) if skipped_inline_ends.last() == Some(end_tag) => {
                skipped_inline_ends.pop();
            }
            _ => {}
        }
        cur += 1;
    }

    None
}

fn render_event_slice<'a>(
    events: &[OffsetEvent<'a>],
    state: &mut RenderState<'a>,
    root_out: &mut String,
    capture_footnotes: bool,
) {
    let mut container_stack: Vec<ContainerKind> = Vec::new();
    let mut table_alignments: Vec<Alignment> = Vec::new();
    let mut table_col = 0_usize;
    let mut in_table_head = false;
    let mut in_tbody = false;
    let mut code_kind: Option<CodeKind> = None;
    let mut heading: Option<HeadingState> = None;
    let mut image_stack: Vec<ImageState> = Vec::new();
    let mut link_depth = 0_usize;
    let mut raw_anchor = RawAnchorTracker::default();
    let mut pending_skip_ends: Vec<TagEnd> = Vec::new();
    let mut inline_after_skip_depth = 0_usize;
    let mut in_html_block = false;
    let mut emitted_html_block_placeholder = false;

    let mut pos = 0;
    while pos < events.len() {
        if capture_footnotes && let Event::Start(Tag::FootnoteDefinition(label)) = &events[pos].0 {
            let mut depth = 1_usize;
            let start = pos + 1;
            pos = start;
            while pos < events.len() && depth > 0 {
                match &events[pos].0 {
                    Event::Start(Tag::FootnoteDefinition(_)) => depth += 1,
                    Event::End(TagEnd::FootnoteDefinition) => depth -= 1,
                    _ => {}
                }
                if depth > 0 {
                    pos += 1;
                }
            }
            state
                .footnote_defs
                .insert(label.to_lowercase(), events[start..pos].to_vec());
            pos += 1;
            continue;
        }

        if let Some(img) = image_stack.last_mut() {
            match &events[pos].0 {
                Event::Start(Tag::Image { .. }) => {
                    image_stack.push(ImageState {
                        dest_url: String::new(),
                        title: String::new(),
                        alt: String::new(),
                    });
                }
                Event::End(TagEnd::Image) => {
                    let finished = image_stack.pop().expect("image stack is non-empty");
                    if image_stack.is_empty() {
                        let out = active_out(root_out, heading.as_mut());
                        emit_image(out, &finished, state.allow_html);
                        if let Some(h) = heading.as_mut() {
                            h.plain_text.push_str(&finished.alt);
                        }
                    } else if let Some(parent) = image_stack.last_mut() {
                        parent.alt.push_str(&finished.alt);
                    }
                }
                Event::Text(text) | Event::Code(text) => img.alt.push_str(text),
                Event::SoftBreak | Event::HardBreak => img.alt.push(' '),
                _ => {}
            }
            pos += 1;
            continue;
        }

        if !pending_skip_ends.is_empty() {
            match &events[pos].0 {
                Event::End(TagEnd::Paragraph) => {
                    pending_skip_ends.clear();
                    inline_after_skip_depth = 0;
                }
                Event::Start(tag) if !matches!(tag, Tag::Image { .. }) => {
                    inline_after_skip_depth += 1;
                }
                Event::End(end_tag) => {
                    if inline_after_skip_depth > 0 {
                        inline_after_skip_depth -= 1;
                    } else if pending_skip_ends.last() == Some(end_tag) {
                        pending_skip_ends.pop();
                        pos += 1;
                        continue;
                    }
                }
                _ => {}
            }
        }

        match &events[pos].0 {
            Event::Start(Tag::BlockQuote(_)) => {
                let out = active_out(root_out, heading.as_mut());
                if let Some(adm) = detect_admonition_start(events, pos, state.source) {
                    emit_admonition_open(out, adm.raw_type);
                    container_stack.push(ContainerKind::Admonition);
                    if adm.continues_paragraph {
                        out.push_str("<p>");
                        pending_skip_ends = adm.skipped_inline_ends;
                        inline_after_skip_depth = 0;
                    }
                    pos = adm.next_pos;
                    continue;
                }
                if container_stack.last() == Some(&ContainerKind::Admonition) {
                    container_stack.push(ContainerKind::UnwrappedBlockQuote);
                } else {
                    out.push_str("<blockquote>\n");
                    container_stack.push(ContainerKind::BlockQuote);
                }
            }
            Event::End(TagEnd::BlockQuote(_)) => {
                let out = active_out(root_out, heading.as_mut());
                match container_stack.pop() {
                    Some(ContainerKind::Admonition) => out.push_str("</div>\n"),
                    Some(ContainerKind::UnwrappedBlockQuote) => {}
                    Some(ContainerKind::BlockQuote | ContainerKind::Other) | None => {
                        out.push_str("</blockquote>\n");
                    }
                }
            }
            Event::Start(Tag::Heading { level, .. }) => {
                heading = Some(HeadingState {
                    level: heading_level_num(*level),
                    inner_html: String::new(),
                    plain_text: String::new(),
                });
            }
            Event::End(TagEnd::Heading(_)) => {
                if let Some(finished) = heading.take() {
                    let slug = generate_heading_id(&finished.plain_text, &mut state.heading_ids);
                    let _ = writeln!(
                        root_out,
                        "<h{} class=\"content-header\" id=\"{slug}\">{}\
<a href=\"#{slug}\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h{}>",
                        finished.level, finished.inner_html, finished.level
                    );
                }
            }
            Event::Start(Tag::Paragraph) => {
                active_out(root_out, heading.as_mut()).push_str("<p>");
            }
            Event::End(TagEnd::Paragraph) => {
                active_out(root_out, heading.as_mut()).push_str("</p>\n");
            }
            Event::Start(Tag::CodeBlock(kind)) => {
                let out = active_out(root_out, heading.as_mut());
                match kind {
                    CodeBlockKind::Fenced(info) => {
                        let lang = info.split_whitespace().next().unwrap_or("");
                        if lang == "mermaid" {
                            state.has_mermaid = true;
                            code_kind = Some(CodeKind::Mermaid);
                            out.push_str("<pre class=\"mermaid\">");
                        } else if lang.is_empty() {
                            code_kind = Some(CodeKind::Normal);
                            out.push_str("<pre><code>");
                        } else {
                            code_kind = Some(CodeKind::Normal);
                            out.push_str("<pre><code class=\"language-");
                            push_escaped_html(out, lang);
                            out.push_str("\">");
                        }
                    }
                    CodeBlockKind::Indented => {
                        code_kind = Some(CodeKind::Normal);
                        out.push_str("<pre><code>");
                    }
                }
            }
            Event::End(TagEnd::CodeBlock) => {
                let out = active_out(root_out, heading.as_mut());
                match code_kind.take() {
                    Some(CodeKind::Mermaid) => out.push_str("</pre>\n"),
                    Some(CodeKind::Normal) | None => out.push_str("</code></pre>\n"),
                }
            }
            Event::Start(Tag::List(Some(1))) => {
                active_out(root_out, heading.as_mut()).push_str("<ol>\n");
            }
            Event::Start(Tag::List(Some(start))) => {
                let out = active_out(root_out, heading.as_mut());
                let _ = writeln!(out, "<ol start=\"{start}\">");
            }
            Event::Start(Tag::List(None)) => {
                active_out(root_out, heading.as_mut()).push_str("<ul>\n");
            }
            Event::End(TagEnd::List(ordered)) => {
                let tag = if *ordered { "</ol>\n" } else { "</ul>\n" };
                active_out(root_out, heading.as_mut()).push_str(tag);
            }
            Event::Start(Tag::Item) => {
                container_stack.push(ContainerKind::Other);
                active_out(root_out, heading.as_mut()).push_str("<li>");
            }
            Event::End(TagEnd::Item) => {
                container_stack.pop();
                active_out(root_out, heading.as_mut()).push_str("</li>\n");
            }
            Event::Start(Tag::Emphasis) => {
                active_out(root_out, heading.as_mut()).push_str("<em>");
            }
            Event::End(TagEnd::Emphasis) => {
                active_out(root_out, heading.as_mut()).push_str("</em>");
            }
            Event::Start(Tag::Strong) => {
                active_out(root_out, heading.as_mut()).push_str("<strong>");
            }
            Event::End(TagEnd::Strong) => {
                active_out(root_out, heading.as_mut()).push_str("</strong>");
            }
            Event::Start(Tag::Strikethrough) => {
                active_out(root_out, heading.as_mut()).push_str("<del>");
            }
            Event::End(TagEnd::Strikethrough) => {
                active_out(root_out, heading.as_mut()).push_str("</del>");
            }
            Event::Start(Tag::Link {
                dest_url, title, ..
            }) => {
                link_depth += 1;
                let out = active_out(root_out, heading.as_mut());
                out.push_str("<a href=\"");
                if state.allow_html || !is_dangerous_markdown_url(dest_url) {
                    push_escaped_href(out, dest_url);
                }
                out.push('"');
                if !title.is_empty() {
                    out.push_str(" title=\"");
                    push_escaped_html(out, title);
                    out.push('"');
                }
                out.push('>');
            }
            Event::End(TagEnd::Link) => {
                link_depth = link_depth.saturating_sub(1);
                active_out(root_out, heading.as_mut()).push_str("</a>");
            }
            Event::Start(Tag::Image {
                dest_url, title, ..
            }) => {
                image_stack.push(ImageState {
                    dest_url: dest_url.to_string(),
                    title: title.to_string(),
                    alt: String::new(),
                });
            }
            Event::Start(Tag::Table(alignments)) => {
                table_alignments.clone_from(alignments);
                in_tbody = false;
                active_out(root_out, heading.as_mut()).push_str("<table>\n");
            }
            Event::End(TagEnd::Table) => {
                let out = active_out(root_out, heading.as_mut());
                if in_tbody {
                    out.push_str("</tbody>\n");
                    in_tbody = false;
                }
                out.push_str("</table>\n");
                table_alignments.clear();
            }
            Event::Start(Tag::TableHead) => {
                in_table_head = true;
                table_col = 0;
                active_out(root_out, heading.as_mut()).push_str("<thead>\n<tr>\n");
            }
            Event::End(TagEnd::TableHead) => {
                in_table_head = false;
                active_out(root_out, heading.as_mut()).push_str("</tr>\n</thead>\n");
            }
            Event::Start(Tag::TableRow) => {
                let out = active_out(root_out, heading.as_mut());
                if !in_tbody {
                    out.push_str("<tbody>\n");
                    in_tbody = true;
                }
                table_col = 0;
                out.push_str("<tr>\n");
            }
            Event::End(TagEnd::TableRow) => {
                active_out(root_out, heading.as_mut()).push_str("</tr>\n");
            }
            Event::Start(Tag::TableCell) => {
                let out = active_out(root_out, heading.as_mut());
                let tag = if in_table_head { "th" } else { "td" };
                let align = table_alignments
                    .get(table_col)
                    .copied()
                    .unwrap_or(Alignment::None);
                table_col += 1;
                match align {
                    Alignment::Left => {
                        let _ = write!(out, "<{tag} style=\"text-align:left\">");
                    }
                    Alignment::Center => {
                        let _ = write!(out, "<{tag} style=\"text-align:center\">");
                    }
                    Alignment::Right => {
                        let _ = write!(out, "<{tag} style=\"text-align:right\">");
                    }
                    Alignment::None => {
                        let _ = write!(out, "<{tag}>");
                    }
                }
            }
            Event::End(TagEnd::TableCell) => {
                let tag = if in_table_head { "th" } else { "td" };
                let _ = writeln!(active_out(root_out, heading.as_mut()), "</{tag}>");
            }
            Event::Start(Tag::DefinitionList) => {
                active_out(root_out, heading.as_mut()).push_str("<dl>\n");
            }
            Event::End(TagEnd::DefinitionList) => {
                active_out(root_out, heading.as_mut()).push_str("</dl>\n");
            }
            Event::Start(Tag::DefinitionListTitle) => {
                active_out(root_out, heading.as_mut()).push_str("<dt>");
            }
            Event::End(TagEnd::DefinitionListTitle) => {
                active_out(root_out, heading.as_mut()).push_str("</dt>\n");
            }
            Event::Start(Tag::DefinitionListDefinition) => {
                container_stack.push(ContainerKind::Other);
                active_out(root_out, heading.as_mut()).push_str("<dd>");
            }
            Event::End(TagEnd::DefinitionListDefinition) => {
                container_stack.pop();
                active_out(root_out, heading.as_mut()).push_str("</dd>\n");
            }
            Event::TaskListMarker(checked) => {
                let out = active_out(root_out, heading.as_mut());
                if *checked {
                    out.push_str("<input disabled=\"\" type=\"checkbox\" checked=\"\"> ");
                } else {
                    out.push_str("<input disabled=\"\" type=\"checkbox\"> ");
                }
            }
            Event::FootnoteReference(label) => {
                let key = label.to_lowercase();
                let (num, ref_count) = if let Some(entry) = state.footnote_counts.get_mut(&key) {
                    entry.1 += 1;
                    *entry
                } else {
                    let next_num = state.footnote_order.len() + 1;
                    state.footnote_order.push(key.clone());
                    state.footnote_counts.insert(key, (next_num, 0));
                    (next_num, 0)
                };
                let id_suffix = if ref_count == 0 {
                    format!("fnref:{num}")
                } else {
                    format!("fnref{ref_count}:{num}")
                };
                let out = active_out(root_out, heading.as_mut());
                let _ = write!(
                    out,
                    "<sup id=\"{id_suffix}\"><a href=\"#fn:{num}\" class=\"footnote-ref\" role=\"doc-noteref\">{num}</a></sup>"
                );
            }
            Event::Code(code) => {
                if let Some(h) = heading.as_mut() {
                    h.plain_text.push_str(code);
                    h.inner_html.push_str("<code>");
                    push_escaped_html(&mut h.inner_html, code);
                    h.inner_html.push_str("</code>");
                } else {
                    root_out.push_str("<code>");
                    push_escaped_html(root_out, code);
                    root_out.push_str("</code>");
                }
            }
            Event::Text(text) => {
                if link_depth == 0 && !raw_anchor.is_inside_anchor() && code_kind.is_none() {
                    let (combined, next_pos) = collect_linkifiable_text(events, pos, state.source);
                    if let Some(h) = heading.as_mut() {
                        h.plain_text.push_str(&combined);
                        push_linkified_text(&mut h.inner_html, &combined);
                    } else {
                        push_linkified_text(root_out, &combined);
                    }
                    pos = next_pos;
                    continue;
                }
                if let Some(h) = heading.as_mut() {
                    h.plain_text.push_str(text);
                    push_escaped_html(&mut h.inner_html, text);
                } else {
                    push_escaped_html(root_out, text);
                }
            }
            Event::Html(html) => {
                if state.allow_html {
                    raw_anchor.update(html);
                    active_out(root_out, heading.as_mut()).push_str(html);
                } else if in_html_block {
                    if !emitted_html_block_placeholder {
                        active_out(root_out, heading.as_mut())
                            .push_str("<!-- raw HTML omitted -->\n");
                        emitted_html_block_placeholder = true;
                    }
                } else {
                    active_out(root_out, heading.as_mut()).push_str("<!-- raw HTML omitted -->");
                }
            }
            Event::InlineHtml(html) => {
                if state.allow_html {
                    raw_anchor.update(html);
                    active_out(root_out, heading.as_mut()).push_str(html);
                } else {
                    active_out(root_out, heading.as_mut()).push_str("<!-- raw HTML omitted -->");
                }
            }
            Event::SoftBreak => {
                if let Some(h) = heading.as_mut() {
                    h.plain_text.push(' ');
                    h.inner_html.push('\n');
                } else {
                    root_out.push('\n');
                }
            }
            Event::HardBreak => {
                if let Some(h) = heading.as_mut() {
                    h.plain_text.push(' ');
                    h.inner_html.push_str("<br>\n");
                } else {
                    root_out.push_str("<br>\n");
                }
            }
            Event::Rule => {
                active_out(root_out, heading.as_mut()).push_str("<hr>\n");
            }
            Event::Start(Tag::HtmlBlock) => {
                if !state.allow_html {
                    in_html_block = true;
                    emitted_html_block_placeholder = false;
                }
            }
            Event::End(TagEnd::HtmlBlock) => {
                if !state.allow_html {
                    if !emitted_html_block_placeholder {
                        active_out(root_out, heading.as_mut())
                            .push_str("<!-- raw HTML omitted -->\n");
                    }
                    in_html_block = false;
                    emitted_html_block_placeholder = false;
                }
            }
            Event::Start(Tag::FootnoteDefinition(_) | Tag::MetadataBlock(_))
            | Event::End(TagEnd::FootnoteDefinition | TagEnd::MetadataBlock(_) | TagEnd::Image)
            | Event::InlineMath(_)
            | Event::DisplayMath(_) => {}
        }

        pos += 1;
    }
}

fn active_out<'a>(
    root_out: &'a mut String,
    heading: Option<&'a mut HeadingState>,
) -> &'a mut String {
    match heading {
        Some(h) => &mut h.inner_html,
        None => root_out,
    }
}

fn heading_level_num(level: HeadingLevel) -> u8 {
    match level {
        HeadingLevel::H1 => 1,
        HeadingLevel::H2 => 2,
        HeadingLevel::H3 => 3,
        HeadingLevel::H4 => 4,
        HeadingLevel::H5 => 5,
        HeadingLevel::H6 => 6,
    }
}

fn generate_heading_id(raw_text: &str, used_ids: &mut HashSet<String>) -> String {
    let mut slug = String::new();
    for ch in raw_text.chars() {
        if ch.is_ascii_alphanumeric() {
            slug.push(ch.to_ascii_lowercase());
        } else if ch == ' ' || ch == '-' || ch == '_' {
            slug.push('-');
        }
    }
    if slug.is_empty() {
        slug.push_str("heading");
    }
    if used_ids.insert(slug.clone()) {
        return slug;
    }
    let mut suffix = 1_usize;
    loop {
        let candidate = format!("{slug}-{suffix}");
        if used_ids.insert(candidate.clone()) {
            return candidate;
        }
        suffix += 1;
    }
}

fn emit_image(out: &mut String, img: &ImageState, allow_html: bool) {
    let (raw_url, align) = if let Some(stripped) = img.dest_url.strip_suffix("#align-right") {
        (stripped, Some("right"))
    } else if let Some(stripped) = img.dest_url.strip_suffix("#align-center") {
        (stripped, Some("center"))
    } else if let Some(stripped) = img.dest_url.strip_suffix("#align-left") {
        (stripped, Some("left"))
    } else {
        (img.dest_url.as_str(), None)
    };

    out.push_str("<img src=\"");
    if allow_html || !is_dangerous_markdown_url(raw_url) {
        push_escaped_href(out, raw_url);
    }
    if let Some(dir) = align {
        let _ = write!(out, "\" align=\"{dir}");
    }
    out.push_str("\" alt=\"");
    push_escaped_html(out, &img.alt);
    out.push('"');
    if !img.title.is_empty() {
        out.push_str(" title=\"");
        push_escaped_html(out, &img.title);
        out.push('"');
    }
    out.push('>');
}

fn emit_admonition_open(out: &mut String, raw_type: &str) {
    let kind = raw_type.to_lowercase();
    let icon = match kind.as_str() {
        "tip" => TIP_ICON_PATH,
        "important" => IMPORTANT_ICON_PATH,
        "warning" => WARNING_ICON_PATH,
        "caution" => CAUTION_ICON_PATH,
        _ => NOTE_ICON_PATH,
    };
    let class_suffix = if !kind.is_empty()
        && kind
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
    {
        kind.as_str()
    } else {
        "note"
    };
    let escaped_title = escape_html(&uppercase_first_char(&kind));
    let _ = write!(
        out,
        "<div class=\"admonition admonition-{class_suffix}\">\
<p class=\"admonition-title\">\
<svg class=\"admonition-icon\" viewBox=\"0 0 16 16\" width=\"16\" height=\"16\" aria-hidden=\"true\">\
{icon}</svg><strong>{escaped_title}</strong></p>"
    );
}

fn uppercase_first_char(s: &str) -> String {
    let mut chars = s.chars();
    let Some(first) = chars.next() else {
        return String::new();
    };
    let mut out = String::with_capacity(s.len());
    for ch in first.to_uppercase() {
        out.push(ch);
    }
    out.push_str(chars.as_str());
    out
}

fn collect_linkifiable_text(
    events: &[OffsetEvent<'_>],
    start_pos: usize,
    source: &str,
) -> (String, usize) {
    let mut buf = String::new();
    let mut pos = start_pos;
    let mut last_end = events[start_pos].1.start;

    while pos < events.len() {
        match &events[pos] {
            (Event::Text(text), range) => {
                buf.push_str(text);
                last_end = range.end;
                pos += 1;
            }
            (Event::Start(Tag::Emphasis | Tag::Strong | Tag::Strikethrough), range)
                if range.start == last_end && ends_with_open_url(&buf) =>
            {
                let Some(end_pos) = find_plain_inline_end(events, pos) else {
                    break;
                };
                let span_end = events[end_pos].1.end;
                if range.start > span_end || span_end > source.len() {
                    break;
                }
                let raw = &source[range.start..span_end];
                if raw
                    .bytes()
                    .any(|b| b.is_ascii_whitespace() || matches!(b, b'<' | b'>' | b'"'))
                {
                    break;
                }
                buf.push_str(raw);
                last_end = span_end;
                pos = end_pos + 1;
            }
            _ => break,
        }
    }

    (buf, pos)
}

fn find_plain_inline_end(events: &[OffsetEvent<'_>], start_pos: usize) -> Option<usize> {
    let mut depth = 0_usize;
    let mut idx = start_pos;
    while idx < events.len() {
        match &events[idx].0 {
            Event::Start(Tag::Emphasis | Tag::Strong | Tag::Strikethrough) => depth += 1,
            Event::End(TagEnd::Emphasis | TagEnd::Strong | TagEnd::Strikethrough) => {
                depth -= 1;
                if depth == 0 {
                    return Some(idx);
                }
            }
            Event::Text(_) => {}
            _ => return None,
        }
        idx += 1;
    }
    None
}

fn ends_with_open_url(s: &str) -> bool {
    let tail_start = s
        .rfind(|c: char| c.is_ascii_whitespace() || matches!(c, '<' | '>' | '"'))
        .map_or(0, |idx| idx + 1);
    let tail = &s[tail_start..];
    for scheme in ["https://", "http://", "mailto:"] {
        if let Some(pos) = tail.rfind(scheme) {
            let preceded_by_alnum = tail[..pos]
                .chars()
                .next_back()
                .is_some_and(|c| c.is_ascii_alphanumeric());
            if !preceded_by_alnum {
                return true;
            }
        }
    }
    false
}

fn push_linkified_text(out: &mut String, text: &str) {
    let mut cursor = 0;
    for m in LINKIFY_RE.find_iter(text) {
        if m.start() > 0
            && text[..m.start()]
                .chars()
                .next_back()
                .is_some_and(|c| c.is_ascii_alphanumeric())
        {
            continue;
        }
        let trimmed = trim_link_trailing(m.as_str());
        let valid_target = if let Some(rest) = trimmed
            .strip_prefix("https://")
            .or_else(|| trimmed.strip_prefix("http://"))
        {
            !rest.is_empty()
        } else if let Some(rest) = trimmed.strip_prefix("mailto:") {
            rest.split_once('@')
                .is_some_and(|(local, domain)| !local.is_empty() && !domain.is_empty())
        } else {
            false
        };
        if !valid_target {
            continue;
        }

        push_escaped_html(out, &text[cursor..m.start()]);
        out.push_str("<a href=\"");
        push_escaped_href(out, trimmed);
        out.push_str("\">");
        push_escaped_html(out, trimmed);
        out.push_str("</a>");
        cursor = m.start() + trimmed.len();
    }
    push_escaped_html(out, &text[cursor..]);
}

fn trim_link_trailing(mut url: &str) -> &str {
    loop {
        let before = url;
        url = url.trim_end_matches(['.', ',', '!', '?', ':', ';', '\'', '*', '_', '~']);
        if url.ends_with(')') {
            let opens = url.bytes().filter(|&b| b == b'(').count();
            let closes = url.bytes().filter(|&b| b == b')').count();
            if closes > opens {
                url = &url[..url.len() - 1];
            }
        }
        if url == before {
            return url;
        }
    }
}

#[derive(Default)]
struct RawAnchorTracker {
    depth: usize,
    in_comment: bool,
}

impl RawAnchorTracker {
    fn is_inside_anchor(&self) -> bool {
        self.depth > 0
    }

    fn update(&mut self, html: &str) {
        let bytes = html.as_bytes();
        let mut idx = 0;
        while idx < bytes.len() {
            if self.in_comment {
                if bytes[idx..].starts_with(b"-->") {
                    self.in_comment = false;
                    idx += 3;
                } else if bytes[idx..].starts_with(b"--!>") {
                    self.in_comment = false;
                    idx += 4;
                } else {
                    idx += 1;
                }
                continue;
            }

            if bytes[idx] != b'<' {
                idx += 1;
                continue;
            }

            let rest = &bytes[idx..];
            if rest.starts_with(b"<!-->") {
                idx += 5;
                continue;
            }
            if rest.starts_with(b"<!--->") {
                idx += 6;
                continue;
            }
            if rest.starts_with(b"<!--") {
                self.in_comment = true;
                idx += 4;
                continue;
            }

            let Some(&after_lt) = bytes.get(idx + 1) else {
                break;
            };
            let (is_closing, name_start) = if after_lt == b'/' {
                (true, idx + 2)
            } else if after_lt.is_ascii_alphabetic() {
                (false, idx + 1)
            } else {
                idx += 1;
                continue;
            };

            if !bytes.get(name_start).is_some_and(u8::is_ascii_alphabetic) {
                idx += 1;
                continue;
            }

            let mut name_end = name_start;
            while name_end < bytes.len()
                && (bytes[name_end].is_ascii_alphanumeric()
                    || matches!(bytes[name_end], b'-' | b':'))
            {
                name_end += 1;
            }
            let is_anchor = bytes[name_start..name_end].eq_ignore_ascii_case(b"a");

            let mut scan = name_end;
            let mut quote: Option<u8> = None;
            let mut last_non_ws = 0_u8;
            let mut saw_gt = false;
            while scan < bytes.len() {
                let b = bytes[scan];
                if let Some(q) = quote {
                    if b == q {
                        quote = None;
                        last_non_ws = q;
                    }
                } else if b == b'"' || b == b'\'' {
                    quote = Some(b);
                } else if b == b'>' {
                    saw_gt = true;
                    scan += 1;
                    break;
                } else if !b.is_ascii_whitespace() {
                    last_non_ws = b;
                }
                scan += 1;
            }

            if is_anchor && saw_gt {
                if is_closing {
                    self.depth = self.depth.saturating_sub(1);
                } else if last_non_ws != b'/' {
                    self.depth += 1;
                }
            }
            idx = scan;
        }
    }
}

fn is_dangerous_markdown_url(url: &str) -> bool {
    is_dangerous_url(url) && !is_safe_data_image_url(url)
}

fn is_safe_data_image_url(url: &str) -> bool {
    const SAFE_PREFIXES: &[&str] = &[
        "data:image/png;base64,",
        "data:image/gif;base64,",
        "data:image/jpeg;base64,",
        "data:image/webp;base64,",
    ];
    let trimmed = url.trim_start_matches(|c: char| c.is_ascii() && (c as u8) <= 0x20);
    SAFE_PREFIXES.iter().any(|prefix| {
        trimmed
            .get(..prefix.len())
            .is_some_and(|head| head.eq_ignore_ascii_case(prefix))
    })
}

fn is_dangerous_url(url: &str) -> bool {
    let normalized: String = url
        .chars()
        .filter(|&c| !(c.is_ascii() && (c as u8) <= 0x20))
        .map(|c| c.to_ascii_lowercase())
        .collect();
    normalized.starts_with("javascript:")
        || normalized.starts_with("vbscript:")
        || normalized.starts_with("file:")
        || normalized.starts_with("data:")
}

fn escape_html(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    push_escaped_html(&mut out, input);
    out
}

fn push_escaped_html(out: &mut String, input: &str) {
    for ch in input.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            _ => out.push(ch),
        }
    }
}

fn push_escaped_href(out: &mut String, url: &str) {
    let bytes = url.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        let b = bytes[i];
        match b {
            b'&' => out.push_str("&amp;"),
            b'%' => {
                if i + 2 < bytes.len()
                    && bytes[i + 1].is_ascii_hexdigit()
                    && bytes[i + 2].is_ascii_hexdigit()
                {
                    out.push('%');
                    out.push(bytes[i + 1] as char);
                    out.push(bytes[i + 2] as char);
                    i += 2;
                } else {
                    out.push_str("%25");
                }
            }
            b if b.is_ascii_alphanumeric() || b"-_.~:/?#[]@!$'()*+,;=".contains(&b) => {
                out.push(b as char);
            }
            b => {
                let _ = write!(out, "%{b:02X}");
            }
        }
        i += 1;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const MERMAID_URL: &str = "/_/abc123/assets/mermaid-11.17.2.min.js";

    #[test]
    fn allowed_index_files_matches_go() {
        assert_eq!(
            ALLOWED_INDEX_FILES,
            &[
                "README.md",
                "README.markdown",
                "readme.md",
                "readme.markdown",
                "index.md",
                "index.markdown",
            ]
        );
    }

    #[test]
    fn headings_generate_github_ids_dedup_and_cjk_fallback() {
        let md =
            "# Hello World\n\n## Hello World\n\n### foo_bar baz!\n\n## 你好世界\n\n## 日本語\n";
        let html = render_markdown(md, MERMAID_URL);
        assert!(html.contains(
            "<h1 class=\"content-header\" id=\"hello-world\">Hello World\
<a href=\"#hello-world\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h1>"
        ));
        assert!(html.contains(
            "<h2 class=\"content-header\" id=\"hello-world-1\">Hello World\
<a href=\"#hello-world-1\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h2>"
        ));
        assert!(html.contains(
            "<h3 class=\"content-header\" id=\"foo-bar-baz\">foo_bar baz!\
<a href=\"#foo-bar-baz\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h3>"
        ));
        assert!(html.contains(
            "<h2 class=\"content-header\" id=\"heading\">你好世界\
<a href=\"#heading\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h2>"
        ));
        assert!(html.contains(
            "<h2 class=\"content-header\" id=\"heading-1\">日本語\
<a href=\"#heading-1\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h2>"
        ));
    }

    #[test]
    fn gfm_tables_strikethrough_tasklists_and_linkify() {
        let md = "\
| Left | Center | Right |
| :--- | :---: | ---: |
| a | b | c |

~~gone~~

- [x] done
- [ ] todo

Visit https://example.com/a?x=1&y=2, or http://foo.test and mailto:hi@example.com.
Ignore HTTPS://UPPER.EXAMPLE and inside `https://code.example` and [linked](https://linked.example) and <a href=\"https://raw.example\">https://raw.example</a>.
";
        let html = render_markdown(md, MERMAID_URL);
        assert!(html.contains("<table>"), "missing table: {html}");
        assert!(
            html.contains("text-align:left"),
            "missing left align: {html}"
        );
        assert!(
            html.contains("text-align:center"),
            "missing center align: {html}"
        );
        assert!(
            html.contains("text-align:right"),
            "missing right align: {html}"
        );
        assert!(
            html.contains("<del>gone</del>"),
            "missing strikethrough: {html}"
        );
        assert!(html.contains("checked"), "missing checked box: {html}");
        assert!(
            html.contains("type=\"checkbox\""),
            "missing checkbox: {html}"
        );
        assert!(
            html.contains("<a href=\"https://example.com/a?x=1&amp;y=2\">https://example.com/a?x=1&amp;y=2</a>,"),
            "missing https linkify with trailing comma outside: {html}"
        );
        assert!(
            html.contains("<a href=\"http://foo.test\">http://foo.test</a>"),
            "missing http linkify: {html}"
        );
        assert!(
            html.contains("<a href=\"mailto:hi@example.com\">mailto:hi@example.com</a>"),
            "missing mailto linkify: {html}"
        );
        assert!(
            !html.contains("href=\"HTTPS://UPPER.EXAMPLE\""),
            "uppercase scheme must not linkify: {html}"
        );
        assert!(
            html.contains("<code>https://code.example</code>"),
            "code span must not linkify: {html}"
        );
        assert!(
            !html.contains("<a href=\"https://linked.example\"><a "),
            "existing link must not double-linkify: {html}"
        );
        assert!(
            !html.contains("<a href=\"https://raw.example\"><a "),
            "raw HTML anchor must not double-linkify: {html}"
        );
    }

    #[test]
    fn footnotes_use_reference_order_and_php_extra_markup() {
        let md = "First[^b] then second[^a].\n\n[^a]: Alpha note.\n[^b]: Beta note.\n";
        let html = render_markdown(md, MERMAID_URL);
        assert!(
            html.contains(
                "<sup id=\"fnref:1\"><a href=\"#fn:1\" class=\"footnote-ref\" role=\"doc-noteref\">1</a></sup>"
            ),
            "missing first fnref: {html}"
        );
        assert!(
            html.contains(
                "<sup id=\"fnref:2\"><a href=\"#fn:2\" class=\"footnote-ref\" role=\"doc-noteref\">2</a></sup>"
            ),
            "missing second fnref: {html}"
        );
        let div_pos = html
            .find("<div class=\"footnotes\" role=\"doc-endnotes\"><hr><ol>")
            .or_else(|| html.find("<div class=\"footnotes\" role=\"doc-endnotes\">\n<hr>\n<ol>"));
        assert!(div_pos.is_some(), "missing footnotes wrapper: {html}");
        let beta_pos = html.find("Beta note.").unwrap();
        let alpha_pos = html.find("Alpha note.").unwrap();
        assert!(beta_pos < alpha_pos, "expected reference order: {html}");
        assert!(html.contains("<li id=\"fn:1\">"), "missing fn:1: {html}");
        assert!(html.contains("<li id=\"fn:2\">"), "missing fn:2: {html}");
        assert!(html.contains("</div>"), "missing closing div: {html}");
    }

    #[test]
    fn definition_lists_render_dl_dt_dd() {
        let md = "Term\n: Definition one\n";
        let html = render_markdown(md, MERMAID_URL);
        assert!(html.contains("<dl>"), "missing dl: {html}");
        assert!(html.contains("<dt>Term</dt>"), "missing dt: {html}");
        assert!(
            html.contains("<dd>Definition one</dd>"),
            "missing dd: {html}"
        );
        assert!(html.contains("</dl>"), "missing closing dl: {html}");
    }

    #[test]
    fn image_alignment_suffixes_and_title_without_panic() {
        let md = "\
![right alt](pic.png#align-right)
![center alt](pic.png#align-center \"Centered Title\")
![left alt](pic.png#align-left)
![plain alt](plain.png \"Plain Title\")
";
        let html = render_markdown(md, MERMAID_URL);
        assert!(
            html.contains("<img src=\"pic.png\" align=\"right\" alt=\"right alt\">"),
            "missing align-right without title: {html}"
        );
        assert!(
            html.contains(
                "<img src=\"pic.png\" align=\"center\" alt=\"center alt\" title=\"Centered Title\">"
            ),
            "missing align-center with title: {html}"
        );
        assert!(
            html.contains("<img src=\"pic.png\" align=\"left\" alt=\"left alt\">"),
            "missing align-left: {html}"
        );
        assert!(
            html.contains("<img src=\"plain.png\" alt=\"plain alt\" title=\"Plain Title\">"),
            "missing plain image with title: {html}"
        );
    }

    #[test]
    fn mermaid_emits_single_script_before_footnotes() {
        let md = "\
Intro[^1]

```mermaid
graph TD;
  A[Start] --> B{End <1>};
```

```mermaid
sequenceDiagram
  Alice->>Bob: Hi
```

[^1]: Footnote body.
";
        let html = render_markdown(md, MERMAID_URL);
        assert!(
            html.contains(
                "<pre class=\"mermaid\">graph TD;\n  A[Start] --&gt; B{End &lt;1&gt;};\n</pre>"
            ),
            "missing escaped mermaid block: {html}"
        );
        let script = format!(
            "<script src=\"{MERMAID_URL}\"></script><script>mermaid.initialize({{startOnLoad: true}});</script>"
        );
        assert_eq!(
            html.matches(&script).count(),
            1,
            "mermaid script must appear exactly once: {html}"
        );
        let script_pos = html.find(&script).unwrap();
        let fn_pos = html.find("<div class=\"footnotes\"").unwrap();
        assert!(
            script_pos < fn_pos,
            "mermaid script must appear before footnotes: {html}"
        );
    }

    #[test]
    fn admonitions_render_all_types_and_escape_unknown_type() {
        let md = "\
> [!NOTE]
> Note body.

> [!tip]
> Tip body.

> [!IMPORTANT]
> Important body.

> [!WARNING]
> Warning body.

> [!CAUTION]
> Caution body.

> [!foo\"><script>alert(1)</script>]
> Untrusted type body.

> [!note extra-class]
> Injected class body.

> [!my-callout_2]
> Custom safe class body.

```markdown
> [!NOTE]
> Literal code.
```
";
        let html = render_markdown(md, MERMAID_URL);
        for (kind, title) in [
            ("note", "Note"),
            ("tip", "Tip"),
            ("important", "Important"),
            ("warning", "Warning"),
            ("caution", "Caution"),
        ] {
            assert!(
                html.contains(&format!("<div class=\"admonition admonition-{kind}\">")),
                "missing admonition-{kind}: {html}"
            );
            assert!(
                html.contains(&format!("<strong>{title}</strong>")),
                "missing title {title}: {html}"
            );
            assert!(
                html.contains(&format!("<p>{title} body.</p>")),
                "missing body for {title}: {html}"
            );
        }
        assert!(
            html.contains("<path d=\"M0 8a8 8 0 1 1 16 0A8 8 0 0 1 0 8Zm8-6.5a6.5 6.5 0 1 0 0 13 6.5 6.5 0 0 0 0-13ZM6.5 7.75A.75.75 0 0 1 7.25 7h1a.75.75 0 0 1 .75.75v2.75h.25a.75.75 0 0 1 0 1.5h-2a.75.75 0 0 1 0-1.5h.25v-2h-.25a.75.75 0 0 1-.75-.75ZM8 6a1 1 0 1 1 0-2 1 1 0 0 1 0 2Z\"></path>"),
            "missing exact note icon"
        );
        assert!(
            html.contains("<path d=\"M8 1.5c-2.363 0-4 1.69-4 3.75 0 .984.424 1.625.984 2.304l.214.253c.223.264.47.556.673.848.284.411.537.896.621 1.49a.75.75 0 0 1-1.484.211c-.04-.282-.163-.547-.37-.847a8.456 8.456 0 0 0-.542-.68c-.084-.1-.173-.205-.268-.32C3.201 7.75 2.5 6.766 2.5 5.25 2.5 2.31 4.863 0 8 0s5.5 2.31 5.5 5.25c0 1.516-.701 2.5-1.328 3.259-.095.115-.184.22-.268.319-.207.245-.383.453-.541.681-.208.3-.33.565-.37.847a.751.751 0 0 1-1.485-.212c.084-.593.337-1.078.621-1.489.203-.292.45-.584.673-.848.075-.088.147-.173.213-.253.561-.679.985-1.32.985-2.304 0-2.06-1.637-3.75-4-3.75ZM5.75 12h4.5a.75.75 0 0 1 0 1.5h-4.5a.75.75 0 0 1 0-1.5ZM6 15.25a.75.75 0 0 1 .75-.75h2.5a.75.75 0 0 1 0 1.5h-2.5a.75.75 0 0 1-.75-.75Z\"></path>"),
            "missing exact tip icon"
        );
        assert!(
            html.contains("<path d=\"M0 1.75C0 .784.784 0 1.75 0h12.5C15.216 0 16 .784 16 1.75v9.5A1.75 1.75 0 0 1 14.25 13H8.06l-2.573 2.573A1.458 1.458 0 0 1 3 14.543V13H1.75A1.75 1.75 0 0 1 0 11.25Zm1.75-.25a.25.25 0 0 0-.25.25v9.5c0 .138.112.25.25.25h2a.75.75 0 0 1 .75.75v2.19l2.72-2.72a.749.749 0 0 1 .53-.22h6.5a.25.25 0 0 0 .25-.25v-9.5a.25.25 0 0 0-.25-.25Zm7 2.25v2.5a.75.75 0 0 1-1.5 0v-2.5a.75.75 0 0 1 1.5 0ZM9 9a1 1 0 1 1-2 0 1 1 0 0 1 2 0Z\"></path>"),
            "missing exact important icon"
        );
        assert!(
            html.contains("<path d=\"M6.457 1.047c.659-1.234 2.427-1.234 3.086 0l6.082 11.378A1.75 1.75 0 0 1 14.082 15H1.918a1.75 1.75 0 0 1-1.543-2.575Zm1.763.707a.25.25 0 0 0-.44 0L1.698 13.132a.25.25 0 0 0 .22.368h12.164a.25.25 0 0 0 .22-.368Zm.53 3.996v2.5a.75.75 0 0 1-1.5 0v-2.5a.75.75 0 0 1 1.5 0ZM9 11a1 1 0 1 1-2 0 1 1 0 0 1 2 0Z\"></path>"),
            "missing exact warning icon"
        );
        assert!(
            html.contains("<path d=\"M4.47.22A.749.749 0 0 1 5 0h6c.199 0 .389.079.53.22l4.25 4.25c.141.14.22.331.22.53v6a.749.749 0 0 1-.22.53l-4.25 4.25A.749.749 0 0 1 11 16H5a.749.749 0 0 1-.53-.22L.22 11.53A.749.749 0 0 1 0 11V5c0-.199.079-.389.22-.53Zm.84 1.28L1.5 5.31v5.38l3.81 3.81h5.38l3.81-3.81V5.31L10.69 1.5ZM8 4a.75.75 0 0 1 .75.75v3.5a.75.75 0 0 1-1.5 0v-3.5A.75.75 0 0 1 8 4Zm0 8a1 1 0 1 1 0-2 1 1 0 0 1 0 2Z\"></path>"),
            "missing exact caution icon"
        );
        assert!(
            !html.contains("<script>alert(1)</script>"),
            "unknown admonition type must be escaped: {html}"
        );
        assert!(
            !html.contains("admonition-foo"),
            "unsafe admonition type must not enter class attribute: {html}"
        );
        assert!(
            !html.contains("extra-class\""),
            "space-separated class must not enter class attribute: {html}"
        );
        assert!(
            html.contains("<div class=\"admonition admonition-my-callout_2\">"),
            "safe identifier characters must be preserved: {html}"
        );
        assert!(
            html.contains(&format!(
                "<div class=\"admonition admonition-note\"><p class=\"admonition-title\">\
<svg class=\"admonition-icon\" viewBox=\"0 0 16 16\" width=\"16\" height=\"16\" aria-hidden=\"true\">\
{NOTE_ICON_PATH}</svg><strong>Foo&quot;&gt;&lt;script&gt;alert(1)&lt;/script&gt;</strong></p>"
            )),
            "unsafe admonition must fall back to admonition-note with escaped title: {html}"
        );
        assert!(
            html.contains("&gt; [!NOTE]\n&gt; Literal code.\n</code></pre>"),
            "admonition inside fenced code block must stay literal: {html}"
        );
    }

    #[test]
    fn raw_html_and_dangerous_urls_are_blocked_by_default() {
        let block_html = render_markdown("<div class=\"custom\">hi</div>\n", MERMAID_URL);
        assert!(
            !block_html.contains("<div class=\"custom\">"),
            "raw HTML block leaked: {block_html}"
        );
        assert!(
            block_html.contains("<!-- raw HTML omitted -->"),
            "missing block raw HTML placeholder: {block_html}"
        );

        let inline_html = render_markdown("inline <script>alert(1)</script> text\n", MERMAID_URL);
        assert!(
            !inline_html.contains("<script>"),
            "inline raw HTML leaked: {inline_html}"
        );
        assert!(
            inline_html.contains("<!-- raw HTML omitted -->"),
            "missing inline raw HTML placeholder: {inline_html}"
        );

        let html = render_markdown(
            "[js](javascript:alert(1)) [obf](java&#x09;script:alert(1)) [obf-angle](<JaVa\tScRiPt:alert(1)>) [vb](vbscript:msg(1)) \
             [bad-data](data:text/html,<script>alert(1)</script>) \
             [svg-data](data:image/svg+xml;base64,PHN2Zz4=) \
             [png-data](data:image/png;base64,AAAA) \
             ![bad-img](javascript:alert(1)) \
             ![vb-img](vbscript:msg(1)) \
             ![html-img](data:text/html,<script>alert(1)</script>) \
             ![svg-img](data:image/svg+xml;base64,PHN2Zz4=) \
             ![png-img](data:image/png;base64,AAAA) \
             ![gif-img](data:image/gif;base64,BBBB) \
             ![jpeg-img](data:image/jpeg;base64,CCCC) \
             ![webp-img](data:image/webp;base64,DDDD)\n",
            MERMAID_URL,
        );
        assert!(
            !html.to_ascii_lowercase().contains("javascript:"),
            "javascript URL leaked: {html}"
        );
        assert!(
            !html.to_ascii_lowercase().contains("vbscript:"),
            "vbscript URL leaked: {html}"
        );
        assert!(
            !html.contains("data:text/html"),
            "data:text/html leaked: {html}"
        );
        assert!(
            !html.contains("data:image/svg+xml"),
            "data:image/svg+xml leaked: {html}"
        );
        assert!(
            html.contains("<img src=\"\" alt=\"vb-img\">"),
            "vbscript image src was not cleared: {html}"
        );
        assert!(
            html.contains("<img src=\"\" alt=\"html-img\">"),
            "data:text/html image src was not cleared: {html}"
        );
        for safe in [
            "href=\"data:image/png;base64,AAAA\"",
            "src=\"data:image/png;base64,AAAA\"",
            "src=\"data:image/gif;base64,BBBB\"",
            "src=\"data:image/jpeg;base64,CCCC\"",
            "src=\"data:image/webp;base64,DDDD\"",
        ] {
            assert!(
                html.contains(safe),
                "safe data image missing ({safe}): {html}"
            );
        }
    }

    #[test]
    fn raw_html_and_script_links_are_allowed_when_enabled() {
        let html = render_markdown_with_options(
            "<div class=\"custom\">hi</div>\n\n[js](javascript:alert(1)) ![img](javascript:alert(2))\n",
            MERMAID_URL,
            true,
        );
        assert!(html.contains("<div class=\"custom\">hi</div>"), "{html}");
        assert!(html.contains("href=\"javascript:alert(1)\""), "{html}");
        assert!(html.contains("src=\"javascript:alert(2)\""), "{html}");
    }

    #[test]
    fn banner_markdown_is_inline_only_and_neutralizes_dangerous_urls() {
        assert_eq!(render_banner_markdown(""), "");
        assert_eq!(
            render_banner_markdown("**Bold**\nand *em* with `code`"),
            "<strong>Bold</strong>and <em>em</em> with <code>code</code>"
        );
        assert_eq!(
            render_banner_markdown("[Docs](https://example.com) and <https://a.test>"),
            "<a href=\"https://example.com\">Docs</a> and <a href=\"https://a.test\">https://a.test</a>"
        );
        // Block constructs, raw HTML, and dangerous URLs must not survive as markup or live links.
        let heading = render_banner_markdown("# Not a heading");
        assert!(!heading.contains("<h1"), "unexpected heading: {heading}");
        assert!(
            heading.contains("# Not a heading"),
            "lost literal text: {heading}"
        );

        let list = render_banner_markdown("- not a list");
        assert!(!list.contains("<ul"), "unexpected list: {list}");

        let raw = render_banner_markdown("<b>raw</b>");
        assert!(!raw.contains("<b>"), "raw HTML must be escaped: {raw}");
        assert!(
            raw.contains("&lt;b&gt;raw&lt;/b&gt;"),
            "expected escaped HTML: {raw}"
        );

        let xss = render_banner_markdown("[click](javascript:alert(1))");
        assert!(!xss.contains("javascript:"), "dangerous URL leaked: {xss}");
        let obfuscated = render_banner_markdown("[click](JaVa\tScRiPt:alert(1))");
        assert!(
            !obfuscated.to_ascii_lowercase().contains("javascript"),
            "obfuscated dangerous URL leaked: {obfuscated}"
        );
        let data_url = render_banner_markdown("[click](data:text/html,<script>alert(1)</script>)");
        assert!(!data_url.contains("data:"), "data URL leaked: {data_url}");
    }

    #[test]
    fn admonitions_never_leak_sentinels_on_lazy_blockquote_continuations() {
        let normal_then_note = "> normal quote\nlazy line\n> [!NOTE]\n> body\n";
        let html = render_markdown(normal_then_note, MERMAID_URL);
        assert!(
            !html.contains("HTTPServerAdmonition"),
            "sentinel leaked into HTML: {html}"
        );
        assert!(html.contains("<blockquote>"), "expected blockquote: {html}");
        assert!(html.contains("normal quote"), "missing quote body: {html}");
        assert!(html.contains("lazy line"), "missing lazy line: {html}");

        let note_then_tip = "> [!NOTE]\n> body\nlazy line\n> [!TIP]\n> body 2\n";
        let html = render_markdown(note_then_tip, MERMAID_URL);
        assert!(
            !html.contains("HTTPServerAdmonition"),
            "sentinel leaked into HTML: {html}"
        );
        assert!(
            html.contains("<div class=\"admonition admonition-note\">"),
            "missing opening note admonition: {html}"
        );
        assert!(html.contains("body"), "missing admonition body: {html}");
    }

    #[test]
    fn admonitions_unwrap_direct_nested_blockquotes_and_work_in_lists_and_nested_quotes() {
        let nested_in_adm = "> [!NOTE]\n> > nested quote\n";
        let html = render_markdown(nested_in_adm, MERMAID_URL);
        assert!(
            html.contains("<div class=\"admonition admonition-note\">"),
            "missing admonition wrapper: {html}"
        );
        assert!(
            html.contains("<p>nested quote</p>"),
            "missing nested quote paragraph: {html}"
        );
        assert!(
            !html.contains("<blockquote>"),
            "direct nested blockquote inside admonition must be unwrapped: {html}"
        );

        let in_list = "- > [!NOTE]\n  > inside list\n";
        let html = render_markdown(in_list, MERMAID_URL);
        assert!(html.contains("<ul>"), "missing list wrapper: {html}");
        assert!(html.contains("<li>"), "missing list item: {html}");
        assert!(
            html.contains("<div class=\"admonition admonition-note\">"),
            "admonition inside list item was not recognized: {html}"
        );
        assert!(
            html.contains("<p>inside list</p>"),
            "missing list admonition body: {html}"
        );

        let in_nested_quote = "> > [!NOTE]\n> > body\n";
        let html = render_markdown(in_nested_quote, MERMAID_URL);
        assert!(
            html.contains("<blockquote>"),
            "missing outer blockquote: {html}"
        );
        assert!(
            html.contains("<div class=\"admonition admonition-note\">"),
            "admonition inside nested blockquote was not recognized: {html}"
        );
        assert!(
            html.contains("<p>body</p>"),
            "missing nested admonition body: {html}"
        );
    }

    #[test]
    fn banner_markdown_whitespace_only_returns_empty() {
        for input in ["   ", "\t", " \r\n "] {
            let got = render_banner_markdown(input);
            assert_eq!(got, "", "input {input:?} leaked {got:?}");
        }
    }

    #[test]
    fn linkify_keeps_bare_urls_with_underscores_tildes_and_asterisks_intact() {
        let md = "See https://en.wikipedia.org/wiki/Rust_(programming_language) and https://example.com/~user/page and https://example.com/a*b*c.\n";
        let html = render_markdown(md, MERMAID_URL);
        for url in [
            "https://en.wikipedia.org/wiki/Rust_(programming_language)",
            "https://example.com/~user/page",
            "https://example.com/a*b*c",
        ] {
            let expected = format!("<a href=\"{url}\">{url}</a>");
            assert!(
                html.contains(&expected),
                "expected intact link {expected} in {html}"
            );
        }
        assert!(
            !html.contains("<em>"),
            "asterisks inside URL must not become emphasis: {html}"
        );
        assert!(
            !html.contains("<del>"),
            "tildes inside URL must not become strikethrough: {html}"
        );
    }

    #[test]
    fn linkify_rejects_empty_mailto_domain() {
        let html = render_markdown("Contact mailto:a@. for help.\n", MERMAID_URL);
        assert!(
            !html.contains("<a "),
            "empty mailto domain must not linkify: {html}"
        );
        assert!(
            html.contains("mailto:a@."),
            "literal text should remain intact: {html}"
        );
    }

    #[test]
    fn linkify_raw_anchor_tracking_ignores_comments_attributes_and_self_closing() {
        let comment = render_markdown_with_options(
            "<!-- <a href=\"x\"> -->\nhttps://after-comment.example\n",
            MERMAID_URL,
            true,
        );
        assert!(
            comment.contains(
                "<a href=\"https://after-comment.example\">https://after-comment.example</a>"
            ),
            "anchor inside HTML comment must not disable linkify: {comment}"
        );

        let attr = render_markdown_with_options(
            "<span data-x=\"<a>\">hi</span> https://after-attr.example\n",
            MERMAID_URL,
            true,
        );
        assert!(
            attr.contains("<a href=\"https://after-attr.example\">https://after-attr.example</a>"),
            "anchor inside quoted attribute must not disable linkify: {attr}"
        );

        let self_closing = render_markdown_with_options(
            "<a name=\"top\"/> https://after-self-closing.example\n",
            MERMAID_URL,
            true,
        );
        assert!(
            self_closing.contains(
                "<a href=\"https://after-self-closing.example\">https://after-self-closing.example</a>"
            ),
            "self-closing anchor must not disable linkify: {self_closing}"
        );

        let closing_in_attr = render_markdown_with_options(
            "<a href=\"x\" title=\"</a>\">https://inside-anchor.example</a> https://outside-anchor.example\n",
            MERMAID_URL,
            true,
        );
        assert!(
            closing_in_attr
                .contains("<a href=\"x\" title=\"</a>\">https://inside-anchor.example</a>"),
            "closing anchor in attribute must not allow nested <a>: {closing_in_attr}"
        );
        assert!(
            closing_in_attr.contains(
                "<a href=\"https://outside-anchor.example\">https://outside-anchor.example</a>"
            ),
            "linkify must resume after closing </a>: {closing_in_attr}"
        );
    }

    #[test]
    fn footnotes_normalize_labels_case_insensitively() {
        let md = "Case[^A] and [^a].\n\n[^a]: Lower.\n";
        let html = render_markdown(md, MERMAID_URL);
        assert!(
            html.contains("<sup id=\"fnref:1\"><a href=\"#fn:1\""),
            "missing first ref to fn:1: {html}"
        );
        assert!(
            html.contains("<sup id=\"fnref1:1\"><a href=\"#fn:1\""),
            "missing second ref to fn:1: {html}"
        );
        assert!(
            html.contains("<li id=\"fn:1\">\n<p>Lower."),
            "fn:1 must contain the lowercased definition body: {html}"
        );
        assert!(
            !html.contains("fn:2"),
            "case variants must not create duplicate fn:2: {html}"
        );
    }
}
