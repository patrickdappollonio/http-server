//! Content-type resolution, content sniffing, and charset detection.

use std::path::Path;

use crate::charset::SNIFF_LEN;

struct ContentTypeRule {
    extensions: &'static [&'static str],
    exact_names: &'static [&'static str],
    content_type: &'static str,
}

const CONTENT_TYPES: &[ContentTypeRule] = &[
    // Audio Formats
    ContentTypeRule {
        extensions: &[".aac"],
        exact_names: &[],
        content_type: "audio/aac",
    },
    ContentTypeRule {
        extensions: &[".aiff", ".aif"],
        exact_names: &[],
        content_type: "audio/aiff",
    },
    ContentTypeRule {
        extensions: &[".flac"],
        exact_names: &[],
        content_type: "audio/flac",
    },
    ContentTypeRule {
        extensions: &[".m4a"],
        exact_names: &[],
        content_type: "audio/mp4",
    },
    ContentTypeRule {
        extensions: &[".mid", ".midi"],
        exact_names: &[],
        content_type: "audio/midi",
    },
    ContentTypeRule {
        extensions: &[".mp3"],
        exact_names: &[],
        content_type: "audio/mpeg",
    },
    ContentTypeRule {
        extensions: &[".oga"],
        exact_names: &[],
        content_type: "audio/ogg",
    },
    ContentTypeRule {
        extensions: &[".opus"],
        exact_names: &[],
        content_type: "audio/ogg",
    },
    ContentTypeRule {
        extensions: &[".wav"],
        exact_names: &[],
        content_type: "audio/wav",
    },
    ContentTypeRule {
        extensions: &[".weba"],
        exact_names: &[],
        content_type: "audio/webm",
    },
    ContentTypeRule {
        extensions: &[".wma"],
        exact_names: &[],
        content_type: "audio/x-ms-wma",
    },
    ContentTypeRule {
        extensions: &[".adp"],
        exact_names: &[],
        content_type: "audio/adpcm",
    },
    ContentTypeRule {
        extensions: &[".amr"],
        exact_names: &[],
        content_type: "audio/amr",
    },
    ContentTypeRule {
        extensions: &[".kar"],
        exact_names: &[],
        content_type: "audio/midi",
    },
    ContentTypeRule {
        extensions: &[".mpga"],
        exact_names: &[],
        content_type: "audio/mpeg",
    },
    ContentTypeRule {
        extensions: &[".ra"],
        exact_names: &[],
        content_type: "audio/x-realaudio",
    },
    ContentTypeRule {
        extensions: &[".ram"],
        exact_names: &[],
        content_type: "audio/x-pn-realaudio",
    },
    ContentTypeRule {
        extensions: &[".s3m"],
        exact_names: &[],
        content_type: "audio/s3m",
    },
    ContentTypeRule {
        extensions: &[".xm"],
        exact_names: &[],
        content_type: "audio/xm",
    },
    // Video Formats
    ContentTypeRule {
        extensions: &[".3gp", ".3gpp"],
        exact_names: &[],
        content_type: "video/3gpp",
    },
    ContentTypeRule {
        extensions: &[".3g2", ".3gpp2"],
        exact_names: &[],
        content_type: "video/3gpp2",
    },
    ContentTypeRule {
        extensions: &[".avi"],
        exact_names: &[],
        content_type: "video/x-msvideo",
    },
    ContentTypeRule {
        extensions: &[".flv"],
        exact_names: &[],
        content_type: "video/x-flv",
    },
    ContentTypeRule {
        extensions: &[".mkv"],
        exact_names: &[],
        content_type: "video/x-matroska",
    },
    ContentTypeRule {
        extensions: &[".mp4"],
        exact_names: &[],
        content_type: "video/mp4",
    },
    ContentTypeRule {
        extensions: &[".mov"],
        exact_names: &[],
        content_type: "video/quicktime",
    },
    ContentTypeRule {
        extensions: &[".mpeg"],
        exact_names: &[],
        content_type: "video/mpeg",
    },
    ContentTypeRule {
        extensions: &[".ogv"],
        exact_names: &[],
        content_type: "video/ogg",
    },
    ContentTypeRule {
        extensions: &[".webm"],
        exact_names: &[],
        content_type: "video/webm",
    },
    ContentTypeRule {
        extensions: &[".ts"],
        exact_names: &[],
        content_type: "video/mp2t",
    },
    ContentTypeRule {
        extensions: &[".wmv"],
        exact_names: &[],
        content_type: "video/x-ms-wmv",
    },
    ContentTypeRule {
        extensions: &[".mj2"],
        exact_names: &[],
        content_type: "video/mj2",
    },
    ContentTypeRule {
        extensions: &[".mjp2"],
        exact_names: &[],
        content_type: "video/mj2",
    },
    ContentTypeRule {
        extensions: &[".f4v"],
        exact_names: &[],
        content_type: "video/x-f4v",
    },
    ContentTypeRule {
        extensions: &[".dvb"],
        exact_names: &[],
        content_type: "video/vnd.dvb.file",
    },
    ContentTypeRule {
        extensions: &[".dpg"],
        exact_names: &[],
        content_type: "application/vnd.dpgraph",
    },
    // Image Formats
    ContentTypeRule {
        extensions: &[".apng"],
        exact_names: &[],
        content_type: "image/apng",
    },
    ContentTypeRule {
        extensions: &[".avif"],
        exact_names: &[],
        content_type: "image/avif",
    },
    ContentTypeRule {
        extensions: &[".bmp"],
        exact_names: &[],
        content_type: "image/bmp",
    },
    ContentTypeRule {
        extensions: &[".gif"],
        exact_names: &[],
        content_type: "image/gif",
    },
    ContentTypeRule {
        extensions: &[".heic"],
        exact_names: &[],
        content_type: "image/heic",
    },
    ContentTypeRule {
        extensions: &[".heif"],
        exact_names: &[],
        content_type: "image/heif",
    },
    ContentTypeRule {
        extensions: &[".jpeg", ".jpg"],
        exact_names: &[],
        content_type: "image/jpeg",
    },
    ContentTypeRule {
        extensions: &[".png"],
        exact_names: &[],
        content_type: "image/png",
    },
    ContentTypeRule {
        extensions: &[".raw"],
        exact_names: &[],
        content_type: "image/x-raw",
    },
    ContentTypeRule {
        extensions: &[".svg"],
        exact_names: &[],
        content_type: "image/svg+xml",
    },
    ContentTypeRule {
        extensions: &[".svgz"],
        exact_names: &[],
        content_type: "image/svg+xml",
    },
    ContentTypeRule {
        extensions: &[".tif", ".tiff"],
        exact_names: &[],
        content_type: "image/tiff",
    },
    ContentTypeRule {
        extensions: &[".webp"],
        exact_names: &[],
        content_type: "image/webp",
    },
    ContentTypeRule {
        extensions: &[".jpe"],
        exact_names: &[],
        content_type: "image/jpeg",
    },
    ContentTypeRule {
        extensions: &[".jfif"],
        exact_names: &[],
        content_type: "image/jpeg",
    },
    ContentTypeRule {
        extensions: &[".jxr"],
        exact_names: &[],
        content_type: "image/jxr",
    },
    ContentTypeRule {
        extensions: &[".jng"],
        exact_names: &[],
        content_type: "image/x-jng",
    },
    ContentTypeRule {
        extensions: &[".dpx"],
        exact_names: &[],
        content_type: "image/dpx",
    },
    ContentTypeRule {
        extensions: &[".fits"],
        exact_names: &[],
        content_type: "image/fits",
    },
    ContentTypeRule {
        extensions: &[".heics"],
        exact_names: &[],
        content_type: "image/heic-sequence",
    },
    ContentTypeRule {
        extensions: &[".heifs"],
        exact_names: &[],
        content_type: "image/heif-sequence",
    },
    // Document Formats
    ContentTypeRule {
        extensions: &[".doc"],
        exact_names: &[],
        content_type: "application/msword",
    },
    ContentTypeRule {
        extensions: &[".docx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
    },
    ContentTypeRule {
        extensions: &[".odf"],
        exact_names: &[],
        content_type: "application/vnd.oasis.opendocument.formula",
    },
    ContentTypeRule {
        extensions: &[".pdf"],
        exact_names: &[],
        content_type: "application/pdf",
    },
    ContentTypeRule {
        extensions: &[".rtf"],
        exact_names: &[],
        content_type: "application/rtf",
    },
    ContentTypeRule {
        extensions: &[".txt", ".ini", ".env", ".lock", ".conf", ".dockerfile"],
        exact_names: &[],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[".md"],
        exact_names: &[],
        content_type: "text/markdown",
    },
    ContentTypeRule {
        extensions: &[".tex"],
        exact_names: &[],
        content_type: "application/x-tex",
    },
    ContentTypeRule {
        extensions: &[".bib"],
        exact_names: &[],
        content_type: "application/x-bibtex",
    },
    ContentTypeRule {
        extensions: &[".docm"],
        exact_names: &[],
        content_type: "application/vnd.ms-word.document.macroenabled.12",
    },
    ContentTypeRule {
        extensions: &[".dot"],
        exact_names: &[],
        content_type: "application/msword",
    },
    ContentTypeRule {
        extensions: &[".dotm"],
        exact_names: &[],
        content_type: "application/vnd.ms-word.template.macroenabled.12",
    },
    ContentTypeRule {
        extensions: &[".dotx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.wordprocessingml.template",
    },
    ContentTypeRule {
        extensions: &[".xml"],
        exact_names: &[],
        content_type: "application/xml",
    },
    ContentTypeRule {
        extensions: &[".xhtml"],
        exact_names: &[],
        content_type: "application/xhtml+xml",
    },
    ContentTypeRule {
        extensions: &[".xul"],
        exact_names: &[],
        content_type: "application/vnd.mozilla.xul+xml",
    },
    ContentTypeRule {
        extensions: &[".csv"],
        exact_names: &[],
        content_type: "text/csv",
    },
    ContentTypeRule {
        extensions: &[".json"],
        exact_names: &[],
        content_type: "application/json",
    },
    ContentTypeRule {
        extensions: &[".json5"],
        exact_names: &[],
        content_type: "application/json5",
    },
    ContentTypeRule {
        extensions: &[".markdown"],
        exact_names: &[],
        content_type: "text/markdown",
    },
    ContentTypeRule {
        extensions: &[".man"],
        exact_names: &[],
        content_type: "text/troff",
    },
    ContentTypeRule {
        extensions: &[".dtd"],
        exact_names: &[],
        content_type: "application/xml-dtd",
    },
    ContentTypeRule {
        extensions: &[".mml"],
        exact_names: &[],
        content_type: "text/mathml",
    },
    ContentTypeRule {
        extensions: &[".xlf"],
        exact_names: &[],
        content_type: "application/xliff+xml",
    },
    // Spreadsheet Formats
    ContentTypeRule {
        extensions: &[".ods"],
        exact_names: &[],
        content_type: "application/vnd.oasis.opendocument.spreadsheet",
    },
    ContentTypeRule {
        extensions: &[".xls"],
        exact_names: &[],
        content_type: "application/vnd.ms-excel",
    },
    ContentTypeRule {
        extensions: &[".xlsx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
    },
    ContentTypeRule {
        extensions: &[".xltx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.spreadsheetml.template",
    },
    // Presentation Formats
    ContentTypeRule {
        extensions: &[".odp"],
        exact_names: &[],
        content_type: "application/vnd.oasis.opendocument.presentation",
    },
    ContentTypeRule {
        extensions: &[".ppt"],
        exact_names: &[],
        content_type: "application/vnd.ms-powerpoint",
    },
    ContentTypeRule {
        extensions: &[".pptx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.presentationml.presentation",
    },
    ContentTypeRule {
        extensions: &[".pot"],
        exact_names: &[],
        content_type: "application/vnd.ms-powerpoint",
    },
    ContentTypeRule {
        extensions: &[".potm"],
        exact_names: &[],
        content_type: "application/vnd.ms-powerpoint.template.macroenabled.12",
    },
    ContentTypeRule {
        extensions: &[".potx"],
        exact_names: &[],
        content_type: "application/vnd.openxmlformats-officedocument.presentationml.template",
    },
    ContentTypeRule {
        extensions: &[".ppam"],
        exact_names: &[],
        content_type: "application/vnd.ms-powerpoint.addin.macroenabled.12",
    },
    ContentTypeRule {
        extensions: &[".ppd"],
        exact_names: &[],
        content_type: "application/vnd.cups-ppd",
    },
    // Programming Languages
    ContentTypeRule {
        extensions: &[".c"],
        exact_names: &[],
        content_type: "text/x-csrc",
    },
    ContentTypeRule {
        extensions: &[".css"],
        exact_names: &[],
        content_type: "text/css",
    },
    ContentTypeRule {
        extensions: &[".cpp"],
        exact_names: &[],
        content_type: "text/x-c++src",
    },
    ContentTypeRule {
        extensions: &[".h"],
        exact_names: &[],
        content_type: "text/x-chdr",
    },
    ContentTypeRule {
        extensions: &[".hpp"],
        exact_names: &[],
        content_type: "text/x-c++hdr",
    },
    ContentTypeRule {
        extensions: &[".dart"],
        exact_names: &[],
        content_type: "application/dart",
    },
    ContentTypeRule {
        extensions: &[".go"],
        exact_names: &[],
        content_type: "text/x-go",
    },
    ContentTypeRule {
        extensions: &[".java"],
        exact_names: &[],
        content_type: "text/x-java-source",
    },
    ContentTypeRule {
        extensions: &[".kt"],
        exact_names: &[],
        content_type: "text/x-kotlin",
    },
    ContentTypeRule {
        extensions: &[".pl"],
        exact_names: &[],
        content_type: "application/x-perl",
    },
    ContentTypeRule {
        extensions: &[".py"],
        exact_names: &[],
        content_type: "text/x-python",
    },
    ContentTypeRule {
        extensions: &[".rb"],
        exact_names: &[],
        content_type: "application/x-ruby",
    },
    ContentTypeRule {
        extensions: &[".rs"],
        exact_names: &[],
        content_type: "text/rust",
    },
    ContentTypeRule {
        extensions: &[".scala"],
        exact_names: &[],
        content_type: "text/x-scala",
    },
    ContentTypeRule {
        extensions: &[".sh"],
        exact_names: &[],
        content_type: "application/x-sh",
    },
    ContentTypeRule {
        extensions: &[".swift"],
        exact_names: &[],
        content_type: "text/x-swift",
    },
    ContentTypeRule {
        extensions: &[".bash"],
        exact_names: &[],
        content_type: "application/x-shellscript",
    },
    ContentTypeRule {
        extensions: &[".bashrc"],
        exact_names: &[],
        content_type: "application/x-shellscript",
    },
    ContentTypeRule {
        extensions: &[".js", ".mjs"],
        exact_names: &[],
        content_type: "text/javascript",
    },
    ContentTypeRule {
        extensions: &[".jsx"],
        exact_names: &[],
        content_type: "text/jsx",
    },
    ContentTypeRule {
        extensions: &[".tsx"],
        exact_names: &[],
        content_type: "text/tsx",
    },
    // Font Files
    ContentTypeRule {
        extensions: &[".eot"],
        exact_names: &[],
        content_type: "application/vnd.ms-fontobject",
    },
    ContentTypeRule {
        extensions: &[".otf"],
        exact_names: &[],
        content_type: "font/otf",
    },
    ContentTypeRule {
        extensions: &[".ttf"],
        exact_names: &[],
        content_type: "font/ttf",
    },
    ContentTypeRule {
        extensions: &[".woff"],
        exact_names: &[],
        content_type: "font/woff",
    },
    ContentTypeRule {
        extensions: &[".woff2"],
        exact_names: &[],
        content_type: "font/woff2",
    },
    // Compressed and Archive Files
    ContentTypeRule {
        extensions: &[".7z"],
        exact_names: &[],
        content_type: "application/x-7z-compressed",
    },
    ContentTypeRule {
        extensions: &[".arc"],
        exact_names: &[],
        content_type: "application/x-freearc",
    },
    ContentTypeRule {
        extensions: &[".bin"],
        exact_names: &[],
        content_type: "application/octet-stream",
    },
    ContentTypeRule {
        extensions: &[".bz"],
        exact_names: &[],
        content_type: "application/x-bzip",
    },
    ContentTypeRule {
        extensions: &[".bz2"],
        exact_names: &[],
        content_type: "application/x-bzip2",
    },
    ContentTypeRule {
        extensions: &[".gz"],
        exact_names: &[],
        content_type: "application/gzip",
    },
    ContentTypeRule {
        extensions: &[".rar"],
        exact_names: &[],
        content_type: "application/vnd.rar",
    },
    ContentTypeRule {
        extensions: &[".tar"],
        exact_names: &[],
        content_type: "application/x-tar",
    },
    ContentTypeRule {
        extensions: &[".xz"],
        exact_names: &[],
        content_type: "application/x-xz",
    },
    ContentTypeRule {
        extensions: &[".lz"],
        exact_names: &[],
        content_type: "application/x-lzip",
    },
    ContentTypeRule {
        extensions: &[".zip"],
        exact_names: &[],
        content_type: "application/zip",
    },
    ContentTypeRule {
        extensions: &[".z"],
        exact_names: &[],
        content_type: "application/x-compress",
    },
    ContentTypeRule {
        extensions: &[".zlib"],
        exact_names: &[],
        content_type: "application/x-zlib",
    },
    // Mobile/App Package Formats
    ContentTypeRule {
        extensions: &[".apk"],
        exact_names: &[],
        content_type: "application/vnd.android.package-archive",
    },
    ContentTypeRule {
        extensions: &[".xapk"],
        exact_names: &[],
        content_type: "application/vnd.android.package-archive",
    },
    ContentTypeRule {
        extensions: &[".aab"],
        exact_names: &[],
        content_type: "application/x-authorware-bin",
    },
    ContentTypeRule {
        extensions: &[".ipa"],
        exact_names: &[],
        content_type: "application/octet-stream",
    },
    // Configuration and Dependency Files
    ContentTypeRule {
        extensions: &[],
        exact_names: &["Dockerfile"],
        content_type: "text/x-dockerfile",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["Gemfile"],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["Makefile"],
        content_type: "text/x-makefile",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["Pipfile"],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["package.json"],
        content_type: "application/json",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["package-lock.json"],
        content_type: "application/json",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["yarn.lock"],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["pom.xml"],
        content_type: "application/xml",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["build.gradle"],
        content_type: "text/x-gradle",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["requirements.txt"],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[],
        exact_names: &["Cargo.toml"],
        content_type: "text/plain",
    },
    // Security Files
    ContentTypeRule {
        extensions: &[".crt"],
        exact_names: &[],
        content_type: "application/x-x509-ca-cert",
    },
    ContentTypeRule {
        extensions: &[".pem"],
        exact_names: &[],
        content_type: "application/x-pem-file",
    },
    ContentTypeRule {
        extensions: &[".p12"],
        exact_names: &[],
        content_type: "application/x-pkcs12",
    },
    ContentTypeRule {
        extensions: &[".pfx"],
        exact_names: &[],
        content_type: "application/x-pkcs12",
    },
    // Miscellaneous
    ContentTypeRule {
        extensions: &[".html", ".htm"],
        exact_names: &[],
        content_type: "text/html",
    },
    ContentTypeRule {
        extensions: &[".ico"],
        exact_names: &[],
        content_type: "image/vnd.microsoft.icon",
    },
    ContentTypeRule {
        extensions: &[".ics"],
        exact_names: &[],
        content_type: "text/calendar",
    },
    ContentTypeRule {
        extensions: &[".scss"],
        exact_names: &[],
        content_type: "text/x-scss",
    },
    ContentTypeRule {
        extensions: &[".sass"],
        exact_names: &[],
        content_type: "text/x-sass",
    },
    ContentTypeRule {
        extensions: &[".less"],
        exact_names: &[],
        content_type: "text/css",
    },
    ContentTypeRule {
        extensions: &[".yaml", ".yml"],
        exact_names: &[],
        content_type: "application/x-yaml",
    },
    ContentTypeRule {
        extensions: &[".log"],
        exact_names: &[],
        content_type: "text/plain",
    },
    ContentTypeRule {
        extensions: &[".xsd"],
        exact_names: &[],
        content_type: "application/xml",
    },
    ContentTypeRule {
        extensions: &[".xsl"],
        exact_names: &[],
        content_type: "application/xml",
    },
    ContentTypeRule {
        extensions: &[".xslt"],
        exact_names: &[],
        content_type: "application/xslt+xml",
    },
    ContentTypeRule {
        extensions: &[".srt"],
        exact_names: &[],
        content_type: "application/x-subrip",
    },
    ContentTypeRule {
        extensions: &[".sql"],
        exact_names: &[],
        content_type: "application/sql",
    },
    ContentTypeRule {
        extensions: &[".tgz"],
        exact_names: &[],
        content_type: "application/x-gzip",
    },
    ContentTypeRule {
        extensions: &[".wasm"],
        exact_names: &[],
        content_type: "application/wasm",
    },
];

const HTML_SIGS: &[&[u8]] = &[
    b"<!DOCTYPE HTML",
    b"<HTML",
    b"<HEAD",
    b"<SCRIPT",
    b"<IFRAME",
    b"<H1",
    b"<DIV",
    b"<FONT",
    b"<TABLE",
    b"<A",
    b"<STYLE",
    b"<TITLE",
    b"<B",
    b"<BODY",
    b"<BR",
    b"<P",
    b"<!--",
];

/// Returns the MIME content type for `name` using exact filename and suffix rules.
#[must_use]
pub fn get_content_type_for_filename(name: &str) -> Option<&'static str> {
    for rule in CONTENT_TYPES {
        if rule.exact_names.contains(&name) {
            return Some(rule.content_type);
        }
        if rule.extensions.iter().any(|ext| name.ends_with(ext)) {
            return Some(rule.content_type);
        }
    }
    None
}

fn is_html_ws(b: u8) -> bool {
    matches!(b, b'\t' | b'\n' | b'\x0C' | b'\r' | b' ')
}

fn matches_html_sig(trimmed: &[u8], sig: &[u8]) -> bool {
    if trimmed.len() <= sig.len() {
        return false;
    }
    for (&b, &expected) in trimmed.iter().zip(sig.iter()) {
        let normalized = if b.is_ascii_lowercase() { b & 0xDF } else { b };
        if normalized != expected {
            return false;
        }
    }
    matches!(trimmed[sig.len()], b' ' | b'>')
}

fn matches_masked(data: &[u8], mask: &[u8], pat: &[u8]) -> bool {
    if data.len() < pat.len() {
        return false;
    }
    data.iter()
        .zip(mask.iter())
        .zip(pat.iter())
        .all(|((&d, &m), &p)| (d & m) == p)
}

fn is_mp4(data: &[u8]) -> bool {
    if data.len() < 12 {
        return false;
    }
    let box_size = u32::from_be_bytes([data[0], data[1], data[2], data[3]]) as usize;
    if data.len() < box_size || !box_size.is_multiple_of(4) || &data[4..8] != b"ftyp" {
        return false;
    }
    let mut offset = 8;
    while offset < box_size {
        if offset != 12 && offset + 3 <= data.len() && &data[offset..offset + 3] == b"mp4" {
            return true;
        }
        offset += 4;
    }
    false
}

fn is_eot(data: &[u8]) -> bool {
    data.len() >= 36 && &data[34..36] == b"LP"
}

fn is_binary_text_byte(b: u8) -> bool {
    b <= 0x08 || b == 0x0B || (0x0E..=0x1A).contains(&b) || (0x1C..=0x1F).contains(&b)
}

/// Sniffs a MIME content type from up to the first 512 bytes of `data`,
/// matching Go's `net/http.DetectContentType`.
#[must_use]
pub fn detect_content_type(data: &[u8]) -> &'static str {
    let data = &data[..data.len().min(SNIFF_LEN)];
    let first_non_ws = data
        .iter()
        .position(|&b| !is_html_ws(b))
        .unwrap_or(data.len());
    let trimmed = &data[first_non_ws..];

    if HTML_SIGS.iter().any(|sig| matches_html_sig(trimmed, sig)) {
        return "text/html; charset=utf-8";
    }
    if trimmed.starts_with(b"<?xml") {
        return "text/xml; charset=utf-8";
    }
    if data.starts_with(b"%PDF-") {
        return "application/pdf";
    }
    if data.starts_with(b"%!PS-Adobe-") {
        return "application/postscript";
    }
    // Check UTF-32LE before UTF-16LE because both start with FF FE.
    if data.starts_with(&[0x00, 0x00, 0xFE, 0xFF]) {
        return "text/plain; charset=utf-32be";
    }
    if data.starts_with(&[0xFF, 0xFE, 0x00, 0x00]) {
        return "text/plain; charset=utf-32le";
    }
    if data.starts_with(&[0xFE, 0xFF]) {
        return "text/plain; charset=utf-16be";
    }
    if data.starts_with(&[0xFF, 0xFE]) {
        return "text/plain; charset=utf-16le";
    }
    if data.starts_with(&[0xEF, 0xBB, 0xBF]) {
        return "text/plain; charset=utf-8";
    }
    if data.starts_with(b"GIF87a") || data.starts_with(b"GIF89a") {
        return "image/gif";
    }
    if data.starts_with(b"\x89PNG\x0D\x0A\x1A\x0A") {
        return "image/png";
    }
    if data.starts_with(&[0xFF, 0xD8, 0xFF]) {
        return "image/jpeg";
    }
    if matches_masked(
        data,
        &[
            0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
        ],
        b"RIFF\x00\x00\x00\x00WEBPVP",
    ) {
        return "image/webp";
    }
    if data.starts_with(b"BM") {
        return "image/bmp";
    }
    if data.starts_with(&[0x00, 0x00, 0x01, 0x00]) || data.starts_with(&[0x00, 0x00, 0x02, 0x00]) {
        return "image/x-icon";
    }
    if data.starts_with(b"MThd\x00\x00\x00\x06") {
        return "audio/midi";
    }
    if data.starts_with(b"OggS\x00") {
        return "application/ogg";
    }
    if matches_masked(
        data,
        &[0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF],
        b"RIFF\x00\x00\x00\x00WAVE",
    ) {
        return "audio/wave";
    }
    if matches_masked(
        data,
        &[0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF],
        b"FORM\x00\x00\x00\x00AIFF",
    ) {
        return "audio/aiff";
    }
    if data.starts_with(b"ID3") {
        return "audio/mpeg";
    }
    if is_mp4(data) {
        return "video/mp4";
    }
    if data.starts_with(&[0x1A, 0x45, 0xDF, 0xA3]) {
        return "video/webm";
    }
    if matches_masked(
        data,
        &[0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0, 0xFF, 0xFF, 0xFF, 0xFF],
        b"RIFF\x00\x00\x00\x00AVI ",
    ) {
        return "video/avi";
    }
    if data.starts_with(&[0x1F, 0x8B, 0x08]) {
        return "application/x-gzip";
    }
    if data.starts_with(b"PK\x03\x04") {
        return "application/zip";
    }
    if data.starts_with(b"Rar!\x1A\x07\x00") || data.starts_with(b"Rar!\x1A\x07\x01\x00") {
        return "application/x-rar-compressed";
    }
    if data.starts_with(b"\x00asm") {
        return "application/wasm";
    }
    if is_eot(data) {
        return "application/vnd.ms-fontobject";
    }
    if data.starts_with(&[0x00, 0x01, 0x00, 0x00]) {
        return "font/ttf";
    }
    if data.starts_with(b"OTTO") {
        return "font/otf";
    }
    if data.starts_with(b"ttcf") {
        return "font/collection";
    }
    if data.starts_with(b"wOFF") {
        return "font/woff";
    }
    if data.starts_with(b"wOF2") {
        return "font/woff2";
    }
    if !data.iter().copied().any(is_binary_text_byte) {
        return "text/plain; charset=utf-8";
    }
    "application/octet-stream"
}

/// Detects the character encoding of up to the first 512 bytes of `data`.
#[must_use]
pub fn detect_charset(data: &[u8]) -> Option<&'static str> {
    crate::charset::detect_charset(data)
}

/// Resolves the full HTTP `Content-Type` header value for a file and sample bytes.
#[must_use]
pub fn content_type_for_file(filename: &str, sample: &[u8]) -> Option<String> {
    let base = Path::new(filename)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or(filename);

    let mut content_type = get_content_type_for_filename(base);

    if content_type.is_none() && !sample.is_empty() {
        let sniffed = detect_content_type(sample);
        if sniffed != "application/octet-stream" {
            content_type = Some(sniffed);
        }
    }

    let ct = content_type?;
    if !sample.is_empty()
        && !ct.starts_with("application/octet-stream")
        && let Some(charset) = detect_charset(sample)
    {
        let media_type = ct.split(';').next().unwrap_or(ct);
        return Some(format!("{media_type}; charset={charset}"));
    }

    Some(ct.to_owned())
}

#[cfg(test)]
mod tests {
    use std::collections::HashSet;

    use super::*;

    #[test]
    fn extension_lookup_matches_go_ctypes_test() {
        let cases = [
            (".css", "text/css"),
            (".html", "text/html"),
            (".js", "text/javascript"),
            (".json", "application/json"),
            (".jpg", "image/jpeg"),
            (".jpeg", "image/jpeg"),
            (".png", "image/png"),
            (".svg", "image/svg+xml"),
            (".gif", "image/gif"),
            (".webp", "image/webp"),
            ("Makefile", "text/x-makefile"),
            (".wasm", "application/wasm"),
            ("Dockerfile", "text/x-dockerfile"),
            ("Cargo.toml", "text/plain"),
            ("app.rs", "text/rust"),
        ];

        for (filename, want) in cases {
            assert_eq!(
                get_content_type_for_filename(filename),
                Some(want),
                "filename {filename:?}"
            );
        }
        assert_eq!(get_content_type_for_filename("README"), None);
        assert_eq!(get_content_type_for_filename("makefile"), None);
        assert_eq!(get_content_type_for_filename("photo.PNG"), None);
    }

    #[test]
    fn find_no_duplicates_in_content_types() {
        let mut seen_ext = HashSet::new();
        let mut seen_names = HashSet::new();

        for rule in CONTENT_TYPES {
            for &ext in rule.extensions {
                assert!(seen_ext.insert(ext), "duplicate extension: {ext}");
            }
            for &name in rule.exact_names {
                assert!(seen_names.insert(name), "duplicate filename: {name}");
            }
        }
    }

    #[test]
    fn detect_content_type_matches_go_sniffing() {
        assert_eq!(detect_content_type(b""), "text/plain; charset=utf-8");
        assert_eq!(
            detect_content_type(b"  \n\t<!DOCTYPE html><html>"),
            "text/html; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<?xml version=\"1.0\"?>"),
            "text/xml; charset=utf-8"
        );
        assert_eq!(detect_content_type(b"%PDF-1.7\n"), "application/pdf");
        assert_eq!(
            detect_content_type(b"%!PS-Adobe-3.0"),
            "application/postscript"
        );
        assert_eq!(
            detect_content_type(b"\xFE\xFF\x00a"),
            "text/plain; charset=utf-16be"
        );
        assert_eq!(
            detect_content_type(b"\xFF\xFEa\x00"),
            "text/plain; charset=utf-16le"
        );
        assert_eq!(
            detect_content_type(b"\x00\x00\xFE\xFF\x00\x00\x00a"),
            "text/plain; charset=utf-32be"
        );
        assert_eq!(
            detect_content_type(b"\xFF\xFE\x00\x00a\x00\x00\x00"),
            "text/plain; charset=utf-32le"
        );
        assert_eq!(detect_content_type(b"GIF89a..."), "image/gif");
        assert_eq!(detect_content_type(b"\x89PNG\r\n\x1a\n"), "image/png");
        assert_eq!(detect_content_type(b"\xFF\xD8\xFF\xE0"), "image/jpeg");
        assert_eq!(
            detect_content_type(b"RIFF\x00\x00\x00\x00WEBPVP8 "),
            "image/webp"
        );
        assert_eq!(detect_content_type(b"BM\x00\x00"), "image/bmp");
        assert_eq!(detect_content_type(b"\x00\x00\x01\x00"), "image/x-icon");
        assert_eq!(detect_content_type(b"\x00\x00\x02\x00"), "image/x-icon");
        assert_eq!(detect_content_type(b"ID3\x03\x00"), "audio/mpeg");
        assert_eq!(
            detect_content_type(b"RIFF\x00\x00\x00\x00WAVE"),
            "audio/wave"
        );
        assert_eq!(
            detect_content_type(b"FORM\x00\x00\x00\x00AIFF"),
            "audio/aiff"
        );
        assert_eq!(detect_content_type(b"OggS\x00\x02"), "application/ogg");
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"),
            "video/mp4"
        );
        assert_eq!(detect_content_type(b"\x1A\x45\xDF\xA3"), "video/webm");
        assert_eq!(
            detect_content_type(b"RIFF\x00\x00\x00\x00AVI "),
            "video/avi"
        );
        assert_eq!(
            detect_content_type(b"\x1F\x8B\x08\x00"),
            "application/x-gzip"
        );
        assert_eq!(detect_content_type(b"PK\x03\x04"), "application/zip");
        assert_eq!(
            detect_content_type(b"Rar!\x1A\x07\x01\x00"),
            "application/x-rar-compressed"
        );
        assert_eq!(
            detect_content_type(b"7z\xBC\xAF\x27\x1C"),
            "application/octet-stream"
        );
        assert_eq!(
            detect_content_type(b"\x00asm\x01\x00\x00\x00"),
            "application/wasm"
        );
        assert_eq!(detect_content_type(b"\x00\x01\x00\x00\x00"), "font/ttf");
        assert_eq!(detect_content_type(b"OTTO\x00"), "font/otf");
        assert_eq!(detect_content_type(b"wOFF\x00"), "font/woff");
        assert_eq!(detect_content_type(b"wOF2\x00"), "font/woff2");
        assert_eq!(detect_content_type(b"ttcf\x00"), "font/collection");
        let mut eot = [0u8; 36];
        eot[34] = b'L';
        eot[35] = b'P';
        assert_eq!(detect_content_type(&eot), "application/vnd.ms-fontobject");
        assert_eq!(
            detect_content_type(b"hello world\n"),
            "text/plain; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"\x00\x01\x02\x03"),
            "application/octet-stream"
        );
        // Go's net/http binary byte set excludes 0x7F (DEL), 0x09, 0x0A, 0x0C, 0x0D, and 0x1B.
        assert_eq!(
            detect_content_type(b"hello\x7fworld"),
            "text/plain; charset=utf-8"
        );
        for b in [0x00_u8, 0x08, 0x0B, 0x0E, 0x1A, 0x1C, 0x1F] {
            assert_eq!(
                detect_content_type(&[b'a', b, b'z']),
                "application/octet-stream",
                "binary byte 0x{b:02X}"
            );
        }
        for b in [0x09_u8, 0x0A, 0x0C, 0x0D, 0x1B, 0x20, 0x7F] {
            assert_eq!(
                detect_content_type(&[b'a', b, b'z']),
                "text/plain; charset=utf-8",
                "text byte 0x{b:02X}"
            );
        }
        // HTML tag terminator boundaries.
        assert_eq!(
            detect_content_type(b"<p>hi</p>"),
            "text/html; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<p class='x'>hi</p>"),
            "text/html; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<p\n>hi</p>"),
            "text/plain; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<paragraph>hi"),
            "text/plain; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<!-- comment -->"),
            "text/html; charset=utf-8"
        );
        assert_eq!(
            detect_content_type(b"<!--comment-->"),
            "text/plain; charset=utf-8"
        );
        // is_mp4 boundaries: short input, unaligned box size, truncated box, minor version vs brand.
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x0Cftypmp4"),
            "application/octet-stream"
        );
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x12ftypmp42\x00\x00\x00\x00\x00\x00"),
            "application/octet-stream"
        );
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x20ftypmp42\x00\x00\x00\x00mp42isom"),
            "application/octet-stream"
        );
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x14ftypisommp42isom"),
            "application/octet-stream"
        );
        assert_eq!(
            detect_content_type(b"\x00\x00\x00\x14ftypisom\x00\x00\x00\x00mp41"),
            "video/mp4"
        );
        // Sniffing stops at SNIFF_LEN (512 bytes).
        let mut binary_after_512 = vec![b'a'; 512];
        binary_after_512.push(0x00);
        assert_eq!(
            detect_content_type(&binary_after_512),
            "text/plain; charset=utf-8"
        );
        let mut binary_at_511 = vec![b'a'; 511];
        binary_at_511.push(0x00);
        assert_eq!(
            detect_content_type(&binary_at_511),
            "application/octet-stream"
        );
    }

    #[test]
    fn detect_charset_handles_utf8_split_sample_boms_legacy_and_binary() {
        assert_eq!(detect_charset(b""), None);
        assert_eq!(detect_charset("hello 世界".as_bytes()), Some("utf-8"));

        let mut split_utf8 = vec![b'a'; 510];
        split_utf8.extend_from_slice(&[0xE4, 0xB8]);
        assert_eq!(detect_charset(&split_utf8), Some("utf-8"));

        assert_eq!(
            detect_charset(b"\xFF\xFE\x00\x00a\x00\x00\x00"),
            Some("UTF-32LE")
        );
        assert_eq!(
            detect_charset(b"\x00\x00\xFE\xFF\x00\x00\x00a"),
            Some("UTF-32BE")
        );
        assert_eq!(detect_charset(b"\xFF\xFEh\x00i\x00"), Some("UTF-16LE"));
        assert_eq!(detect_charset(b"\xFE\xFF\x00h\x00i"), Some("UTF-16BE"));
        assert_eq!(detect_charset(b"\x1B$B$3$s$K$A$O\x1B(B"), Some("utf-8"));

        let mut invalid_after_512 = vec![b'a'; 512];
        invalid_after_512.extend_from_slice(&[0xFF, 0xFE, 0x00]);
        assert_eq!(detect_charset(&invalid_after_512), Some("utf-8"));

        let mut truncated_before_512 = vec![b'a'; 500];
        truncated_before_512.extend_from_slice(&[0xE4, 0xB8]);
        assert_ne!(detect_charset(&truncated_before_512), Some("utf-8"));

        assert_eq!(
            detect_charset(b"\x82\xB1\x82\xEA\x82\xCD\x93\xFA\x96{\x8C\xEA\x82\xCC\x95\xB6\x8F\xCD\x82\xC5\x82\xB7\x81B\x93\xFA\x96{\x8C\xEA\x82\xCC"),
            Some("Shift_JIS")
        );
        assert_eq!(
            detect_charset(b"\x8F\xB0\xA1\xA4\xB3\xA4\xEC\xA4\xCF\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE\xCA\xB8\xBE\xCF\xA4\xC7\xA4\xB9\xA1\xA3\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE"),
            Some("EUC-JP")
        );
        assert_eq!(
            detect_charset(b"\xC0\xCC\xB0\xCD\xC0\xBA \xC7\xD1\xB1\xB9\xBE\xEE\xB7\xCE \xC0\xDB\xBC\xBA\xB5\xC8 \xB9\xAE\xBC\xAD\xC0\xD4\xB4\xCF\xB4"),
            Some("EUC-KR")
        );
        assert_eq!(
            detect_charset(b"\x949\xFC6\xD5\xE2\xCA\xC7\xD2\xBB\xB8\xF6\xD6\xD0\xCE\xC4\xB5\xC4\xB2\xE2\xCA\xD4\xCE\xC4\xBC\xFE\xA3\xAC\xCE\xD2\xC3\xC7\xB5\xC4\xB9\xA4"),
            Some("GB18030")
        );
        assert_eq!(detect_charset(&[0x85, 0x30, 0x81, 0x30]), None);
        assert_eq!(detect_charset(&[0xCA, 0xFE, 0xBA, 0xBE]), None);
        assert_eq!(
            detect_charset(b"\xB3o\xACO\xA4@\xAD\xD3\xA4\xA4\xA4\xE5\xAA\xBA\xB4\xFA\xB8\xD5\xA4\xE5\xA5\xF3\xA1A\xA7\xDA\xAD\xCC\xAA\xBA\xA4u"),
            Some("Big5")
        );
        assert_eq!(
            detect_charset(b"Gr\xF6\xDFe, Stra\xDFe, \xFCber, \xF6ffentlich, \xE4rgerlich."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(
                b"L'\xE9t\xE9 est tr\xE8s agr\xE9able \xE0 Paris, o\xF9 les caf\xE9s sont pleins."
            ),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"\x93This is the first of the pages\x94"),
            Some("windows-1252")
        );

        assert_eq!(detect_charset(b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), None);
        assert_eq!(detect_charset(&[0x00, 0x81, 0x8D, 0xFF, 0x03, 0x90]), None);
        assert_eq!(detect_charset(&[0xFF, 0xFF, 0xFF, 0xFF]), None);
        assert_eq!(detect_charset(&[0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6]), None);
        assert_eq!(detect_charset(&[0xDE, 0xAD, 0xBE, 0xEF]), None);
    }

    #[test]
    fn content_type_for_file_combines_lookup_sniff_and_charset() {
        assert_eq!(
            content_type_for_file("notes.txt", b"hello"),
            Some("text/plain; charset=utf-8".to_owned())
        );
        assert_eq!(
            content_type_for_file("notes.txt", b""),
            Some("text/plain".to_owned())
        );
        assert_eq!(
            content_type_for_file("data.txt", b"the\xFEx"),
            Some("text/plain".to_owned())
        );
        assert_eq!(
            content_type_for_file("data.txt", b"the\xFE"),
            Some("text/plain; charset=ISO-8859-1".to_owned())
        );
        assert_eq!(
            content_type_for_file("file.json", b"\x93This is the first of the pages\x94"),
            Some("application/json; charset=windows-1252".to_owned())
        );
        assert_eq!(
            content_type_for_file("data.bin", b"\xFF\xFEA\x00"),
            Some("application/octet-stream".to_owned())
        );
        assert_eq!(
            content_type_for_file("data.bin", b"hello"),
            Some("application/octet-stream".to_owned())
        );
        assert_eq!(
            content_type_for_file("README", b"hello"),
            Some("text/plain; charset=utf-8".to_owned())
        );
        assert_eq!(content_type_for_file("unknown", b"\x00\x01\x02\x03"), None);
        assert_eq!(content_type_for_file("unknown", b""), None);
        assert_eq!(
            content_type_for_file("dir/image.png", b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"),
            Some("image/png".to_owned())
        );
    }

    #[test]
    fn detect_charset_handles_european_all_caps_symbols_and_high_byte_binary() {
        // Previously misclassified as Shift_JIS by the ad-hoc halfwidth-katakana rule.
        assert_eq!(
            detect_charset(b"\xC0 PARIS, LES CAF\xC9S SONT TR\xC8S AGR\xC9ABLES EN \xC9T\xC9."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"GR\xD6SSE UND STRASSE IN DER STADT SIND SEHR SCH\xD6N."),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"EL NI\xD1O EST\xC1 EN LA CASA CON LOS PADRES DE LA CIUDAD."),
            Some("ISO-8859-1")
        );
        assert_eq!(detect_charset(b"10\xB0C, 20\xB0C, 30\xB0C, 40\xB0C"), None);
        assert_eq!(detect_charset(b"\xABhello\xBB \xABworld\xBB"), None);
        assert_eq!(detect_charset(b"1\xBD cups"), None);
        assert_eq!(
            detect_charset(b"1\xBD cups, 2\xBD cups"),
            Some("ISO-8859-2")
        );
        assert_eq!(detect_charset(b"x\xB2 + y\xB2"), Some("ISO-8859-1"));

        // Previously misclassified as GB18030 by the ad-hoc 4-byte rule.
        assert_eq!(detect_charset(b"\xA91\xA92"), None);
        assert_eq!(detect_charset(b"\xA71\xA72"), None);
        assert_eq!(detect_charset(b"\x921\x922"), None);

        // High-byte binary blobs must not be labeled as text charsets.
        assert_eq!(detect_charset(&[0xC1, 0xC2, 0xC3, 0xC4, 0xC5, 0xC6]), None);
        assert_eq!(detect_charset(&[0xE1, 0xE2, 0xE3, 0xE4, 0xE5, 0xE6]), None);
        assert_eq!(detect_charset(b"\xFF\xFF\xFF\xFFq"), None);
        // In saintfish/chardet, MAP_8859_2 maps 0xFF to space, so "\xFF\xFF\xFF\xFFa"
        // collapses to " a " (1/3 trigram hit in CS/HU/RO -> confidence 98).
        assert_eq!(detect_charset(b"\xFF\xFF\xFF\xFFa"), Some("ISO-8859-2"));
    }

    #[test]
    fn detect_charset_cjk_and_single_byte_matches_saintfish_chardet() {
        assert_eq!(detect_charset(b"the\xFEx"), None);
        assert_eq!(detect_charset(b"the\xFE"), Some("ISO-8859-1"));
        assert_eq!(detect_charset(b"na\xEFve"), None);
        assert_eq!(
            detect_charset(b"\x93This is the first of the pages\x94"),
            Some("windows-1252")
        );
        assert_eq!(
            detect_charset(b"Ceci est le texte de la premi\xE8re page"),
            Some("ISO-8859-1")
        );
        assert_eq!(
            detect_charset(b"\xDD\xF2\xEE \xF2\xE5\xEA\xF1\xF2 \xED\xE0"),
            Some("windows-1251")
        );
        assert_eq!(
            detect_charset(b"\xFC\xD4\xCF \xD4\xC5\xCB\xD3\xD4 \xCE\xC1"),
            Some("KOI8-R")
        );
        assert_eq!(
            detect_charset(b"\xE6\xE4 \xE4\xE5\xE0 \xE4\xF1\xF4"),
            Some("ISO-8859-8-I")
        );
        assert_eq!(
            detect_charset(b"To jest polski tekst do sprawdzenia dzia\xB3ania"),
            Some("ISO-8859-2")
        );

        let shift_jis =
            b"\x82\xB1\x82\xF1\x82\xC9\x82\xBF\x82\xCD\x81B\x93\xFA\x96{\x8C\xEA\x82\xCC\x95\xB6";
        assert_eq!(detect_charset(shift_jis), Some("Shift_JIS"));
        assert_eq!(detect_charset(&shift_jis[..21]), None);

        let euc_jp = b"\x8F\xB0\xA1\xA4\xB3\xA4\xEC\xA4\xCF\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE\xCA\xB8\xBE\xCF\xA4\xC7\xA4\xB9\xA1\xA3\xC6\xFC\xCB\xDC\xB8\xEC\xA4\xCE";
        assert_eq!(detect_charset(euc_jp), Some("EUC-JP"));

        let euc_kr = b"\xC0\xCC\xB0\xCD\xC0\xBA \xC7\xD1\xB1\xB9\xBE\xEE\xB7\xCE \xC0\xDB\xBC\xBA\xB5\xC8 \xB9\xAE\xBC\xAD\xC0\xD4\xB4\xCF\xB4";
        assert_eq!(detect_charset(euc_kr), Some("EUC-KR"));

        let gb18030 = b"\x949\xFC6\xD5\xE2\xCA\xC7\xD2\xBB\xB8\xF6\xD6\xD0\xCE\xC4\xB5\xC4\xB2\xE2\xCA\xD4\xCE\xC4\xBC\xFE\xA3\xAC\xCE\xD2\xC3\xC7\xB5\xC4\xB9\xA4";
        assert_eq!(detect_charset(gb18030), Some("GB18030"));

        let big5 = b"\xB3o\xACO\xA4@\xAD\xD3\xA4\xA4\xA4\xE5\xAA\xBA\xB4\xFA\xB8\xD5\xA4\xE5\xA5\xF3\xA1A\xA7\xDA\xAD\xCC\xAA\xBA\xA4u";
        assert_eq!(detect_charset(big5), Some("Big5"));
    }
}
