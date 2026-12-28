//! Loopback HTTP benchmark comparing two `http-server` executables.
//!
//! Runs paired, alternating rounds over a shared temporary fixture and emits a
//! human-readable summary table plus optional structured JSON via `--json-out`.

use std::collections::HashMap;
use std::env;
use std::fmt::Write as _;
use std::fs::{self, File};
use std::io::{Read, Seek, SeekFrom, Write};
use std::net::{Ipv4Addr, SocketAddrV4, TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitCode, ExitStatus, Stdio};
use std::sync::{Condvar, Mutex};
use std::thread;
use std::time::{Duration, Instant};

use filetime::{FileTime, set_file_mtime};
use flate2::bufread::GzDecoder;
use serde::Serialize;
use tempfile::{Builder as TempDirBuilder, TempDir};

const DEFAULT_SAMPLES: u64 = 6;
const DEFAULT_WARMUP: u64 = 8;
const CONCURRENT_THREADS: usize = 16;
const CONCURRENT_REQS_PER_THREAD: u64 = 250;
const STATIC_SMALL_REQS: u64 = 2_000;
const STATIC_LARGE_REQS: u64 = 32;
const DIRECTORY_JSON_REQS: u64 = 600;
const DIRECTORY_HTML_REQS: u64 = 400;
const GZIP_COMPRESSIBLE_REQS: u64 = 200;

const SMALL_BYTES: usize = 1024;
const LARGE_BYTES: usize = 8 * 1024 * 1024;
const COMPRESSIBLE_BYTES: usize = 128 * 1024;
const MAX_HEAD_BYTES: usize = 64 * 1024;
const MAX_HTML_BODY_BYTES: usize = 2 * 1024 * 1024;
const MAX_CHUNK_LINE_BYTES: usize = 1024;
const MAX_TRAILER_LINES: usize = 64;
const MAX_TRAILER_LINE_BYTES: usize = 8 * 1024;
const PORT_BIND_MAX_ATTEMPTS: usize = 5;
const STDERR_SNIPPET_LIMIT: usize = 4096;
const IO_TIMEOUT: Duration = Duration::from_secs(6);
const READY_TIMEOUT: Duration = Duration::from_secs(6);
const READY_POLL_INTERVAL: Duration = Duration::from_millis(1);
const STOP_TIMEOUT: Duration = Duration::from_secs(8);
const DROP_SIGTERM_GRACE: Duration = Duration::from_millis(500);
const FIXED_MTIME_SECS: i64 = 1_577_934_245;
const FIXED_MTIME_RFC3339: &str = "2020-01-02T03:04:05Z";
const README_ADMONITION_SENTINEL: &str = "benchmark-admonition-verified";
const README_TAIL_SENTINEL: &str = "benchmark-readme-tail-verified";
const README_LINK_URL: &str = "https://example.com/docs";
const JSON_SCHEMA_VERSION: u32 = 1;

const ALL_WORKLOAD_NAMES: &[&str] = &[
    "static-small",
    "static-large",
    "directory-json",
    "directory-html-readme",
    "concurrent-small-16",
    "gzip-compressible",
];

const HELP: &str = "\
Usage: benchmark [--samples N] [--warmup N] [--requests N] [--only WORKLOAD] [--scratch DIR] [--json-out PATH] [--label-a NAME] [--label-b NAME] <candidate-bin> <reference-bin>
Compare two http-server executables over IPv4 loopback.
Defaults: --samples 6, --warmup 8, --label-a candidate, --label-b reference.
--requests overrides the timed request count per workload (rounded up to a multiple of 16 for concurrent-small-16).
--only selects one or more workloads (repeatable or comma-separated): static-small, static-large, directory-json, directory-html-readme, concurrent-small-16, gzip-compressible.
";

#[derive(Debug, Clone)]
struct Options {
    samples: u64,
    warmup: u64,
    requests: Option<u64>,
    only: Vec<&'static str>,
    scratch: Option<PathBuf>,
    json_out: Option<PathBuf>,
    label_a: String,
    label_b: String,
    candidate: PathBuf,
    reference: PathBuf,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum EncodingMode {
    Identity,
    Gzip,
}

impl EncodingMode {
    const fn accept_header(self) -> &'static str {
        match self {
            Self::Identity => "identity",
            Self::Gzip => "gzip",
        }
    }

    const fn expected_encoding(self) -> &'static str {
        match self {
            Self::Identity => "identity",
            Self::Gzip => "gzip",
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum MediaMatch {
    Exact(&'static str),
    MediaType(&'static str),
}

impl MediaMatch {
    fn check(self, value: &str) -> Result<(), String> {
        match self {
            Self::Exact(expected) => {
                if value != expected {
                    return Err(format!("expected Content-Type {expected}, got {value}"));
                }
            }
            Self::MediaType(expected) => {
                let media = value.split(';').next().unwrap_or("").trim();
                if !media.eq_ignore_ascii_case(expected) {
                    return Err(format!(
                        "expected Content-Type media {expected}, got {value}"
                    ));
                }
            }
        }
        Ok(())
    }
}

#[derive(Debug, Clone)]
enum BodyExpectation {
    Exact(Vec<u8>),
    HtmlMarkers(Vec<String>),
}

#[derive(Debug, Clone)]
struct Workload {
    name: &'static str,
    target: &'static str,
    encoding: EncodingMode,
    media: MediaMatch,
    expectation: BodyExpectation,
    requests_per_thread: u64,
    concurrency: usize,
    gzip_phase: bool,
}

impl Workload {
    fn total_requests(&self) -> u64 {
        self.requests_per_thread
            .saturating_mul(self.concurrency as u64)
    }

    fn max_body_bytes(&self) -> usize {
        match &self.expectation {
            BodyExpectation::Exact(bytes) => bytes.len(),
            BodyExpectation::HtmlMarkers(_) => MAX_HTML_BODY_BYTES,
        }
    }

    fn request_bytes(&self) -> Vec<u8> {
        format!(
            "GET {} HTTP/1.1\r\nHost: fixture.test\r\nAccept-Encoding: {}\r\n\r\n",
            self.target,
            self.encoding.accept_header()
        )
        .into_bytes()
    }
}

#[derive(Debug, Default, Clone)]
struct WorkloadSamples {
    rates: Vec<f64>,
    cpu_fractions: Vec<Option<f64>>,
    cpu_cores: Vec<Option<f64>>,
    latencies_ms: Vec<f64>,
    sample_p50_ms: Vec<f64>,
    sample_p95_ms: Vec<f64>,
    sample_p99_ms: Vec<f64>,
    peak_rss_kib: Vec<Option<u64>>,
    body_bytes: Vec<usize>,
    wire_bytes: Vec<usize>,
}

#[derive(Debug)]
struct ServerState {
    label: String,
    path: PathBuf,
    binary_size_bytes: u64,
    cold_startup_ms: Vec<f64>,
    idle_rss_kib: Vec<Option<u64>>,
    peak_rss_kib: Vec<Option<u64>>,
    workloads: Vec<WorkloadSamples>,
}

impl ServerState {
    fn new(label: String, path: PathBuf, workload_count: usize) -> Result<Self, String> {
        let resolved = fs::canonicalize(&path)
            .map_err(|err| format!("cannot resolve executable {}: {err}", path.display()))?;
        let meta = fs::metadata(&resolved)
            .map_err(|err| format!("cannot stat executable {}: {err}", resolved.display()))?;
        if !meta.is_file() {
            return Err(format!(
                "executable path is not a file: {}",
                resolved.display()
            ));
        }
        Ok(Self {
            label,
            path: resolved,
            binary_size_bytes: meta.len(),
            cold_startup_ms: Vec::new(),
            idle_rss_kib: Vec::new(),
            peak_rss_kib: Vec::new(),
            workloads: vec![WorkloadSamples::default(); workload_count],
        })
    }
}

struct ServerGuard {
    child: Child,
    stderr_file: File,
    stopped: bool,
}

impl ServerGuard {
    fn spawn(exe: &Path, root: &Path, port: u16, gzip: bool) -> Result<(Self, Instant), String> {
        let stderr_file = tempfile::tempfile()
            .map_err(|err| format!("cannot create stderr capture file: {err}"))?;
        let stderr_child = stderr_file
            .try_clone()
            .map_err(|err| format!("cannot clone stderr capture fd: {err}"))?;
        let mut cmd = Command::new(exe);
        cmd.args(["-d", "site", "-p"])
            .arg(port.to_string())
            .current_dir(root)
            .env_clear()
            .env(
                "PATH",
                env::var_os("PATH").unwrap_or_else(|| "/bin:/usr/bin".into()),
            )
            .env("TZ", "UTC")
            .env("LC_ALL", "C")
            .env("XDG_CACHE_HOME", root.join("cache"))
            .stdin(Stdio::null())
            .stdout(Stdio::null())
            .stderr(Stdio::from(stderr_child));
        if gzip {
            cmd.arg("--gzip");
        }
        let started_at = Instant::now();
        let child = cmd
            .spawn()
            .map_err(|err| format!("failed to spawn {}: {err}", exe.display()))?;
        Ok((
            Self {
                child,
                stderr_file,
                stopped: false,
            },
            started_at,
        ))
    }

    fn pid(&self) -> u32 {
        self.child.id()
    }

    fn read_stderr_snippet(&mut self) -> String {
        read_stderr_snippet(&mut self.stderr_file)
    }

    fn wait_ready(&mut self, port: u16, started_at: Instant) -> Result<f64, String> {
        let addr = SocketAddrV4::new(Ipv4Addr::LOCALHOST, port);
        while started_at.elapsed() < READY_TIMEOUT {
            if let Some(status) = self
                .child
                .try_wait()
                .map_err(|err| format!("try_wait failed: {err}"))?
            {
                self.stopped = true;
                let stderr = self.read_stderr_snippet();
                return Err(format_server_error(
                    &format!("server exited before becoming ready ({status})"),
                    &stderr,
                ));
            }
            if probe_health(addr) {
                return Ok(started_at.elapsed().as_secs_f64() * 1_000.0);
            }
            thread::sleep(READY_POLL_INTERVAL);
        }
        let stderr = self.read_stderr_snippet();
        Err(format_server_error(
            "server did not answer GET /_/health with 200 OK within 6 seconds",
            &stderr,
        ))
    }

    fn stop(mut self) -> Result<(), String> {
        if let Some(status) = self
            .child
            .try_wait()
            .map_err(|err| format!("try_wait failed before stop: {err}"))?
        {
            self.stopped = true;
            let stderr = self.read_stderr_snippet();
            return Err(format_server_error(
                &format!("server exited during the sample ({status})"),
                &stderr,
            ));
        }
        send_sigterm(&mut self.child)?;
        let deadline = Instant::now() + STOP_TIMEOUT;
        while Instant::now() < deadline {
            if let Some(status) = self
                .child
                .try_wait()
                .map_err(|err| format!("try_wait failed while stopping: {err}"))?
            {
                self.stopped = true;
                if is_clean_stop_status(status) {
                    return Ok(());
                }
                let stderr = self.read_stderr_snippet();
                return Err(format_server_error(
                    &format!("server exited abnormally on stop ({status})"),
                    &stderr,
                ));
            }
            thread::sleep(Duration::from_millis(10));
        }
        let stderr = self.read_stderr_snippet();
        Err(format_server_error(
            "server did not exit after SIGTERM",
            &stderr,
        ))
    }
}

fn read_stderr_snippet(file: &mut File) -> String {
    if file.seek(SeekFrom::Start(0)).is_err() {
        return String::new();
    }
    let mut buf = Vec::new();
    let _ = file.take(STDERR_SNIPPET_LIMIT as u64).read_to_end(&mut buf);
    String::from_utf8_lossy(&buf).trim().to_owned()
}

fn format_server_error(base: &str, stderr: &str) -> String {
    if stderr.is_empty() {
        base.to_owned()
    } else {
        format!("{base}; stderr: {stderr}")
    }
}

fn is_bind_conflict(message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    lower.contains("address already in use")
        || lower.contains("eaddrinuse")
        || lower.contains("only one usage of each socket address")
        || lower.contains("cannot assign requested address")
}

fn is_clean_stop_status(status: ExitStatus) -> bool {
    if status.success() {
        return true;
    }
    #[cfg(unix)]
    {
        use std::os::unix::process::ExitStatusExt;
        if status.signal() == Some(libc::SIGTERM) {
            return true;
        }
    }
    false
}

fn start_server_with_retry(
    exe: &Path,
    root: &Path,
    gzip: bool,
) -> Result<(ServerGuard, u16, f64), String> {
    let mut last_err = String::new();
    for attempt in 1..=PORT_BIND_MAX_ATTEMPTS {
        let port = free_port()?;
        let (mut guard, started_at) = ServerGuard::spawn(exe, root, port, gzip)?;
        match guard.wait_ready(port, started_at) {
            Ok(startup_ms) => return Ok((guard, port, startup_ms)),
            Err(err) => {
                let retryable = guard.stopped && is_bind_conflict(&err);
                drop(guard);
                if retryable && attempt < PORT_BIND_MAX_ATTEMPTS {
                    last_err = err;
                    continue;
                }
                return Err(err);
            }
        }
    }
    Err(last_err)
}

impl Drop for ServerGuard {
    fn drop(&mut self) {
        if self.stopped {
            return;
        }
        if matches!(self.child.try_wait(), Ok(Some(_))) {
            self.stopped = true;
            return;
        }
        let _ = send_sigterm(&mut self.child);
        let deadline = Instant::now() + DROP_SIGTERM_GRACE;
        while Instant::now() < deadline {
            if matches!(self.child.try_wait(), Ok(Some(_))) {
                self.stopped = true;
                return;
            }
            thread::sleep(Duration::from_millis(10));
        }
        let _ = self.child.kill();
        let _ = self.child.wait();
        self.stopped = true;
    }
}

#[cfg(unix)]
fn send_sigterm(child: &mut Child) -> Result<(), String> {
    let pid =
        libc::pid_t::try_from(child.id()).map_err(|_| "server pid overflows pid_t".to_owned())?;
    // SAFETY: `pid` is a positive child PID owned by `self.child` and not yet reaped.
    let rc = unsafe { libc::kill(pid, libc::SIGTERM) };
    if rc != 0 {
        return Err(format!(
            "cannot send SIGTERM to server: {}",
            std::io::Error::last_os_error()
        ));
    }
    Ok(())
}

#[cfg(not(unix))]
fn send_sigterm(child: &mut Child) -> Result<(), String> {
    child
        .kill()
        .map_err(|err| format!("cannot terminate server: {err}"))
}

#[cfg(unix)]
fn client_cpu_time() -> Result<Option<Duration>, String> {
    let mut usage = std::mem::MaybeUninit::<libc::rusage>::zeroed();
    // SAFETY: `usage` is valid writable storage for `libc::rusage`, and
    // `RUSAGE_SELF` queries resource usage for the calling process.
    let rc = unsafe { libc::getrusage(libc::RUSAGE_SELF, usage.as_mut_ptr()) };
    if rc != 0 {
        return Err(format!(
            "getrusage failed: {}",
            std::io::Error::last_os_error()
        ));
    }
    // SAFETY: `getrusage` returned 0, so `usage` is fully initialized.
    let usage = unsafe { usage.assume_init() };
    let user_ns = timeval_to_ns(usage.ru_utime)?;
    let sys_ns = timeval_to_ns(usage.ru_stime)?;
    Ok(Some(Duration::from_nanos(user_ns.saturating_add(sys_ns))))
}

#[cfg(not(unix))]
fn client_cpu_time() -> Result<Option<Duration>, String> {
    Ok(None)
}

#[cfg(unix)]
fn timeval_to_ns(tv: libc::timeval) -> Result<u64, String> {
    let secs = u64::try_from(tv.tv_sec).map_err(|_| "negative rusage tv_sec".to_owned())?;
    let usecs = u64::try_from(tv.tv_usec).map_err(|_| "negative rusage tv_usec".to_owned())?;
    secs.checked_mul(1_000_000_000)
        .and_then(|s| s.checked_add(usecs.saturating_mul(1_000)))
        .ok_or_else(|| "rusage duration overflow".to_owned())
}

#[cfg(target_os = "linux")]
fn read_proc_rss_kib(pid: u32, field: &str) -> Option<u64> {
    let text = fs::read_to_string(format!("/proc/{pid}/status")).ok()?;
    parse_proc_status_kib(&text, field)
}

#[cfg(not(target_os = "linux"))]
fn read_proc_rss_kib(_pid: u32, _field: &str) -> Option<u64> {
    None
}

#[cfg(target_os = "linux")]
fn read_proc_peak_rss_kib(pid: u32) -> Option<u64> {
    let text = fs::read_to_string(format!("/proc/{pid}/status")).ok()?;
    parse_proc_peak_rss_kib(&text)
}

#[cfg(not(target_os = "linux"))]
fn read_proc_peak_rss_kib(_pid: u32) -> Option<u64> {
    None
}

#[cfg(any(target_os = "linux", test))]
fn parse_proc_peak_rss_kib(status: &str) -> Option<u64> {
    parse_proc_status_kib(status, "VmHWM").or_else(|| parse_proc_status_kib(status, "VmRSS"))
}

#[cfg(any(target_os = "linux", test))]
fn parse_proc_status_kib(status: &str, field: &str) -> Option<u64> {
    for line in status.lines() {
        let Some(rest) = line.strip_prefix(field).and_then(|s| s.strip_prefix(':')) else {
            continue;
        };
        let mut parts = rest.split_whitespace();
        let value = parts.next()?.parse::<u64>().ok()?;
        let unit = parts.next()?;
        if unit.eq_ignore_ascii_case("kB") {
            return Some(value);
        }
    }
    None
}

fn probe_health(addr: SocketAddrV4) -> bool {
    let Ok(mut stream) = TcpStream::connect_timeout(&addr.into(), Duration::from_millis(200))
    else {
        return false;
    };
    let _ = stream.set_read_timeout(Some(Duration::from_millis(200)));
    let _ = stream.set_write_timeout(Some(Duration::from_millis(200)));
    let _ = stream.set_nodelay(true);
    let mut rx = vec![0_u8; 4096];
    let mut decoded = Vec::new();
    let req = b"GET /_/health HTTP/1.1\r\nHost: fixture.test\r\nConnection: close\r\n\r\n";
    if stream.write_all(req).is_err() {
        return false;
    }
    let mut filled = 0_usize;
    let mut head_end: Option<usize> = None;
    let mut expected_end: Option<usize> = None;
    loop {
        match stream.read(&mut rx[filled..]) {
            Ok(0) => break,
            Ok(n) => {
                filled += n;
                if head_end.is_none()
                    && let Ok(end) = find_header_end(&rx[..filled], 0)
                {
                    head_end = Some(end);
                    if let Ok(head) = parse_response_head(&rx[..end], false)
                        && let Framing::ContentLength(len) = head.framing
                    {
                        expected_end = end.checked_add(len);
                    }
                }
                if let Some(end) = expected_end
                    && filled >= end
                {
                    break;
                }
                if filled == rx.len() {
                    return false;
                }
            }
            Err(_) => return false,
        }
    }
    let Some(head_end) = head_end else {
        return false;
    };
    let Ok(head) = parse_response_head(&rx[..head_end], false) else {
        return false;
    };
    if head.status != 200 {
        return false;
    }
    let raw_body = &rx[head_end..filled];
    let body = match head.framing {
        Framing::ContentLength(len) => {
            if raw_body.len() != len {
                return false;
            }
            raw_body
        }
        Framing::Chunked => {
            let mut decoder = ChunkedDecoder::new(16);
            let Ok(used) = decoder.feed(raw_body, &mut decoded) else {
                return false;
            };
            if !decoder.is_done() || used != raw_body.len() {
                return false;
            }
            &decoded
        }
        Framing::UntilClose => raw_body,
    };
    body == b"OK"
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Framing {
    ContentLength(usize),
    Chunked,
    UntilClose,
}

#[derive(Debug, PartialEq, Eq)]
struct ResponseHead {
    minor: u8,
    status: u16,
    headers: HashMap<String, String>,
    framing: Framing,
}

impl ResponseHead {
    fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).map(String::as_str)
    }
}

fn find_header_end(buf: &[u8], start: usize) -> Result<usize, String> {
    if buf.len() < 4 || start + 4 > buf.len() {
        return Err("header terminator not found".to_owned());
    }
    buf[start..]
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .map(|pos| start + pos + 4)
        .ok_or_else(|| "header terminator not found".to_owned())
}

fn parse_response_head(raw: &[u8], require_persistent: bool) -> Result<ResponseHead, String> {
    let text = std::str::from_utf8(raw).map_err(|_| "response headers are not UTF-8".to_owned())?;
    let trimmed = text
        .strip_suffix("\r\n\r\n")
        .ok_or_else(|| "missing header terminator".to_owned())?;
    let mut lines = trimmed.split("\r\n");
    let status_line = lines
        .next()
        .ok_or_else(|| "empty HTTP response".to_owned())?;
    let mut status_parts = status_line.splitn(3, ' ');
    let version = status_parts
        .next()
        .ok_or_else(|| "missing HTTP version".to_owned())?;
    let minor = match version {
        "HTTP/1.1" => 1,
        "HTTP/1.0" => 0,
        other => return Err(format!("unsupported HTTP version: {other}")),
    };
    let status_str = status_parts
        .next()
        .ok_or_else(|| "missing HTTP status code".to_owned())?;
    if status_str.len() != 3 || !status_str.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!("invalid HTTP status code: {status_str}"));
    }
    let status = status_str
        .parse::<u16>()
        .map_err(|_| format!("invalid HTTP status code: {status_str}"))?;

    let mut headers: HashMap<String, String> = HashMap::new();
    for line in lines {
        let Some((name, val)) = line.split_once(':') else {
            return Err(format!("malformed header line: {line}"));
        };
        let key = name.trim().to_ascii_lowercase();
        if key.is_empty() {
            return Err("empty header name".to_owned());
        }
        let value = val.trim();
        headers
            .entry(key)
            .and_modify(|existing| {
                existing.push_str(", ");
                existing.push_str(value);
            })
            .or_insert_with(|| value.to_owned());
    }

    let framing = determine_framing(&headers)?;
    if require_persistent {
        let closes = headers.get("connection").is_some_and(|v| {
            v.split(',')
                .any(|tok| tok.trim().eq_ignore_ascii_case("close"))
        });
        if minor != 1 || closes || matches!(framing, Framing::UntilClose) {
            return Err("server did not provide persistent HTTP/1.1".to_owned());
        }
    }

    Ok(ResponseHead {
        minor,
        status,
        headers,
        framing,
    })
}

fn determine_framing(headers: &HashMap<String, String>) -> Result<Framing, String> {
    let te = headers.get("transfer-encoding");
    let cl = headers.get("content-length");
    if te.is_some() && cl.is_some() {
        return Err("response contains both Transfer-Encoding and Content-Length".to_owned());
    }
    if let Some(te_val) = te {
        if te_val.trim().eq_ignore_ascii_case("chunked") {
            return Ok(Framing::Chunked);
        }
        return Err(format!("unsupported Transfer-Encoding: {te_val}"));
    }
    if let Some(cl_val) = cl {
        let mut parsed: Option<usize> = None;
        for part in cl_val.split(',') {
            let trimmed = part.trim();
            if trimmed.is_empty() || !trimmed.bytes().all(|b| b.is_ascii_digit()) {
                return Err(format!("invalid Content-Length: {cl_val}"));
            }
            let n = trimmed
                .parse::<usize>()
                .map_err(|_| format!("invalid Content-Length: {cl_val}"))?;
            if let Some(prev) = parsed
                && prev != n
            {
                return Err(format!("conflicting Content-Length values: {cl_val}"));
            }
            parsed = Some(n);
        }
        let len = parsed.ok_or_else(|| format!("invalid Content-Length: {cl_val}"))?;
        return Ok(Framing::ContentLength(len));
    }
    Ok(Framing::UntilClose)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ChunkState {
    SizeLine,
    Data(usize),
    DataCr,
    DataLf,
    TrailerStart,
    TrailerLine,
    TrailerLineLf,
    TrailerFinalLf,
    Done,
}

struct ChunkedDecoder {
    state: ChunkState,
    line_buf: Vec<u8>,
    max_body: usize,
    trailer_lines: usize,
    trailer_line_len: usize,
}

impl ChunkedDecoder {
    fn new(max_body: usize) -> Self {
        Self {
            state: ChunkState::SizeLine,
            line_buf: Vec::with_capacity(64),
            max_body,
            trailer_lines: 0,
            trailer_line_len: 0,
        }
    }

    fn is_done(&self) -> bool {
        self.state == ChunkState::Done
    }

    fn feed(&mut self, input: &[u8], out: &mut Vec<u8>) -> Result<usize, String> {
        let mut pos = 0_usize;
        while pos < input.len() {
            match self.state {
                ChunkState::Done => return Ok(pos),
                ChunkState::SizeLine => {
                    let b = input[pos];
                    pos += 1;
                    if b == b'\n' {
                        let size = parse_chunk_size_line(&self.line_buf)?;
                        self.line_buf.clear();
                        if size == 0 {
                            self.state = ChunkState::TrailerStart;
                        } else {
                            let new_len = out
                                .len()
                                .checked_add(size)
                                .ok_or_else(|| "chunked body size overflow".to_owned())?;
                            if new_len > self.max_body {
                                return Err(format!(
                                    "chunked response exceeds {}-byte limit",
                                    self.max_body
                                ));
                            }
                            self.state = ChunkState::Data(size);
                        }
                    } else {
                        if self.line_buf.len() >= MAX_CHUNK_LINE_BYTES {
                            return Err("chunk size line too long".to_owned());
                        }
                        self.line_buf.push(b);
                    }
                }
                ChunkState::Data(remaining) => {
                    let take = remaining.min(input.len() - pos);
                    out.extend_from_slice(&input[pos..pos + take]);
                    pos += take;
                    if take == remaining {
                        self.state = ChunkState::DataCr;
                    } else {
                        self.state = ChunkState::Data(remaining - take);
                    }
                }
                ChunkState::DataCr => {
                    if input[pos] != b'\r' {
                        return Err("missing CR after chunk data".to_owned());
                    }
                    pos += 1;
                    self.state = ChunkState::DataLf;
                }
                ChunkState::DataLf => {
                    if input[pos] != b'\n' {
                        return Err("missing LF after chunk data".to_owned());
                    }
                    pos += 1;
                    self.state = ChunkState::SizeLine;
                }
                ChunkState::TrailerStart => {
                    let b = input[pos];
                    pos += 1;
                    if b == b'\r' {
                        self.state = ChunkState::TrailerFinalLf;
                    } else if b == b'\n' {
                        return Err("chunked trailer missing CR".to_owned());
                    } else {
                        if self.trailer_lines >= MAX_TRAILER_LINES {
                            return Err("too many chunked trailer lines".to_owned());
                        }
                        self.trailer_lines += 1;
                        self.trailer_line_len = 1;
                        self.state = ChunkState::TrailerLine;
                    }
                }
                ChunkState::TrailerLine => {
                    let b = input[pos];
                    pos += 1;
                    if b == b'\r' {
                        self.state = ChunkState::TrailerLineLf;
                    } else if b == b'\n' {
                        return Err("chunked trailer line missing CR".to_owned());
                    } else {
                        self.trailer_line_len += 1;
                        if self.trailer_line_len > MAX_TRAILER_LINE_BYTES {
                            return Err("chunked trailer line too long".to_owned());
                        }
                    }
                }
                ChunkState::TrailerLineLf => {
                    if input[pos] != b'\n' {
                        return Err("missing LF after CR in chunked trailer".to_owned());
                    }
                    pos += 1;
                    self.state = ChunkState::TrailerStart;
                }
                ChunkState::TrailerFinalLf => {
                    if input[pos] != b'\n' {
                        return Err("invalid trailer terminator".to_owned());
                    }
                    pos += 1;
                    self.state = ChunkState::Done;
                }
            }
        }
        Ok(pos)
    }
}

fn parse_chunk_size_line(line: &[u8]) -> Result<usize, String> {
    let without_cr = line
        .strip_suffix(b"\r")
        .ok_or_else(|| "chunk size line missing CR".to_owned())?;
    let hex_part = without_cr
        .split(|&b| b == b';')
        .next()
        .unwrap_or(&[])
        .trim_ascii();
    if hex_part.is_empty() {
        return Err("empty chunk size".to_owned());
    }
    if !hex_part.iter().all(u8::is_ascii_hexdigit) {
        return Err(format!(
            "invalid chunk size: {}",
            String::from_utf8_lossy(hex_part)
        ));
    }
    let hex_str = std::str::from_utf8(hex_part).map_err(|_| "non-UTF-8 chunk size".to_owned())?;
    usize::from_str_radix(hex_str, 16).map_err(|_| format!("invalid chunk size: {hex_str}"))
}

struct ResponseMetrics {
    latency_ms: f64,
    wire_bytes: usize,
    body_bytes: usize,
}

struct HttpClient {
    stream: TcpStream,
    rx: Vec<u8>,
    decoded: Vec<u8>,
    gunzip: Vec<u8>,
}

impl HttpClient {
    fn connect(port: u16, max_body_bytes: usize, gzip: bool) -> Result<Self, String> {
        let addr = SocketAddrV4::new(Ipv4Addr::LOCALHOST, port);
        let stream = TcpStream::connect_timeout(&addr.into(), IO_TIMEOUT)
            .map_err(|err| format!("connect failed: {err}"))?;
        stream
            .set_read_timeout(Some(IO_TIMEOUT))
            .map_err(|err| format!("set_read_timeout failed: {err}"))?;
        stream
            .set_write_timeout(Some(IO_TIMEOUT))
            .map_err(|err| format!("set_write_timeout failed: {err}"))?;
        stream
            .set_nodelay(true)
            .map_err(|err| format!("set_nodelay failed: {err}"))?;
        let rx_cap = (max_body_bytes + 8192).max(64 * 1024);
        let gunzip_cap = if gzip { max_body_bytes + 1 } else { 0 };
        Ok(Self {
            stream,
            rx: vec![0_u8; rx_cap],
            decoded: Vec::with_capacity(if max_body_bytes <= 2 * 1024 * 1024 {
                max_body_bytes
            } else {
                64 * 1024
            }),
            gunzip: Vec::with_capacity(gunzip_cap),
        })
    }

    fn execute(&mut self, req: &[u8], workload: &Workload) -> Result<ResponseMetrics, String> {
        let max_body = workload.max_body_bytes();
        let mut filled = 0_usize;
        let mut scan_from = 0_usize;
        let start = Instant::now();
        self.stream
            .write_all(req)
            .map_err(|err| format!("request write failed: {err}"))?;

        let head_end = loop {
            if let Ok(end) = find_header_end(&self.rx[..filled], scan_from) {
                break end;
            }
            if filled >= MAX_HEAD_BYTES {
                return Err("response headers too large".to_owned());
            }
            scan_from = filled.saturating_sub(3);
            let read_end = (filled + 8192).min(self.rx.len()).min(MAX_HEAD_BYTES);
            let n = self
                .stream
                .read(&mut self.rx[filled..read_end])
                .map_err(|err| format!("header read failed: {err}"))?;
            if n == 0 {
                return Err("connection closed before headers completed".to_owned());
            }
            filled += n;
        };

        let head = parse_response_head(&self.rx[..head_end], true)?;
        if head.status != 200 {
            return Err(format!("expected HTTP 200, got HTTP {}", head.status));
        }

        let wire_bytes = match head.framing {
            Framing::ContentLength(len) => {
                if len > max_body {
                    return Err(format!("response body exceeds {max_body} bytes ({len})"));
                }
                let end = head_end
                    .checked_add(len)
                    .ok_or_else(|| "response length overflow".to_owned())?;
                if filled > end {
                    return Err("extra data after response body".to_owned());
                }
                if self.rx.len() < end {
                    self.rx.resize(end, 0);
                }
                while filled < end {
                    let n = self
                        .stream
                        .read(&mut self.rx[filled..end])
                        .map_err(|err| format!("body read failed: {err}"))?;
                    if n == 0 {
                        return Err("connection closed before body completed".to_owned());
                    }
                    filled += n;
                }
                len
            }
            Framing::Chunked => {
                self.decoded.clear();
                let mut decoder = ChunkedDecoder::new(max_body);
                let mut offset = head_end;
                let mut chunked_wire_bytes = 0_usize;
                loop {
                    let used = decoder.feed(&self.rx[offset..filled], &mut self.decoded)?;
                    chunked_wire_bytes = chunked_wire_bytes
                        .checked_add(used)
                        .ok_or_else(|| "chunked wire byte count overflow".to_owned())?;
                    offset += used;
                    if decoder.is_done() {
                        if offset != filled {
                            return Err("extra data after chunked response".to_owned());
                        }
                        break;
                    }
                    if offset == filled {
                        offset = 0;
                        filled = 0;
                    } else if offset > 0 {
                        self.rx.copy_within(offset..filled, 0);
                        filled -= offset;
                        offset = 0;
                    }
                    let read_end = (filled + 65_536).min(self.rx.len());
                    let n = self
                        .stream
                        .read(&mut self.rx[filled..read_end])
                        .map_err(|err| format!("chunked body read failed: {err}"))?;
                    if n == 0 {
                        return Err("connection closed before chunked body completed".to_owned());
                    }
                    filled += n;
                }
                chunked_wire_bytes
            }
            Framing::UntilClose => {
                return Err("server did not frame persistent response".to_owned());
            }
        };

        let latency_ms = start.elapsed().as_secs_f64() * 1_000.0;

        let media = head.header("content-type").unwrap_or("(missing)");
        workload.media.check(media)?;
        let encoding = head
            .header("content-encoding")
            .unwrap_or("identity")
            .trim()
            .to_ascii_lowercase();
        if encoding != workload.encoding.expected_encoding() {
            return Err(format!(
                "expected Content-Encoding {}, got {encoding}",
                workload.encoding.expected_encoding()
            ));
        }

        let wire_body = match head.framing {
            Framing::ContentLength(_) => &self.rx[head_end..head_end + wire_bytes],
            Framing::Chunked => &self.decoded,
            Framing::UntilClose => unreachable!("rejected above"),
        };

        let body_slice = match workload.encoding {
            EncodingMode::Identity => wire_body,
            EncodingMode::Gzip => {
                self.gunzip.clear();
                let mut decoder = GzDecoder::new(wire_body);
                let mut limited = (&mut decoder).take((max_body + 1) as u64);
                limited
                    .read_to_end(&mut self.gunzip)
                    .map_err(|err| format!("gzip decompression failed: {err}"))?;
                if self.gunzip.len() > max_body {
                    return Err(format!("decompressed body exceeds {max_body} bytes"));
                }
                if !decoder.get_ref().is_empty() {
                    return Err(format!(
                        "unexpected {} trailing bytes after gzip member",
                        decoder.get_ref().len()
                    ));
                }
                &self.gunzip
            }
        };

        match &workload.expectation {
            BodyExpectation::Exact(expected) => check_exact_body(expected, body_slice)?,
            BodyExpectation::HtmlMarkers(markers) => check_html_markers(markers, body_slice)?,
        }

        Ok(ResponseMetrics {
            latency_ms,
            wire_bytes,
            body_bytes: body_slice.len(),
        })
    }
}

fn check_exact_body(expected: &[u8], got: &[u8]) -> Result<(), String> {
    if expected != got {
        return Err(format!(
            "body mismatch (expected {} bytes, got {} bytes)",
            expected.len(),
            got.len()
        ));
    }
    Ok(())
}

fn check_html_markers(markers: &[String], body: &[u8]) -> Result<(), String> {
    let html =
        std::str::from_utf8(body).map_err(|_| "HTML response is not valid UTF-8".to_owned())?;
    for marker in markers {
        if !html.contains(marker.as_str()) {
            return Err(format!("HTML response missing expected marker: {marker:?}"));
        }
    }
    Ok(())
}

fn free_port() -> Result<u16, String> {
    let listener = TcpListener::bind(SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0))
        .map_err(|err| format!("cannot bind ephemeral port: {err}"))?;
    let port = listener
        .local_addr()
        .map_err(|err| format!("cannot read ephemeral port: {err}"))?
        .port();
    Ok(port)
}

fn build_fixture(root: &Path, requests_override: Option<u64>) -> Result<Vec<Workload>, String> {
    let site = root.join("site");
    let listing_dir = site.join("listing");
    let readme_dir = site.join("readme-dir");
    let cache_dir = root.join("cache");
    for dir in [&listing_dir, &readme_dir, &cache_dir] {
        fs::create_dir_all(dir)
            .map_err(|err| format!("cannot create fixture dir {}: {err}", dir.display()))?;
    }

    let small: Vec<u8> = (0..SMALL_BYTES).map(|i| (i % 256) as u8).collect();
    let mut large = Vec::with_capacity(LARGE_BYTES);
    for _ in 0..(LARGE_BYTES / SMALL_BYTES) {
        large.extend_from_slice(&small);
    }
    write_file(&site.join("small.bin"), &small)?;
    write_file(&site.join("large.bin"), &large)?;

    let mtime = FileTime::from_unix_time(FIXED_MTIME_SECS, 0);
    let entry_body = b"benchmark entry\n";
    let mut listing_json =
        String::from("{\"current_path\":\"/listing/\",\"parent_path\":\"/\",\"files\":[");
    for i in 0..64 {
        let name = format!("entry-{i:02}.txt");
        let path = listing_dir.join(&name);
        write_file(&path, entry_body)?;
        set_file_mtime(&path, mtime)
            .map_err(|err| format!("cannot set mtime on {}: {err}", path.display()))?;
        if i > 0 {
            listing_json.push(',');
        }
        let _ = write!(
            listing_json,
            "{{\"name\":\"{name}\",\"size\":{},\"is_directory\":false,\"mod_time\":\"{FIXED_MTIME_RFC3339}\",\"path\":\"/listing/{name}\"}}",
            entry_body.len()
        );
    }
    listing_json.push_str("]}\n");

    let readme_entry = b"readme directory entry\n";
    for i in 0..32 {
        let name = format!("item-{i:02}.txt");
        let path = readme_dir.join(&name);
        write_file(&path, readme_entry)?;
        set_file_mtime(&path, mtime)
            .map_err(|err| format!("cannot set mtime on {}: {err}", path.display()))?;
    }
    let readme = build_readme_markdown();
    let readme_path = readme_dir.join("README.md");
    write_file(&readme_path, readme.as_bytes())?;
    set_file_mtime(&readme_path, mtime)
        .map_err(|err| format!("cannot set mtime on {}: {err}", readme_path.display()))?;

    let compressible = build_compressible_json(COMPRESSIBLE_BYTES)?;
    write_file(&site.join("compressible.json"), &compressible)?;

    let html_markers = vec![
        "<h1".to_owned(),
        "<h2".to_owned(),
        "<table>".to_owned(),
        "<th>".to_owned(),
        "<td>".to_owned(),
        "<ul>".to_owned(),
        "<li>".to_owned(),
        "<pre><code".to_owned(),
        format!("href=\"{README_LINK_URL}\""),
        "admonition-note".to_owned(),
        README_ADMONITION_SENTINEL.to_owned(),
        README_TAIL_SENTINEL.to_owned(),
        "item-00.txt".to_owned(),
        "item-31.txt".to_owned(),
    ];

    let concurrent_per_thread = requests_override
        .map(|total| total.div_ceil(CONCURRENT_THREADS as u64).max(1))
        .unwrap_or(CONCURRENT_REQS_PER_THREAD);

    Ok(vec![
        Workload {
            name: "static-small",
            target: "/small.bin",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(small.clone()),
            requests_per_thread: requests_override.unwrap_or(STATIC_SMALL_REQS),
            concurrency: 1,
            gzip_phase: false,
        },
        Workload {
            name: "static-large",
            target: "/large.bin",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(large),
            requests_per_thread: requests_override.unwrap_or(STATIC_LARGE_REQS),
            concurrency: 1,
            gzip_phase: false,
        },
        Workload {
            name: "directory-json",
            target: "/listing/?output=json",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/json"),
            expectation: BodyExpectation::Exact(listing_json.into_bytes()),
            requests_per_thread: requests_override.unwrap_or(DIRECTORY_JSON_REQS),
            concurrency: 1,
            gzip_phase: false,
        },
        Workload {
            name: "directory-html-readme",
            target: "/readme-dir/",
            encoding: EncodingMode::Identity,
            media: MediaMatch::MediaType("text/html"),
            expectation: BodyExpectation::HtmlMarkers(html_markers),
            requests_per_thread: requests_override.unwrap_or(DIRECTORY_HTML_REQS),
            concurrency: 1,
            gzip_phase: false,
        },
        Workload {
            name: "concurrent-small-16",
            target: "/small.bin",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(small),
            requests_per_thread: concurrent_per_thread,
            concurrency: CONCURRENT_THREADS,
            gzip_phase: false,
        },
        Workload {
            name: "gzip-compressible",
            target: "/compressible.json",
            encoding: EncodingMode::Gzip,
            media: MediaMatch::MediaType("application/json"),
            expectation: BodyExpectation::Exact(compressible),
            requests_per_thread: requests_override.unwrap_or(GZIP_COMPRESSIBLE_REQS),
            concurrency: 1,
            gzip_phase: true,
        },
    ])
}

fn select_workloads(workloads: Vec<Workload>, only: &[&'static str]) -> Vec<Workload> {
    if only.is_empty() {
        return workloads;
    }
    workloads
        .into_iter()
        .filter(|w| only.contains(&w.name))
        .collect()
}

fn write_file(path: &Path, bytes: &[u8]) -> Result<(), String> {
    fs::write(path, bytes).map_err(|err| format!("cannot write {}: {err}", path.display()))
}

fn build_readme_markdown() -> String {
    let mut doc = format!(
        "# Benchmark Directory Overview\n\n\
> [!NOTE]\n\
> {README_ADMONITION_SENTINEL}: directory listings render GFM tables, lists, code fences, links, and admonitions.\n\n\
See [Fixture Documentation]({README_LINK_URL}) for details.\n\n\
## Summary Table\n\n\
| Workload | Payload | Verification | Mode |\n\
| :--- | ---: | :--- | :---: |\n\
| static-small | 1 KiB | exact bytes | sequential |\n\
| static-large | 8 MiB | exact bytes | sequential |\n\
| directory-json | 64 entries | exact JSON | sequential |\n\
| directory-html-readme | 32 files + README | HTML markers | sequential |\n\
| gzip-compressible | 128 KiB JSON | gunzip exact | gzip |\n\
| concurrent-small-16 | 1 KiB x 16 | exact bytes | keep-alive |\n\n\
## Checklist\n\n\
- [x] Persistent HTTP/1.1 connections over IPv4 loopback\n\
- [x] Paired alternating rounds between candidate and reference binaries\n\
- [ ] Cold startup and RSS footprint captured per sample\n\n\
1. Start the server with logs discarded.\n\
2. Poll `/_/health` until HTTP 200 `OK`.\n\
3. Warm each workload before collecting timed latencies.\n\n\
## Example Code\n\n\
```rust\n\
fn median(sorted: &[f64]) -> f64 {{\n\
    (sorted[(sorted.len() - 1) / 2] + sorted[sorted.len() / 2]) / 2.0\n\
}}\n\
```\n\n\
```sh\n\
cargo run --release --example benchmark -- ./candidate ./reference\n\
```\n\n"
    );

    let mut section = 1_usize;
    while doc.len() < 7_900 {
        let _ = write!(
            doc,
            "### Section {section}: Operational Notes\n\n\
Static files, directory metadata, and Markdown fragments exercise template escaping, \
heading generation, table alignment, and inline code spans. Compare throughput using \
paired rounds and inspect sample ranges alongside client CPU fraction.\n\n\
- Item {section}.1: Keep-alive connection reuse avoids repeated TCP handshakes.\n\
- Item {section}.2: Checksum verification rejects silent truncation or framing bugs.\n\
- Item {section}.3: Reference link at [docs-{section}]({README_LINK_URL}#{section}).\n\n\
| Metric | Value | Notes |\n\
| --- | --- | --- |\n\
| section | {section} | deterministic fixture |\n\
| status | ready | [link]({README_LINK_URL}) |\n\n"
        );
        section += 1;
    }

    let _ = writeln!(doc, "## Footer\n\nEnd marker: {README_TAIL_SENTINEL}.");
    doc
}

fn build_compressible_json(target_bytes: usize) -> Result<Vec<u8>, String> {
    let mut out = String::with_capacity(target_bytes + 256);
    out.push('[');
    let mut i = 0_usize;
    while out.len() + 260 < target_bytes {
        if i > 0 {
            out.push(',');
        }
        let _ = write!(
            out,
            "{{\"id\":{i},\"service\":\"http-server\",\"region\":\"loopback\",\"status\":\"ok\",\"path\":\"/api/v1/items/{}\",\"tags\":[\"static\",\"benchmark\",\"gzip\",\"keep-alive\"],\"message\":\"deterministic compressible benchmark payload record\"}}",
            i % 32
        );
        i += 1;
    }
    let prefix = if i > 0 {
        ",{\"id\":999999,\"padding\":\""
    } else {
        "{\"id\":999999,\"padding\":\""
    };
    let closing = if i > 0 { "\"}]" } else { "\"}" };
    if out.len() + prefix.len() + closing.len() > target_bytes {
        return Err(format!(
            "target compressible JSON size {target_bytes} is too small"
        ));
    }
    out.push_str(prefix);
    let pad_len = target_bytes - out.len() - closing.len();
    for _ in 0..pad_len {
        out.push('x');
    }
    out.push_str(closing);
    let bytes = out.into_bytes();
    if bytes.len() != target_bytes {
        return Err(format!(
            "compressible JSON length mismatch: {} != {target_bytes}",
            bytes.len()
        ));
    }
    Ok(bytes)
}

#[derive(Default)]
struct GateState {
    ready: usize,
    finished: usize,
    go: bool,
    aborted: bool,
}

struct SyncGate {
    total: usize,
    state: Mutex<GateState>,
    cv: Condvar,
}

impl SyncGate {
    fn new(total: usize) -> Self {
        Self {
            total,
            state: Mutex::new(GateState::default()),
            cv: Condvar::new(),
        }
    }

    fn worker_ready_and_wait(&self) -> bool {
        let mut st = self.state.lock().expect("sync gate lock poisoned");
        st.ready += 1;
        if st.ready == self.total {
            self.cv.notify_all();
        }
        while !st.go && !st.aborted {
            st = self.cv.wait(st).expect("sync gate lock poisoned");
        }
        !st.aborted
    }

    fn worker_finished(&self) {
        let mut st = self.state.lock().expect("sync gate lock poisoned");
        st.finished += 1;
        if st.finished == self.total {
            self.cv.notify_all();
        }
    }

    fn abort(&self) {
        let mut st = self.state.lock().expect("sync gate lock poisoned");
        st.aborted = true;
        self.cv.notify_all();
    }

    fn wait_all_ready_and_go(&self) -> bool {
        let mut st = self.state.lock().expect("sync gate lock poisoned");
        while st.ready < self.total && !st.aborted {
            st = self.cv.wait(st).expect("sync gate lock poisoned");
        }
        if st.aborted {
            return false;
        }
        st.go = true;
        self.cv.notify_all();
        true
    }

    fn wait_all_finished(&self) {
        let mut st = self.state.lock().expect("sync gate lock poisoned");
        while st.finished < self.total && !st.aborted {
            st = self.cv.wait(st).expect("sync gate lock poisoned");
        }
    }
}

struct GateWorkerGuard<'a> {
    gate: &'a SyncGate,
    completed: bool,
}

impl<'a> GateWorkerGuard<'a> {
    fn new(gate: &'a SyncGate) -> Self {
        Self {
            gate,
            completed: false,
        }
    }

    fn finish(mut self) {
        self.completed = true;
        self.gate.worker_finished();
    }
}

impl Drop for GateWorkerGuard<'_> {
    fn drop(&mut self) {
        if !self.completed {
            self.gate.abort();
        }
    }
}

enum WorkerOutcome {
    Completed(Vec<f64>, usize, usize),
    Aborted,
}

fn compute_rate_and_cpu(
    total_requests: u64,
    concurrency: usize,
    elapsed: Duration,
    cpu_delta: Option<Duration>,
) -> Result<(f64, Option<f64>, Option<f64>), String> {
    let elapsed_secs = elapsed.as_secs_f64();
    if !elapsed_secs.is_finite() || elapsed_secs <= 0.0 {
        return Err("elapsed duration was zero; cannot compute throughput".to_owned());
    }
    let rate = total_requests as f64 / elapsed_secs;
    if !rate.is_finite() {
        return Err("computed throughput is not finite".to_owned());
    }
    let (cpu_per_thread, cpu_cores) = match cpu_delta {
        Some(delta) => {
            let cores = delta.as_secs_f64() / elapsed_secs;
            let per_thread = cores / (concurrency.max(1) as f64);
            if cores.is_finite() && per_thread.is_finite() {
                (Some(per_thread), Some(cores))
            } else {
                (None, None)
            }
        }
        None => (None, None),
    };
    Ok((rate, cpu_per_thread, cpu_cores))
}

fn record_sample_latencies(samples: &mut WorkloadSamples, mut sample_latencies: Vec<f64>) {
    if sample_latencies.is_empty() {
        return;
    }
    samples.latencies_ms.extend_from_slice(&sample_latencies);
    sort_f64(&mut sample_latencies);
    samples.sample_p50_ms.push(median_sorted(&sample_latencies));
    samples.sample_p95_ms.push(p95_sorted(&sample_latencies));
    samples.sample_p99_ms.push(p99_sorted(&sample_latencies));
}

fn measure_workload(
    port: u16,
    workload: &Workload,
    warmup: u64,
    samples: &mut WorkloadSamples,
) -> Result<(), String> {
    if workload.concurrency == 1 {
        let req = workload.request_bytes();
        let mut client = HttpClient::connect(
            port,
            workload.max_body_bytes(),
            workload.encoding == EncodingMode::Gzip,
        )?;
        for _ in 0..warmup {
            let _ = client.execute(&req, workload)?;
        }
        let cpu_start = client_cpu_time()?;
        let start = Instant::now();
        let mut sample_latencies = Vec::with_capacity(workload.requests_per_thread as usize);
        let mut last_body = 0_usize;
        let mut last_wire = 0_usize;
        for _ in 0..workload.requests_per_thread {
            let metrics = client.execute(&req, workload)?;
            sample_latencies.push(metrics.latency_ms);
            last_body = metrics.body_bytes;
            last_wire = metrics.wire_bytes;
        }
        let elapsed = start.elapsed();
        let cpu_end = client_cpu_time()?;
        let cpu_delta = match (cpu_start, cpu_end) {
            (Some(s), Some(e)) => Some(e.saturating_sub(s)),
            _ => None,
        };
        let (rate, cpu_fraction, cpu_cores) =
            compute_rate_and_cpu(workload.total_requests(), 1, elapsed, cpu_delta)?;
        record_sample_latencies(samples, sample_latencies);
        samples.rates.push(rate);
        samples.cpu_fractions.push(cpu_fraction);
        samples.cpu_cores.push(cpu_cores);
        samples.body_bytes.push(last_body);
        samples.wire_bytes.push(last_wire);
        return Ok(());
    }

    let req = workload.request_bytes();
    let gate = SyncGate::new(workload.concurrency);

    let (results, rate, cpu_fraction, cpu_cores) = thread::scope(|scope| {
        let mut handles = Vec::with_capacity(workload.concurrency);
        for _ in 0..workload.concurrency {
            let req_ref = &req;
            let gate_ref = &gate;
            handles.push(scope.spawn(move || -> Result<WorkerOutcome, String> {
                let worker_guard = GateWorkerGuard::new(gate_ref);
                let mut client = HttpClient::connect(
                    port,
                    workload.max_body_bytes(),
                    workload.encoding == EncodingMode::Gzip,
                )?;
                for _ in 0..warmup {
                    let _ = client.execute(req_ref, workload)?;
                }
                if !gate_ref.worker_ready_and_wait() {
                    return Ok(WorkerOutcome::Aborted);
                }
                let mut latencies = Vec::with_capacity(workload.requests_per_thread as usize);
                let mut last_body = 0_usize;
                let mut last_wire = 0_usize;
                for _ in 0..workload.requests_per_thread {
                    let metrics = client.execute(req_ref, workload)?;
                    latencies.push(metrics.latency_ms);
                    last_body = metrics.body_bytes;
                    last_wire = metrics.wire_bytes;
                }
                worker_guard.finish();
                Ok(WorkerOutcome::Completed(latencies, last_body, last_wire))
            }));
        }

        // Wait until all workers finish warmup before starting the shared clock.
        let started = gate.wait_all_ready_and_go();
        let timing = if started {
            let cpu_start = client_cpu_time();
            let wall_start = Instant::now();
            gate.wait_all_finished();
            let elapsed = wall_start.elapsed();
            let cpu_end = client_cpu_time();
            Some((cpu_start, cpu_end, elapsed))
        } else {
            None
        };

        let mut thread_outputs = Vec::with_capacity(handles.len());
        let mut first_err: Option<String> = None;
        for handle in handles {
            match handle.join() {
                Ok(Ok(WorkerOutcome::Completed(lats, body, wire))) => {
                    thread_outputs.push((lats, body, wire));
                }
                Ok(Ok(WorkerOutcome::Aborted)) => {}
                Ok(Err(err)) => {
                    if first_err.is_none() {
                        first_err = Some(err);
                    }
                }
                Err(_) => {
                    gate.abort();
                    if first_err.is_none() {
                        first_err = Some("worker thread panicked".to_owned());
                    }
                }
            }
        }
        if let Some(err) = first_err {
            return Err(err);
        }
        if thread_outputs.len() != workload.concurrency {
            return Err("concurrent workers aborted before completing".to_owned());
        }
        let (cpu_start, cpu_end, elapsed) =
            timing.ok_or_else(|| "concurrent workers aborted before timing".to_owned())?;
        let cpu_delta = match (cpu_start?, cpu_end?) {
            (Some(s), Some(e)) => Some(e.saturating_sub(s)),
            _ => None,
        };
        let (rate, cpu_fraction, cpu_cores) = compute_rate_and_cpu(
            workload.total_requests(),
            workload.concurrency,
            elapsed,
            cpu_delta,
        )?;
        Ok((thread_outputs, rate, cpu_fraction, cpu_cores))
    })?;

    let mut sample_latencies = Vec::with_capacity(workload.total_requests() as usize);
    let mut last_body = 0_usize;
    let mut last_wire = 0_usize;
    for (lats, body, wire) in results {
        sample_latencies.extend(lats);
        last_body = body;
        last_wire = wire;
    }
    record_sample_latencies(samples, sample_latencies);
    samples.rates.push(rate);
    samples.cpu_fractions.push(cpu_fraction);
    samples.cpu_cores.push(cpu_cores);
    samples.body_bytes.push(last_body);
    samples.wire_bytes.push(last_wire);
    Ok(())
}

fn record_sample_peak_rss(peaks: &mut Vec<Option<u64>>, sample_index: usize, reading: Option<u64>) {
    if peaks.len() == sample_index {
        peaks.push(reading);
    } else if let Some(slot) = peaks.get_mut(sample_index) {
        *slot = match (*slot, reading) {
            (Some(a), Some(b)) => Some(a.max(b)),
            (Some(a), None) => Some(a),
            (None, b) => b,
        };
    }
}

fn run_workload_sample(
    server: &mut ServerState,
    root: &Path,
    workload: &Workload,
    workload_idx: usize,
    warmup: u64,
    sample_index: usize,
    record_process_baseline: bool,
) -> Result<(), String> {
    let (guard, port, startup_ms) =
        start_server_with_retry(&server.path, root, workload.gzip_phase)?;
    let result = (|| -> Result<(), String> {
        let pid = guard.pid();
        if record_process_baseline {
            server.cold_startup_ms.push(startup_ms);
            server.idle_rss_kib.push(read_proc_rss_kib(pid, "VmRSS"));
        }
        measure_workload(port, workload, warmup, &mut server.workloads[workload_idx])
            .map_err(|err| format!("{} ({}) — {err}", workload.name, workload.target))?;
        let peak_rss = read_proc_peak_rss_kib(pid);
        server.workloads[workload_idx].peak_rss_kib.push(peak_rss);
        record_sample_peak_rss(&mut server.peak_rss_kib, sample_index, peak_rss);
        Ok(())
    })();
    let stop_result = guard.stop();
    result?;
    stop_result
}

fn sort_f64(values: &mut [f64]) {
    values.sort_by(f64::total_cmp);
}

fn median_sorted(sorted: &[f64]) -> f64 {
    let len = sorted.len();
    (sorted[(len - 1) / 2] + sorted[len / 2]) / 2.0
}

fn p95_sorted(sorted: &[f64]) -> f64 {
    let len = sorted.len();
    sorted[len - 1 - len / 20]
}

fn p99_sorted(sorted: &[f64]) -> f64 {
    let len = sorted.len();
    sorted[len - 1 - len / 100]
}

fn ratio(numerator: f64, denominator: f64) -> Option<f64> {
    if denominator > 0.0 && numerator.is_finite() && denominator.is_finite() {
        Some(numerator / denominator)
    } else {
        None
    }
}

fn paired_ratios(a: &[f64], b: &[f64]) -> Option<SummaryStats> {
    let ratios: Vec<f64> = a
        .iter()
        .zip(b.iter())
        .filter_map(|(&num, &den)| ratio(num, den))
        .collect();
    SummaryStats::from_values(&ratios)
}

fn paired_opt_u64_ratios(a: &[Option<u64>], b: &[Option<u64>]) -> Option<SummaryStats> {
    let ratios: Vec<f64> = a
        .iter()
        .zip(b.iter())
        .filter_map(|(&num, &den)| match (num, den) {
            (Some(n), Some(d)) => ratio(n as f64, d as f64),
            _ => None,
        })
        .collect();
    SummaryStats::from_values(&ratios)
}

#[derive(Debug, Clone, Serialize)]
struct SummaryStats {
    median: f64,
    min: f64,
    max: f64,
    samples: Vec<f64>,
}

impl SummaryStats {
    fn from_values(values: &[f64]) -> Option<Self> {
        if values.is_empty() {
            return None;
        }
        let mut sorted = values.to_vec();
        sort_f64(&mut sorted);
        Some(Self {
            median: median_sorted(&sorted),
            min: sorted[0],
            max: sorted[sorted.len() - 1],
            samples: values.to_vec(),
        })
    }

    fn from_opt_u64(values: &[Option<u64>]) -> Option<Self> {
        let collected: Vec<f64> = values.iter().filter_map(|v| v.map(|n| n as f64)).collect();
        Self::from_values(&collected)
    }
}

#[derive(Debug, Serialize)]
struct JsonReport {
    schema_version: u32,
    config: JsonConfig,
    servers: JsonServers,
    footprint_ratios: JsonFootprintRatios,
    workloads: Vec<JsonWorkload>,
}

#[derive(Debug, Serialize)]
struct JsonConfig {
    samples: u64,
    warmup: u64,
    requests_override: Option<u64>,
    only: Option<Vec<&'static str>>,
    concurrency: usize,
}

#[derive(Debug, Serialize)]
struct JsonServers {
    candidate: JsonServerMeta,
    reference: JsonServerMeta,
}

#[derive(Debug, Serialize)]
struct JsonServerMeta {
    label: String,
    path: String,
    footprint: JsonFootprint,
}

#[derive(Debug, Serialize)]
struct JsonFootprint {
    binary_size_bytes: u64,
    cold_startup_ms: Option<SummaryStats>,
    idle_rss_kib: Option<SummaryStats>,
    peak_rss_kib: Option<SummaryStats>,
}

#[derive(Debug, Serialize)]
struct JsonFootprintRatios {
    binary_size_ratio: Option<f64>,
    cold_startup_ratio: Option<f64>,
    cold_startup_paired_ratio: Option<SummaryStats>,
    idle_rss_ratio: Option<f64>,
    idle_rss_paired_ratio: Option<SummaryStats>,
    peak_rss_ratio: Option<f64>,
    peak_rss_paired_ratio: Option<SummaryStats>,
}

#[derive(Debug, Serialize)]
struct JsonWorkload {
    name: &'static str,
    target: &'static str,
    requests_per_sample: u64,
    concurrency: usize,
    gzip: bool,
    candidate: JsonWorkloadMetrics,
    reference: JsonWorkloadMetrics,
    ratios: JsonWorkloadRatios,
}

#[derive(Debug, Clone, Serialize)]
struct JsonWorkloadMetrics {
    body_bytes: u64,
    wire_bytes: u64,
    rps_median: f64,
    rps_min: f64,
    rps_max: f64,
    rps_samples: Vec<f64>,
    mib_per_sec_median: f64,
    wire_mib_per_sec_median: f64,
    p50_ms: f64,
    p95_ms: f64,
    p99_ms: f64,
    p50_us: f64,
    p95_us: f64,
    p99_us: f64,
    peak_rss_kib: Option<SummaryStats>,
    client_cpu_fraction_median: Option<f64>,
    client_cpu_fraction_samples: Vec<Option<f64>>,
    client_cpu_cores_median: Option<f64>,
    client_cpu_cores_samples: Vec<Option<f64>>,
}

#[derive(Debug, Serialize)]
struct JsonWorkloadRatios {
    rps_speedup: Option<f64>,
    rps_paired_speedup: Option<SummaryStats>,
    p50_ratio: Option<f64>,
    p50_paired_ratio: Option<SummaryStats>,
    p95_ratio: Option<f64>,
    p95_paired_ratio: Option<SummaryStats>,
    p99_ratio: Option<f64>,
    p99_paired_ratio: Option<SummaryStats>,
    peak_rss_ratio: Option<f64>,
    peak_rss_paired_ratio: Option<SummaryStats>,
}

fn summarize_workload(samples: &WorkloadSamples) -> JsonWorkloadMetrics {
    let mut rates = samples.rates.clone();
    sort_f64(&mut rates);
    let mut lats = samples.latencies_ms.clone();
    sort_f64(&mut lats);
    let mut cpus: Vec<f64> = samples.cpu_fractions.iter().filter_map(|v| *v).collect();
    sort_f64(&mut cpus);
    let mut cores: Vec<f64> = samples.cpu_cores.iter().filter_map(|v| *v).collect();
    sort_f64(&mut cores);
    let mut bodies: Vec<f64> = samples.body_bytes.iter().map(|&n| n as f64).collect();
    sort_f64(&mut bodies);
    let mut wires: Vec<f64> = samples.wire_bytes.iter().map(|&n| n as f64).collect();
    sort_f64(&mut wires);

    let rps_median = median_sorted(&rates);
    let body_bytes = median_sorted(&bodies);
    let wire_bytes = median_sorted(&wires);
    let p50_ms = median_sorted(&lats);
    let p95_ms = p95_sorted(&lats);
    let p99_ms = p99_sorted(&lats);
    let cpu_median = (!cpus.is_empty()).then(|| median_sorted(&cpus));
    let cores_median = (!cores.is_empty()).then(|| median_sorted(&cores));
    let peak_rss_kib = SummaryStats::from_opt_u64(&samples.peak_rss_kib);

    JsonWorkloadMetrics {
        body_bytes: body_bytes.round() as u64,
        wire_bytes: wire_bytes.round() as u64,
        rps_median,
        rps_min: rates[0],
        rps_max: rates[rates.len() - 1],
        rps_samples: samples.rates.clone(),
        mib_per_sec_median: rps_median * body_bytes / 1_048_576.0,
        wire_mib_per_sec_median: rps_median * wire_bytes / 1_048_576.0,
        p50_ms,
        p95_ms,
        p99_ms,
        p50_us: p50_ms * 1_000.0,
        p95_us: p95_ms * 1_000.0,
        p99_us: p99_ms * 1_000.0,
        peak_rss_kib,
        client_cpu_fraction_median: cpu_median,
        client_cpu_fraction_samples: samples.cpu_fractions.clone(),
        client_cpu_cores_median: cores_median,
        client_cpu_cores_samples: samples.cpu_cores.clone(),
    }
}

fn build_report(
    candidate: &ServerState,
    reference: &ServerState,
    workloads: &[Workload],
    opts: &Options,
) -> JsonReport {
    let cand_startup = SummaryStats::from_values(&candidate.cold_startup_ms);
    let ref_startup = SummaryStats::from_values(&reference.cold_startup_ms);
    let cand_idle = SummaryStats::from_opt_u64(&candidate.idle_rss_kib);
    let ref_idle = SummaryStats::from_opt_u64(&reference.idle_rss_kib);
    let cand_peak = SummaryStats::from_opt_u64(&candidate.peak_rss_kib);
    let ref_peak = SummaryStats::from_opt_u64(&reference.peak_rss_kib);

    let footprint_ratios = JsonFootprintRatios {
        binary_size_ratio: ratio(
            candidate.binary_size_bytes as f64,
            reference.binary_size_bytes as f64,
        ),
        cold_startup_ratio: cand_startup
            .as_ref()
            .zip(ref_startup.as_ref())
            .and_then(|(a, b)| ratio(a.median, b.median)),
        cold_startup_paired_ratio: paired_ratios(
            &candidate.cold_startup_ms,
            &reference.cold_startup_ms,
        ),
        idle_rss_ratio: cand_idle
            .as_ref()
            .zip(ref_idle.as_ref())
            .and_then(|(a, b)| ratio(a.median, b.median)),
        idle_rss_paired_ratio: paired_opt_u64_ratios(
            &candidate.idle_rss_kib,
            &reference.idle_rss_kib,
        ),
        peak_rss_ratio: cand_peak
            .as_ref()
            .zip(ref_peak.as_ref())
            .and_then(|(a, b)| ratio(a.median, b.median)),
        peak_rss_paired_ratio: paired_opt_u64_ratios(
            &candidate.peak_rss_kib,
            &reference.peak_rss_kib,
        ),
    };

    let mut json_workloads = Vec::with_capacity(workloads.len());
    for (idx, w) in workloads.iter().enumerate() {
        let cand_raw = &candidate.workloads[idx];
        let ref_raw = &reference.workloads[idx];
        let cand_m = summarize_workload(cand_raw);
        let ref_m = summarize_workload(ref_raw);
        let ratios = JsonWorkloadRatios {
            rps_speedup: ratio(cand_m.rps_median, ref_m.rps_median),
            rps_paired_speedup: paired_ratios(&cand_raw.rates, &ref_raw.rates),
            p50_ratio: ratio(cand_m.p50_ms, ref_m.p50_ms),
            p50_paired_ratio: paired_ratios(&cand_raw.sample_p50_ms, &ref_raw.sample_p50_ms),
            p95_ratio: ratio(cand_m.p95_ms, ref_m.p95_ms),
            p95_paired_ratio: paired_ratios(&cand_raw.sample_p95_ms, &ref_raw.sample_p95_ms),
            p99_ratio: ratio(cand_m.p99_ms, ref_m.p99_ms),
            p99_paired_ratio: paired_ratios(&cand_raw.sample_p99_ms, &ref_raw.sample_p99_ms),
            peak_rss_ratio: cand_m
                .peak_rss_kib
                .as_ref()
                .zip(ref_m.peak_rss_kib.as_ref())
                .and_then(|(a, b)| ratio(a.median, b.median)),
            peak_rss_paired_ratio: paired_opt_u64_ratios(
                &cand_raw.peak_rss_kib,
                &ref_raw.peak_rss_kib,
            ),
        };
        json_workloads.push(JsonWorkload {
            name: w.name,
            target: w.target,
            requests_per_sample: w.total_requests(),
            concurrency: w.concurrency,
            gzip: w.gzip_phase,
            candidate: cand_m,
            reference: ref_m,
            ratios,
        });
    }

    JsonReport {
        schema_version: JSON_SCHEMA_VERSION,
        config: JsonConfig {
            samples: opts.samples,
            warmup: opts.warmup,
            requests_override: opts.requests,
            only: (!opts.only.is_empty()).then(|| opts.only.clone()),
            concurrency: CONCURRENT_THREADS,
        },
        servers: JsonServers {
            candidate: JsonServerMeta {
                label: candidate.label.clone(),
                path: candidate.path.display().to_string(),
                footprint: JsonFootprint {
                    binary_size_bytes: candidate.binary_size_bytes,
                    cold_startup_ms: cand_startup,
                    idle_rss_kib: cand_idle,
                    peak_rss_kib: cand_peak,
                },
            },
            reference: JsonServerMeta {
                label: reference.label.clone(),
                path: reference.path.display().to_string(),
                footprint: JsonFootprint {
                    binary_size_bytes: reference.binary_size_bytes,
                    cold_startup_ms: ref_startup,
                    idle_rss_kib: ref_idle,
                    peak_rss_kib: ref_peak,
                },
            },
        },
        footprint_ratios,
        workloads: json_workloads,
    }
}

fn format_ratio(r: Option<f64>) -> String {
    r.map_or_else(|| "n/a".to_owned(), |v| format!("{v:.2}x"))
}

fn format_paired_ratio(stats: Option<&SummaryStats>) -> String {
    stats.map_or_else(
        || "n/a".to_owned(),
        |s| format!("{:.2}x ({:.2}–{:.2}x)", s.median, s.min, s.max),
    )
}

fn format_opt_stats(stats: Option<&SummaryStats>, places: usize) -> String {
    stats.map_or_else(
        || "n/a".to_owned(),
        |s| {
            format!(
                "{:.places$} ({:.places$}–{:.places$})",
                s.median, s.min, s.max
            )
        },
    )
}

fn render_text_report(report: &JsonReport, workloads: &[Workload]) -> String {
    let cand = &report.servers.candidate;
    let ref_srv = &report.servers.reference;
    let mut out = String::new();
    let _ = writeln!(
        out,
        "{} = {} (size: {} B / {:.2} MiB)",
        cand.label,
        cand.path,
        cand.footprint.binary_size_bytes,
        cand.footprint.binary_size_bytes as f64 / 1_048_576.0
    );
    let _ = writeln!(
        out,
        "{} = {} (size: {} B / {:.2} MiB)",
        ref_srv.label,
        ref_srv.path,
        ref_srv.footprint.binary_size_bytes,
        ref_srv.footprint.binary_size_bytes as f64 / 1_048_576.0
    );
    let _ = writeln!(
        out,
        "{} samples per server, {} warmup requests per workload and sample",
        report.config.samples, report.config.warmup
    );
    let counts: Vec<String> = workloads
        .iter()
        .map(|w| {
            if w.concurrency > 1 {
                format!(
                    "{} {} ({}x{})",
                    w.name,
                    w.total_requests(),
                    w.concurrency,
                    w.requests_per_thread
                )
            } else {
                format!("{} {}", w.name, w.total_requests())
            }
        })
        .collect();
    let _ = writeln!(out, "Timed requests per sample = {}", counts.join(", "));
    let _ = writeln!(out, "\nFootprint & Startup");
    let _ = writeln!(
        out,
        "{:<18} {:<24} {:<24} {:<12} Paired ({}/{})",
        "Metric", cand.label, ref_srv.label, "Med Ratio", cand.label, ref_srv.label
    );
    let _ = writeln!(
        out,
        "{:<18} {:<24} {:<24} {:<12} -",
        "binary_size_bytes",
        cand.footprint.binary_size_bytes,
        ref_srv.footprint.binary_size_bytes,
        format_ratio(report.footprint_ratios.binary_size_ratio)
    );
    let _ = writeln!(
        out,
        "{:<18} {:<24} {:<24} {:<12} {}",
        "cold_startup_ms",
        format_opt_stats(cand.footprint.cold_startup_ms.as_ref(), 2),
        format_opt_stats(ref_srv.footprint.cold_startup_ms.as_ref(), 2),
        format_ratio(report.footprint_ratios.cold_startup_ratio),
        format_paired_ratio(report.footprint_ratios.cold_startup_paired_ratio.as_ref())
    );
    let _ = writeln!(
        out,
        "{:<18} {:<24} {:<24} {:<12} {}",
        "idle_rss_kib",
        format_opt_stats(cand.footprint.idle_rss_kib.as_ref(), 0),
        format_opt_stats(ref_srv.footprint.idle_rss_kib.as_ref(), 0),
        format_ratio(report.footprint_ratios.idle_rss_ratio),
        format_paired_ratio(report.footprint_ratios.idle_rss_paired_ratio.as_ref())
    );
    let _ = writeln!(
        out,
        "{:<18} {:<24} {:<24} {:<12} {}",
        "peak_rss_kib",
        format_opt_stats(cand.footprint.peak_rss_kib.as_ref(), 0),
        format_opt_stats(ref_srv.footprint.peak_rss_kib.as_ref(), 0),
        format_ratio(report.footprint_ratios.peak_rss_ratio),
        format_paired_ratio(report.footprint_ratios.peak_rss_paired_ratio.as_ref())
    );

    let _ = writeln!(out, "\nThroughput & Latency");
    let _ = writeln!(
        out,
        "{:<22} {:<11} {:>8} {:>8} {:>10} {:>19} {:>8} {:>9} {:>9} {:>9} {:>10} {:>15} {:>8}",
        "Workload",
        "Server",
        "Body B",
        "Wire B",
        "req/s",
        "req/s range",
        "MiB/s",
        "p50 ms",
        "p95 ms",
        "p99 ms",
        "Peak KiB",
        "Client CPU",
        "Speedup"
    );
    for w in &report.workloads {
        write_workload_row(
            &mut out,
            w.name,
            &ref_srv.label,
            &w.reference,
            w.concurrency,
            None,
        );
        write_workload_row(
            &mut out,
            w.name,
            &cand.label,
            &w.candidate,
            w.concurrency,
            w.ratios.rps_speedup,
        );
    }

    let _ = writeln!(out, "\nPaired Ratios ({}/{})", cand.label, ref_srv.label);
    let _ = writeln!(
        out,
        "{:<22} {:<21} {:<21} {:<21} {:<21} {:<21}",
        "Workload", "req/s", "p50", "p95", "p99", "Peak RSS"
    );
    for w in &report.workloads {
        let _ = writeln!(
            out,
            "{:<22} {:<21} {:<21} {:<21} {:<21} {:<21}",
            w.name,
            format_paired_ratio(w.ratios.rps_paired_speedup.as_ref()),
            format_paired_ratio(w.ratios.p50_paired_ratio.as_ref()),
            format_paired_ratio(w.ratios.p95_paired_ratio.as_ref()),
            format_paired_ratio(w.ratios.p99_paired_ratio.as_ref()),
            format_paired_ratio(w.ratios.peak_rss_paired_ratio.as_ref()),
        );
    }
    out
}

fn write_workload_row(
    out: &mut String,
    name: &str,
    label: &str,
    m: &JsonWorkloadMetrics,
    concurrency: usize,
    speedup: Option<f64>,
) {
    let range = format!("{:.1}–{:.1}", m.rps_min, m.rps_max);
    let peak_rss = m
        .peak_rss_kib
        .as_ref()
        .map_or_else(|| "n/a".to_owned(), |s| format!("{:.0}", s.median));
    let cpu = match (m.client_cpu_fraction_median, m.client_cpu_cores_median) {
        (Some(frac), Some(cores)) if concurrency > 1 => {
            format!("{:.0}%/t ({cores:.1}c)", frac * 100.0)
        }
        (Some(frac), _) => format!("{:.0}%", frac * 100.0),
        _ => "n/a".to_owned(),
    };
    let speedup_str = speedup.map_or_else(|| "-".to_owned(), |v| format!("{v:.2}x"));
    let _ = writeln!(
        out,
        "{name:<22} {label:<11} {:>8} {:>8} {:>10.1} {range:>19} {:>8.1} {:>9.3} {:>9.3} {:>9.3} {peak_rss:>10} {cpu:>15} {speedup_str:>8}",
        m.body_bytes,
        m.wire_bytes,
        m.rps_median,
        m.mib_per_sec_median,
        m.p50_ms,
        m.p95_ms,
        m.p99_ms
    );
}

fn help_requested(args: &[String]) -> bool {
    for arg in args {
        if arg == "--" {
            break;
        }
        if arg == "--help" || arg == "-h" {
            return true;
        }
    }
    false
}

fn parse_options(args: &[String]) -> Result<Options, String> {
    let mut samples = DEFAULT_SAMPLES;
    let mut warmup = DEFAULT_WARMUP;
    let mut requests = None;
    let mut only: Vec<&'static str> = Vec::new();
    let mut scratch = None;
    let mut json_out = None;
    let mut label_a = "candidate".to_owned();
    let mut label_b = "reference".to_owned();
    let mut paths: Vec<PathBuf> = Vec::new();
    let mut positional = false;
    let mut iter = args.iter();

    while let Some(arg) = iter.next() {
        if positional || !arg.starts_with('-') {
            paths.push(PathBuf::from(arg));
            continue;
        }
        if arg == "--" {
            positional = true;
            continue;
        }
        let (key, inline_val) = match arg.split_once('=') {
            Some((k, v)) => (k, Some(v)),
            None => (arg.as_str(), None),
        };
        let is_known = matches!(
            key,
            "--scratch"
                | "--json-out"
                | "--label-a"
                | "--label-b"
                | "--samples"
                | "--warmup"
                | "--requests"
                | "--only"
        );
        if !is_known {
            return Err(format!("unknown option {key}"));
        }
        let value = match inline_val {
            Some(v) => v.to_owned(),
            None => iter
                .next()
                .ok_or_else(|| format!("missing value for {key}"))?
                .clone(),
        };
        match key {
            "--scratch" => {
                if value.is_empty() {
                    return Err("--scratch path must not be empty".to_owned());
                }
                scratch = Some(PathBuf::from(value));
            }
            "--json-out" => {
                if value.is_empty()
                    || value.ends_with(std::path::MAIN_SEPARATOR)
                    || Path::new(&value).file_name().is_none()
                {
                    return Err(format!("invalid --json-out path: {value:?}"));
                }
                json_out = Some(PathBuf::from(value));
            }
            "--label-a" => {
                if value.trim().is_empty() {
                    return Err("--label-a must not be empty".to_owned());
                }
                label_a = value;
            }
            "--label-b" => {
                if value.trim().is_empty() {
                    return Err("--label-b must not be empty".to_owned());
                }
                label_b = value;
            }
            "--samples" => samples = parse_positive_u64(key, &value)?,
            "--warmup" => warmup = parse_positive_u64(key, &value)?,
            "--requests" => requests = Some(parse_positive_u64(key, &value)?),
            "--only" => parse_only_arg(&value, &mut only)?,
            _ => unreachable!("checked above"),
        }
    }

    if label_a == label_b {
        return Err(format!(
            "--label-a and --label-b must be distinct (both are {label_a:?})"
        ));
    }
    if paths.len() != 2 {
        return Err("expected candidate and reference executable paths".to_owned());
    }
    let reference = paths.pop().expect("len checked as 2");
    let candidate = paths.pop().expect("len checked as 2");
    Ok(Options {
        samples,
        warmup,
        requests,
        only,
        scratch,
        json_out,
        label_a,
        label_b,
        candidate,
        reference,
    })
}

fn parse_only_arg(raw: &str, selected: &mut Vec<&'static str>) -> Result<(), String> {
    if raw.is_empty() {
        return Err(format!(
            "empty workload name for --only; valid workloads: {}",
            ALL_WORKLOAD_NAMES.join(", ")
        ));
    }
    for token in raw.split(',') {
        let name = token.trim();
        let Some(&canonical) = ALL_WORKLOAD_NAMES.iter().find(|&&w| w == name) else {
            return Err(format!(
                "unknown workload {name:?} for --only; valid workloads: {}",
                ALL_WORKLOAD_NAMES.join(", ")
            ));
        };
        if !selected.contains(&canonical) {
            selected.push(canonical);
        }
    }
    Ok(())
}

fn parse_positive_u64(flag: &str, raw: &str) -> Result<u64, String> {
    if raw.is_empty() || !raw.bytes().all(|b| b.is_ascii_digit()) {
        return Err(format!("expected a positive integer for {flag}"));
    }
    let n = raw
        .parse::<u64>()
        .map_err(|_| format!("expected a positive integer for {flag}"))?;
    if n < 1 {
        return Err(format!("expected a positive integer for {flag}"));
    }
    Ok(n)
}

fn validate_json_out_path(json_path: &Path) -> Result<(), String> {
    if json_path.as_os_str().is_empty()
        || json_path.file_name().is_none()
        || json_path
            .to_string_lossy()
            .ends_with(std::path::MAIN_SEPARATOR)
    {
        return Err(format!("invalid --json-out path: {}", json_path.display()));
    }
    if let Ok(meta) = fs::metadata(json_path) {
        if meta.is_dir() {
            return Err(format!(
                "--json-out path is a directory: {}",
                json_path.display()
            ));
        }
        if meta.permissions().readonly() {
            return Err(format!(
                "--json-out file is read-only: {}",
                json_path.display()
            ));
        }
    }
    let parent_dir = match json_path.parent() {
        Some(p) if !p.as_os_str().is_empty() => {
            if let Ok(meta) = fs::metadata(p) {
                if !meta.is_dir() {
                    return Err(format!(
                        "--json-out parent is not a directory: {}",
                        p.display()
                    ));
                }
            } else {
                fs::create_dir_all(p).map_err(|err| {
                    format!(
                        "cannot create parent dir for {}: {err}",
                        json_path.display()
                    )
                })?;
            }
            p
        }
        _ => Path::new("."),
    };
    tempfile::Builder::new()
        .prefix(".benchmark-json-probe-")
        .tempfile_in(parent_dir)
        .map_err(|err| {
            format!(
                "--json-out directory {} is not writable: {err}",
                parent_dir.display()
            )
        })?;
    Ok(())
}

fn create_temp_dir(scratch: Option<&Path>) -> Result<TempDir, String> {
    let mut builder = TempDirBuilder::new();
    builder.prefix("http-server-benchmark-");
    match scratch {
        Some(parent) => {
            let resolved = fs::canonicalize(parent)
                .map_err(|err| format!("cannot resolve scratch dir {}: {err}", parent.display()))?;
            builder
                .tempdir_in(resolved)
                .map_err(|err| format!("cannot create scratch temp dir: {err}"))
        }
        None => builder
            .tempdir()
            .map_err(|err| format!("cannot create temp dir: {err}")),
    }
}

fn run(opts: &Options) -> Result<String, String> {
    if let Some(json_path) = &opts.json_out {
        validate_json_out_path(json_path)?;
    }
    let temp_dir = create_temp_dir(opts.scratch.as_deref())?;
    let all_workloads = build_fixture(temp_dir.path(), opts.requests)?;
    let workloads = select_workloads(all_workloads, &opts.only);

    // Reference at index 0 and candidate at index 1 alternate order on each sample.
    let mut servers = [
        ServerState::new(
            opts.label_b.clone(),
            opts.reference.clone(),
            workloads.len(),
        )?,
        ServerState::new(
            opts.label_a.clone(),
            opts.candidate.clone(),
            workloads.len(),
        )?,
    ];

    for sample_index in 0..opts.samples as usize {
        for (workload_idx, workload) in workloads.iter().enumerate() {
            for turn in 0..2 {
                let server_index = (sample_index + turn) % 2;
                let server = &mut servers[server_index];
                run_workload_sample(
                    server,
                    temp_dir.path(),
                    workload,
                    workload_idx,
                    opts.warmup,
                    sample_index,
                    workload_idx == 0,
                )
                .map_err(|err| {
                    format!(
                        "{} {} sample {} ({}) — {err}",
                        server.label,
                        workload.name,
                        sample_index + 1,
                        server.path.display()
                    )
                })?;
            }
        }
    }

    let [reference, candidate] = &servers;
    let report = build_report(candidate, reference, &workloads, opts);
    if let Some(json_path) = &opts.json_out {
        let json = serde_json::to_string_pretty(&report)
            .map_err(|err| format!("failed to serialize JSON report: {err}"))?;
        fs::write(json_path, format!("{json}\n"))
            .map_err(|err| format!("cannot write JSON report {}: {err}", json_path.display()))?;
    }

    Ok(render_text_report(&report, &workloads))
}

fn main() -> ExitCode {
    let args: Vec<String> = env::args().skip(1).collect();
    if help_requested(&args) {
        print!("{HELP}");
        return ExitCode::SUCCESS;
    }
    let opts = match parse_options(&args) {
        Ok(opts) => opts,
        Err(err) => {
            eprintln!("{HELP}{err}");
            return ExitCode::from(2);
        }
    };
    match run(&opts) {
        Ok(output) => {
            print!("{output}");
            ExitCode::SUCCESS
        }
        Err(err) => {
            eprintln!("Benchmark failed — {err}");
            ExitCode::FAILURE
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn median_and_p95_match_even_and_odd_counts() {
        let mut values: Vec<f64> = (1..=20).map(f64::from).collect();
        assert_eq!(median_sorted(&values), 10.5);
        assert_eq!(p95_sorted(&values), 19.0);
        values.push(21.0);
        assert_eq!(median_sorted(&values), 11.0);
        assert_eq!(p95_sorted(&values), 20.0);
    }

    #[test]
    fn exact_body_check_rejects_single_byte_diff() {
        assert!(check_exact_body(b"abc", b"abc").is_ok());
        assert!(check_exact_body(b"abc", b"abd").is_err());
        assert!(check_exact_body(b"abc", b"ab").is_err());
    }

    #[test]
    fn help_flags_after_delimiter_are_paths() {
        for flag in ["-h", "--help"] {
            assert!(help_requested(&[flag.to_owned()]));
            let args = vec!["--".to_owned(), flag.to_owned(), "reference".to_owned()];
            assert!(!help_requested(&args));
            let opts = parse_options(&args).expect("delimiter allows dashed paths");
            assert_eq!(opts.candidate, PathBuf::from(flag));
            assert_eq!(opts.reference, PathBuf::from("reference"));
        }
    }

    #[test]
    fn parse_options_supports_all_flags_and_equals_form() {
        let args: Vec<String> = [
            "--samples=3",
            "--warmup",
            "4",
            "--requests=10",
            "--scratch",
            "/tmp",
            "--json-out=/tmp/out.json",
            "--label-a",
            "rust",
            "--label-b=go",
            "cand",
            "ref",
        ]
        .into_iter()
        .map(str::to_owned)
        .collect();
        let opts = parse_options(&args).expect("valid options");
        assert_eq!(opts.samples, 3);
        assert_eq!(opts.warmup, 4);
        assert_eq!(opts.requests, Some(10));
        assert_eq!(opts.scratch, Some(PathBuf::from("/tmp")));
        assert_eq!(opts.json_out, Some(PathBuf::from("/tmp/out.json")));
        assert_eq!(opts.label_a, "rust");
        assert_eq!(opts.label_b, "go");
        assert_eq!(opts.candidate, PathBuf::from("cand"));
        assert_eq!(opts.reference, PathBuf::from("ref"));
    }

    #[test]
    fn parse_options_rejects_zero_counts_and_missing_values() {
        for bad in [
            vec!["--samples", "0", "a", "b"],
            vec!["--warmup", "0", "a", "b"],
            vec!["--requests", "0", "a", "b"],
            vec!["--samples"],
            vec!["only-one"],
        ] {
            let owned: Vec<String> = bad.into_iter().map(str::to_owned).collect();
            assert!(
                parse_options(&owned).is_err(),
                "expected error for {owned:?}"
            );
        }
    }

    #[test]
    fn response_head_enforces_persistent_http11_and_framing() {
        let ok = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 5\r\n\r\n";
        let head = parse_response_head(ok, true).expect("valid head");
        assert_eq!(head.status, 200);
        assert_eq!(head.framing, Framing::ContentLength(5));

        let http10 = b"HTTP/1.0 200 OK\r\nContent-Length: 5\r\n\r\n";
        assert!(parse_response_head(http10, true).is_err());

        let close =
            b"HTTP/1.1 200 OK\r\nConnection: keep-alive, close\r\nContent-Length: 5\r\n\r\n";
        assert!(parse_response_head(close, true).is_err());

        let both = b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Length: 5\r\n\r\n";
        assert!(parse_response_head(both, true).is_err());
    }

    #[test]
    fn chunked_decoder_handles_split_reads_extensions_and_trailers() {
        let wire = b"5;ext=1\r\nhello\r\n6\r\n world\r\n0\r\nX-Trailer: ok\r\n\r\n";
        let mut decoder = ChunkedDecoder::new(32);
        let mut out = Vec::new();
        for chunk in wire.chunks(3) {
            let used = decoder.feed(chunk, &mut out).expect("valid chunk slice");
            assert_eq!(used, chunk.len());
        }
        assert!(decoder.is_done());
        assert_eq!(out, b"hello world");

        let mut bounded = ChunkedDecoder::new(4);
        assert!(
            bounded
                .feed(b"5\r\nhello\r\n0\r\n\r\n", &mut Vec::new())
                .is_err()
        );
    }

    #[test]
    fn parse_proc_status_kib_extracts_rss_and_hwm() {
        let sample = "Name:\thttp-server\nVmHWM:\t   12344 kB\nVmRSS:\t    4096 kB\n";
        assert_eq!(parse_proc_status_kib(sample, "VmRSS"), Some(4096));
        assert_eq!(parse_proc_status_kib(sample, "VmHWM"), Some(12_344));
        assert_eq!(parse_proc_status_kib(sample, "VmSize"), None);
        assert_eq!(parse_proc_status_kib("VmRSS:\t4096 MB\n", "VmRSS"), None);
    }

    #[test]
    fn compressible_json_and_readme_meet_expected_sizes() {
        let json = build_compressible_json(COMPRESSIBLE_BYTES).expect("valid json fixture");
        assert_eq!(json.len(), COMPRESSIBLE_BYTES);
        let parsed: serde_json::Value =
            serde_json::from_slice(&json).expect("fixture must be valid JSON");
        assert!(parsed.is_array());

        let readme = build_readme_markdown();
        assert!(
            (7_500..=10_000).contains(&readme.len()),
            "unexpected README length: {}",
            readme.len()
        );
        assert!(readme.contains(README_ADMONITION_SENTINEL));
        assert!(readme.contains(README_TAIL_SENTINEL));
    }

    #[test]
    fn parse_options_reports_unknown_flag_without_value() {
        let err = parse_options(&["--unknown".to_owned()]).expect_err("unknown flag must fail");
        assert!(
            err.contains("unknown option --unknown"),
            "expected unknown option error, got: {err}"
        );
        let err = parse_options(&["cand".to_owned(), "ref".to_owned(), "--bogus".to_owned()])
            .expect_err("trailing unknown flag must fail");
        assert!(
            err.contains("unknown option --bogus"),
            "expected unknown option error, got: {err}"
        );
    }

    #[test]
    fn parse_options_rejects_empty_or_identical_labels_and_empty_json_out() {
        for bad in [
            vec!["--label-a", "", "a", "b"],
            vec!["--label-b", "   ", "a", "b"],
            vec!["--label-a", "same", "--label-b", "same", "a", "b"],
            vec!["--json-out", "", "a", "b"],
        ] {
            let owned: Vec<String> = bad.into_iter().map(str::to_owned).collect();
            assert!(
                parse_options(&owned).is_err(),
                "expected error for {owned:?}"
            );
        }
    }

    #[test]
    fn parse_options_accepts_only_flag_and_rejects_unknown_workload() {
        let args: Vec<String> = [
            "--only",
            "static-small",
            "--only=gzip-compressible,directory-json",
            "--only",
            "static-small",
            "cand",
            "ref",
        ]
        .into_iter()
        .map(str::to_owned)
        .collect();
        let opts = parse_options(&args).expect("--only variants should parse");
        assert_eq!(
            opts.only,
            vec!["static-small", "gzip-compressible", "directory-json"]
        );

        let dir = TempDirBuilder::new()
            .prefix("benchmark-select-test-")
            .tempdir()
            .expect("tempdir");
        let all = build_fixture(dir.path(), Some(4)).expect("build_fixture");
        let selected = select_workloads(all, &opts.only);
        let names: Vec<&str> = selected.iter().map(|w| w.name).collect();
        assert_eq!(
            names,
            vec!["static-small", "directory-json", "gzip-compressible"]
        );

        for bad in [
            vec!["--only", "unknown-workload", "a", "b"],
            vec!["--only", "", "a", "b"],
            vec!["--only", "static-small,", "a", "b"],
        ] {
            let owned: Vec<String> = bad.into_iter().map(str::to_owned).collect();
            assert!(
                parse_options(&owned).is_err(),
                "expected error for {owned:?}"
            );
        }
    }

    #[test]
    fn validate_json_out_path_checks_parent_and_target_type() {
        let dir = TempDirBuilder::new()
            .prefix("benchmark-json-out-test-")
            .tempdir()
            .expect("tempdir");
        assert!(
            validate_json_out_path(dir.path()).is_err(),
            "existing directory must be rejected"
        );

        let blocker = dir.path().join("regular-file");
        fs::write(&blocker, b"x").expect("write blocker");
        assert!(
            validate_json_out_path(&blocker.join("report.json")).is_err(),
            "non-directory parent must be rejected"
        );

        let nested = dir.path().join("nested").join("report.json");
        validate_json_out_path(&nested).expect("nested writable path should succeed");
        assert!(nested.parent().expect("parent").is_dir());
    }

    #[test]
    fn parse_proc_peak_rss_kib_falls_back_to_vmrss() {
        let both = "VmHWM:\t 12000 kB\nVmRSS:\t 8000 kB\n";
        assert_eq!(parse_proc_peak_rss_kib(both), Some(12_000));

        let rss_only = "Name:\thttp-server\nVmRSS:\t 6400 kB\n";
        assert_eq!(parse_proc_peak_rss_kib(rss_only), Some(6_400));

        let neither = "Name:\thttp-server\nVmSize:\t 99999 kB\n";
        assert_eq!(parse_proc_peak_rss_kib(neither), None);
    }

    #[test]
    fn summary_stats_from_opt_u64_keeps_valid_samples_when_some_are_none() {
        let stats = SummaryStats::from_opt_u64(&[Some(100), None, Some(300), Some(200)])
            .expect("partial None must not discard valid samples");
        assert_eq!(stats.median, 200.0);
        assert_eq!(stats.min, 100.0);
        assert_eq!(stats.max, 300.0);
        assert_eq!(stats.samples, vec![100.0, 300.0, 200.0]);
        assert!(SummaryStats::from_opt_u64(&[None, None]).is_none());
    }

    #[test]
    fn p99_and_paired_ratios_compute_exact_per_sample_stats() {
        let mut hundred: Vec<f64> = (1..=100).map(f64::from).collect();
        assert_eq!(p99_sorted(&hundred), 99.0);
        hundred.push(101.0);
        assert_eq!(p99_sorted(&hundred), 100.0);
        assert_eq!(p99_sorted(&[7.5]), 7.5);

        // Ratio of medians is 20/5 = 4.0, whereas paired ratios [2.0, 1.0, 5.0] have median 2.0.
        let a = [10.0, 100.0, 20.0];
        let b = [5.0, 100.0, 4.0];
        let paired = paired_ratios(&a, &b).expect("paired ratios");
        assert_eq!(paired.median, 2.0);
        assert_eq!(paired.min, 1.0);
        assert_eq!(paired.max, 5.0);
        assert_eq!(paired.samples, vec![2.0, 1.0, 5.0]);

        let opt_paired = paired_opt_u64_ratios(
            &[Some(200), None, Some(300), Some(100)],
            &[Some(100), Some(50), Some(100), None],
        )
        .expect("paired opt ratios");
        assert_eq!(opt_paired.median, 2.5);
        assert_eq!(opt_paired.min, 2.0);
        assert_eq!(opt_paired.max, 3.0);
    }

    #[test]
    fn compute_rate_and_cpu_normalizes_concurrency_and_guards_zero_elapsed() {
        assert!(
            compute_rate_and_cpu(100, 1, Duration::ZERO, Some(Duration::from_millis(10))).is_err()
        );

        let (rate, per_thread, cores) = compute_rate_and_cpu(
            1600,
            16,
            Duration::from_secs(1),
            Some(Duration::from_secs(4)),
        )
        .expect("valid concurrent metrics");
        assert_eq!(rate, 1600.0);
        assert_eq!(cores, Some(4.0));
        assert_eq!(per_thread, Some(0.25));

        let (_, single_per_thread, single_cores) =
            compute_rate_and_cpu(100, 1, Duration::from_secs(2), Some(Duration::from_secs(1)))
                .expect("valid single-thread metrics");
        assert_eq!(single_cores, Some(0.5));
        assert_eq!(single_per_thread, Some(0.5));
    }

    #[test]
    fn sync_gate_aborts_cleanly_when_worker_panics() {
        // Panic before worker_ready_and_wait must unblock wait_all_ready_and_go.
        let gate_before = SyncGate::new(2);
        thread::scope(|scope| {
            let g1 = &gate_before;
            let h1 = scope.spawn(move || {
                let _guard = GateWorkerGuard::new(g1);
                panic!("simulated pre-ready panic");
            });
            let g2 = &gate_before;
            let h2 = scope.spawn(move || {
                let _guard = GateWorkerGuard::new(g2);
                g2.worker_ready_and_wait()
            });
            assert!(!gate_before.wait_all_ready_and_go());
            assert!(h1.join().is_err());
            assert!(!h2.join().expect("second worker exits cleanly"));
        });

        // Panic after go must unblock wait_all_finished.
        let gate_during = SyncGate::new(2);
        thread::scope(|scope| {
            let g1 = &gate_during;
            let h1 = scope.spawn(move || {
                let _guard = GateWorkerGuard::new(g1);
                assert!(g1.worker_ready_and_wait());
                panic!("simulated timed-phase panic");
            });
            let g2 = &gate_during;
            let h2 = scope.spawn(move || {
                let guard = GateWorkerGuard::new(g2);
                assert!(g2.worker_ready_and_wait());
                guard.finish();
            });
            assert!(gate_during.wait_all_ready_and_go());
            gate_during.wait_all_finished();
            assert!(h1.join().is_err());
            h2.join().expect("second worker finishes");
        });
    }

    #[test]
    fn framing_and_chunk_size_reject_leading_plus() {
        let plus_cl = b"HTTP/1.1 200 OK\r\nContent-Length: +5\r\n\r\n";
        assert!(
            parse_response_head(plus_cl, true).is_err(),
            "Content-Length with leading + must be rejected"
        );
        let plus_status = b"HTTP/1.1 +200 OK\r\nContent-Length: 5\r\n\r\n";
        assert!(
            parse_response_head(plus_status, true).is_err(),
            "status code with leading + must be rejected"
        );
        assert!(
            parse_chunk_size_line(b"+5\r").is_err(),
            "chunk size with leading + must be rejected"
        );
    }

    #[test]
    fn chunked_decoder_enforces_trailer_crlf_and_bounds() {
        let mut bare_lf_trailer = ChunkedDecoder::new(32);
        assert!(
            bare_lf_trailer
                .feed(b"0\r\nX-Trailer: ok\n\r\n", &mut Vec::new())
                .is_err(),
            "bare LF in trailer line must be rejected"
        );

        let mut bare_cr_trailer = ChunkedDecoder::new(32);
        assert!(
            bare_cr_trailer
                .feed(b"0\r\nX-Trailer: ok\rbad\r\n\r\n", &mut Vec::new())
                .is_err(),
            "bare CR inside trailer line must be rejected"
        );

        let mut bare_lf_end = ChunkedDecoder::new(32);
        assert!(
            bare_lf_end.feed(b"0\r\n\n", &mut Vec::new()).is_err(),
            "bare LF trailer terminator must be rejected"
        );

        let mut long_line = b"0\r\nX-Long: ".to_vec();
        long_line.extend(std::iter::repeat_n(b'a', MAX_TRAILER_LINE_BYTES + 1));
        long_line.extend_from_slice(b"\r\n\r\n");
        let mut bounded_line = ChunkedDecoder::new(32);
        assert!(
            bounded_line.feed(&long_line, &mut Vec::new()).is_err(),
            "oversized trailer line must be rejected"
        );

        let mut many_trailers = b"0\r\n".to_vec();
        for i in 0..=MAX_TRAILER_LINES {
            many_trailers.extend_from_slice(format!("X-T-{i}: v\r\n").as_bytes());
        }
        many_trailers.extend_from_slice(b"\r\n");
        let mut bounded_count = ChunkedDecoder::new(32);
        assert!(
            bounded_count.feed(&many_trailers, &mut Vec::new()).is_err(),
            "excessive trailer line count must be rejected"
        );
    }

    #[test]
    fn build_fixture_uses_rendered_admonition_marker() {
        let dir = TempDirBuilder::new()
            .prefix("benchmark-fixture-test-")
            .tempdir()
            .expect("tempdir");
        let workloads = build_fixture(dir.path(), Some(4)).expect("build_fixture");
        assert_eq!(workloads.len(), ALL_WORKLOAD_NAMES.len());
        assert!(dir.path().join("site/small.bin").is_file());
        assert!(dir.path().join("site/large.bin").is_file());
        assert!(dir.path().join("site/listing/entry-00.txt").is_file());
        assert!(dir.path().join("site/listing/entry-63.txt").is_file());
        assert!(dir.path().join("site/readme-dir/README.md").is_file());
        assert!(dir.path().join("site/compressible.json").is_file());

        let concurrent = workloads
            .iter()
            .find(|w| w.name == "concurrent-small-16")
            .expect("concurrent-small-16 workload");
        assert_eq!(concurrent.concurrency, CONCURRENT_THREADS);
        assert_eq!(concurrent.requests_per_thread, 1);
        assert_eq!(concurrent.total_requests(), CONCURRENT_THREADS as u64);

        let html_workload = workloads
            .iter()
            .find(|w| w.name == "directory-html-readme")
            .expect("directory-html-readme workload");
        let BodyExpectation::HtmlMarkers(markers) = &html_workload.expectation else {
            panic!("expected HtmlMarkers");
        };
        assert!(
            markers.iter().any(|m| m == "admonition-note"),
            "expected admonition-note marker, got: {markers:?}"
        );
        let raw_readme =
            fs::read_to_string(dir.path().join("site/readme-dir/README.md")).expect("read README");
        assert!(
            !README_ADMONITION_SENTINEL.contains("admonition-note")
                && !raw_readme.contains("admonition-note"),
            "raw README must not trivially match rendered admonition marker"
        );
    }

    #[test]
    fn http_client_loopback_content_length_and_keep_alive() {
        let listener =
            TcpListener::bind(SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0)).expect("bind loopback");
        let port = listener.local_addr().expect("local_addr").port();
        let payload = b"persistent-keep-alive-payload";
        let server = thread::spawn(move || {
            // Accept exactly one TCP connection and serve two sequential requests on it.
            let (mut stream, _) = listener.accept().expect("accept");
            let mut req_buf = [0_u8; 512];
            for _ in 0..2 {
                let n = stream.read(&mut req_buf).expect("read req");
                assert!(n > 0);
                let resp = format!(
                    "HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nContent-Length: {}\r\n\r\n",
                    payload.len()
                );
                stream.write_all(resp.as_bytes()).expect("write head");
                stream.write_all(payload).expect("write body");
            }
        });
        let workload = Workload {
            name: "keepalive-test",
            target: "/small.bin",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(payload.to_vec()),
            requests_per_thread: 2,
            concurrency: 1,
            gzip_phase: false,
        };
        let req = workload.request_bytes();
        let mut client = HttpClient::connect(port, payload.len(), false).expect("connect");
        for _ in 0..2 {
            let metrics = client.execute(&req, &workload).expect("execute keep-alive");
            assert_eq!(metrics.body_bytes, payload.len());
            assert_eq!(metrics.wire_bytes, payload.len());
        }
        server.join().expect("server thread");
    }

    #[test]
    fn http_client_loopback_chunked_tracks_raw_wire_bytes() {
        let listener =
            TcpListener::bind(SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0)).expect("bind loopback");
        let port = listener.local_addr().expect("local_addr").port();
        let chunked_body = b"5;ext=1\r\nhello\r\n6\r\n world\r\n0\r\nX-Trailer: ok\r\n\r\n";
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept");
            let mut req_buf = [0_u8; 512];
            let _ = stream.read(&mut req_buf).expect("read req");
            let head = b"HTTP/1.1 200 OK\r\nContent-Type: application/octet-stream\r\nTransfer-Encoding: chunked\r\n\r\n";
            stream.write_all(head).expect("write head");
            stream.write_all(chunked_body).expect("write chunked body");
        });
        let workload = Workload {
            name: "chunked-test",
            target: "/chunked",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(b"hello world".to_vec()),
            requests_per_thread: 1,
            concurrency: 1,
            gzip_phase: false,
        };
        let mut client = HttpClient::connect(port, 64, false).expect("connect");
        let metrics = client
            .execute(&workload.request_bytes(), &workload)
            .expect("execute chunked");
        server.join().expect("server thread");
        assert_eq!(metrics.body_bytes, 11);
        assert_eq!(
            metrics.wire_bytes,
            chunked_body.len(),
            "wire_bytes must include chunk framing and trailers"
        );
    }

    #[test]
    fn http_client_loopback_gzip_decompresses_content_length_and_chunked() {
        use flate2::Compression;
        use flate2::write::GzEncoder;

        let plain = b"deterministic compressible json payload ".repeat(64);
        let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
        encoder.write_all(&plain).expect("gzip write");
        let compressed = encoder.finish().expect("gzip finish");
        assert!(compressed.len() < plain.len());

        let chunked_compressed = {
            let mut buf = format!("{:x}\r\n", compressed.len()).into_bytes();
            buf.extend_from_slice(&compressed);
            buf.extend_from_slice(b"\r\n0\r\n\r\n");
            buf
        };
        let expected_chunked_wire = chunked_compressed.len();
        let compressed_cl = compressed.clone();

        let listener =
            TcpListener::bind(SocketAddrV4::new(Ipv4Addr::LOCALHOST, 0)).expect("bind loopback");
        let port = listener.local_addr().expect("local_addr").port();
        let server = thread::spawn(move || {
            let (mut stream, _) = listener.accept().expect("accept");
            let mut req_buf = [0_u8; 512];
            // Request 1: Content-Length gzip
            let _ = stream.read(&mut req_buf).expect("read req 1");
            let head1 = format!(
                "HTTP/1.1 200 OK\r\nContent-Type: application/json; charset=utf-8\r\nContent-Encoding: gzip\r\nContent-Length: {}\r\n\r\n",
                compressed_cl.len()
            );
            stream.write_all(head1.as_bytes()).expect("write head 1");
            stream.write_all(&compressed_cl).expect("write gzip body 1");

            // Request 2: Chunked gzip
            let _ = stream.read(&mut req_buf).expect("read req 2");
            let head2 = b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n";
            stream.write_all(head2).expect("write head 2");
            stream
                .write_all(&chunked_compressed)
                .expect("write chunked gzip body 2");
        });

        let workload = Workload {
            name: "gzip-test",
            target: "/compressible.json",
            encoding: EncodingMode::Gzip,
            media: MediaMatch::MediaType("application/json"),
            expectation: BodyExpectation::Exact(plain.clone()),
            requests_per_thread: 2,
            concurrency: 1,
            gzip_phase: true,
        };
        let req = workload.request_bytes();
        let mut client = HttpClient::connect(port, plain.len(), true).expect("connect");

        let m1 = client.execute(&req, &workload).expect("execute cl gzip");
        assert_eq!(m1.body_bytes, plain.len());
        assert_eq!(m1.wire_bytes, compressed.len());

        let m2 = client
            .execute(&req, &workload)
            .expect("execute chunked gzip");
        assert_eq!(m2.body_bytes, plain.len());
        assert_eq!(m2.wire_bytes, expected_chunked_wire);
        server.join().expect("server thread");
    }

    #[test]
    fn report_includes_p99_per_workload_peak_rss_paired_ratios_and_cpu_cores() {
        let workload = Workload {
            name: "concurrent-small-16",
            target: "/small.bin",
            encoding: EncodingMode::Identity,
            media: MediaMatch::Exact("application/octet-stream"),
            expectation: BodyExpectation::Exact(vec![0; 1024]),
            requests_per_thread: 10,
            concurrency: 16,
            gzip_phase: false,
        };
        let cand = ServerState {
            label: "rust".to_owned(),
            path: PathBuf::from("/tmp/rust"),
            binary_size_bytes: 2_000_000,
            cold_startup_ms: vec![10.0, 20.0, 30.0],
            idle_rss_kib: vec![Some(4_000), Some(4_200), Some(4_400)],
            peak_rss_kib: vec![Some(8_000), Some(9_000), Some(10_000)],
            workloads: vec![WorkloadSamples {
                rates: vec![100.0, 400.0, 200.0],
                cpu_fractions: vec![Some(0.25), Some(0.30), Some(0.20)],
                cpu_cores: vec![Some(4.0), Some(4.8), Some(3.2)],
                latencies_ms: (1..=100).map(f64::from).collect(),
                sample_p50_ms: vec![1.0, 2.0, 3.0],
                sample_p95_ms: vec![4.0, 5.0, 6.0],
                sample_p99_ms: vec![8.0, 9.0, 10.0],
                peak_rss_kib: vec![Some(8_000), None, Some(10_000)],
                body_bytes: vec![1024, 1024, 1024],
                wire_bytes: vec![1024, 1024, 1024],
            }],
        };
        let reference = ServerState {
            label: "go".to_owned(),
            path: PathBuf::from("/tmp/go"),
            binary_size_bytes: 4_000_000,
            cold_startup_ms: vec![20.0, 20.0, 15.0],
            idle_rss_kib: vec![Some(8_000), Some(8_400), Some(8_800)],
            peak_rss_kib: vec![Some(16_000), Some(18_000), Some(20_000)],
            workloads: vec![WorkloadSamples {
                rates: vec![50.0, 400.0, 40.0],
                cpu_fractions: vec![Some(0.20), Some(0.20), Some(0.20)],
                cpu_cores: vec![Some(3.2), Some(3.2), Some(3.2)],
                latencies_ms: (1..=100).map(|v| f64::from(v) * 2.0).collect(),
                sample_p50_ms: vec![2.0, 2.0, 3.0],
                sample_p95_ms: vec![8.0, 5.0, 6.0],
                sample_p99_ms: vec![16.0, 9.0, 10.0],
                peak_rss_kib: vec![Some(16_000), Some(18_000), Some(20_000)],
                body_bytes: vec![1024, 1024, 1024],
                wire_bytes: vec![1024, 1024, 1024],
            }],
        };
        let opts = Options {
            samples: 3,
            warmup: 2,
            requests: Some(160),
            only: vec!["concurrent-small-16"],
            scratch: None,
            json_out: None,
            label_a: "rust".to_owned(),
            label_b: "go".to_owned(),
            candidate: PathBuf::from("/tmp/rust"),
            reference: PathBuf::from("/tmp/go"),
        };

        let report = build_report(&cand, &reference, std::slice::from_ref(&workload), &opts);
        let w = &report.workloads[0];
        assert_eq!(w.candidate.p99_ms, 99.0);
        assert_eq!(w.reference.p99_ms, 198.0);
        assert_eq!(
            w.candidate.peak_rss_kib.as_ref().expect("peak rss").median,
            9_000.0
        );
        assert_eq!(w.candidate.client_cpu_fraction_median, Some(0.25));
        assert_eq!(w.candidate.client_cpu_cores_median, Some(4.0));
        // Paired rps ratios: [100/50=2.0, 400/400=1.0, 200/40=5.0] -> median 2.0, min 1.0, max 5.0
        let rps_paired = w.ratios.rps_paired_speedup.as_ref().expect("paired rps");
        assert_eq!(rps_paired.median, 2.0);
        assert_eq!(rps_paired.min, 1.0);
        assert_eq!(rps_paired.max, 5.0);
        assert_eq!(
            report
                .footprint_ratios
                .cold_startup_paired_ratio
                .as_ref()
                .expect("paired startup")
                .median,
            1.0
        );

        let text = render_text_report(&report, &[workload]);
        assert!(text.contains("p99 ms"));
        assert!(text.contains("Peak KiB"));
        assert!(text.contains("Paired Ratios (rust/go)"));
        assert!(text.contains("25%/t (4.0c)"));
    }

    #[test]
    fn lifecycle_helpers_detect_bind_conflict_and_stop_status() {
        assert!(is_bind_conflict("Error: bind: address already in use"));
        assert!(is_bind_conflict("EADDRINUSE on 127.0.0.1:8080"));
        assert!(is_bind_conflict(
            "Only one usage of each socket address (protocol/network address/port) is normally permitted."
        ));
        assert!(!is_bind_conflict("permission denied"));

        let ok_status = Command::new("true").status().expect("run true");
        assert!(is_clean_stop_status(ok_status));
        let fail_status = Command::new("false").status().expect("run false");
        assert!(!is_clean_stop_status(fail_status));

        let mut peaks = Vec::new();
        record_sample_peak_rss(&mut peaks, 0, Some(5_000));
        record_sample_peak_rss(&mut peaks, 0, Some(7_500));
        record_sample_peak_rss(&mut peaks, 0, None);
        assert_eq!(peaks, vec![Some(7_500)]);

        let mut file = tempfile::tempfile().expect("tempfile");
        file.write_all(b"  bind error: address already in use\n")
            .expect("write");
        assert_eq!(
            read_stderr_snippet(&mut file),
            "bind error: address already in use"
        );
    }
}
