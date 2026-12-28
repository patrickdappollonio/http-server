#![cfg(unix)]

use std::fs::{self, File, OpenOptions};
use std::io::{self, Read, Write};
use std::net::{
    Ipv6Addr, Shutdown, SocketAddr, SocketAddrV4, SocketAddrV6, TcpListener, TcpStream,
};
use std::os::unix::fs::FileExt;
use std::os::unix::io::AsRawFd;
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::thread;
use std::time::{Duration, Instant};

use flate2::bufread::GzDecoder;
use sha1::{Digest, Sha1};
use socket2::{Domain, Protocol, Socket, Type};
use tempfile::TempDir;

const BIN_PATH: &str = env!("CARGO_BIN_EXE_http-server");
const NETWORK_TIMEOUT: Duration = Duration::from_secs(10);
const PROCESS_TIMEOUT: Duration = Duration::from_secs(15);
const DOWNLOAD_SIZE: usize = 16 * 1024 * 1024;
const PREFIX_SIZE: usize = 4096;
const SMALL_BODY: &[u8] = b"another client\n";

struct ServerGuard {
    child: Option<Child>,
    pid: u32,
}

impl ServerGuard {
    fn spawn(
        cwd: &Path,
        args: &[&str],
        stdout: Stdio,
        stderr: Stdio,
        nofile_limit: Option<libc::rlim_t>,
    ) -> io::Result<Self> {
        let mut cmd = Command::new(BIN_PATH);
        cmd.args(args)
            .current_dir(cwd)
            .env_clear()
            .env(
                "PATH",
                std::env::var_os("PATH").unwrap_or_else(|| "/usr/bin:/bin".into()),
            )
            .stdin(Stdio::null())
            .stdout(stdout)
            .stderr(stderr);

        // Put each server in its own session and optionally cap RLIMIT_NOFILE before exec.
        // SAFETY: setsid and setrlimit are async-signal-safe and run in the forked child only.
        unsafe {
            cmd.pre_exec(move || {
                if libc::setsid() == -1 {
                    return Err(io::Error::last_os_error());
                }
                if let Some(limit) = nofile_limit {
                    let rlim = libc::rlimit {
                        rlim_cur: limit,
                        rlim_max: limit,
                    };
                    if libc::setrlimit(libc::RLIMIT_NOFILE, &rlim) != 0 {
                        return Err(io::Error::last_os_error());
                    }
                }
                Ok(())
            });
        }

        let child = cmd.spawn()?;
        let pid = child.id();
        Ok(Self {
            child: Some(child),
            pid,
        })
    }

    fn pid(&self) -> u32 {
        self.pid
    }

    fn send_sigterm(&self) {
        if self.child.is_none() {
            return;
        }
        let pid = libc::pid_t::try_from(self.pid).expect("child PID fits in pid_t");
        // SAFETY: pid belongs to the live child owned by this guard.
        let rc = unsafe { libc::kill(pid, libc::SIGTERM) };
        assert_eq!(rc, 0, "SIGTERM failed: {}", io::Error::last_os_error());
    }

    fn try_wait(&mut self) -> io::Result<Option<ExitStatus>> {
        match self.child.as_mut() {
            Some(child) => child.try_wait(),
            None => Ok(None),
        }
    }

    fn wait_timeout(&mut self, timeout: Duration) -> ExitStatus {
        let deadline = Instant::now() + timeout;
        loop {
            if let Some(status) = self.try_wait().expect("try_wait failed") {
                self.child = None;
                return status;
            }
            assert!(
                Instant::now() < deadline,
                "server pid {} did not exit within {timeout:?}",
                self.pid
            );
            thread::sleep(Duration::from_millis(10));
        }
    }

    fn stop_gracefully(&mut self) -> Option<ExitStatus> {
        self.child.as_ref()?;
        if let Ok(Some(status)) = self.try_wait() {
            self.child = None;
            return Some(status);
        }
        self.send_sigterm();
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if let Ok(Some(status)) = self.try_wait() {
                self.child = None;
                return Some(status);
            }
            thread::sleep(Duration::from_millis(10));
        }
        self.kill_and_wait()
    }

    fn kill_and_wait(&mut self) -> Option<ExitStatus> {
        let mut child = self.child.take()?;
        let _ = child.kill();
        child.wait().ok()
    }
}

impl Drop for ServerGuard {
    fn drop(&mut self) {
        let _ = self.kill_and_wait();
    }
}

struct RunningServer {
    guard: ServerGuard,
    port: u16,
    log: Option<File>,
}

impl RunningServer {
    fn start(root: &Path, extra_args: &[&str]) -> Self {
        Self::start_with(root, extra_args, None, None, None)
    }

    fn start_with(
        root: &Path,
        extra_args: &[&str],
        stdout_override: Option<Stdio>,
        stderr_override: Option<Stdio>,
        nofile_limit: Option<libc::rlim_t>,
    ) -> Self {
        let port = free_port();
        let port_str = port.to_string();
        let mut args = vec!["-d", "site", "-p", &port_str];
        args.extend_from_slice(extra_args);

        let log = if stdout_override.is_none() || stderr_override.is_none() {
            Some(tempfile::tempfile_in(root).expect("create temporary log file for server output"))
        } else {
            None
        };

        let stdout = stdout_override.unwrap_or_else(|| {
            Stdio::from(
                log.as_ref()
                    .expect("log file exists")
                    .try_clone()
                    .expect("clone log fd"),
            )
        });
        let stderr = stderr_override.unwrap_or_else(|| {
            Stdio::from(
                log.as_ref()
                    .expect("log file exists")
                    .try_clone()
                    .expect("clone log fd"),
            )
        });

        let mut guard = ServerGuard::spawn(root, &args, stdout, stderr, nofile_limit)
            .expect("spawn http-server");
        wait_for_server(&mut guard, port, log.as_ref());
        Self { guard, port, log }
    }

    fn read_log(&self) -> Vec<u8> {
        let Some(log) = self.log.as_ref() else {
            return Vec::new();
        };
        let mut out = Vec::new();
        let mut buf = [0_u8; 8192];
        let mut offset = 0;
        loop {
            let n = log.read_at(&mut buf, offset).expect("pread server log");
            if n == 0 {
                break;
            }
            out.extend_from_slice(&buf[..n]);
            offset += n as u64;
        }
        out
    }

    fn stop_and_read_log(mut self) -> Vec<u8> {
        let _ = self.guard.stop_gracefully();
        self.read_log()
    }
}

fn free_port() -> u16 {
    if let Ok(sock) = Socket::new(Domain::IPV6, Type::STREAM, Some(Protocol::TCP))
        && sock.set_only_v6(false).is_ok()
        && sock
            .bind(&SocketAddrV6::new(Ipv6Addr::UNSPECIFIED, 0, 0, 0).into())
            .is_ok()
    {
        return sock
            .local_addr()
            .expect("ipv6 local_addr")
            .as_socket()
            .expect("socket addr")
            .port();
    }
    let listener = TcpListener::bind(SocketAddrV4::new(std::net::Ipv4Addr::UNSPECIFIED, 0))
        .expect("bind ephemeral ipv4 port");
    listener.local_addr().expect("ipv4 local_addr").port()
}

fn wait_for_server(guard: &mut ServerGuard, port: u16, log: Option<&File>) {
    let addr: SocketAddr = ([127, 0, 0, 1], port).into();
    let deadline = Instant::now() + PROCESS_TIMEOUT;
    loop {
        if let Some(status) = guard.try_wait().expect("try_wait while starting") {
            let mut text = String::new();
            if let Some(file) = log {
                let mut buf = Vec::new();
                let mut chunk = [0_u8; 4096];
                let mut off = 0;
                while let Ok(n) = file.read_at(&mut chunk, off) {
                    if n == 0 {
                        break;
                    }
                    buf.extend_from_slice(&chunk[..n]);
                    off += n as u64;
                }
                text = String::from_utf8_lossy(&buf).into_owned();
            }
            panic!("http-server exited early with {status} before listening on {port}:\n{text}");
        }
        if TcpStream::connect_timeout(&addr, Duration::from_millis(100)).is_ok() {
            return;
        }
        assert!(
            Instant::now() < deadline,
            "http-server did not start listening on port {port} within {PROCESS_TIMEOUT:?}"
        );
        thread::sleep(Duration::from_millis(15));
    }
}

fn connect_v4(port: u16) -> TcpStream {
    let addr: SocketAddr = ([127, 0, 0, 1], port).into();
    let stream = TcpStream::connect_timeout(&addr, NETWORK_TIMEOUT).expect("connect 127.0.0.1");
    stream
        .set_read_timeout(Some(NETWORK_TIMEOUT))
        .expect("set read timeout");
    stream
        .set_write_timeout(Some(NETWORK_TIMEOUT))
        .expect("set write timeout");
    stream
}

fn connect_small_rcvbuf(port: u16) -> TcpStream {
    let addr: SocketAddr = ([127, 0, 0, 1], port).into();
    let sock = Socket::new(Domain::IPV4, Type::STREAM, Some(Protocol::TCP)).expect("new socket");
    // A 64 KiB receive window keeps a 16 MiB download stalled in flight while reads pause.
    sock.set_recv_buffer_size(64 * 1024).expect("set SO_RCVBUF");
    sock.connect_timeout(&addr.into(), NETWORK_TIMEOUT)
        .expect("connect with small rcvbuf");
    let stream: TcpStream = sock.into();
    stream
        .set_read_timeout(Some(NETWORK_TIMEOUT))
        .expect("set read timeout");
    stream
        .set_write_timeout(Some(NETWORK_TIMEOUT))
        .expect("set write timeout");
    stream
}

fn set_linger_zero(stream: &TcpStream) {
    let linger = libc::linger {
        l_onoff: 1,
        l_linger: 0,
    };
    // SAFETY: stream holds a valid socket fd and linger matches libc's SO_LINGER layout.
    let rc = unsafe {
        libc::setsockopt(
            stream.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_LINGER,
            (&raw const linger).cast::<libc::c_void>(),
            size_of::<libc::linger>() as libc::socklen_t,
        )
    };
    assert_eq!(
        rc,
        0,
        "setsockopt SO_LINGER failed: {}",
        io::Error::last_os_error()
    );
}

fn read_all(stream: &mut TcpStream) -> Vec<u8> {
    let mut out = Vec::new();
    stream.read_to_end(&mut out).expect("read_to_end");
    out
}

struct HttpResponse {
    status: u16,
    headers: Vec<(String, String)>,
    chunked: bool,
    body: Vec<u8>,
}

impl HttpResponse {
    fn header(&self, name: &str) -> Option<&str> {
        self.headers
            .iter()
            .find(|(k, _)| k.eq_ignore_ascii_case(name))
            .map(|(_, v)| v.as_str())
    }
}

fn read_headers(stream: &mut TcpStream) -> (u16, Vec<(String, String)>, Vec<u8>) {
    let mut buf = Vec::new();
    let mut chunk = [0_u8; 4096];
    let sep = loop {
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos;
        }
        let n = stream.read(&mut chunk).expect("read HTTP headers");
        assert!(
            n > 0,
            "unexpected EOF before HTTP header terminator; got {:?}",
            String::from_utf8_lossy(&buf)
        );
        buf.extend_from_slice(&chunk[..n]);
    };

    let head = String::from_utf8_lossy(&buf[..sep]);
    let leftover = buf[sep + 4..].to_vec();
    let mut lines = head.split("\r\n");
    let status_line = lines.next().expect("missing status line");
    let status: u16 = status_line
        .split_whitespace()
        .nth(1)
        .expect("missing status code")
        .parse()
        .expect("invalid status code");
    let mut headers = Vec::new();
    for line in lines {
        let (k, v) = line.split_once(':').expect("malformed header line");
        headers.push((k.trim().to_ascii_lowercase(), v.trim().to_owned()));
    }
    (status, headers, leftover)
}

fn decode_chunked(mut data: &[u8]) -> Vec<u8> {
    let mut out = Vec::new();
    loop {
        let crlf = data
            .windows(2)
            .position(|w| w == b"\r\n")
            .expect("missing chunk-size CRLF");
        let size_line = std::str::from_utf8(&data[..crlf]).expect("chunk size UTF-8");
        let size_hex = size_line.split(';').next().unwrap_or(size_line).trim();
        let size = usize::from_str_radix(size_hex, 16).expect("hex chunk size");
        data = &data[crlf + 2..];
        if size == 0 {
            break;
        }
        assert!(data.len() >= size + 2, "truncated chunk payload");
        out.extend_from_slice(&data[..size]);
        assert_eq!(&data[size..size + 2], b"\r\n", "missing chunk CRLF");
        data = &data[size + 2..];
    }
    out
}

fn read_response_on_stream(stream: &mut TcpStream) -> HttpResponse {
    let (status, headers, mut raw_body) = read_headers(stream);
    let chunked = headers
        .iter()
        .any(|(k, v)| k == "transfer-encoding" && v.to_ascii_lowercase().contains("chunked"));
    let content_length = headers
        .iter()
        .find(|(k, _)| k == "content-length")
        .and_then(|(_, v)| v.parse::<usize>().ok());

    let body = if chunked {
        while !has_complete_chunked_body(&raw_body) {
            let mut tmp = [0_u8; 8192];
            let n = stream.read(&mut tmp).expect("read chunked body");
            assert!(n > 0, "unexpected EOF in chunked body");
            raw_body.extend_from_slice(&tmp[..n]);
        }
        decode_chunked(&raw_body)
    } else if let Some(len) = content_length {
        while raw_body.len() < len {
            let mut tmp = [0_u8; 8192];
            let n = stream.read(&mut tmp).expect("read fixed body");
            assert!(n > 0, "unexpected EOF at {} of {len} bytes", raw_body.len());
            raw_body.extend_from_slice(&tmp[..n]);
        }
        raw_body.truncate(len);
        raw_body
    } else {
        stream.read_to_end(&mut raw_body).expect("read EOF body");
        raw_body
    };

    HttpResponse {
        status,
        headers,
        chunked,
        body,
    }
}

fn has_complete_chunked_body(mut data: &[u8]) -> bool {
    loop {
        let Some(crlf) = data.windows(2).position(|w| w == b"\r\n") else {
            return false;
        };
        let Ok(size_line) = std::str::from_utf8(&data[..crlf]) else {
            return false;
        };
        let size_hex = size_line.split(';').next().unwrap_or(size_line).trim();
        let Ok(size) = usize::from_str_radix(size_hex, 16) else {
            return false;
        };
        data = &data[crlf + 2..];
        if size == 0 {
            return data.starts_with(b"\r\n") || data.windows(4).any(|w| w == b"\r\n\r\n");
        }
        if data.len() < size + 2 {
            return false;
        }
        data = &data[size + 2..];
    }
}

fn send_request(port: u16, method: &str, target: &str, headers: &[(&str, &str)]) -> HttpResponse {
    let mut stream = connect_v4(port);
    let mut req = format!("{method} {target} HTTP/1.1\r\nHost: fixture.test\r\n").into_bytes();
    for (k, v) in headers {
        req.extend_from_slice(k.as_bytes());
        req.extend_from_slice(b": ");
        req.extend_from_slice(v.as_bytes());
        req.extend_from_slice(b"\r\n");
    }
    req.extend_from_slice(b"Connection: close\r\n\r\n");
    stream.write_all(&req).expect("write HTTP request");
    let (status, resp_headers, mut raw_body) = read_headers(&mut stream);
    if method != "HEAD" && status != 304 && status != 204 {
        stream
            .read_to_end(&mut raw_body)
            .expect("read response body");
    }
    let chunked = resp_headers
        .iter()
        .any(|(k, v)| k == "transfer-encoding" && v.to_ascii_lowercase().contains("chunked"));
    let body = if method == "HEAD" || status == 304 || status == 204 {
        Vec::new()
    } else if chunked {
        decode_chunked(&raw_body)
    } else {
        raw_body
    };
    HttpResponse {
        status,
        headers: resp_headers,
        chunked,
        body,
    }
}

fn check_next_request(port: u16, phase: &str) {
    let resp = send_request(port, "GET", "/small.txt", &[]);
    assert_eq!(
        resp.status, 200,
        "GET /small.txt {phase} returned HTTP {}",
        resp.status
    );
    assert_eq!(
        resp.body, SMALL_BODY,
        "GET /small.txt {phase} returned unexpected body"
    );
}

fn read_exact_from_prefix(
    stream: &mut TcpStream,
    leftover: Vec<u8>,
    want: usize,
) -> (Vec<u8>, Vec<u8>) {
    let mut data = leftover;
    let mut tmp = [0_u8; 4096];
    while data.len() < want {
        let n = stream.read(&mut tmp).expect("read prefix bytes");
        assert!(n > 0, "unexpected EOF reading prefix at {}", data.len());
        data.extend_from_slice(&tmp[..n]);
    }
    let rest = data.split_off(want);
    (data, rest)
}

struct PausedDownload {
    stream: TcpStream,
    prefix: Vec<u8>,
    buffered: Vec<u8>,
    total_len: usize,
}

impl PausedDownload {
    fn open(port: u16, expected_body: &[u8]) -> Self {
        let mut stream = connect_small_rcvbuf(port);
        stream
            .write_all(b"GET /large.bin HTTP/1.1\r\nHost: fixture.test\r\n\r\n")
            .expect("write large download request");
        let (status, headers, leftover) = read_headers(&mut stream);
        assert_eq!(status, 200, "large download status");
        let cl = headers
            .iter()
            .find(|(k, _)| k == "content-length")
            .map(|(_, v)| v.as_str());
        assert_eq!(
            cl,
            Some(expected_body.len().to_string().as_str()),
            "large download content-length"
        );
        let (prefix, buffered) = read_exact_from_prefix(&mut stream, leftover, PREFIX_SIZE);
        assert_eq!(
            prefix,
            &expected_body[..PREFIX_SIZE],
            "large download prefix"
        );
        Self {
            stream,
            prefix,
            buffered,
            total_len: expected_body.len(),
        }
    }

    fn read_remainder(&mut self) -> io::Result<Vec<u8>> {
        let want = self.total_len - self.prefix.len();
        let mut out = std::mem::take(&mut self.buffered);
        let mut tmp = [0_u8; 64 * 1024];
        while out.len() < want {
            let take = (want - out.len()).min(tmp.len());
            let n = self.stream.read(&mut tmp[..take])?;
            if n == 0 {
                break;
            }
            out.extend_from_slice(&tmp[..n]);
        }
        Ok(out)
    }
}

fn read_line_raw(stream: &mut TcpStream) -> Vec<u8> {
    let mut line = Vec::new();
    let mut byte = [0_u8; 1];
    loop {
        let n = stream.read(&mut byte).expect("read line byte");
        if n == 0 {
            break;
        }
        line.push(byte[0]);
        if byte[0] == b'\n' {
            break;
        }
    }
    line
}

fn make_fixture(large_bytes: &[u8]) -> TempDir {
    let root = TempDir::new().expect("create temp fixture dir");
    let site = root.path().join("site");
    fs::create_dir(&site).expect("create site dir");
    fs::write(site.join("small.txt"), SMALL_BODY).expect("write small.txt");
    fs::write(site.join("large.bin"), large_bytes).expect("write large.bin");
    root
}

fn pseudo_random_bytes(seed: u64, len: usize) -> Vec<u8> {
    let mut state = seed.wrapping_add(0x9e37_79b9_7f4a_7c15);
    let mut out = Vec::with_capacity(len);
    for _ in 0..len {
        state = state
            .wrapping_mul(6364136223846793005)
            .wrapping_add(1442695040888963407);
        out.push((state >> 56) as u8);
    }
    out
}

fn sha1_etag(bytes: &[u8]) -> String {
    let digest = Sha1::digest(bytes);
    format!("\"{}\"", hex::encode(digest))
}

fn decode_single_member_gzip(encoded: &[u8]) -> Vec<u8> {
    let mut decoder = GzDecoder::new(encoded);
    let mut decoded = Vec::new();
    decoder
        .read_to_end(&mut decoded)
        .expect("decompress gzip body");
    assert!(
        decoder.get_ref().is_empty(),
        "expected single gzip member with no trailing bytes, got {} trailing bytes",
        decoder.get_ref().len()
    );
    decoded
}

fn has_open_fd_to(pid: u32, target: &Path) -> bool {
    let fd_dir = format!("/proc/{pid}/fd");
    let Ok(entries) = fs::read_dir(fd_dir) else {
        return false;
    };
    let canon = fs::canonicalize(target).unwrap_or_else(|_| target.to_path_buf());
    for entry in entries.flatten() {
        if let Ok(resolved) = fs::read_link(entry.path())
            && (resolved == target || resolved == canon)
        {
            return true;
        }
    }
    false
}

fn wait_until_open(pid: u32, target: &Path) {
    let deadline = Instant::now() + NETWORK_TIMEOUT;
    while Instant::now() < deadline {
        if has_open_fd_to(pid, target) {
            return;
        }
        thread::sleep(Duration::from_millis(1));
    }
    panic!("server pid {pid} never opened {}", target.display());
}

fn read_vm_rss_kib(pid: u32) -> Option<u64> {
    let status = fs::read_to_string(format!("/proc/{pid}/status")).ok()?;
    for line in status.lines() {
        if let Some(rest) = line.strip_prefix("VmRSS:") {
            return rest.split_whitespace().next()?.parse().ok();
        }
    }
    None
}

fn count_subslice(haystack: &[u8], needle: &[u8]) -> usize {
    haystack
        .windows(needle.len())
        .filter(|w| *w == needle)
        .count()
}

fn contains_subslice(haystack: &[u8], needle: &[u8]) -> bool {
    haystack.windows(needle.len()).any(|w| w == needle)
}

fn find_boundary(content_type: &str) -> String {
    content_type
        .split(';')
        .skip(1)
        .find_map(|part| {
            let (k, v) = part.trim().split_once('=')?;
            k.trim()
                .eq_ignore_ascii_case("boundary")
                .then(|| v.trim().trim_matches('"').to_owned())
        })
        .unwrap_or_else(|| panic!("missing multipart boundary in {content_type:?}"))
}

fn has_header_ignore_case(raw: &[u8], name: &str, expected_value: &str) -> bool {
    let sep = raw.windows(4).position(|w| w == b"\r\n\r\n");
    let Some(end) = sep else {
        return false;
    };
    let head = String::from_utf8_lossy(&raw[..end]);
    head.split("\r\n").skip(1).any(|line| {
        line.split_once(':').is_some_and(|(k, v)| {
            k.trim().eq_ignore_ascii_case(name) && v.trim().eq_ignore_ascii_case(expected_value)
        })
    })
}

fn check_single_or_pipelined_second(
    data: &[u8],
    first_status: &[u8],
    require_pipelined: bool,
    label: &str,
) -> Result<(), String> {
    if !data.starts_with(first_status) {
        return Err(format!(
            "{label}: expected response starting with {:?}, got {:?}",
            String::from_utf8_lossy(first_status),
            String::from_utf8_lossy(data)
        ));
    }
    let count = count_subslice(data, b"HTTP/");
    if count == 1 && !require_pipelined {
        return Ok(());
    }
    if count == 2
        && let Some(pos) = data[1..].windows(5).position(|w| w == b"HTTP/")
    {
        let second = &data[pos + 1..];
        if second.starts_with(b"HTTP/1.1 200 ") && second.ends_with(SMALL_BODY) {
            return Ok(());
        }
    }
    let expected = if require_pipelined {
        "pipelined second 200 SMALL_BODY response"
    } else {
        "single response or valid pipelined 200 SMALL_BODY"
    };
    Err(format!(
        "{label}: expected {expected}, got {:?}",
        String::from_utf8_lossy(data)
    ))
}

#[test]
fn framing_get_with_body_and_expect_continue_pipelines() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);
    let first = b"GET /_/health HTTP/1.1\r\nHost: test\r\n";
    let last = b"GET /small.txt HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n";

    let bodies: [(&[u8], &[u8]); 2] = [
        (b"Content-Length: 4", b"body"),
        (
            b"Transfer-Encoding: chunked",
            b"2;x=\"abc\"\r\nbo\r\n2\r\ndy\r\n0\r\nX-Test: ok\r\n\r\n",
        ),
    ];

    // Handlers do not read request bodies, so RFC 9110 §10.1.1 allows hyper to answer
    // Expect: 100-continue immediately with the final status and close instead of pipelining.
    let mut failures = Vec::new();
    for (header, body) in bodies {
        for expect in [false, true] {
            let mut client = connect_v4(srv.port);
            let mut req = Vec::new();
            req.extend_from_slice(first);
            req.extend_from_slice(header);
            if expect {
                req.extend_from_slice(b"\r\nExpect: 100-continue");
            }
            req.extend_from_slice(b"\r\n\r\n");

            let label = format!("header={} expect={expect}", String::from_utf8_lossy(header));
            let mut data = Vec::new();
            if expect {
                client.write_all(&req).expect("write request head");
                let status_line = read_line_raw(&mut client);
                if status_line != b"HTTP/1.1 200 OK\r\n" {
                    failures.push(format!(
                        "{label}: expected immediate 200 OK without 100 Continue, got {:?}",
                        String::from_utf8_lossy(&status_line)
                    ));
                    continue;
                }
                data.extend_from_slice(&status_line);
                let _ = client.write_all(&body[..2]);
                let mut rest = Vec::with_capacity(body.len() - 2 + last.len());
                rest.extend_from_slice(&body[2..]);
                rest.extend_from_slice(last);
                let _ = client.write_all(&rest);
            } else {
                req.extend_from_slice(body);
                req.extend_from_slice(last);
                client.write_all(&req).expect("write request with body");
            }

            let mut remainder = Vec::new();
            if let Err(err) = client.read_to_end(&mut remainder)
                && !matches!(
                    err.kind(),
                    io::ErrorKind::ConnectionReset | io::ErrorKind::BrokenPipe
                )
            {
                failures.push(format!("{label}: unexpected read error: {err}"));
                continue;
            }
            data.extend_from_slice(&remainder);
            let require_pipelined = !expect && header.starts_with(b"Content-Length:");
            if let Err(msg) =
                check_single_or_pipelined_second(&data, b"HTTP/1.1 200 ", require_pipelined, &label)
            {
                failures.push(msg);
            } else if !contains_subslice(&data, b"\r\n\r\nOK") {
                failures.push(format!(
                    "{label}: expected OK body, got {:?}",
                    String::from_utf8_lossy(&data)
                ));
            }
        }
    }
    check_next_request(srv.port, "after GET body and Expect: 100-continue cases");
    let _ = srv.stop_and_read_log();
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn framing_disallowed_verb_with_expect_chunked_and_oversized_body() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);
    let first = b"POST /_/health HTTP/1.1\r\nHost: test\r\n";
    let last = b"GET /small.txt HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n";

    let bodies: [(&[u8], &[u8]); 2] = [
        (b"Content-Length: 4", b"body"),
        (
            b"Transfer-Encoding: chunked",
            b"2;x=\"abc\"\r\nbo\r\n2\r\ndy\r\n0\r\nX-Test: ok\r\n\r\n",
        ),
    ];

    let mut failures = Vec::new();
    for (header, body) in bodies {
        for expect in [false, true] {
            let mut client = connect_v4(srv.port);
            let mut req = Vec::new();
            req.extend_from_slice(first);
            req.extend_from_slice(header);
            if expect {
                req.extend_from_slice(b"\r\nExpect: 100-continue");
            }
            req.extend_from_slice(b"\r\n\r\n");

            let label = format!("header={} expect={expect}", String::from_utf8_lossy(header));
            let mut data = Vec::new();
            if expect {
                client.write_all(&req).expect("write POST head");
                let status_line = read_line_raw(&mut client);
                if status_line != b"HTTP/1.1 405 Method Not Allowed\r\n" {
                    failures.push(format!(
                        "{label}: expected immediate 405 without 100 Continue, got {:?}",
                        String::from_utf8_lossy(&status_line)
                    ));
                    continue;
                }
                data.extend_from_slice(&status_line);
                let _ = client.write_all(&body[..2]);
                let mut rest = Vec::with_capacity(body.len() - 2 + last.len());
                rest.extend_from_slice(&body[2..]);
                rest.extend_from_slice(last);
                let _ = client.write_all(&rest);
            } else {
                req.extend_from_slice(body);
                req.extend_from_slice(last);
                client.write_all(&req).expect("write POST with body");
            }

            let mut remainder = Vec::new();
            if let Err(err) = client.read_to_end(&mut remainder)
                && !matches!(
                    err.kind(),
                    io::ErrorKind::ConnectionReset | io::ErrorKind::BrokenPipe
                )
            {
                failures.push(format!("{label}: unexpected read error: {err}"));
                continue;
            }
            data.extend_from_slice(&remainder);
            let require_pipelined = !expect && header.starts_with(b"Content-Length:");
            if let Err(msg) =
                check_single_or_pipelined_second(&data, b"HTTP/1.1 405 ", require_pipelined, &label)
            {
                failures.push(msg);
            } else if !has_header_ignore_case(&data, "allow", "GET, HEAD") {
                failures.push(format!(
                    "{label}: missing Allow: GET, HEAD, got {:?}",
                    String::from_utf8_lossy(&data)
                ));
            }
        }
    }

    for framing in [
        b"Content-Length: 262145\r\n\r\n".as_slice(),
        b"Transfer-Encoding: chunked\r\n\r\n40001\r\n".as_slice(),
    ] {
        let mut client = connect_v4(srv.port);
        let mut req = Vec::new();
        req.extend_from_slice(first);
        req.extend_from_slice(framing);
        req.extend_from_slice(last);
        client.write_all(&req).expect("write oversized POST");
        let data = read_all(&mut client);
        if !data.starts_with(b"HTTP/1.1 405 ")
            || !has_header_ignore_case(&data, "allow", "GET, HEAD")
            || count_subslice(&data, b"HTTP/") != 1
        {
            failures.push(format!(
                "oversized POST {}: expected single 405 with Allow and EOF, got {:?}",
                String::from_utf8_lossy(framing).trim(),
                String::from_utf8_lossy(&data)
            ));
        }
    }
    check_next_request(srv.port, "after disallowed verb framing cases");
    let _ = srv.stop_and_read_log();
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn framing_head_bad_targets_return_404_empty_body() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);
    let root_str = root.path().to_string_lossy();

    let mut failures = Vec::new();
    for target in [b"/%00".as_slice(), b"/%ZZ".as_slice(), b"*".as_slice()] {
        let mut client = connect_v4(srv.port);
        let mut req = Vec::new();
        req.extend_from_slice(b"HEAD ");
        req.extend_from_slice(target);
        req.extend_from_slice(b" HTTP/1.0\r\nHost: test\r\n\r\n");
        client.write_all(&req).expect("write HEAD bad target");
        let data = read_all(&mut client);
        let sep = data.windows(4).position(|w| w == b"\r\n\r\n");
        let empty_body = sep.is_some_and(|i| i + 4 == data.len());
        if !data.starts_with(b"HTTP/1.0 404 ") || !empty_body {
            failures.push(format!(
                "HEAD {:?} expected HTTP/1.0 404 with empty body, got {:?}",
                String::from_utf8_lossy(target),
                String::from_utf8_lossy(&data)
            ));
        }
        if String::from_utf8_lossy(&data).contains(root_str.as_ref()) {
            failures.push(format!(
                "HEAD {:?} leaked server root path",
                String::from_utf8_lossy(target)
            ));
        }
    }
    let _ = srv.stop_and_read_log();
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn framing_invalid_method_returns_405_with_allow_header() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);

    let mut client = connect_v4(srv.port);
    client
        .write_all(b"INVALID / HTTP/1.0\r\nHost: test\r\n\r\n")
        .expect("write INVALID method request");
    let data = read_all(&mut client);
    assert!(
        data.starts_with(b"HTTP/1.0 405 ") && has_header_ignore_case(&data, "allow", "GET, HEAD"),
        "expected HTTP/1.0 405 with Allow: GET, HEAD, got {:?}",
        String::from_utf8_lossy(&data)
    );
    let _ = srv.stop_and_read_log();
}

#[test]
fn framing_malformed_request_line_400_and_unread_chunked_body_closes() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);
    let first = b"GET /_/health HTTP/1.1\r\nHost: test\r\n";
    let last = b"GET /small.txt HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n";

    let mut failures = Vec::new();

    let mut client = connect_v4(srv.port);
    client
        .write_all(b"?\r\nHEAD / HTTP/1.0\r\n\r\n")
        .expect("write malformed request line");
    let data = read_all(&mut client);
    if !data.starts_with(b"HTTP/1.1 400 ")
        || !has_header_ignore_case(&data, "content-length", "0")
        || count_subslice(&data, b"HTTP/") != 1
    {
        failures.push(format!(
            "malformed request line expected single HTTP/1.1 400 with content-length: 0, got {:?}",
            String::from_utf8_lossy(&data)
        ));
    }

    // GET /_/health ignores the request body, so hyper answers 200 OK and closes the
    // socket instead of draining the malformed chunked payload or parsing the next request.
    let mut client = connect_v4(srv.port);
    let mut req = Vec::new();
    req.extend_from_slice(first);
    req.extend_from_slice(b"Transfer-Encoding: chunked\r\n\r\ninvalid\r\n");
    req.extend_from_slice(last);
    client
        .write_all(&req)
        .expect("write malformed chunked body");
    let data = read_all(&mut client);
    if !data.starts_with(b"HTTP/1.1 200 ")
        || !data.ends_with(b"\r\n\r\nOK")
        || count_subslice(&data, b"HTTP/") != 1
    {
        failures.push(format!(
            "malformed chunked body expected single HTTP/1.1 200 OK with EOF, got {:?}",
            String::from_utf8_lossy(&data)
        ));
    }
    check_next_request(srv.port, "after malformed framing cases");
    let _ = srv.stop_and_read_log();
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn framing_oversized_get_body_closes_connection_without_pipelining() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);
    let first = b"GET /_/health HTTP/1.1\r\nHost: test\r\n";
    let last = b"GET /small.txt HTTP/1.1\r\nHost: test\r\nConnection: close\r\n\r\n";

    for framing in [
        b"Content-Length: 262145\r\n\r\n".as_slice(),
        b"Transfer-Encoding: chunked\r\n\r\n40001\r\n".as_slice(),
    ] {
        let mut client = connect_v4(srv.port);
        let mut req = Vec::new();
        req.extend_from_slice(first);
        req.extend_from_slice(framing);
        req.extend_from_slice(last);
        client.write_all(&req).expect("write oversized GET body");
        let data = read_all(&mut client);
        assert!(
            data.starts_with(b"HTTP/1.1 200 ")
                && contains_subslice(&data, b"\r\n\r\nOK")
                && count_subslice(&data, b"HTTP/") == 1,
            "oversized GET body expected single 200 OK and EOF without pipelining, got {:?}",
            String::from_utf8_lossy(&data)
        );
    }
    check_next_request(srv.port, "after oversized GET body");
    let _ = srv.stop_and_read_log();
}

#[test]
fn framing_half_closed_incomplete_body_does_not_stall_server() {
    let root = make_fixture(&[]);
    let srv = RunningServer::start(root.path(), &[]);

    let mut client = connect_v4(srv.port);
    client
        .write_all(b"GET /_/health HTTP/1.1\r\nHost: test\r\nContent-Length: 4\r\n\r\nab")
        .expect("write incomplete body");
    client.shutdown(Shutdown::Write).expect("SHUT_WR");
    let data = read_all(&mut client);
    assert!(
        data.starts_with(b"HTTP/1.1 200 ")
            && contains_subslice(&data, b"\r\n\r\nOK")
            && count_subslice(&data, b"HTTP/") == 1,
        "expected single 200 OK and EOF after incomplete body SHUT_WR, got {:?}",
        String::from_utf8_lossy(&data)
    );

    check_next_request(srv.port, "after incomplete body");
    let _ = srv.stop_and_read_log();
}

#[test]
fn burst_384_keep_alive_and_128_paused_downloads() {
    let large = vec![0_u8; DOWNLOAD_SIZE];
    let root = make_fixture(&large);
    let srv = RunningServer::start(root.path(), &[]);

    let mut conns = Vec::with_capacity(384);
    for idx in 0..384 {
        let mut stream = connect_v4(srv.port);
        stream
            .write_all(b"GET /_/health HTTP/1.1\r\nHost: test\r\n\r\n")
            .expect("write burst health request");
        let resp = read_response_on_stream(&mut stream);
        assert_eq!(resp.status, 200, "burst health {idx} status");
        assert_eq!(resp.body, b"OK", "burst health {idx} body");
        conns.push(stream);
    }
    for (idx, stream) in conns.iter_mut().enumerate() {
        stream
            .write_all(b"GET /small.txt HTTP/1.1\r\nHost: test\r\n\r\n")
            .unwrap_or_else(|e| panic!("write burst small {idx}: {e}"));
    }
    for (idx, stream) in conns.iter_mut().enumerate() {
        let resp = read_response_on_stream(stream);
        assert_eq!(resp.status, 200, "burst small {idx} status");
        assert_eq!(resp.body, SMALL_BODY, "burst small {idx} body");
    }
    drop(conns);

    let mut paused = Vec::with_capacity(128);
    for _ in 0..128 {
        paused.push(PausedDownload::open(srv.port, &large));
    }
    check_next_request(srv.port, "with 128 paused downloads");

    let mut final_dl = PausedDownload::open(srv.port, &large);
    let rest = final_dl
        .read_remainder()
        .expect("read remainder of 129th download");
    assert_eq!(
        rest.len(),
        DOWNLOAD_SIZE - PREFIX_SIZE,
        "129th download truncated"
    );
    assert_eq!(rest, &large[PREFIX_SIZE..]);
    drop(paused);
    let _ = srv.stop_and_read_log();
}

#[test]
fn logs_head_invalid_method_redaction_and_truncated_file_resilience() {
    let large = vec![0_u8; DOWNLOAD_SIZE];
    let root = make_fixture(&large);
    let srv = RunningServer::start(root.path(), &[]);

    let head = send_request(srv.port, "HEAD", "/_/health", &[]);
    assert_eq!(head.status, 200);
    for _ in 0..3 {
        let bad = send_request(srv.port, "INVALID", "/sensitive?token=hidden", &[]);
        assert_eq!(bad.status, 405);
    }

    let mut paused = PausedDownload::open(srv.port, &large);
    fs::write(root.path().join("site/large.bin"), b"").expect("truncate large.bin mid-transfer");
    let got = paused.read_remainder();
    let complete = got
        .as_ref()
        .is_ok_and(|rest| paused.prefix.len() + rest.len() == DOWNLOAD_SIZE);
    assert!(
        !complete,
        "truncated file during transfer must not deliver full {DOWNLOAD_SIZE} bytes"
    );

    check_next_request(srv.port, "after file read failure");
    let logs = srv.stop_and_read_log();
    let log_text = String::from_utf8_lossy(&logs);
    assert!(
        log_text.contains("HEAD \"/_/health\"") && log_text.contains("; 0 bytes)"),
        "missing HEAD access log with 0 bytes:\n{log_text}"
    );
    assert!(
        log_text.contains("token=REDACTED") && !log_text.contains("hidden"),
        "expected token=REDACTED without secret value in logs:\n{log_text}"
    );
    assert!(
        log_text.contains("UnexpectedEof")
            || log_text.contains("Unexpected end of file")
            || log_text.contains("truncated"),
        "missing mid-read truncation error in logs:\n{log_text}"
    );
}

#[test]
fn log_pressure_blocked_stdout_pipe_and_dev_full_never_stall() {
    let root = make_fixture(&[]);
    let port = free_port();
    let port_str = port.to_string();
    let log = tempfile::tempfile_in(root.path()).expect("create stderr log");
    let stderr_fd = Stdio::from(log.try_clone().expect("clone stderr log"));
    let mut guard = ServerGuard::spawn(
        root.path(),
        &["-d", "site", "-p", &port_str],
        Stdio::piped(),
        stderr_fd,
        None,
    )
    .expect("spawn server with piped stdout");
    wait_for_server(&mut guard, port, Some(&log));

    let mut stdout_pipe = guard
        .child
        .as_mut()
        .expect("child live")
        .stdout
        .take()
        .expect("piped stdout handle");

    // 4500 lines with 1 KiB queries overflow both the 64 KiB pipe buffer and the 4096-entry log channel.
    let mut client = connect_v4(port);
    let query = "a".repeat(1024);
    let req = format!("GET /_/health?q={query} HTTP/1.1\r\nHost: test\r\n\r\n");
    for idx in 0..4500 {
        client
            .write_all(req.as_bytes())
            .unwrap_or_else(|e| panic!("write pressure request {idx}: {e}"));
        let resp = read_response_on_stream(&mut client);
        assert_eq!(resp.status, 200, "pressure request {idx} status");
        assert_eq!(resp.body, b"OK", "pressure request {idx} body");
    }
    drop(client);
    check_next_request(port, "while stdout pipe was blocked");

    guard.send_sigterm();
    let reader = thread::spawn(move || {
        let mut captured = Vec::new();
        let _ = stdout_pipe.read_to_end(&mut captured);
        captured
    });
    let status = guard.wait_timeout(PROCESS_TIMEOUT);
    let stdout_bytes = reader.join().expect("stdout drain thread panicked");
    assert_eq!(
        status.code(),
        Some(0),
        "expected clean exit 0 after SIGTERM"
    );
    assert!(
        contains_subslice(&stdout_bytes, b"dropped"),
        "expected dropped log entry warning after channel overflow, got {} bytes",
        stdout_bytes.len()
    );

    if Path::new("/dev/full").exists() {
        let full = OpenOptions::new()
            .write(true)
            .open("/dev/full")
            .expect("open /dev/full for stdout");
        let srv = RunningServer::start_with(root.path(), &[], Some(Stdio::from(full)), None, None);
        let start = Instant::now();
        for idx in 0..20 {
            let resp = send_request(srv.port, "GET", "/_/health", &[]);
            assert_eq!(resp.status, 200, "/dev/full request {idx} status");
            assert_eq!(resp.body, b"OK", "/dev/full request {idx} body");
        }
        let mut guard = srv.guard;
        let status = guard.stop_gracefully().expect("exit status");
        let elapsed = start.elapsed();
        assert_eq!(
            status.code(),
            Some(0),
            "expected exit 0 with /dev/full stdout"
        );
        let log_text =
            String::from_utf8_lossy(&read_file_pread(srv.log.as_ref().expect("stderr log")))
                .into_owned();
        let warn_count = count_subslice(log_text.as_bytes(), b"log write failed:");
        assert!(
            (1..=3).contains(&warn_count) && log_text.contains("No space left"),
            "expected rate-limited stdout write error notice on stderr (elapsed {elapsed:?}, count {warn_count}):\n{log_text}"
        );

        let full_out = OpenOptions::new()
            .write(true)
            .open("/dev/full")
            .expect("open /dev/full for stdout");
        let full_err = OpenOptions::new()
            .write(true)
            .open("/dev/full")
            .expect("open /dev/full for stderr");
        let srv = RunningServer::start_with(
            root.path(),
            &[],
            Some(Stdio::from(full_out)),
            Some(Stdio::from(full_err)),
            None,
        );
        for idx in 0..10 {
            let resp = send_request(srv.port, "GET", "/_/health", &[]);
            assert_eq!(
                resp.status, 200,
                "/dev/full stdout+stderr request {idx} status"
            );
            assert_eq!(resp.body, b"OK");
        }
        check_next_request(srv.port, "when stdout and stderr are /dev/full");
        let mut guard = srv.guard;
        let status = guard.stop_gracefully().expect("exit status");
        assert_eq!(
            status.code(),
            Some(0),
            "expected exit 0 with /dev/full stdout and stderr"
        );
    }
}

fn read_file_pread(file: &File) -> Vec<u8> {
    let mut out = Vec::new();
    let mut buf = [0_u8; 4096];
    let mut off = 0;
    while let Ok(n) = file.read_at(&mut buf, off) {
        if n == 0 {
            break;
        }
        out.extend_from_slice(&buf[..n]);
        off += n as u64;
    }
    out
}

#[test]
fn shutdown_with_permanently_blocked_stdout_pipe_exits_after_timeout() {
    let root = make_fixture(&[]);
    let port = free_port();
    let port_str = port.to_string();
    let stderr_log = tempfile::tempfile_in(root.path()).expect("create stderr log");
    let stderr_fd = Stdio::from(stderr_log.try_clone().expect("clone stderr log"));
    let mut guard = ServerGuard::spawn(
        root.path(),
        &["-d", "site", "-p", &port_str],
        Stdio::piped(),
        stderr_fd,
        None,
    )
    .expect("spawn server with blocked stdout pipe");
    wait_for_server(&mut guard, port, Some(&stderr_log));

    let stdout_pipe = guard
        .child
        .as_mut()
        .expect("child live")
        .stdout
        .take()
        .expect("piped stdout handle");

    // Fill the Linux pipe buffer (64 KiB) without ever reading from stdout_pipe.
    let mut client = connect_v4(port);
    let query = "b".repeat(1024);
    let req = format!("GET /_/health?q={query} HTTP/1.1\r\nHost: test\r\n\r\n");
    for idx in 0..200 {
        client
            .write_all(req.as_bytes())
            .unwrap_or_else(|e| panic!("write blocked-pipe request {idx}: {e}"));
        let resp = read_response_on_stream(&mut client);
        assert_eq!(resp.status, 200, "blocked-pipe request {idx} status");
        assert_eq!(resp.body, b"OK", "blocked-pipe request {idx} body");
    }
    drop(client);

    guard.send_sigterm();
    let status = guard.wait_timeout(Duration::from_secs(8));
    assert_eq!(
        status.code(),
        Some(0),
        "expected clean exit 0 after logger finish timeout with unread stdout pipe"
    );
    let stderr_text = String::from_utf8_lossy(&read_file_pread(&stderr_log)).into_owned();
    assert!(
        stderr_text.contains("log writer did not finish within"),
        "expected logger finish timeout warning on stderr, got:\n{stderr_text}"
    );
    drop(stdout_pipe);
}

#[test]
fn accept_backoff_under_rlimit_nofile_recovers() {
    if !Path::new("/proc/self/fd").is_dir() {
        return;
    }
    let root = make_fixture(&[]);
    let srv = RunningServer::start_with(root.path(), &[], None, None, Some(48));

    let mut keepalive = connect_v4(srv.port);
    keepalive
        .write_all(b"GET /_/health HTTP/1.1\r\nHost: test\r\n\r\n")
        .expect("write initial health");
    let resp = read_response_on_stream(&mut keepalive);
    assert_eq!(resp.body, b"OK");

    let mut idle = Vec::with_capacity(64);
    for _ in 0..64 {
        idle.push(connect_v4(srv.port));
    }

    let deadline = Instant::now() + NETWORK_TIMEOUT;
    loop {
        let log_now = srv.read_log();
        if contains_subslice(&log_now, b"accept error:") {
            break;
        }
        assert!(
            Instant::now() < deadline,
            "server never reached RLIMIT_NOFILE=48; log so far:\n{}",
            String::from_utf8_lossy(&log_now)
        );
        thread::sleep(Duration::from_millis(10));
    }

    // Existing keep-alive connection stays responsive while accept() backs off on EMFILE.
    keepalive
        .write_all(b"GET /_/health HTTP/1.1\r\nHost: test\r\n\r\n")
        .expect("write health under EMFILE");
    let resp = read_response_on_stream(&mut keepalive);
    assert_eq!(resp.status, 200);
    assert_eq!(resp.body, b"OK");

    drop(idle);
    check_next_request(srv.port, "after FD exhaustion cleared");
    drop(keepalive);

    let logs = srv.stop_and_read_log();
    let count = count_subslice(&logs, b"Too many open files");
    assert!(
        (1..=3).contains(&count),
        "expected rate-limited EMFILE warning (1..=3), got {count}:\n{}",
        String::from_utf8_lossy(&logs)
    );
}

#[test]
fn streaming_gzip_128mib_sparse_bounded_memory_cancel_and_truncate() {
    if !Path::new("/proc/self/fd").is_dir() {
        return;
    }
    let root = make_fixture(&[]);
    let zero_path: PathBuf = root.path().join("site/zero.txt");
    let sparse_len: u64 = 128 * 1024 * 1024;
    let file = File::create(&zero_path).expect("create sparse zero.txt");
    file.set_len(sparse_len)
        .expect("set sparse length to 128 MiB");
    drop(file);

    let request = b"GET /zero.txt HTTP/1.1\r\nHost: fixture.test\r\nAccept-Encoding: gzip\r\n\r\n";

    // Part 1: --gzip with --disable-etag streams chunked without buffering 128 MiB and cancels on RST.
    {
        let srv = RunningServer::start(root.path(), &["--gzip", "--disable-etag"]);
        let mut client = connect_v4(srv.port);
        client
            .write_all(request)
            .expect("write gzip sparse request");
        wait_until_open(srv.guard.pid(), &zero_path);

        let health = send_request(srv.port, "GET", "/_/health", &[]);
        assert_eq!(health.body, b"OK");
        check_next_request(srv.port, "during streaming sparse gzip");

        let mut peak_rss_kib = read_vm_rss_kib(srv.guard.pid()).unwrap_or(0);
        let (status, headers, mut raw_body) = read_headers(&mut client);
        assert_eq!(status, 200);
        let ce = headers
            .iter()
            .find(|(k, _)| k == "content-encoding")
            .map(|(_, v)| v.as_str());
        assert_eq!(ce, Some("gzip"));
        assert!(
            headers
                .iter()
                .any(|(k, v)| k == "transfer-encoding" && v.contains("chunked")),
            "expected chunked streaming gzip with --disable-etag, got {headers:?}"
        );

        let mut tmp = [0_u8; 16 * 1024];
        while !has_complete_chunked_body(&raw_body) {
            let n = client.read(&mut tmp).expect("read streamed gzip chunk");
            assert!(n > 0, "unexpected EOF in streamed gzip");
            raw_body.extend_from_slice(&tmp[..n]);
            if let Some(rss) = read_vm_rss_kib(srv.guard.pid()) {
                peak_rss_kib = peak_rss_kib.max(rss);
            }
        }
        assert!(
            peak_rss_kib < 96 * 1024,
            "streaming 128 MiB gzip exceeded bounded RSS: {peak_rss_kib} KiB"
        );
        let encoded = decode_chunked(&raw_body);
        let decoded = decode_single_member_gzip(&encoded);
        assert_eq!(decoded.len() as u64, sparse_len);
        assert!(
            decoded.iter().all(|&b| b == 0),
            "decoded sparse bytes must be zero"
        );

        // An incompressible .txt payload exceeds Linux loopback TCP buffers so the
        // server stalls on write backpressure while the client stops reading.
        let cancel_path: PathBuf = root.path().join("site/cancel.txt");
        fs::write(&cancel_path, pseudo_random_bytes(11, 6 * 1024 * 1024))
            .expect("write incompressible cancel.txt");
        let cancel_request =
            b"GET /cancel.txt HTTP/1.1\r\nHost: fixture.test\r\nAccept-Encoding: gzip\r\n\r\n";

        let mut cancel_client = connect_small_rcvbuf(srv.port);
        cancel_client
            .write_all(cancel_request)
            .expect("write streaming gzip request for RST cancel");
        let (cancel_status, cancel_headers, mut cancel_body) = read_headers(&mut cancel_client);
        assert_eq!(cancel_status, 200);
        assert_eq!(
            cancel_headers
                .iter()
                .find(|(k, _)| k == "content-encoding")
                .map(|(_, v)| v.as_str()),
            Some("gzip")
        );
        assert!(
            cancel_headers
                .iter()
                .any(|(k, v)| k == "transfer-encoding" && v.contains("chunked")),
            "expected chunked streaming gzip on /cancel.txt, got {cancel_headers:?}"
        );
        if cancel_body.is_empty() {
            let mut chunk = [0_u8; 256];
            let n = cancel_client
                .read(&mut chunk)
                .expect("read initial streamed gzip chunk");
            assert!(n > 0, "unexpected EOF before first streamed gzip chunk");
            cancel_body.extend_from_slice(&chunk[..n]);
        }
        assert!(
            !has_complete_chunked_body(&cancel_body),
            "streaming gzip completed before mid-stream RST"
        );
        assert!(
            has_open_fd_to(srv.guard.pid(), &cancel_path),
            "cancel.txt fd closed before mid-stream RST"
        );
        set_linger_zero(&cancel_client);
        drop(cancel_client);

        let cancel_close_timeout = Duration::from_secs(3);
        let deadline = Instant::now() + cancel_close_timeout;
        while has_open_fd_to(srv.guard.pid(), &cancel_path) {
            assert!(
                Instant::now() < deadline,
                "streaming gzip leaked cancel.txt fd past {cancel_close_timeout:?} after SO_LINGER=0 reset"
            );
            thread::sleep(Duration::from_millis(5));
        }
        check_next_request(srv.port, "after mid-stream streaming gzip RST");
        let _ = srv.stop_and_read_log();
    }

    // Part 2: default --gzip (ETag enabled), concurrency, and truncation.
    let srv = RunningServer::start(root.path(), &["--gzip"]);
    {
        let mut client = connect_v4(srv.port);
        client
            .write_all(request)
            .expect("write gzip sparse request");
        wait_until_open(srv.guard.pid(), &zero_path);
        assert_eq!(send_request(srv.port, "GET", "/_/health", &[]).body, b"OK");
        check_next_request(srv.port, "during compression");

        client
            .set_nonblocking(true)
            .expect("set nonblocking for peek");
        let mut peek_buf = [0_u8; 1];
        let peek_res = client.peek(&mut peek_buf);
        assert!(
            matches!(peek_res, Err(ref e) if e.kind() == io::ErrorKind::WouldBlock),
            "expected gzip response headers to remain pending while short requests finished, got {peek_res:?}"
        );
        client
            .set_nonblocking(false)
            .expect("restore blocking mode");
        client
            .set_read_timeout(Some(NETWORK_TIMEOUT))
            .expect("restore read timeout");

        let resp = read_response_on_stream(&mut client);
        assert_eq!(resp.status, 200);
        assert_eq!(resp.header("content-encoding"), Some("gzip"));
        let expected_etag = sha1_etag(&resp.body);
        assert_eq!(
            resp.header("etag"),
            Some(expected_etag.as_str()),
            "expected ETag on compressed 128 MiB zero.txt to match wire SHA-1"
        );
        let decoded = decode_single_member_gzip(&resp.body);
        assert_eq!(decoded.len() as u64, sparse_len);
    }

    let mut failures = Vec::new();
    {
        let mut client = connect_v4(srv.port);
        client
            .write_all(request)
            .expect("write gzip request for truncation");
        wait_until_open(srv.guard.pid(), &zero_path);
        check_next_request(srv.port, "before truncating zero.txt");
        fs::write(&zero_path, b"").expect("truncate zero.txt mid-compression");

        let resp = read_response_on_stream(&mut client);
        if resp.status != 500 {
            failures.push(format!(
                "expected 500 on mid-read truncation, got HTTP {}",
                resp.status
            ));
        }
        let root_str = root.path().to_string_lossy();
        if String::from_utf8_lossy(&resp.body).contains(root_str.as_ref()) {
            failures.push("500 response leaked server root path".to_owned());
        }
    }
    check_next_request(srv.port, "after mid-read truncation");
    let _ = srv.stop_and_read_log();
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn lifecycle_ipv6_idle_slow_clients_resumed_range_and_two_stage_sigterm_drain() {
    let body = pseudo_random_bytes(0, DOWNLOAD_SIZE);
    let root = make_fixture(&body);
    let mut srv = RunningServer::start(root.path(), &[]);

    // IPv6 loopback check; skip cleanly when the host lacks IPv6 loopback binding.
    if let Ok(_probe) = TcpListener::bind(SocketAddrV6::new(Ipv6Addr::LOCALHOST, 0, 0, 0)) {
        drop(_probe);
        let addr: SocketAddr = (Ipv6Addr::LOCALHOST, srv.port).into();
        let mut v6 =
            TcpStream::connect_timeout(&addr, NETWORK_TIMEOUT).expect("connect to [::1] listener");
        v6.set_read_timeout(Some(NETWORK_TIMEOUT))
            .expect("set v6 read timeout");
        v6.set_write_timeout(Some(NETWORK_TIMEOUT))
            .expect("set v6 write timeout");
        v6.write_all(b"GET /_/health HTTP/1.1\r\nHost: [::1]\r\nConnection: close\r\n\r\n")
            .expect("write v6 health");
        let resp = read_response_on_stream(&mut v6);
        assert_eq!(resp.status, 200);
        assert_eq!(resp.body, b"OK");
    } else {
        eprintln!("skipping IPv6 ::1 check: loopback bind unavailable");
    }

    // Idle partial-header client and paused download must not block other clients.
    {
        let mut idle = connect_v4(srv.port);
        idle.write_all(b"GET /small.txt HTTP/1.1\r\nHost: fixture.test\r\n")
            .expect("write incomplete request");
        {
            let _paused = PausedDownload::open(srv.port, &body);
            check_next_request(srv.port, "while clients were idle or slow");
        }
        check_next_request(srv.port, "after paused download disconnected");
    }

    // Resume 16 MiB download across a fresh TCP socket via Range.
    {
        let prefix = {
            let paused = PausedDownload::open(srv.port, &body);
            paused.prefix
        };
        let offset = prefix.len();
        let range_hdr = format!("bytes={offset}-");
        let resp = send_request(srv.port, "GET", "/large.bin", &[("Range", &range_hdr)]);
        assert_eq!(resp.status, 206, "resume status");
        assert_eq!(
            resp.header("content-range"),
            Some(format!("bytes {offset}-{}/{}", body.len() - 1, body.len()).as_str())
        );
        assert_eq!(
            resp.header("content-length"),
            Some((body.len() - offset).to_string().as_str())
        );
        let mut combined = prefix;
        combined.extend_from_slice(&resp.body);
        assert_eq!(combined, body, "resumed download bytes mismatch");
    }

    // Two-stage SIGTERM: first closes listener while keeping paused download alive;
    // second must not kill the in-flight drain before the client finishes reading.
    {
        let mut paused = PausedDownload::open(srv.port, &body);
        let deadline = Instant::now() + PROCESS_TIMEOUT;
        srv.guard.send_sigterm();

        let addr: SocketAddr = ([127, 0, 0, 1], srv.port).into();
        loop {
            match TcpStream::connect_timeout(&addr, Duration::from_millis(200)) {
                Ok(_) => {}
                Err(e) if e.kind() == io::ErrorKind::ConnectionRefused => break,
                Err(_) => {}
            }
            assert!(
                Instant::now() < deadline,
                "listener did not close after first SIGTERM"
            );
            thread::sleep(Duration::from_millis(25));
        }

        assert!(
            srv.guard
                .try_wait()
                .expect("try_wait during drain")
                .is_none(),
            "server exited while download was paused after first SIGTERM"
        );

        srv.guard.send_sigterm();

        let mut offset = paused.prefix.len();
        if !paused.buffered.is_empty() {
            let end = offset + paused.buffered.len();
            assert_eq!(
                paused.buffered,
                &body[offset..end],
                "drain buffered chunk mismatch"
            );
            offset = end;
        }
        let mut chunk = [0_u8; 64 * 1024];
        while offset < body.len() {
            let remaining = deadline
                .checked_duration_since(Instant::now())
                .expect("SIGTERM drain timed out");
            paused
                .stream
                .set_read_timeout(Some(remaining))
                .expect("set drain read timeout");
            let n = paused
                .stream
                .read(&mut chunk)
                .expect("read draining download");
            assert!(
                n > 0,
                "SIGTERM truncated download at {offset} of {} bytes",
                body.len()
            );
            let end = offset + n;
            assert_eq!(
                &chunk[..n],
                &body[offset..end],
                "drain chunk mismatch at {offset}"
            );
            offset = end;
        }

        let remaining = deadline
            .checked_duration_since(Instant::now())
            .expect("server exit after SIGTERM drain timed out");
        let status = srv.guard.wait_timeout(remaining);
        assert_eq!(
            status.code(),
            Some(0),
            "expected exit 0 after SIGTERM drain, got {status:?}"
        );
    }
}

fn make_gzip_fixture() -> (TempDir, Vec<u8>) {
    let root = TempDir::new().expect("create gzip fixture dir");
    let mut source = b"abcdefgh".repeat(16384);
    source.extend_from_slice(&pseudo_random_bytes(7, 6 * 1024 * 1024));
    source.extend_from_slice(&vec![b'z'; 131_089]);
    fs::write(root.path().join("page.txt"), &source).expect("write page.txt");
    (root, source)
}

fn expected_multipart_body(boundary: &str, source: &[u8]) -> Vec<u8> {
    let mut expected = Vec::new();
    for (idx, (lo, hi)) in [(100_usize, 900_usize), (140_000_usize, 300_000_usize)]
        .into_iter()
        .enumerate()
    {
        if idx > 0 {
            expected.extend_from_slice(b"\r\n");
        }
        expected.extend_from_slice(
            format!(
                "--{boundary}\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Range: bytes {lo}-{hi}/{}\r\n\r\n",
                source.len()
            )
            .as_bytes(),
        );
        expected.extend_from_slice(&source[lo..=hi]);
    }
    expected.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
    expected
}

fn run_gzip_and_range_matrix(custom_404_code: u16, options: &[&str], expect_buffered_etag: bool) {
    let (root, source) = make_gzip_fixture();
    let port = free_port();
    let port_str = port.to_string();
    let code_str = custom_404_code.to_string();
    let mut args = vec![
        "-p",
        &port_str,
        "--gzip",
        "--custom-404",
        "page.txt",
        "--custom-404-code",
        &code_str,
    ];
    args.extend_from_slice(options);

    let log = tempfile::tempfile_in(root.path()).expect("create log file");
    let mut guard = ServerGuard::spawn(
        root.path(),
        &args,
        Stdio::from(log.try_clone().expect("clone log")),
        Stdio::from(log.try_clone().expect("clone log")),
        None,
    )
    .expect("spawn gzip server");
    wait_for_server(&mut guard, port, Some(&log));

    let resp = send_request(port, "GET", "/page.txt", &[("Accept-Encoding", "gzip")]);
    assert_eq!(resp.status, 200, "options {options:?}");
    assert_eq!(resp.header("content-encoding"), Some("gzip"));
    if expect_buffered_etag {
        assert!(
            !resp.chunked,
            "options {options:?}: expected Content-Length buffered gzip response"
        );
        assert_eq!(
            resp.header("content-length"),
            Some(resp.body.len().to_string().as_str()),
            "options {options:?}: mismatched compressed Content-Length"
        );
        assert_eq!(
            resp.header("etag"),
            Some(sha1_etag(&resp.body).as_str()),
            "options {options:?}: unexpected buffered gzip ETag"
        );
    } else {
        assert!(
            resp.chunked,
            "options {options:?}: expected chunked gzip response"
        );
        assert_eq!(
            resp.header("etag"),
            None,
            "options {options:?}: unexpected ETag on streaming gzip response"
        );
    }
    let decoded = decode_single_member_gzip(&resp.body);
    assert_eq!(decoded, source, "options {options:?}: decoded mismatch");

    let repeat = send_request(port, "GET", "/page.txt", &[("Accept-Encoding", "gzip")]);
    assert_eq!(repeat.status, 200, "options {options:?} repeat");
    assert_eq!(
        repeat.body, resp.body,
        "options {options:?}: gzip output must be deterministic"
    );

    let range_hdr = "bytes=100-900,140000-300000";
    let identity = sha1_etag(&source);
    let encoded_etag = sha1_etag(&resp.body);
    let weak_identity = format!("W/{identity}");

    // Multipart ranges are served on normal files (not custom-404 responses).
    let mr = send_request(
        port,
        "GET",
        "/page.txt",
        &[("Accept-Encoding", "gzip"), ("Range", range_hdr)],
    );
    assert_eq!(mr.status, 206, "options {options:?}: multipart status");
    assert!(
        mr.header("content-encoding").is_none(),
        "options {options:?}: 206 multipart must not be gzip-encoded"
    );
    assert_eq!(
        mr.header("etag"),
        expect_buffered_etag.then_some(identity.as_str()),
        "options {options:?}: 206 must carry full-file identity ETag when enabled"
    );
    let boundary = find_boundary(mr.header("content-type").expect("multipart content-type"));
    assert_eq!(
        mr.body,
        expected_multipart_body(&boundary, &source),
        "options {options:?}: multipart body mismatch"
    );

    if expect_buffered_etag {
        let head_range = send_request(port, "HEAD", "/page.txt", &[("Range", range_hdr)]);
        assert_eq!(head_range.status, 200, "HEAD must ignore Range");
        assert_eq!(head_range.header("etag"), Some(identity.as_str()));
        assert!(head_range.body.is_empty());

        let direct = send_request(
            port,
            "GET",
            "/page.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("Range", range_hdr),
                ("If-Range", &identity),
                ("If-Match", &identity),
            ],
        );
        assert_eq!(direct.status, 206, "If-Range + If-Match direct range");
        assert_eq!(direct.header("etag"), Some(identity.as_str()));
        assert!(direct.header("content-encoding").is_none());
        let direct_boundary = find_boundary(
            direct
                .header("content-type")
                .expect("multipart content-type"),
        );
        assert_eq!(
            direct.body,
            expected_multipart_body(&direct_boundary, &source)
        );

        let weak_gz = send_request(
            port,
            "GET",
            "/page.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("Range", range_hdr),
                ("If-Range", &weak_identity),
            ],
        );
        assert_eq!(weak_gz.status, 200, "weak If-Range must return full gzip");
        assert_eq!(weak_gz.header("content-encoding"), Some("gzip"));
        assert_eq!(weak_gz.header("etag"), Some(encoded_etag.as_str()));
        assert_eq!(decode_single_member_gzip(&weak_gz.body), source);

        let weak_plain = send_request(
            port,
            "GET",
            "/page.txt",
            &[("Range", range_hdr), ("If-Range", &weak_identity)],
        );
        assert_eq!(
            weak_plain.status, 200,
            "weak If-Range must return full plain"
        );
        assert!(weak_plain.header("content-encoding").is_none());
        assert_eq!(weak_plain.header("etag"), Some(identity.as_str()));
        assert_eq!(weak_plain.body, source);

        for (label, inm) in [
            ("identity", identity.as_str()),
            ("weak identity", weak_identity.as_str()),
            ("encoded", encoded_etag.as_str()),
            ("wildcard", "*"),
        ] {
            let not_mod = send_request(
                port,
                "GET",
                "/page.txt",
                &[("Accept-Encoding", "gzip"), ("If-None-Match", inm)],
            );
            assert_eq!(not_mod.status, 304, "If-None-Match {label}");
            assert!(not_mod.body.is_empty(), "If-None-Match {label} body");
        }

        let im_encoded = send_request(
            port,
            "GET",
            "/page.txt",
            &[("Accept-Encoding", "gzip"), ("If-Match", &encoded_etag)],
        );
        assert_eq!(im_encoded.status, 200, "If-Match encoded ETag");
        assert_eq!(im_encoded.header("content-encoding"), Some("gzip"));
        assert_eq!(im_encoded.header("etag"), Some(encoded_etag.as_str()));

        let im_star_range = send_request(
            port,
            "GET",
            "/page.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("Range", range_hdr),
                ("If-Match", "*"),
                ("If-Range", &identity),
            ],
        );
        assert_eq!(im_star_range.status, 206, "If-Match: * with If-Range");
        assert_eq!(im_star_range.header("etag"), Some(identity.as_str()));

        let im_wrong = send_request(
            port,
            "GET",
            "/page.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("Range", range_hdr),
                ("If-Match", "\"0000000000000000000000000000000000000000\""),
            ],
        );
        assert_eq!(im_wrong.status, 412, "mismatched If-Match with Range");

        let im_wrong_full = send_request(
            port,
            "GET",
            "/page.txt",
            &[
                ("Accept-Encoding", "gzip"),
                ("If-Match", "\"0000000000000000000000000000000000000000\""),
            ],
        );
        assert_eq!(
            im_wrong_full.status, 412,
            "mismatched If-Match without Range"
        );
    }

    // Custom-404 responses intentionally bypass Range and conditional preconditions.
    let custom = send_request(
        port,
        "GET",
        "/missing",
        &[
            ("Accept-Encoding", "gzip"),
            ("Range", range_hdr),
            ("If-Match", "\"0000000000000000000000000000000000000000\""),
            ("If-Range", &weak_identity),
        ],
    );
    assert_eq!(
        custom.status, custom_404_code,
        "options {options:?}: custom 404 must keep configured status"
    );
    assert_eq!(
        custom.header("content-type"),
        Some("text/plain; charset=utf-8"),
        "options {options:?}: custom 404 must ignore Range"
    );
    assert_eq!(custom.header("content-encoding"), Some("gzip"));
    assert!(custom.chunked, "options {options:?}: chunked custom 404");
    assert_eq!(custom.header("etag"), None);
    assert_eq!(
        decode_single_member_gzip(&custom.body),
        source,
        "options {options:?}: custom 404 must return full page"
    );

    let custom_inm = send_request(
        port,
        "GET",
        "/missing",
        &[("Accept-Encoding", "gzip"), ("If-None-Match", "*")],
    );
    assert_eq!(
        custom_inm.status, custom_404_code,
        "options {options:?}: custom 404 must ignore If-None-Match: *"
    );
    assert_eq!(custom_inm.header("etag"), None);
    assert_eq!(
        decode_single_member_gzip(&custom_inm.body),
        source,
        "options {options:?}: custom 404 with If-None-Match: * must return full page"
    );

    let custom_plain_inm = send_request(port, "GET", "/missing", &[("If-None-Match", "*")]);
    assert_eq!(
        custom_plain_inm.status, custom_404_code,
        "options {options:?}: non-gzip custom 404 must ignore If-None-Match: *"
    );
    assert_eq!(custom_plain_inm.header("etag"), None);
    assert_eq!(custom_plain_inm.header("content-encoding"), None);
    assert_eq!(
        custom_plain_inm.body, source,
        "options {options:?}: non-gzip custom 404 with If-None-Match: * must return full page"
    );

    let _ = guard.stop_gracefully();
}

#[test]
fn gzip_disable_etag_streams_deterministically_and_serves_multipart_ranges() {
    run_gzip_and_range_matrix(404, &["--disable-etag"], false);
}

#[test]
fn gzip_etag_8m_buffers_with_etag_preconditions_and_multipart_ranges() {
    run_gzip_and_range_matrix(200, &["--etag-max-size", "8M"], true);
}

#[test]
fn gzip_etag_4k_streams_deterministically_and_serves_multipart_ranges() {
    run_gzip_and_range_matrix(200, &["--etag-max-size", "4K"], false);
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

#[test]
fn h2c_prior_knowledge_serves_requests_and_drains_with_goaway() {
    let root = TempDir::new().expect("tempdir");
    let site = root.path().join("site");
    fs::create_dir(&site).expect("create site dir");
    fs::write(site.join("hello.txt"), b"hello h2c").expect("write hello.txt");

    let mut srv = RunningServer::start(root.path(), &[]);
    let addr: SocketAddr = ([127, 0, 0, 1], srv.port).into();
    let mut stream = TcpStream::connect_timeout(&addr, NETWORK_TIMEOUT).expect("connect h2c");
    stream.set_nodelay(true).expect("set_nodelay");
    stream
        .set_read_timeout(Some(Duration::from_secs(5)))
        .expect("set_read_timeout");
    stream
        .set_write_timeout(Some(Duration::from_secs(5)))
        .expect("set_write_timeout");

    // HTTP/2 connection preface + empty client SETTINGS frame.
    stream
        .write_all(b"PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")
        .expect("write preface");
    stream
        .write_all(&[0, 0, 0, 0x04, 0x00, 0, 0, 0, 0])
        .expect("write SETTINGS");

    let mut hpack = Vec::new();
    hpack.push(0x82); // :method: GET
    hpack.push(0x86); // :scheme: http
    hpack.extend_from_slice(&[0x01, 9]);
    hpack.extend_from_slice(b"localhost");
    hpack.extend_from_slice(&[0x04, 10]);
    hpack.extend_from_slice(b"/hello.txt");

    let mut req_frame = Vec::with_capacity(9 + hpack.len());
    req_frame.extend_from_slice(&((hpack.len() as u32).to_be_bytes()[1..]));
    req_frame.push(0x01); // HEADERS
    req_frame.push(0x05); // END_HEADERS | END_STREAM
    req_frame.extend_from_slice(&1u32.to_be_bytes());
    req_frame.extend_from_slice(&hpack);
    stream.write_all(&req_frame).expect("write HEADERS");

    let mut header_block = Vec::new();
    let mut body = Vec::new();
    let mut stream_ended = false;
    while !stream_ended {
        let mut hdr = [0u8; 9];
        stream.read_exact(&mut hdr).expect("read h2 frame header");
        let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | hdr[2] as usize;
        let frame_type = hdr[3];
        let flags = hdr[4];
        let stream_id = u32::from_be_bytes([hdr[5] & 0x7f, hdr[6], hdr[7], hdr[8]]);
        let mut payload = vec![0u8; len];
        if len > 0 {
            stream.read_exact(&mut payload).expect("read h2 payload");
        }
        match frame_type {
            0x04 if flags & 0x01 == 0 => {
                stream
                    .write_all(&[0, 0, 0, 0x04, 0x01, 0, 0, 0, 0])
                    .expect("write SETTINGS ACK");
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
            0x09 if stream_id == 1 => header_block.extend_from_slice(&payload),
            0x00 if stream_id == 1 => {
                body.extend_from_slice(&payload);
                if flags & 0x01 != 0 {
                    stream_ended = true;
                }
            }
            _ => {}
        }
    }

    let decoded = decode_hpack_headers(&header_block);
    let header_val = |name: &str| {
        decoded
            .iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.as_str())
    };
    assert_eq!(header_val(":status"), Some("200"), "{decoded:?}");
    assert_eq!(
        header_val("content-type"),
        Some("text/plain; charset=utf-8"),
        "{decoded:?}"
    );
    assert_eq!(
        header_val("x-content-type-options"),
        Some("nosniff"),
        "{decoded:?}"
    );
    assert_eq!(header_val("content-length"), Some("9"), "{decoded:?}");
    assert_eq!(body, b"hello h2c");

    // SIGTERM while the h2c connection stays open must emit GOAWAY NO_ERROR before exiting.
    srv.guard.send_sigterm();
    let mut got_goaway = false;
    let goaway_deadline = Instant::now() + Duration::from_secs(5);
    while !got_goaway {
        assert!(
            Instant::now() < goaway_deadline,
            "timed out waiting for HTTP/2 GOAWAY frame"
        );
        let mut hdr = [0u8; 9];
        stream
            .read_exact(&mut hdr)
            .expect("read frame waiting for GOAWAY");
        let len = ((hdr[0] as usize) << 16) | ((hdr[1] as usize) << 8) | hdr[2] as usize;
        let frame_type = hdr[3];
        let mut payload = vec![0u8; len];
        if len > 0 {
            stream
                .read_exact(&mut payload)
                .expect("read GOAWAY payload");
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

    let status = srv.guard.wait_timeout(Duration::from_secs(5));
    assert!(
        status.success(),
        "expected clean exit after h2c SIGTERM drain, got {status}"
    );
    let log = String::from_utf8_lossy(&srv.read_log()).into_owned();
    assert!(
        log.contains("GET \"/hello.txt\" -- HTTP/2.0 200 OK"),
        "expected HTTP/2.0 access log entry:\n{log}"
    );
}
