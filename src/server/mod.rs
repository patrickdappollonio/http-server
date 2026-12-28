//! Async HTTP/1.1 and HTTP/2 server, middleware pipeline, logger, and graceful shutdown.

mod body;
mod handlers;
mod middleware;

use std::convert::Infallible;
use std::fs;
use std::future::Future;
use std::io::{self, Write};
use std::net::{Ipv4Addr, Ipv6Addr, SocketAddr, SocketAddrV4, SocketAddrV6};
use std::path::{Path, PathBuf};
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::mpsc::{self, RecvTimeoutError, SyncSender, TrySendError};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use std::thread::{self, JoinHandle};
use std::time::{Duration, Instant};

use chrono::Local;
use hyper::service::service_fn;
use hyper_util::rt::{TokioExecutor, TokioIo, TokioTimer};
use hyper_util::server::conn::auto;
use socket2::{Domain, Protocol, Socket, Type};
use thiserror::Error;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::watch;
use tokio::task::JoinSet;

use crate::auth;
use crate::common;
use crate::config::Config;
use crate::http_util::FileFilter;
use crate::markdown;
use crate::redirects::{LoadedRedirects, RedirectEngine, RedirectError};

/// Default graceful shutdown drain timeout matching Go's 5-minute window.
pub const DEFAULT_DRAIN_TIMEOUT: Duration = Duration::from_secs(5 * 60);

const DEFAULT_LOG_CHANNEL_CAPACITY: usize = 4096;
const DEFAULT_LOG_FINISH_TIMEOUT: Duration = Duration::from_secs(2);
const LOG_WRITE_WARN_INTERVAL: Duration = Duration::from_secs(5);
const DEFAULT_HEADER_READ_TIMEOUT: Duration = Duration::from_secs(10);
const DEFAULT_IDLE_TIMEOUT: Duration = Duration::from_secs(11 * 60);
const LISTEN_BACKLOG: i32 = 1024;
const REDIRECTIONS_FILENAME: &str = "_redirections";
const SPECIAL_PATH: &str = "_";
const ACCEPT_BACKOFF_INITIAL: Duration = Duration::from_millis(5);
const ACCEPT_BACKOFF_MAX: Duration = Duration::from_secs(1);
const ACCEPT_WARN_INTERVAL: Duration = Duration::from_secs(1);

/// Destination for server log lines without trailing newlines.
pub trait LogSink: Send + Sync + 'static {
    /// Writes a single log line.
    fn log(&self, line: &str);
}

struct LogWorker {
    handle: JoinHandle<()>,
    done_rx: mpsc::Receiver<()>,
}

struct DoneNotifier(mpsc::Sender<()>);

impl Drop for DoneNotifier {
    fn drop(&mut self) {
        let _ = self.0.send(());
    }
}

struct WriteErrorLimiter {
    interval: Duration,
    last_warn: Option<Instant>,
    suppressed: u64,
}

impl WriteErrorLimiter {
    fn new(interval: Duration) -> Self {
        Self {
            interval,
            last_warn: None,
            suppressed: 0,
        }
    }

    fn record(&mut self, now: Instant) -> Option<u64> {
        let should_warn = self
            .last_warn
            .is_none_or(|prev| now.saturating_duration_since(prev) >= self.interval);
        if should_warn {
            self.last_warn = Some(now);
            Some(std::mem::take(&mut self.suppressed))
        } else {
            self.suppressed = self.suppressed.saturating_add(1);
            None
        }
    }
}

fn report_write_error<E: Write>(
    err_writer: &mut E,
    limiter: &mut WriteErrorLimiter,
    err: &io::Error,
) {
    if let Some(suppressed) = limiter.record(Instant::now()) {
        let detail = auth::sanitize_log_text(&err.to_string());
        let _ = if suppressed == 0 {
            writeln!(err_writer, "[WARNING] >>> log write failed: {detail}")
        } else {
            writeln!(
                err_writer,
                "[WARNING] >>> log write failed: {detail} ({suppressed} similar errors suppressed)"
            )
        };
    }
}

/// Bounded non-blocking logger that prefixes lines with `YYYY/MM/DD HH:MM:SS `.
pub struct AsyncStdoutLogger {
    tx: Mutex<Option<SyncSender<String>>>,
    dropped: Arc<AtomicU64>,
    worker: Mutex<Option<LogWorker>>,
}

impl AsyncStdoutLogger {
    /// Creates a logger writing to stdout with default bounded capacity.
    #[must_use]
    pub fn new() -> Self {
        Self::with_capacity(DEFAULT_LOG_CHANNEL_CAPACITY)
    }

    /// Creates a logger writing to stdout with the given channel capacity.
    #[must_use]
    pub fn with_capacity(capacity: usize) -> Self {
        Self::spawn_with_writers(io::stdout(), io::stderr(), capacity)
    }

    #[cfg(test)]
    pub(crate) fn with_writer<W: Write + Send + 'static>(writer: W, capacity: usize) -> Self {
        Self::spawn_with_writers(writer, io::sink(), capacity)
    }

    #[cfg(test)]
    pub(crate) fn with_writers<W, E>(writer: W, err_writer: E, capacity: usize) -> Self
    where
        W: Write + Send + 'static,
        E: Write + Send + 'static,
    {
        Self::spawn_with_writers(writer, err_writer, capacity)
    }

    fn spawn_with_writers<W, E>(mut writer: W, mut err_writer: E, capacity: usize) -> Self
    where
        W: Write + Send + 'static,
        E: Write + Send + 'static,
    {
        let (tx, rx) = mpsc::sync_channel::<String>(capacity.max(1));
        let (done_tx, done_rx) = mpsc::channel::<()>();
        let dropped = Arc::new(AtomicU64::new(0));
        let worker_dropped = dropped.clone();
        let handle = thread::Builder::new()
            .name("http-server-log".to_owned())
            .spawn(move || {
                let _done = DoneNotifier(done_tx);
                let mut err_limiter = WriteErrorLimiter::new(LOG_WRITE_WARN_INTERVAL);
                while let Ok(msg) = rx.recv() {
                    if let Err(err) = write_dropped_warning(&mut writer, &worker_dropped) {
                        report_write_error(&mut err_writer, &mut err_limiter, &err);
                    }
                    if let Err(err) = write_timestamped_lines(&mut writer, &msg) {
                        report_write_error(&mut err_writer, &mut err_limiter, &err);
                    }
                    while let Ok(next) = rx.try_recv() {
                        if let Err(err) = write_dropped_warning(&mut writer, &worker_dropped) {
                            report_write_error(&mut err_writer, &mut err_limiter, &err);
                        }
                        if let Err(err) = write_timestamped_lines(&mut writer, &next) {
                            report_write_error(&mut err_writer, &mut err_limiter, &err);
                        }
                    }
                    if let Err(err) = writer.flush() {
                        report_write_error(&mut err_writer, &mut err_limiter, &err);
                    }
                }
                if let Err(err) = write_dropped_warning(&mut writer, &worker_dropped) {
                    report_write_error(&mut err_writer, &mut err_limiter, &err);
                }
                if let Err(err) = writer.flush() {
                    report_write_error(&mut err_writer, &mut err_limiter, &err);
                }
            })
            .expect("spawn log writer thread");

        Self {
            tx: Mutex::new(Some(tx)),
            dropped,
            worker: Mutex::new(Some(LogWorker { handle, done_rx })),
        }
    }

    /// Closes the channel and waits up to 2 seconds for the writer thread to drain queued lines.
    pub fn finish(&self) {
        if !self.finish_with_timeout(DEFAULT_LOG_FINISH_TIMEOUT) {
            let _ = writeln!(
                io::stderr(),
                "[WARNING] >>> log writer did not finish within {DEFAULT_LOG_FINISH_TIMEOUT:?}; continuing shutdown"
            );
        }
    }

    pub(crate) fn finish_with_timeout(&self, timeout: Duration) -> bool {
        let _ = self.tx.lock().expect("logger tx lock poisoned").take();
        let Some(worker) = self
            .worker
            .lock()
            .expect("logger worker lock poisoned")
            .take()
        else {
            return true;
        };
        match worker.done_rx.recv_timeout(timeout) {
            Ok(()) | Err(RecvTimeoutError::Disconnected) => {
                let _ = worker.handle.join();
                true
            }
            // Detach the handle so a permanently blocked stdout never hangs process exit.
            Err(RecvTimeoutError::Timeout) => false,
        }
    }
}

impl Default for AsyncStdoutLogger {
    fn default() -> Self {
        Self::new()
    }
}

impl LogSink for AsyncStdoutLogger {
    fn log(&self, line: &str) {
        let guard = self.tx.lock().expect("logger tx lock poisoned");
        let Some(tx) = guard.as_ref() else {
            return;
        };
        if let Err(TrySendError::Full(_)) = tx.try_send(line.to_owned()) {
            self.dropped.fetch_add(1, Ordering::Relaxed);
        }
    }
}

impl Drop for AsyncStdoutLogger {
    fn drop(&mut self) {
        if let Ok(mut tx) = self.tx.lock() {
            let _ = tx.take();
        }
    }
}

fn write_dropped_warning<W: Write>(writer: &mut W, dropped: &AtomicU64) -> io::Result<()> {
    let count = dropped.swap(0, Ordering::Relaxed);
    if count > 0 {
        let warning = format!("[WARNING] >>> dropped {count} log entries due to backpressure");
        write_timestamped_lines(writer, &warning)?;
    }
    Ok(())
}

fn write_timestamped_lines<W: Write>(writer: &mut W, message: &str) -> io::Result<()> {
    let ts = Local::now().format("%Y/%m/%d %H:%M:%S ");
    let trimmed = message
        .strip_suffix("\r\n")
        .or_else(|| message.strip_suffix('\n'))
        .unwrap_or(message);
    for line in trimmed.split('\n') {
        let clean = auth::sanitize_log_text(line);
        writeln!(writer, "{ts}{clean}")?;
    }
    Ok(())
}

struct IdleTimeoutIo<T> {
    inner: T,
    timeout: Duration,
    deadline: Pin<Box<tokio::time::Sleep>>,
}

impl<T> IdleTimeoutIo<T> {
    fn new(inner: T, timeout: Duration) -> Self {
        Self {
            inner,
            timeout,
            deadline: Box::pin(tokio::time::sleep(timeout)),
        }
    }

    fn reset_deadline(&mut self) {
        self.deadline
            .as_mut()
            .reset(tokio::time::Instant::now() + self.timeout);
    }

    fn poll_expired(&mut self, cx: &mut Context<'_>) -> bool {
        self.deadline.as_mut().poll(cx).is_ready()
    }
}

impl<T: AsyncRead + Unpin> AsyncRead for IdleTimeoutIo<T> {
    fn poll_read(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<io::Result<()>> {
        let this = self.get_mut();
        let before = buf.filled().len();
        match Pin::new(&mut this.inner).poll_read(cx, buf) {
            Poll::Ready(Ok(())) => {
                if buf.filled().len() > before {
                    this.reset_deadline();
                }
                Poll::Ready(Ok(()))
            }
            Poll::Ready(Err(err)) => Poll::Ready(Err(err)),
            Poll::Pending => {
                if this.poll_expired(cx) {
                    Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "connection idle timeout",
                    )))
                } else {
                    Poll::Pending
                }
            }
        }
    }
}

impl<T: AsyncWrite + Unpin> AsyncWrite for IdleTimeoutIo<T> {
    fn poll_write(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<io::Result<usize>> {
        let this = self.get_mut();
        match Pin::new(&mut this.inner).poll_write(cx, buf) {
            Poll::Ready(Ok(n)) => {
                if n > 0 {
                    this.reset_deadline();
                }
                Poll::Ready(Ok(n))
            }
            Poll::Ready(Err(err)) => Poll::Ready(Err(err)),
            Poll::Pending => {
                if this.poll_expired(cx) {
                    Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "connection idle timeout",
                    )))
                } else {
                    Poll::Pending
                }
            }
        }
    }

    fn poll_flush(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        let this = self.get_mut();
        match Pin::new(&mut this.inner).poll_flush(cx) {
            Poll::Pending => {
                if this.poll_expired(cx) {
                    Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "connection idle timeout",
                    )))
                } else {
                    Poll::Pending
                }
            }
            other => other,
        }
    }

    fn poll_shutdown(self: Pin<&mut Self>, cx: &mut Context<'_>) -> Poll<io::Result<()>> {
        Pin::new(&mut self.get_mut().inner).poll_shutdown(cx)
    }

    fn is_write_vectored(&self) -> bool {
        self.inner.is_write_vectored()
    }

    fn poll_write_vectored(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        bufs: &[io::IoSlice<'_>],
    ) -> Poll<io::Result<usize>> {
        let this = self.get_mut();
        match Pin::new(&mut this.inner).poll_write_vectored(cx, bufs) {
            Poll::Ready(Ok(n)) => {
                if n > 0 {
                    this.reset_deadline();
                }
                Poll::Ready(Ok(n))
            }
            Poll::Ready(Err(err)) => Poll::Ready(Err(err)),
            Poll::Pending => {
                if this.poll_expired(cx) {
                    Poll::Ready(Err(io::Error::new(
                        io::ErrorKind::TimedOut,
                        "connection idle timeout",
                    )))
                } else {
                    Poll::Pending
                }
            }
        }
    }
}

/// Error returned while binding or shutting down [`Server`].
#[derive(Debug, Error)]
pub enum ServerError {
    /// Underlying socket or I/O failure.
    #[error("server i/o error: {0}")]
    Io(#[from] io::Error),
    /// Graceful shutdown exceeded the configured drain timeout.
    #[error("graceful shutdown timed out after {0:?}")]
    ShutdownTimeout(Duration),
}

pub(crate) struct ServerInner {
    pub(crate) config: Config,
    pub(crate) root_path: PathBuf,
    pub(crate) path_prefix: String,
    pub(crate) path_prefix_no_slash: String,
    pub(crate) health_path: String,
    pub(crate) assets_url_prefix: String,
    pub(crate) assets_url_prefix_slash: String,
    pub(crate) mermaid_asset_url: String,
    pub(crate) banner_html: String,
    pub(crate) file_filter: FileFilter,
    pub(crate) redirects: Option<RedirectEngine>,
    pub(crate) redirects_reserve_token_param: bool,
    pub(crate) _redirects_file: Option<Arc<fs::File>>,
    pub(crate) redirects_path: Option<String>,
    pub(crate) logger: Arc<dyn LogSink>,
}

/// Configured HTTP server handle that shares state cheaply via [`Clone`].
#[derive(Clone)]
pub struct Server {
    pub(crate) inner: Arc<ServerInner>,
}

impl Server {
    /// Builds a server from validated configuration, optional redirects, and a log sink.
    #[must_use]
    pub fn new(
        config: Config,
        redirects: Option<RedirectEngine>,
        logger: Arc<dyn LogSink>,
    ) -> Self {
        Self::build_server(config, redirects, None, None, logger)
    }

    /// Builds a server while retaining the loaded redirects file handle and hiding its identity.
    #[must_use]
    pub fn with_loaded_redirects(
        config: Config,
        redirects: Option<LoadedRedirects>,
        logger: Arc<dyn LogSink>,
    ) -> Self {
        match redirects {
            Some(loaded) => {
                #[cfg(unix)]
                let identity = Some((loaded.identity.dev, loaded.identity.ino));
                #[cfg(not(unix))]
                let identity = None;
                Self::build_server(
                    config,
                    Some(loaded.engine),
                    Some(Arc::new(loaded.file)),
                    identity,
                    logger,
                )
            }
            None => Self::build_server(config, None, None, None, logger),
        }
    }

    fn build_server(
        mut config: Config,
        mut redirects: Option<RedirectEngine>,
        redirects_file: Option<Arc<fs::File>>,
        redirects_identity: Option<(u64, u64)>,
        logger: Arc<dyn LogSink>,
    ) -> Self {
        if config.path_prefix.is_empty() {
            config.path_prefix = "/".to_owned();
        }
        if !config.custom_css.is_empty() {
            push_unique(
                &mut config.skip_force_download_files,
                config.custom_css.clone(),
            );
            if let Ok(canon) = fs::canonicalize(&config.custom_css) {
                push_unique(
                    &mut config.skip_force_download_files,
                    canon.to_string_lossy().into_owned(),
                );
            }
        }

        let mut hidden_identities = Vec::new();
        if let Some(id) = config.loaded_config_identity {
            hidden_identities.push(id);
        } else {
            #[cfg(unix)]
            if let Some(ref handle) = config.loaded_config_handle
                && let Ok(meta) = handle.0.metadata()
            {
                use std::os::unix::fs::MetadataExt;
                hidden_identities.push((meta.dev(), meta.ino()));
            }
        }
        if let Some(id) = redirects_identity {
            hidden_identities.push(id);
        }

        let path_prefix = config.path_prefix.clone();
        let path_prefix_no_slash = path_prefix.trim_end_matches('/').to_owned();
        let cache_buster = if config.disable_cache_buster {
            ""
        } else {
            config.version.as_str()
        };
        let assets_base =
            common::posix_path_join([path_prefix.as_str(), SPECIAL_PATH, cache_buster]);
        let assets_url_prefix = common::posix_path_join([assets_base.as_str(), "assets"]);
        let assets_url_prefix_slash = format!("{assets_url_prefix}/");
        let mermaid_asset_url =
            common::posix_path_join([assets_url_prefix.as_str(), "mermaid-11.17.2.min.js"]);
        let health_path = common::posix_path_join([path_prefix.as_str(), SPECIAL_PATH, "health"]);
        let banner_html = markdown::render_banner_markdown(&config.banner_markdown);
        let file_filter = FileFilter::new()
            .with_config_prefix(config.config_file_prefix.clone())
            .with_hidden_identities(hidden_identities);
        let root_path = PathBuf::from(&config.path);
        let mut redirects_reserve_token_param = false;
        if !config.jwt_signing_key.is_empty()
            && let Some(engine) = redirects.as_mut()
            && let Err(err) = engine.keep_token_on_site()
        {
            logger.log(&format!(
                "[WARNING] >>> {}",
                auth::sanitize_log_text(&format!(
                    "disabling token-capturing redirect rules because JWT auth is enabled: {err}"
                ))
            ));
            redirects_reserve_token_param = true;
        }
        let redirects_path = redirects
            .as_ref()
            .map(|_| format_redirects_path(&config.path));

        Self {
            inner: Arc::new(ServerInner {
                config,
                root_path,
                path_prefix,
                path_prefix_no_slash,
                health_path,
                assets_url_prefix,
                assets_url_prefix_slash,
                mermaid_asset_url,
                banner_html,
                file_filter,
                redirects,
                redirects_reserve_token_param,
                _redirects_file: redirects_file,
                redirects_path,
                logger,
            }),
        }
    }

    pub(crate) fn jwt_enabled(&self) -> bool {
        !self.inner.config.jwt_signing_key.is_empty()
    }

    pub(crate) fn log_warning(&self, message: impl AsRef<str>) {
        self.inner.logger.log(&format!(
            "[WARNING] >>> {}",
            auth::sanitize_log_text(message.as_ref())
        ));
    }

    /// Logs the configured startup banner and non-fatal warnings.
    pub fn print_startup(&self) {
        let count = self.inner.redirects.as_ref().map_or(0, RedirectEngine::len);
        for line in self
            .inner
            .config
            .format_startup(self.inner.redirects_path.as_deref(), count)
        {
            self.inner.logger.log(&line);
        }
    }

    /// Binds a dual-stack TCP listener (falling back to IPv4 if IPv6 is unavailable).
    ///
    /// # Errors
    ///
    /// Returns [`ServerError::Io`] if the port is invalid or binding fails.
    pub async fn bind(&self) -> Result<(TcpListener, SocketAddr), ServerError> {
        let port = u16::try_from(self.inner.config.port).map_err(|_| {
            io::Error::new(
                io::ErrorKind::InvalidInput,
                format!("invalid TCP port: {}", self.inner.config.port),
            )
        })?;
        let listener = bind_dual_stack(port)?;
        let addr = listener.local_addr()?;
        Ok((listener, addr))
    }

    /// Serves requests on `listener` until `shutdown` resolves, then drains active connections.
    ///
    /// # Errors
    ///
    /// Returns [`ServerError::ShutdownTimeout`] if active connections exceed `drain_timeout`.
    pub async fn serve_with_shutdown<F>(
        &self,
        listener: TcpListener,
        shutdown: F,
        drain_timeout: Duration,
    ) -> Result<(), ServerError>
    where
        F: Future<Output = ()>,
    {
        self.serve_with_shutdown_and_timeouts(
            listener,
            shutdown,
            drain_timeout,
            DEFAULT_HEADER_READ_TIMEOUT,
            DEFAULT_IDLE_TIMEOUT,
        )
        .await
    }

    pub(crate) async fn serve_with_shutdown_and_timeouts<F>(
        &self,
        listener: TcpListener,
        shutdown: F,
        drain_timeout: Duration,
        header_read_timeout: Duration,
        idle_timeout: Duration,
    ) -> Result<(), ServerError>
    where
        F: Future<Output = ()>,
    {
        self.inner.logger.log("Starting server...");

        let (shutdown_tx, shutdown_rx) = watch::channel(false);
        let mut tasks = JoinSet::new();
        let mut shutdown_fut = std::pin::pin!(shutdown);
        let mut accept_backoff = AcceptBackoff::new();

        loop {
            tokio::select! {
                biased;
                () = &mut shutdown_fut => {
                    self.inner
                        .logger
                        .log("Requesting server to stop. Please wait...");
                    let _ = shutdown_tx.send(true);
                    break;
                }
                accept_res = listener.accept() => {
                    match accept_res {
                        Ok((stream, _peer)) => {
                            accept_backoff.reset();
                            configure_accepted_stream(&stream);
                            let server = self.clone();
                            let mut rx = shutdown_rx.clone();
                            tasks.spawn(async move {
                                let io = TokioIo::new(IdleTimeoutIo::new(stream, idle_timeout));
                                let svc_server = server.clone();
                                let svc = service_fn(move |req| {
                                    let server = svc_server.clone();
                                    async move {
                                        Ok::<_, Infallible>(server.handle_request(req).await)
                                    }
                                });
                                let mut builder = auto::Builder::new(TokioExecutor::new());
                                builder
                                    .http1()
                                    .keep_alive(true)
                                    .timer(TokioTimer::new())
                                    .header_read_timeout(header_read_timeout);
                                builder.http2().timer(TokioTimer::new());
                                let conn = builder.serve_connection(io, svc);
                                tokio::pin!(conn);
                                tokio::select! {
                                    res = &mut conn => {
                                        if let Err(err) = res {
                                            server.log_warning(format!(
                                                "connection error: {}",
                                                format_error_with_source(err.as_ref())
                                            ));
                                        }
                                    }
                                    _ = rx.changed() => {
                                        conn.as_mut().graceful_shutdown();
                                        if let Err(err) = conn.await {
                                            server.log_warning(format!(
                                                "connection error during shutdown: {}",
                                                format_error_with_source(err.as_ref())
                                            ));
                                        }
                                    }
                                }
                            });
                        }
                        Err(err) => {
                            let (wait, warn) = accept_backoff.on_error(Instant::now());
                            if let Some(suppressed) = warn {
                                if suppressed == 0 {
                                    self.inner.logger.log(&format!(
                                        "[WARNING] >>> accept error: {err}; retrying in {wait:?}"
                                    ));
                                } else {
                                    self.inner.logger.log(&format!(
                                        "[WARNING] >>> accept error: {err} ({suppressed} similar errors suppressed); retrying in {wait:?}"
                                    ));
                                }
                            }
                            let mut timer = std::pin::pin!(tokio::time::sleep(wait));
                            let mut shutting_down = false;
                            loop {
                                tokio::select! {
                                    biased;
                                    () = &mut shutdown_fut => {
                                        self.inner
                                            .logger
                                            .log("Requesting server to stop. Please wait...");
                                        let _ = shutdown_tx.send(true);
                                        shutting_down = true;
                                        break;
                                    }
                                    () = &mut timer => break,
                                    Some(_) = tasks.join_next(), if !tasks.is_empty() => {}
                                }
                            }
                            if shutting_down {
                                break;
                            }
                        }
                    }
                }
                Some(_) = tasks.join_next(), if !tasks.is_empty() => {}
            }
        }

        drop(listener);
        let drained = tokio::time::timeout(drain_timeout, async {
            while tasks.join_next().await.is_some() {}
        })
        .await;
        if drained.is_err() {
            tasks.abort_all();
            return Err(ServerError::ShutdownTimeout(drain_timeout));
        }

        self.inner.logger.log("Server closed. Bye!");
        Ok(())
    }

    /// Binds the configured port and serves until `SIGINT` or `SIGTERM`.
    ///
    /// # Errors
    ///
    /// Returns [`ServerError`] if binding fails or graceful shutdown times out.
    pub async fn listen_and_serve(&self) -> Result<(), ServerError> {
        let (listener, _) = self.bind().await?;
        self.serve_with_shutdown(listener, shutdown_signal(), DEFAULT_DRAIN_TIMEOUT)
            .await
    }
}

fn configure_accepted_stream(stream: &TcpStream) {
    let _ = stream.set_nodelay(true);
}

fn format_error_with_source(err: &dyn std::error::Error) -> String {
    let mut msg = err.to_string();
    let mut source = err.source();
    while let Some(cause) = source {
        msg.push_str(": ");
        msg.push_str(&cause.to_string());
        source = cause.source();
    }
    msg
}

fn push_unique(list: &mut Vec<String>, value: String) {
    if !list.iter().any(|existing| existing == &value) {
        list.push(value);
    }
}

fn format_redirects_path(base: &str) -> String {
    common::posix_path_join([base, REDIRECTIONS_FILENAME])
}

struct AcceptBackoff {
    delay: Duration,
    last_warn: Option<Instant>,
    suppressed: u64,
}

impl AcceptBackoff {
    fn new() -> Self {
        Self {
            delay: ACCEPT_BACKOFF_INITIAL,
            last_warn: None,
            suppressed: 0,
        }
    }

    fn reset(&mut self) {
        self.delay = ACCEPT_BACKOFF_INITIAL;
        self.suppressed = 0;
    }

    fn on_error(&mut self, now: Instant) -> (Duration, Option<u64>) {
        let wait = self.delay;
        self.delay = self.delay.saturating_mul(2).min(ACCEPT_BACKOFF_MAX);
        let should_warn = self
            .last_warn
            .is_none_or(|prev| now.saturating_duration_since(prev) >= ACCEPT_WARN_INTERVAL);
        if should_warn {
            self.last_warn = Some(now);
            let suppressed = std::mem::take(&mut self.suppressed);
            (wait, Some(suppressed))
        } else {
            self.suppressed = self.suppressed.saturating_add(1);
            (wait, None)
        }
    }
}

fn should_fallback_to_ipv4(err: &io::Error) -> bool {
    if matches!(
        err.kind(),
        io::ErrorKind::Unsupported | io::ErrorKind::AddrNotAvailable
    ) {
        return true;
    }
    #[cfg(unix)]
    {
        matches!(
            err.raw_os_error(),
            Some(libc::EAFNOSUPPORT | libc::EPROTONOSUPPORT | libc::EADDRNOTAVAIL | libc::EINVAL)
        )
    }
    #[cfg(not(unix))]
    {
        false
    }
}

fn try_bind_ipv6_dual_stack(port: u16) -> io::Result<TcpListener> {
    let socket = Socket::new(Domain::IPV6, Type::STREAM, Some(Protocol::TCP))?;
    socket.set_reuse_address(true)?;
    socket.set_only_v6(false)?;
    socket.set_nonblocking(true)?;
    let addr = SocketAddrV6::new(Ipv6Addr::UNSPECIFIED, port, 0, 0);
    socket.bind(&addr.into())?;
    socket.listen(LISTEN_BACKLOG)?;
    TcpListener::from_std(std::net::TcpListener::from(socket))
}

fn bind_ipv4(port: u16) -> io::Result<TcpListener> {
    let socket = Socket::new(Domain::IPV4, Type::STREAM, Some(Protocol::TCP))?;
    socket.set_reuse_address(true)?;
    socket.set_nonblocking(true)?;
    let addr = SocketAddrV4::new(Ipv4Addr::UNSPECIFIED, port);
    socket.bind(&addr.into())?;
    socket.listen(LISTEN_BACKLOG)?;
    TcpListener::from_std(std::net::TcpListener::from(socket))
}

fn bind_dual_stack(port: u16) -> io::Result<TcpListener> {
    match try_bind_ipv6_dual_stack(port) {
        Ok(listener) => Ok(listener),
        Err(err) if should_fallback_to_ipv4(&err) => bind_ipv4(port),
        Err(err) => Err(err),
    }
}

async fn shutdown_signal() {
    #[cfg(unix)]
    {
        let mut term =
            tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()).ok();
        tokio::select! {
            _ = tokio::signal::ctrl_c() => {}
            _ = async {
                if let Some(sig) = term.as_mut() {
                    let _ = sig.recv().await;
                } else {
                    std::future::pending::<()>().await;
                }
            } => {}
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}

/// Loads `_redirections` from `config.path` when redirects are enabled and the file exists,
/// retaining the opened handle and enforcing same-site token rules when JWT auth is enabled.
///
/// # Errors
///
/// Returns [`RedirectError`] if the file exists but cannot be read, parsed, or violates
/// JWT token redirect constraints.
pub fn load_redirects_if_enabled(
    config: &Config,
) -> Result<Option<(LoadedRedirects, String)>, RedirectError> {
    if config.disable_redirects {
        return Ok(None);
    }
    let path = Path::new(&config.path).join(REDIRECTIONS_FILENAME);
    match RedirectEngine::from_file_with_handle(&path) {
        Ok(mut loaded) => {
            if !config.jwt_signing_key.is_empty() {
                loaded.engine.keep_token_on_site()?;
            }
            Ok(Some((loaded, format_redirects_path(&config.path))))
        }
        Err(RedirectError::IoError(err)) if err.kind() == io::ErrorKind::NotFound => Ok(None),
        Err(err) => Err(err),
    }
}

#[cfg(test)]
mod tests;
