use std::collections::HashMap;
use std::fs;
use std::io::{self, Read, Write};
use std::net::SocketAddr;
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use base64::Engine;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use flate2::read::GzDecoder;
use hmac_sha256::HMAC;
use tempfile::TempDir;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio::sync::oneshot;

use super::*;
use crate::config;
use crate::http_util::compute_strong_etag;
use crate::redirects::RedirectEngine;

#[derive(Default)]
struct RecordingLogger {
    lines: Mutex<Vec<String>>,
}

impl RecordingLogger {
    fn snapshot(&self) -> Vec<String> {
        self.lines.lock().expect("logger mutex poisoned").clone()
    }
}

impl LogSink for RecordingLogger {
    fn log(&self, line: &str) {
        self.lines
            .lock()
            .expect("logger mutex poisoned")
            .push(line.to_owned());
    }
}

struct TestResponse {
    status: u16,
    headers: HashMap<String, Vec<String>>,
    body: Vec<u8>,
}

impl TestResponse {
    fn header(&self, name: &str) -> Option<&str> {
        self.headers
            .get(&name.to_ascii_lowercase())
            .and_then(|vals| vals.first())
            .map(String::as_str)
    }

    fn body_str(&self) -> &str {
        std::str::from_utf8(&self.body).expect("response body should be UTF-8")
    }
}

fn loopback_connect_addr(addr: SocketAddr) -> SocketAddr {
    if !addr.ip().is_unspecified() {
        return addr;
    }
    if addr.is_ipv6() {
        SocketAddr::from(([0, 0, 0, 0, 0, 0, 0, 1], addr.port()))
    } else {
        SocketAddr::from(([127, 0, 0, 1], addr.port()))
    }
}

struct TestServer {
    addr: SocketAddr,
    logger: Arc<RecordingLogger>,
    shutdown: Option<oneshot::Sender<()>>,
    task: tokio::task::JoinHandle<Result<(), ServerError>>,
}

impl TestServer {
    async fn start(config: Config, redirects: Option<RedirectEngine>) -> Self {
        let logger = Arc::new(RecordingLogger::default());
        let server = Server::new(config, redirects, logger.clone());
        let (listener, addr) = server.bind().await.expect("bind test server on port 0");
        let (tx, rx) = oneshot::channel();
        let task = tokio::spawn(async move {
            server
                .serve_with_shutdown(
                    listener,
                    async move {
                        let _ = rx.await;
                    },
                    Duration::from_secs(5),
                )
                .await
        });
        Self {
            addr,
            logger,
            shutdown: Some(tx),
            task,
        }
    }

    async fn request(&self, method: &str, target: &str, headers: &[(&str, &str)]) -> TestResponse {
        let raw: Vec<(&str, &[u8])> = headers.iter().map(|(k, v)| (*k, v.as_bytes())).collect();
        self.request_raw_headers(method, target, &raw).await
    }

    async fn request_raw_headers(
        &self,
        method: &str,
        target: &str,
        headers: &[(&str, &[u8])],
    ) -> TestResponse {
        let connect_addr = loopback_connect_addr(self.addr);
        let mut stream = TcpStream::connect(connect_addr)
            .await
            .expect("connect to loopback server");

        let mut req = format!("{method} {target} HTTP/1.1\r\nHost: localhost\r\n").into_bytes();
        for (name, value) in headers {
            req.extend_from_slice(name.as_bytes());
            req.extend_from_slice(b": ");
            req.extend_from_slice(value);
            req.extend_from_slice(b"\r\n");
        }
        req.extend_from_slice(b"Connection: close\r\n\r\n");
        stream.write_all(&req).await.expect("send request");

        let mut raw = Vec::new();
        stream.read_to_end(&mut raw).await.expect("read response");
        parse_http_response(&raw)
    }

    async fn get(&self, target: &str) -> TestResponse {
        self.request("GET", target, &[]).await
    }

    async fn stop(mut self) -> Vec<String> {
        if let Some(tx) = self.shutdown.take() {
            let _ = tx.send(());
        }
        self.task
            .await
            .expect("server task panicked")
            .expect("server shutdown returned error");
        self.logger.snapshot()
    }
}

fn decode_chunked_body(mut data: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    loop {
        let crlf = data
            .windows(2)
            .position(|w| w == b"\r\n")
            .expect("missing chunk size CRLF");
        let size_line = std::str::from_utf8(&data[..crlf]).expect("chunk size must be UTF-8");
        let size_hex = size_line.split(';').next().unwrap_or(size_line).trim();
        let size = usize::from_str_radix(size_hex, 16).expect("invalid hex chunk size");
        data = &data[crlf + 2..];
        if size == 0 {
            break;
        }
        assert!(data.len() >= size + 2, "truncated chunked body");
        out.extend_from_slice(&data[..size]);
        assert_eq!(&data[size..size + 2], b"\r\n", "missing chunk data CRLF");
        data = &data[size + 2..];
    }
    out
}

fn parse_http_response(raw: &[u8]) -> TestResponse {
    let sep = raw
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .expect("missing HTTP header terminator");
    let head = String::from_utf8_lossy(&raw[..sep]);
    let raw_body = &raw[sep + 4..];

    let mut lines = head.split("\r\n");
    let status_line = lines.next().expect("missing status line");
    let status: u16 = status_line
        .split_whitespace()
        .nth(1)
        .expect("missing status code")
        .parse()
        .expect("invalid status code");

    let mut headers: HashMap<String, Vec<String>> = HashMap::new();
    for line in lines {
        let (name, value) = line.split_once(':').expect("malformed header line");
        headers
            .entry(name.trim().to_ascii_lowercase())
            .or_default()
            .push(value.trim().to_owned());
    }

    let is_chunked = headers.get("transfer-encoding").is_some_and(|vals| {
        vals.iter()
            .any(|v| v.to_ascii_lowercase().contains("chunked"))
    });
    let body = if is_chunked {
        decode_chunked_body(raw_body)
    } else {
        raw_body.to_vec()
    };

    TestResponse {
        status,
        headers,
        body,
    }
}

fn base_config(dir: &TempDir) -> Config {
    Config {
        port: 0,
        path: dir.path().to_string_lossy().into_owned(),
        etag_max_size: "5M".to_owned(),
        etag_max_size_bytes: 5 * 1024 * 1024,
        ..Config::default()
    }
}

fn sign_jwt(key: &str, alg: &str, claims_json: &str) -> String {
    let header = URL_SAFE_NO_PAD.encode(format!(r#"{{"alg":"{alg}","typ":"JWT"}}"#));
    let payload = URL_SAFE_NO_PAD.encode(claims_json);
    let signing_input = format!("{header}.{payload}");
    let sig = URL_SAFE_NO_PAD.encode(HMAC::mac(signing_input.as_bytes(), key.as_bytes()));
    format!("{signing_input}.{sig}")
}

fn unix_now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .expect("clock after epoch")
        .as_secs() as i64
}

#[tokio::test]
async fn health_check_returns_ok_and_bypasses_auth() {
    let dir = TempDir::new().unwrap();
    let mut cfg = base_config(&dir);
    cfg.jwt_signing_key = "a".repeat(32);
    let srv = TestServer::start(cfg, None).await;

    let resp = srv.get("/_/health").await;
    assert_eq!(resp.status, 200);
    assert_eq!(
        resp.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    assert_eq!(resp.body_str(), "OK");
    assert_ne!(resp.header("cache-control"), Some("private, no-store"));

    let _ = srv.stop().await;
}

#[tokio::test]
async fn static_file_serving_content_types_charsets_and_head() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("hello.txt"), "hello world").unwrap();
    fs::write(dir.path().join("empty.bin"), b"").unwrap();
    fs::write(dir.path().join("empty.dat"), b"").unwrap();
    fs::write(dir.path().join("blob.unknown"), b"\x00\x01\x02\x03").unwrap();
    fs::write(dir.path().join("sniffed"), "<html><body>hi</body></html>").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let resp = srv.get("/hello.txt").await;
    assert_eq!(resp.status, 200);
    assert_eq!(
        resp.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    assert_eq!(resp.header("accept-ranges"), Some("bytes"));
    let last_mod = resp
        .header("last-modified")
        .expect("last-modified header")
        .to_owned();
    assert_eq!(resp.header("content-length"), Some("11"));
    assert_eq!(resp.body_str(), "hello world");

    let ims_304 = srv
        .request("GET", "/hello.txt", &[("If-Modified-Since", &last_mod)])
        .await;
    assert_eq!(ims_304.status, 304);
    assert!(ims_304.header("accept-ranges").is_none());
    assert!(ims_304.header("content-type").is_none());
    assert!(ims_304.header("content-length").is_none());
    assert!(ims_304.body.is_empty());

    let head = srv.request("HEAD", "/hello.txt", &[]).await;
    assert_eq!(head.status, 200);
    assert_eq!(head.header("content-length"), Some("11"));
    assert!(head.body.is_empty());

    let empty = srv.get("/empty.bin").await;
    assert_eq!(empty.status, 200);
    assert!(empty.body.is_empty());
    assert!(empty.header("etag").is_none());

    let empty_unknown = srv.get("/empty.dat").await;
    assert_eq!(empty_unknown.status, 200);
    assert_eq!(
        empty_unknown.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    assert!(empty_unknown.body.is_empty());
    assert!(empty_unknown.header("etag").is_none());

    let blob = srv.get("/blob.unknown").await;
    assert_eq!(blob.status, 200);
    assert_eq!(
        blob.header("content-type"),
        Some("application/octet-stream")
    );
    assert_eq!(blob.body.as_slice(), b"\x00\x01\x02\x03");

    let blob_multi = srv
        .request("GET", "/blob.unknown", &[("Range", "bytes=0-0,2-3")])
        .await;
    assert_eq!(blob_multi.status, 206);
    assert!(
        blob_multi
            .body_str()
            .contains("Content-Type: application/octet-stream\r\n"),
        "multipart body missing octet-stream part header: {:?}",
        blob_multi.body_str()
    );

    let sniffed = srv.get("/sniffed").await;
    assert_eq!(sniffed.status, 200);
    assert_eq!(
        sniffed.header("content-type"),
        Some("text/html; charset=utf-8")
    );

    let _ = srv.stop().await;
}

#[tokio::test]
async fn range_requests_single_multipart_unsatisfiable_and_if_range() {
    let dir = TempDir::new().unwrap();
    let content = b"0123456789abcdef";
    fs::write(dir.path().join("data.txt"), content).unwrap();

    let mut cfg = base_config(&dir);
    cfg.etag_disabled = true;
    let srv = TestServer::start(cfg, None).await;

    let single = srv
        .request("GET", "/data.txt", &[("Range", "bytes=2-5")])
        .await;
    assert_eq!(single.status, 206);
    assert_eq!(single.header("content-range"), Some("bytes 2-5/16"));
    assert_eq!(single.header("content-length"), Some("4"));
    assert_eq!(single.body, b"2345");

    let last_mod = single.header("last-modified").unwrap().to_owned();

    let if_range_ok = srv
        .request(
            "GET",
            "/data.txt",
            &[("Range", "bytes=0-3"), ("If-Range", &last_mod)],
        )
        .await;
    assert_eq!(if_range_ok.status, 206);
    assert_eq!(if_range_ok.body, b"0123");

    let if_range_stale = srv
        .request(
            "GET",
            "/data.txt",
            &[
                ("Range", "bytes=0-3"),
                ("If-Range", "Mon, 01 Jan 1990 00:00:00 GMT"),
            ],
        )
        .await;
    assert_eq!(if_range_stale.status, 200);
    assert_eq!(if_range_stale.body, content);

    let multi = srv
        .request("GET", "/data.txt", &[("Range", "bytes=0-1, 10-12")])
        .await;
    assert_eq!(multi.status, 206);
    let ct = multi.header("content-type").unwrap();
    assert!(
        ct.starts_with("multipart/byteranges; boundary="),
        "unexpected content-type: {ct}"
    );
    let body = multi.body_str();
    assert!(body.contains("Content-Range: bytes 0-1/16\r\n\r\n01"));
    assert!(body.contains("Content-Range: bytes 10-12/16\r\n\r\nabc"));

    let bad = srv
        .request("GET", "/data.txt", &[("Range", "bytes=50-60")])
        .await;
    assert_eq!(bad.status, 416);
    assert_eq!(bad.header("content-range"), Some("bytes */16"));

    let _ = srv.stop().await;
}

#[tokio::test]
async fn etag_304_head_and_over_limit_streaming() {
    let dir = TempDir::new().unwrap();
    let small = b"hello etag world";
    fs::write(dir.path().join("small.txt"), small).unwrap();
    let large = vec![b'x'; 2048];
    fs::write(dir.path().join("large.txt"), &large).unwrap();

    let mut cfg = base_config(&dir);
    cfg.etag_max_size = "1024".to_owned();
    cfg.etag_max_size_bytes = 1024;
    let srv = TestServer::start(cfg, None).await;

    let expected_etag = compute_strong_etag(small);
    let first = srv.get("/small.txt").await;
    assert_eq!(first.status, 200);
    assert_eq!(first.header("etag"), Some(expected_etag.as_str()));

    let not_mod = srv
        .request("GET", "/small.txt", &[("If-None-Match", &expected_etag)])
        .await;
    assert_eq!(not_mod.status, 304);
    assert!(not_mod.header("accept-ranges").is_none());
    assert!(not_mod.header("content-type").is_none());
    assert!(not_mod.header("content-length").is_none());
    assert!(not_mod.body.is_empty());

    let head = srv.request("HEAD", "/small.txt", &[]).await;
    assert_eq!(head.status, 200);
    assert_eq!(head.header("accept-ranges"), Some("bytes"));
    assert_eq!(head.header("content-length"), Some("16"));
    assert_eq!(head.header("etag"), Some(expected_etag.as_str()));
    assert!(head.body.is_empty());

    let head_304 = srv
        .request("HEAD", "/small.txt", &[("If-None-Match", &expected_etag)])
        .await;
    assert_eq!(head_304.status, 304);
    assert!(head_304.header("accept-ranges").is_none());
    assert_eq!(head_304.header("etag"), Some(expected_etag.as_str()));
    assert!(head_304.body.is_empty());

    let streamed = srv.get("/large.txt").await;
    assert_eq!(streamed.status, 200);
    assert!(streamed.header("etag").is_none());
    assert_eq!(streamed.body.len(), large.len());

    let _ = srv.stop().await;
}

#[tokio::test]
async fn head_non_file_responses_emit_etag_and_honor_if_none_match() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("file.txt"), "hello").unwrap();
    let custom_404 = dir.path().join("404.html");
    fs::write(&custom_404, "<h1>custom</h1>").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;
    let asset_path = format!("/_/{}/assets/style.css", config::VERSION);

    for path in ["/_/health", "/", asset_path.as_str()] {
        let get = srv.get(path).await;
        assert_eq!(get.status, 200, "GET {path}");
        let etag = get.header("etag").expect("GET etag").to_owned();
        let len = get
            .header("content-length")
            .expect("GET content-length")
            .to_owned();

        let head = srv.request("HEAD", path, &[]).await;
        assert_eq!(head.status, 200, "HEAD {path}");
        assert_eq!(head.header("etag"), Some(etag.as_str()), "HEAD etag {path}");
        assert_eq!(
            head.header("content-length"),
            Some(len.as_str()),
            "HEAD content-length {path}"
        );
        assert!(head.body.is_empty(), "HEAD body {path}");

        let head_304 = srv.request("HEAD", path, &[("If-None-Match", &etag)]).await;
        assert_eq!(head_304.status, 304, "HEAD 304 {path}");
        assert_eq!(
            head_304.header("etag"),
            Some(etag.as_str()),
            "HEAD 304 etag {path}"
        );
        assert!(head_304.header("accept-ranges").is_none());
        assert!(head_304.header("content-type").is_none());
        assert!(head_304.header("content-length").is_none());
        assert!(head_304.body.is_empty());
    }

    let asset_200 = srv.get(asset_path.as_str()).await;
    assert_eq!(asset_200.status, 200);
    assert_eq!(asset_200.header("accept-ranges"), Some("bytes"));

    let asset_wildcard_304 = srv
        .request("GET", asset_path.as_str(), &[("If-None-Match", "*")])
        .await;
    assert_eq!(asset_wildcard_304.status, 304);
    assert!(asset_wildcard_304.header("accept-ranges").is_none());
    assert!(asset_wildcard_304.header("content-type").is_none());
    assert!(asset_wildcard_304.body.is_empty());
    let _ = srv.stop().await;

    let mut disabled_cfg = base_config(&dir);
    disabled_cfg.etag_disabled = true;
    let disabled_srv = TestServer::start(disabled_cfg, None).await;
    let disabled_head = disabled_srv.request("HEAD", "/_/health", &[]).await;
    assert_eq!(disabled_head.status, 200);
    assert!(disabled_head.header("etag").is_none());
    assert!(disabled_head.body.is_empty());
    let _ = disabled_srv.stop().await;

    let mut small_limit_cfg = base_config(&dir);
    small_limit_cfg.etag_max_size = "1".to_owned();
    small_limit_cfg.etag_max_size_bytes = 1;
    let small_limit_srv = TestServer::start(small_limit_cfg, None).await;
    let over_limit_head = small_limit_srv.request("HEAD", "/_/health", &[]).await;
    assert_eq!(over_limit_head.status, 200);
    assert!(over_limit_head.header("etag").is_none());
    assert!(over_limit_head.body.is_empty());
    let _ = small_limit_srv.stop().await;

    let mut skip_etag_cfg = base_config(&dir);
    skip_etag_cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    skip_etag_cfg.custom_not_found_status_code = 200;
    let skip_etag_srv = TestServer::start(skip_etag_cfg, None).await;
    let skip_head = skip_etag_srv.request("HEAD", "/missing", &[]).await;
    assert_eq!(skip_head.status, 200);
    assert!(skip_head.header("etag").is_none());
    assert!(skip_head.body.is_empty());
    let _ = skip_etag_srv.stop().await;
}

#[tokio::test]
async fn gzip_sets_vary_and_outer_etag_hashes_compressed_wire_bytes() {
    let dir = TempDir::new().unwrap();
    let text = "compressible line of text!\n".repeat(120);
    fs::write(dir.path().join("doc.txt"), &text).unwrap();
    fs::write(dir.path().join("tiny.txt"), "short").unwrap();
    let video = vec![0_u8; 2048];
    fs::write(dir.path().join("clip.mp4"), &video).unwrap();

    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    let srv = TestServer::start(cfg, None).await;

    let plain = srv.get("/doc.txt").await;
    assert_eq!(plain.status, 200);
    assert_eq!(plain.header("vary"), Some("Accept-Encoding"));
    assert!(plain.header("content-encoding").is_none());

    let rejected = srv
        .request("GET", "/doc.txt", &[("Accept-Encoding", "gzip;q=0")])
        .await;
    assert!(rejected.header("content-encoding").is_none());

    let gz = srv
        .request("GET", "/doc.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(gz.status, 200);
    assert_eq!(gz.header("vary"), Some("Accept-Encoding"));
    assert_eq!(gz.header("content-encoding"), Some("gzip"));
    assert!(gz.header("accept-ranges").is_none());
    let expected_wire_etag = compute_strong_etag(&gz.body);
    assert_eq!(gz.header("etag"), Some(expected_wire_etag.as_str()));
    assert_eq!(
        gz.header("content-length"),
        Some(gz.body.len().to_string().as_str())
    );

    let mut decoder = GzDecoder::new(gz.body.as_slice());
    let mut decompressed = String::new();
    decoder.read_to_string(&mut decompressed).unwrap();
    assert_eq!(decompressed, text);

    let not_mod = srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-None-Match", &expected_wire_etag),
            ],
        )
        .await;
    assert_eq!(not_mod.status, 304);
    assert!(not_mod.body.is_empty());

    let tiny = srv
        .request("GET", "/tiny.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert!(tiny.header("content-encoding").is_none());

    let mp4 = srv
        .request("GET", "/clip.mp4", &[("Accept-Encoding", "gzip")])
        .await;
    assert!(mp4.header("content-encoding").is_none());

    let head = srv
        .request("HEAD", "/doc.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(head.status, 200);
    assert_eq!(head.header("vary"), Some("Accept-Encoding"));
    assert_eq!(head.header("content-encoding"), Some("gzip"));
    assert!(head.header("accept-ranges").is_none());
    assert_eq!(
        head.header("content-length"),
        Some(gz.body.len().to_string().as_str())
    );
    assert_eq!(head.header("etag"), Some(expected_wire_etag.as_str()));
    assert!(head.body.is_empty());

    let head_gz_304 = srv
        .request(
            "HEAD",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-None-Match", &expected_wire_etag),
            ],
        )
        .await;
    assert_eq!(head_gz_304.status, 304);
    assert_eq!(head_gz_304.header("vary"), Some("Accept-Encoding"));
    assert_eq!(head_gz_304.header("content-encoding"), Some("gzip"));
    assert_eq!(
        head_gz_304.header("etag"),
        Some(expected_wire_etag.as_str())
    );
    assert!(head_gz_304.body.is_empty());

    let partial = srv
        .request(
            "GET",
            "/doc.txt",
            &[("Accept-Encoding", "gzip"), ("Range", "bytes=0-1500")],
        )
        .await;
    assert_eq!(partial.status, 206);
    assert!(partial.header("content-encoding").is_none());

    let _ = srv.stop().await;
}

#[tokio::test]
async fn cors_and_verbs_allowed_ordering() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("a.txt"), "ok").unwrap();
    let mut cfg = base_config(&dir);
    cfg.cors_enabled = true;
    let srv = TestServer::start(cfg, None).await;

    let ok = srv.get("/a.txt").await;
    assert_eq!(ok.status, 200);
    assert_eq!(ok.header("access-control-allow-origin"), Some("*"));
    assert_eq!(ok.header("access-control-allow-methods"), Some("GET, HEAD"));
    assert_eq!(
        ok.header("access-control-allow-headers"),
        Some("Content-Type")
    );

    let post = srv.request("POST", "/.http-server.yaml", &[]).await;
    assert_eq!(post.status, 405);
    assert_eq!(post.header("allow"), Some("GET, HEAD"));
    assert_eq!(post.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(
        post.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    assert_eq!(post.body, b"405 method not allowed");
    assert_eq!(post.body.len(), 22);
    assert!(post.header("access-control-allow-origin").is_none());

    let _ = srv.stop().await;
}

#[tokio::test]
async fn forbidden_files_and_path_escapes_return_404() {
    let root = TempDir::new().unwrap();
    let outside = TempDir::new().unwrap();
    fs::write(outside.path().join("secret.txt"), "nope").unwrap();
    fs::write(root.path().join(".http-server.yaml"), "secret: true").unwrap();
    fs::write(root.path().join(".custom-cfg.yaml"), "x: 1").unwrap();
    fs::write(root.path().join("_redirects"), "/a /b 301").unwrap();
    fs::write(root.path().join("_redirections"), "/a /b 301").unwrap();

    #[cfg(unix)]
    {
        std::os::unix::fs::symlink(
            outside.path().join("secret.txt"),
            root.path().join("escape.txt"),
        )
        .unwrap();
        std::os::unix::fs::symlink(
            root.path().join(".custom-cfg.yaml"),
            root.path().join("alias-cfg.txt"),
        )
        .unwrap();
    }

    let mut cfg = base_config(&root);
    cfg.config_file_prefix = ".custom-cfg".to_owned();
    let srv = TestServer::start(cfg, None).await;

    for hidden in [
        "/.custom-cfg.yaml",
        "/_redirects",
        "/_redirections",
        "/%2f_redirects",
    ] {
        let resp = srv.get(hidden).await;
        assert_eq!(resp.status, 404, "path {hidden}");
        assert_eq!(resp.header("x-content-type-options"), Some("nosniff"));
        assert_eq!(resp.body_str(), "404 not found\n");
    }

    let traversal = srv.get("/%2e%2e/secret.txt").await;
    assert_eq!(traversal.status, 404);
    assert_eq!(traversal.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(traversal.body_str(), "404 not found\n");

    #[cfg(unix)]
    {
        let escaped = srv.get("/escape.txt").await;
        assert_eq!(escaped.status, 404);
        assert_eq!(escaped.body_str(), "404 not found");

        let alias_hidden = srv.get("/alias-cfg.txt").await;
        assert_eq!(alias_hidden.status, 404);
        assert_eq!(alias_hidden.body_str(), "404 not found");
    }

    let _ = srv.stop().await;
}

#[tokio::test]
async fn basic_auth_protects_catch_all_and_skips_health_and_assets() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("secret.txt"), "classified").unwrap();
    let mut cfg = base_config(&dir);
    cfg.username = "alice".to_owned();
    cfg.password = "wonderland".to_owned();
    let srv = TestServer::start(cfg, None).await;

    let denied = srv.get("/secret.txt").await;
    assert_eq!(denied.status, 401);
    assert_eq!(
        denied.header("www-authenticate"),
        Some("Basic realm=\"http-server\"")
    );
    assert_eq!(denied.header("cache-control"), Some("private, no-cache"));
    assert!(denied.body.is_empty());

    let auth = format!("Basic {}", STANDARD.encode("alice:wonderland"));
    let allowed = srv
        .request("GET", "/secret.txt", &[("Authorization", &auth)])
        .await;
    assert_eq!(allowed.status, 200);
    assert_eq!(allowed.header("cache-control"), Some("private, no-cache"));
    assert_eq!(allowed.body_str(), "classified");

    let health = srv.get("/_/health").await;
    assert_eq!(health.status, 200);
    assert_ne!(health.header("cache-control"), Some("private, no-cache"));
    assert_eq!(
        srv.get(&format!("/_/{}/assets/style.css", config::VERSION))
            .await
            .status,
        200
    );

    let _ = srv.stop().await;
}

#[tokio::test]
async fn jwt_auth_sets_no_store_logs_and_redacts_token_query() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("data.txt"), "secret-data").unwrap();
    let key = "0123456789abcdef0123456789abcdef";
    let now = unix_now();
    let valid_token = sign_jwt(
        key,
        "HS256",
        &format!(
            r#"{{"sub":"alice","iss":"idp","iat":{},"exp":{}}}"#,
            now - 10,
            now + 300
        ),
    );
    let expired_token = sign_jwt(
        key,
        "HS256",
        &format!(r#"{{"sub":"bob","iat":{},"exp":{}}}"#, now - 300, now - 10),
    );

    let mut cfg = base_config(&dir);
    cfg.jwt_signing_key = key.to_owned();
    cfg.validate_timed_jwt = true;
    let srv = TestServer::start(cfg, None).await;

    let denied = srv.get("/data.txt").await;
    assert_eq!(denied.status, 401);
    assert_eq!(denied.header("cache-control"), Some("private, no-store"));
    assert_eq!(denied.body_str(), "unauthorized\n");

    let expired = srv
        .request(
            "GET",
            "/data.txt",
            &[("Authorization", &format!("Bearer {expired_token}"))],
        )
        .await;
    assert_eq!(expired.status, 401);
    assert_eq!(expired.header("cache-control"), Some("private, no-store"));

    let bearer_ok = srv
        .request(
            "GET",
            "/data.txt",
            &[("Authorization", &format!("Bearer {valid_token}"))],
        )
        .await;
    assert_eq!(bearer_ok.status, 200);
    assert_eq!(bearer_ok.header("cache-control"), Some("private, no-store"));
    assert_eq!(bearer_ok.body_str(), "secret-data");

    let raw_auth_ok = srv
        .request("GET", "/data.txt", &[("Authorization", &valid_token)])
        .await;
    assert_eq!(raw_auth_ok.status, 200);
    assert_eq!(raw_auth_ok.body_str(), "secret-data");

    let wrong_header_beats_query = srv
        .request(
            "GET",
            &format!("/data.txt?token={valid_token}"),
            &[("Authorization", "Basic Zm9vOmJhcg==")],
        )
        .await;
    assert_eq!(wrong_header_beats_query.status, 401);

    let query_ok = srv
        .get(&format!("/data.txt?%74oken={valid_token}&foo=bar"))
        .await;
    assert_eq!(query_ok.status, 200);
    assert_eq!(query_ok.header("cache-control"), Some("private, no-store"));

    let missing_ok = srv.get(&format!("/missing.txt?token={valid_token}")).await;
    assert_eq!(missing_ok.status, 404);
    assert_eq!(
        missing_ok.header("cache-control"),
        Some("private, no-store")
    );

    let logs = srv.stop().await;
    assert!(
        logs.iter()
            .any(|l| l.contains("JWT auth passed for url \"/data.txt\": user: \"alice\"")),
        "missing JWT success log: {logs:?}"
    );
    assert!(
        logs.iter().any(|l| l.contains("[WARNING] >>> ")),
        "missing JWT warning log: {logs:?}"
    );
    assert!(
        logs.iter().any(|l| l.contains("token=REDACTED")),
        "expected redacted token in request log: {logs:?}"
    );
    assert!(
        logs.iter().all(|l| !l.contains(&valid_token)),
        "raw JWT leaked into logs: {logs:?}"
    );
}

#[tokio::test]
async fn redirects_engine_reserves_token_and_redirect_indexes_collapses_slashes() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("index.html"), "<h1>home</h1>").unwrap();
    fs::create_dir(dir.path().join("sub")).unwrap();
    fs::write(dir.path().join("sub/index.htm"), "<h1>sub</h1>").unwrap();
    let mut engine = RedirectEngine::from_str(
        "/old /new permanent\n/tok?token=:t /dest/:t temporary\n/ext?! https://example.com/cb temporary\n/temp /target temporary\n",
    )
    .unwrap();
    engine.keep_token_on_site().unwrap();

    let mut cfg = base_config(&dir);
    let key = "0123456789abcdef0123456789abcdef";
    cfg.jwt_signing_key = key.to_owned();
    let token = sign_jwt(key, "HS256", r#"{"sub":"u"}"#);
    let srv = TestServer::start(cfg, Some(engine)).await;

    let redir = srv.get("/old").await;
    assert_eq!(redir.status, 301);
    assert_eq!(redir.header("location"), Some("/new"));
    assert!(redir.header("cache-control").is_none());
    assert_eq!(
        redir.body_str(),
        "<a href=\"/new\">Moved Permanently</a>.\n\n"
    );

    let head = srv.request("HEAD", "/temp", &[]).await;
    assert_eq!(head.status, 302);
    assert_eq!(head.header("location"), Some("/target"));
    assert!(head.body.is_empty());

    // Same-site single-slash redirect keeps token and emits Cache-Control: no-store.
    let same_site = srv.get(&format!("/tok?token={token}")).await;
    assert_eq!(same_site.status, 302);
    assert_eq!(
        same_site.header("location"),
        Some(format!("/dest/{token}").as_str())
    );
    assert_eq!(same_site.header("cache-control"), Some("no-store"));

    // Off-site redirect withholds token and emits Cache-Control: no-store.
    let off_site = srv.get(&format!("/ext?token={token}&keep=1")).await;
    assert_eq!(off_site.status, 302);
    assert_eq!(
        off_site.header("location"),
        Some("https://example.com/cb?keep=1")
    );
    assert_eq!(off_site.header("cache-control"), Some("no-store"));

    let idx = srv.get("/sub/index.htm?keep=no").await;
    assert_eq!(idx.status, 301);
    assert_eq!(idx.header("location"), Some("/sub/"));

    let slash = srv.get("//evil.com/index.html").await;
    assert_eq!(slash.status, 301);
    assert_eq!(slash.header("location"), Some("/evil.com/"));

    let logs = srv.stop().await;
    assert!(
        logs.iter()
            .any(|l| l.contains("REDIR \"/old\" -> \"/new\" (status: 301)")),
        "missing redirect log: {logs:?}"
    );
    assert!(
        logs.iter().all(|l| !l.contains(&token)),
        "raw JWT leaked into redirect logs: {logs:?}"
    );
}

#[tokio::test]
async fn directory_listing_formats_indexes_disable_and_non_utf8_names() {
    let dir = TempDir::new().unwrap();
    fs::create_dir(dir.path().join("alpha")).unwrap();
    fs::write(dir.path().join("beta.txt"), "hello").unwrap();
    fs::create_dir(dir.path().join("with-index")).unwrap();
    fs::write(dir.path().join("with-index/index.html"), "indexed").unwrap();

    #[cfg(unix)]
    {
        use std::ffi::OsStr;
        use std::os::unix::ffi::OsStrExt;
        let raw_name = OsStr::from_bytes(b"bad\xffname.txt");
        fs::write(dir.path().join(raw_name), "raw-bytes-ok").unwrap();
        std::os::unix::fs::symlink(dir.path().join("alpha"), dir.path().join("link-to-dir"))
            .unwrap();
    }

    let mut cfg = base_config(&dir);
    cfg.page_title = "My Docs".to_owned();
    cfg.banner_markdown = "Hello **Banner**".to_owned();
    let srv = TestServer::start(cfg, None).await;

    let html = srv.get("/").await;
    assert_eq!(html.status, 200);
    assert_eq!(
        html.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    let body = html.body_str();
    assert!(body.contains("<title>My Docs</title>"));
    assert!(body.contains("<strong>Banner</strong>"));
    assert!(body.contains("href=\"/alpha/\""));
    assert!(body.contains("href=\"/beta.txt\""));
    #[cfg(unix)]
    {
        assert!(body.contains("href=\"/bad%FFname.txt\""));
        let raw_resp = srv.get("/bad%FFname.txt").await;
        assert_eq!(raw_resp.status, 200);
        assert_eq!(raw_resp.body_str(), "raw-bytes-ok");
    }

    let slash_redir = srv.get("/alpha").await;
    assert_eq!(slash_redir.status, 301);
    assert_eq!(slash_redir.header("location"), Some("/alpha/"));

    let json = srv.get("/?output=json").await;
    assert_eq!(json.status, 200);
    assert_eq!(json.header("content-type"), Some("application/json"));
    let parsed: serde_json::Value = serde_json::from_slice(&json.body).unwrap();
    assert_eq!(parsed["current_path"], "/");
    let files = parsed["files"].as_array().unwrap();
    assert_eq!(files[0]["name"], "alpha");
    assert_eq!(files[0]["is_directory"], true);
    #[cfg(unix)]
    {
        let link = files
            .iter()
            .find(|f| f["name"] == "link-to-dir")
            .expect("missing symlink entry");
        assert_eq!(link["is_directory"], false);
    }

    let term = srv.get("/?output=terminal").await;
    assert_eq!(term.status, 200);
    assert_eq!(
        term.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    let term_text = String::from_utf8_lossy(&term.body);
    assert!(term_text.contains("Current directory: /"));
    #[cfg(unix)]
    assert!(
        term.body
            .windows(b"bad\xffname.txt".len())
            .any(|w| w == b"bad\xffname.txt"),
        "expected raw non-UTF-8 bytes preserved in terminal output"
    );

    let plain = srv.get("/?output=plain-list").await;
    assert_eq!(plain.status, 200);
    assert_eq!(
        plain.header("content-type"),
        Some("text/plain; charset=utf-8")
    );
    assert!(plain.body.starts_with(b"alpha/\n"));

    let bad = srv.get("/?output=invalid").await;
    assert_eq!(bad.status, 400);
    assert!(bad.body_str().contains("unsupported output format"));
    assert!(
        bad.body_str()
            .contains("supported formats: html, json, terminal, plain-list"),
        "unexpected unsupported output message: {}",
        bad.body_str()
    );

    let _ = srv.stop().await;

    let mut disabled_cfg = base_config(&dir);
    disabled_cfg.disable_directory_list = true;
    let disabled = TestServer::start(disabled_cfg, None).await;
    assert_eq!(disabled.get("/").await.status, 404);
    let idx = disabled.get("/with-index/").await;
    assert_eq!(idx.status, 200);
    assert_eq!(idx.body_str(), "indexed");
    let _ = disabled.stop().await;
}

#[tokio::test]
async fn markdown_readme_before_dir_render_all_and_disable() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("README.md"), "# Heading\n\nReadme body").unwrap();
    fs::write(dir.path().join("notes.md"), "# Notes\n\nNote body").unwrap();

    let mut cfg = base_config(&dir);
    cfg.markdown_before_dir = true;
    let srv = TestServer::start(cfg, None).await;

    let dir_html = srv.get("/").await;
    let body = dir_html.body_str();
    assert!(body.contains("Readme body"));
    assert!(body.find("markdown-body").unwrap() < body.find("<ul class=\"files\">").unwrap());

    let readme_html = srv.get("/README.md").await;
    assert_eq!(
        readme_html.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert!(readme_html.body_str().contains("Readme body"));
    assert!(!readme_html.body_str().contains("<ul class=\"files\">"));

    let notes_raw = srv.get("/notes.md").await;
    assert_eq!(notes_raw.body_str(), "# Notes\n\nNote body");
    let _ = srv.stop().await;

    let mut all_cfg = base_config(&dir);
    all_cfg.full_markdown_render = true;
    let all = TestServer::start(all_cfg, None).await;
    let notes_html = all.get("/notes.md").await;
    assert_eq!(
        notes_html.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert!(notes_html.body_str().contains("Note body"));
    let _ = all.stop().await;

    let mut off_cfg = base_config(&dir);
    off_cfg.disable_markdown = true;
    let off = TestServer::start(off_cfg, None).await;
    let listing = off.get("/").await;
    assert!(!listing.body_str().contains("Readme body"));
    assert!(!listing.body_str().contains("gfm.css"));
    let raw_readme = off.get("/README.md").await;
    assert_eq!(raw_readme.body_str(), "# Heading\n\nReadme body");
    let _ = off.stop().await;
}

#[tokio::test]
async fn markdown_allow_html_controls_raw_html_and_dangerous_urls() {
    let dir = TempDir::new().unwrap();
    let payload = "<div class=\"custom\">hi</div>\n\n[js](javascript:alert(1))\n";
    fs::write(dir.path().join("README.md"), payload).unwrap();
    fs::write(dir.path().join("notes.md"), payload).unwrap();

    let mut default_cfg = base_config(&dir);
    default_cfg.full_markdown_render = true;
    let default_srv = TestServer::start(default_cfg, None).await;
    for path in ["/", "/README.md", "/notes.md"] {
        let resp = default_srv.get(path).await;
        assert_eq!(resp.status, 200, "default {path}");
        let body = resp.body_str();
        assert!(
            !body.contains("<div class=\"custom\">hi</div>"),
            "default {path} leaked raw HTML: {body}"
        );
        assert!(
            !body.to_ascii_lowercase().contains("javascript:"),
            "default {path} leaked javascript: URL: {body}"
        );
    }
    let _ = default_srv.stop().await;

    let mut allow_cfg = base_config(&dir);
    allow_cfg.full_markdown_render = true;
    allow_cfg.markdown_allow_html = true;
    let allow_srv = TestServer::start(allow_cfg, None).await;
    for path in ["/", "/README.md", "/notes.md"] {
        let resp = allow_srv.get(path).await;
        assert_eq!(resp.status, 200, "allow_html {path}");
        let body = resp.body_str();
        assert!(
            body.contains("<div class=\"custom\">hi</div>"),
            "allow_html {path} omitted raw HTML: {body}"
        );
        assert!(
            body.contains("href=\"javascript:alert(1)\""),
            "allow_html {path} omitted javascript: URL: {body}"
        );
    }
    let _ = allow_srv.stop().await;
}

#[tokio::test]
async fn custom_404_page_status_code_and_preconditions() {
    let dir = TempDir::new().unwrap();
    let custom = dir.path().join("404.html");
    fs::write(&custom, "<h1>custom missing</h1>").unwrap();

    let mut cfg = base_config(&dir);
    cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 418;
    let srv = TestServer::start(cfg, None).await;

    let resp = srv.get("/does-not-exist").await;
    assert_eq!(resp.status, 418);
    assert_eq!(resp.body_str(), "<h1>custom missing</h1>");
    let last_mod = resp.header("last-modified").unwrap().to_owned();

    // Custom error pages must ignore conditional preconditions and ranges (RFC 9110 §15.4.5).
    for (hdr, val) in [
        ("If-Modified-Since", last_mod.as_str()),
        ("If-None-Match", "*"),
        ("If-Match", "\"missing\""),
        ("If-Unmodified-Since", "Mon, 01 Jan 1990 00:00:00 GMT"),
        ("Range", "bytes=0-3"),
    ] {
        let cond = srv.request("GET", "/does-not-exist", &[(hdr, val)]).await;
        assert_eq!(cond.status, 418, "header {hdr}: {val}");
        assert_eq!(cond.body_str(), "<h1>custom missing</h1>", "header {hdr}");
    }

    let logs = srv.stop().await;
    assert!(
        logs.iter()
            .any(|l| l.contains("[WARNING] >>> attempted to access non-existent path:")),
        "missing 404 warning log: {logs:?}"
    );

    let mut default_code_cfg = base_config(&dir);
    default_code_cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    let default_srv = TestServer::start(default_code_cfg, None).await;
    let default_resp = default_srv.get("/nope").await;
    assert_eq!(default_resp.status, 404);
    assert_eq!(default_resp.body_str(), "<h1>custom missing</h1>");
    let _ = default_srv.stop().await;
}

#[tokio::test]
async fn custom_404_code_200_bypasses_etag_and_if_none_match_plain() {
    let dir = TempDir::new().unwrap();
    let custom_body = "<h1>custom missing</h1>";
    let custom = dir.path().join("404.html");
    fs::write(&custom, custom_body).unwrap();
    let existing_body = "hello normal file";
    fs::write(dir.path().join("existing.txt"), existing_body).unwrap();

    let mut cfg = base_config(&dir);
    cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 200;
    let srv = TestServer::start(cfg, None).await;

    let cond = srv
        .request("GET", "/missing", &[("If-None-Match", "*")])
        .await;
    assert_eq!(cond.status, 200);
    assert_eq!(cond.body_str(), custom_body);
    assert!(
        cond.header("etag").is_none(),
        "unexpected ETag: {:?}",
        cond.header("etag")
    );

    let plain = srv.get("/missing").await;
    assert_eq!(plain.status, 200);
    assert_eq!(plain.body_str(), custom_body);
    assert!(
        plain.header("etag").is_none(),
        "unexpected ETag: {:?}",
        plain.header("etag")
    );

    let normal = srv.get("/existing.txt").await;
    assert_eq!(normal.status, 200);
    let etag = normal.header("etag").expect("existing.txt ETag").to_owned();

    let not_mod = srv
        .request("GET", "/existing.txt", &[("If-None-Match", &etag)])
        .await;
    assert_eq!(not_mod.status, 304);

    let failed_match = srv
        .request("GET", "/existing.txt", &[("If-Match", "\"stale\"")])
        .await;
    assert_eq!(failed_match.status, 412);

    let range = srv
        .request(
            "GET",
            "/existing.txt",
            &[("If-Range", &etag), ("Range", "bytes=0-4")],
        )
        .await;
    assert_eq!(range.status, 206);
    assert_eq!(range.body_str(), "hello");

    let _ = srv.stop().await;
}

#[tokio::test]
async fn custom_404_code_200_bypasses_etag_and_if_none_match_with_gzip() {
    let dir = TempDir::new().unwrap();
    let custom_body = format!("<h1>custom missing</h1>\n{}", "<!-- pad -->\n".repeat(120));
    let custom = dir.path().join("404.html");
    fs::write(&custom, &custom_body).unwrap();
    let existing_body = "compressible existing file!\n".repeat(120);
    fs::write(dir.path().join("existing.txt"), &existing_body).unwrap();

    let mut cfg = base_config(&dir);
    cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 200;
    cfg.gzip_enabled = true;
    cfg.etag_max_size = "8M".to_owned();
    cfg.etag_max_size_bytes = 8 * 1024 * 1024;
    let srv = TestServer::start(cfg, None).await;

    for headers in [
        &[("Accept-Encoding", "gzip"), ("If-None-Match", "*")][..],
        &[("Accept-Encoding", "gzip")][..],
    ] {
        let resp = srv.request("GET", "/missing", headers).await;
        assert_eq!(resp.status, 200, "headers: {headers:?}");
        assert_eq!(resp.header("content-encoding"), Some("gzip"));
        assert!(
            resp.header("etag").is_none(),
            "unexpected ETag: {:?}",
            resp.header("etag")
        );
        let mut dec = GzDecoder::new(resp.body.as_slice());
        let mut decoded = String::new();
        dec.read_to_string(&mut decoded).unwrap();
        assert_eq!(decoded, custom_body);
    }

    let normal = srv
        .request("GET", "/existing.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(normal.status, 200);
    assert_eq!(normal.header("content-encoding"), Some("gzip"));
    let wire_etag = normal.header("etag").expect("gzip wire ETag").to_owned();

    let not_mod = srv
        .request(
            "GET",
            "/existing.txt",
            &[("Accept-Encoding", "gzip"), ("If-None-Match", &wire_etag)],
        )
        .await;
    assert_eq!(not_mod.status, 304);

    let failed_match = srv
        .request(
            "GET",
            "/existing.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", "\"stale\"")],
        )
        .await;
    assert_eq!(failed_match.status, 412);

    let _ = srv.stop().await;
}

#[tokio::test]
async fn force_download_and_custom_css_exemption() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("other.css"), "body{}").unwrap();
    fs::write(dir.path().join("theme.css"), "html{}").unwrap();

    let mut cfg = base_config(&dir);
    cfg.custom_css = dir.path().join("theme.css").to_string_lossy().into_owned();
    cfg.force_download_extensions = vec!["css".to_owned()];
    let srv = TestServer::start(cfg, None).await;

    let other = srv.get("/other.css").await;
    assert_eq!(
        other.header("content-disposition"),
        Some("attachment; filename=\"other.css\"")
    );

    let theme = srv.get("/theme.css").await;
    assert!(theme.header("content-disposition").is_none());

    let _ = srv.stop().await;
}

#[tokio::test]
async fn embedded_assets_headers_charset_range_and_fonts_listing() {
    let dir = TempDir::new().unwrap();
    let srv = TestServer::start(base_config(&dir), None).await;

    let css_path = format!("/_/{}/assets/style.css", config::VERSION);
    let css = srv.get(&css_path).await;
    assert_eq!(css.status, 200);
    assert_eq!(
        css.header("cache-control"),
        Some("public, max-age=31536000")
    );
    assert_eq!(css.header("content-type"), Some("text/css; charset=utf-8"));

    let js_path = format!("/_/{}/assets/code.js", config::VERSION);
    let js = srv.get(&js_path).await;
    assert_eq!(js.status, 200);
    assert_eq!(
        js.header("content-type"),
        Some("text/javascript; charset=utf-8")
    );

    let range = srv
        .request("GET", &css_path, &[("Range", "bytes=0-9")])
        .await;
    assert_eq!(range.status, 206);
    assert_eq!(range.body.len(), 10);

    let fonts_redir = srv
        .get(&format!("/_/{}/assets/fonts", config::VERSION))
        .await;
    assert_eq!(fonts_redir.status, 301);

    let fonts = srv
        .get(&format!("/_/{}/assets/fonts/", config::VERSION))
        .await;
    assert_eq!(fonts.status, 200);
    assert_eq!(
        fonts.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert!(fonts.body_str().contains("fa-solid-900.woff2"));
    let _ = srv.stop().await;

    let mut no_buster = base_config(&dir);
    no_buster.disable_cache_buster = true;
    let srv2 = TestServer::start(no_buster, None).await;
    assert_eq!(srv2.get("/_/assets/style.css").await.status, 200);
    let _ = srv2.stop().await;
}

#[tokio::test]
async fn non_root_path_prefix_redirects_and_routes() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("hello.txt"), "prefixed").unwrap();
    let mut cfg = base_config(&dir);
    cfg.path_prefix = "/blog/".to_owned();
    let srv = TestServer::start(cfg, None).await;

    let root = srv.get("/").await;
    assert_eq!(root.status, 302);
    assert_eq!(root.header("location"), Some("/blog/"));

    let no_slash = srv.get("/blog").await;
    assert_eq!(no_slash.status, 301);
    assert_eq!(no_slash.header("location"), Some("/blog/"));

    let file = srv.get("/blog/hello.txt").await;
    assert_eq!(file.status, 200);
    assert_eq!(file.body_str(), "prefixed");

    assert_eq!(srv.get("/blog/_/health").await.status, 200);
    assert_eq!(
        srv.get(&format!("/blog/_/{}/assets/style.css", config::VERSION))
            .await
            .status,
        200
    );
    assert_eq!(srv.get("/other").await.status, 404);

    let _ = srv.stop().await;
}

#[tokio::test]
async fn graceful_shutdown_logs_lifecycle_and_loads_redirections() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("_redirections"), "/go /there temporary\n").unwrap();
    let cfg = base_config(&dir);
    let loaded = load_redirects_if_enabled(&cfg)
        .expect("load redirections")
        .expect("expected redirects engine");
    assert_eq!(loaded.0.engine.len(), 1);
    assert!(loaded.1.ends_with("_redirections"));

    let logger = Arc::new(RecordingLogger::default());
    let server = Server::with_loaded_redirects(cfg, Some(loaded.0), logger.clone());
    let (listener, addr) = server.bind().await.expect("bind test server on port 0");
    let (tx, rx) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve_with_shutdown(
                listener,
                async move {
                    let _ = rx.await;
                },
                Duration::from_secs(5),
            )
            .await
    });
    let srv = TestServer {
        addr,
        logger,
        shutdown: Some(tx),
        task,
    };
    assert_eq!(srv.get("/_/health").await.status, 200);
    let logs = srv.stop().await;
    assert!(logs.iter().any(|l| l == "Starting server..."));
    assert!(
        logs.iter().any(
            |l| l.starts_with("GET \"/_/health\" -- HTTP/1.1 200 OK (served in ")
                && l.ends_with("; 2 bytes)")
        ),
        "missing access log entry: {logs:?}"
    );
    assert!(
        logs.iter()
            .any(|l| l == "Requesting server to stop. Please wait...")
    );
    assert!(logs.iter().any(|l| l == "Server closed. Bye!"));
}

#[test]
fn async_stdout_logger_formats_timestamps_and_reports_dropped_overflow() {
    use std::sync::mpsc;

    struct GatedBuf {
        buf: Arc<Mutex<Vec<u8>>>,
        first_seen: Option<mpsc::Sender<()>>,
        release: Option<mpsc::Receiver<()>>,
    }

    impl Write for GatedBuf {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            if let Some(tx) = self.first_seen.take() {
                let _ = tx.send(());
            }
            if let Some(rx) = self.release.take() {
                let _ = rx.recv();
            }
            self.buf.lock().expect("buf lock").extend_from_slice(data);
            Ok(data.len())
        }
        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    let buf = Arc::new(Mutex::new(Vec::new()));
    let (seen_tx, seen_rx) = mpsc::channel();
    let (rel_tx, rel_rx) = mpsc::channel();
    let logger = AsyncStdoutLogger::with_writer(
        GatedBuf {
            buf: buf.clone(),
            first_seen: Some(seen_tx),
            release: Some(rel_rx),
        },
        1,
    );
    logger.log("line-0");
    seen_rx.recv().expect("writer should start first write");
    for idx in 1..20 {
        logger.log(&format!("line-{idx}"));
    }
    rel_tx.send(()).expect("release writer");
    logger.finish();

    let output = String::from_utf8(buf.lock().expect("buf lock").clone()).unwrap();
    assert!(!output.is_empty(), "logger emitted no output");
    let first_line = output.lines().next().unwrap();
    assert!(
        first_line.len() >= 20
            && first_line.as_bytes()[4] == b'/'
            && first_line.as_bytes()[7] == b'/'
            && first_line.as_bytes()[10] == b' '
            && first_line.as_bytes()[13] == b':'
            && first_line.as_bytes()[16] == b':'
            && first_line.as_bytes()[19] == b' ',
        "expected YYYY/MM/DD HH:MM:SS prefix, got {first_line:?}"
    );
    assert!(
        output.contains("dropped"),
        "expected dropped-count warning under overflow: {output}"
    );
}

#[tokio::test]
async fn subdirectory_spaces_and_special_chars_no_double_encoding() {
    let dir = TempDir::new().unwrap();
    fs::create_dir_all(dir.path().join("my dir/sub")).unwrap();
    fs::write(dir.path().join("my dir/sub file.txt"), "spaced file").unwrap();
    fs::write(dir.path().join("my dir/sub/nested.txt"), "nested ok").unwrap();
    fs::create_dir_all(dir.path().join("C# Projects/nested")).unwrap();
    fs::write(dir.path().join("C# Projects/nested/file.txt"), "csharp ok").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let listing = srv.get("/my%20dir/").await;
    assert_eq!(listing.status, 200);
    let html = listing.body_str();
    assert!(
        !html.contains("%2520"),
        "HTML must not double-encode spaces: {html}"
    );
    assert!(
        html.contains("href=\"/my%20dir/sub%20file.txt\""),
        "missing encoded file href: {html}"
    );
    assert!(
        html.contains("href=\"/my%20dir/sub/\""),
        "missing encoded subdir href: {html}"
    );

    let file = srv.get("/my%20dir/sub%20file.txt").await;
    assert_eq!(file.status, 200);
    assert_eq!(file.body_str(), "spaced file");

    let sub = srv.get("/my%20dir/sub/").await;
    assert_eq!(sub.status, 200);
    let sub_html = sub.body_str();
    assert!(
        sub_html.contains("href=\"/my%20dir/\""),
        "parent .. link must be percent-encoded: {sub_html}"
    );
    assert!(
        sub_html.contains("href=\"/my%20dir/sub/nested.txt\""),
        "nested file link must not double-encode: {sub_html}"
    );
    let nested = srv.get("/my%20dir/sub/nested.txt").await;
    assert_eq!(nested.status, 200);
    assert_eq!(nested.body_str(), "nested ok");

    let json = srv.get("/my%20dir/sub/?output=json").await;
    assert_eq!(json.status, 200);
    let parsed: serde_json::Value = serde_json::from_slice(&json.body).unwrap();
    assert_eq!(parsed["current_path"], "/my dir/sub/");
    assert_eq!(parsed["parent_path"], "/my dir/");
    assert_eq!(parsed["files"][0]["path"], "/my dir/sub/nested.txt");

    let term = srv.get("/my%20dir/sub/?output=terminal").await;
    assert_eq!(term.status, 200);
    let term_str = term.body_str();
    assert!(
        term_str.contains("Current directory: /my dir/sub/"),
        "expected decoded current_path in terminal output: {term_str}"
    );
    assert!(
        term_str.contains("Parent directory: /my dir/"),
        "expected decoded parent_path in terminal output: {term_str}"
    );

    let csharp = srv.get("/C%23%20Projects/nested/").await;
    assert_eq!(csharp.status, 200);
    let cs_html = csharp.body_str();
    assert!(
        !cs_html.contains("%2523") && !cs_html.contains("%2520"),
        "HTML must not double-encode special chars: {cs_html}"
    );
    assert!(
        cs_html.contains("href=\"/C%23%20Projects/\""),
        "expected encoded parent href: {cs_html}"
    );
    assert!(
        cs_html.contains("href=\"/C%23%20Projects/nested/file.txt\""),
        "expected encoded file href: {cs_html}"
    );
    let cs_file = srv.get("/C%23%20Projects/nested/file.txt").await;
    assert_eq!(cs_file.status, 200);
    assert_eq!(cs_file.body_str(), "csharp ok");

    let _ = srv.stop().await;
}

#[tokio::test]
async fn force_download_sends_content_disposition_for_non_ascii_and_non_utf8_names() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("café.html"), "<p>cafe</p>").unwrap();
    #[cfg(unix)]
    {
        use std::ffi::OsStr;
        use std::os::unix::ffi::OsStrExt;
        fs::write(dir.path().join("a\"b\\c.html"), "<p>escaped</p>").unwrap();
        fs::write(
            dir.path().join(OsStr::from_bytes(b"bad\xff.html")),
            "<p>raw</p>",
        )
        .unwrap();
    }

    let mut cfg = base_config(&dir);
    cfg.force_download_extensions = vec!["html".to_owned()];
    let srv = TestServer::start(cfg, None).await;

    let cafe = srv.get("/caf%C3%A9.html").await;
    assert_eq!(cafe.status, 200);
    assert_eq!(
        cafe.header("content-disposition"),
        Some("attachment; filename=\"café.html\""),
        "non-ASCII UTF-8 filename must send Content-Disposition"
    );

    #[cfg(unix)]
    {
        let escaped = srv.get("/a%22b%5Cc.html").await;
        assert_eq!(escaped.status, 200);
        assert_eq!(
            escaped.header("content-disposition"),
            Some("attachment; filename=\"a\\\"b\\\\c.html\"")
        );

        let raw = srv.get("/bad%FF.html").await;
        assert_eq!(raw.status, 200);
        let cd = raw
            .header("content-disposition")
            .expect("non-UTF-8 filename must send Content-Disposition");
        assert!(
            cd.starts_with("attachment; filename=\"") && cd.ends_with('"'),
            "unexpected Content-Disposition: {cd:?}"
        );
    }

    let _ = srv.stop().await;
}

#[test]
fn format_content_disposition_escapes_quotes_and_backslashes() {
    use std::ffi::OsStr;
    assert_eq!(
        handlers::format_content_disposition(OsStr::new("a\"b\\c.html")),
        br#"attachment; filename="a\"b\\c.html""#
    );
}

#[tokio::test]
async fn non_ascii_redirect_location_percent_encodes_instead_of_500() {
    let dir = TempDir::new().unwrap();
    let engine =
        RedirectEngine::from_str("/old/* /new/* temporary\n/legacy /café permanent\n").unwrap();
    let srv = TestServer::start(base_config(&dir), Some(engine)).await;

    let wildcard = srv.get("/old/caf%C3%A9").await;
    assert_eq!(wildcard.status, 302);
    assert_eq!(wildcard.header("location"), Some("/new/caf%C3%A9"));

    let direct = srv.get("/legacy").await;
    assert_eq!(direct.status, 301);
    assert_eq!(direct.header("location"), Some("/caf%C3%A9"));

    let _ = srv.stop().await;
}

#[tokio::test]
async fn parent_url_collapses_duplicate_slashes() {
    assert_eq!(handlers::parent_url("/", "//sub/README.md"), "/sub/");
    assert_eq!(handlers::parent_url("/", "//sub/nested/"), "/sub/");
    assert_eq!(handlers::parent_url("/", "//sub/"), "/");
    assert_eq!(handlers::parent_url("/", "//"), "");

    let dir = TempDir::new().unwrap();
    fs::create_dir_all(dir.path().join("sub/nested")).unwrap();
    fs::write(dir.path().join("sub/README.md"), "# Sub").unwrap();
    fs::write(dir.path().join("sub/nested/item.txt"), "hi").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let nested = srv.get("//sub/nested/").await;
    assert_eq!(nested.status, 200);
    let html = nested.body_str();
    assert!(
        html.contains("href=\"/sub/\""),
        "expected cleaned parent href: {html}"
    );
    assert!(
        !html.contains("href=\"//"),
        "parent href must not be scheme-relative: {html}"
    );

    let readme = srv.get("//sub/README.md").await;
    assert_eq!(readme.status, 200);
    assert!(
        !readme.body_str().contains("href=\"//"),
        "markdown response must not emit scheme-relative href"
    );

    let _ = srv.stop().await;
}

#[tokio::test]
async fn custom_css_exemption_handles_uncanonical_and_symlinked_roots() {
    let outer = TempDir::new().unwrap();
    let site = outer.path().join("site");
    fs::create_dir(&site).unwrap();
    fs::write(site.join("theme.css"), "body{color:red}").unwrap();
    fs::write(site.join("other.css"), "body{color:blue}").unwrap();

    // Uncanonicalized `/./` segments mirror `--path ./site --custom-css-file ./site/theme.css`.
    let mut rel_cfg = base_config(&outer);
    rel_cfg.path = format!("{}/.", site.display());
    rel_cfg.custom_css = format!("{}/./theme.css", site.display());
    rel_cfg.force_download_extensions = vec!["css".to_owned()];
    let srv = TestServer::start(rel_cfg, None).await;

    let theme = srv.get("/theme.css").await;
    assert_eq!(theme.status, 200);
    assert!(
        theme.header("content-disposition").is_none(),
        "uncanonicalized custom CSS path must be exempt from force-download"
    );
    let other = srv.get("/other.css").await;
    assert_eq!(
        other.header("content-disposition"),
        Some("attachment; filename=\"other.css\"")
    );
    let _ = srv.stop().await;

    #[cfg(unix)]
    {
        let link = outer.path().join("site-link");
        std::os::unix::fs::symlink(&site, &link).unwrap();

        let mut sym_cfg = base_config(&outer);
        sym_cfg.path = link.to_string_lossy().into_owned();
        sym_cfg.custom_css = link.join("theme.css").to_string_lossy().into_owned();
        sym_cfg.force_download_extensions = vec!["css".to_owned()];
        let sym_srv = TestServer::start(sym_cfg, None).await;

        let sym_theme = sym_srv.get("/theme.css").await;
        assert_eq!(sym_theme.status, 200);
        assert!(
            sym_theme.header("content-disposition").is_none(),
            "custom CSS inside symlinked root must be exempt from force-download"
        );
        let sym_other = sym_srv.get("/other.css").await;
        assert_eq!(
            sym_other.header("content-disposition"),
            Some("attachment; filename=\"other.css\"")
        );
        let _ = sym_srv.stop().await;
    }
}

#[cfg(unix)]
#[tokio::test]
async fn fifo_returns_error_immediately_without_blocking() {
    use std::ffi::CString;
    use std::os::unix::ffi::OsStrExt;

    let dir = TempDir::new().unwrap();
    for name in ["pipe.txt", "README.md"] {
        let fifo_path = dir.path().join(name);
        let c_path = CString::new(fifo_path.as_os_str().as_bytes()).unwrap();
        let rc = unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) };
        assert_eq!(rc, 0, "mkfifo failed for {name}");
    }

    let srv = TestServer::start(base_config(&dir), None).await;

    for target in ["/pipe.txt", "/README.md"] {
        let resp = tokio::time::timeout(Duration::from_secs(2), srv.get(target))
            .await
            .unwrap_or_else(|_| panic!("request to FIFO {target} hung"));
        assert!(
            resp.status == 404 || resp.status == 500,
            "FIFO {target} should return 404 or 500, got {}",
            resp.status
        );
    }

    let _ = srv.stop().await;
}

#[tokio::test]
async fn multi_header_accept_encoding_honors_rfc9110() {
    let dir = TempDir::new().unwrap();
    let payload = "multi-header gzip line!\n".repeat(120);
    fs::write(dir.path().join("doc.txt"), &payload).unwrap();

    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    let srv = TestServer::start(cfg, None).await;

    let accepted = srv
        .request(
            "GET",
            "/doc.txt",
            &[("Accept-Encoding", "br"), ("Accept-Encoding", "gzip")],
        )
        .await;
    assert_eq!(accepted.status, 200);
    assert_eq!(accepted.header("content-encoding"), Some("gzip"));
    let mut decoder = GzDecoder::new(accepted.body.as_slice());
    let mut text = String::new();
    decoder.read_to_string(&mut text).unwrap();
    assert_eq!(text, payload);

    let rejected = srv
        .request(
            "GET",
            "/doc.txt",
            &[("Accept-Encoding", "gzip"), ("Accept-Encoding", "gzip;q=0")],
        )
        .await;
    assert_eq!(rejected.status, 200);
    assert!(
        rejected.header("content-encoding").is_none(),
        "explicit gzip;q=0 in a second header line must disable gzip"
    );
    assert_eq!(rejected.body_str(), payload);

    let _ = srv.stop().await;
}

#[tokio::test]
async fn large_gzip_response_bounds_etag_by_compressed_size_and_streams_overflow() {
    let dir = TempDir::new().unwrap();
    let compressible = "streaming gzip payload line 0123456789abcdef\n".repeat(6000);
    assert!(compressible.len() > 200 * 1024);
    fs::write(dir.path().join("compressible.txt"), &compressible).unwrap();

    // Generate deterministic incompressible ASCII text so compressed output exceeds 4096 bytes.
    let mut state: u64 = 0x9e37_79b9_7f4a_7c15;
    let alphabet = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";
    let mut incompressible = String::with_capacity(128 * 1024);
    for _ in 0..(128 * 1024) {
        state = state
            .wrapping_mul(6364136223846793005)
            .wrapping_add(1442695040888963407);
        let idx = ((state >> 58) & 0x3f) as usize;
        incompressible.push(char::from(alphabet[idx]));
    }
    fs::write(dir.path().join("incompressible.txt"), &incompressible).unwrap();

    let mut small_incompressible = String::with_capacity(8 * 1024);
    for _ in 0..(8 * 1024) {
        state = state
            .wrapping_mul(6364136223846793005)
            .wrapping_add(1442695040888963407);
        let idx = ((state >> 58) & 0x3f) as usize;
        small_incompressible.push(char::from(alphabet[idx]));
    }
    fs::write(dir.path().join("small-incomp.txt"), &small_incompressible).unwrap();

    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    cfg.etag_max_size = "4096".to_owned();
    cfg.etag_max_size_bytes = 4096;
    let srv = TestServer::start(cfg, None).await;

    // 1. Raw > 4096 but gzip-compressed <= 4096: must get outer ETag and 304 support.
    let comp_resp = srv
        .request("GET", "/compressible.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(comp_resp.status, 200);
    assert_eq!(comp_resp.header("content-encoding"), Some("gzip"));
    assert_eq!(comp_resp.header("vary"), Some("Accept-Encoding"));
    assert!(comp_resp.header("accept-ranges").is_none());
    assert!(
        comp_resp.body.len() <= 4096,
        "expected compressed size <= 4096, got {}",
        comp_resp.body.len()
    );
    let expected_etag = compute_strong_etag(&comp_resp.body);
    assert_eq!(
        comp_resp.header("etag"),
        Some(expected_etag.as_str()),
        "compressible file fitting within compressed etag limit must set ETag"
    );
    assert_eq!(
        comp_resp.header("content-length"),
        Some(comp_resp.body.len().to_string().as_str())
    );
    let mut comp_decoder = flate2::bufread::GzDecoder::new(comp_resp.body.as_slice());
    let mut comp_decoded = String::new();
    comp_decoder.read_to_string(&mut comp_decoded).unwrap();
    assert_eq!(comp_decoded, compressible);

    let comp_304 = srv
        .request(
            "GET",
            "/compressible.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-None-Match", &expected_etag),
            ],
        )
        .await;
    assert_eq!(comp_304.status, 304);
    assert!(comp_304.body.is_empty());

    // 2. Compressed > 4096: must stream chunked single-member gzip without ETag.
    for (path, expected) in [
        ("/incompressible.txt", &incompressible),
        ("/small-incomp.txt", &small_incompressible),
    ] {
        let resp = srv
            .request("GET", path, &[("Accept-Encoding", "gzip")])
            .await;
        assert_eq!(resp.status, 200, "path {path}");
        assert_eq!(resp.header("content-encoding"), Some("gzip"));
        assert_eq!(resp.header("vary"), Some("Accept-Encoding"));
        assert!(resp.header("accept-ranges").is_none());
        assert!(
            resp.header("etag").is_none(),
            "compressed output over etag_max_size_bytes must not set ETag for {path}"
        );
        assert_eq!(
            resp.header("transfer-encoding"),
            Some("chunked"),
            "over-limit gzip response must stream chunked for {path}"
        );
        assert!(resp.header("content-length").is_none());

        let mut decoder = flate2::bufread::GzDecoder::new(resp.body.as_slice());
        let mut decoded = String::new();
        decoder.read_to_string(&mut decoded).unwrap();
        assert_eq!(&decoded, expected);
        assert!(
            decoder.get_ref().is_empty(),
            "expected single gzip member with zero trailing bytes for {path}, got {}",
            decoder.get_ref().len()
        );
    }

    let _ = srv.stop().await;

    // 3. Also verify streaming chunked gzip when ETag is disabled.
    let mut no_etag_cfg = base_config(&dir);
    no_etag_cfg.gzip_enabled = true;
    no_etag_cfg.etag_disabled = true;
    let no_etag_srv = TestServer::start(no_etag_cfg, None).await;
    let no_etag_resp = no_etag_srv
        .request("GET", "/compressible.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(no_etag_resp.status, 200);
    assert_eq!(no_etag_resp.header("content-encoding"), Some("gzip"));
    assert_eq!(no_etag_resp.header("transfer-encoding"), Some("chunked"));
    assert!(no_etag_resp.header("content-length").is_none());
    assert!(no_etag_resp.header("etag").is_none());
    let mut no_etag_decoder = flate2::bufread::GzDecoder::new(no_etag_resp.body.as_slice());
    let mut no_etag_decoded = String::new();
    no_etag_decoder
        .read_to_string(&mut no_etag_decoded)
        .unwrap();
    assert_eq!(no_etag_decoded, compressible);
    assert!(no_etag_decoder.get_ref().is_empty());
    let _ = no_etag_srv.stop().await;
}

#[test]
fn accept_backoff_doubles_caps_resets_and_rate_limits_warnings() {
    let mut backoff = AcceptBackoff::new();
    let t0 = Instant::now();

    let (d1, w1) = backoff.on_error(t0);
    assert_eq!(d1, Duration::from_millis(5));
    assert_eq!(w1, Some(0));

    let (d2, w2) = backoff.on_error(t0 + Duration::from_millis(10));
    assert_eq!(d2, Duration::from_millis(10));
    assert_eq!(w2, None);

    let (d3, w3) = backoff.on_error(t0 + Duration::from_millis(30));
    assert_eq!(d3, Duration::from_millis(20));
    assert_eq!(w3, None);

    // Advance past the 1s cap and past the warning interval.
    let mut last_delay = d3;
    for _ in 0..8 {
        let (d, _) = backoff.on_error(t0 + Duration::from_millis(50));
        last_delay = d;
    }
    assert_eq!(last_delay, ACCEPT_BACKOFF_MAX);

    let (capped, w_after) = backoff.on_error(t0 + ACCEPT_WARN_INTERVAL);
    assert_eq!(capped, ACCEPT_BACKOFF_MAX);
    assert_eq!(w_after, Some(10));

    // Accumulate suppressed errors in the current burst, then recover via reset().
    assert_eq!(
        backoff
            .on_error(t0 + ACCEPT_WARN_INTERVAL + Duration::from_millis(10))
            .1,
        None
    );
    assert_eq!(
        backoff
            .on_error(t0 + ACCEPT_WARN_INTERVAL + Duration::from_millis(20))
            .1,
        None
    );

    backoff.reset();
    let (after_reset, w_after_reset) = backoff.on_error(t0 + ACCEPT_WARN_INTERVAL * 2);
    assert_eq!(after_reset, ACCEPT_BACKOFF_INITIAL);
    assert_eq!(
        w_after_reset,
        Some(0),
        "reset must clear suppressed count from a resolved burst"
    );
}

#[test]
fn startup_banner_cleans_dot_slash_redirections_path() {
    let engine = RedirectEngine::from_str("/a /b temporary\n").unwrap();
    let cfg = Config {
        path: "./".to_owned(),
        ..Config::default()
    };
    let logger = Arc::new(RecordingLogger::default());
    let srv = Server::new(cfg, Some(engine), logger.clone());
    srv.print_startup();
    let logs = logger.snapshot();
    assert!(
        logs.iter()
            .any(|l| l.contains("Redirections enabled from \"_redirections\"")),
        "expected cleaned \"_redirections\" path in startup logs: {logs:?}"
    );
}

async fn connect_small_window(addr: SocketAddr) -> TcpStream {
    let connect_addr = loopback_connect_addr(addr);
    let domain = if connect_addr.is_ipv6() {
        Domain::IPV6
    } else {
        Domain::IPV4
    };
    let sock = Socket::new(domain, Type::STREAM, Some(Protocol::TCP)).unwrap();
    sock.set_recv_buffer_size(4096).unwrap();
    sock.connect(&connect_addr.into()).unwrap();
    sock.set_nonblocking(true).unwrap();
    TcpStream::from_std(std::net::TcpStream::from(sock)).unwrap()
}

#[test]
fn loopback_connect_addr_maps_unspecified_and_preserves_specific() {
    assert_eq!(
        loopback_connect_addr("0.0.0.0:8080".parse().unwrap()),
        "127.0.0.1:8080".parse().unwrap()
    );
    assert_eq!(
        loopback_connect_addr("[::]:8080".parse().unwrap()),
        "[::1]:8080".parse().unwrap()
    );
    assert_eq!(
        loopback_connect_addr("192.0.2.1:9000".parse().unwrap()),
        "192.0.2.1:9000".parse().unwrap()
    );
    assert_eq!(
        loopback_connect_addr("[2001:db8::1]:9000".parse().unwrap()),
        "[2001:db8::1]:9000".parse().unwrap()
    );
}

#[tokio::test]
async fn graceful_shutdown_drains_inflight_and_reports_timeout() {
    let dir = TempDir::new().unwrap();
    let payload = vec![b'z'; 4 * 1024 * 1024];
    fs::write(dir.path().join("big.bin"), &payload).unwrap();

    // Part 1: active in-flight response completes cleanly during graceful shutdown.
    let mut cfg = base_config(&dir);
    cfg.etag_disabled = true;
    let logger = Arc::new(RecordingLogger::default());
    let server = Server::new(cfg.clone(), None, logger.clone());
    let (listener, addr) = server.bind().await.unwrap();
    let (tx, rx) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve_with_shutdown(
                listener,
                async move {
                    let _ = rx.await;
                },
                Duration::from_secs(5),
            )
            .await
    });

    let mut stream = connect_small_window(addr).await;

    stream
        .write_all(b"GET /big.bin HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut first_buf = vec![0_u8; 256];
    let n = stream.read(&mut first_buf).await.unwrap();
    assert!(n > 0, "expected response to begin streaming");
    assert!(
        String::from_utf8_lossy(&first_buf[..n]).starts_with("HTTP/1.1 200 OK"),
        "expected 200 OK response header"
    );

    let _ = tx.send(());
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert!(
        !task.is_finished(),
        "server should wait for in-flight response to finish before closing"
    );

    let mut full_raw = first_buf[..n].to_vec();
    stream.read_to_end(&mut full_raw).await.unwrap();
    let resp = parse_http_response(&full_raw);
    assert_eq!(resp.status, 200);
    assert_eq!(resp.body.len(), payload.len());
    assert_eq!(resp.body, payload);

    task.await
        .expect("server task panicked")
        .expect("graceful drain should succeed");

    // Part 2: stalled in-flight response exceeds drain_timeout and returns ShutdownTimeout.
    let logger2 = Arc::new(RecordingLogger::default());
    let server2 = Server::new(cfg, None, logger2);
    let (listener2, addr2) = server2.bind().await.unwrap();
    let (tx2, rx2) = oneshot::channel();
    let drain_timeout = Duration::from_millis(80);
    let task2 = tokio::spawn(async move {
        server2
            .serve_with_shutdown(
                listener2,
                async move {
                    let _ = rx2.await;
                },
                drain_timeout,
            )
            .await
    });

    let mut stream2 = connect_small_window(addr2).await;
    stream2
        .write_all(b"GET /big.bin HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut buf2 = vec![0_u8; 256];
    let n2 = stream2.read(&mut buf2).await.unwrap();
    assert!(n2 > 0, "expected second response to begin streaming");

    // Stop reading so the remaining 4 MiB response stalls past drain_timeout.
    let _ = tx2.send(());

    let result = task2.await.expect("server2 task panicked");
    assert!(
        matches!(result, Err(ServerError::ShutdownTimeout(d)) if d == drain_timeout),
        "expected ShutdownTimeout({drain_timeout:?}), got {result:?}"
    );
    drop(stream2);
}

#[cfg(unix)]
#[tokio::test]
async fn non_utf8_directory_emits_percent_encoded_hrefs_and_parent_links() {
    use std::ffi::OsStr;
    use std::os::unix::ffi::OsStrExt;

    let dir = TempDir::new().unwrap();
    let bad_dir = dir.path().join(OsStr::from_bytes(b"bad\xffdir"));
    fs::create_dir_all(bad_dir.join("sub")).unwrap();
    fs::write(bad_dir.join("hello.txt"), "hello-in-bad-dir").unwrap();
    fs::write(bad_dir.join("README.md"), "# Raw Dir Readme").unwrap();
    fs::write(bad_dir.join("sub/leaf.txt"), "leaf-ok").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let listing = srv.get("/bad%FFdir/").await;
    assert_eq!(listing.status, 200);
    let html = listing.body_str();
    assert!(
        !html.contains("%EF%BF%BD"),
        "non-UTF-8 directory listing must not emit replacement-char hrefs: {html}"
    );
    assert!(
        html.contains("href=\"/bad%FFdir/hello.txt\""),
        "expected raw percent-encoded file href: {html}"
    );
    assert!(
        html.contains("href=\"/bad%FFdir/sub/\""),
        "expected raw percent-encoded subdir href: {html}"
    );
    assert!(
        html.contains("href=\"/bad%FFdir/README.md\""),
        "expected raw percent-encoded README href: {html}"
    );

    let file = srv.get("/bad%FFdir/hello.txt").await;
    assert_eq!(file.status, 200);
    assert_eq!(file.body_str(), "hello-in-bad-dir");

    let sub = srv.get("/bad%FFdir/sub/").await;
    assert_eq!(sub.status, 200);
    let sub_html = sub.body_str();
    assert!(
        !sub_html.contains("%EF%BF%BD"),
        "nested listing must not emit replacement-char hrefs: {sub_html}"
    );
    assert!(
        sub_html.contains("href=\"/bad%FFdir/\""),
        "parent .. link must percent-encode raw directory bytes: {sub_html}"
    );
    assert!(
        sub_html.contains("href=\"/bad%FFdir/sub/leaf.txt\""),
        "nested file link must percent-encode raw directory bytes: {sub_html}"
    );

    let readme = srv.get("/bad%FFdir/README.md").await;
    assert_eq!(readme.status, 200);
    assert_eq!(
        readme.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert!(readme.body_str().contains("Raw Dir Readme"));
    assert!(!readme.body_str().contains("%EF%BF%BD"));

    let json = srv.get("/bad%FFdir/?output=json").await;
    assert_eq!(json.status, 200);
    let parsed: serde_json::Value = serde_json::from_slice(&json.body).unwrap();
    assert_eq!(parsed["current_path"], "/bad\u{fffd}dir/");
    assert_eq!(parsed["parent_path"], "/");

    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn hardlinks_to_hidden_files_across_subdirs_and_execute_only_dirs() {
    use std::os::unix::fs::PermissionsExt;

    let dir = TempDir::new().unwrap();
    let sub = dir.path().join("sub");
    let other = dir.path().join("other");
    let hidden_dir = dir.path().join(".http-server-secret");
    let exec_only = dir.path().join("exec_only");
    fs::create_dir_all(&sub).unwrap();
    fs::create_dir_all(&other).unwrap();
    fs::create_dir_all(&hidden_dir).unwrap();
    fs::create_dir_all(&exec_only).unwrap();

    fs::write(sub.join(".http-server.yaml"), "secret: 1").unwrap();
    fs::hard_link(sub.join(".http-server.yaml"), other.join("public.txt")).unwrap();

    fs::write(hidden_dir.join("inside.txt"), "secret-dir-file").unwrap();
    fs::hard_link(
        hidden_dir.join("inside.txt"),
        other.join("from-hidden-dir.txt"),
    )
    .unwrap();

    fs::write(sub.join("normal.txt"), "shared-normal").unwrap();
    fs::hard_link(sub.join("normal.txt"), other.join("normal-link.txt")).unwrap();

    fs::write(exec_only.join("single.txt"), "exec-only-single").unwrap();
    fs::hard_link(sub.join("normal.txt"), exec_only.join("linked.txt")).unwrap();
    fs::set_permissions(&exec_only, fs::Permissions::from_mode(0o111)).unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let cross_hidden = srv.get("/other/public.txt").await;
    assert_eq!(
        cross_hidden.status, 404,
        "hardlink to hidden file in sibling subdir must return 404"
    );

    let from_hidden_dir = srv.get("/other/from-hidden-dir.txt").await;
    assert_eq!(
        from_hidden_dir.status, 404,
        "hardlink to file inside hidden dir must return 404"
    );

    let normal_link = srv.get("/other/normal-link.txt").await;
    assert_eq!(normal_link.status, 200);
    assert_eq!(normal_link.body_str(), "shared-normal");

    let exec_single = srv.get("/exec_only/single.txt").await;
    assert_eq!(
        exec_single.status, 200,
        "execute-only parent dir must not cause 500 for normal nlink==1 file"
    );
    assert_eq!(exec_single.body_str(), "exec-only-single");

    let exec_linked = srv.get("/exec_only/linked.txt").await;
    assert_eq!(
        exec_linked.status, 200,
        "execute-only parent dir must not cause 500 when scanning hardlinked file"
    );
    assert_eq!(exec_linked.body_str(), "shared-normal");

    let _ = srv.stop().await;
    fs::set_permissions(&exec_only, fs::Permissions::from_mode(0o755)).unwrap();
}

#[cfg(unix)]
#[tokio::test]
async fn markdown_symlink_checks_requested_name_not_target() {
    let dir = TempDir::new().unwrap();
    fs::create_dir(dir.path().join("real")).unwrap();
    fs::write(dir.path().join("notes.txt"), "# Target Heading").unwrap();
    fs::write(dir.path().join("real/README.md"), "# Real Heading").unwrap();
    std::os::unix::fs::symlink(dir.path().join("notes.txt"), dir.path().join("README.md")).unwrap();
    std::os::unix::fs::symlink(dir.path().join("notes.txt"), dir.path().join("doc.md")).unwrap();
    std::os::unix::fs::symlink(
        dir.path().join("real/README.md"),
        dir.path().join("raw.txt"),
    )
    .unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;

    let readme_link = srv.get("/README.md").await;
    assert_eq!(readme_link.status, 200);
    assert_eq!(
        readme_link.header("content-type"),
        Some("text/html; charset=utf-8"),
        "README.md symlink to .txt target should render as Markdown"
    );
    assert!(readme_link.body_str().contains("Target Heading"));

    let raw_link = srv.get("/raw.txt").await;
    assert_eq!(raw_link.status, 200);
    assert_ne!(
        raw_link.header("content-type"),
        Some("text/html; charset=utf-8"),
        "non-markdown symlink to README.md target must not render as HTML"
    );
    assert_eq!(raw_link.body_str(), "# Real Heading");
    let _ = srv.stop().await;

    let mut full_cfg = base_config(&dir);
    full_cfg.full_markdown_render = true;
    let full_srv = TestServer::start(full_cfg, None).await;
    let doc_link = full_srv.get("/doc.md").await;
    assert_eq!(doc_link.status, 200);
    assert_eq!(
        doc_link.header("content-type"),
        Some("text/html; charset=utf-8"),
        "doc.md symlink to .txt target should render under full_markdown_render"
    );
    assert!(doc_link.body_str().contains("Target Heading"));

    let raw_full = full_srv.get("/raw.txt").await;
    assert_eq!(raw_full.status, 200);
    assert_ne!(
        raw_full.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert_eq!(raw_full.body_str(), "# Real Heading");
    let _ = full_srv.stop().await;
}

#[test]
fn ensure_vary_accept_encoding_preserves_multiple_vary_headers() {
    use http::HeaderMap;
    use http::header::{HeaderValue, VARY};

    let mut headers = HeaderMap::new();
    headers.append(VARY, HeaderValue::from_static("Origin"));
    headers.append(VARY, HeaderValue::from_static("Accept-Language"));

    middleware::ensure_vary_accept_encoding(&mut headers);
    let values: Vec<&str> = headers
        .get_all(VARY)
        .iter()
        .map(|v| v.to_str().unwrap())
        .collect();
    let joined = values.join(", ");
    assert!(joined.contains("Origin"), "lost Origin: {values:?}");
    assert!(
        joined.contains("Accept-Language"),
        "lost Accept-Language: {values:?}"
    );
    assert!(
        joined.contains("Accept-Encoding"),
        "missing Accept-Encoding: {values:?}"
    );

    // Calling again must not duplicate Accept-Encoding.
    let count_before = headers.get_all(VARY).iter().count();
    middleware::ensure_vary_accept_encoding(&mut headers);
    assert_eq!(headers.get_all(VARY).iter().count(), count_before);
}

#[test]
fn write_timestamped_lines_avoids_trailing_blank_line() {
    let mut single = Vec::new();
    write_timestamped_lines(&mut single, "hello\n").unwrap();
    let single_str = String::from_utf8(single).unwrap();
    assert_eq!(
        single_str.lines().count(),
        1,
        "trailing newline must not emit an extra blank timestamped line: {single_str:?}"
    );
    assert!(single_str.ends_with(" hello\n"));

    let mut multi = Vec::new();
    write_timestamped_lines(&mut multi, "first\nsecond\n").unwrap();
    let multi_str = String::from_utf8(multi).unwrap();
    assert_eq!(
        multi_str.lines().count(),
        2,
        "expected 2 timestamped lines: {multi_str:?}"
    );
}

#[tokio::test]
async fn jwt_auth_non_utf8_authorization_header_beats_query_token() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("data.txt"), "secret-data").unwrap();
    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);
    let mut cfg = base_config(&dir);
    cfg.jwt_signing_key = key.to_owned();
    let srv = TestServer::start(cfg, None).await;

    let target = format!("/data.txt?token={token}");
    assert_eq!(srv.get(&target).await.status, 200);
    for header in [b"Bearer bad\xfftoken".as_slice(), b"\xff".as_slice()] {
        let resp = srv
            .request_raw_headers("GET", &target, &[("Authorization", header)])
            .await;
        assert_eq!(resp.status, 401);
        assert_eq!(resp.header("cache-control"), Some("private, no-store"));
    }
    let _ = srv.stop().await;
}

#[tokio::test]
async fn streaming_gzip_buffer_up_to_returns_streaming_before_eof() {
    let mut s: u64 = 0x9e37_79b9_7f4a_7c15;
    let payload: Vec<u8> = (0..256 * 1024)
        .map(|_| {
            s = s
                .wrapping_mul(6364136223846793005)
                .wrapping_add(1442695040888963407);
            (s >> 56) as u8
        })
        .collect();
    let total = payload.len() as u64;
    let dir = TempDir::new().unwrap();
    let path = dir.path().join("incompressible.bin");
    fs::write(&path, &payload).unwrap();
    let file = tokio::fs::File::open(&path).await.unwrap();
    let file_body =
        body::ResponseBody::FileRange(body::FileRangeBody::new(file, 0, total).await.unwrap());
    let bytes_body = body::ResponseBody::Bytes(bytes::Bytes::from(payload.clone()));

    for (label, input) in [("file", file_body), ("bytes", bytes_body)] {
        let body::GzipOutcome::Streaming(stream) =
            body::StreamingGzipBody::buffer_up_to(input, 4096)
                .await
                .unwrap()
        else {
            panic!("{label}: expected GzipOutcome::Streaming");
        };
        assert!(stream.has_active_encoder(), "{label}: active encoder");
        let rem = stream.remaining_input_len().expect("remaining input");
        assert!(rem > 0 && rem < total, "{label}: rem={rem}, total={total}");

        let gz = body::ResponseBody::Gzip(stream)
            .collect_bytes()
            .await
            .unwrap();
        let mut dec = flate2::bufread::GzDecoder::new(gz.as_ref());
        let mut out = Vec::new();
        dec.read_to_end(&mut out).unwrap();
        assert_eq!(out, payload, "{label}: decoded mismatch");
        assert!(dec.get_ref().is_empty(), "{label}: trailing gzip bytes");
    }
}

#[tokio::test]
async fn file_etag_preconditions_range_and_head_ignore_range() {
    let dir = TempDir::new().unwrap();
    let content = b"0123456789abcdef";
    fs::write(dir.path().join("data.txt"), content).unwrap();
    let srv = TestServer::start(base_config(&dir), None).await;
    let file_etag = compute_strong_etag(content);

    // If-Match passes with matching strong ETag and fails with 412 otherwise.
    let if_match_ok = srv
        .request("GET", "/data.txt", &[("If-Match", &file_etag)])
        .await;
    assert_eq!(if_match_ok.status, 200);
    assert_eq!(if_match_ok.header("etag"), Some(file_etag.as_str()));

    let if_match_bad = srv
        .request("GET", "/data.txt", &[("If-Match", "\"stale\"")])
        .await;
    assert_eq!(if_match_bad.status, 412);
    assert_eq!(
        if_match_bad.header("x-content-type-options"),
        Some("nosniff")
    );

    // If-None-Match honors weak ETag, comma-separated lists, '*', and multiple headers.
    let weak = format!("W/{file_etag}");
    for hdrs in [
        vec![("If-None-Match", weak.as_str())],
        vec![("If-None-Match", "\"other\""), ("If-None-Match", &weak)],
        vec![("If-None-Match", "*")],
    ] {
        let resp = srv.request("GET", "/data.txt", &hdrs).await;
        assert_eq!(resp.status, 304, "headers {hdrs:?}");
        assert_eq!(resp.header("etag"), Some(file_etag.as_str()));
    }

    // If-Range honors matching strong ETag and falls back to 200 for weak or stale ETag.
    let if_range_ok = srv
        .request(
            "GET",
            "/data.txt",
            &[("Range", "bytes=2-5"), ("If-Range", &file_etag)],
        )
        .await;
    assert_eq!(if_range_ok.status, 206);
    assert_eq!(if_range_ok.body, b"2345");
    assert_eq!(
        if_range_ok.header("etag"),
        Some(file_etag.as_str()),
        "206 response must keep full-file identity ETag"
    );

    let if_range_weak = srv
        .request(
            "GET",
            "/data.txt",
            &[("Range", "bytes=2-5"), ("If-Range", &weak)],
        )
        .await;
    assert_eq!(if_range_weak.status, 200);
    assert_eq!(if_range_weak.body, content);

    // Multipart 206 must also keep the full-file identity ETag.
    let multi = srv
        .request("GET", "/data.txt", &[("Range", "bytes=0-1, 10-12")])
        .await;
    assert_eq!(multi.status, 206);
    assert_eq!(
        multi.header("etag"),
        Some(file_etag.as_str()),
        "multipart 206 must keep full-file identity ETag"
    );

    // HEAD ignores Range (both satisfiable and unsatisfiable).
    for range_hdr in ["bytes=2-5", "bytes=50-60"] {
        let head = srv
            .request("HEAD", "/data.txt", &[("Range", range_hdr)])
            .await;
        assert_eq!(head.status, 200, "HEAD with Range: {range_hdr}");
        assert_eq!(head.header("content-length"), Some("16"));
        assert!(head.header("content-range").is_none());
        assert_eq!(head.header("etag"), Some(file_etag.as_str()));
        assert!(head.body.is_empty());
    }

    let _ = srv.stop().await;
}

#[tokio::test]
async fn gzip_head_without_etag_and_outer_if_none_match_weak_multi_header() {
    let dir = TempDir::new().unwrap();
    let text = "compressible gzip line!\n".repeat(120);
    fs::write(dir.path().join("doc.txt"), &text).unwrap();

    // With gzip enabled and ETag disabled, HEAD drops Content-Length and Accept-Ranges.
    let mut no_etag_cfg = base_config(&dir);
    no_etag_cfg.gzip_enabled = true;
    no_etag_cfg.etag_disabled = true;
    let no_etag_srv = TestServer::start(no_etag_cfg, None).await;
    let head = no_etag_srv
        .request("HEAD", "/doc.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(head.status, 200);
    assert_eq!(head.header("vary"), Some("Accept-Encoding"));
    assert_eq!(head.header("content-encoding"), Some("gzip"));
    assert!(head.header("accept-ranges").is_none());
    assert!(head.header("content-length").is_none());
    assert!(head.header("etag").is_none());
    assert!(head.body.is_empty());
    let _ = no_etag_srv.stop().await;

    // Outer ETag layer honors weak ETag and multiple If-None-Match headers.
    let mut gz_cfg = base_config(&dir);
    gz_cfg.gzip_enabled = true;
    let gz_srv = TestServer::start(gz_cfg, None).await;
    let gz = gz_srv
        .request("GET", "/doc.txt", &[("Accept-Encoding", "gzip")])
        .await;
    let wire_etag = gz.header("etag").unwrap().to_owned();
    let weak_wire = format!("W/{wire_etag}");
    let not_mod = gz_srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-None-Match", "\"other\""),
                ("If-None-Match", &weak_wire),
            ],
        )
        .await;
    assert_eq!(not_mod.status, 304);
    assert!(not_mod.body.is_empty());
    let _ = gz_srv.stop().await;
}

#[tokio::test]
async fn output_html_renders_listing_and_security_headers_and_404_bodies() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("alpha.txt"), "hello").unwrap();
    fs::write(dir.path().join(".http-server.yaml"), "secret: 1").unwrap();
    let custom_404 = dir.path().join("custom404.html");
    fs::write(&custom_404, "<h1>nope</h1>").unwrap();

    let mut cfg = base_config(&dir);
    cfg.path_prefix = "/app/".to_owned();
    let srv = TestServer::start(cfg, None).await;

    for query in ["output=html", "output=HTML"] {
        let html = srv.get(&format!("/app/?{query}")).await;
        assert_eq!(html.status, 200, "query {query}");
        assert_eq!(
            html.header("content-type"),
            Some("text/html; charset=utf-8")
        );
        assert_eq!(html.header("x-content-type-options"), Some("nosniff"));
        assert!(html.body_str().contains("alpha.txt"));
    }

    let file = srv.get("/app/alpha.txt").await;
    assert_eq!(file.header("x-content-type-options"), Some("nosniff"));

    let asset = srv
        .get(&format!("/app/_/{}/assets/style.css", config::VERSION))
        .await;
    assert_eq!(asset.header("x-content-type-options"), Some("nosniff"));

    let missing_asset = srv
        .get(&format!("/app/_/{}/assets/missing.css", config::VERSION))
        .await;
    assert_eq!(missing_asset.status, 404);
    assert_eq!(missing_asset.body_str(), "404 page not found\n");
    assert_eq!(
        missing_asset.header("x-content-type-options"),
        Some("nosniff")
    );

    let out_of_prefix = srv.get("/outside").await;
    assert_eq!(out_of_prefix.status, 404);
    assert_eq!(out_of_prefix.body_str(), "404 page not found\n");
    assert_eq!(
        out_of_prefix.header("x-content-type-options"),
        Some("nosniff")
    );
    let _ = srv.stop().await;

    // With --custom-404 configured, forbidden private files (and symlink aliases) return the custom 404 page.
    #[cfg(unix)]
    std::os::unix::fs::symlink(
        dir.path().join(".http-server.yaml"),
        dir.path().join("alias-hidden.txt"),
    )
    .unwrap();
    let mut c404_cfg = base_config(&dir);
    c404_cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    c404_cfg.custom_not_found_status_code = 418;
    let c404_srv = TestServer::start(c404_cfg, None).await;
    for path in [
        "/missing.txt",
        "/.http-server.yaml",
        "/.HTTP-SERVER.YAML",
        #[cfg(unix)]
        "/alias-hidden.txt",
    ] {
        let resp = c404_srv.get(path).await;
        assert_eq!(resp.status, 418, "path {path}");
        assert_eq!(resp.body_str(), "<h1>nope</h1>", "path {path}");
        assert_eq!(resp.header("x-content-type-options"), Some("nosniff"));
    }
    let _ = c404_srv.stop().await;
}

#[test]
fn collapse_leading_slashes_handles_backslashes() {
    assert_eq!(
        middleware::collapse_leading_slashes("//evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("///evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("/\\evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("\\\\evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("\\/evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("/\\/evil.com/"),
        "/evil.com/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("\\evil.com/"),
        "/evil.com/"
    );
    assert_eq!(middleware::collapse_leading_slashes("/"), "/");
    assert_eq!(
        middleware::collapse_leading_slashes("/sub/dir/"),
        "/sub/dir/"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("/a\\b\tc\nd\re/?q=1\t2"),
        "/a%5Cb%09c%0Ad%0De/?q=1\t2"
    );
    assert_eq!(
        middleware::collapse_leading_slashes("//\t\nevil.com/"),
        "/%09%0Aevil.com/"
    );
}

#[test]
fn default_header_read_timeout_is_ten_seconds() {
    assert_eq!(DEFAULT_HEADER_READ_TIMEOUT, Duration::from_secs(10));
}

#[tokio::test]
async fn dot_segments_return_plain_404_before_auth_and_redirects() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("file.txt"), "hello").unwrap();
    let custom_404 = dir.path().join("404.html");
    fs::write(&custom_404, "<h1>secret 404</h1>").unwrap();

    let mut cfg = base_config(&dir);
    cfg.username = "alice".to_owned();
    cfg.password = "secret".to_owned();
    cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 418;
    let engine = RedirectEngine::from_str("/sub/../file.txt /leaked temporary\n").unwrap();
    let srv = TestServer::start(cfg, Some(engine)).await;

    for target in [
        "/./file.txt",
        "/sub/../file.txt",
        "/%2e/file.txt",
        "/%2e%2e/file.txt",
    ] {
        let resp = srv.get(target).await;
        assert_eq!(resp.status, 404, "target {target}");
        assert!(
            resp.header("www-authenticate").is_none(),
            "dot segment {target} must fail before Basic Auth"
        );
        assert_eq!(resp.body_str(), "404 not found\n", "target {target}");
    }
    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn walk_skips_escaping_broken_and_non_regular_entries_and_propagates_index_error() {
    use std::ffi::CString;
    use std::os::unix::ffi::OsStrExt;
    use std::os::unix::fs::PermissionsExt;

    let root = TempDir::new().unwrap();
    let outside = TempDir::new().unwrap();
    fs::write(outside.path().join("secret.txt"), "nope").unwrap();
    fs::write(root.path().join("visible.txt"), "ok").unwrap();
    std::os::unix::fs::symlink(
        outside.path().join("secret.txt"),
        root.path().join("escape-link.txt"),
    )
    .unwrap();
    std::os::unix::fs::symlink(
        root.path().join("missing-target.txt"),
        root.path().join("broken-link.txt"),
    )
    .unwrap();
    let fifo = root.path().join("pipe.fifo");
    let c_fifo = CString::new(fifo.as_os_str().as_bytes()).unwrap();
    assert_eq!(unsafe { libc::mkfifo(c_fifo.as_ptr(), 0o600) }, 0);
    fs::create_dir(root.path().join("sub")).unwrap();
    fs::write(root.path().join("sub/.http-server-hidden"), "secret").unwrap();
    fs::hard_link(
        root.path().join("sub/.http-server-hidden"),
        root.path().join("hardlink-hidden.txt"),
    )
    .unwrap();
    filetime::set_file_mtime(
        root.path().join("visible.txt"),
        filetime::FileTime::from_unix_time(1_700_000_000, 123_456_789),
    )
    .unwrap();

    // Unreadable index.html must fail with 500 instead of falling through to listing.
    let protected_dir = root.path().join("protected");
    fs::create_dir(&protected_dir).unwrap();
    let idx = protected_dir.join("index.html");
    fs::write(&idx, "secret").unwrap();
    fs::set_permissions(&idx, fs::Permissions::from_mode(0o000)).unwrap();

    let srv = TestServer::start(base_config(&root), None).await;

    let json = srv.get("/?output=json").await;
    assert_eq!(json.status, 200);
    let parsed: serde_json::Value = serde_json::from_slice(&json.body).unwrap();
    let names: Vec<&str> = parsed["files"]
        .as_array()
        .unwrap()
        .iter()
        .map(|f| f["name"].as_str().unwrap())
        .collect();
    assert!(names.contains(&"visible.txt"), "names: {names:?}");
    assert!(!names.contains(&"escape-link.txt"), "names: {names:?}");
    assert!(!names.contains(&"broken-link.txt"), "names: {names:?}");
    assert!(!names.contains(&"pipe.fifo"), "names: {names:?}");
    assert!(!names.contains(&"hardlink-hidden.txt"), "names: {names:?}");

    // Verify subsecond mtime nanoseconds are preserved when reading directory entries.
    let dir_file = fs::File::open(root.path()).unwrap();
    let entries =
        handlers::read_filtered_dir_entries(dir_file, root.path(), b"", &FileFilter::new())
            .ok()
            .expect("read_filtered_dir_entries succeeded");
    let visible_entry = entries
        .iter()
        .find(|e| e.name == "visible.txt")
        .expect("visible.txt in entries");
    let fs_mtime = fs::metadata(root.path().join("visible.txt"))
        .unwrap()
        .modified()
        .unwrap();
    let expected_nanos = fs_mtime
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .subsec_nanos();
    assert_eq!(
        visible_entry.mod_time.timestamp_subsec_nanos(),
        expected_nanos,
        "subsecond mtime nanoseconds must be preserved"
    );

    let idx_resp = srv.get("/protected/").await;
    fs::set_permissions(&idx, fs::Permissions::from_mode(0o644)).unwrap();
    if unsafe { libc::geteuid() } != 0 {
        assert_eq!(idx_resp.status, 500);
    }

    let logs = srv.stop().await;
    assert!(
        logs.iter().all(|l| !l.contains("escape-link.txt")
            && !l.contains("broken-link.txt")
            && !l.contains("pipe.fifo")),
        "skipped listing entries must not be logged: {logs:?}"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn symlink_file_headers_use_requested_filename_not_target() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("payload.bin"), "body { color: red; }").unwrap();
    std::os::unix::fs::symlink(dir.path().join("payload.bin"), dir.path().join("style.css"))
        .unwrap();

    let mut cfg = base_config(&dir);
    cfg.force_download_extensions = vec!["css".to_owned()];
    let srv = TestServer::start(cfg, None).await;

    let resp = srv.get("/style.css").await;
    assert_eq!(resp.status, 200);
    assert_eq!(resp.header("content-type"), Some("text/css; charset=utf-8"));
    assert_eq!(
        resp.header("content-disposition"),
        Some("attachment; filename=\"style.css\"")
    );

    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn custom_404_revalidates_symlink_escape_at_request_time() {
    let root = TempDir::new().unwrap();
    let outside = TempDir::new().unwrap();
    fs::write(outside.path().join("secret.html"), "secret").unwrap();
    let custom = root.path().join("404.html");
    fs::write(&custom, "<h1>safe 404</h1>").unwrap();

    let mut cfg = base_config(&root);
    cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 418;
    let srv = TestServer::start(cfg, None).await;

    let before = srv.get("/missing").await;
    assert_eq!(before.status, 418);
    assert_eq!(before.body_str(), "<h1>safe 404</h1>");

    fs::remove_file(&custom).unwrap();
    std::os::unix::fs::symlink(outside.path().join("secret.html"), &custom).unwrap();

    let after = srv.get("/missing").await;
    assert_eq!(after.status, 404);
    assert_eq!(after.body_str(), "404 not found\n");

    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn refused_escape_and_access_logs_redact_tokens_and_avoid_double_escaping_quotes() {
    let root = TempDir::new().unwrap();
    let outside = TempDir::new().unwrap();
    fs::write(outside.path().join("secret.txt"), "nope").unwrap();
    fs::write(root.path().join("ok.txt"), "ok").unwrap();
    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);
    std::os::unix::fs::symlink(
        outside.path().join("secret.txt"),
        root.path().join(format!("link-{token}")),
    )
    .unwrap();

    let mut cfg = base_config(&root);
    cfg.jwt_signing_key = key.to_owned();
    let srv = TestServer::start(cfg, None).await;

    let escaped = srv
        .request(
            "GET",
            &format!("/link-{token}"),
            &[("Authorization", &format!("Bearer {token}"))],
        )
        .await;
    assert_eq!(escaped.status, 404);

    let quoted = srv
        .request(
            "GET",
            &format!("/ok.txt?note=%22hi%22&copy={token}"),
            &[("Authorization", &format!("Bearer {token}"))],
        )
        .await;
    assert_eq!(quoted.status, 200);

    let logs = srv.stop().await;
    assert!(
        logs.iter().any(|l| l.contains("refused access")),
        "expected refusal warning for escaping symlink: {logs:?}"
    );
    assert!(
        logs.iter()
            .all(|l| !l.contains("attempted to access non-existent path")),
        "escaping symlink must not be logged as non-existent: {logs:?}"
    );
    assert!(
        logs.iter()
            .any(|l| l.contains("/ok.txt?note=%22hi%22&copy=REDACTED")),
        "expected %22 without double-escaping and redacted token copy in access log: {logs:?}"
    );
    assert!(
        logs.iter().all(|l| !l.contains(&token)),
        "raw JWT leaked into logs: {logs:?}"
    );
}

fn decode_hpack_huffman_ascii(src: &[u8]) -> String {
    // RFC 7541 Appendix B Huffman codes for printable ASCII 0x20..=0x7e.
    const ASCII_CODES: [(u8, u32); 95] = [
        (6, 0x14),
        (10, 0x3f8),
        (10, 0x3f9),
        (12, 0xffa),
        (13, 0x1ff9),
        (6, 0x15),
        (8, 0xf8),
        (11, 0x7fa),
        (10, 0x3fa),
        (10, 0x3fb),
        (8, 0xf9),
        (11, 0x7fb),
        (8, 0xfa),
        (6, 0x16),
        (6, 0x17),
        (6, 0x18),
        (5, 0x0),
        (5, 0x1),
        (5, 0x2),
        (6, 0x19),
        (6, 0x1a),
        (6, 0x1b),
        (6, 0x1c),
        (6, 0x1d),
        (6, 0x1e),
        (6, 0x1f),
        (7, 0x5c),
        (8, 0xfb),
        (15, 0x7ffc),
        (6, 0x20),
        (12, 0xffb),
        (10, 0x3fc),
        (13, 0x1ffa),
        (6, 0x21),
        (7, 0x5d),
        (7, 0x5e),
        (7, 0x5f),
        (7, 0x60),
        (7, 0x61),
        (7, 0x62),
        (7, 0x63),
        (7, 0x64),
        (7, 0x65),
        (7, 0x66),
        (7, 0x67),
        (7, 0x68),
        (7, 0x69),
        (7, 0x6a),
        (7, 0x6b),
        (7, 0x6c),
        (7, 0x6d),
        (7, 0x6e),
        (7, 0x6f),
        (7, 0x70),
        (7, 0x71),
        (7, 0x72),
        (8, 0xfc),
        (7, 0x73),
        (8, 0xfd),
        (13, 0x1ffb),
        (19, 0x7fff0),
        (13, 0x1ffc),
        (14, 0x3ffc),
        (6, 0x22),
        (15, 0x7ffd),
        (5, 0x3),
        (6, 0x23),
        (5, 0x4),
        (6, 0x24),
        (5, 0x5),
        (6, 0x25),
        (6, 0x26),
        (6, 0x27),
        (5, 0x6),
        (7, 0x74),
        (7, 0x75),
        (6, 0x28),
        (6, 0x29),
        (6, 0x2a),
        (5, 0x7),
        (6, 0x2b),
        (7, 0x76),
        (6, 0x2c),
        (5, 0x8),
        (5, 0x9),
        (6, 0x2d),
        (7, 0x77),
        (7, 0x78),
        (7, 0x79),
        (7, 0x7a),
        (7, 0x7b),
        (15, 0x7ffe),
        (11, 0x7fc),
        (14, 0x3ffd),
        (13, 0x1ffd),
    ];

    let mut out = Vec::new();
    let mut acc: u32 = 0;
    let mut bits: u8 = 0;
    for &byte in src {
        for shift in (0..8).rev() {
            acc = (acc << 1) | u32::from((byte >> shift) & 1);
            bits += 1;
            if let Some((idx, _)) = ASCII_CODES
                .iter()
                .enumerate()
                .find(|&(_, &(len, code))| len == bits && code == acc)
            {
                out.push((idx as u8) + 0x20);
                acc = 0;
                bits = 0;
            }
        }
    }
    String::from_utf8(out).expect("decoded HPACK Huffman ASCII")
}

fn decode_hpack_int(buf: &[u8], pos: &mut usize, prefix_bits: u8) -> usize {
    let mask = ((1u16 << prefix_bits) - 1) as u8;
    let mut val = usize::from(buf[*pos] & mask);
    *pos += 1;
    if val < usize::from(mask) {
        return val;
    }
    let mut m = 0u32;
    loop {
        let b = buf[*pos];
        *pos += 1;
        val += usize::from(b & 0x7f) << m;
        if b & 0x80 == 0 {
            return val;
        }
        m += 7;
    }
}

fn decode_hpack_str(buf: &[u8], pos: &mut usize) -> String {
    let huffman = buf[*pos] & 0x80 != 0;
    let len = decode_hpack_int(buf, pos, 7);
    let slice = &buf[*pos..*pos + len];
    *pos += len;
    if huffman {
        decode_hpack_huffman_ascii(slice)
    } else {
        String::from_utf8(slice.to_vec()).expect("HPACK UTF-8 literal")
    }
}

fn hpack_static_entry(index: usize) -> (&'static str, &'static str) {
    // RFC 7541 Appendix A (1-based).
    const STATIC: &[(&str, &str)] = &[
        (":authority", ""),
        (":method", "GET"),
        (":method", "POST"),
        (":path", "/"),
        (":path", "/index.html"),
        (":scheme", "http"),
        (":scheme", "https"),
        (":status", "200"),
        (":status", "204"),
        (":status", "206"),
        (":status", "304"),
        (":status", "400"),
        (":status", "404"),
        (":status", "500"),
        ("accept-charset", ""),
        ("accept-encoding", "gzip, deflate"),
        ("accept-language", ""),
        ("accept-ranges", ""),
        ("accept", ""),
        ("access-control-allow-origin", ""),
        ("age", ""),
        ("allow", ""),
        ("authorization", ""),
        ("cache-control", ""),
        ("content-disposition", ""),
        ("content-encoding", ""),
        ("content-language", ""),
        ("content-length", ""),
        ("content-location", ""),
        ("content-range", ""),
        ("content-type", ""),
        ("cookie", ""),
        ("date", ""),
        ("etag", ""),
        ("expect", ""),
        ("expires", ""),
        ("from", ""),
        ("host", ""),
        ("if-match", ""),
        ("if-modified-since", ""),
        ("if-none-match", ""),
        ("if-range", ""),
        ("if-unmodified-since", ""),
        ("last-modified", ""),
        ("link", ""),
        ("location", ""),
        ("max-forwards", ""),
        ("proxy-authenticate", ""),
        ("proxy-authorization", ""),
        ("range", ""),
        ("referer", ""),
        ("refresh", ""),
        ("retry-after", ""),
        ("server", ""),
        ("set-cookie", ""),
        ("strict-transport-security", ""),
        ("transfer-encoding", ""),
        ("user-agent", ""),
        ("vary", ""),
        ("via", ""),
        ("www-authenticate", ""),
    ];
    STATIC[index - 1]
}

fn decode_hpack_headers(block: &[u8]) -> Vec<(String, String)> {
    let mut pos = 0;
    let mut dynamic: Vec<(String, String)> = Vec::new();
    let mut out = Vec::new();
    let lookup = |idx: usize, dyn_tbl: &[(String, String)]| -> (String, String) {
        if idx <= 61 {
            let (k, v) = hpack_static_entry(idx);
            (k.to_owned(), v.to_owned())
        } else {
            dyn_tbl[idx - 62].clone()
        }
    };

    while pos < block.len() {
        let b = block[pos];
        if b & 0x80 != 0 {
            let idx = decode_hpack_int(block, &mut pos, 7);
            out.push(lookup(idx, &dynamic));
        } else if b & 0xc0 == 0x40 {
            let idx = decode_hpack_int(block, &mut pos, 6);
            let name = if idx == 0 {
                decode_hpack_str(block, &mut pos)
            } else {
                lookup(idx, &dynamic).0
            };
            let val = decode_hpack_str(block, &mut pos);
            dynamic.insert(0, (name.clone(), val.clone()));
            out.push((name, val));
        } else if b & 0xe0 == 0x20 {
            let _ = decode_hpack_int(block, &mut pos, 5);
        } else {
            let idx = decode_hpack_int(block, &mut pos, 4);
            let name = if idx == 0 {
                decode_hpack_str(block, &mut pos)
            } else {
                lookup(idx, &dynamic).0
            };
            let val = decode_hpack_str(block, &mut pos);
            out.push((name, val));
        }
    }
    out
}

#[tokio::test]
async fn h2c_prior_knowledge_serves_files_and_headers() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("hello.txt"), "hello h2c").unwrap();
    let mut srv = TestServer::start(base_config(&dir), None).await;

    let mut stream = TcpStream::connect(loopback_connect_addr(srv.addr))
        .await
        .unwrap();
    stream.set_nodelay(true).unwrap();

    // HTTP/2 connection preface + empty client SETTINGS frame.
    stream
        .write_all(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
        .await
        .unwrap();
    stream
        .write_all(&[0, 0, 0, 0x04, 0x00, 0, 0, 0, 0])
        .await
        .unwrap();

    // Minimal HPACK literal-without-indexing header block for GET /hello.txt.
    let mut hpack = Vec::new();
    hpack.push(0x82); // :method: GET (indexed 2)
    hpack.push(0x86); // :scheme: http (indexed 6)
    hpack.extend_from_slice(&[0x01, 9]); // :authority (index 1, len 9)
    hpack.extend_from_slice(b"localhost");
    hpack.extend_from_slice(&[0x04, 10]); // :path (index 4, len 10)
    hpack.extend_from_slice(b"/hello.txt");

    let mut req_frame = Vec::with_capacity(9 + hpack.len());
    req_frame.extend_from_slice(&((hpack.len() as u32).to_be_bytes()[1..]));
    req_frame.push(0x01); // HEADERS
    req_frame.push(0x05); // END_HEADERS | END_STREAM
    req_frame.extend_from_slice(&1u32.to_be_bytes());
    req_frame.extend_from_slice(&hpack);
    stream.write_all(&req_frame).await.unwrap();

    let mut header_block = Vec::new();
    let mut body = Vec::new();
    let mut stream_ended = false;
    let deadline = tokio::time::Instant::now() + Duration::from_secs(3);
    while !stream_ended {
        let mut hdr = [0u8; 9];
        tokio::time::timeout_at(deadline, stream.read_exact(&mut hdr))
            .await
            .expect("timed out reading HTTP/2 frame")
            .unwrap();
        let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | hdr[2] as usize;
        let frame_type = hdr[3];
        let flags = hdr[4];
        let stream_id = u32::from_be_bytes([hdr[5] & 0x7f, hdr[6], hdr[7], hdr[8]]);
        let mut payload = vec![0u8; len];
        if len > 0 {
            tokio::time::timeout_at(deadline, stream.read_exact(&mut payload))
                .await
                .expect("timed out reading HTTP/2 payload")
                .unwrap();
        }
        match frame_type {
            0x04 if flags & 0x01 == 0 => {
                stream
                    .write_all(&[0, 0, 0, 0x04, 0x01, 0, 0, 0, 0])
                    .await
                    .unwrap();
            }
            0x01 if stream_id == 1 => {
                let mut start = 0usize;
                let mut pad_len = 0usize;
                if flags & 0x08 != 0 {
                    pad_len = usize::from(payload[0]);
                    start += 1;
                }
                if flags & 0x20 != 0 {
                    start += 5;
                }
                header_block.extend_from_slice(&payload[start..payload.len() - pad_len]);
                if flags & 0x01 != 0 {
                    stream_ended = true;
                }
            }
            0x09 if stream_id == 1 => {
                header_block.extend_from_slice(&payload);
            }
            0x00 if stream_id == 1 => {
                body.extend_from_slice(&payload);
                if flags & 0x01 != 0 {
                    stream_ended = true;
                }
            }
            _ => {}
        }
    }

    let decoded_headers = decode_hpack_headers(&header_block);
    let header_val = |name: &str| {
        decoded_headers
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    };
    assert_eq!(header_val(":status"), Some("200"), "{decoded_headers:?}");
    assert_eq!(
        header_val("content-type"),
        Some("text/plain; charset=utf-8"),
        "{decoded_headers:?}"
    );
    assert_eq!(
        header_val("x-content-type-options"),
        Some("nosniff"),
        "{decoded_headers:?}"
    );
    assert_eq!(
        header_val("content-length"),
        Some("9"),
        "{decoded_headers:?}"
    );
    assert_eq!(body, b"hello h2c");

    // Graceful shutdown while the h2c connection is open must emit GOAWAY with NO_ERROR.
    if let Some(tx) = srv.shutdown.take() {
        let _ = tx.send(());
    }
    let mut got_goaway = false;
    let goaway_deadline = tokio::time::Instant::now() + Duration::from_secs(3);
    while !got_goaway {
        let mut hdr = [0u8; 9];
        tokio::time::timeout_at(goaway_deadline, stream.read_exact(&mut hdr))
            .await
            .expect("timed out waiting for HTTP/2 GOAWAY frame")
            .unwrap();
        let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | hdr[2] as usize;
        let frame_type = hdr[3];
        let mut payload = vec![0u8; len];
        if len > 0 {
            tokio::time::timeout_at(goaway_deadline, stream.read_exact(&mut payload))
                .await
                .expect("timed out reading HTTP/2 GOAWAY payload")
                .unwrap();
        }
        if frame_type == 0x07 {
            assert!(payload.len() >= 8, "truncated GOAWAY payload: {payload:?}");
            let last_stream_id =
                u32::from_be_bytes([payload[0] & 0x7f, payload[1], payload[2], payload[3]]);
            let err_code = u32::from_be_bytes([payload[4], payload[5], payload[6], payload[7]]);
            assert!(
                last_stream_id >= 1,
                "expected last_stream_id >= 1, got {last_stream_id}"
            );
            assert_eq!(err_code, 0, "expected GOAWAY NO_ERROR, got {err_code}");
            got_goaway = true;
        }
    }
    drop(stream);

    let logs = srv.stop().await;
    assert!(
        logs.iter()
            .any(|l| l.contains("GET \"/hello.txt\" -- HTTP/2.0 200 OK")),
        "expected HTTP/2.0 access log: {logs:?}"
    );
}

#[tokio::test]
async fn configure_accepted_stream_enables_tcp_nodelay() {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let client_fut = TcpStream::connect(addr);
    let (accepted, client) = tokio::join!(listener.accept(), client_fut);
    let (stream, _) = accepted.unwrap();
    let _client = client.unwrap();
    configure_accepted_stream(&stream);
    assert!(stream.nodelay().unwrap());

    // End-to-end check against a real Server: sequential 1 KiB keep-alive requests
    // must avoid the 40 ms Nagle/delayed-ACK stall per response (>200 ms without TCP_NODELAY).
    let dir = TempDir::new().unwrap();
    let payload = vec![b'a'; 1024];
    fs::write(dir.path().join("chunk.bin"), &payload).unwrap();
    let srv = TestServer::start(base_config(&dir), None).await;

    let mut conn = TcpStream::connect(loopback_connect_addr(srv.addr))
        .await
        .unwrap();
    conn.set_nodelay(true).unwrap();
    let start = Instant::now();
    for round in 0..5 {
        conn.write_all(b"GET /chunk.bin HTTP/1.1\r\nHost: localhost\r\n\r\n")
            .await
            .unwrap();
        let resp = read_http_response_with_content_length(&mut conn).await;
        assert_eq!(resp.status, 200, "round {round}");
        assert_eq!(resp.body.len(), payload.len(), "round {round}");
    }
    let elapsed = start.elapsed();
    assert!(
        elapsed < Duration::from_millis(100),
        "5 sequential 1 KiB keep-alive responses stalled ({elapsed:?}); TCP_NODELAY may be disabled"
    );
    drop(conn);
    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn idle_server_shutdown_drains_farewell_against_full_stdout_pipe() {
    use std::os::fd::FromRawFd;

    let mut fds = [0 as libc::c_int; 2];
    assert_eq!(unsafe { libc::pipe(fds.as_mut_ptr()) }, 0);
    let read_fd = fds[0];
    let write_fd = fds[1];

    // Fill the OS pipe non-blockingly, then restore blocking mode so the log worker blocks on write.
    let flags = unsafe { libc::fcntl(write_fd, libc::F_GETFL) };
    assert!(flags >= 0);
    assert_eq!(
        unsafe { libc::fcntl(write_fd, libc::F_SETFL, flags | libc::O_NONBLOCK) },
        0
    );
    let chunk = [b'x'; 4096];
    loop {
        let rc = unsafe { libc::write(write_fd, chunk.as_ptr().cast(), chunk.len()) };
        if rc < 0 {
            let err = io::Error::last_os_error();
            if err.kind() == io::ErrorKind::WouldBlock {
                break;
            }
            panic!("pipe fill failed: {err}");
        }
    }
    assert_eq!(unsafe { libc::fcntl(write_fd, libc::F_SETFL, flags) }, 0);

    let writer = unsafe { fs::File::from_raw_fd(write_fd) };
    let mut reader = unsafe { fs::File::from_raw_fd(read_fd) };
    let logger = Arc::new(AsyncStdoutLogger::with_writer(writer, 64));

    let dir = TempDir::new().unwrap();
    let server = Server::new(base_config(&dir), None, logger.clone());
    let (listener, _addr) = server.bind().await.unwrap();
    let (tx, rx) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve_with_shutdown(
                listener,
                async move {
                    let _ = rx.await;
                },
                Duration::from_secs(2),
            )
            .await
    });

    // Shutting down while the pipe is full must not block the server task.
    let _ = tx.send(());
    tokio::time::timeout(Duration::from_secs(2), task)
        .await
        .expect("server shutdown stalled on full stdout pipe")
        .unwrap()
        .unwrap();

    // Drain the pipe while finishing the logger so the farewell line flushes completely.
    let drain_thread = std::thread::spawn(move || {
        let mut out = Vec::new();
        reader.read_to_end(&mut out).unwrap();
        out
    });
    assert!(logger.finish_with_timeout(Duration::from_secs(2)));
    drop(logger);
    let drained = drain_thread.join().unwrap();
    let text = String::from_utf8_lossy(&drained);
    assert!(
        text.contains("Requesting server to stop. Please wait..."),
        "missing stop message after draining pipe"
    );
    assert!(
        text.contains("Server closed. Bye!"),
        "missing farewell message after draining pipe"
    );
}

#[cfg(unix)]
#[tokio::test]
async fn startup_rejects_off_site_token_capture_and_hides_renamed_config_and_redirects() {
    use std::os::unix::fs::MetadataExt;

    let dir = TempDir::new().unwrap();
    fs::write(
        dir.path().join("_redirections"),
        "/tok?token=:t https://evil.example/:t temporary\n",
    )
    .unwrap();
    let mut bad_cfg = base_config(&dir);
    bad_cfg.jwt_signing_key = "0123456789abcdef0123456789abcdef".to_owned();
    assert!(
        load_redirects_if_enabled(&bad_cfg).is_err(),
        "JWT startup must reject rules capturing token and redirecting off-site"
    );

    // Valid rules + config file renamed after startup must remain hidden by (dev, ino).
    fs::write(dir.path().join("_redirections"), "/old /new temporary\n").unwrap();
    let cfg_path = dir.path().join(".http-server.yaml");
    fs::write(&cfg_path, "port: 0\n").unwrap();
    let cfg_file = fs::File::open(&cfg_path).unwrap();
    let cfg_meta = cfg_file.metadata().unwrap();
    let mut cfg = base_config(&dir);
    cfg.loaded_config_path = Some(cfg_path.clone());
    cfg.loaded_config_identity = Some((cfg_meta.dev(), cfg_meta.ino()));
    cfg.loaded_config_handle = Some(config::ConfigFileHandle(Arc::new(cfg_file)));
    let (loaded, _) = load_redirects_if_enabled(&cfg)
        .unwrap()
        .expect("expected redirects");

    let logger = Arc::new(RecordingLogger::default());
    let server = Server::with_loaded_redirects(cfg, Some(loaded), logger.clone());
    let (listener, addr) = server.bind().await.unwrap();
    let (tx, rx) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve_with_shutdown(
                listener,
                async move {
                    let _ = rx.await;
                },
                Duration::from_secs(2),
            )
            .await
    });
    let srv = TestServer {
        addr,
        logger,
        shutdown: Some(tx),
        task,
    };

    fs::rename(&cfg_path, dir.path().join("renamed-config.yaml")).unwrap();
    fs::rename(
        dir.path().join("_redirections"),
        dir.path().join("renamed-rules.txt"),
    )
    .unwrap();
    fs::write(dir.path().join("public.txt"), "ok").unwrap();

    assert_eq!(srv.get("/renamed-config.yaml").await.status, 404);
    assert_eq!(srv.get("/renamed-rules.txt").await.status, 404);
    assert_eq!(srv.get("/public.txt").await.status, 200);
    let listing = srv.get("/?output=json").await;
    assert!(!listing.body_str().contains("renamed-config.yaml"));
    assert!(!listing.body_str().contains("renamed-rules.txt"));

    let _ = srv.stop().await;
}

#[tokio::test]
async fn redirect_logs_hide_header_token_copies_and_avoid_double_escaping_quotes() {
    let dir = TempDir::new().unwrap();
    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);
    let mut engine = RedirectEngine::from_str("/go/* /dest/* temporary\n").unwrap();
    engine.keep_token_on_site().unwrap();

    let mut cfg = base_config(&dir);
    cfg.jwt_signing_key = key.to_owned();
    let srv = TestServer::start(cfg, Some(engine)).await;

    let resp = srv
        .request(
            "GET",
            &format!("/go/{token}?q=%22x%22"),
            &[("Authorization", &format!("Bearer {token}"))],
        )
        .await;
    assert_eq!(resp.status, 302);
    assert_eq!(resp.header("cache-control"), Some("no-store"));

    let logs = srv.stop().await;
    assert!(
        logs.iter()
            .any(|l| l
                .contains("REDIR \"/go/REDACTED?q=%22x%22\" -> \"/dest/REDACTED\" (status: 302)")),
        "expected redacted redirect log without double-escaped quotes: {logs:?}"
    );
    assert!(
        logs.iter().all(|l| !l.contains(&token)),
        "raw JWT leaked into redirect logs: {logs:?}"
    );
}

#[tokio::test]
async fn markdown_over_size_cap_falls_back_to_plain_file() {
    let dir = TempDir::new().unwrap();
    let oversized_len = 16 * 1024 * 1024 + 1;
    let file_path = dir.path().join("README.md");
    let f = fs::File::create(&file_path).unwrap();
    f.set_len(oversized_len).unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;
    let listing = srv.get("/").await;
    assert_eq!(listing.status, 200);
    assert!(!listing.body_str().contains("markdown-body"));

    let head = srv.request("HEAD", "/README.md", &[]).await;
    assert_eq!(head.status, 200);
    assert_ne!(
        head.header("content-type"),
        Some("text/html; charset=utf-8"),
        "oversized markdown must fall back to plain file serving"
    );
    assert_eq!(
        head.header("content-length"),
        Some(oversized_len.to_string().as_str())
    );

    let logs = srv.stop().await;
    assert!(
        logs.iter().any(|l| l.contains("exceeds")),
        "expected oversized markdown warning in logs: {logs:?}"
    );
}

#[tokio::test]
async fn error_500_responses_omit_internal_details_and_preserve_jwt_no_store() {
    let dir = TempDir::new().unwrap();
    let payload = "compressible gzip body!\n".repeat(100);
    let data_path = dir.path().join("data.txt");
    fs::write(&data_path, &payload).unwrap();

    // Invalid percent-encoding triggers RedirectError::InvalidRequestUri in run_redirects_layer.
    let engine = RedirectEngine::from_str("/old /new temporary\n").unwrap();
    let srv = TestServer::start(base_config(&dir), Some(engine)).await;
    let bad_uri = srv.get("/bad%zz").await;
    assert_eq!(bad_uri.status, 500);
    assert_eq!(bad_uri.body_str(), "internal server error\n");
    assert_eq!(bad_uri.header("x-content-type-options"), Some("nosniff"));
    let logs = srv.stop().await;
    assert!(
        logs.iter().any(|l| l.contains("redirect error:")),
        "expected server-side redirect error log: {logs:?}"
    );

    // JWT-enabled redirect 500 must also carry Cache-Control: private, no-store.
    let mut jwt_redir_cfg = base_config(&dir);
    jwt_redir_cfg.jwt_signing_key = "k".repeat(32);
    let jwt_engine = RedirectEngine::from_str("/old /new temporary\n").unwrap();
    let jwt_redir_srv = TestServer::start(jwt_redir_cfg, Some(jwt_engine)).await;
    let jwt_bad_uri = jwt_redir_srv.get("/bad%zz").await;
    assert_eq!(jwt_bad_uri.status, 500);
    assert_eq!(jwt_bad_uri.body_str(), "internal server error\n");
    assert_eq!(
        jwt_bad_uri.header("cache-control"),
        Some("private, no-store")
    );
    let _ = jwt_redir_srv.stop().await;

    #[cfg(unix)]
    {
        use std::ffi::CString;
        use std::os::unix::ffi::OsStrExt;
        let fifo_path = dir.path().join("pipe.txt");
        let c_path = CString::new(fifo_path.as_os_str().as_bytes()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) }, 0);

        let srv = TestServer::start(base_config(&dir), None).await;
        let resp = srv.get("/pipe.txt").await;
        assert_eq!(resp.status, 500);
        assert_eq!(resp.body_str(), "internal server error\n");
        let _ = srv.stop().await;
    }

    // Truncating a file after opening triggers a gzip-500 error; JWT no-store must be preserved.
    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    cfg.jwt_signing_key = "k".repeat(32);
    let logger = Arc::new(RecordingLogger::default());
    let server = Server::new(cfg, None, logger.clone());
    let file = tokio::fs::File::open(&data_path).await.unwrap();
    let file_body = body::FileRangeBody::new(file, 0, payload.len() as u64)
        .await
        .unwrap();
    fs::File::options()
        .write(true)
        .open(&data_path)
        .unwrap()
        .set_len(10)
        .unwrap();
    let mut resp_headers = http::HeaderMap::new();
    resp_headers.insert(
        http::header::CONTENT_TYPE,
        http::HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    resp_headers.insert(
        http::header::CACHE_CONTROL,
        http::HeaderValue::from_static("private, no-store"),
    );
    let mut req_headers = http::HeaderMap::new();
    req_headers.insert(
        http::header::ACCEPT_ENCODING,
        http::HeaderValue::from_static("gzip"),
    );
    let app_resp = middleware::AppResponse::new(
        http::StatusCode::OK,
        resp_headers,
        body::ResponseBody::FileRange(file_body),
    );
    let out = server
        .apply_gzip_layer(
            &req_headers,
            &http::Method::GET,
            app_resp,
            &auth::RequestTokens::default(),
        )
        .await;
    assert_eq!(out.status, http::StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(
        out.headers
            .get(http::header::CACHE_CONTROL)
            .and_then(|v| v.to_str().ok()),
        Some("private, no-store")
    );
    let err_body = out.body.collect_bytes().await.unwrap();
    assert_eq!(err_body.as_ref(), b"internal error compressing response\n");
}

#[test]
fn write_timestamped_lines_escapes_control_chars_and_preserves_multiline() {
    let mut out = Vec::new();
    write_timestamped_lines(&mut out, "a\r\x1b[31m\x07\u{0085}b\nc\x1b[0m\rd\n").unwrap();
    let text = String::from_utf8(out).unwrap();
    let lines: Vec<&str> = text.lines().collect();
    assert_eq!(lines.len(), 2, "expected 2 timestamped lines: {text:?}");
    for line in &lines {
        assert!(
            !line.chars().any(char::is_control),
            "raw control character leaked into log output: {line:?}"
        );
        assert!(
            line.len() >= 20 && &line[4..5] == "/" && &line[7..8] == "/" && &line[10..11] == " ",
            "missing timestamp prefix: {line:?}"
        );
    }
    assert!(
        lines[0].ends_with("a\\r\\x1b[31m\\x07\\x85b"),
        "line 0: {:?}",
        lines[0]
    );
    assert!(
        lines[1].ends_with("c\\x1b[0m\\rd"),
        "line 1: {:?}",
        lines[1]
    );
}

#[tokio::test]
async fn handlers_sanitize_control_chars_in_warning_logs() {
    let dir = TempDir::new().unwrap();
    let srv = TestServer::start(base_config(&dir), None).await;
    let _ = srv.get("/?output=bad%0aFORGED%0d%1b%5B31m%c2%85").await;
    let logs = srv.stop().await;
    let warn = logs
        .iter()
        .find(|l| l.contains("unsupported output format"))
        .expect("missing unsupported output format warning");
    assert!(
        !warn.chars().any(char::is_control),
        "raw control character leaked into handler warning log: {warn:?}"
    );
    assert!(warn.contains("\\nFORGED\\r\\x1b"), "warning: {warn:?}");
}

#[test]
fn async_stdout_logger_finish_times_out_and_warns_rate_limited_on_write_error() {
    use std::sync::mpsc;

    struct BlockedWriter {
        started: Option<mpsc::Sender<()>>,
        release: mpsc::Receiver<()>,
    }

    impl Write for BlockedWriter {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            if let Some(tx) = self.started.take() {
                let _ = tx.send(());
            }
            let _ = self.release.recv();
            Ok(data.len())
        }
        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    let (started_tx, started_rx) = mpsc::channel();
    let (release_tx, release_rx) = mpsc::channel();
    let blocked = AsyncStdoutLogger::with_writer(
        BlockedWriter {
            started: Some(started_tx),
            release: release_rx,
        },
        4,
    );
    blocked.log("stuck");
    started_rx.recv().expect("blocked writer started");
    let start = Instant::now();
    assert!(
        !blocked.finish_with_timeout(Duration::from_millis(80)),
        "finish_with_timeout must return false when writer is blocked"
    );
    assert!(
        start.elapsed() < Duration::from_secs(1),
        "finish_with_timeout took too long: {:?}",
        start.elapsed()
    );
    let _ = release_tx.send(());

    struct FullWriter;
    impl Write for FullWriter {
        fn write(&mut self, _data: &[u8]) -> io::Result<usize> {
            Err(io::Error::from(io::ErrorKind::StorageFull))
        }
        fn flush(&mut self) -> io::Result<()> {
            Err(io::Error::from(io::ErrorKind::StorageFull))
        }
    }

    #[derive(Clone)]
    struct SharedBuf(Arc<Mutex<Vec<u8>>>);
    impl Write for SharedBuf {
        fn write(&mut self, data: &[u8]) -> io::Result<usize> {
            self.0.lock().expect("stderr lock").extend_from_slice(data);
            Ok(data.len())
        }
        fn flush(&mut self) -> io::Result<()> {
            Ok(())
        }
    }

    let stderr_buf = Arc::new(Mutex::new(Vec::new()));
    let full = AsyncStdoutLogger::with_writers(FullWriter, SharedBuf(stderr_buf.clone()), 8);
    for idx in 0..5 {
        full.log(&format!("msg-{idx}"));
    }
    assert!(full.finish_with_timeout(Duration::from_secs(1)));
    let stderr_text = String::from_utf8(stderr_buf.lock().expect("stderr lock").clone()).unwrap();
    assert_eq!(
        stderr_text.lines().count(),
        1,
        "expected rate-limited single stderr warning, got: {stderr_text:?}"
    );
    assert!(
        stderr_text.contains("log write failed"),
        "stderr warning missing expected text: {stderr_text:?}"
    );
}

async fn read_http_response_with_content_length(stream: &mut TcpStream) -> TestResponse {
    let mut raw = Vec::new();
    let mut buf = [0_u8; 512];
    let header_end = loop {
        let n = stream.read(&mut buf).await.expect("read response headers");
        assert!(n > 0, "unexpected EOF before HTTP header terminator");
        raw.extend_from_slice(&buf[..n]);
        if let Some(pos) = raw.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos;
        }
    };
    let header_text = String::from_utf8_lossy(&raw[..header_end]);
    let content_len: usize = header_text
        .split("\r\n")
        .skip(1)
        .find_map(|line| {
            let (name, value) = line.split_once(':')?;
            name.trim()
                .eq_ignore_ascii_case("content-length")
                .then(|| value.trim().parse::<usize>().ok())
                .flatten()
        })
        .expect("missing Content-Length header on keep-alive response");
    let total_len = header_end + 4 + content_len;
    while raw.len() < total_len {
        let n = stream.read(&mut buf).await.expect("read response body");
        assert!(n > 0, "unexpected EOF before full response body");
        raw.extend_from_slice(&buf[..n]);
    }
    parse_http_response(&raw[..total_len])
}

#[tokio::test]
async fn header_read_timeout_idle_timeout_keep_alive_and_connection_error_logging() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("hello.txt"), "hello").unwrap();

    // Part 1: keep-alive reuse succeeds within header_read_timeout; Slowloris closes and logs error.
    let logger = Arc::new(RecordingLogger::default());
    let server = Server::new(base_config(&dir), None, logger.clone());
    let (listener, addr) = server.bind().await.unwrap();
    let (tx, rx) = oneshot::channel();
    let task = tokio::spawn(async move {
        server
            .serve_with_shutdown_and_timeouts(
                listener,
                async move {
                    let _ = rx.await;
                },
                Duration::from_secs(2),
                Duration::from_millis(150),
                Duration::from_secs(5),
            )
            .await
    });

    let mut ka = TcpStream::connect(loopback_connect_addr(addr))
        .await
        .unwrap();
    ka.write_all(b"GET /hello.txt HTTP/1.1\r\nHost: localhost\r\n\r\n")
        .await
        .unwrap();
    let first = read_http_response_with_content_length(&mut ka).await;
    assert_eq!(first.status, 200, "first keep-alive response failed");
    assert_eq!(first.body_str(), "hello", "first keep-alive body mismatch");
    ka.write_all(b"GET /hello.txt HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut rest = Vec::new();
    ka.read_to_end(&mut rest).await.unwrap();
    let second = parse_http_response(&rest);
    assert_eq!(second.status, 200, "second keep-alive response failed");
    assert_eq!(
        second.body_str(),
        "hello",
        "second keep-alive body mismatch"
    );

    let mut slowloris = TcpStream::connect(loopback_connect_addr(addr))
        .await
        .unwrap();
    slowloris
        .write_all(b"GET /hello.txt HTTP/1.1\r\n")
        .await
        .unwrap();
    let mut closed_buf = [0_u8; 16];
    let closed_n = tokio::time::timeout(Duration::from_secs(2), slowloris.read(&mut closed_buf))
        .await
        .expect("slowloris connection did not close")
        .unwrap();
    assert_eq!(closed_n, 0, "expected EOF after header_read_timeout");

    let _ = tx.send(());
    task.await.unwrap().unwrap();
    let logs = logger.snapshot();
    assert!(
        logs.iter().any(|l| l.contains("connection error:")),
        "expected logged connection error for header timeout: {logs:?}"
    );

    // Part 2: idle timeout closes both silent clients and stalled downloads while logging errors.
    let big_payload = vec![b'd'; 4 * 1024 * 1024];
    fs::write(dir.path().join("big.bin"), &big_payload).unwrap();
    let mut idle_cfg = base_config(&dir);
    idle_cfg.etag_disabled = true;
    let logger2 = Arc::new(RecordingLogger::default());
    let server2 = Server::new(idle_cfg, None, logger2.clone());
    let (listener2, addr2) = server2.bind().await.unwrap();
    let (tx2, rx2) = oneshot::channel();
    let task2 = tokio::spawn(async move {
        server2
            .serve_with_shutdown_and_timeouts(
                listener2,
                async move {
                    let _ = rx2.await;
                },
                Duration::from_secs(2),
                Duration::from_secs(5),
                Duration::from_millis(120),
            )
            .await
    });

    let mut idle = TcpStream::connect(loopback_connect_addr(addr2))
        .await
        .unwrap();
    let mut idle_buf = [0_u8; 16];
    let idle_n = tokio::time::timeout(Duration::from_secs(2), idle.read(&mut idle_buf))
        .await
        .expect("idle connection did not close")
        .unwrap();
    assert_eq!(idle_n, 0, "expected EOF after idle timeout");

    let mut stalled = connect_small_window(addr2).await;
    stalled
        .write_all(b"GET /big.bin HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut first = vec![0_u8; 256];
    let n = stalled.read(&mut first).await.unwrap();
    assert!(n > 0, "expected stalled download to start");
    tokio::time::sleep(Duration::from_millis(250)).await;
    drop(stalled);

    let _ = tx2.send(());
    task2.await.unwrap().unwrap();
    let logs2 = logger2.snapshot();
    assert!(
        logs2
            .iter()
            .any(|l| l.contains("connection error:") && l.contains("idle timeout")),
        "expected logged idle timeout connection error: {logs2:?}"
    );
}

#[tokio::test]
async fn idle_timeout_io_resets_on_progress_and_expires_when_silent() {
    let (client, server) = tokio::io::duplex(64);
    let mut wrapped = IdleTimeoutIo::new(server, Duration::from_millis(120));
    let mut client = client;

    // Periodic writes separated by less than the timeout complete past the initial deadline.
    for round in 0..5 {
        tokio::time::sleep(Duration::from_millis(40)).await;
        wrapped.write_all(b"tick").await.unwrap();
        let mut buf = [0_u8; 4];
        client.read_exact(&mut buf).await.unwrap();
        assert_eq!(&buf, b"tick", "round {round}");
    }

    // Silence past the idle timeout returns TimedOut.
    let mut read_buf = [0_u8; 8];
    let err = tokio::time::timeout(Duration::from_secs(1), wrapped.read(&mut read_buf))
        .await
        .expect("idle read did not time out")
        .expect_err("expected TimedOut error");
    assert_eq!(err.kind(), io::ErrorKind::TimedOut);
}

#[tokio::test]
async fn idle_timeout_io_write_expires_when_peer_stops_reading() {
    let (peer, server) = tokio::io::duplex(64);
    let mut wrapped = IdleTimeoutIo::new(server, Duration::from_millis(80));
    let payload = [b'x'; 256];

    let err = tokio::time::timeout(Duration::from_secs(1), wrapped.write_all(&payload))
        .await
        .expect("idle write did not time out")
        .expect_err("expected TimedOut error from stalled write");
    assert_eq!(err.kind(), io::ErrorKind::TimedOut);
    drop(peer);
}

#[tokio::test]
async fn custom_404_filtered_paths_respect_auth_prefix_cors_gzip_and_redirects() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join(".http-server.yaml"), "secret: 1").unwrap();
    let custom_body = format!("<h1>custom 404</h1>\n{}", "<!-- pad -->\n".repeat(120));
    let custom_404 = dir.path().join("custom404.html");
    fs::write(&custom_404, &custom_body).unwrap();
    #[cfg(unix)]
    std::os::unix::fs::symlink(
        dir.path().join(".http-server.yaml"),
        dir.path().join("alias-hidden.txt"),
    )
    .unwrap();

    let paths: &[&str] = &[
        "/.http-server.yaml",
        "/missing.txt",
        #[cfg(unix)]
        "/alias-hidden.txt",
    ];

    // Basic Auth + --custom-404: unauthenticated requests get 401; authenticated get custom 404.
    let mut basic_cfg = base_config(&dir);
    basic_cfg.username = "alice".to_owned();
    basic_cfg.password = "secret".to_owned();
    basic_cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    basic_cfg.custom_not_found_status_code = 418;
    let basic_srv = TestServer::start(basic_cfg, None).await;
    let basic_auth = format!("Basic {}", STANDARD.encode("alice:secret"));
    for path in paths {
        let unauth = basic_srv.get(path).await;
        assert_eq!(unauth.status, 401, "basic unauth {path}");
        assert!(unauth.header("www-authenticate").is_some());

        let authed = basic_srv
            .request("GET", path, &[("Authorization", &basic_auth)])
            .await;
        assert_eq!(authed.status, 418, "basic authed {path}");
        assert_eq!(authed.body_str(), custom_body, "basic authed {path}");
    }
    let _ = basic_srv.stop().await;

    // JWT Auth + --custom-404: unauthenticated requests get 401; authenticated get custom 404 + no-store.
    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);
    let bearer = format!("Bearer {token}");
    let mut jwt_cfg = base_config(&dir);
    jwt_cfg.jwt_signing_key = key.to_owned();
    jwt_cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    jwt_cfg.custom_not_found_status_code = 418;
    let jwt_srv = TestServer::start(jwt_cfg, None).await;
    for path in paths {
        let unauth = jwt_srv.get(path).await;
        assert_eq!(unauth.status, 401, "jwt unauth {path}");
        assert_eq!(unauth.header("cache-control"), Some("private, no-store"));

        let authed = jwt_srv
            .request("GET", path, &[("Authorization", &bearer)])
            .await;
        assert_eq!(authed.status, 418, "jwt authed {path}");
        assert_eq!(authed.header("cache-control"), Some("private, no-store"));
        assert_eq!(authed.body_str(), custom_body, "jwt authed {path}");
    }
    let _ = jwt_srv.stop().await;

    // --path-prefix + --cors + --gzip + redirect rules + --custom-404.
    let mut full_cfg = base_config(&dir);
    full_cfg.path_prefix = "/app/".to_owned();
    full_cfg.cors_enabled = true;
    full_cfg.gzip_enabled = true;
    full_cfg.custom_not_found_page = custom_404.to_string_lossy().into_owned();
    full_cfg.custom_not_found_status_code = 418;
    let redirects = RedirectEngine::from_str(
        "/.http-server.yaml /leaked temporary\n/app/.http-server.yaml /leaked temporary\n",
    )
    .unwrap();
    let full_srv = TestServer::start(full_cfg, Some(redirects)).await;

    // Outside --path-prefix: returns plain "404 page not found\n", not custom 404 or redirect.
    let outside = full_srv.get("/.http-server.yaml").await;
    assert_eq!(outside.status, 404);
    assert_eq!(outside.body_str(), "404 page not found\n");
    assert_eq!(outside.header("access-control-allow-origin"), Some("*"));

    // Inside --path-prefix: skips redirect rule, serves custom 404 with CORS and gzip.
    let inside = full_srv
        .request(
            "GET",
            "/app/.http-server.yaml",
            &[("Accept-Encoding", "gzip")],
        )
        .await;
    assert_eq!(inside.status, 418);
    assert_eq!(inside.header("access-control-allow-origin"), Some("*"));
    assert_eq!(
        inside.header("access-control-allow-methods"),
        Some("GET, HEAD")
    );
    assert_eq!(
        inside.header("access-control-allow-headers"),
        Some("Content-Type")
    );
    assert_eq!(inside.header("vary"), Some("Accept-Encoding"));
    assert_eq!(inside.header("content-encoding"), Some("gzip"));
    let mut dec = GzDecoder::new(inside.body.as_slice());
    let mut decompressed = String::new();
    dec.read_to_string(&mut decompressed).unwrap();
    assert_eq!(decompressed, custom_body);

    // Filtered path ending in index.html must not trigger an index redirect.
    let idx_hidden = full_srv.get("/app/.http-server/index.html").await;
    assert_eq!(idx_hidden.status, 418);
    assert_eq!(idx_hidden.body_str(), custom_body);
    let _ = full_srv.stop().await;
}

#[tokio::test]
async fn gzip_if_match_honors_wire_etag_without_breaking_uncompressed() {
    let dir = TempDir::new().unwrap();
    let text = "compressible gzip body for if-match!\n".repeat(120);
    fs::write(dir.path().join("doc.txt"), &text).unwrap();
    fs::write(dir.path().join("tiny.txt"), "short").unwrap();

    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    cfg.cors_enabled = true;
    let srv = TestServer::start(cfg, None).await;

    let gz = srv
        .request("GET", "/doc.txt", &[("Accept-Encoding", "gzip")])
        .await;
    assert_eq!(gz.status, 200);
    assert_eq!(gz.header("content-encoding"), Some("gzip"));
    let wire_etag = gz.header("etag").expect("gzip wire ETag").to_owned();
    assert!(
        wire_etag.starts_with('"'),
        "expected strong ETag: {wire_etag}"
    );

    let plain = srv.get("/doc.txt").await;
    assert_eq!(plain.status, 200);
    assert!(plain.header("content-encoding").is_none());
    let raw_etag = plain.header("etag").expect("uncompressed ETag").to_owned();
    assert_ne!(wire_etag, raw_etag);

    // Matching strong wire ETag succeeds for both GET and HEAD with Accept-Encoding: gzip.
    let get_ok = srv
        .request(
            "GET",
            "/doc.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", &wire_etag)],
        )
        .await;
    assert_eq!(get_ok.status, 200);
    assert_eq!(get_ok.header("content-encoding"), Some("gzip"));
    assert_eq!(get_ok.header("etag"), Some(wire_etag.as_str()));
    let mut dec = GzDecoder::new(get_ok.body.as_slice());
    let mut decoded = String::new();
    dec.read_to_string(&mut decoded).unwrap();
    assert_eq!(decoded, text);

    let head_ok = srv
        .request(
            "HEAD",
            "/doc.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", &wire_etag)],
        )
        .await;
    assert_eq!(head_ok.status, 200);
    assert_eq!(head_ok.header("content-encoding"), Some("gzip"));
    assert_eq!(head_ok.header("etag"), Some(wire_etag.as_str()));
    assert_eq!(
        head_ok.header("content-length"),
        Some(gz.body.len().to_string().as_str())
    );
    assert!(head_ok.body.is_empty());

    // Mismatched If-Match (stale, uncompressed ETag, or weak wire ETag) fails with 412.
    let weak_wire = format!("W/{wire_etag}");
    for bad_tag in ["\"stale\"", raw_etag.as_str(), weak_wire.as_str()] {
        for method in ["GET", "HEAD"] {
            let resp = srv
                .request(
                    method,
                    "/doc.txt",
                    &[("Accept-Encoding", "gzip"), ("If-Match", bad_tag)],
                )
                .await;
            assert_eq!(resp.status, 412, "{method} If-Match={bad_tag}");
            assert!(resp.header("content-encoding").is_none());
            assert_eq!(resp.header("vary"), Some("Accept-Encoding"));
            assert_eq!(resp.header("access-control-allow-origin"), Some("*"));
            assert_eq!(resp.header("x-content-type-options"), Some("nosniff"));
            if method == "HEAD" {
                assert!(resp.body.is_empty());
            }
        }
    }

    // Wildcard If-Match succeeds; failing If-Match takes precedence over matching If-None-Match.
    let star = srv
        .request(
            "GET",
            "/doc.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", "*")],
        )
        .await;
    assert_eq!(star.status, 200);
    assert_eq!(star.header("content-encoding"), Some("gzip"));

    let im_beats_inm = srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-Match", "\"stale\""),
                ("If-None-Match", &wire_etag),
            ],
        )
        .await;
    assert_eq!(im_beats_inm.status, 412);

    let im_and_inm = srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-Match", &wire_etag),
                ("If-None-Match", &wire_etag),
            ],
        )
        .await;
    assert_eq!(im_and_inm.status, 304);

    // Uncompressed requests still validate If-Match against the raw file ETag.
    for method in ["GET", "HEAD"] {
        let ok = srv
            .request(method, "/doc.txt", &[("If-Match", &raw_etag)])
            .await;
        assert_eq!(ok.status, 200, "uncompressed {method} raw_etag");
        assert!(ok.header("content-encoding").is_none());
        assert_eq!(ok.header("etag"), Some(raw_etag.as_str()));

        let bad = srv
            .request(method, "/doc.txt", &[("If-Match", &wire_etag)])
            .await;
        assert_eq!(bad.status, 412, "uncompressed {method} wire_etag");
    }

    // Non-gzip-eligible tiny files and effective Range requests keep uncompressed If-Match.
    let tiny_etag = compute_strong_etag(b"short");
    let tiny_ok = srv
        .request(
            "GET",
            "/tiny.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", &tiny_etag)],
        )
        .await;
    assert_eq!(tiny_ok.status, 200);
    assert!(tiny_ok.header("content-encoding").is_none());

    let range_ok = srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("Range", "bytes=0-9"),
                ("If-Match", &raw_etag),
            ],
        )
        .await;
    assert_eq!(range_ok.status, 206);
    assert!(range_ok.header("content-encoding").is_none());
    assert_eq!(range_ok.body, &text.as_bytes()[..10]);

    let _ = srv.stop().await;

    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);
    let mut jwt_cfg = base_config(&dir);
    jwt_cfg.gzip_enabled = true;
    jwt_cfg.jwt_signing_key = key.to_owned();
    let jwt_srv = TestServer::start(jwt_cfg, None).await;
    let jwt_412 = jwt_srv
        .request(
            "GET",
            "/doc.txt",
            &[
                ("Authorization", &format!("Bearer {token}")),
                ("Accept-Encoding", "gzip"),
                ("If-Match", "\"stale\""),
            ],
        )
        .await;
    assert_eq!(jwt_412.status, 412);
    assert_eq!(jwt_412.header("cache-control"), Some("private, no-store"));
    assert_eq!(jwt_412.header("vary"), Some("Accept-Encoding"));
    let _ = jwt_srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn outside_custom_404_symlink_into_hidden_dir_returns_plain_404() {
    let root = TempDir::new().unwrap();
    let outside = TempDir::new().unwrap();
    fs::create_dir_all(root.path().join(".http-server")).unwrap();
    fs::write(root.path().join(".http-server/note.html"), "top secret").unwrap();
    let custom = outside.path().join("404.html");
    fs::write(&custom, "<h1>outside 404</h1>").unwrap();

    let mut cfg = base_config(&root);
    cfg.custom_not_found_page = custom.to_string_lossy().into_owned();
    cfg.custom_not_found_status_code = 418;
    let srv = TestServer::start(cfg, None).await;

    let before = srv.get("/missing").await;
    assert_eq!(before.status, 418);
    assert_eq!(before.body_str(), "<h1>outside 404</h1>");

    fs::remove_file(&custom).unwrap();
    std::os::unix::fs::symlink(root.path().join(".http-server/note.html"), &custom).unwrap();

    let after = srv.get("/missing").await;
    assert_eq!(after.status, 404);
    assert_eq!(after.body_str(), "404 not found\n");
    let _ = srv.stop().await;
}

#[tokio::test]
async fn index_html_directory_falls_through_to_listing_or_next_candidate() {
    let dir = TempDir::new().unwrap();
    fs::create_dir(dir.path().join("index.html")).unwrap();
    fs::write(dir.path().join("visible.txt"), "hello").unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;
    let listing = srv.get("/").await;
    assert_eq!(listing.status, 200);
    assert!(
        listing.body_str().contains("visible.txt"),
        "expected directory listing when index.html is a directory: {}",
        listing.body_str()
    );

    // When index.html is a directory and index.htm is a regular file, index.htm is served.
    fs::write(dir.path().join("index.htm"), "<h1>fallback htm</h1>").unwrap();
    let htm = srv.get("/").await;
    assert_eq!(htm.status, 200);
    assert_eq!(htm.body_str(), "<h1>fallback htm</h1>");

    let _ = srv.stop().await;
}

#[cfg(unix)]
#[tokio::test]
async fn symlink_loop_and_file_parent_traversal_return_404_not_500() {
    let dir = TempDir::new().unwrap();
    fs::write(dir.path().join("regular.txt"), "plain").unwrap();
    std::os::unix::fs::symlink("loop-b", dir.path().join("loop-a")).unwrap();
    std::os::unix::fs::symlink("loop-a", dir.path().join("loop-b")).unwrap();

    let srv = TestServer::start(base_config(&dir), None).await;
    let loop_resp = srv.get("/loop-a").await;
    assert_eq!(loop_resp.status, 404);

    let not_dir_resp = srv.get("/regular.txt/child").await;
    assert_eq!(not_dir_resp.status, 404);

    let _ = srv.stop().await;
}

#[tokio::test]
async fn direct_server_new_with_jwt_withholds_off_site_tokens() {
    let dir = TempDir::new().unwrap();
    let key = "0123456789abcdef0123456789abcdef";
    let token = sign_jwt(key, "HS256", r#"{"sub":"alice"}"#);

    // Caller passes a RedirectEngine directly to Server::new without calling keep_token_on_site.
    let safe_engine = RedirectEngine::from_str(
        "/ext?! https://example.com/cb temporary\n/go/* https://example.com/* temporary\n",
    )
    .unwrap();
    let mut cfg = base_config(&dir);
    cfg.jwt_signing_key = key.to_owned();
    let srv = TestServer::start(cfg, Some(safe_engine)).await;

    let ext = srv.get(&format!("/ext?token={token}&keep=1")).await;
    assert_eq!(ext.status, 302);
    assert_eq!(
        ext.header("location"),
        Some("https://example.com/cb?keep=1")
    );
    assert_eq!(ext.header("cache-control"), Some("no-store"));

    let splat = srv
        .request(
            "GET",
            &format!("/go/{token}"),
            &[("Authorization", &format!("Bearer {token}"))],
        )
        .await;
    assert_eq!(splat.status, 302);
    assert!(
        !splat.header("location").unwrap_or("").contains(&token),
        "token leaked in Location: {:?}",
        splat.header("location")
    );
    assert_eq!(splat.header("cache-control"), Some("no-store"));
    let _ = srv.stop().await;

    // Unsafe off-site token-capture rule passed directly to Server::new must never leak off-site.
    let unsafe_engine = RedirectEngine::from_str(
        "/tok?token=:t https://evil.example/:t temporary\n/ext?! https://example.com/cb temporary\n",
    )
    .unwrap();
    let mut cfg2 = base_config(&dir);
    cfg2.jwt_signing_key = key.to_owned();
    let srv2 = TestServer::start(cfg2, Some(unsafe_engine)).await;

    let capture = srv2.get(&format!("/tok?token={token}")).await;
    assert_ne!(
        capture.status, 302,
        "unsafe token-capture rule must not redirect off-site"
    );
    assert!(
        !capture.header("location").unwrap_or("").contains(&token),
        "token leaked in Location: {:?}",
        capture.header("location")
    );

    let ext2 = srv2.get(&format!("/ext?token={token}&keep=1")).await;
    assert_eq!(ext2.status, 302);
    assert_eq!(
        ext2.header("location"),
        Some("https://example.com/cb?keep=1")
    );
    assert_eq!(ext2.header("cache-control"), Some("no-store"));
    let _ = srv2.stop().await;
}

#[tokio::test]
async fn basic_auth_gzip_500_sets_private_no_cache() {
    let dir = TempDir::new().unwrap();
    let payload = "compressible gzip body!\n".repeat(100);
    let data_path = dir.path().join("data.txt");
    fs::write(&data_path, &payload).unwrap();

    let mut cfg = base_config(&dir);
    cfg.gzip_enabled = true;
    cfg.username = "alice".to_owned();
    cfg.password = "secret".to_owned();
    let logger = Arc::new(RecordingLogger::default());
    let server = Server::new(cfg, None, logger);

    let file = tokio::fs::File::open(&data_path).await.unwrap();
    let file_body = body::FileRangeBody::new(file, 0, payload.len() as u64)
        .await
        .unwrap();
    fs::File::options()
        .write(true)
        .open(&data_path)
        .unwrap()
        .set_len(10)
        .unwrap();
    let mut resp_headers = http::HeaderMap::new();
    resp_headers.insert(
        http::header::CONTENT_TYPE,
        http::HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    let mut req_headers = http::HeaderMap::new();
    req_headers.insert(
        http::header::ACCEPT_ENCODING,
        http::HeaderValue::from_static("gzip"),
    );
    let app_resp = middleware::AppResponse::new(
        http::StatusCode::OK,
        resp_headers,
        body::ResponseBody::FileRange(file_body),
    );
    let out = server
        .apply_gzip_layer(
            &req_headers,
            &http::Method::GET,
            app_resp,
            &auth::RequestTokens::default(),
        )
        .await;
    assert_eq!(out.status, http::StatusCode::INTERNAL_SERVER_ERROR);
    assert_eq!(
        out.headers
            .get(http::header::CACHE_CONTROL)
            .and_then(|v| v.to_str().ok()),
        Some("private, no-cache")
    );
}

#[test]
fn has_dot_segment_rejects_windows_backslash_dot_segments() {
    use percent_encoding::percent_decode_str;

    let decoded_pct = percent_decode_str("/%5C..%5Csecret.txt").decode_utf8_lossy();
    for path in [
        "\\..\\",
        "/sub\\..\\file.txt",
        "/sub\\.\\file.txt",
        decoded_pct.as_ref(),
    ] {
        assert!(
            middleware::has_dot_segment_for_platform(path, true),
            "Windows must reject backslash dot segment: {path:?}"
        );
        assert!(
            !middleware::has_dot_segment_for_platform(path, false),
            "Unix treats backslash as literal filename character: {path:?}"
        );
    }
    assert!(middleware::has_dot_segment_for_platform(
        "/sub/../file.txt",
        true
    ));
    assert!(middleware::has_dot_segment_for_platform(
        "/sub/../file.txt",
        false
    ));
    assert!(!middleware::has_dot_segment_for_platform(
        "/sub/file..txt",
        true
    ));
}
