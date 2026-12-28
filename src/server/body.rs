use std::io::{self, SeekFrom, Write};
use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::Instant;

use bytes::Bytes;
use flate2::Compression;
use flate2::write::GzEncoder;
use http::{Method, StatusCode, Version};
use http_body::{Body, Frame, SizeHint};
use http_body_util::BodyExt;
use tokio::fs::File;
use tokio::io::{AsyncRead, AsyncSeek, AsyncSeekExt, ReadBuf};

use crate::auth;
use crate::http_util::{ByteRange, multipart_closing_boundary, multipart_part_header};
use crate::server::LogSink;

const FILE_CHUNK_SIZE: usize = 64 * 1024;

pub(crate) fn status_text(status: StatusCode) -> &'static str {
    // Go net/http.StatusText hyphenates 203; the http crate omits the hyphen.
    if status == StatusCode::NON_AUTHORITATIVE_INFORMATION {
        return "Non-Authoritative Information";
    }
    status.canonical_reason().unwrap_or("")
}

pub(crate) enum ResponseBody {
    Empty,
    Bytes(Bytes),
    FileRange(FileRangeBody),
    Multipart(MultipartFileBody),
    Gzip(Box<StreamingGzipBody>),
}

impl ResponseBody {
    pub(crate) fn exact_len(&self) -> Option<u64> {
        match self {
            Self::Empty => Some(0),
            Self::Bytes(bytes) => Some(bytes.len() as u64),
            Self::FileRange(body) => Some(body.remaining),
            Self::Multipart(body) => Some(body.remaining),
            Self::Gzip(_) => None,
        }
    }

    pub(crate) async fn collect_bytes(self) -> io::Result<Bytes> {
        match self {
            Self::Empty => Ok(Bytes::new()),
            Self::Bytes(bytes) => Ok(bytes),
            other => {
                let collected = BodyExt::collect(other).await?;
                Ok(collected.to_bytes())
            }
        }
    }
}

impl Body for ResponseBody {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        match self.get_mut() {
            Self::Empty => Poll::Ready(None),
            Self::Bytes(bytes) => {
                if bytes.is_empty() {
                    Poll::Ready(None)
                } else {
                    Poll::Ready(Some(Ok(Frame::data(std::mem::take(bytes)))))
                }
            }
            Self::FileRange(body) => Pin::new(body).poll_frame(cx),
            Self::Multipart(body) => Pin::new(body).poll_frame(cx),
            Self::Gzip(body) => Pin::new(&mut **body).poll_frame(cx),
        }
    }

    fn is_end_stream(&self) -> bool {
        match self {
            Self::Empty => true,
            Self::Bytes(bytes) => bytes.is_empty(),
            Self::FileRange(body) => body.is_end_stream(),
            Self::Multipart(body) => body.is_end_stream(),
            Self::Gzip(body) => body.is_end_stream(),
        }
    }

    fn size_hint(&self) -> SizeHint {
        match self.exact_len() {
            Some(len) => SizeHint::with_exact(len),
            None => SizeHint::default(),
        }
    }
}

pub(crate) enum GzipOutcome {
    Buffered(Bytes),
    Streaming(Box<StreamingGzipBody>),
}

pub(crate) struct StreamingGzipBody {
    pending: Bytes,
    inner: ResponseBody,
    encoder: Option<GzEncoder<Vec<u8>>>,
    done: bool,
}

impl StreamingGzipBody {
    pub(crate) fn new(inner: ResponseBody) -> Self {
        Self {
            pending: Bytes::new(),
            inner,
            encoder: Some(GzEncoder::new(Vec::new(), Compression::default())),
            done: false,
        }
    }

    fn from_active(inner: ResponseBody, encoder: GzEncoder<Vec<u8>>) -> Self {
        Self {
            pending: Bytes::new(),
            inner,
            encoder: Some(encoder),
            done: false,
        }
    }

    fn from_finished(pending: Bytes) -> Self {
        Self {
            pending,
            inner: ResponseBody::Empty,
            encoder: None,
            done: true,
        }
    }

    pub(crate) async fn buffer_up_to(
        mut inner: ResponseBody,
        max_size: usize,
    ) -> io::Result<GzipOutcome> {
        let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
        match inner {
            ResponseBody::Empty => {}
            ResponseBody::Bytes(mut bytes) => {
                while !bytes.is_empty() {
                    let take = bytes.len().min(FILE_CHUNK_SIZE);
                    let chunk = bytes.split_to(take);
                    encoder.write_all(&chunk)?;
                    if encoder.get_ref().len() > max_size {
                        let remaining = if bytes.is_empty() {
                            ResponseBody::Empty
                        } else {
                            ResponseBody::Bytes(bytes)
                        };
                        return Ok(GzipOutcome::Streaming(Box::new(Self::from_active(
                            remaining, encoder,
                        ))));
                    }
                    if !bytes.is_empty() {
                        tokio::task::yield_now().await;
                    }
                }
            }
            _ => {
                while let Some(frame_res) = inner.frame().await {
                    let frame = frame_res?;
                    if let Some(data) = frame.data_ref()
                        && !data.is_empty()
                    {
                        encoder.write_all(data)?;
                        if encoder.get_ref().len() > max_size {
                            return Ok(GzipOutcome::Streaming(Box::new(Self::from_active(
                                inner, encoder,
                            ))));
                        }
                    }
                }
            }
        }

        let final_bytes = Bytes::from(encoder.finish()?);
        if final_bytes.len() <= max_size {
            Ok(GzipOutcome::Buffered(final_bytes))
        } else {
            Ok(GzipOutcome::Streaming(Box::new(Self::from_finished(
                final_bytes,
            ))))
        }
    }

    #[cfg(test)]
    pub(crate) fn has_active_encoder(&self) -> bool {
        self.encoder.is_some() && !self.done
    }

    #[cfg(test)]
    pub(crate) fn remaining_input_len(&self) -> Option<u64> {
        self.inner.exact_len()
    }
}

impl Body for StreamingGzipBody {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        let this = self.get_mut();
        loop {
            if !this.pending.is_empty() {
                let out = std::mem::take(&mut this.pending);
                return Poll::Ready(Some(Ok(Frame::data(out))));
            }
            if this.done {
                return Poll::Ready(None);
            }
            if let Some(enc) = this.encoder.as_mut()
                && !enc.get_ref().is_empty()
            {
                let out = std::mem::take(enc.get_mut());
                return Poll::Ready(Some(Ok(Frame::data(Bytes::from(out)))));
            }

            match Pin::new(&mut this.inner).poll_frame(cx) {
                Poll::Pending => return Poll::Pending,
                Poll::Ready(Some(Err(err))) => {
                    this.done = true;
                    this.encoder = None;
                    return Poll::Ready(Some(Err(err)));
                }
                Poll::Ready(Some(Ok(frame))) => {
                    if let Some(data) = frame.data_ref()
                        && !data.is_empty()
                        && let Some(enc) = this.encoder.as_mut()
                    {
                        if let Err(err) = enc.write_all(data) {
                            this.done = true;
                            this.encoder = None;
                            return Poll::Ready(Some(Err(err)));
                        }
                        if !enc.get_ref().is_empty() {
                            let out = std::mem::take(enc.get_mut());
                            return Poll::Ready(Some(Ok(Frame::data(Bytes::from(out)))));
                        }
                    }
                }
                Poll::Ready(None) => {
                    this.done = true;
                    let Some(enc) = this.encoder.take() else {
                        return Poll::Ready(None);
                    };
                    match enc.finish() {
                        Ok(final_bytes) if !final_bytes.is_empty() => {
                            return Poll::Ready(Some(Ok(Frame::data(Bytes::from(final_bytes)))));
                        }
                        Ok(_) => return Poll::Ready(None),
                        Err(err) => return Poll::Ready(Some(Err(err))),
                    }
                }
            }
        }
    }

    fn is_end_stream(&self) -> bool {
        self.done && self.pending.is_empty()
    }

    fn size_hint(&self) -> SizeHint {
        SizeHint::default()
    }
}

pub(crate) struct FileRangeBody {
    file: File,
    remaining: u64,
    buf: Vec<u8>,
}

impl FileRangeBody {
    pub(crate) async fn new(mut file: File, start: u64, length: u64) -> io::Result<Self> {
        file.seek(SeekFrom::Start(start)).await?;
        let buf_len = usize::try_from(length)
            .unwrap_or(FILE_CHUNK_SIZE)
            .clamp(1, FILE_CHUNK_SIZE);
        Ok(Self {
            file,
            remaining: length,
            buf: vec![0_u8; buf_len],
        })
    }
}

impl Body for FileRangeBody {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        let this = self.get_mut();
        if this.remaining == 0 {
            return Poll::Ready(None);
        }

        let to_read = usize::try_from(this.remaining)
            .unwrap_or(this.buf.len())
            .min(this.buf.len());
        let mut read_buf = ReadBuf::new(&mut this.buf[..to_read]);
        match Pin::new(&mut this.file).poll_read(cx, &mut read_buf) {
            Poll::Pending => Poll::Pending,
            Poll::Ready(Err(err)) => {
                this.remaining = 0;
                Poll::Ready(Some(Err(err)))
            }
            Poll::Ready(Ok(())) => {
                let filled = read_buf.filled();
                if filled.is_empty() {
                    this.remaining = 0;
                    return Poll::Ready(Some(Err(io::Error::new(
                        io::ErrorKind::UnexpectedEof,
                        "file truncated while streaming",
                    ))));
                }
                this.remaining -= filled.len() as u64;
                Poll::Ready(Some(Ok(Frame::data(Bytes::copy_from_slice(filled)))))
            }
        }
    }

    fn is_end_stream(&self) -> bool {
        self.remaining == 0
    }

    fn size_hint(&self) -> SizeHint {
        SizeHint::with_exact(self.remaining)
    }
}

enum MultipartState {
    Header(Bytes),
    Seek {
        start: u64,
        length: u64,
        started: bool,
    },
    Read {
        remaining: u64,
    },
    Closing(Bytes),
    Done,
}

pub(crate) struct MultipartFileBody {
    file: File,
    ranges: Vec<ByteRange>,
    next_idx: usize,
    content_type: String,
    total_size: i64,
    boundary: String,
    state: MultipartState,
    remaining: u64,
    buf: Vec<u8>,
}

impl MultipartFileBody {
    pub(crate) fn new(
        file: File,
        ranges: Vec<ByteRange>,
        content_type: String,
        total_size: i64,
        boundary: String,
        exact_len: u64,
    ) -> Self {
        let initial = match ranges.first().copied() {
            Some(first) => {
                let header = multipart_part_header(&boundary, &content_type, first, total_size, 0);
                MultipartState::Header(Bytes::from(header))
            }
            None => MultipartState::Closing(Bytes::from(multipart_closing_boundary(&boundary))),
        };
        Self {
            file,
            ranges,
            next_idx: 0,
            content_type,
            total_size,
            boundary,
            state: initial,
            remaining: exact_len,
            buf: vec![0_u8; FILE_CHUNK_SIZE],
        }
    }
}

impl Body for MultipartFileBody {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        let this = self.get_mut();
        loop {
            match &mut this.state {
                MultipartState::Header(bytes) => {
                    let data = std::mem::take(bytes);
                    let range = this.ranges[this.next_idx];
                    this.state = MultipartState::Seek {
                        start: range.start as u64,
                        length: range.length as u64,
                        started: false,
                    };
                    if !data.is_empty() {
                        this.remaining = this.remaining.saturating_sub(data.len() as u64);
                        return Poll::Ready(Some(Ok(Frame::data(data))));
                    }
                }
                MultipartState::Seek {
                    start,
                    length,
                    started,
                } => {
                    if !*started {
                        if let Err(err) =
                            Pin::new(&mut this.file).start_seek(SeekFrom::Start(*start))
                        {
                            this.state = MultipartState::Done;
                            this.remaining = 0;
                            return Poll::Ready(Some(Err(err)));
                        }
                        *started = true;
                    }
                    match Pin::new(&mut this.file).poll_complete(cx) {
                        Poll::Pending => return Poll::Pending,
                        Poll::Ready(Err(err)) => {
                            this.state = MultipartState::Done;
                            this.remaining = 0;
                            return Poll::Ready(Some(Err(err)));
                        }
                        Poll::Ready(Ok(_)) => {
                            let len = *length;
                            this.state = MultipartState::Read { remaining: len };
                        }
                    }
                }
                MultipartState::Read { remaining } => {
                    if *remaining == 0 {
                        this.next_idx += 1;
                        if let Some(&next_range) = this.ranges.get(this.next_idx) {
                            let header = multipart_part_header(
                                &this.boundary,
                                &this.content_type,
                                next_range,
                                this.total_size,
                                this.next_idx,
                            );
                            this.state = MultipartState::Header(Bytes::from(header));
                        } else {
                            let closing = multipart_closing_boundary(&this.boundary);
                            this.state = MultipartState::Closing(Bytes::from(closing));
                        }
                        continue;
                    }

                    let to_read = usize::try_from(*remaining)
                        .unwrap_or(this.buf.len())
                        .min(this.buf.len());
                    let mut read_buf = ReadBuf::new(&mut this.buf[..to_read]);
                    match Pin::new(&mut this.file).poll_read(cx, &mut read_buf) {
                        Poll::Pending => return Poll::Pending,
                        Poll::Ready(Err(err)) => {
                            this.state = MultipartState::Done;
                            this.remaining = 0;
                            return Poll::Ready(Some(Err(err)));
                        }
                        Poll::Ready(Ok(())) => {
                            let filled = read_buf.filled();
                            if filled.is_empty() {
                                this.state = MultipartState::Done;
                                this.remaining = 0;
                                return Poll::Ready(Some(Err(io::Error::new(
                                    io::ErrorKind::UnexpectedEof,
                                    "file truncated while streaming multipart range",
                                ))));
                            }
                            let n = filled.len() as u64;
                            *remaining -= n;
                            this.remaining = this.remaining.saturating_sub(n);
                            return Poll::Ready(Some(Ok(Frame::data(Bytes::copy_from_slice(
                                filled,
                            )))));
                        }
                    }
                }
                MultipartState::Closing(bytes) => {
                    let data = std::mem::take(bytes);
                    this.state = MultipartState::Done;
                    if !data.is_empty() {
                        this.remaining = this.remaining.saturating_sub(data.len() as u64);
                        return Poll::Ready(Some(Ok(Frame::data(data))));
                    }
                }
                MultipartState::Done => return Poll::Ready(None),
            }
        }
    }

    fn is_end_stream(&self) -> bool {
        matches!(self.state, MultipartState::Done)
    }

    fn size_hint(&self) -> SizeHint {
        SizeHint::with_exact(self.remaining)
    }
}

pub(crate) struct AccessLogMeta {
    pub(crate) method: Method,
    pub(crate) url: String,
    pub(crate) version: Version,
    pub(crate) status: StatusCode,
    pub(crate) start: Instant,
    pub(crate) logger: Arc<dyn LogSink>,
}

impl AccessLogMeta {
    fn emit(&self, bytes_written: u64) {
        let code = self.status.as_u16();
        let text = status_text(self.status);
        let duration = self.start.elapsed();
        self.logger.log(&auth::sanitize_log_text(&format!(
            "{} \"{}\" -- {:?} {code} {text} (served in {duration:?}; {bytes_written} bytes)",
            self.method, self.url, self.version
        )));
    }
}

pub(crate) struct LoggedBody {
    inner: ResponseBody,
    bytes_written: u64,
    meta: Option<AccessLogMeta>,
}

impl LoggedBody {
    pub(crate) fn new(inner: ResponseBody, meta: AccessLogMeta) -> Self {
        let mut body = Self {
            inner,
            bytes_written: 0,
            meta: Some(meta),
        };
        if body.inner.is_end_stream() {
            body.flush_log();
        }
        body
    }

    fn flush_log(&mut self) {
        if let Some(meta) = self.meta.take() {
            meta.emit(self.bytes_written);
        }
    }
}

impl Body for LoggedBody {
    type Data = Bytes;
    type Error = io::Error;

    fn poll_frame(
        self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<Option<Result<Frame<Self::Data>, Self::Error>>> {
        let this = self.get_mut();
        match Pin::new(&mut this.inner).poll_frame(cx) {
            Poll::Pending => Poll::Pending,
            Poll::Ready(Some(Ok(frame))) => {
                if let Some(data) = frame.data_ref() {
                    this.bytes_written += data.len() as u64;
                }
                if this.inner.is_end_stream() {
                    this.flush_log();
                }
                Poll::Ready(Some(Ok(frame)))
            }
            Poll::Ready(other) => {
                this.flush_log();
                Poll::Ready(other)
            }
        }
    }

    fn is_end_stream(&self) -> bool {
        self.inner.is_end_stream()
    }

    fn size_hint(&self) -> SizeHint {
        self.inner.size_hint()
    }
}

impl Drop for LoggedBody {
    fn drop(&mut self) {
        self.flush_log();
    }
}
