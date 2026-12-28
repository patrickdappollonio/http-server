#![cfg(unix)]

use std::ffi::CString;
use std::fs;
use std::io::{self, Read, Write};
use std::net::{Ipv6Addr, SocketAddr, SocketAddrV4, SocketAddrV6, TcpListener, TcpStream};
use std::os::unix::ffi::OsStrExt;
use std::os::unix::fs::FileExt;
use std::os::unix::process::CommandExt;
use std::path::Path;
use std::process::{Child, Command, Output, Stdio};
use std::thread;
use std::time::{Duration, Instant};

use base64::Engine;
use base64::engine::general_purpose::STANDARD;
use socket2::{Domain, Protocol, Socket, Type};
use tempfile::TempDir;

const BIN_PATH: &str = env!("CARGO_BIN_EXE_http-server");
const NETWORK_TIMEOUT: Duration = Duration::from_secs(5);
const PROCESS_TIMEOUT: Duration = Duration::from_secs(10);
const FIFO_TIMEOUT: Duration = Duration::from_secs(5);

struct ServerGuard {
    child: Option<Child>,
}

impl ServerGuard {
    fn spawn(
        cwd: &Path,
        args: &[&str],
        extra_env: &[(&str, &str)],
        stdout: Stdio,
        stderr: Stdio,
    ) -> Self {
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
        for (k, v) in extra_env {
            cmd.env(k, v);
        }
        // SAFETY: setsid is async-signal-safe and runs in the forked child before exec.
        unsafe {
            cmd.pre_exec(|| {
                if libc::setsid() == -1 {
                    return Err(io::Error::last_os_error());
                }
                Ok(())
            });
        }
        let child = cmd.spawn().expect("spawn http-server");
        Self { child: Some(child) }
    }

    fn stop(&mut self) {
        let Some(mut child) = self.child.take() else {
            return;
        };
        let pid = libc::pid_t::try_from(child.id()).expect("child PID fits in pid_t");
        // SAFETY: pid belongs to the live child owned by this guard.
        unsafe {
            let _ = libc::kill(pid, libc::SIGTERM);
        }
        let deadline = Instant::now() + Duration::from_secs(5);
        while Instant::now() < deadline {
            if let Ok(Some(_)) = child.try_wait() {
                return;
            }
            thread::sleep(Duration::from_millis(10));
        }
        let _ = child.kill();
        let _ = child.wait();
    }
}

impl Drop for ServerGuard {
    fn drop(&mut self) {
        self.stop();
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

fn wait_for_server(guard: &mut ServerGuard, port: u16, log: &fs::File) {
    let addr: SocketAddr = ([127, 0, 0, 1], port).into();
    let deadline = Instant::now() + PROCESS_TIMEOUT;
    loop {
        if let Some(status) = guard
            .child
            .as_mut()
            .expect("child live")
            .try_wait()
            .expect("try_wait failed")
        {
            let text = String::from_utf8_lossy(&read_file_pread(log)).into_owned();
            panic!("http-server exited early with {status} before listening on {port}:\n{text}");
        }
        if TcpStream::connect_timeout(&addr, Duration::from_millis(100)).is_ok() {
            return;
        }
        assert!(
            Instant::now() < deadline,
            "http-server did not listen on port {port} within {PROCESS_TIMEOUT:?}"
        );
        thread::sleep(Duration::from_millis(15));
    }
}

fn read_file_pread(file: &fs::File) -> Vec<u8> {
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

fn run_with_timeout(
    cwd: &Path,
    args: &[&str],
    extra_env: &[(&str, &str)],
    timeout: Duration,
) -> Output {
    let mut guard = ServerGuard::spawn(cwd, args, extra_env, Stdio::piped(), Stdio::piped());
    let mut child = guard.child.take().expect("child present");
    let mut stdout_pipe = child.stdout.take().expect("stdout pipe");
    let mut stderr_pipe = child.stderr.take().expect("stderr pipe");

    let out_handle = thread::spawn(move || {
        let mut buf = Vec::new();
        let _ = stdout_pipe.read_to_end(&mut buf);
        buf
    });
    let err_handle = thread::spawn(move || {
        let mut buf = Vec::new();
        let _ = stderr_pipe.read_to_end(&mut buf);
        buf
    });

    let deadline = Instant::now() + timeout;
    let status = loop {
        if let Some(status) = child.try_wait().expect("try_wait failed") {
            break status;
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            panic!(
                "http-server {args:?} in {} did not exit within {timeout:?}",
                cwd.display()
            );
        }
        thread::sleep(Duration::from_millis(10));
    };

    Output {
        status,
        stdout: out_handle.join().expect("stdout thread panicked"),
        stderr: err_handle.join().expect("stderr thread panicked"),
    }
}

fn send_request_with_head(
    port: u16,
    target: &str,
    headers: &[(&str, &str)],
) -> (u16, String, Vec<u8>) {
    let addr: SocketAddr = ([127, 0, 0, 1], port).into();
    let mut stream = TcpStream::connect_timeout(&addr, NETWORK_TIMEOUT).expect("connect");
    stream
        .set_read_timeout(Some(NETWORK_TIMEOUT))
        .expect("read timeout");
    stream
        .set_write_timeout(Some(NETWORK_TIMEOUT))
        .expect("write timeout");

    let mut req = format!("GET {target} HTTP/1.1\r\nHost: fixture.test\r\n").into_bytes();
    for (k, v) in headers {
        req.extend_from_slice(k.as_bytes());
        req.extend_from_slice(b": ");
        req.extend_from_slice(v.as_bytes());
        req.extend_from_slice(b"\r\n");
    }
    req.extend_from_slice(b"Connection: close\r\n\r\n");
    stream.write_all(&req).expect("write request");

    let mut raw = Vec::new();
    stream.read_to_end(&mut raw).expect("read response");
    let sep = raw
        .windows(4)
        .position(|w| w == b"\r\n\r\n")
        .unwrap_or_else(|| {
            panic!(
                "missing header separator in {:?}",
                String::from_utf8_lossy(&raw)
            )
        });
    let head = String::from_utf8_lossy(&raw[..sep]).into_owned();
    let status_line = head.lines().next().expect("status line");
    let status: u16 = status_line
        .split_whitespace()
        .nth(1)
        .expect("status code")
        .parse()
        .expect("numeric status");
    (status, head, raw[sep + 4..].to_vec())
}

fn send_request(port: u16, target: &str, headers: &[(&str, &str)]) -> (u16, Vec<u8>) {
    let (status, _, body) = send_request_with_head(port, target, headers);
    (status, body)
}

fn has_header_name(head: &str, name: &str) -> bool {
    head.split("\r\n").skip(1).any(|line| {
        line.split_once(':')
            .is_some_and(|(k, _)| k.trim().eq_ignore_ascii_case(name))
    })
}

fn make_fifo(path: &Path) {
    let c_path = CString::new(path.as_os_str().as_bytes()).expect("valid CString path");
    // SAFETY: c_path is a valid NUL-terminated path inside a test TempDir.
    let rc = unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) };
    assert_eq!(
        rc,
        0,
        "mkfifo {} failed: {}",
        path.display(),
        io::Error::last_os_error()
    );
}

#[test]
fn yaml_rejections_multi_doc_duplicates_types_and_secret_redaction() {
    let root = TempDir::new().expect("tempdir");
    let config_path = root.path().join(".http-server.yaml");

    let cases = [
        (
            "null tagged password",
            "username: reader\npassword: !!null private",
            "line 2, column 11",
            "private",
        ),
        (
            "int tagged bool",
            "ensure-unexpired-jwt: !!int 1",
            "ensure-unexpired-jwt",
            "",
        ),
        (
            "sequence element null",
            "force-download-extensions: [private, null]",
            "force-download-extensions",
            "private",
        ),
        (
            "case-insensitive duplicate key",
            "title: private\nTitle: private",
            "duplicate",
            "private",
        ),
        (
            "malformed second YAML document",
            "title: private\n---\nprivate: [",
            "more than one YAML document",
            "private",
        ),
        (
            "non-mapping second YAML document",
            "title: ok\n---\n- one",
            "more than one YAML document",
            "",
        ),
        ("non-mapping root YAML document", "- one", "mapping", ""),
        (
            "exact duplicate key",
            "port: 8080\nport: 9090",
            "duplicate",
            "",
        ),
        (
            "duplicate merge key",
            "a: &a\n  port: 1\n<<: *a\n<<: *a",
            "duplicate",
            "",
        ),
        (
            "sequence password mismatch",
            "password: [top-secret-pw]",
            "password",
            "top-secret-pw",
        ),
        (
            "sequence jwt-key mismatch",
            "jwt-key: [top-secret-jwt]",
            "jwt-key",
            "top-secret-jwt",
        ),
        (
            "tagged int secret password",
            "password: !!int top-secret-pw",
            "invalid YAML at line 1, column 11",
            "top-secret-pw",
        ),
        (
            "tagged bool secret jwt-key",
            "jwt-key: !!bool top-secret-jwt",
            "invalid YAML at line 1, column 10",
            "top-secret-jwt",
        ),
        (
            "unknown string key",
            "unknown-key: secret-val",
            "unknown configuration key",
            "secret-val",
        ),
        (
            "non-string key",
            "123: secret-val",
            "unknown configuration key of type",
            "secret-val",
        ),
        (
            "big int password",
            "password: 99999999999999999999999999",
            "password",
            "99999999999999999999999999",
        ),
        ("string port mismatch", "port: \"8080\"", "port", ""),
        ("string bool mismatch", "cors: \"true\"", "cors", ""),
    ];

    let mut failures = Vec::new();
    for (name, contents, expected_substr, secret) in cases {
        fs::write(&config_path, contents).expect("write .http-server.yaml");
        let output = run_with_timeout(root.path(), &[], &[], PROCESS_TIMEOUT);
        let combined = format!(
            "{}{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
        if output.status.code() != Some(1) {
            failures.push(format!(
                "case {name:?}: expected exit 1, got {:?}: {combined}",
                output.status
            ));
            continue;
        }
        if !combined.contains(".http-server.yaml") {
            failures.push(format!(
                "case {name:?}: missing config filename in error: {combined}"
            ));
        }
        if !combined.contains(expected_substr) {
            failures.push(format!(
                "case {name:?}: expected {expected_substr:?} in error: {combined}"
            ));
        }
        if !secret.is_empty() && combined.contains(secret) {
            failures.push(format!(
                "case {name:?}: secret {secret:?} leaked in error: {combined}"
            ));
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn validation_errors_redact_password_and_jwt_key() {
    let root = TempDir::new().expect("tempdir");

    struct ValidationCase<'a> {
        args: &'a [&'a str],
        env: &'a [(&'a str, &'a str)],
        secrets: &'a [&'a str],
    }

    let cases = [
        ValidationCase {
            args: &[
                "--port=0",
                "--username=alice",
                "--password=secret-basic-pw",
                "--jwt-key=secret-jwt-signing-key",
            ],
            env: &[],
            secrets: &["secret-basic-pw", "secret-jwt-signing-key"],
        },
        ValidationCase {
            args: &[
                "--port=0",
                "--password=secret-basic-pw",
                "--jwt-key=secret-jwt-signing-key",
            ],
            env: &[],
            secrets: &["secret-basic-pw", "secret-jwt-signing-key"],
        },
        ValidationCase {
            args: &["--port=0"],
            env: &[
                ("HTTP_PASS", "env-secret-pw"),
                ("JWT_KEY", "env-secret-jwt-key"),
            ],
            secrets: &["env-secret-pw", "env-secret-jwt-key"],
        },
    ];

    for case in cases {
        let output = run_with_timeout(root.path(), case.args, case.env, PROCESS_TIMEOUT);
        let combined = format!(
            "{}{}",
            String::from_utf8_lossy(&output.stdout),
            String::from_utf8_lossy(&output.stderr)
        );
        assert_eq!(
            output.status.code(),
            Some(1),
            "expected exit 1 for {:?}:\n{combined}",
            case.args
        );
        assert!(
            combined.contains("[REDACTED]"),
            "expected [REDACTED] in validation error:\n{combined}"
        );
        for secret in case.secrets {
            assert!(
                !combined.contains(secret),
                "validation error leaked secret {secret:?}:\n{combined}"
            );
        }
    }
}

#[test]
fn cli_and_env_overrides_rescue_invalid_yaml_fields() {
    let root = TempDir::new().expect("tempdir");
    // serde_yaml rejects non-empty !!null scalar syntax before CLI/env shadowing runs.
    fs::write(
        root.path().join(".http-server.yaml"),
        "username: !!null private\npassword: !!bool private\ngzip: !!int 1\n\
         pathprefix: /first/\n",
    )
    .expect("write invalid tagged YAML");
    let rejected = run_with_timeout(
        root.path(),
        &["--port=0", "--password=provided", "--gzip=false"],
        &[("HTTP_USER", "reader")],
        PROCESS_TIMEOUT,
    );
    let combined = format!(
        "{}{}",
        String::from_utf8_lossy(&rejected.stdout),
        String::from_utf8_lossy(&rejected.stderr)
    );
    assert_eq!(
        rejected.status.code(),
        Some(1),
        "expected exit 1 for invalid !!null tag:\n{combined}"
    );
    assert!(
        combined.contains(".http-server.yaml") && combined.contains("line 1, column 11"),
        "missing filename or location for invalid !!null tag:\n{combined}"
    );
    assert!(
        !combined.contains("private") && !combined.contains("provided"),
        "parse error disclosed a password:\n{combined}"
    );

    // Multi-document YAML is rejected even when CLI/env overrides supply valid values.
    fs::write(
        root.path().join(".http-server.yaml"),
        "pathprefix: /first/\n---\npathprefix: /second/\n",
    )
    .expect("write multi-doc config");
    let multi_doc = run_with_timeout(
        root.path(),
        &["--port=0", "--password=provided", "--gzip=false"],
        &[("HTTP_USER", "reader")],
        PROCESS_TIMEOUT,
    );
    let multi_doc_combined = format!(
        "{}{}",
        String::from_utf8_lossy(&multi_doc.stdout),
        String::from_utf8_lossy(&multi_doc.stderr)
    );
    assert_eq!(
        multi_doc.status.code(),
        Some(1),
        "expected exit 1 for multi-document YAML:\n{multi_doc_combined}"
    );
    assert!(
        multi_doc_combined.contains("more than one YAML document"),
        "missing multi-document rejection message:\n{multi_doc_combined}"
    );

    fs::write(
        root.path().join(".http-server.yaml"),
        "username: !!null ~\npassword: !!bool true\ngzip: !!int 1\n\
         pathprefix: /first/\n",
    )
    .expect("write single-doc tagged config");
    let sample_body = b"authenticated\n".repeat(128);
    fs::write(root.path().join("sample.txt"), &sample_body).expect("write sample.txt");

    let port = free_port();
    let port_arg = format!("--port={port}");
    let log = tempfile::tempfile_in(root.path()).expect("create log file");
    let mut guard = ServerGuard::spawn(
        root.path(),
        &[&port_arg, "--password=provided", "--gzip=false"],
        &[("HTTP_USER", "reader")],
        Stdio::from(log.try_clone().expect("clone log")),
        Stdio::from(log.try_clone().expect("clone log")),
    );
    wait_for_server(&mut guard, port, &log);

    let (unauth_status, _) = send_request(port, "/first/sample.txt", &[]);
    assert_eq!(unauth_status, 401, "missing Basic auth challenge");

    let token = STANDARD.encode("reader:provided");
    let auth_header = format!("Basic {token}");
    let (auth_status, auth_head, auth_body) = send_request_with_head(
        port,
        "/first/sample.txt",
        &[("Authorization", &auth_header), ("Accept-Encoding", "gzip")],
    );
    assert_eq!(
        auth_status, 200,
        "effective credentials or first-doc prefix ignored"
    );
    assert!(
        !has_header_name(&auth_head, "content-encoding"),
        "--gzip=false must disable gzip encoding, got headers:\n{auth_head}"
    );
    assert_eq!(auth_body, sample_body);

    guard.stop();
    let output = String::from_utf8_lossy(&read_file_pread(&log)).into_owned();
    assert!(
        !output.contains("provided"),
        "startup log disclosed a password:\n{output}"
    );
}

#[test]
fn cli_and_env_overrides_rescue_untagged_invalid_yaml_fields() {
    let root = TempDir::new().expect("tempdir");
    fs::write(
        root.path().join(".http-server.yaml"),
        "username: null\npassword: true\ngzip: 1\nport: \"bad\"\n\
         pathprefix: /first/\n",
    )
    .expect("write single-doc untagged config");
    let sample_body = b"authenticated\n".repeat(128);
    fs::write(root.path().join("sample.txt"), &sample_body).expect("write sample.txt");

    let port = free_port();
    let port_arg = format!("--port={port}");
    let log = tempfile::tempfile_in(root.path()).expect("create log file");
    let mut guard = ServerGuard::spawn(
        root.path(),
        &[&port_arg, "--password=provided", "--gzip=false"],
        &[("HTTP_USER", "reader")],
        Stdio::from(log.try_clone().expect("clone log")),
        Stdio::from(log.try_clone().expect("clone log")),
    );
    wait_for_server(&mut guard, port, &log);

    let (unauth_status, _) = send_request(port, "/first/sample.txt", &[]);
    assert_eq!(unauth_status, 401, "missing Basic auth challenge");

    let token = STANDARD.encode("reader:provided");
    let auth_header = format!("Basic {token}");
    let (auth_status, auth_head, auth_body) = send_request_with_head(
        port,
        "/first/sample.txt",
        &[("Authorization", &auth_header), ("Accept-Encoding", "gzip")],
    );
    assert_eq!(auth_status, 200);
    assert!(
        !has_header_name(&auth_head, "content-encoding"),
        "--gzip=false must disable gzip encoding, got headers:\n{auth_head}"
    );
    assert_eq!(auth_body, sample_body);

    guard.stop();
    let output = String::from_utf8_lossy(&read_file_pread(&log)).into_owned();
    assert!(
        !output.contains("provided"),
        "startup log disclosed a password:\n{output}"
    );
}

#[test]
fn fifo_config_and_redirections_fail_promptly() {
    let mut failures = Vec::new();
    for name in [".http-server.yaml", ".http-server.yml", "_redirections"] {
        let work = TempDir::new().expect("tempdir");
        make_fifo(&work.path().join(name));
        let start = Instant::now();
        let output = run_with_timeout(work.path(), &[], &[], FIFO_TIMEOUT);
        if start.elapsed() >= FIFO_TIMEOUT {
            failures.push(format!("startup with FIFO {name} took too long"));
        }
        let stderr = String::from_utf8_lossy(&output.stderr);
        if output.status.code() != Some(1) {
            failures.push(format!(
                "FIFO {name} expected exit 1, got {:?}, stderr: {stderr}",
                output.status
            ));
        }
        if !stderr.contains(name) {
            failures.push(format!("FIFO {name} stderr missing filename: {stderr}"));
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

#[test]
fn fifo_inside_served_directory_does_not_hang() {
    let root = TempDir::new().expect("tempdir");
    fs::write(root.path().join("ok.txt"), b"healthy").expect("write ok.txt");
    make_fifo(&root.path().join("pipe.txt"));

    let md_dir = root.path().join("notes");
    fs::create_dir(&md_dir).expect("create notes dir");
    make_fifo(&md_dir.join("README.md"));

    let port = free_port();
    let port_arg = format!("--port={port}");
    let log = tempfile::tempfile_in(root.path()).expect("create log file");
    let mut guard = ServerGuard::spawn(
        root.path(),
        &[&port_arg],
        &[],
        Stdio::from(log.try_clone().expect("clone log")),
        Stdio::from(log.try_clone().expect("clone log")),
    );
    wait_for_server(&mut guard, port, &log);

    let start = Instant::now();
    let (fifo_status, fifo_body) = send_request(port, "/pipe.txt", &[]);
    assert!(
        start.elapsed() < FIFO_TIMEOUT,
        "GET /pipe.txt blocked on FIFO"
    );
    assert_eq!(fifo_status, 500, "FIFO in served directory must return 500");
    assert!(
        !String::from_utf8_lossy(&fifo_body).contains(root.path().to_string_lossy().as_ref()),
        "FIFO 500 response leaked server root path"
    );

    let start_md = Instant::now();
    let (md_status, md_body) = send_request(port, "/notes/", &[]);
    assert!(
        start_md.elapsed() < FIFO_TIMEOUT,
        "GET /notes/ blocked on README.md FIFO"
    );
    assert_eq!(
        md_status, 200,
        "directory with README.md FIFO should skip non-regular README and list directory"
    );
    assert!(
        !String::from_utf8_lossy(&md_body).contains("README.md"),
        "FIFO README.md must be omitted from directory listing"
    );

    let (list_status, list_body) = send_request(port, "/", &[]);
    assert_eq!(list_status, 200);
    assert!(String::from_utf8_lossy(&list_body).contains("ok.txt"));

    let (ok_status, ok_body) = send_request(port, "/ok.txt", &[]);
    assert_eq!(ok_status, 200);
    assert_eq!(ok_body, b"healthy");

    guard.stop();
}

#[test]
fn stray_positional_arg_rejected_and_renamed_config_and_redirections_stay_hidden() {
    let root = TempDir::new().expect("tempdir");

    // Stray positional argument must fail without echoing the raw argument value.
    let stray = run_with_timeout(
        root.path(),
        &["--port=0", "secret-positional-arg"],
        &[],
        PROCESS_TIMEOUT,
    );
    assert_eq!(
        stray.status.code(),
        Some(1),
        "expected exit 1 for stray positional argument"
    );
    assert!(
        stray.stdout.is_empty(),
        "expected empty stdout for stray positional arg: {}",
        String::from_utf8_lossy(&stray.stdout)
    );
    let stray_err = String::from_utf8_lossy(&stray.stderr);
    assert!(
        stray_err.contains("not a flag"),
        "expected positional rejection message, got: {stray_err}"
    );
    assert!(
        !stray_err.contains("secret-positional-arg"),
        "stderr echoed stray positional argument: {stray_err}"
    );

    // Config and _redirections files renamed after startup remain hidden by inode identity.
    let port = free_port();
    let cfg_path = root.path().join(".http-server.yaml");
    let rules_path = root.path().join("_redirections");
    fs::write(&cfg_path, format!("port: {port}\n")).expect("write .http-server.yaml");
    fs::write(&rules_path, "/old /new temporary\n").expect("write _redirections");
    fs::write(root.path().join("public.txt"), b"ok").expect("write public.txt");

    let log = tempfile::tempfile_in(root.path()).expect("create log file");
    let mut guard = ServerGuard::spawn(
        root.path(),
        &[],
        &[],
        Stdio::from(log.try_clone().expect("clone log")),
        Stdio::from(log.try_clone().expect("clone log")),
    );
    wait_for_server(&mut guard, port, &log);

    fs::rename(&cfg_path, root.path().join("renamed-config.yaml")).expect("rename config");
    fs::rename(&rules_path, root.path().join("renamed-rules.txt")).expect("rename rules");

    let (redir_status, redir_head, _) = send_request_with_head(port, "/old", &[]);
    assert_eq!(redir_status, 302, "startup redirections must remain active");
    assert!(
        redir_head
            .lines()
            .any(|l| l.eq_ignore_ascii_case("location: /new")),
        "expected Location: /new, got:\n{redir_head}"
    );

    let (cfg_status, _) = send_request(port, "/renamed-config.yaml", &[]);
    assert_eq!(cfg_status, 404, "renamed config file must stay hidden");

    let (rules_status, _) = send_request(port, "/renamed-rules.txt", &[]);
    assert_eq!(rules_status, 404, "renamed _redirections must stay hidden");

    let (pub_status, pub_body) = send_request(port, "/public.txt", &[]);
    assert_eq!(pub_status, 200);
    assert_eq!(pub_body, b"ok");

    let (list_status, list_body) = send_request(port, "/?output=json", &[]);
    assert_eq!(list_status, 200);
    let list_str = String::from_utf8_lossy(&list_body);
    assert!(
        list_str.contains("public.txt"),
        "expected public.txt in listing: {list_str}"
    );
    assert!(
        !list_str.contains("renamed-config.yaml"),
        "renamed config leaked into listing: {list_str}"
    );
    assert!(
        !list_str.contains("renamed-rules.txt"),
        "renamed _redirections leaked into listing: {list_str}"
    );

    guard.stop();
}
