mod parity_support;

use std::collections::{BTreeMap, BTreeSet};
use std::fs;
use std::io::Read;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use base64::Engine as _;
use base64::engine::general_purpose::{STANDARD as BASE64_STD, URL_SAFE_NO_PAD as BASE64_URL};
use filetime::{FileTime, set_file_times};
use flate2::read::GzDecoder;
use parity_support::{HttpResponse, RUST_BIN, SpawnedServer, scrub_server_env, sha256_hex};
use serde_json::Value;
use sha1::{Digest as _, Sha1};
use tempfile::TempDir;

const VERSION: &str = env!("CARGO_PKG_VERSION");
const FILE_TIME: i64 = 1_577_934_245;
const HTTP_FILE_TIME: &str = "Thu, 02 Jan 2020 03:04:05 GMT";
const JWT_KEY: &str = "parity-fixture-key-used-only-in-tests";
const FAR_FUTURE_EXP: i64 = 4_102_444_800;
const NORMALIZED_BOUNDARY: &str = "000000000000000000000000000000000000000000000000000000000000";
const HELLO_BODY: &[u8] = b"0123456789abcdefghijklmnopqrstuvwxyz\n";
const HELLO_ETAG: &str = "\"42d0c6e2bc60071188104e2a610bc2f8f903b431\"";
const LARGE_TEXT_SHA256: &str = "ad14af1caff0babea1bed3130700afa3ba7dc178c52883a9902278862fd5bf49";
const LARGE_RANGE_SHA256: &str = "395a2ddef7d737e18d85e575fe303aed67645710f141424e357ebe00065ba152";
const STYLE_SHA256: &str = "1809d355c51e2fcdabfad64f9ef62c60ef1826c5d009ba8cf3d7a36844bfd6c7";
const SVG_SHA256: &str = "1784f48808b4b4abef3ac4aadc4b7fc33bf5d881879a4b851976633579d8530b";
const FONT_SHA256: &str = "3fe890d088ecf0cc9bc1b9069201e52972dbad6237865524090e15982d0de718";
const HEALTH_ETAG: &str = "\"9ce3bd4224c8c1780db56b4125ecf3f24bf748b7\"";
const SUBDIR_JSON_SHA256: &str = "5be784abf2e3e739e33934c7adb03307bea90ae4de4cf0cef588853045e7643b";
const BASIC_SUBDIR_JSON_SHA256: &str =
    "805f401b5735854b727fe00a2d7c31711a9725ebce0f56c9f2cfc876dd51d59d";

const ORIGIN: (&str, &str) = ("Origin", "https://example.test");
const GZIP: (&str, &str) = ("Accept-Encoding", "gzip");
#[cfg(unix)]
const PLAIN_LIST_NO_REDIRECTS: &str = "\
catalog/\ndocs/\nempty/\nhtm/\n.ordinary\n404.html\ncafé & tea+.txt\nchapter.md\ncustom.css\n\
data.bin\nDockerfile\ndraft.CSV\nempty.dat\nhello.txt\nINDEX.MD\nlarge.txt\nlegacy.txt\n\
README.md\nreport \"quote\".txt\nsniff\n";
#[cfg(not(unix))]
const PLAIN_LIST_NO_REDIRECTS: &str = "\
catalog/\ndocs/\nempty/\nhtm/\n.ordinary\n404.html\ncafé & tea+.txt\nchapter.md\ncustom.css\n\
data.bin\nDockerfile\ndraft.CSV\nempty.dat\nhello.txt\nINDEX.MD\nlarge.txt\nlegacy.txt\n\
README.md\nsniff\n";

struct Fixture {
    dir: TempDir,
}

impl Fixture {
    fn root(&self) -> &Path {
        self.dir.path()
    }
}

fn write_fixture_file(root: &Path, rel: &str, bytes: &[u8]) {
    let path = root.join(rel);
    if let Some(parent) = path.parent() {
        fs::create_dir_all(parent).expect("create fixture parent directory");
    }
    fs::write(&path, bytes).expect("write fixture file");
}

fn set_mtime_recursive(path: &Path, ts: FileTime) {
    for entry in fs::read_dir(path).expect("read fixture dir") {
        let entry = entry.expect("dir entry");
        let child = entry.path();
        let meta = fs::symlink_metadata(&child).expect("symlink metadata");
        if meta.file_type().is_dir() {
            set_mtime_recursive(&child, ts);
        }
        if !meta.file_type().is_symlink() {
            set_file_times(&child, ts, ts).expect("set fixture mtime");
        }
    }
}

fn build_parity_fixture() -> Fixture {
    let dir = TempDir::new().expect("create temp fixture dir");
    let root = dir.path();

    let readme = "\
# Fixture & details

**Bold**, ~~removed~~, [local link](chapter.md), <span>embedded HTML</span>.

| Key | Value |
| --- | ----- |
| one | two   |

- [x] done

> [!NOTE]
> Read this note.

A footnote.[^fixture]

[^fixture]: Footnote content.

```mermaid
graph TD
a-->b
```
";
    let config_yaml = "\
path: ../site
pathprefix: /from-config/
title: From config
cors: true
force-download-extensions: [.txt]
";
    let binary_data: Vec<u8> = (0u8..=255).collect();
    let large_text = "A sentence that compresses well.\n".repeat(640);
    let legacy_text: Vec<u8> = b"caf\xe9 ".repeat(40);
    let redirects = "\
# Redirect fixture
/old /hello.txt permanent
/pick/:item?key=:value?! /target/:item?selected=:value temporary
/wild/* /archive/:splat permanent
/external https://example.test/landing temporary
/old /ignored temporary
";
    let json_cfg = serde_json::json!({
        "path": "../site",
        "title": "JSON configuration",
    })
    .to_string();
    let bad_jwt_yaml = format!("jwt-key: {JWT_KEY}\nensure-unexpired-jwt: private\n");

    let files: &[(&str, &[u8])] = &[
        ("site/README.md", readme.as_bytes()),
        (
            "site/chapter.md",
            "# Chapter\n\n[Link](docs/) and café.\n".as_bytes(),
        ),
        ("site/INDEX.MD", b"# Uppercase Markdown extension\n"),
        ("site/hello.txt", HELLO_BODY),
        ("site/large.txt", large_text.as_bytes()),
        ("site/data.bin", &binary_data),
        ("site/empty.dat", b""),
        ("site/sniff", b"<html><p>Sniff me</p></html>\n"),
        ("site/legacy.txt", &legacy_text),
        ("site/Dockerfile", b"FROM scratch\n"),
        ("site/draft.CSV", b"name,value\none,1\n"),
        #[cfg(unix)]
        ("site/report \"quote\".txt", b"quoted attachment\n"),
        (
            "site/café & tea+.txt",
            "text with an escaped path\n".as_bytes(),
        ),
        ("site/.ordinary", b"ordinary dot file\n"),
        ("site/.http-server.yaml", b"# synthetic configuration\n"),
        ("site/.http-server.backup", b"synthetic backup\n"),
        ("site/_redirects", b"legacy redirect filename\n"),
        ("site/_redirections", redirects.as_bytes()),
        ("site/custom.css", b"body { color: rebeccapurple; }\n"),
        ("site/404.html", b"<h1>Synthetic missing page</h1>\n"),
        ("site/docs/index.html", b"<p>HTML index wins.</p>\n"),
        ("site/docs/index.htm", b"<p>Secondary HTML index.</p>\n"),
        ("site/docs/README.md", b"# Markdown after HTML\n"),
        ("site/htm/index.htm", b"<p>HTM fallback.</p>\n"),
        ("site/catalog/Alpha.txt", b"Alpha\n"),
        ("site/catalog/alpine.txt", b"alpine\n"),
        ("site/catalog/Beta.txt", b"Beta\n"),
        ("site/catalog/index.markdown", b"# Subdirectory index\n"),
        ("site/catalog/space & plus+.txt", b"subdirectory file\n"),
        (
            "alternate/hello.txt",
            b"file from environment-selected root\n",
        ),
        ("config/.http-server.yaml", config_yaml.as_bytes()),
        ("json-config/.http-server.json", json_cfg.as_bytes()),
        (
            "toml-config/.http-server.toml",
            b"path = \"../site\"\ntitle = \"TOML configuration\"\n",
        ),
        ("bad-config/.http-server.yaml", b"title: [unterminated\n"),
        ("bad-jwt-setting/.http-server.yaml", bad_jwt_yaml.as_bytes()),
        ("bad-redirects/_redirections", b"/old /new unsupported\n"),
    ];
    for (rel, contents) in files {
        write_fixture_file(root, rel, contents);
    }
    fs::create_dir_all(root.join("site/empty")).expect("create empty dir");

    let ts = FileTime::from_unix_time(FILE_TIME, 0);
    set_mtime_recursive(root, ts);
    Fixture { dir }
}

fn stream_file_bytes() -> Vec<u8> {
    b"Hello from a large file!\n".repeat(220_000)
}

fn build_safety_fixture() -> Fixture {
    let dir = TempDir::new().expect("create safety fixture dir");
    let root = dir.path();

    fs::create_dir_all(root.join("safe")).expect("create safe dir");
    fs::create_dir_all(root.join("safe-other")).expect("create safe-other dir");
    write_fixture_file(root, "safe-other/theme.css", b"private");
    write_fixture_file(
        root,
        "safe/_redirections",
        b"/jump?next=:url /:url temporary\n/carry?! /target temporary\n",
    );
    write_fixture_file(
        root,
        "bad-pattern/_redirections",
        b"# bad pattern\n/old/*/more /new temporary\n",
    );
    write_fixture_file(root, "safe/stream.txt", &stream_file_bytes());

    #[cfg(unix)]
    {
        std::os::unix::fs::symlink("../safe-other/theme.css", root.join("safe/link.css"))
            .expect("create outside symlink");
        std::os::unix::fs::symlink("_redirections", root.join("safe/rules"))
            .expect("create rules symlink");
    }

    Fixture { dir }
}

fn basic_auth_header(user: &str, pass: &str) -> String {
    format!("Basic {}", BASE64_STD.encode(format!("{user}:{pass}")))
}

fn sign_jwt(key: &str, alg: &str, claims: &Value) -> String {
    let header = serde_json::json!({ "alg": alg, "typ": "JWT" });
    let encoded_header = BASE64_URL.encode(serde_json::to_vec(&header).expect("encode header"));
    let encoded_claims = BASE64_URL.encode(serde_json::to_vec(claims).expect("encode claims"));
    let signing_input = format!("{encoded_header}.{encoded_claims}");
    let sig = if alg == "HS256" {
        hmac_sha256::HMAC::mac(signing_input.as_bytes(), key.as_bytes()).to_vec()
    } else {
        // Non-HS256 tokens are rejected by algorithm validation before signature checks.
        vec![0u8; 48]
    };
    format!("{signing_input}.{}", BASE64_URL.encode(sig))
}

fn good_token() -> String {
    sign_jwt(
        JWT_KEY,
        "HS256",
        &serde_json::json!({ "sub": "fixture-user", "iss": "fixture-issuer" }),
    )
}

fn timed_token() -> String {
    sign_jwt(
        JWT_KEY,
        "HS256",
        &serde_json::json!({ "iat": FILE_TIME, "nbf": FILE_TIME, "exp": FAR_FUTURE_EXP }),
    )
}

fn sha1_etag(bytes: &[u8]) -> String {
    format!("\"{}\"", hex::encode(Sha1::digest(bytes)))
}

fn decompress_single_gzip_member(bytes: &[u8]) -> Vec<u8> {
    let mut decoder = GzDecoder::new(bytes);
    let mut out = Vec::new();
    decoder
        .read_to_end(&mut out)
        .expect("decompress single gzip member");
    assert!(
        decoder.into_inner().is_empty(),
        "gzip response must contain exactly one member with no trailing bytes"
    );
    out
}

fn args_vec(items: &[&str]) -> Vec<String> {
    items.iter().map(|s| (*s).to_owned()).collect()
}

fn env_vec(items: &[(&str, &str)]) -> Vec<(&'static str, String)> {
    // Callers pass static env key literals.
    items
        .iter()
        .map(|(k, v)| {
            let static_key: &'static str = match *k {
                "TZ" => "TZ",
                "HTTP_USER" => "HTTP_USER",
                "HTTP_PASS" => "HTTP_PASS",
                "FILE_SERVER_JWT_KEY" => "FILE_SERVER_JWT_KEY",
                "ENSURE_UNEXPIRED_JWT" => "ENSURE_UNEXPIRED_JWT",
                "FILE_SERVER_PATH" => "FILE_SERVER_PATH",
                "FILE_SERVER_PATH_PREFIX" => "FILE_SERVER_PATH_PREFIX",
                "FILE_SERVER_TITLE" => "FILE_SERVER_TITLE",
                "TITLE" => "TITLE",
                "FILE_SERVER_PAGE_TITLE" => "FILE_SERVER_PAGE_TITLE",
                "FILE_SERVER_CORS" => "FILE_SERVER_CORS",
                "CORS" => "CORS",
                "FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS" => "FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS",
                "PORT" => "PORT",
                "JWT_KEY" => "JWT_KEY",
                "USERNAME" => "USERNAME",
                other => panic!("unexpected env key {other:?}"),
            };
            (static_key, (*v).to_owned())
        })
        .collect()
}

fn start_rust(
    cwd: &Path,
    flags: &[&str],
    env_items: &[(&str, &str)],
    port_env: Option<&str>,
    health_path: &str,
) -> SpawnedServer {
    SpawnedServer::start(
        Path::new(RUST_BIN),
        cwd,
        &args_vec(flags),
        &env_vec(env_items),
        port_env,
        health_path,
    )
}

const CLI_TIMEOUT: Duration = Duration::from_secs(5);
const CLI_POLL_INTERVAL: Duration = Duration::from_millis(10);

struct CliChildGuard {
    child: Option<Child>,
    stdout_thread: Option<JoinHandle<()>>,
    stderr_thread: Option<JoinHandle<()>>,
}

impl CliChildGuard {
    fn kill_and_join(&mut self) {
        if let Some(mut child) = self.child.take() {
            let _ = child.kill();
            let _ = child.wait();
        }
        if let Some(handle) = self.stdout_thread.take() {
            let _ = handle.join();
        }
        if let Some(handle) = self.stderr_thread.take() {
            let _ = handle.join();
        }
    }
}

impl Drop for CliChildGuard {
    fn drop(&mut self) {
        self.kill_and_join();
    }
}

fn spawn_cli_pipe_reader<R: Read + Send + 'static>(
    mut reader: R,
    buf: Arc<Mutex<Vec<u8>>>,
) -> JoinHandle<()> {
    thread::spawn(move || {
        let mut chunk = [0u8; 4096];
        loop {
            match reader.read(&mut chunk) {
                Ok(0) | Err(_) => break,
                Ok(n) => buf
                    .lock()
                    .expect("cli pipe buffer mutex")
                    .extend_from_slice(&chunk[..n]),
            }
        }
    })
}

fn run_cli(
    bin: &Path,
    cwd: &Path,
    args: &[&str],
    env_items: &[(&str, &str)],
) -> (Option<i32>, String, String) {
    let mut cmd = Command::new(bin);
    cmd.current_dir(cwd)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    scrub_server_env(&mut cmd);
    cmd.args(args);
    for (k, v) in env_items {
        cmd.env(k, v);
    }

    let mut child = cmd
        .spawn()
        .unwrap_or_else(|err| panic!("failed to spawn {}: {err}", bin.display()));
    let stdout = child.stdout.take().expect("stdout pipe should be present");
    let stderr = child.stderr.take().expect("stderr pipe should be present");
    let stdout_buf = Arc::new(Mutex::new(Vec::new()));
    let stderr_buf = Arc::new(Mutex::new(Vec::new()));
    let mut guard = CliChildGuard {
        child: Some(child),
        stdout_thread: Some(spawn_cli_pipe_reader(stdout, stdout_buf.clone())),
        stderr_thread: Some(spawn_cli_pipe_reader(stderr, stderr_buf.clone())),
    };

    let deadline = Instant::now() + CLI_TIMEOUT;
    let status = loop {
        let maybe_status = guard
            .child
            .as_mut()
            .expect("child present while polling")
            .try_wait()
            .expect("try_wait on CLI child");
        if let Some(status) = maybe_status {
            guard.child = None;
            break Some(status);
        }
        if Instant::now() >= deadline {
            break None;
        }
        thread::sleep(CLI_POLL_INTERVAL);
    };

    guard.kill_and_join();
    let stdout_str =
        String::from_utf8_lossy(&stdout_buf.lock().expect("cli stdout mutex")).into_owned();
    let stderr_str =
        String::from_utf8_lossy(&stderr_buf.lock().expect("cli stderr mutex")).into_owned();

    let Some(status) = status else {
        panic!(
            "CLI command timed out after {CLI_TIMEOUT:?}: {} {:?}\nstdout:\n{stdout_str}\nstderr:\n{stderr_str}",
            bin.display(),
            args
        );
    };

    (status.code(), stdout_str, stderr_str)
}

fn assert_cors_headers(resp: &HttpResponse, label: &str) {
    assert_eq!(
        resp.header("access-control-allow-origin"),
        Some("*"),
        "{label}: ACAO"
    );
    assert_eq!(
        resp.header("access-control-allow-methods"),
        Some("GET, HEAD"),
        "{label}: ACAM"
    );
    assert_eq!(
        resp.header("access-control-allow-headers"),
        Some("Content-Type"),
        "{label}: ACAH"
    );
}

fn assert_no_cors_headers(resp: &HttpResponse, label: &str) {
    assert_eq!(
        resp.header("access-control-allow-origin"),
        None,
        "{label}: unexpected ACAO"
    );
}

fn assert_plain_404_nosniff(resp: &HttpResponse, label: &str) {
    assert_eq!(resp.status, 404, "{label}: status");
    assert_eq!(
        resp.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "{label}: Content-Type"
    );
    assert_eq!(
        resp.header("x-content-type-options"),
        Some("nosniff"),
        "{label}: nosniff"
    );
    assert_eq!(resp.body_str(), "404 not found\n", "{label}: body");
}

fn assert_plain_404(resp: &HttpResponse, label: &str) {
    assert_eq!(resp.status, 404, "{label}: status");
    assert_eq!(
        resp.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "{label}: Content-Type"
    );
    assert_eq!(
        resp.header("x-content-type-options"),
        Some("nosniff"),
        "{label}: nosniff"
    );
    assert_eq!(resp.body_str(), "404 not found", "{label}: body");
}

fn assert_jwt_unauthorized(resp: &HttpResponse, label: &str) {
    assert_eq!(resp.status, 401, "{label}: status");
    assert_eq!(resp.body_str(), "unauthorized\n", "{label}: body");
    assert_eq!(
        resp.header("x-content-type-options"),
        Some("nosniff"),
        "{label}: nosniff"
    );
    assert_eq!(
        resp.header("cache-control"),
        Some("private, no-store"),
        "{label}: Cache-Control"
    );
}

fn assert_hello_ok(resp: &HttpResponse, label: &str) {
    assert_eq!(resp.status, 200, "{label}: status");
    assert_eq!(
        resp.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "{label}: Content-Type"
    );
    assert_eq!(resp.header("accept-ranges"), Some("bytes"), "{label}");
    assert_eq!(resp.header("content-length"), Some("37"), "{label}");
    assert_eq!(
        resp.header("last-modified"),
        Some(HTTP_FILE_TIME),
        "{label}: Last-Modified"
    );
    assert_eq!(resp.body, HELLO_BODY, "{label}: body");
}

fn assert_gzip_response_matches_sha256(
    resp: &HttpResponse,
    expected_plain_sha256: &str,
    expected_content_type: &str,
    label: &str,
) {
    assert_eq!(resp.status, 200, "{label}: status");
    assert_eq!(
        resp.header("content-type"),
        Some(expected_content_type),
        "{label}: Content-Type"
    );
    assert_eq!(
        resp.header("content-encoding"),
        Some("gzip"),
        "{label}: Content-Encoding"
    );
    assert_eq!(
        resp.header("vary"),
        Some("Accept-Encoding"),
        "{label}: Vary"
    );
    if let Some(cl) = resp.header("content-length") {
        assert_eq!(
            cl,
            resp.body.len().to_string(),
            "{label}: Content-Length must match compressed wire bytes"
        );
    }
    assert_eq!(
        resp.header("etag"),
        Some(sha1_etag(&resp.body).as_str()),
        "{label}: outer ETag must hash compressed wire bytes"
    );
    let plain = decompress_single_gzip_member(&resp.body);
    assert_eq!(
        sha256_hex(&plain),
        expected_plain_sha256,
        "{label}: decompressed SHA-256"
    );
}

fn assert_site_readme_rendered(body: &str, allow_html: bool, label: &str) {
    for needle in [
        "<h1 class=\"content-header\" id=\"fixture--details\">Fixture &amp; details<a href=\"#fixture--details\" tabindex=\"-1\"><i class=\"fas fa-link\"></i></a></h1>",
        "<strong>Bold</strong>",
        "<del>removed</del>",
        "<a href=\"chapter.md\">local link</a>",
        "<table>",
        "<th>Key</th>",
        "<td>one</td>",
        "<input disabled=\"\" type=\"checkbox\" checked=\"\"> done",
        "<div class=\"admonition admonition-note\">",
        "<strong>Note</strong>",
        "Read this note.",
        "id=\"fnref:1\"",
        "id=\"fn:1\"",
        "Footnote content.",
        "<pre class=\"mermaid\">graph TD\na--&gt;b\n</pre>",
        "mermaid.initialize({startOnLoad: true});",
    ] {
        assert!(body.contains(needle), "{label}: missing {needle:?}");
    }
    if allow_html {
        assert!(
            body.contains("<span>embedded HTML</span>"),
            "{label}: raw HTML must be preserved with --markdown-allow-html"
        );
        assert!(
            !body.contains("<!-- raw HTML omitted -->"),
            "{label}: unexpected omission placeholder with --markdown-allow-html"
        );
    } else {
        assert!(
            !body.contains("<span>embedded HTML</span>"),
            "{label}: raw HTML must be omitted by default"
        );
        assert!(
            body.contains("<!-- raw HTML omitted -->embedded HTML<!-- raw HTML omitted -->"),
            "{label}: expected raw HTML omission placeholder"
        );
    }
}

fn assert_site_file_listing_html(body: &str, prefix: &str, label: &str) {
    let expected_entries = [
        ("catalog/", "catalog", "fas fa-folder", "-"),
        ("docs/", "docs", "fas fa-folder", "-"),
        ("empty/", "empty", "fas fa-folder", "-"),
        ("htm/", "htm", "fas fa-folder", "-"),
        (".ordinary", ".ordinary", "fas fa-file", "18 B"),
        ("404.html", "404.html", "fas fa-code", "32 B"),
        (
            "caf%C3%A9%20&amp;%20tea+.txt",
            "café &amp; tea+.txt",
            "fas fa-code",
            "26 B",
        ),
        ("chapter.md", "chapter.md", "fab fa-markdown", "36 B"),
        ("custom.css", "custom.css", "fas fa-code", "31 B"),
        ("data.bin", "data.bin", "fas fa-file", "256 B"),
        ("Dockerfile", "Dockerfile", "fab fa-docker", "13 B"),
        ("draft.CSV", "draft.CSV", "fas fa-file", "17 B"),
        ("empty.dat", "empty.dat", "fas fa-file", "0B"),
        ("hello.txt", "hello.txt", "fas fa-code", "37 B"),
        ("INDEX.MD", "INDEX.MD", "fas fa-file", "31 B"),
        ("large.txt", "large.txt", "fas fa-code", "21 KB"),
        ("legacy.txt", "legacy.txt", "fas fa-code", "200 B"),
        ("README.md", "README.md", "fab fa-markdown", "273 B"),
        #[cfg(unix)]
        (
            "report%20%22quote%22.txt",
            "report &quot;quote&quot;.txt",
            "fas fa-code",
            "18 B",
        ),
        ("sniff", "sniff", "fas fa-file", "29 B"),
    ];
    let mut last_pos = 0;
    for (href_tail, display, icon, size) in expected_entries {
        let href = format!("href=\"{prefix}{href_tail}\"");
        let rel_pos = body[last_pos..]
            .find(&href)
            .unwrap_or_else(|| panic!("{label}: missing or out-of-order {href}"));
        let href_pos = last_pos + rel_pos;
        let li_start = body[..href_pos]
            .rfind("<li")
            .unwrap_or_else(|| panic!("{label}: missing opening <li> before {href}"));
        let li_end_rel = body[href_pos..]
            .find("</li>")
            .unwrap_or_else(|| panic!("{label}: missing closing </li> after {href}"));
        let li_end = href_pos + li_end_rel + "</li>".len();
        let li_slice = &body[li_start..li_end];
        last_pos = li_end;
        assert!(
            li_slice.contains(&format!("<i class=\"{icon}\"></i> {display}")),
            "{label}: missing icon/name for {display} in {li_slice:?}"
        );
        assert!(
            li_slice.contains(&format!("<span class=\"size\">{size}</span>")),
            "{label}: missing size {size} for {display} in {li_slice:?}"
        );
    }
    for hidden in [
        ".http-server.yaml",
        ".http-server.backup",
        "_redirects",
        "_redirections",
    ] {
        assert!(
            !body.contains(hidden),
            "{label}: hidden file {hidden:?} leaked into HTML listing"
        );
    }
}

fn assert_default_json_listing(body_bytes: &[u8], label: &str) {
    let raw = std::str::from_utf8(body_bytes).expect("JSON body should be valid UTF-8");
    assert!(
        raw.contains("\\u0026"),
        "{label}: JSON output must HTML-escape '&' as \\u0026"
    );
    let parsed: Value = serde_json::from_str(raw).expect("valid JSON listing");
    assert_eq!(parsed["current_path"], "/", "{label}: current_path");
    assert_eq!(parsed["parent_path"], "", "{label}: parent_path");
    let files = parsed["files"].as_array().expect("files array");
    let expected: &[(&str, bool, Option<i64>, &str)] = &[
        ("catalog", true, None, "/catalog/"),
        ("docs", true, None, "/docs/"),
        ("empty", true, None, "/empty/"),
        ("htm", true, None, "/htm/"),
        (".ordinary", false, Some(18), "/.ordinary"),
        ("404.html", false, Some(32), "/404.html"),
        ("café & tea+.txt", false, Some(26), "/café & tea+.txt"),
        ("chapter.md", false, Some(36), "/chapter.md"),
        ("custom.css", false, Some(31), "/custom.css"),
        ("data.bin", false, Some(256), "/data.bin"),
        ("Dockerfile", false, Some(13), "/Dockerfile"),
        ("draft.CSV", false, Some(17), "/draft.CSV"),
        ("empty.dat", false, Some(0), "/empty.dat"),
        ("hello.txt", false, Some(37), "/hello.txt"),
        ("INDEX.MD", false, Some(31), "/INDEX.MD"),
        ("large.txt", false, Some(21_120), "/large.txt"),
        ("legacy.txt", false, Some(200), "/legacy.txt"),
        ("README.md", false, Some(273), "/README.md"),
        #[cfg(unix)]
        (
            "report \"quote\".txt",
            false,
            Some(18),
            "/report \"quote\".txt",
        ),
        ("sniff", false, Some(29), "/sniff"),
    ];
    assert_eq!(files.len(), expected.len(), "{label}: entry count");
    for (entry, (name, is_dir, size_opt, path)) in files.iter().zip(expected.iter()) {
        assert_eq!(entry["name"], *name, "{label}: name");
        assert_eq!(
            entry["is_directory"], *is_dir,
            "{label}: is_directory for {name}"
        );
        assert_eq!(entry["path"], *path, "{label}: path for {name}");
        assert_eq!(
            entry["mod_time"], "2020-01-02T03:04:05Z",
            "{label}: mod_time for {name}"
        );
        let got_size = entry["size"].as_i64().expect("integer size");
        if let Some(want_size) = size_opt {
            assert_eq!(got_size, *want_size, "{label}: size for {name}");
        } else {
            assert!(got_size >= 0, "{label}: non-negative dir size for {name}");
        }
    }
}

fn assert_default_terminal_listing(body: &str, label: &str) {
    let lines: Vec<&str> = body.lines().collect();
    assert_eq!(lines[0], "Current directory: /", "{label}: header");
    assert_eq!(lines[1], "", "{label}: blank line");
    assert!(lines[2].starts_with("Type  Name"), "{label}: table header");
    assert!(lines[3].starts_with("----  ----"), "{label}: table divider");
    let rows = &lines[4..];
    let expected: &[(&str, &str, Option<&str>)] = &[
        ("DIR", "catalog", None),
        ("DIR", "docs", None),
        ("DIR", "empty", None),
        ("DIR", "htm", None),
        ("FILE", ".ordinary", Some("18")),
        ("FILE", "404.html", Some("32")),
        ("FILE", "café & tea+.txt", Some("26")),
        ("FILE", "chapter.md", Some("36")),
        ("FILE", "custom.css", Some("31")),
        ("FILE", "data.bin", Some("256")),
        ("FILE", "Dockerfile", Some("13")),
        ("FILE", "draft.CSV", Some("17")),
        ("FILE", "empty.dat", Some("0")),
        ("FILE", "hello.txt", Some("37")),
        ("FILE", "INDEX.MD", Some("31")),
        ("FILE", "large.txt", Some("21120")),
        ("FILE", "legacy.txt", Some("200")),
        ("FILE", "README.md", Some("273")),
        #[cfg(unix)]
        ("FILE", "report \"quote\".txt", Some("18")),
        ("FILE", "sniff", Some("29")),
    ];
    assert_eq!(rows.len(), expected.len(), "{label}: row count");
    for (row, (kind, name, size_opt)) in rows.iter().zip(expected.iter()) {
        assert!(row.starts_with(kind), "{label}: row {row:?} kind {kind}");
        assert!(row.contains(name), "{label}: row {row:?} name {name}");
        assert!(
            row.ends_with("2020-01-02T03:04:05Z"),
            "{label}: row {row:?} mod_time"
        );
        if let Some(want_size) = size_opt {
            assert!(
                row.contains(&format!("  {want_size}  ")),
                "{label}: row {row:?} size {want_size}"
            );
        }
    }
}

fn assert_startup_lines(stdout: &str, expected: &[&str], label: &str) {
    for line in expected {
        assert!(
            stdout.contains(line),
            "{label}: startup stdout missing {line:?}\nactual:\n{stdout}"
        );
    }
}

#[test]
fn cli_help_version_and_validation_cases() {
    let fixture = build_parity_fixture();
    let safety = build_safety_fixture();
    let long_title = format!("--title={}", "a".repeat(101));
    let long_banner = format!("--banner={}", "b".repeat(1001));
    let jwt_flag = format!("--jwt-key={JWT_KEY}");
    let sibling_css_abs = format!(
        "--custom-css-file={}",
        safety.root().join("safe-other/theme.css").display()
    );
    let bad_redirects_err = format!(
        "unable to load redirections file: redirection error on file \"{}\"",
        Path::new("bad-redirects").join("_redirections").display()
    );
    let bad_pattern_err = format!(
        "redirection error on file \"{}\"",
        Path::new("bad-pattern").join("_redirections").display()
    );

    let (code_h, out_h, err_h) = run_cli(Path::new(RUST_BIN), fixture.root(), &["--help"], &[]);
    assert_eq!(code_h, Some(0), "cli/help exit");
    assert!(err_h.is_empty(), "cli/help stderr: {err_h}");
    assert_eq!(
        sha256_hex(out_h.as_bytes()),
        "03b32949bd90d3f0509f6245c31c442006f385a79c136afece294a3e1dbb2842",
        "cli/help stdout sha256 (got {} bytes:\n{out_h})",
        out_h.len()
    );
    assert!(
        out_h.contains("--markdown-allow-html"),
        "cli/help missing --markdown-allow-html"
    );
    assert!(
        out_h.contains(
            "require and validate JWT claims \"exp\" and \"iat\" (\"nbf\" is always validated when present)"
        ),
        "cli/help missing updated JWT claims wording in --ensure-unexpired-jwt"
    );

    let (code_sh, out_sh, err_sh) = run_cli(Path::new(RUST_BIN), fixture.root(), &["-h"], &[]);
    assert_eq!(code_sh, Some(0), "cli/short-help exit");
    assert!(err_sh.is_empty(), "cli/short-help stderr: {err_sh}");
    assert_eq!(out_sh, out_h, "cli/short-help matches cli/help");

    for (name, flag) in [("cli/version", "--version"), ("cli/short-version", "-v")] {
        let (code, out, err) = run_cli(Path::new(RUST_BIN), fixture.root(), &[flag], &[]);
        assert_eq!(code, Some(0), "{name} exit");
        assert!(err.is_empty(), "{name} stderr: {err}");
        assert_eq!(
            out,
            format!("http-server version {VERSION}\n"),
            "{name} stdout"
        );
    }

    struct CliErrorCase<'a> {
        name: &'a str,
        cwd: &'a Path,
        args: &'a [&'a str],
        must_contain: &'a [&'a str],
        must_not_contain: &'a [&'a str],
    }

    let cases: &[CliErrorCase<'_>] = &[
        CliErrorCase {
            name: "cli/unknown-flag",
            cwd: fixture.root(),
            args: &["--no-such-option"],
            must_contain: &["Error: unknown flag \"--no-such-option\""],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/missing-flag-argument",
            cwd: fixture.root(),
            args: &["--title"],
            must_contain: &["Error: flag needs an argument: --title"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/invalid-integer",
            cwd: fixture.root(),
            args: &["--port=not-an-int"],
            must_contain: &["Error: invalid value for flag \"--port\": must be a whole number"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/invalid-boolean",
            cwd: fixture.root(),
            args: &["--cors=perhaps"],
            must_contain: &["Error: invalid value for flag \"--cors\": must be true or false"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/zero-port",
            cwd: fixture.root(),
            args: &["--port=0"],
            must_contain: &[
                "parameter \"port\" is invalid: required:",
                "(current value: \"0\")",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/high-port",
            cwd: fixture.root(),
            args: &["--port=65536"],
            must_contain: &[
                "parameter \"port\" is invalid:",
                "at most 65535",
                "(current value: \"65536\")",
            ],
            must_not_contain: &["must be bigger than 65535"],
        },
        CliErrorCase {
            name: "cli/bad-path",
            cwd: fixture.root(),
            args: &["--path=absent"],
            must_contain: &["the path \"absent\" given to the \"--path\" flag is not a directory"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/bad-prefix",
            cwd: fixture.root(),
            args: &["--pathprefix=missing/slashes"],
            must_contain: &[
                "parameter \"pathprefix\" is invalid: must start and end with a forward slash",
                "(current value: \"missing/slashes\")",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/invalid-title",
            cwd: fixture.root(),
            args: &[long_title.as_str()],
            must_contain: &["parameter \"title\" is invalid:", "at most 100"],
            must_not_contain: &["must be bigger than 100"],
        },
        CliErrorCase {
            name: "cli/invalid-banner",
            cwd: fixture.root(),
            args: &[long_banner.as_str()],
            must_contain: &["parameter \"banner\" is invalid:", "at most 1000"],
            must_not_contain: &["must be bigger than 1000"],
        },
        CliErrorCase {
            name: "cli/invalid-etag-size",
            cwd: fixture.root(),
            args: &["--etag-max-size=5MiB"],
            must_contain: &["unable to parse ETag max size: invalid size suffix: MIB"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/empty-etag-size",
            cwd: fixture.root(),
            args: &["--etag-max-size="],
            must_contain: &["etag max size is required: set it with --etag-max-size"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/404-code-without-file",
            cwd: fixture.root(),
            args: &["--custom-404-code=410"],
            must_contain: &["unable to set custom 404 status code if no custom page was set"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/missing-404-file",
            cwd: fixture.root(),
            args: &["--custom-404=absent"],
            must_contain: &["custom not found file \"absent\" does not exist"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/unsupported-404-code",
            cwd: fixture.root(),
            args: &["--custom-404=site/404.html", "--custom-404-code=999"],
            must_contain: &["unsupported custom not found status code: 999"],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/outside-css",
            cwd: fixture.root(),
            args: &["--path=site", "--custom-css-file=absent.css"],
            must_contain: &["unable to resolve custom-css-file \"absent.css\""],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/outside-css-parent",
            cwd: fixture.root(),
            args: &["--path=site", "--custom-css-file=../absent.css"],
            must_contain: &[
                "css file path \"../absent.css\" is outside the server's path \"site\": it must be served from the server itself",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/missing-css",
            cwd: fixture.root(),
            args: &["--path=site", "--custom-css-file=site/absent.css"],
            must_contain: &["unable to resolve custom-css-file \"site/absent.css\""],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/exclusive-auth",
            cwd: fixture.root(),
            args: &[
                jwt_flag.as_str(),
                "--username=reader",
                "--password=parity-pass",
            ],
            must_contain: &[
                "multiple errors occurred:",
                "Parameter \"username\" is invalid: cannot be used in conjunction with JWTSigningKey (current value: \"[REDACTED]\")",
                "Parameter \"password\" is invalid: cannot be used in conjunction with JWTSigningKey (current value: \"[REDACTED]\")",
                "Parameter \"jwt-key\" is invalid: cannot be used in conjunction with Username (current value: \"[REDACTED]\")",
                "Parameter \"jwt-key\" is invalid: cannot be used in conjunction with Password (current value: \"[REDACTED]\")",
            ],
            must_not_contain: &["reader", "parity-pass", JWT_KEY],
        },
        CliErrorCase {
            name: "cli/invalid-redirections",
            cwd: fixture.root(),
            args: &["--path=bad-redirects"],
            must_contain: &[
                bad_redirects_err.as_str(),
                "invalid status code on line 1: unsupported redirection status: \"unsupported\"",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "cli/multiple-validation-errors",
            cwd: fixture.root(),
            args: &["--port=0", "--pathprefix=invalid", long_title.as_str()],
            must_contain: &[
                "multiple errors occurred:",
                "Parameter \"port\" is invalid: required:",
                "Parameter \"pathprefix\" is invalid: must start and end with a forward slash",
                "Parameter \"title\" is invalid:",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "extra-cli/negative-port",
            cwd: fixture.root(),
            args: &["--port=-1"],
            must_contain: &[
                "parameter \"port\" is invalid: value must be at least 1",
                "(current value: \"-1\")",
            ],
            must_not_contain: &["must be less than 1"],
        },
        CliErrorCase {
            name: "extra-cli/sibling-css",
            cwd: safety.root(),
            args: &["-d", "safe", "--custom-css-file=safe-other/theme.css"],
            must_contain: &["unable to resolve custom-css-file \"safe-other/theme.css\""],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "extra-cli/sibling-css-abs",
            cwd: safety.root(),
            args: &["-d", "safe", sibling_css_abs.as_str()],
            must_contain: &[
                "is outside the server's path \"safe\": it must be served from the server itself",
            ],
            must_not_contain: &[],
        },
        #[cfg(unix)]
        CliErrorCase {
            name: "extra-cli/symlink-css",
            cwd: safety.root(),
            args: &["-d", "safe", "--custom-css-file=safe/link.css"],
            must_contain: &[
                "css file path \"safe/link.css\" is outside the server's path \"safe\"",
            ],
            must_not_contain: &[],
        },
        #[cfg(unix)]
        CliErrorCase {
            name: "extra-cli/symlink-css-relative",
            cwd: safety.root(),
            args: &["-d", "safe", "--custom-css-file=link.css"],
            must_contain: &[
                "css file path \"link.css\" is outside the server's path \"safe\": it must be served from the server itself",
            ],
            must_not_contain: &[],
        },
        CliErrorCase {
            name: "extra-cli/wildcard-position",
            cwd: safety.root(),
            args: &["-d", "bad-pattern"],
            must_contain: &[
                bad_pattern_err.as_str(),
                "invalid use of wildcard on line 2: \"*\" can only be used at the end of a path",
            ],
            must_not_contain: &[],
        },
    ];

    for case in cases {
        let (code, out, err) = run_cli(Path::new(RUST_BIN), case.cwd, case.args, &[]);
        assert_eq!(
            code,
            Some(1),
            "{}: expected exit 1, stderr: {err}",
            case.name
        );
        assert!(
            out.is_empty(),
            "{}: expected empty stdout, got: {out}",
            case.name
        );
        for needle in case.must_contain {
            assert!(
                err.contains(needle),
                "{}: stderr missing {needle:?}\nactual stderr:\n{err}",
                case.name
            );
        }
        for forbidden in case.must_not_contain {
            assert!(
                !err.contains(forbidden),
                "{}: stderr must not contain {forbidden:?}\nactual stderr:\n{err}",
                case.name
            );
        }
    }
}

#[test]
fn rejected_configs_fail_at_startup() {
    let fixture = build_parity_fixture();
    struct RejectedConfigCase<'a> {
        name: &'a str,
        cwd: PathBuf,
        args: &'a [&'a str],
        env_items: &'a [(&'a str, &'a str)],
        expected: &'a str,
        forbidden: &'a [&'a str],
    }

    let unknown_key_dir = TempDir::new().expect("create unknown key dir");
    write_fixture_file(
        unknown_key_dir.path(),
        ".http-server.yaml",
        b"unknown-option: super-secret-value\n",
    );
    let cases: &[RejectedConfigCase<'_>] = &[
        RejectedConfigCase {
            name: "bad-config",
            cwd: fixture.root().join("bad-config"),
            args: &[],
            env_items: &[],
            expected: "unable to parse configuration file",
            forbidden: &[],
        },
        RejectedConfigCase {
            name: "unknown-yaml-key",
            cwd: unknown_key_dir.path().to_path_buf(),
            args: &[],
            env_items: &[],
            expected: "unknown configuration key \"unknown-option\"",
            forbidden: &["super-secret-value"],
        },
        RejectedConfigCase {
            name: "basic-partial",
            cwd: fixture.root().to_path_buf(),
            args: &["-d", "site", "--username", "reader"],
            env_items: &[],
            expected: "parameter \"password\" is invalid: must be set when username is set",
            forbidden: &[],
        },
        RejectedConfigCase {
            name: "basic-password-only",
            cwd: fixture.root().to_path_buf(),
            args: &[],
            env_items: &[("HTTP_PASS", "parity-pass")],
            expected: "parameter \"username\" is invalid: must be set when password is set",
            forbidden: &["parity-pass"],
        },
        RejectedConfigCase {
            name: "bad-jwt-setting",
            cwd: fixture.root().join("bad-jwt-setting"),
            args: &[],
            env_items: &[],
            expected: "invalid value for \"ensure-unexpired-jwt\" in",
            forbidden: &["private"],
        },
        RejectedConfigCase {
            name: "bad-jwt-env",
            cwd: fixture.root().to_path_buf(),
            args: &[],
            env_items: &[("JWT_KEY", JWT_KEY), ("ENSURE_UNEXPIRED_JWT", "private")],
            expected: "invalid value for environment variable \"ENSURE_UNEXPIRED_JWT\": must be true or false (yes, no, on and off also work)",
            forbidden: &[JWT_KEY],
        },
    ];

    for case in cases {
        let (code, out, err) = run_cli(Path::new(RUST_BIN), &case.cwd, case.args, case.env_items);
        assert_eq!(
            code,
            Some(1),
            "{}: expected exit 1, stderr: {err}",
            case.name
        );
        assert!(
            out.is_empty(),
            "{}: expected empty stdout, got: {out}",
            case.name
        );
        assert!(
            err.contains(case.expected),
            "{}: stderr missing {:?}\nactual:\n{err}",
            case.name,
            case.expected
        );
        for secret in case.forbidden {
            assert!(
                !err.contains(secret),
                "{}: stderr must not leak {secret:?}\nactual:\n{err}",
                case.name
            );
        }
    }

    #[cfg(unix)]
    {
        let fifo_dir = TempDir::new().expect("create fifo config dir");
        let fifo_path = std::ffi::CString::new(
            fifo_dir
                .path()
                .join(".http-server.yaml")
                .to_str()
                .expect("utf8 fifo path"),
        )
        .expect("c string");
        // SAFETY: valid NUL-terminated path and mode for mkfifo.
        assert_eq!(unsafe { libc::mkfifo(fifo_path.as_ptr(), 0o600) }, 0);
        let (code, out, err) = run_cli(Path::new(RUST_BIN), fifo_dir.path(), &[], &[]);
        assert_eq!(code, Some(1), "fifo-config: expected exit 1, stderr: {err}");
        assert!(out.is_empty(), "fifo-config: expected empty stdout");
        assert!(
            err.contains(".http-server.yaml"),
            "fifo-config: stderr should name config file, got: {err}"
        );
    }

    // Ambient USERNAME alone without password is ignored and starts cleanly without Basic Auth.
    let ambient = start_rust(
        fixture.root(),
        &["-d", "site"],
        &[("USERNAME", "ambient-desktop-user")],
        None,
        "/_/health",
    );
    assert_hello_ok(
        &ambient.request("GET", "/hello.txt", &[]),
        "ambient-username-ignored",
    );
    let _ = ambient.stop();

    // .http-server.toml is ignored (matching Go v2.10.3) and serves the working directory.
    let toml_srv = start_rust(
        &fixture.root().join("toml-config"),
        &[],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = toml_srv.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert!(
        !r.body_str().contains("TOML configuration"),
        "toml-config should be ignored"
    );
    assert!(
        r.body_str().contains("<title>HTTP File Server</title>"),
        "toml-config should fall back to default title"
    );
    assert!(
        !r.body_str().contains("hello.txt"),
        "toml-config should serve cwd instead of ../site"
    );
    let _ = toml_srv.stop();
}

#[test]
fn default_scenario_covers_all_71_requests() {
    let fixture = build_parity_fixture();
    let server = start_rust(
        fixture.root(),
        &["-d", "site"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let assets = format!("/_/{VERSION}/assets");
    let style = format!("{assets}/style.css");
    let svg = format!("{assets}/file-server.svg");
    let font = format!("{assets}/fonts/fa-brands-400.woff2");

    // Health and basic static file responses.
    let r = server.request("GET", "/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), Some(HEALTH_ETAG));
    assert_eq!(r.header("content-length"), Some("2"));
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_eq!(r.body_str(), "OK");

    let r = server.request("HEAD", "/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-length"), Some("2"));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/hello.txt", &[]);
    assert_hello_ok(&r, "default/file");
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));

    let r = server.request("HEAD", "/hello.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("accept-ranges"), Some("bytes"));
    assert_eq!(r.header("content-length"), Some("37"));
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert_eq!(r.header("last-modified"), Some(HTTP_FILE_TIME));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/data.bin", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("application/octet-stream"));
    assert_eq!(r.header("content-length"), Some("256"));
    assert_eq!(
        r.header("etag"),
        Some("\"4916d6bdb7f78e6803698cab32d1586ea457dfc8\"")
    );
    assert_eq!(r.body, (0u8..=255).collect::<Vec<u8>>());

    let r = server.request("GET", "/empty.dat", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-length"), Some("0"));
    assert_eq!(r.header("last-modified"), Some(HTTP_FILE_TIME));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/sniff", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/html; charset=utf-8"),
        "default/sniff Content-Type"
    );
    assert_eq!(
        r.header("etag"),
        Some("\"5ace472baf469f70a9289c6df3256564fe56c967\"")
    );
    assert_eq!(r.body_str(), "<html><p>Sniff me</p></html>\n");

    let r = server.request("GET", "/legacy.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/plain; charset=ISO-8859-1")
    );
    assert_eq!(r.header("content-length"), Some("200"));
    assert_eq!(
        r.header("etag"),
        Some("\"6204784c34d8ae1c02a5f5eb88f2db6cb57309f3\"")
    );
    assert_eq!(r.body, b"caf\xe9 ".repeat(40));

    let r = server.request("GET", "/caf%C3%A9%20%26%20tea%2B.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_eq!(
        r.header("etag"),
        Some("\"823f1fcf40af6f83401dd31ee699fa3d292c7c29\"")
    );
    assert_eq!(r.body_str(), "text with an escaped path\n");

    let r = server.request("GET", "/.ordinary", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "default/ordinary-dotfile Content-Type"
    );
    assert_eq!(r.body_str(), "ordinary dot file\n");

    // Hidden file filtering (case-insensitive, including _redirections).
    for (name, target) in [
        ("default/config-filter", "/.http-server.yaml"),
        ("default/config-filter-upper", "/.HTTP-SERVER.YAML"),
        ("default/config-prefix-filter", "/.http-server.backup"),
        ("default/encoded-config-filter", "/%2Ehttp-server.yaml"),
        ("default/legacy-redirect-filter", "/_redirects"),
        ("default/current-redirect-file", "/_redirections"),
        ("default/current-redirect-upper", "/_REDIRECTIONS"),
    ] {
        let r = server.request("GET", target, &[]);
        assert_plain_404_nosniff(&r, name);
    }

    // Missing and unsupported method.
    assert_plain_404(
        &server.request("GET", "/no-such-file", &[]),
        "default/missing",
    );
    let r = server.request("HEAD", "/no-such-file", &[]);
    assert_eq!(r.status, 404);
    assert_eq!(r.header("content-length"), Some("13"));
    assert!(r.body.is_empty());

    let r = server.request("POST", "/hello.txt", &[]);
    assert_eq!(r.status, 405);
    assert_eq!(r.header("allow"), Some("GET, HEAD"));
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_eq!(r.body_str(), "405 method not allowed");

    // Directory listings (HTML, JSON, terminal, plain-list) with _redirections hidden.
    let r = server.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));
    assert!(r.body_str().contains("<title>HTTP File Server</title>"));
    assert!(
        r.body_str()
            .contains(&format!("/_/{VERSION}/assets/style.css"))
    );
    assert!(
        r.body_str()
            .contains(&format!("/_/{VERSION}/assets/gfm.css"))
    );
    assert_site_file_listing_html(r.body_str(), "/", "default/html");
    assert_site_readme_rendered(r.body_str(), false, "default/html");
    let default_html_body = r.body.clone();

    let r = server.request("HEAD", "/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/?output=json", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("application/json"));
    assert_default_json_listing(&r.body, "default/json");
    let default_json_body = r.body.clone();

    let r = server.request("GET", "/?output=terminal", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_default_terminal_listing(r.body_str(), "default/terminal");

    let r = server.request("GET", "/?output=plain-list", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/plain; charset=utf-8"));
    assert_eq!(r.body_str(), PLAIN_LIST_NO_REDIRECTS);

    let r = server.request("GET", "/catalog/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(
        r.body_str()
            .contains("<i class=\"fas fa-level-up-alt\"></i> ..")
    );
    assert!(r.body_str().contains("href=\"/catalog/Alpha.txt\""));
    assert!(r.body_str().contains("href=\"/catalog/alpine.txt\""));
    assert!(r.body_str().contains("href=\"/catalog/Beta.txt\""));
    assert!(
        r.body_str()
            .contains("href=\"/catalog/space%20&amp;%20plus+.txt\"")
    );
    assert!(r.body_str().contains("Subdirectory index"));

    let r = server.request("GET", "/catalog/?output=json", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("application/json"));
    assert_eq!(
        sha256_hex(&r.body),
        SUBDIR_JSON_SHA256,
        "default/subdir-json"
    );

    let r = server.request("GET", "/catalog/?output=terminal", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.body_str(),
        "Current directory: /catalog/\nParent directory: /\n\n\
Type  Name               Size  Modified\n\
----  ----               ----  --------\n\
FILE  Alpha.txt          6     2020-01-02T03:04:05Z\n\
FILE  alpine.txt         7     2020-01-02T03:04:05Z\n\
FILE  Beta.txt           5     2020-01-02T03:04:05Z\n\
FILE  index.markdown     21    2020-01-02T03:04:05Z\n\
FILE  space & plus+.txt  18    2020-01-02T03:04:05Z\n"
    );

    let r = server.request("GET", "/empty/", &[]);
    assert_eq!(r.status, 200);
    assert!(
        r.body_str()
            .contains("<i class=\"fas fa-level-up-alt\"></i> ..")
    );
    assert!(
        r.body_str()
            .contains("<div class=\"no-files\">Directory is empty.</div>")
    );

    let r = server.request("GET", "/empty/?output=json", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.body_str(),
        "{\"current_path\":\"/empty/\",\"parent_path\":\"/\",\"files\":[]}\n"
    );

    let r = server.request("GET", "/empty/?output=plain-list", &[]);
    assert_eq!(r.status, 200);
    assert!(r.body.is_empty());

    let r = server.request("GET", "/?output=html", &[]);
    assert_eq!(r.status, 200, "default/explicit-html-format");
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(
        r.body, default_html_body,
        "default/explicit-html-format body"
    );

    let r = server.request("GET", "/?output=HTML", &[]);
    assert_eq!(r.status, 200, "default/explicit-html-upper");
    assert_eq!(
        r.body, default_html_body,
        "default/explicit-html-upper body"
    );

    let r = server.request("GET", "/?output=other", &[]);
    assert_eq!(r.status, 400);
    assert_eq!(
        r.body_str(),
        "unsupported output format: \"other\" (supported formats: html, json, terminal, plain-list)"
    );

    let r = server.request("GET", "/?output=JSON", &[]);
    assert_eq!(r.status, 400);
    assert_eq!(
        r.body_str(),
        "unsupported output format: \"JSON\" (supported formats: html, json, terminal, plain-list)"
    );

    let r = server.request("GET", "/?output=json&output=terminal", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("application/json"));
    assert_eq!(r.body, default_json_body, "default/first-format");

    // Index files and canonical trailing-slash redirects.
    let r = server.request("GET", "/docs/?output=json", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(r.body_str(), "<p>HTML index wins.</p>\n");

    let r = server.request("GET", "/htm/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(r.body_str(), "<p>HTM fallback.</p>\n");

    let r = server.request("GET", "/docs/index.html?discard=value", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/docs/"));
    assert_eq!(
        r.body_str(),
        "<a href=\"/docs/\">Moved Permanently</a>.\n\n"
    );

    let r = server.request("HEAD", "/htm/index.htm", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/htm/"));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/catalog?discard=value", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/catalog/"));
    assert_eq!(
        r.body_str(),
        "<a href=\"/catalog/\">Moved Permanently</a>.\n\n"
    );

    // Markdown rendering defaults.
    let r = server.request("GET", "/README.md", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(!r.body_str().contains("<ul class=\"files\">"));
    assert_site_readme_rendered(r.body_str(), false, "default/readme-direct");

    let r = server.request("GET", "/catalog/index.markdown", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(!r.body_str().contains("<ul class=\"files\">"));
    assert!(r.body_str().contains("id=\"subdirectory-index\""));
    assert!(r.body_str().contains("Subdirectory index"));

    let r = server.request("GET", "/chapter.md", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/markdown; charset=utf-8")
    );
    assert_eq!(r.body_str(), "# Chapter\n\n[Link](docs/) and café.\n");

    // Embedded assets.
    let r = server.request("GET", &style, &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("cache-control"), Some("public, max-age=31536000"));
    assert_eq!(sha256_hex(&r.body), STYLE_SHA256);

    let r = server.request("HEAD", &style, &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-length"), Some("5892"));
    assert!(r.body.is_empty());

    let r = server.request("GET", &svg, &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("image/svg+xml"));
    assert_eq!(sha256_hex(&r.body), SVG_SHA256);

    let r = server.request("GET", &format!("{assets}/"), &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(r.body.len(), 413);

    let r = server.request("GET", &font, &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("font/woff2"));
    assert_eq!(sha256_hex(&r.body), FONT_SHA256);

    let r = server.request("GET", &format!("{assets}/absent.css"), &[]);
    assert_eq!(r.status, 404, "default/unknown-asset status");
    assert_eq!(
        r.body_str(),
        "404 page not found\n",
        "default/unknown-asset body"
    );

    assert_plain_404(
        &server.request("GET", "/_/old/assets/style.css", &[]),
        "default/wrong-asset-version",
    );

    // _redirections engine.
    let r = server.request("GET", "/old?discard=value", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/hello.txt"));
    assert_eq!(
        r.body_str(),
        "<a href=\"/hello.txt\">Moved Permanently</a>.\n\n"
    );

    let r = server.request("HEAD", "/old", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/hello.txt"));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/pick/example?key=sample&more=a+b&more=c", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(
        r.header("location"),
        Some("/target/example?selected=sample&more=a+b&more=c")
    );
    assert_eq!(
        r.body_str(),
        "<a href=\"/target/example?selected=sample&amp;more=a+b&amp;more=c\">Found</a>.\n\n"
    );

    assert_plain_404(
        &server.request("GET", "/pick/example", &[]),
        "default/redirect-missing-query",
    );

    let r = server.request("GET", "/wild/one/two", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/archive/one/two"));

    let r = server.request("GET", "/external", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(r.header("location"), Some("https://example.test/landing"));

    // ETags and conditional preconditions.
    let r = server.request("GET", "/hello.txt", &[("If-None-Match", HELLO_ETAG)]);
    assert_eq!(r.status, 304);
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert_eq!(r.header("last-modified"), Some(HTTP_FILE_TIME));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/hello.txt", &[("If-None-Match", "\"missing\"")]);
    assert_hello_ok(&r, "default/etag-miss");

    let weak_etag = format!("W/{HELLO_ETAG}");
    let r = server.request("GET", "/hello.txt", &[("If-None-Match", &weak_etag)]);
    assert_eq!(r.status, 304, "default/etag-weak");
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/hello.txt", &[("If-None-Match", "*")]);
    assert_eq!(r.status, 304);
    assert_eq!(r.header("last-modified"), Some(HTTP_FILE_TIME));
    assert!(r.body.is_empty());

    let r = server.request("HEAD", "/hello.txt", &[("If-None-Match", HELLO_ETAG)]);
    assert_eq!(r.status, 304, "default/etag-match-head");
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert!(r.body.is_empty());

    let r = server.request(
        "GET",
        "/hello.txt",
        &[("If-Modified-Since", HTTP_FILE_TIME)],
    );
    assert_eq!(r.status, 304);
    assert_eq!(r.header("last-modified"), Some(HTTP_FILE_TIME));
    assert!(r.body.is_empty());

    let r = server.request(
        "GET",
        "/hello.txt",
        &[("If-Unmodified-Since", "Wed, 01 Jan 2020 00:00:00 GMT")],
    );
    assert_eq!(r.status, 412);
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(r.body_str(), "412 precondition failed\n");

    let r = server.request("GET", "/hello.txt", &[("If-Match", HELLO_ETAG)]);
    assert_hello_ok(&r, "default/if-match");
    let r = server.request("GET", "/hello.txt", &[("If-Match", "\"wrong\"")]);
    assert_eq!(r.status, 412, "default/if-match-mismatch");

    // Range requests.
    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=1-4")]);
    assert_eq!(r.status, 206);
    assert_eq!(r.header("content-range"), Some("bytes 1-4/37"));
    assert_eq!(r.header("content-length"), Some("4"));
    assert_eq!(r.body_str(), "1234");
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));

    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=-4")]);
    assert_eq!(r.status, 206);
    assert_eq!(r.header("content-range"), Some("bytes 33-36/37"));
    assert_eq!(r.body_str(), "xyz\n");

    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=34-")]);
    assert_eq!(r.status, 206);
    assert_eq!(r.header("content-range"), Some("bytes 34-36/37"));
    assert_eq!(r.body_str(), "yz\n");

    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=0-2,10-12")]);
    assert_eq!(r.status, 206);
    let ct = r
        .header("content-type")
        .expect("multipart Content-Type header");
    let boundary = ct
        .strip_prefix("multipart/byteranges; boundary=")
        .expect("multipart boundary prefix");
    assert!(!boundary.is_empty());
    let normalized = r.body_str().replace(boundary, NORMALIZED_BOUNDARY);
    assert_eq!(
        normalized,
        format!(
            "--{NORMALIZED_BOUNDARY}\r\n\
Content-Type: text/plain; charset=utf-8\r\n\
Content-Range: bytes 0-2/37\r\n\r\n\
012\r\n\
--{NORMALIZED_BOUNDARY}\r\n\
Content-Type: text/plain; charset=utf-8\r\n\
Content-Range: bytes 10-12/37\r\n\r\n\
abc\r\n\
--{NORMALIZED_BOUNDARY}--\r\n"
        )
    );
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));

    let r = server.request("HEAD", "/hello.txt", &[("Range", "bytes=1-4")]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-range"), None);
    assert_eq!(r.header("content-length"), Some("37"));
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));
    assert!(r.body.is_empty());

    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=not-a-range")]);
    assert_hello_ok(&r, "default/invalid-range");

    let r = server.request("GET", "/hello.txt", &[("Range", "bytes=500-")]);
    assert_eq!(r.status, 416);
    assert_eq!(r.header("content-range"), Some("bytes */37"));
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(r.body_str(), "416 range not satisfiable\n");

    let r = server.request(
        "GET",
        "/hello.txt",
        &[("Range", "bytes=1-4"), ("If-Range", HTTP_FILE_TIME)],
    );
    assert_eq!(r.status, 206);
    assert_eq!(r.body_str(), "1234");

    let r = server.request(
        "GET",
        "/hello.txt",
        &[("Range", "bytes=1-4"), ("If-Range", HELLO_ETAG)],
    );
    assert_eq!(r.status, 206, "default/if-range-etag");
    assert_eq!(r.header("content-range"), Some("bytes 1-4/37"));
    assert_eq!(r.body_str(), "1234");

    let out = server.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "SETUP:",
            "Serving path: site",
            "ETag headers enabled for files smaller than 5M",
            "Redirections enabled from \"site/_redirections\" (found 5 redirections)",
            "Starting server...",
        ],
        "default/startup",
    );
}

#[test]
fn presentation_hide_files_disable_markdown_and_custom_404_scenarios() {
    let fixture = build_parity_fixture();
    let versioned_style = format!("/_/{VERSION}/assets/style.css");

    // presentation (includes fix #3: --markdown-before-dir without Go's template crash).
    let pres = start_rust(
        &fixture.root().join("site"),
        &[
            "--title",
            "Fixture <site>",
            "--banner",
            "Welcome **friend**. [Help](/docs/)",
            "--hide-links",
            "--disable-cache-buster",
            "--markdown-before-dir",
            "--render-all-markdown",
            "--disable-etag",
            "--disable-redirects",
            "--custom-css-file",
            "custom.css",
            "--force-download-extensions",
            ".txt,css",
            "--force-download-extensions",
            "Dockerfile,CSV",
        ],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );

    let r = pres.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), None);
    let pres_html = r.body_str();
    assert!(pres_html.contains("<title>Fixture &lt;site&gt;</title>"));
    assert!(pres_html.contains("Welcome <strong>friend</strong>. <a href=\"/docs/\">Help</a>"));
    assert!(!pres_html.contains("Github Repo"));
    assert!(!pres_html.contains("<footer>"));
    assert!(pres_html.contains("<link rel=\"stylesheet\" href=\"/_/assets/style.css\">"));
    assert!(pres_html.contains("<link rel=\"stylesheet\" href=\"/custom.css\">"));
    assert_site_file_listing_html(pres_html, "/", "presentation/html");
    assert_site_readme_rendered(pres_html, false, "presentation/html");
    let md_pos = pres_html
        .find("class=\"markdown-body\"")
        .expect("markdown card");
    let list_pos = pres_html
        .find("<ul class=\"files\">")
        .expect("file list card");
    assert!(
        md_pos < list_pos,
        "presentation/html: markdown must render before directory listing"
    );

    let r = pres.request("GET", "/chapter.md", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(r.body_str().contains("id=\"chapter\""));
    assert!(
        r.body_str()
            .contains("<a href=\"docs/\">Link</a> and café.")
    );
    assert!(
        r.body_str()
            .contains("<link rel=\"stylesheet\" href=\"/custom.css\">")
    );

    let r = pres.request("GET", "/INDEX.MD", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert!(r.body_str().contains("id=\"uppercase-markdown-extension\""));
    assert!(r.body_str().contains("Uppercase Markdown extension"));

    let r = pres.request("GET", "/custom.css", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/css; charset=utf-8"));
    assert_eq!(r.header("content-disposition"), None);
    assert_eq!(r.body_str(), "body { color: rebeccapurple; }\n");

    let r = pres.request("GET", "/_/assets/style.css", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(sha256_hex(&r.body), STYLE_SHA256);

    assert_plain_404(
        &pres.request("GET", &versioned_style, &[]),
        "presentation/old-style",
    );

    let r = pres.request("GET", "/hello.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-disposition"),
        Some("attachment; filename=\"hello.txt\"")
    );

    #[cfg(unix)]
    {
        let r = pres.request("GET", "/report%20%22quote%22.txt", &[]);
        assert_eq!(r.status, 200);
        assert_eq!(
            r.header("content-disposition"),
            Some("attachment; filename=\"report \\\"quote\\\".txt\"")
        );
    }

    let r = pres.request("GET", "/Dockerfile", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-disposition"),
        Some("attachment; filename=\"Dockerfile\"")
    );
    assert_eq!(
        r.header("content-type"),
        Some("text/x-dockerfile; charset=utf-8")
    );

    let r = pres.request("GET", "/draft.CSV", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-disposition"),
        Some("attachment; filename=\"draft.CSV\"")
    );
    assert_eq!(
        r.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "presentation/forced-case Content-Type"
    );

    let r = pres.request("GET", "/data.bin", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-disposition"), None);
    assert_eq!(r.header("etag"), None);

    let r = pres.request("GET", "/hello.txt", &[("If-None-Match", HELLO_ETAG)]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), None);

    assert_plain_404(
        &pres.request("GET", "/old", &[]),
        "presentation/server-config-disabled",
    );
    let out = pres.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "ETag headers disabled",
            "Using custom CSS file: ./custom.css",
            "Custom page title: Fixture <site>",
            "Cache busting for static assets disabled",
            "Markdown rendering before directory listing enabled",
            "All markdown file rendering enabled",
        ],
        "presentation/startup",
    );

    // hide-files.
    let hf = start_rust(
        fixture.root(),
        &["-d", "site", "--hide-files-in-markdown"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = hf.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert!(!r.body_str().contains("<ul class=\"files\">"));
    assert_site_readme_rendered(r.body_str(), false, "hide-files/readme-listing");

    let r = hf.request("GET", "/empty/", &[]);
    assert_eq!(r.status, 200);
    assert!(!r.body_str().contains("<ul class=\"files\">"));
    assert!(!r.body_str().contains("markdown-body"));

    let r = hf.request("GET", "/catalog/?output=json", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        sha256_hex(&r.body),
        SUBDIR_JSON_SHA256,
        "hide-files/json-still-lists"
    );
    let _ = hf.stop();

    // disable-markdown suppresses README rendering in listings and serves raw markdown directly.
    let dm = start_rust(
        fixture.root(),
        &["-d", "site", "--disable-markdown"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = dm.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert!(
        !r.body_str().contains("gfm.css"),
        "disable-markdown omits gfm.css"
    );
    assert!(
        !r.body_str().contains("markdown-body"),
        "disable-markdown omits inline README"
    );
    assert_site_file_listing_html(r.body_str(), "/", "disable-markdown/listing");
    let r = dm.request("GET", "/README.md", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/markdown; charset=utf-8"),
        "disable-markdown/readme-direct Content-Type"
    );
    assert!(
        r.body_str().starts_with("# Fixture & details\n"),
        "disable-markdown/readme-direct must serve raw markdown"
    );
    let r = dm.request("GET", "/chapter.md", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/markdown; charset=utf-8")
    );
    let out = dm.stop();
    assert_startup_lines(
        &out.stdout,
        &["Markdown rendering disabled"],
        "disable-markdown/startup",
    );

    // disable-listing + custom 404 code 410 skips conditional preconditions and Range.
    let dl = start_rust(
        fixture.root(),
        &[
            "-d",
            "site",
            "--disable-directory-listing",
            "--custom-404",
            "site/404.html",
            "--custom-404-code",
            "410",
        ],
        &[],
        None,
        "/_/health",
    );
    assert_plain_404(
        &dl.request("GET", "/", &[]),
        "disable-listing/readme-directory",
    );
    assert_plain_404(
        &dl.request("GET", "/catalog/?output=json", &[]),
        "disable-listing/plain-directory",
    );
    let r = dl.request("GET", "/docs/", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.body_str(), "<p>HTML index wins.</p>\n");
    let r = dl.request("GET", "/README.md", &[]);
    assert_eq!(r.status, 200);
    assert_site_readme_rendered(r.body_str(), false, "disable-listing/single-markdown");

    let r = dl.request("GET", "/missing", &[]);
    assert_eq!(r.status, 410);
    assert_eq!(r.body_str(), "<h1>Synthetic missing page</h1>\n");

    let r = dl.request("GET", "/.http-server.yaml", &[]);
    assert_eq!(r.status, 410, "custom-404 on filtered private file");
    assert_eq!(r.body_str(), "<h1>Synthetic missing page</h1>\n");

    let r = dl.request("HEAD", "/missing", &[]);
    assert_eq!(r.status, 410);
    assert_eq!(r.header("content-length"), Some("32"));
    assert!(r.body.is_empty());

    let r = dl.request("GET", "/missing", &[("Range", "bytes=0-4")]);
    assert_eq!(r.status, 410);
    assert_eq!(r.header("content-range"), None);
    assert_eq!(r.body_str(), "<h1>Synthetic missing page</h1>\n");

    for (hdr, val) in [
        ("If-Modified-Since", HTTP_FILE_TIME),
        ("If-Unmodified-Since", "Wed, 01 Jan 2020 00:00:00 GMT"),
        ("If-None-Match", "*"),
        ("If-Match", "\"never-matches\""),
    ] {
        let r = dl.request("GET", "/missing", &[(hdr, val)]);
        assert_eq!(r.status, 410, "custom-404 must ignore {hdr}");
        assert_eq!(
            r.body_str(),
            "<h1>Synthetic missing page</h1>\n",
            "custom-404 body with {hdr}"
        );
    }
    let out = dl.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            " > Directory listing disabled",
            "Using custom 404 page: site/404.html",
            "Using custom 404 status code: \"410 Gone\"",
        ],
        "disable-listing/startup",
    );
    assert!(
        !out.stdout.contains("including markdown rendering"),
        "disable-listing/startup must not falsely claim markdown is disabled"
    );

    // custom-404 with default 404 status code.
    let c404 = start_rust(
        fixture.root(),
        &["-d", "site", "--custom-404", "site/404.html"],
        &[],
        None,
        "/_/health",
    );
    let r = c404.request("GET", "/missing", &[]);
    assert_eq!(r.status, 404);
    assert_eq!(r.body_str(), "<h1>Synthetic missing page</h1>\n");
    let _ = c404.stop();
}

#[test]
fn gzip_cors_and_etag_size_scenarios() {
    let fixture = build_parity_fixture();
    let style = format!("/_/{VERSION}/assets/style.css");

    let srv = start_rust(
        fixture.root(),
        &["-d", "site", "--gzip", "--cors"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );

    let r = srv.request("GET", "/large.txt", &[GZIP]);
    assert_cors_headers(&r, "gzip/compress-text");
    assert_gzip_response_matches_sha256(
        &r,
        LARGE_TEXT_SHA256,
        "text/plain; charset=utf-8",
        "gzip/compress-text",
    );
    let large_gzip_len = r.body.len().to_string();
    let large_gzip_etag = r.header("etag").expect("gzip ETag").to_owned();

    // Fix #1: gzip only; zstd must return uncompressed identity.
    let r = srv.request("GET", "/large.txt", &[("Accept-Encoding", "zstd")]);
    assert_cors_headers(&r, "gzip/zstd-identity");
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(sha256_hex(&r.body), LARGE_TEXT_SHA256);

    let r = srv.request("GET", "/large.txt", &[("Accept-Encoding", "identity")]);
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(r.body.len(), 21_120);
    assert_eq!(sha256_hex(&r.body), LARGE_TEXT_SHA256);

    let r = srv.request("GET", "/large.txt", &[("Accept-Encoding", "gzip;q=0")]);
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(sha256_hex(&r.body), LARGE_TEXT_SHA256);

    let r = srv.request(
        "GET",
        "/large.txt",
        &[("Accept-Encoding", "br, gzip;q=0.5")],
    );
    assert_gzip_response_matches_sha256(
        &r,
        LARGE_TEXT_SHA256,
        "text/plain; charset=utf-8",
        "gzip/gzip-multiple",
    );

    let r = srv.request("GET", "/hello.txt", &[GZIP]);
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(r.body, HELLO_BODY);

    let r = srv.request("GET", "/data.bin", &[GZIP]);
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(r.body, (0u8..=255).collect::<Vec<u8>>());

    let r = srv.request("GET", "/large.txt", &[GZIP, ("Range", "bytes=0-4095")]);
    assert_eq!(r.status, 206);
    assert_eq!(r.header("content-encoding"), None);
    assert_eq!(r.header("content-range"), Some("bytes 0-4095/21120"));
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(sha256_hex(&r.body), LARGE_RANGE_SHA256);

    let r = srv.request("HEAD", "/large.txt", &[GZIP]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-encoding"), Some("gzip"));
    assert_eq!(r.header("content-length"), Some(large_gzip_len.as_str()));
    assert_eq!(r.header("etag"), Some(large_gzip_etag.as_str()));
    assert_eq!(r.header("accept-ranges"), None);
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert!(r.body.is_empty());

    let r = srv.request("GET", "/", &[GZIP]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-type"), Some("text/html; charset=utf-8"));
    assert_eq!(r.header("content-encoding"), Some("gzip"));
    assert_eq!(r.header("vary"), Some("Accept-Encoding"));
    assert_eq!(r.header("etag"), Some(sha1_etag(&r.body).as_str()));
    let plain_html = decompress_single_gzip_member(&r.body);
    let plain_uncompressed = srv.request("GET", "/", &[]);
    assert_eq!(
        plain_html, plain_uncompressed.body,
        "gzip/html matches identity GET /"
    );
    let plain_html_str = std::str::from_utf8(&plain_html).expect("valid UTF-8 HTML");
    assert_site_file_listing_html(plain_html_str, "/", "gzip/html");
    assert_site_readme_rendered(plain_html_str, false, "gzip/html");

    let r = srv.request("GET", &style, &[GZIP]);
    assert_eq!(r.header("cache-control"), Some("public, max-age=31536000"));
    assert_gzip_response_matches_sha256(&r, STYLE_SHA256, "text/css; charset=utf-8", "gzip/asset");

    // CORS ordering checks.
    let r = srv.request("GET", "/missing", &[ORIGIN]);
    assert_cors_headers(&r, "gzip/cors-error");
    assert_plain_404(&r, "gzip/cors-error");

    let r = srv.request("OPTIONS", "/hello.txt", &[ORIGIN]);
    assert_eq!(r.status, 405);
    assert_eq!(r.header("allow"), Some("GET, HEAD"));
    assert_no_cors_headers(&r, "gzip/cors-method-order");
    assert_eq!(r.body_str(), "405 method not allowed");

    let r = srv.request("GET", "/.http-server.yaml", &[ORIGIN]);
    assert_cors_headers(&r, "gzip/cors-filter-order");
    assert_plain_404_nosniff(&r, "gzip/cors-filter-order");

    let r = srv.request("GET", "/old", &[ORIGIN]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/hello.txt"));
    assert_cors_headers(&r, "gzip/cors-redirect");

    let out = srv.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "Gzip compression enabled for supported content types",
            "CORS headers enabled: adding \"Access-Control-Allow-Origin=*\" header",
        ],
        "gzip/startup",
    );

    // etag-max-size boundary.
    let etag_srv = start_rust(
        fixture.root(),
        &["-d", "site", "--etag-max-size", "37"],
        &[],
        None,
        "/_/health",
    );
    let r = etag_srv.request("GET", "/hello.txt", &[("If-None-Match", HELLO_ETAG)]);
    assert_eq!(r.status, 304);
    assert_eq!(r.header("etag"), Some(HELLO_ETAG));

    let r = etag_srv.request("GET", "/large.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), None);
    assert_eq!(r.header("content-length"), Some("21120"));
    assert_eq!(sha256_hex(&r.body), LARGE_TEXT_SHA256);

    let r = etag_srv.request("GET", "/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), Some(HEALTH_ETAG));
    let out = etag_srv.stop();
    assert_startup_lines(
        &out.stdout,
        &["ETag headers enabled for files smaller than 37"],
        "etag-size/startup",
    );
}

#[test]
fn basic_and_jwt_authentication_scenarios() {
    let fixture = build_parity_fixture();
    let svg = format!("/_/{VERSION}/assets/file-server.svg");
    let basic_good = basic_auth_header("reader", "parity-pass");
    let basic_wrong = basic_auth_header("reader", "wrong");

    let basic = start_rust(
        fixture.root(),
        &[
            "-d",
            "site",
            "--username",
            "reader",
            "--password",
            "parity-pass",
            "--pathprefix",
            "/locked/",
            "--cors",
        ],
        &[("TZ", "UTC")],
        None,
        "/locked/_/health",
    );

    let r = basic.request("GET", "/", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(r.header("location"), Some("/locked/"));
    assert_cors_headers(&r, "basic/prefix-root-redirect");

    let r = basic.request("GET", "/locked", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/locked/"));
    assert_cors_headers(&r, "basic/prefix-slash-redirect");

    let r = basic.request("GET", "/locked-outside/hello.txt", &[]);
    assert_eq!(r.status, 404);
    assert_eq!(r.body_str(), "404 page not found\n");
    assert_cors_headers(&r, "basic/prefix-starts-at-boundary");

    for (label, auth_headers) in [
        ("basic/anonymous", vec![ORIGIN]),
        ("basic/malformed-auth", vec![("Authorization", "Basic ?")]),
        (
            "basic/wrong-password",
            vec![("Authorization", basic_wrong.as_str())],
        ),
    ] {
        let r = basic.request("GET", "/locked/hello.txt", &auth_headers);
        assert_eq!(r.status, 401, "{label}");
        assert_eq!(
            r.header("www-authenticate"),
            Some("Basic realm=\"http-server\""),
            "{label}"
        );
        assert_eq!(
            r.header("cache-control"),
            Some("private, no-cache"),
            "{label}"
        );
        assert_cors_headers(&r, label);
        assert!(r.body.is_empty(), "{label}");
    }

    let r = basic.request(
        "GET",
        "/locked/hello.txt",
        &[("Authorization", basic_good.as_str())],
    );
    assert_hello_ok(&r, "basic/authenticated");
    assert_eq!(
        r.header("cache-control"),
        Some("private, no-cache"),
        "basic/authenticated"
    );
    assert_cors_headers(&r, "basic/authenticated");

    let r = basic.request(
        "HEAD",
        "/locked/hello.txt",
        &[("Authorization", basic_good.as_str())],
    );
    assert_eq!(r.status, 200);
    assert_eq!(r.header("content-length"), Some("37"));
    assert!(r.body.is_empty());

    let r = basic.request("GET", "/locked/", &[("Authorization", basic_good.as_str())]);
    assert_eq!(r.status, 200);
    assert!(r.body_str().contains("href=\"/locked/\""));
    assert_site_file_listing_html(r.body_str(), "/locked/", "basic/authenticated-listing");
    assert_site_readme_rendered(r.body_str(), false, "basic/authenticated-listing");

    let r = basic.request(
        "GET",
        "/locked/catalog/?output=json",
        &[("Authorization", basic_good.as_str())],
    );
    assert_eq!(r.status, 200);
    assert_eq!(
        sha256_hex(&r.body),
        BASIC_SUBDIR_JSON_SHA256,
        "basic/authenticated-subdir"
    );

    let r = basic.request("GET", "/locked/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("cache-control"), None, "basic/health");
    assert_eq!(r.body_str(), "OK");

    let r = basic.request("GET", &format!("/locked{svg}"), &[]);
    assert_eq!(r.status, 200, "basic/anonymous-asset");
    assert_eq!(sha256_hex(&r.body), SVG_SHA256);

    let r = basic.request("GET", "/locked/docs/index.html", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/locked/docs/"));

    let r = basic.request("GET", "/locked/.http-server.yaml", &[]);
    assert_eq!(r.status, 401, "basic/auth-before-filter");
    assert_eq!(
        r.header("www-authenticate"),
        Some("Basic realm=\"http-server\""),
        "basic/auth-before-filter"
    );
    assert_eq!(
        r.header("cache-control"),
        Some("private, no-cache"),
        "basic/auth-before-filter"
    );
    assert_cors_headers(&r, "basic/auth-before-filter");
    let r = basic.request(
        "GET",
        "/locked/.http-server.yaml",
        &[("Authorization", basic_good.as_str())],
    );
    assert_eq!(
        r.header("cache-control"),
        Some("private, no-cache"),
        "basic/authed-filter"
    );
    assert_cors_headers(&r, "basic/authed-filter");
    assert_plain_404_nosniff(&r, "basic/authed-filter");

    let r = basic.request("GET", "/old", &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/hello.txt"));
    assert_cors_headers(&r, "basic/redirect-then-auth");
    let out = basic.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "Path prefix: /locked/",
            "Basic authentication enabled with username: reader",
        ],
        "basic/startup",
    );

    // Legacy HTTP_USER / HTTP_PASS + FILE_SERVER_PORT.
    let legacy = start_rust(
        fixture.root(),
        &["-d", "site"],
        &[("HTTP_USER", "reader"), ("HTTP_PASS", "parity-pass")],
        Some("FILE_SERVER_PORT"),
        "/_/health",
    );
    let r = legacy.request("GET", "/hello.txt", &[]);
    assert_eq!(r.status, 401);
    assert_eq!(
        r.header("www-authenticate"),
        Some("Basic realm=\"http-server\"")
    );
    let r = legacy.request(
        "GET",
        "/hello.txt",
        &[("Authorization", basic_good.as_str())],
    );
    assert_hello_ok(&r, "basic-legacy-env/authenticated");
    let _ = legacy.stop();

    // JWT HS256 (includes fix #10: Cache-Control: private, no-store except /_/health).
    let good = good_token();
    let bearer_good = format!("Bearer {good}");
    let wrong_sig = format!(
        "Bearer {}",
        sign_jwt("another fixture key", "HS256", &serde_json::json!({}))
    );
    let hs384 = format!(
        "Bearer {}",
        sign_jwt(JWT_KEY, "HS384", &serde_json::json!({}))
    );
    let expired = format!(
        "Bearer {}",
        sign_jwt(JWT_KEY, "HS256", &serde_json::json!({ "exp": FILE_TIME }))
    );
    let future_nbf = format!(
        "Bearer {}",
        sign_jwt(
            JWT_KEY,
            "HS256",
            &serde_json::json!({ "nbf": FAR_FUTURE_EXP })
        )
    );
    let query_good = format!("/hello.txt?token={good}");

    let jwt_srv = start_rust(
        fixture.root(),
        &["-d", "site", "--jwt-key", JWT_KEY],
        &[],
        None,
        "/_/health",
    );
    assert_jwt_unauthorized(&jwt_srv.request("GET", "/hello.txt", &[]), "jwt/anonymous");
    assert_jwt_unauthorized(
        &jwt_srv.request("GET", "/hello.txt", &[("Authorization", "Bearer broken")]),
        "jwt/malformed",
    );

    let r = jwt_srv.request(
        "GET",
        "/hello.txt",
        &[("Authorization", bearer_good.as_str())],
    );
    assert_hello_ok(&r, "jwt/signed");
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    let r = jwt_srv.request("GET", "/hello.txt", &[("Authorization", good.as_str())]);
    assert_hello_ok(&r, "jwt/raw-authorization");
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    let r = jwt_srv.request("GET", &query_good, &[]);
    assert_hello_ok(&r, "jwt/query-token");
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    assert_jwt_unauthorized(
        &jwt_srv.request("GET", &query_good, &[("Authorization", "Bearer broken")]),
        "jwt/header-precedence",
    );
    assert_jwt_unauthorized(
        &jwt_srv.request(
            "GET",
            "/hello.txt",
            &[("Authorization", wrong_sig.as_str())],
        ),
        "jwt/wrong-signature",
    );
    assert_jwt_unauthorized(
        &jwt_srv.request("GET", "/hello.txt", &[("Authorization", hs384.as_str())]),
        "jwt/different-algorithm",
    );
    assert_jwt_unauthorized(
        &jwt_srv.request("GET", "/hello.txt", &[("Authorization", expired.as_str())]),
        "jwt/expired",
    );
    assert_jwt_unauthorized(
        &jwt_srv.request(
            "GET",
            "/hello.txt",
            &[("Authorization", future_nbf.as_str())],
        ),
        "jwt/future-not-before",
    );

    let r = jwt_srv.request("GET", "/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("cache-control"),
        None,
        "jwt/health must not set no-store"
    );
    let out = jwt_srv.stop();
    assert_startup_lines(
        &out.stdout,
        &["JWT authentication enabled with given key"],
        "jwt/startup",
    );
    assert!(
        !out.stdout.contains(&good) && !out.stderr.contains(&good),
        "JWT query token must be redacted from logs"
    );

    // Timed JWT via env vars and via CLI flag.
    let timed = timed_token();
    let bearer_timed = format!("Bearer {timed}");
    let missing_iat = format!(
        "Bearer {}",
        sign_jwt(
            JWT_KEY,
            "HS256",
            &serde_json::json!({ "exp": FAR_FUTURE_EXP })
        )
    );
    let future_iat = format!(
        "Bearer {}",
        sign_jwt(
            JWT_KEY,
            "HS256",
            &serde_json::json!({ "iat": FAR_FUTURE_EXP, "exp": FAR_FUTURE_EXP })
        )
    );
    let invalid_exp = format!(
        "Bearer {}",
        sign_jwt(
            JWT_KEY,
            "HS256",
            &serde_json::json!({ "iat": FILE_TIME, "exp": "never" })
        )
    );

    let run_timed_checks = |srv: &SpawnedServer, label: &str| {
        let r = srv.request(
            "GET",
            "/hello.txt",
            &[("Authorization", bearer_timed.as_str())],
        );
        assert_hello_ok(&r, &format!("{label}/valid"));
        assert_eq!(r.header("cache-control"), Some("private, no-store"));

        assert_jwt_unauthorized(
            &srv.request(
                "GET",
                "/hello.txt",
                &[("Authorization", bearer_good.as_str())],
            ),
            &format!("{label}/missing-times"),
        );
        assert_jwt_unauthorized(
            &srv.request(
                "GET",
                "/hello.txt",
                &[("Authorization", missing_iat.as_str())],
            ),
            &format!("{label}/missing-issued-at"),
        );
        assert_jwt_unauthorized(
            &srv.request(
                "GET",
                "/hello.txt",
                &[("Authorization", future_iat.as_str())],
            ),
            &format!("{label}/future-issued-at"),
        );
        assert_jwt_unauthorized(
            &srv.request(
                "GET",
                "/hello.txt",
                &[("Authorization", invalid_exp.as_str())],
            ),
            &format!("{label}/invalid-expiration"),
        );
    };

    let timed_env = start_rust(
        fixture.root(),
        &["-d", "site"],
        &[
            ("FILE_SERVER_JWT_KEY", JWT_KEY),
            ("ENSURE_UNEXPIRED_JWT", "true"),
        ],
        None,
        "/_/health",
    );
    run_timed_checks(&timed_env, "timed-jwt");
    let out = timed_env.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "JWT authentication enabled with given key",
            "JWT claims \"exp\" and \"iat\" are required and will be validated (\"nbf\" is always validated when present)",
        ],
        "timed-jwt/startup",
    );

    let timed_flag = start_rust(
        fixture.root(),
        &["-d", "site", "--jwt-key", JWT_KEY, "--ensure-unexpired-jwt"],
        &[],
        None,
        "/_/health",
    );
    run_timed_checks(&timed_flag, "timed-jwt-flag");

    let r = timed_flag.request("GET", "/_/health", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("cache-control"), None);

    let r = timed_flag.request("GET", &format!("/catalog?token={timed}"), &[]);
    assert_eq!(r.status, 301);
    assert_eq!(r.header("location"), Some("/catalog/"));
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    let r = timed_flag.request(
        "GET",
        "/no-such-file",
        &[("Authorization", bearer_timed.as_str())],
    );
    assert_plain_404(&r, "timed-jwt-flag/missing");
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    let r = timed_flag.request(
        "GET",
        "/hello.txt",
        &[
            ("Authorization", bearer_timed.as_str()),
            ("Range", "bytes=1-4"),
        ],
    );
    assert_eq!(r.status, 206);
    assert_eq!(r.body_str(), "1234");
    assert_eq!(r.header("cache-control"), Some("private, no-store"));

    let out = timed_flag.stop();
    assert!(
        !out.stdout.contains(&timed) && !out.stderr.contains(&timed),
        "timed JWT query token must be redacted from logs"
    );
}

#[test]
fn config_env_flag_precedence_and_default_path_scenarios() {
    let fixture = build_parity_fixture();

    // YAML config with list force-download-extensions (fix #8).
    let cfg = start_rust(
        &fixture.root().join("config"),
        &[],
        &[("TZ", "UTC")],
        Some("PORT"),
        "/from-config/_/health",
    );
    let r = cfg.request("GET", "/", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(r.header("location"), Some("/from-config/"));
    assert_cors_headers(&r, "config/path-from-config");

    let r = cfg.request("GET", "/from-config/", &[]);
    assert_eq!(r.status, 200);
    assert!(r.body_str().contains("<title>From config</title>"));
    assert_site_file_listing_html(r.body_str(), "/from-config/", "config/title-from-config");
    assert_site_readme_rendered(r.body_str(), false, "config/title-from-config");

    let r = cfg.request("GET", "/from-config/hello.txt", &[ORIGIN]);
    assert_hello_ok(&r, "config/cors-and-download-from-config");
    assert_cors_headers(&r, "config/cors-and-download-from-config");
    assert_eq!(
        r.header("content-disposition"),
        Some("attachment; filename=\"hello.txt\""),
        "YAML list force-download-extensions must apply"
    );
    let _ = cfg.stop();

    // Env overrides config; unprefixed beats prefixed.
    let env_srv = start_rust(
        &fixture.root().join("config"),
        &[],
        &[
            ("TZ", "UTC"),
            ("FILE_SERVER_PATH", "../alternate"),
            ("FILE_SERVER_PATH_PREFIX", "/from-env/"),
            ("FILE_SERVER_TITLE", "Prefixed title"),
            ("TITLE", "Unprefixed title"),
            ("FILE_SERVER_PAGE_TITLE", "Title alias"),
            ("FILE_SERVER_CORS", "true"),
            ("CORS", "false"),
            ("FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS", "txt,Dockerfile"),
        ],
        Some("FILE_SERVER_PORT"),
        "/from-env/_/health",
    );
    let r = env_srv.request("GET", "/", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(r.header("location"), Some("/from-env/"));

    let r = env_srv.request("GET", "/from-env/", &[]);
    assert_eq!(r.status, 200);
    assert!(r.body_str().contains("<title>Unprefixed title</title>"));
    assert!(r.body_str().contains("href=\"/from-env/hello.txt\""));
    assert!(r.body_str().contains("<span class=\"size\">36 B</span>"));

    let r = env_srv.request("GET", "/from-env/hello.txt", &[ORIGIN]);
    assert_eq!(r.status, 200);
    assert_no_cors_headers(&r, "env/unprefixed-cors-wins");
    assert_eq!(
        r.header("content-disposition"),
        Some("attachment; filename=\"hello.txt\"")
    );
    assert_eq!(r.body_str(), "file from environment-selected root\n");
    let _ = env_srv.stop();

    // Flags beat env and config.
    let flag_srv = start_rust(
        &fixture.root().join("config"),
        &[
            "-d",
            "../site",
            "--pathprefix",
            "/from-flag/",
            "--title",
            "Flag title",
            "--cors=false",
        ],
        &[
            ("TZ", "UTC"),
            ("FILE_SERVER_PATH", "absent"),
            ("FILE_SERVER_PAGE_TITLE", "Alias title"),
            ("FILE_SERVER_PATH_PREFIX", "/from-env/"),
            ("CORS", "true"),
            ("PORT", "0"),
        ],
        None,
        "/from-flag/_/health",
    );
    let r = flag_srv.request("GET", "/", &[]);
    assert_eq!(r.status, 302);
    assert_eq!(r.header("location"), Some("/from-flag/"));

    let r = flag_srv.request("GET", "/from-flag/", &[]);
    assert_eq!(r.status, 200);
    assert!(r.body_str().contains("<title>Flag title</title>"));
    assert_site_file_listing_html(
        r.body_str(),
        "/from-flag/",
        "flag-precedence/title-flag-wins",
    );
    assert_site_readme_rendered(r.body_str(), false, "flag-precedence/title-flag-wins");

    let r = flag_srv.request("GET", "/from-flag/hello.txt", &[ORIGIN]);
    assert_hello_ok(&r, "flag-precedence/boolean-flag-wins");
    assert_no_cors_headers(&r, "flag-precedence/boolean-flag-wins");
    let _ = flag_srv.stop();

    // Title alias env beats config.
    let alias_srv = start_rust(
        &fixture.root().join("config"),
        &[],
        &[("TZ", "UTC"), ("FILE_SERVER_PAGE_TITLE", "Alias title")],
        None,
        "/from-config/_/health",
    );
    let r = alias_srv.request("GET", "/from-config/", &[]);
    assert_eq!(r.status, 200);
    assert!(r.body_str().contains("<title>Alias title</title>"));
    assert_site_file_listing_html(
        r.body_str(),
        "/from-config/",
        "alias-title/title-alias-wins-over-config",
    );
    assert_site_readme_rendered(
        r.body_str(),
        false,
        "alias-title/title-alias-wins-over-config",
    );
    let _ = alias_srv.stop();

    // Default path uses cwd.
    let def_srv = start_rust(&fixture.root().join("site"), &[], &[], None, "/_/health");
    let r = def_srv.request("GET", "/hello.txt", &[]);
    assert_hello_ok(&r, "default-path/working-directory");
    let out = def_srv.stop();
    assert_startup_lines(
        &out.stdout,
        &[
            "Serving path: ./",
            "Redirections enabled from \"_redirections\" (found 5 redirections)",
        ],
        "default-path/startup",
    );
}

#[test]
fn safety_redirects_streaming_and_intentional_fixes() {
    let safety = build_safety_fixture();
    let srv = start_rust(
        safety.root(),
        &["-d", "safe", "--gzip", "--etag-max-size", "37"],
        &[],
        None,
        "/_/health",
    );

    assert_plain_404_nosniff(
        &srv.request("GET", "/%5Fredirections", &[]),
        "safety/encoded-rules",
    );
    let r = srv.request("HEAD", "/_redirections", &[]);
    assert_eq!(r.status, 404);
    assert_eq!(r.header("x-content-type-options"), Some("nosniff"));
    assert!(r.body.is_empty());

    #[cfg(unix)]
    {
        assert_plain_404(&srv.request("GET", "/rules", &[]), "safety/via-link");
        assert_plain_404(&srv.request("GET", "/link.css", &[]), "safety/outside");
    }
    assert_plain_404_nosniff(
        &srv.request("GET", "/%2E%2E/safe-other/theme.css", &[]),
        "safety/parent",
    );
    assert_plain_404_nosniff(
        &srv.request("GET", "/./safe-other/theme.css", &[]),
        "safety/dot-segment",
    );

    assert_plain_404(
        &srv.request("GET", "/jump?next=%zz", &[]),
        "safety/malformed-query",
    );

    for (name, target, expected_location) in [
        ("safety/normal", "/jump?next=local", "/local"),
        (
            "safety/empty-authority",
            "/jump?next=%2Fexample.test",
            "/example.test",
        ),
        (
            "safety/backslash",
            "/jump?next=%5Cexample.test",
            "/%5Cexample.test",
        ),
        ("safety/line-break", "/jump?next=a%0D%0Ab", "/a%0D%0Ab"),
    ] {
        let r = srv.request("GET", target, &[]);
        assert_eq!(r.status, 302, "{name}");
        assert_eq!(r.header("location"), Some(expected_location), "{name}");
    }

    // Without JWT enabled, redirect forwards query params while logs still redact token values.
    let r = srv.request(
        "GET",
        "/carry?token=first-secret&%74oken=next-secret&q=1",
        &[],
    );
    assert_eq!(r.status, 302, "safety/logs");
    assert_eq!(
        r.header("location"),
        Some("/target?token=first-secret&token=next-secret&q=1"),
        "safety/logs"
    );

    // Large file streaming above etag-max-size.
    let expected_stream = stream_file_bytes();
    let r = srv.request("GET", "/stream.txt", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(r.header("etag"), None);
    assert_eq!(r.body.len(), expected_stream.len());
    assert_eq!(sha256_hex(&r.body), sha256_hex(&expected_stream));

    let out = srv.stop();
    for secret in ["first-secret", "next-secret"] {
        assert!(
            !out.stdout.contains(secret) && !out.stderr.contains(secret),
            "redirect log leaked {secret:?}"
        );
    }

    // With JWT enabled, same-site redirects preserve token query params while setting no-store,
    // and logs still redact token values.
    let jwt_redir = start_rust(
        safety.root(),
        &["-d", "safe", "--jwt-key", JWT_KEY],
        &[],
        None,
        "/_/health",
    );
    let r = jwt_redir.request(
        "GET",
        "/carry?token=jwt-secret-1&%74oken=jwt-secret-2&q=1",
        &[],
    );
    assert_eq!(
        r.status, 302,
        "jwt same-site redirect preserves token params"
    );
    assert_eq!(
        r.header("location"),
        Some("/target?token=jwt-secret-1&token=jwt-secret-2&q=1")
    );
    assert_eq!(r.header("cache-control"), Some("no-store"));
    let jwt_out = jwt_redir.stop();
    for secret in ["jwt-secret-1", "jwt-secret-2"] {
        assert!(
            !jwt_out.stdout.contains(secret) && !jwt_out.stderr.contains(secret),
            "JWT redirect log leaked {secret:?}"
        );
    }

    // With JWT enabled, off-site redirects withhold tokens while same-site redirects preserve them,
    // and both emit Cache-Control: no-store without leaking the token into logs.
    let token_dir = TempDir::new().expect("create token redirect temp dir");
    write_fixture_file(
        token_dir.path(),
        "_redirections",
        b"/tok?token=:t /dest/:t temporary\n/ext?! https://example.com/cb temporary\n",
    );
    let tok = good_token();
    let tok_srv = start_rust(
        token_dir.path(),
        &["-d", ".", "--jwt-key", JWT_KEY],
        &[],
        None,
        "/_/health",
    );
    let same_site = tok_srv.request("GET", &format!("/tok?token={tok}"), &[]);
    assert_eq!(same_site.status, 302, "same-site token redirect");
    assert_eq!(
        same_site.header("location"),
        Some(format!("/dest/{tok}").as_str())
    );
    assert_eq!(same_site.header("cache-control"), Some("no-store"));

    let off_site = tok_srv.request("GET", &format!("/ext?token={tok}&keep=1"), &[]);
    assert_eq!(off_site.status, 302, "off-site token redirect");
    assert_eq!(
        off_site.header("location"),
        Some("https://example.com/cb?keep=1")
    );
    assert_eq!(off_site.header("cache-control"), Some("no-store"));

    let tok_out = tok_srv.stop();
    assert!(
        !tok_out.stdout.contains(&tok) && !tok_out.stderr.contains(&tok),
        "token redirect log leaked raw JWT"
    );

    // Fixes #4 and #5: Markdown image title does not panic; admonition types are HTML-escaped.
    let md_dir = TempDir::new().expect("create markdown temp dir");
    write_fixture_file(
        md_dir.path(),
        "README.md",
        b"![Alt text](img.png \"Image title\")\n\n> [!<script>alert(1)</script>]\n> Body\n",
    );
    let md_srv = start_rust(md_dir.path(), &["-d", "."], &[], None, "/_/health");
    let r = md_srv.request("GET", "/README.md", &[]);
    assert_eq!(r.status, 200);
    let body = r.body_str();
    assert!(
        body.contains("title=\"Image title\""),
        "markdown image title missing: {body}"
    );
    assert!(
        !body.contains("<script>alert(1)</script>"),
        "admonition type was not HTML-escaped: {body}"
    );
    let _ = md_srv.stop();

    // Fix #2 (hardlink to hidden file) and fix #8 (FIFO rejection without blocking).
    #[cfg(unix)]
    {
        let sec_dir = TempDir::new().expect("create security temp dir");
        write_fixture_file(sec_dir.path(), ".http-server.yaml", b"title: secret\n");
        fs::hard_link(
            sec_dir.path().join(".http-server.yaml"),
            sec_dir.path().join("public-link.txt"),
        )
        .expect("create hardlink to hidden config");
        let fifo_path = std::ffi::CString::new(
            sec_dir
                .path()
                .join("named.pipe")
                .to_str()
                .expect("utf8 path"),
        )
        .expect("c string");
        // SAFETY: valid NUL-terminated path and mode for mkfifo.
        let rc = unsafe { libc::mkfifo(fifo_path.as_ptr(), 0o600) };
        assert_eq!(rc, 0, "mkfifo failed");

        let sec_srv = start_rust(sec_dir.path(), &["-d", "."], &[], None, "/_/health");
        assert_plain_404(
            &sec_srv.request("GET", "/public-link.txt", &[]),
            "hardlink to hidden config",
        );
        let r = sec_srv.request("GET", "/named.pipe", &[]);
        assert_eq!(r.status, 500, "FIFO must be rejected without blocking");
        assert_eq!(r.body_str(), "internal server error\n");
        let _ = sec_srv.stop();
    }
}

#[test]
fn markdown_allow_html_blocks_by_default_and_preserves_when_enabled() {
    let dir = TempDir::new().expect("create markdown safety dir");
    write_fixture_file(
        dir.path(),
        "README.md",
        b"# Safety\n\n\
          Inline <span>raw HTML</span> and [js](javascript:alert(1)) \
          and [vb](vbscript:msgbox(1)) and [data](data:text/html,<script>1</script>) \
          and ![img](data:image/png;base64,AA==).\n\n\
          <script>alert(2)</script>\n",
    );

    let safe_srv = start_rust(dir.path(), &["-d", "."], &[], None, "/_/health");
    for path in ["/", "/README.md"] {
        let r = safe_srv.request("GET", path, &[]);
        assert_eq!(r.status, 200, "safe markdown {path}");
        let body = r.body_str();
        assert!(
            body.contains("<!-- raw HTML omitted -->"),
            "safe {path}: missing raw HTML placeholder: {body}"
        );
        assert!(
            !body.contains("<span>raw HTML</span>") && !body.contains("<script>alert(2)</script>"),
            "safe {path}: raw HTML leaked: {body}"
        );
        assert!(
            !body.contains("javascript:") && !body.contains("vbscript:"),
            "safe {path}: dangerous link scheme leaked: {body}"
        );
        assert!(
            !body.contains("data:text/html"),
            "safe {path}: non-image data URL leaked: {body}"
        );
        assert!(
            body.contains("src=\"data:image/png;base64,AA==\""),
            "safe {path}: image data URL should be preserved: {body}"
        );
    }
    let _ = safe_srv.stop();

    let allow_srv = start_rust(
        dir.path(),
        &["-d", ".", "--markdown-allow-html"],
        &[],
        None,
        "/_/health",
    );
    for path in ["/", "/README.md"] {
        let r = allow_srv.request("GET", path, &[]);
        assert_eq!(r.status, 200, "allow-html markdown {path}");
        let body = r.body_str();
        assert!(
            body.contains("<span>raw HTML</span>"),
            "allow-html {path}: inline HTML must be preserved: {body}"
        );
        assert!(
            body.contains("<script>alert(2)</script>"),
            "allow-html {path}: block HTML must be preserved: {body}"
        );
        assert!(
            body.contains("href=\"javascript:alert(1)\""),
            "allow-html {path}: javascript link must be preserved: {body}"
        );
        assert!(
            !body.contains("<!-- raw HTML omitted -->"),
            "allow-html {path}: unexpected omission placeholder: {body}"
        );
    }
    let _ = allow_srv.stop();

    // Parity fixture with --markdown-allow-html preserves README embedded span.
    let fixture = build_parity_fixture();
    let allow_fixture = start_rust(
        fixture.root(),
        &["-d", "site", "--markdown-allow-html"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = allow_fixture.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert_site_readme_rendered(r.body_str(), true, "allow-html fixture root");
    let _ = allow_fixture.stop();
}

#[test]
fn head_health_returns_etag_matching_get() {
    let dir = TempDir::new().expect("create temp dir");
    let srv = start_rust(dir.path(), &["-d", "."], &[], None, "/_/health");
    let get = srv.request("GET", "/_/health", &[]);
    assert_eq!(get.status, 200);
    assert_eq!(get.header("etag"), Some(HEALTH_ETAG));

    let head = srv.request("HEAD", "/_/health", &[]);
    assert_eq!(head.status, 200);
    assert_eq!(head.header("content-length"), Some("2"));
    assert_eq!(
        head.header("etag"),
        Some(HEALTH_ETAG),
        "HEAD /_/health must return the same ETag as GET /_/health"
    );
    assert!(head.body.is_empty());
    let _ = srv.stop();
}

#[test]
fn empty_file_unknown_extension_sets_content_type() {
    let fixture = build_parity_fixture();
    let srv = start_rust(
        fixture.root(),
        &["-d", "site"],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = srv.request("GET", "/empty.dat", &[]);
    assert_eq!(r.status, 200);
    assert_eq!(
        r.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "GET /empty.dat should fall back to sniffed text/plain; charset=utf-8 matching Go v2.10.3"
    );
    assert_eq!(r.header("content-length"), Some("0"));
    assert!(r.body.is_empty());
    let _ = srv.stop();
}

#[test]
fn json_config_file_loads_settings() {
    let fixture = build_parity_fixture();
    let json_srv = start_rust(
        &fixture.root().join("json-config"),
        &[],
        &[("TZ", "UTC")],
        None,
        "/_/health",
    );
    let r = json_srv.request("GET", "/", &[]);
    assert_eq!(r.status, 200);
    assert!(
        r.body_str().contains("<title>JSON configuration</title>"),
        "json-config/.http-server.json should configure page title matching Go v2.10.3"
    );
    assert_site_file_listing_html(r.body_str(), "/", "json-config/listing");
    let _ = json_srv.stop();
}

#[test]
fn redirect_query_ignores_semicolon_parameter() {
    let safety = build_safety_fixture();
    let srv = start_rust(
        safety.root(),
        &["-d", "safe", "--gzip", "--etag-max-size", "37"],
        &[],
        None,
        "/_/health",
    );
    assert_plain_404(
        &srv.request("GET", "/jump?next=one;two", &[]),
        "safety/no-capture",
    );
    let _ = srv.stop();
}

#[test]
fn live_differential_against_go_reference() {
    let Some(go_ref) = std::env::var_os("HTTP_SERVER_GO_REF") else {
        eprintln!("skipping live_differential_against_go_reference: HTTP_SERVER_GO_REF is unset");
        return;
    };
    let go_bin = PathBuf::from(go_ref);
    assert!(
        go_bin.is_file(),
        "HTTP_SERVER_GO_REF does not point to a file: {}",
        go_bin.display()
    );

    let fixture_rs = build_parity_fixture();
    let fixture_go = build_parity_fixture();
    let env_utc = [("TZ", "UTC")];

    type DiffRequest<'a> = (&'a str, &'a str, &'a [(&'a str, &'a str)]);

    struct DiffCase<'a> {
        name: &'a str,
        cwd_rel: &'a str,
        flags: &'a [&'a str],
        health: &'a str,
        requests: &'a [DiffRequest<'a>],
    }

    let basic_auth = basic_auth_header("reader", "parity-pass");
    let basic_auth_hdr = [("Authorization", basic_auth.as_str())];

    let cases: &[DiffCase<'_>] = &[
        DiffCase {
            name: "default",
            cwd_rel: ".",
            flags: &["-d", "site"],
            health: "/_/health",
            requests: &[
                ("GET", "/_/health", &[]),
                ("GET", "/hello.txt", &[]),
                ("GET", "/data.bin", &[]),
                ("GET", "/legacy.txt", &[]),
                ("GET", "/caf%C3%A9%20%26%20tea%2B.txt", &[]),
                ("GET", "/.http-server.yaml", &[]),
                ("GET", "/_redirects", &[]),
                ("GET", "/no-such-file", &[]),
                ("POST", "/hello.txt", &[]),
                ("GET", "/catalog/?output=json", &[]),
                ("GET", "/catalog/?output=terminal", &[]),
                ("GET", "/empty/?output=json", &[]),
                ("GET", "/docs/?output=json", &[]),
                ("GET", "/htm/", &[]),
                ("GET", "/docs/index.html?discard=value", &[]),
                ("GET", "/catalog?discard=value", &[]),
                ("GET", "/chapter.md", &[]),
                ("GET", "/old?discard=value", &[]),
                ("GET", "/pick/example?key=sample&more=a+b&more=c", &[]),
                ("GET", "/wild/one/two", &[]),
                ("GET", "/external", &[]),
                ("GET", "/hello.txt", &[("Range", "bytes=1-4")]),
                ("GET", "/hello.txt", &[("Range", "bytes=-4")]),
                ("GET", "/hello.txt", &[("Range", "bytes=34-")]),
                (
                    "GET",
                    "/hello.txt",
                    &[("If-Modified-Since", HTTP_FILE_TIME)],
                ),
            ],
        },
        DiffCase {
            name: "gzip-cors",
            cwd_rel: ".",
            flags: &["-d", "site", "--gzip", "--cors"],
            health: "/_/health",
            requests: &[
                ("GET", "/large.txt", &[GZIP]),
                ("GET", "/large.txt", &[("Accept-Encoding", "identity")]),
                ("GET", "/large.txt", &[GZIP, ("Range", "bytes=0-4095")]),
                ("GET", "/missing", &[ORIGIN]),
                ("OPTIONS", "/hello.txt", &[ORIGIN]),
                ("GET", "/old", &[ORIGIN]),
            ],
        },
        DiffCase {
            name: "basic",
            cwd_rel: ".",
            flags: &[
                "-d",
                "site",
                "--username",
                "reader",
                "--password",
                "parity-pass",
                "--pathprefix",
                "/locked/",
                "--cors",
            ],
            health: "/locked/_/health",
            requests: &[
                ("GET", "/", &[]),
                ("GET", "/locked", &[]),
                ("GET", "/locked-outside/hello.txt", &[]),
                ("GET", "/locked/hello.txt", &[]),
                ("GET", "/locked/hello.txt", &basic_auth_hdr),
                ("GET", "/locked/_/health", &[]),
                ("GET", "/old", &[]),
            ],
        },
    ];

    let compared_headers: BTreeSet<&str> = [
        "content-type",
        "content-encoding",
        "vary",
        "location",
        "content-range",
        "accept-ranges",
        "www-authenticate",
        "content-disposition",
        "access-control-allow-origin",
        "access-control-allow-methods",
        "access-control-allow-headers",
        "last-modified",
    ]
    .into_iter()
    .collect();

    for case in cases {
        let rs_srv = SpawnedServer::start(
            Path::new(RUST_BIN),
            &fixture_rs.root().join(case.cwd_rel),
            &args_vec(case.flags),
            &env_vec(&env_utc),
            None,
            case.health,
        );
        let go_srv = SpawnedServer::start(
            &go_bin,
            &fixture_go.root().join(case.cwd_rel),
            &args_vec(case.flags),
            &env_vec(&env_utc),
            None,
            case.health,
        );

        for (method, target, headers) in case.requests {
            let rs = rs_srv.request(method, target, headers);
            let go = go_srv.request(method, target, headers);
            assert_eq!(
                rs.status, go.status,
                "diff {}/{method} {target}: status mismatch",
                case.name
            );

            let rs_hdrs: BTreeMap<&str, Vec<&str>> = compared_headers
                .iter()
                .map(|h| (*h, rs.header_values(h)))
                .filter(|(_, vals)| !vals.is_empty())
                .collect();
            let go_hdrs: BTreeMap<&str, Vec<&str>> = compared_headers
                .iter()
                .map(|h| (*h, go.header_values(h)))
                .filter(|(_, vals)| !vals.is_empty())
                .collect();
            assert_eq!(
                rs_hdrs, go_hdrs,
                "diff {}/{method} {target} (req headers: {headers:?}): headers mismatch",
                case.name
            );

            let rs_body = if rs.header("content-encoding") == Some("gzip") {
                decompress_single_gzip_member(&rs.body)
            } else {
                rs.body.clone()
            };
            let go_body = if go.header("content-encoding") == Some("gzip") {
                decompress_single_gzip_member(&go.body)
            } else {
                go.body.clone()
            };

            assert_eq!(
                rs_body,
                go_body,
                "diff {}/{method} {target}: body mismatch\nrs: {:?}\ngo: {:?}",
                case.name,
                String::from_utf8_lossy(&rs_body),
                String::from_utf8_lossy(&go_body),
            );
        }

        let _ = rs_srv.stop();
        let _ = go_srv.stop();
    }
}
