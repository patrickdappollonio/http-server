use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpListener, TcpStream};
use std::path::Path;
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use sha2::{Digest, Sha256};

const STARTUP_TIMEOUT: Duration = Duration::from_secs(10);
const IO_TIMEOUT: Duration = Duration::from_secs(10);
const POLL_INTERVAL: Duration = Duration::from_millis(10);
const MAX_BIND_RETRIES: usize = 4;

const SERVER_ENV_VARS: &[&str] = &[
    "PORT",
    "PATHPREFIX",
    "CORS",
    "USERNAME",
    "PASSWORD",
    "HTTP_USER",
    "HTTP_PASS",
    "TITLE",
    "HIDE_LINKS",
    "DISABLE_CACHE_BUSTER",
    "DISABLE_MARKDOWN",
    "MARKDOWN_BEFORE_DIR",
    "MARKDOWN_ALLOW_HTML",
    "JWT_KEY",
    "ENSURE_UNEXPIRED_JWT",
    "BANNER",
    "DISABLE_ETAG",
    "ETAG_MAX_SIZE",
    "GZIP",
    "DISABLE_REDIRECTS",
    "DISABLE_DIRECTORY_LISTING",
    "CUSTOM_404",
    "CUSTOM_404_CODE",
    "HIDE_FILES_IN_MARKDOWN",
    "CUSTOM_CSS_FILE",
    "RENDER_ALL_MARKDOWN",
    "FORCE_DOWNLOAD_EXTENSIONS",
];

pub fn scrub_server_env(cmd: &mut Command) {
    for (key, _) in std::env::vars_os() {
        if key
            .to_str()
            .is_some_and(|name| name.starts_with("FILE_SERVER_"))
        {
            cmd.env_remove(key);
        }
    }
    for var in SERVER_ENV_VARS {
        cmd.env_remove(var);
    }
}

pub const RUST_BIN: &str = env!("CARGO_BIN_EXE_http-server");

#[derive(Debug, Clone)]
pub struct HttpResponse {
    pub status: u16,
    pub headers: Vec<(String, String)>,
    pub body: Vec<u8>,
}

impl HttpResponse {
    pub fn header(&self, name: &str) -> Option<&str> {
        let lower = name.to_ascii_lowercase();
        self.headers
            .iter()
            .find(|(k, _)| k == &lower)
            .map(|(_, v)| v.as_str())
    }

    pub fn header_values(&self, name: &str) -> Vec<&str> {
        let lower = name.to_ascii_lowercase();
        self.headers
            .iter()
            .filter(|(k, _)| k == &lower)
            .map(|(_, v)| v.as_str())
            .collect()
    }

    pub fn body_str(&self) -> &str {
        std::str::from_utf8(&self.body).expect("response body should be valid UTF-8")
    }
}

pub struct ServerOutput {
    pub stdout: String,
    pub stderr: String,
}

pub struct SpawnedServer {
    child: Option<Child>,
    port: u16,
    stdout_buf: Arc<Mutex<Vec<u8>>>,
    stderr_buf: Arc<Mutex<Vec<u8>>>,
    stdout_thread: Option<JoinHandle<()>>,
    stderr_thread: Option<JoinHandle<()>>,
}

impl SpawnedServer {
    pub fn start(
        bin: &Path,
        cwd: &Path,
        args: &[String],
        env_vars: &[(&str, String)],
        port_env: Option<&str>,
        health_path: &str,
    ) -> Self {
        let mut last_err = String::new();
        for _ in 0..MAX_BIND_RETRIES {
            let port = pick_ephemeral_port();
            let mut cmd = Command::new(bin);
            cmd.current_dir(cwd)
                .stdin(Stdio::null())
                .stdout(Stdio::piped())
                .stderr(Stdio::piped());
            scrub_server_env(&mut cmd);

            for (key, value) in env_vars {
                cmd.env(key, value);
            }

            if let Some(env_name) = port_env {
                cmd.env(env_name, port.to_string());
            } else {
                cmd.args(["-p", &port.to_string()]);
            }
            cmd.args(args);

            let mut child = cmd
                .spawn()
                .unwrap_or_else(|err| panic!("failed to spawn {}: {err}", bin.display()));
            let stdout = child.stdout.take().expect("stdout pipe should be present");
            let stderr = child.stderr.take().expect("stderr pipe should be present");

            let stdout_buf = Arc::new(Mutex::new(Vec::new()));
            let stderr_buf = Arc::new(Mutex::new(Vec::new()));
            let stdout_thread = spawn_pipe_reader(stdout, stdout_buf.clone());
            let stderr_thread = spawn_pipe_reader(stderr, stderr_buf.clone());

            let mut server = Self {
                child: Some(child),
                port,
                stdout_buf,
                stderr_buf,
                stdout_thread: Some(stdout_thread),
                stderr_thread: Some(stderr_thread),
            };

            match server.wait_ready(health_path) {
                Ok(()) => return server,
                Err(err) => {
                    let out = server.stop();
                    last_err = format!("{err}\nstdout:\n{}\nstderr:\n{}", out.stdout, out.stderr);
                    if !is_bind_conflict(&out.stderr) {
                        panic!("server failed to start cleanly: {last_err}");
                    }
                }
            }
        }
        panic!("server failed to bind after {MAX_BIND_RETRIES} retries: {last_err}");
    }

    pub fn request(&self, method: &str, target: &str, headers: &[(&str, &str)]) -> HttpResponse {
        send_request(self.port, method, target, headers)
            .unwrap_or_else(|err| panic!("HTTP {method} {target} failed: {err}"))
    }

    pub fn stop(mut self) -> ServerOutput {
        self.shutdown_inner()
    }

    fn wait_ready(&mut self, health_path: &str) -> Result<(), String> {
        let deadline = Instant::now() + STARTUP_TIMEOUT;
        while Instant::now() < deadline {
            if let Some(child) = self.child.as_mut()
                && let Some(status) = child
                    .try_wait()
                    .map_err(|err| format!("try_wait failed: {err}"))?
            {
                return Err(format!("process exited early with status {status}"));
            }

            if let Ok(resp) = send_request(self.port, "GET", health_path, &[])
                && resp.status == 200
                && resp.body == b"OK"
            {
                return Ok(());
            }
            thread::sleep(POLL_INTERVAL);
        }
        Err(format!(
            "timed out after {STARTUP_TIMEOUT:?} waiting for {health_path} on port {}",
            self.port
        ))
    }

    fn shutdown_inner(&mut self) -> ServerOutput {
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
        let stdout =
            String::from_utf8_lossy(&self.stdout_buf.lock().unwrap_or_else(|e| e.into_inner()))
                .into_owned();
        let stderr =
            String::from_utf8_lossy(&self.stderr_buf.lock().unwrap_or_else(|e| e.into_inner()))
                .into_owned();
        ServerOutput { stdout, stderr }
    }
}

impl Drop for SpawnedServer {
    fn drop(&mut self) {
        if self.child.is_some() || self.stdout_thread.is_some() || self.stderr_thread.is_some() {
            let _ = self.shutdown_inner();
        }
    }
}

fn spawn_pipe_reader<R: Read + Send + 'static>(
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
                    .expect("pipe buffer mutex")
                    .extend_from_slice(&chunk[..n]),
            }
        }
    })
}

fn pick_ephemeral_port() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").expect("bind ephemeral port");
    listener
        .local_addr()
        .expect("read ephemeral local addr")
        .port()
}

fn send_request(
    port: u16,
    method: &str,
    target: &str,
    headers: &[(&str, &str)],
) -> io::Result<HttpResponse> {
    let addr = SocketAddr::from(([127, 0, 0, 1], port));
    let stream = TcpStream::connect_timeout(&addr, IO_TIMEOUT)?;
    stream.set_read_timeout(Some(IO_TIMEOUT))?;
    stream.set_write_timeout(Some(IO_TIMEOUT))?;

    let mut req = format!("{method} {target} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\n");
    let mut has_connection = false;
    for (name, value) in headers {
        if name.eq_ignore_ascii_case("connection") {
            has_connection = true;
        }
        req.push_str(name);
        req.push_str(": ");
        req.push_str(value);
        req.push_str("\r\n");
    }
    if !has_connection {
        req.push_str("Connection: close\r\n");
    }
    req.push_str("\r\n");

    let mut writer = stream.try_clone()?;
    writer.write_all(req.as_bytes())?;
    writer.flush()?;

    let mut reader = BufReader::new(stream);
    let mut status_line = String::new();
    let n = reader.read_line(&mut status_line)?;
    if n == 0 {
        return Err(io::Error::new(
            io::ErrorKind::UnexpectedEof,
            "empty HTTP response",
        ));
    }
    let status = parse_status_code(&status_line)?;

    let mut resp_headers = Vec::new();
    let mut content_length = None;
    let mut is_chunked = false;
    loop {
        let mut line = String::new();
        let bytes_read = reader.read_line(&mut line)?;
        if bytes_read == 0 || line == "\r\n" || line == "\n" {
            break;
        }
        let trimmed = line.trim_end_matches(['\r', '\n']);
        let (name, value) = trimmed.split_once(':').ok_or_else(|| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                format!("bad header line: {trimmed:?}"),
            )
        })?;
        let lower_name = name.trim().to_ascii_lowercase();
        let trimmed_value = value.trim().to_owned();
        if lower_name == "content-length" {
            let parsed = trimmed_value.parse::<usize>().unwrap_or_else(|err| {
                panic!("malformed Content-Length header {trimmed_value:?}: {err}")
            });
            content_length = Some(parsed);
        } else if lower_name == "transfer-encoding"
            && trimmed_value.to_ascii_lowercase().contains("chunked")
        {
            is_chunked = true;
        }
        resp_headers.push((lower_name, trimmed_value));
    }

    let body = if method.eq_ignore_ascii_case("HEAD") || matches!(status, 204 | 304) {
        Vec::new()
    } else if is_chunked {
        read_chunked_body(&mut reader)?
    } else if let Some(len) = content_length {
        let mut buf = vec![0u8; len];
        reader.read_exact(&mut buf)?;
        buf
    } else {
        let mut buf = Vec::new();
        reader.read_to_end(&mut buf)?;
        buf
    };

    Ok(HttpResponse {
        status,
        headers: resp_headers,
        body,
    })
}

fn parse_status_code(line: &str) -> io::Result<u16> {
    let mut parts = line.split_whitespace();
    let _version = parts.next();
    let code = parts.next().ok_or_else(|| {
        io::Error::new(
            io::ErrorKind::InvalidData,
            format!("bad status line: {line:?}"),
        )
    })?;
    code.parse::<u16>().map_err(|err| {
        io::Error::new(
            io::ErrorKind::InvalidData,
            format!("invalid status code {code:?}: {err}"),
        )
    })
}

fn read_chunked_body<R: BufRead>(reader: &mut R) -> io::Result<Vec<u8>> {
    let mut out = Vec::new();
    loop {
        let mut size_line = String::new();
        reader.read_line(&mut size_line)?;
        let size_hex = size_line
            .trim_end_matches(['\r', '\n'])
            .split(';')
            .next()
            .unwrap_or("")
            .trim();
        let size = usize::from_str_radix(size_hex, 16).map_err(|err| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                format!("invalid chunk size {size_hex:?}: {err}"),
            )
        })?;
        if size == 0 {
            let mut trailer = String::new();
            loop {
                trailer.clear();
                if reader.read_line(&mut trailer)? == 0 || trailer == "\r\n" || trailer == "\n" {
                    break;
                }
            }
            break;
        }
        let start = out.len();
        out.resize(start + size, 0);
        reader.read_exact(&mut out[start..])?;
        let mut crlf = [0u8; 2];
        reader.read_exact(&mut crlf)?;
        if crlf != *b"\r\n" {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                format!("expected CRLF after chunk, got {crlf:?}"),
            ));
        }
    }
    Ok(out)
}

fn is_bind_conflict(stderr: &str) -> bool {
    let lower = stderr.to_ascii_lowercase();
    lower.contains("address already in use")
        || lower.contains("only one usage of each socket address")
}

pub fn sha256_hex(bytes: &[u8]) -> String {
    hex::encode(Sha256::digest(bytes))
}

#[cfg(test)]
mod tests {
    use super::is_bind_conflict;

    #[test]
    fn bind_conflict_matches_unix_and_windows_errors() {
        assert!(is_bind_conflict("bind: address already in use"));
        assert!(is_bind_conflict(
            "Only one usage of each socket address (protocol/network address/port) is normally permitted."
        ));
        assert!(!is_bind_conflict("permission denied"));
    }
}
