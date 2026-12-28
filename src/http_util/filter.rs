use std::collections::VecDeque;
use std::fs;
use std::io;
use std::path::{Component, Path, PathBuf};

use thiserror::Error;

/// Default prefix used to hide configuration files from HTTP serving.
pub const DEFAULT_CONFIG_FILE_PREFIX: &str = ".http-server";

const DEFAULT_FORBIDDEN_MATCHES: &[&str] = &["_redirects", "_redirections"];
const MAX_SYMLINK_DEPTH: usize = 40;

/// Rules identifying files and directory segments hidden from HTTP serving.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct FileFilter {
    config_file_prefix: String,
    forbidden_prefixes: Vec<String>,
    forbidden_suffixes: Vec<String>,
    forbidden_matches: Vec<String>,
    hidden_identities: Vec<(u64, u64)>,
}

impl Default for FileFilter {
    fn default() -> Self {
        Self {
            config_file_prefix: DEFAULT_CONFIG_FILE_PREFIX.to_owned(),
            forbidden_prefixes: Vec::new(),
            forbidden_suffixes: Vec::new(),
            forbidden_matches: Vec::new(),
            hidden_identities: Vec::new(),
        }
    }
}

impl FileFilter {
    /// Creates a filter hiding `DEFAULT_CONFIG_FILE_PREFIX`, `_redirects`, and `_redirections`.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Replaces the configuration file prefix (an empty string disables prefix hiding).
    #[must_use]
    pub fn with_config_prefix(mut self, prefix: impl Into<String>) -> Self {
        self.config_file_prefix = prefix.into();
        self
    }

    /// Sets additional filename prefixes to hide; empty entries are ignored.
    #[must_use]
    pub fn with_forbidden_prefixes<I, S>(mut self, prefixes: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        self.forbidden_prefixes = prefixes.into_iter().map(Into::into).collect();
        self
    }

    /// Sets additional filename suffixes to hide; empty entries are ignored.
    #[must_use]
    pub fn with_forbidden_suffixes<I, S>(mut self, suffixes: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        self.forbidden_suffixes = suffixes.into_iter().map(Into::into).collect();
        self
    }

    /// Sets additional exact filenames to hide; empty entries are ignored.
    #[must_use]
    pub fn with_forbidden_matches<I, S>(mut self, matches: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        self.forbidden_matches = matches.into_iter().map(Into::into).collect();
        self
    }

    /// Registers explicit `(dev, ino)` file identities hidden regardless of current filename.
    #[must_use]
    pub fn with_hidden_identities<I>(mut self, identities: I) -> Self
    where
        I: IntoIterator<Item = (u64, u64)>,
    {
        self.hidden_identities = identities.into_iter().collect();
        self
    }

    /// Reports whether `(dev, ino)` matches an explicitly hidden file identity.
    #[must_use]
    pub fn is_hidden_identity(&self, dev: u64, ino: u64) -> bool {
        self.hidden_identities.contains(&(dev, ino))
    }

    /// Reports whether a single filename matches any forbidden rule under Unicode case folding.
    #[must_use]
    pub fn is_filtered(&self, filename: &str) -> bool {
        let folded = fold_case(filename);
        if !self.config_file_prefix.is_empty()
            && folded.starts_with(&fold_case(&self.config_file_prefix))
        {
            return true;
        }
        if self
            .forbidden_prefixes
            .iter()
            .any(|p| !p.is_empty() && folded.starts_with(&fold_case(p)))
        {
            return true;
        }
        if self
            .forbidden_suffixes
            .iter()
            .any(|s| !s.is_empty() && folded.ends_with(&fold_case(s)))
        {
            return true;
        }
        if DEFAULT_FORBIDDEN_MATCHES.iter().any(|&m| folded == m) {
            return true;
        }
        self.forbidden_matches
            .iter()
            .any(|m| !m.is_empty() && folded == fold_case(m))
    }

    /// Reports whether any component of `url_path` is `.`, `..`, or matches a forbidden rule.
    #[must_use]
    pub fn is_path_filtered(&self, url_path: &str) -> bool {
        url_path
            .split('/')
            .filter(|seg| !seg.is_empty())
            .any(|seg| seg == "." || seg == ".." || self.is_filtered(seg))
    }

    /// Opens `request_rel_bytes` strictly inside `root`, verifying containment and file identity
    /// on the opened descriptor before returning `(file, metadata, resolved_path)`.
    ///
    /// # Errors
    ///
    /// Returns [`PathResolveError::Escape`] on `..` or symlink escape,
    /// [`PathResolveError::Forbidden`] for `.`, hidden names, Windows invalid segments,
    /// post-open identity mismatch, or matching hidden file identity,
    /// [`PathResolveError::NotFound`] when missing, or [`PathResolveError::Io`] on other I/O errors.
    pub fn open_contained_bytes(
        &self,
        root: &Path,
        request_rel_bytes: &[u8],
    ) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
        let (file, meta, path, _) = open_contained_inner(root, request_rel_bytes, self)?;
        Ok((file, meta, path))
    }

    /// Validates and opens a custom 404 page at request time, enforcing containment inside
    /// `served_root` whenever the page is configured inside it.
    ///
    /// # Errors
    ///
    /// Returns [`PathResolveError::Escape`] if a page inside `served_root` escapes it via symlink,
    /// [`PathResolveError::Forbidden`] if it references a hidden name, hidden identity, or
    /// non-regular file, [`PathResolveError::NotFound`] if missing, or [`PathResolveError::Io`]
    /// on other I/O errors.
    pub fn open_custom_not_found(
        &self,
        served_root: &Path,
        page: &Path,
    ) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
        open_custom_not_found_inner(served_root, page, self)
    }

    /// Reports whether `meta` belongs to a hidden identity or shares an inode with a hidden file
    /// under `scan_root`.
    ///
    /// Always returns `Ok(false)` on non-Unix platforms.
    ///
    /// # Errors
    ///
    /// Returns [`PathResolveError::Io`] or [`PathResolveError::NotFound`] on non-skippable I/O errors.
    pub fn is_hidden_metadata_in_root(
        &self,
        scan_root: &Path,
        meta: &fs::Metadata,
    ) -> Result<bool, PathResolveError> {
        #[cfg(unix)]
        {
            matches_hidden_inode_meta(scan_root, meta, self)
        }
        #[cfg(not(unix))]
        {
            let _ = (scan_root, meta);
            Ok(false)
        }
    }
}

/// Canonicalized filesystem target verified to stay inside the serving root.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ResolvedPath {
    pub path: PathBuf,
    pub rel_path: String,
}

/// Failure returned by [`resolve_contained_path`] and [`resolve_contained_path_with_filter`].
#[derive(Debug, Error)]
pub enum PathResolveError {
    /// Request path or symlink target escapes the serving root.
    #[error("path escapes root directory")]
    Escape,
    /// Path or underlying file identity matches a forbidden file.
    #[error("access to forbidden path")]
    Forbidden,
    /// Target path or serving root does not exist.
    #[error("path not found")]
    NotFound,
    /// Filesystem operation failed for a reason other than missing path.
    #[error("i/o error: {0}")]
    Io(#[from] io::Error),
}

// Upper-casing before lower-casing folds letters with multiple lower forms (e.g. 'ſ' and 's').
fn fold_case(s: &str) -> String {
    s.to_uppercase().to_lowercase()
}

fn validate_request_segments(
    request_rel_bytes: &[u8],
    windows: bool,
) -> Result<Vec<&[u8]>, PathResolveError> {
    if request_rel_bytes.contains(&0) {
        return Err(PathResolveError::Forbidden);
    }

    let mut segments = Vec::new();
    for seg in request_rel_bytes.split(|&b| b == b'/') {
        match seg {
            b"" => {}
            b"." => return Err(PathResolveError::Forbidden),
            b".." => return Err(PathResolveError::Escape),
            _ => {
                if windows
                    && (seg.contains(&b'\\')
                        || seg.contains(&b':')
                        || matches!(seg.last(), Some(b'.' | b' ')))
                {
                    return Err(PathResolveError::Forbidden);
                }
                segments.push(seg);
            }
        }
    }
    Ok(segments)
}

fn map_io_err(err: io::Error) -> PathResolveError {
    if err.kind() == io::ErrorKind::NotFound {
        PathResolveError::NotFound
    } else {
        PathResolveError::Io(err)
    }
}

#[cfg(any(not(unix), test))]
fn map_traversal_io_err(err: io::Error) -> PathResolveError {
    if matches!(
        err.kind(),
        io::ErrorKind::NotFound | io::ErrorKind::NotADirectory
    ) {
        PathResolveError::NotFound
    } else {
        PathResolveError::Io(err)
    }
}

fn clean_absolute(path: &Path) -> io::Result<PathBuf> {
    let abs = std::path::absolute(path)?;
    let mut cleaned = PathBuf::new();
    for component in abs.components() {
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                if matches!(cleaned.components().next_back(), Some(Component::Normal(_))) {
                    cleaned.pop();
                }
            }
            other => cleaned.push(other.as_os_str()),
        }
    }
    Ok(cleaned)
}

#[cfg(unix)]
fn same_identity(a: &fs::Metadata, b: &fs::Metadata) -> bool {
    use std::os::unix::fs::MetadataExt;
    a.dev() == b.dev() && a.ino() == b.ino()
}

#[cfg(unix)]
fn symlink_metadata_if_accessible(path: &Path) -> Result<Option<fs::Metadata>, PathResolveError> {
    match fs::symlink_metadata(path) {
        Ok(meta) => Ok(Some(meta)),
        Err(err)
            if matches!(
                err.kind(),
                io::ErrorKind::PermissionDenied | io::ErrorKind::NotFound
            ) =>
        {
            Ok(None)
        }
        Err(err) => Err(map_io_err(err)),
    }
}

#[cfg(unix)]
fn is_dir_with_metadata_fallback(
    file_type: io::Result<fs::FileType>,
    path: &Path,
) -> Result<(bool, Option<fs::Metadata>), PathResolveError> {
    match file_type {
        Ok(ft) if ft.is_dir() => Ok((true, None)),
        Ok(ft) if ft.is_file() || ft.is_symlink() => Ok((false, None)),
        _ => {
            let meta = symlink_metadata_if_accessible(path)?;
            let is_dir = meta.as_ref().is_some_and(fs::Metadata::is_dir);
            Ok((is_dir, meta))
        }
    }
}

#[cfg(unix)]
fn matches_hidden_inode_meta(
    scan_root: &Path,
    target_meta: &fs::Metadata,
    filter: &FileFilter,
) -> Result<bool, PathResolveError> {
    use std::os::unix::fs::MetadataExt;

    if target_meta.is_dir() {
        return Ok(false);
    }
    let target_id = (target_meta.dev(), target_meta.ino());
    if filter.is_hidden_identity(target_id.0, target_id.1) {
        return Ok(true);
    }
    if target_meta.nlink() <= 1 {
        return Ok(false);
    }

    let mut dirs = vec![(scan_root.to_path_buf(), false)];
    while let Some((dir, in_hidden_dir)) = dirs.pop() {
        let entries = match fs::read_dir(&dir) {
            Ok(entries) => entries,
            Err(err)
                if matches!(
                    err.kind(),
                    io::ErrorKind::PermissionDenied | io::ErrorKind::NotFound
                ) =>
            {
                continue;
            }
            Err(err) => return Err(map_io_err(err)),
        };

        for entry in entries {
            let entry = match entry {
                Ok(entry) => entry,
                Err(err)
                    if matches!(
                        err.kind(),
                        io::ErrorKind::PermissionDenied | io::ErrorKind::NotFound
                    ) =>
                {
                    continue;
                }
                Err(err) => return Err(map_io_err(err)),
            };
            let path = entry.path();
            let hidden = in_hidden_dir || filter.is_filtered(&entry.file_name().to_string_lossy());
            let (is_dir, cached_meta) = is_dir_with_metadata_fallback(entry.file_type(), &path)?;
            if is_dir {
                dirs.push((path, hidden));
            } else if hidden {
                let meta = match cached_meta {
                    Some(meta) => Some(meta),
                    None => symlink_metadata_if_accessible(&path)?,
                };
                if let Some(meta) = meta
                    && (meta.dev(), meta.ino()) == target_id
                {
                    return Ok(true);
                }
            }
        }
    }
    Ok(false)
}

#[cfg(unix)]
fn matches_hidden_inode(
    canon_root: &Path,
    canon_target: &Path,
    filter: &FileFilter,
) -> Result<bool, PathResolveError> {
    if canon_target == canon_root {
        return Ok(false);
    }
    let target_meta = fs::metadata(canon_target).map_err(map_io_err)?;
    matches_hidden_inode_meta(canon_root, &target_meta, filter)
}

#[cfg(unix)]
fn open_and_verify_entry<T, Stat, Open, PostStat, CheckHidden>(
    mut pre_stat: Stat,
    mut open: Open,
    mut post_stat: PostStat,
    mut check_hidden: CheckHidden,
    filter: &FileFilter,
) -> Result<(T, fs::Metadata), PathResolveError>
where
    Stat: FnMut() -> Result<unix_fs::RawStat, PathResolveError>,
    Open: FnMut() -> Result<T, PathResolveError>,
    PostStat: FnMut(&T) -> Result<fs::Metadata, PathResolveError>,
    CheckHidden: FnMut(&fs::Metadata) -> Result<bool, PathResolveError>,
{
    use std::os::unix::fs::MetadataExt;

    let pre = pre_stat()?;
    if !unix_fs::stat_mode_is_file(pre.mode) {
        return Err(PathResolveError::Io(io::Error::new(
            io::ErrorKind::InvalidInput,
            "not a regular file",
        )));
    }
    let handle = open()?;
    let post_meta = post_stat(&handle)?;
    if !unix_fs::meta_matches_raw(&post_meta, &pre) || !post_meta.is_file() {
        return Err(PathResolveError::Forbidden);
    }
    if filter.is_hidden_identity(post_meta.dev(), post_meta.ino()) {
        return Err(PathResolveError::Forbidden);
    }
    if check_hidden(&post_meta)? {
        return Err(PathResolveError::Forbidden);
    }
    Ok((handle, post_meta))
}

#[cfg(unix)]
mod unix_fs {
    use std::ffi::{CString, OsStr};
    use std::fs;
    use std::io;
    use std::mem::MaybeUninit;
    use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
    use std::os::unix::ffi::OsStrExt;
    use std::os::unix::fs::MetadataExt;
    use std::path::{Path, PathBuf};

    use super::{PathResolveError, map_io_err};

    #[cfg(any(target_os = "linux", target_os = "android"))]
    const DIR_TRAVERSAL_FLAGS: libc::c_int =
        libc::O_PATH | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
    #[cfg(any(target_vendor = "apple", target_os = "freebsd", target_os = "netbsd"))]
    const DIR_TRAVERSAL_FLAGS: libc::c_int =
        libc::O_SEARCH | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC;
    #[cfg(not(any(
        target_os = "linux",
        target_os = "android",
        target_vendor = "apple",
        target_os = "freebsd",
        target_os = "netbsd",
    )))]
    const DIR_TRAVERSAL_FLAGS: libc::c_int =
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;

    #[cfg(any(target_os = "linux", target_os = "android"))]
    const ROOT_TRAVERSAL_FLAGS: libc::c_int = libc::O_PATH | libc::O_DIRECTORY | libc::O_CLOEXEC;
    #[cfg(any(target_vendor = "apple", target_os = "freebsd", target_os = "netbsd"))]
    const ROOT_TRAVERSAL_FLAGS: libc::c_int = libc::O_SEARCH | libc::O_DIRECTORY | libc::O_CLOEXEC;
    #[cfg(not(any(
        target_os = "linux",
        target_os = "android",
        target_vendor = "apple",
        target_os = "freebsd",
        target_os = "netbsd",
    )))]
    const ROOT_TRAVERSAL_FLAGS: libc::c_int =
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;

    const DIR_READABLE_FLAGS: libc::c_int =
        libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;
    const FILE_OPEN_FLAGS: libc::c_int =
        libc::O_RDONLY | libc::O_NOFOLLOW | libc::O_CLOEXEC | libc::O_NONBLOCK;

    pub(super) struct RawStat {
        pub(super) dev: u64,
        pub(super) ino: u64,
        pub(super) mode: u32,
    }

    pub(super) fn cstring_from_bytes(bytes: &[u8]) -> Result<CString, PathResolveError> {
        CString::new(bytes).map_err(|_| PathResolveError::Forbidden)
    }

    pub(super) fn open_root_dir(path: &Path) -> Result<(fs::File, fs::Metadata), PathResolveError> {
        let c_path = cstring_from_bytes(path.as_os_str().as_bytes())?;
        // SAFETY: `c_path` is a valid NUL-terminated string.
        let fd = unsafe { libc::open(c_path.as_ptr(), ROOT_TRAVERSAL_FLAGS) };
        if fd < 0 {
            return Err(map_io_err(io::Error::last_os_error()));
        }
        // SAFETY: `fd` is a newly created owned file descriptor from `open`.
        let file = unsafe { fs::File::from_raw_fd(fd) };
        let meta = file.metadata().map_err(map_io_err)?;
        Ok((file, meta))
    }

    pub(super) fn open_root_dir_final(
        path: &Path,
    ) -> Result<(fs::File, fs::Metadata), PathResolveError> {
        let c_path = cstring_from_bytes(path.as_os_str().as_bytes())?;
        let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;
        // SAFETY: `c_path` is a valid NUL-terminated string.
        let fd = unsafe { libc::open(c_path.as_ptr(), flags) };
        if fd >= 0 {
            // SAFETY: `fd` is a newly created owned file descriptor from `open`.
            let file = unsafe { fs::File::from_raw_fd(fd) };
            let meta = file.metadata().map_err(map_io_err)?;
            return Ok((file, meta));
        }
        let err = io::Error::last_os_error();
        if err.kind() == io::ErrorKind::PermissionDenied {
            return open_root_dir(path);
        }
        Err(map_io_err(err))
    }

    pub(super) fn open_dir_final_from_parent(
        dir_fd: RawFd,
        name: &[u8],
    ) -> Result<(fs::File, fs::Metadata), PathResolveError> {
        let c_name = cstring_from_bytes(name)?;
        // SAFETY: `dir_fd` is an open directory descriptor and `c_name` is NUL-terminated.
        let fd = unsafe { libc::openat(dir_fd, c_name.as_ptr(), DIR_READABLE_FLAGS) };
        if fd >= 0 {
            // SAFETY: `fd` is a newly created owned file descriptor from `openat`.
            let file = unsafe { fs::File::from_raw_fd(fd) };
            let meta = file.metadata().map_err(map_io_err)?;
            return Ok((file, meta));
        }
        let err = io::Error::last_os_error();
        if err.raw_os_error() == Some(libc::ELOOP) {
            return Err(PathResolveError::Forbidden);
        }
        #[cfg(any(
            target_os = "linux",
            target_os = "android",
            target_vendor = "apple",
            target_os = "freebsd",
            target_os = "netbsd",
        ))]
        if err.kind() == io::ErrorKind::PermissionDenied {
            let owned = open_dir_traversal(dir_fd, name)?;
            let file = fs::File::from(owned);
            let meta = file.metadata().map_err(map_io_err)?;
            return Ok((file, meta));
        }
        Err(map_io_err(err))
    }

    pub(super) fn open_dir_traversal(
        dir_fd: RawFd,
        name: &[u8],
    ) -> Result<OwnedFd, PathResolveError> {
        let c_name = cstring_from_bytes(name)?;
        // SAFETY: `dir_fd` is an open directory descriptor and `c_name` is NUL-terminated.
        let fd = unsafe { libc::openat(dir_fd, c_name.as_ptr(), DIR_TRAVERSAL_FLAGS) };
        if fd < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::ELOOP) {
                return Err(PathResolveError::Forbidden);
            }
            if err.raw_os_error() == Some(libc::ENOTDIR) {
                return Err(PathResolveError::NotFound);
            }
            return Err(map_io_err(err));
        }
        // SAFETY: `fd` is a newly created owned file descriptor from `openat`.
        Ok(unsafe { OwnedFd::from_raw_fd(fd) })
    }

    pub(super) fn open_regular_at(
        dir_fd: RawFd,
        name: &[u8],
    ) -> Result<fs::File, PathResolveError> {
        let c_name = cstring_from_bytes(name)?;
        // SAFETY: `dir_fd` is an open directory descriptor and `c_name` is NUL-terminated.
        let fd = unsafe { libc::openat(dir_fd, c_name.as_ptr(), FILE_OPEN_FLAGS) };
        if fd < 0 {
            let err = io::Error::last_os_error();
            if err.raw_os_error() == Some(libc::ELOOP) {
                return Err(PathResolveError::Forbidden);
            }
            return Err(map_io_err(err));
        }
        // SAFETY: `fd` is a newly created owned file descriptor from `openat`.
        Ok(unsafe { fs::File::from_raw_fd(fd) })
    }

    pub(super) fn fstatat_raw(dir_fd: RawFd, name: &[u8]) -> Result<RawStat, PathResolveError> {
        let c_name = cstring_from_bytes(name)?;
        let mut stat = MaybeUninit::<libc::stat>::uninit();
        // SAFETY: `dir_fd` is an open directory descriptor, `c_name` is NUL-terminated,
        // and `stat` is a writable output buffer.
        let rc = unsafe {
            libc::fstatat(
                dir_fd,
                c_name.as_ptr(),
                stat.as_mut_ptr(),
                libc::AT_SYMLINK_NOFOLLOW,
            )
        };
        if rc != 0 {
            return Err(map_io_err(io::Error::last_os_error()));
        }
        // SAFETY: `fstatat` succeeded and initialized `stat`.
        let st = unsafe { stat.assume_init() };
        #[allow(clippy::unnecessary_cast, clippy::useless_conversion)]
        Ok(RawStat {
            dev: st.st_dev as u64,
            ino: st.st_ino as u64,
            mode: u32::from(st.st_mode),
        })
    }

    #[allow(clippy::useless_conversion)]
    pub(super) fn stat_mode_is_symlink(mode: u32) -> bool {
        (mode & u32::from(libc::S_IFMT)) == u32::from(libc::S_IFLNK)
    }

    #[allow(clippy::useless_conversion)]
    pub(super) fn stat_mode_is_dir(mode: u32) -> bool {
        (mode & u32::from(libc::S_IFMT)) == u32::from(libc::S_IFDIR)
    }

    #[allow(clippy::useless_conversion)]
    pub(super) fn stat_mode_is_file(mode: u32) -> bool {
        (mode & u32::from(libc::S_IFMT)) == u32::from(libc::S_IFREG)
    }

    pub(super) fn readlinkat_bytes(
        dir_fd: RawFd,
        name: &[u8],
    ) -> Result<Vec<u8>, PathResolveError> {
        let c_name = cstring_from_bytes(name)?;
        let mut buf = vec![0_u8; 4096];
        loop {
            // SAFETY: `dir_fd` is open, `c_name` is NUL-terminated, and `buf` is writable.
            let n = unsafe {
                libc::readlinkat(dir_fd, c_name.as_ptr(), buf.as_mut_ptr().cast(), buf.len())
            };
            if n < 0 {
                return Err(map_io_err(io::Error::last_os_error()));
            }
            let n = n as usize;
            if n < buf.len() {
                buf.truncate(n);
                return Ok(buf);
            }
            if buf.len() >= 1024 * 1024 {
                return Err(PathResolveError::Io(io::Error::other(
                    "symlink target exceeds size limit",
                )));
            }
            buf.resize(buf.len() * 2, 0);
        }
    }

    pub(super) fn dup_dir_readable(file: &fs::File) -> Result<fs::File, PathResolveError> {
        #[cfg(any(target_os = "linux", target_os = "android"))]
        {
            let proc_path = format!("/proc/self/fd/{}", file.as_raw_fd());
            let c_path = cstring_from_bytes(proc_path.as_bytes())?;
            let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;
            // SAFETY: `c_path` is a valid NUL-terminated path referencing an open directory fd.
            let fd = unsafe { libc::open(c_path.as_ptr(), flags) };
            if fd < 0 {
                return Err(map_io_err(io::Error::last_os_error()));
            }
            // SAFETY: `fd` is a newly created owned descriptor from `open`.
            Ok(unsafe { fs::File::from_raw_fd(fd) })
        }
        #[cfg(not(any(target_os = "linux", target_os = "android")))]
        {
            let flags = libc::O_RDONLY | libc::O_DIRECTORY | libc::O_CLOEXEC | libc::O_NONBLOCK;
            // SAFETY: `file` is an open directory descriptor and "." is NUL-terminated.
            let fd = unsafe { libc::openat(file.as_raw_fd(), c".".as_ptr(), flags) };
            if fd < 0 {
                return Err(map_io_err(io::Error::last_os_error()));
            }
            // SAFETY: `fd` is a newly created owned descriptor from `openat`.
            Ok(unsafe { fs::File::from_raw_fd(fd) })
        }
    }

    pub(super) fn meta_matches_raw(meta: &fs::Metadata, raw: &RawStat) -> bool {
        meta.dev() == raw.dev && meta.ino() == raw.ino
    }

    pub(super) fn join_rel_path(base: &Path, rel_parts: &[Vec<u8>]) -> PathBuf {
        let mut out = base.to_path_buf();
        for seg in rel_parts {
            out.push(OsStr::from_bytes(seg));
        }
        out
    }

    pub(super) fn clone_fd(file: &fs::File) -> Result<OwnedFd, PathResolveError> {
        file.try_clone().map(OwnedFd::from).map_err(map_io_err)
    }
}

#[cfg(unix)]
fn build_root_prefixes(root: &Path, root_meta: &fs::Metadata) -> (PathBuf, Vec<PathBuf>) {
    let raw_abs = clean_absolute(root).unwrap_or_else(|_| root.to_path_buf());
    let mut prefixes = Vec::with_capacity(2);
    let mut scan_root = raw_abs.clone();

    if let Ok(canon) = fs::canonicalize(root)
        && let Ok(canon_meta) = fs::metadata(&canon)
        && same_identity(root_meta, &canon_meta)
    {
        scan_root = canon.clone();
        prefixes.push(canon);
    }
    if !prefixes.contains(&raw_abs) {
        prefixes.push(raw_abs);
    }
    (scan_root, prefixes)
}

#[cfg(unix)]
fn strip_matching_root_prefix(target_bytes: &[u8], prefixes: &[PathBuf]) -> Option<Vec<Vec<u8>>> {
    use std::ffi::OsStr;
    use std::os::unix::ffi::OsStrExt;
    let target_path = Path::new(OsStr::from_bytes(target_bytes));
    for prefix in prefixes {
        if let Ok(rel) = target_path.strip_prefix(prefix) {
            let mut parts = Vec::new();
            for comp in rel.components() {
                match comp {
                    Component::CurDir => {}
                    Component::ParentDir => parts.push(b"..".to_vec()),
                    Component::Normal(os) => parts.push(os.as_bytes().to_vec()),
                    Component::RootDir | Component::Prefix(_) => return None,
                }
            }
            return Some(parts);
        }
    }
    None
}

#[cfg(unix)]
fn open_contained_unix(
    root: &Path,
    segments: &[&[u8]],
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf, Vec<String>), PathResolveError> {
    use std::os::fd::AsRawFd;

    let (root_file, root_meta) = unix_fs::open_root_dir(root)?;
    let (scan_root, root_prefixes) = build_root_prefixes(root, &root_meta);

    if segments.is_empty() {
        let (file, meta) = unix_fs::open_root_dir_final(root)?;
        if !same_identity(&root_meta, &meta) || !meta.is_dir() {
            return Err(PathResolveError::Forbidden);
        }
        return Ok((file, meta, scan_root, Vec::new()));
    }

    let mut dir_stack = vec![unix_fs::clone_fd(&root_file)?];
    let mut rel_parts: Vec<Vec<u8>> = Vec::new();
    let mut pending: VecDeque<Vec<u8>> = segments.iter().map(|s| s.to_vec()).collect();
    let mut symlinks_followed = 0usize;

    while let Some(seg) = pending.pop_front() {
        if seg.is_empty() || seg == b"." {
            continue;
        }
        if seg == b".." {
            if dir_stack.len() <= 1 {
                return Err(PathResolveError::Escape);
            }
            dir_stack.pop();
            rel_parts.pop();
            continue;
        }
        if seg.contains(&0) || filter.is_filtered(&String::from_utf8_lossy(&seg)) {
            return Err(PathResolveError::Forbidden);
        }

        let cur_fd = dir_stack
            .last()
            .expect("root dir fd stays on stack")
            .as_raw_fd();
        let pre = unix_fs::fstatat_raw(cur_fd, &seg)?;

        if unix_fs::stat_mode_is_symlink(pre.mode) {
            symlinks_followed += 1;
            if symlinks_followed > MAX_SYMLINK_DEPTH {
                return Err(PathResolveError::Forbidden);
            }
            let target = unix_fs::readlinkat_bytes(cur_fd, &seg)?;
            if target.is_empty() {
                return Err(PathResolveError::NotFound);
            }
            let trailing_slash = target.ends_with(b"/");
            if target.starts_with(b"/") {
                let Some(rel_target) = strip_matching_root_prefix(&target, &root_prefixes) else {
                    return Err(PathResolveError::Escape);
                };
                dir_stack.truncate(1);
                rel_parts.clear();
                if trailing_slash {
                    pending.push_front(b".".to_vec());
                }
                for part in rel_target.into_iter().rev() {
                    pending.push_front(part);
                }
            } else {
                let parts: Vec<Vec<u8>> = target
                    .split(|&b| b == b'/')
                    .filter(|p| !p.is_empty())
                    .map(|p| p.to_vec())
                    .collect();
                if trailing_slash {
                    pending.push_front(b".".to_vec());
                }
                for part in parts.into_iter().rev() {
                    pending.push_front(part);
                }
            }
            continue;
        }

        if !pending.is_empty() {
            if !unix_fs::stat_mode_is_dir(pre.mode) {
                return Err(PathResolveError::NotFound);
            }
            let next_fd = unix_fs::open_dir_traversal(cur_fd, &seg)?;
            let next_file = fs::File::from(next_fd);
            let post_meta = next_file.metadata().map_err(map_io_err)?;
            if !unix_fs::meta_matches_raw(&post_meta, &pre) || !post_meta.is_dir() {
                return Err(PathResolveError::Forbidden);
            }
            dir_stack.push(next_file.into());
            rel_parts.push(seg);
            continue;
        }

        if unix_fs::stat_mode_is_dir(pre.mode) {
            let (file, post_meta) = unix_fs::open_dir_final_from_parent(cur_fd, &seg)?;
            if !unix_fs::meta_matches_raw(&post_meta, &pre) || !post_meta.is_dir() {
                return Err(PathResolveError::Forbidden);
            }
            rel_parts.push(seg);
            let path = unix_fs::join_rel_path(&scan_root, &rel_parts);
            let rel_strings = rel_parts
                .iter()
                .map(|p| String::from_utf8_lossy(p).into_owned())
                .collect();
            return Ok((file, post_meta, path, rel_strings));
        }

        if unix_fs::stat_mode_is_file(pre.mode) {
            let (file, post_meta) = open_and_verify_entry(
                || Ok(unix_fs::RawStat { ..pre }),
                || unix_fs::open_regular_at(cur_fd, &seg),
                |f| f.metadata().map_err(map_io_err),
                |meta| matches_hidden_inode_meta(&scan_root, meta, filter),
                filter,
            )?;
            rel_parts.push(seg);
            let path = unix_fs::join_rel_path(&scan_root, &rel_parts);
            let rel_strings = rel_parts
                .iter()
                .map(|p| String::from_utf8_lossy(p).into_owned())
                .collect();
            return Ok((file, post_meta, path, rel_strings));
        }

        return Err(PathResolveError::Io(io::Error::new(
            io::ErrorKind::InvalidInput,
            "not a regular file",
        )));
    }

    // Reached a directory via symlink (e.g., `link -> ..` or `link -> <root>`).
    let (file, meta) = if dir_stack.len() == 1 {
        let (file, meta) = unix_fs::open_root_dir_final(root)?;
        if !same_identity(&root_meta, &meta) || !meta.is_dir() {
            return Err(PathResolveError::Forbidden);
        }
        (file, meta)
    } else {
        let top = dir_stack.pop().expect("dir_stack has at least two entries");
        let top_file = fs::File::from(top);
        let top_meta = top_file.metadata().map_err(map_io_err)?;
        match unix_fs::dup_dir_readable(&top_file) {
            Ok(readable) => {
                let r_meta = readable.metadata().map_err(map_io_err)?;
                if !same_identity(&top_meta, &r_meta) || !r_meta.is_dir() {
                    return Err(PathResolveError::Forbidden);
                }
                (readable, r_meta)
            }
            Err(PathResolveError::Io(err)) if err.kind() == io::ErrorKind::PermissionDenied => {
                (top_file, top_meta)
            }
            Err(err) => return Err(err),
        }
    };
    let path = unix_fs::join_rel_path(&scan_root, &rel_parts);
    let rel_strings = rel_parts
        .iter()
        .map(|p| String::from_utf8_lossy(p).into_owned())
        .collect();
    Ok((file, meta, path, rel_strings))
}

#[cfg(unix)]
fn raw_absolute_path_from(cwd: &Path, path: &Path) -> PathBuf {
    use std::ffi::OsString;
    use std::os::unix::ffi::{OsStrExt, OsStringExt};

    if path.is_absolute() {
        return path.to_path_buf();
    }
    let mut base = cwd.to_path_buf();
    let raw = path.as_os_str().as_bytes();
    let mut rest = raw;
    loop {
        if rest == b"." {
            rest = b"";
            break;
        }
        if let Some(after) = rest.strip_prefix(b"./") {
            rest = after;
            continue;
        }
        if rest == b".." {
            base.pop();
            rest = b"";
            break;
        }
        if let Some(after) = rest.strip_prefix(b"../") {
            base.pop();
            rest = after;
            continue;
        }
        if let Some(after) = rest.strip_prefix(b"/") {
            rest = after;
            continue;
        }
        break;
    }
    let mut bytes = base.into_os_string().into_vec();
    if rest.is_empty() {
        if raw.ends_with(b"/") && !bytes.ends_with(b"/") {
            bytes.push(b'/');
        }
        return PathBuf::from(OsString::from_vec(bytes));
    }
    if !bytes.ends_with(b"/") {
        bytes.push(b'/');
    }
    bytes.extend_from_slice(rest);
    PathBuf::from(OsString::from_vec(bytes))
}

#[cfg(unix)]
fn raw_absolute_path(path: &Path) -> io::Result<PathBuf> {
    if path.is_absolute() {
        Ok(path.to_path_buf())
    } else {
        Ok(raw_absolute_path_from(&std::env::current_dir()?, path))
    }
}

#[cfg(unix)]
fn open_custom_not_found_unix(
    served_root: &Path,
    page: &Path,
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
    let abs_page = raw_absolute_path(page).map_err(map_io_err)?;
    open_custom_not_found_unix_abs(served_root, &abs_page, filter)
}

#[cfg(unix)]
fn open_custom_not_found_unix_abs(
    served_root: &Path,
    abs_page: &Path,
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
    use std::os::fd::AsRawFd;
    use std::os::unix::ffi::OsStrExt;
    use std::os::unix::fs::MetadataExt;

    #[derive(Clone, Copy)]
    enum RootContainment {
        Outside,
        AtRoot(usize),
        Entered(usize),
    }

    let raw_bytes = abs_page.as_os_str().as_bytes();
    if raw_bytes.contains(&0) {
        return Err(PathResolveError::Forbidden);
    }

    let served_root_info = if served_root.as_os_str().is_empty() {
        None
    } else {
        match unix_fs::open_root_dir(served_root) {
            Ok((sr_file, sr_meta)) => {
                let (scan_root, root_prefixes) = build_root_prefixes(served_root, &sr_meta);
                let sr_id = (sr_meta.dev(), sr_meta.ino());
                Some((sr_file, sr_id, scan_root, root_prefixes))
            }
            Err(PathResolveError::NotFound) => None,
            Err(err) => return Err(err),
        }
    };

    let (root_file, root_meta) = unix_fs::open_root_dir(Path::new("/"))?;
    let mut dir_stack = vec![unix_fs::clone_fd(&root_file)?];
    let mut resolved_parts: Vec<Vec<u8>> = Vec::new();
    let mut containment = if served_root_info
        .as_ref()
        .is_some_and(|(_, sr_id, _, _)| *sr_id == (root_meta.dev(), root_meta.ino()))
    {
        RootContainment::AtRoot(1)
    } else {
        RootContainment::Outside
    };
    let mut pending: VecDeque<Vec<u8>> = raw_bytes
        .split(|&b| b == b'/')
        .filter(|p| !p.is_empty())
        .map(|p| p.to_vec())
        .collect();
    if raw_bytes.ends_with(b"/") {
        pending.push_back(b".".to_vec());
    }
    let mut symlinks_followed = 0usize;

    while let Some(seg) = pending.pop_front() {
        if seg.is_empty() || seg == b"." {
            continue;
        }
        if seg == b".." {
            match containment {
                RootContainment::Entered(min_depth) => {
                    if dir_stack.len() <= min_depth {
                        return Err(PathResolveError::Escape);
                    }
                    dir_stack.pop();
                    resolved_parts.pop();
                }
                RootContainment::AtRoot(_) => {
                    if dir_stack.len() > 1 {
                        dir_stack.pop();
                        resolved_parts.pop();
                        containment = RootContainment::Outside;
                    }
                }
                RootContainment::Outside => {
                    if dir_stack.len() > 1 {
                        dir_stack.pop();
                        resolved_parts.pop();
                    }
                }
            }
            continue;
        }
        if seg.contains(&0) {
            return Err(PathResolveError::Forbidden);
        }
        if let RootContainment::AtRoot(min_depth) = containment {
            containment = RootContainment::Entered(min_depth);
        }
        if matches!(containment, RootContainment::Entered(_))
            && filter.is_filtered(&String::from_utf8_lossy(&seg))
        {
            return Err(PathResolveError::Forbidden);
        }

        let cur_fd = dir_stack
            .last()
            .expect("root dir fd stays on stack")
            .as_raw_fd();
        let pre = unix_fs::fstatat_raw(cur_fd, &seg)?;

        if unix_fs::stat_mode_is_symlink(pre.mode) {
            symlinks_followed += 1;
            if symlinks_followed > MAX_SYMLINK_DEPTH {
                return Err(PathResolveError::Forbidden);
            }
            let target = unix_fs::readlinkat_bytes(cur_fd, &seg)?;
            if target.is_empty() {
                return Err(PathResolveError::NotFound);
            }
            let trailing_slash = target.ends_with(b"/");
            if target.starts_with(b"/") {
                if let RootContainment::Entered(min_depth) = containment {
                    let Some((_, _, _, ref root_prefixes)) = served_root_info else {
                        return Err(PathResolveError::Escape);
                    };
                    let Some(rel_target) = strip_matching_root_prefix(&target, root_prefixes)
                    else {
                        return Err(PathResolveError::Escape);
                    };
                    dir_stack.truncate(min_depth);
                    resolved_parts.truncate(min_depth - 1);
                    if trailing_slash {
                        pending.push_front(b".".to_vec());
                    }
                    for part in rel_target.into_iter().rev() {
                        pending.push_front(part);
                    }
                } else {
                    dir_stack.truncate(1);
                    resolved_parts.clear();
                    let parts: Vec<Vec<u8>> = target
                        .split(|&b| b == b'/')
                        .filter(|p| !p.is_empty())
                        .map(|p| p.to_vec())
                        .collect();
                    if trailing_slash {
                        pending.push_front(b".".to_vec());
                    }
                    for part in parts.into_iter().rev() {
                        pending.push_front(part);
                    }
                }
            } else {
                let parts: Vec<Vec<u8>> = target
                    .split(|&b| b == b'/')
                    .filter(|p| !p.is_empty())
                    .map(|p| p.to_vec())
                    .collect();
                if trailing_slash {
                    pending.push_front(b".".to_vec());
                }
                for part in parts.into_iter().rev() {
                    pending.push_front(part);
                }
            }
            continue;
        }

        if !pending.is_empty() {
            if !unix_fs::stat_mode_is_dir(pre.mode) {
                return Err(PathResolveError::NotFound);
            }
            let next_fd = unix_fs::open_dir_traversal(cur_fd, &seg)?;
            let next_file = fs::File::from(next_fd);
            let post_meta = next_file.metadata().map_err(map_io_err)?;
            if !unix_fs::meta_matches_raw(&post_meta, &pre) || !post_meta.is_dir() {
                return Err(PathResolveError::Forbidden);
            }
            dir_stack.push(next_file.into());
            resolved_parts.push(seg);
            if matches!(containment, RootContainment::Outside)
                && served_root_info
                    .as_ref()
                    .is_some_and(|(_, sr_id, _, _)| *sr_id == (post_meta.dev(), post_meta.ino()))
            {
                containment = RootContainment::AtRoot(dir_stack.len());
            }
            continue;
        }

        if !unix_fs::stat_mode_is_file(pre.mode) {
            return Err(PathResolveError::Forbidden);
        }
        if filter.is_filtered(&String::from_utf8_lossy(&seg)) {
            return Err(PathResolveError::Forbidden);
        }
        let scan_root = served_root_info.as_ref().map(|(_, _, sr, _)| sr.as_path());
        let (file, post_meta) = open_and_verify_entry(
            || Ok(unix_fs::RawStat { ..pre }),
            || unix_fs::open_regular_at(cur_fd, &seg),
            |f| f.metadata().map_err(map_io_err),
            |meta| match scan_root {
                Some(sr) => matches_hidden_inode_meta(sr, meta, filter),
                None => Ok(false),
            },
            filter,
        )?;
        resolved_parts.push(seg);
        let path = unix_fs::join_rel_path(Path::new("/"), &resolved_parts);
        return Ok((file, post_meta, path));
    }

    Err(PathResolveError::Forbidden)
}

fn open_contained_inner(
    root: &Path,
    request_rel_bytes: &[u8],
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf, Vec<String>), PathResolveError> {
    let segments = validate_request_segments(request_rel_bytes, cfg!(windows))?;
    if segments
        .iter()
        .any(|seg| filter.is_filtered(&String::from_utf8_lossy(seg)))
    {
        return Err(PathResolveError::Forbidden);
    }

    #[cfg(unix)]
    {
        open_contained_unix(root, &segments, filter)
    }
    #[cfg(not(unix))]
    {
        let canon_root = fs::canonicalize(root).map_err(map_io_err)?;
        let mut candidate = canon_root.clone();
        for seg in segments {
            let seg_str = std::str::from_utf8(seg).map_err(|_| PathResolveError::NotFound)?;
            candidate.push(seg_str);
        }
        let canon_target = fs::canonicalize(&candidate).map_err(map_traversal_io_err)?;
        let rel_canon = canon_target
            .strip_prefix(&canon_root)
            .map_err(|_| PathResolveError::Escape)?;
        let mut rel_parts = Vec::new();
        for component in rel_canon.components() {
            if let Component::Normal(os) = component {
                let name = os.to_string_lossy();
                if filter.is_filtered(&name) {
                    return Err(PathResolveError::Forbidden);
                }
                rel_parts.push(name.into_owned());
            }
        }
        let file = open_contained_entry_non_unix(&canon_target).map_err(map_io_err)?;
        let meta = file.metadata().map_err(map_io_err)?;
        if !meta.is_file() && !meta.is_dir() {
            return Err(PathResolveError::Io(io::Error::new(
                io::ErrorKind::InvalidInput,
                "not a regular file",
            )));
        }
        Ok((file, meta, canon_target, rel_parts))
    }
}

#[cfg(not(unix))]
fn open_contained_entry_non_unix(path: &Path) -> io::Result<fs::File> {
    #[cfg(windows)]
    {
        open_contained_entry_with(path, fs::File::open, open_dir_entry)
    }
    #[cfg(not(windows))]
    {
        fs::File::open(path)
    }
}

#[cfg(any(windows, test))]
fn open_dir_entry(path: &Path) -> io::Result<fs::File> {
    #[cfg(windows)]
    {
        use std::os::windows::fs::OpenOptionsExt;
        // FILE_FLAG_BACKUP_SEMANTICS is required by CreateFileW to open directory handles.
        const FILE_FLAG_BACKUP_SEMANTICS: u32 = 0x0200_0000;
        fs::OpenOptions::new()
            .read(true)
            .custom_flags(FILE_FLAG_BACKUP_SEMANTICS)
            .open(path)
    }
    #[cfg(not(windows))]
    {
        fs::File::open(path)
    }
}

#[cfg(any(windows, test))]
fn open_contained_entry_with<'a>(
    path: &'a Path,
    open_plain: impl FnOnce(&'a Path) -> io::Result<fs::File>,
    open_dir: impl FnOnce(&'a Path) -> io::Result<fs::File>,
) -> io::Result<fs::File> {
    match open_plain(path) {
        Ok(file) => Ok(file),
        Err(err)
            if err.kind() == io::ErrorKind::PermissionDenied
                && fs::metadata(path).is_ok_and(|meta| meta.is_dir()) =>
        {
            let file = open_dir(path)?;
            if !file.metadata()?.is_dir() {
                return Err(err);
            }
            Ok(file)
        }
        Err(err) => Err(err),
    }
}

fn open_custom_not_found_inner(
    served_root: &Path,
    page: &Path,
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
    if page
        .file_name()
        .is_some_and(|n| filter.is_filtered(&n.to_string_lossy()))
    {
        return Err(PathResolveError::Forbidden);
    }

    #[cfg(unix)]
    {
        open_custom_not_found_unix(served_root, page, filter)
    }
    #[cfg(not(unix))]
    {
        open_custom_not_found_non_unix(served_root, page, filter)
    }
}

#[cfg(any(not(unix), test))]
fn resolve_non_unix_abs_page(cwd: &Path, page: &Path) -> PathBuf {
    if page.is_absolute() {
        return page.to_path_buf();
    }
    let mut base = cwd.to_path_buf();
    let mut comps = page.components().peekable();
    while let Some(comp) = comps.peek() {
        match comp {
            Component::CurDir => {
                comps.next();
            }
            Component::ParentDir => {
                comps.next();
                base.pop();
            }
            _ => break,
        }
    }
    for comp in comps {
        base.push(comp.as_os_str());
    }
    base
}

#[cfg(any(not(unix), test))]
fn open_custom_not_found_non_unix(
    served_root: &Path,
    page: &Path,
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
    let abs_page = if page.is_absolute() {
        page.to_path_buf()
    } else {
        let cwd = std::env::current_dir().map_err(map_io_err)?;
        resolve_non_unix_abs_page(&cwd, page)
    };
    open_custom_not_found_non_unix_abs(served_root, &abs_page, filter)
}

#[cfg(any(not(unix), test))]
fn open_custom_not_found_non_unix_abs(
    served_root: &Path,
    abs_page: &Path,
    filter: &FileFilter,
) -> Result<(fs::File, fs::Metadata, PathBuf), PathResolveError> {
    use std::ffi::OsString;

    enum PendingComp {
        Parent,
        Normal(OsString),
    }

    fn push_path_components(
        path: &Path,
        root_out: &mut PathBuf,
        pending: &mut VecDeque<PendingComp>,
    ) {
        let mut parts = Vec::new();
        for comp in path.components() {
            match comp {
                Component::Prefix(p) => root_out.push(p.as_os_str()),
                Component::RootDir => root_out.push(comp.as_os_str()),
                Component::CurDir => {}
                Component::ParentDir => parts.push(PendingComp::Parent),
                Component::Normal(os) => parts.push(PendingComp::Normal(os.to_os_string())),
            }
        }
        for part in parts.into_iter().rev() {
            pending.push_front(part);
        }
    }

    let canon_root = if served_root.as_os_str().is_empty() {
        None
    } else {
        match fs::canonicalize(served_root) {
            Ok(canon) => Some(canon),
            Err(err) if err.kind() == io::ErrorKind::NotFound => None,
            Err(err) => return Err(map_io_err(err)),
        }
    };

    let mut entered_root = false;
    let mut final_path = abs_page.to_path_buf();

    if let Some(ref canon_root) = canon_root {
        let mut root_prefixes = vec![canon_root.clone()];
        if let Ok(raw_root) = clean_absolute(served_root)
            && !root_prefixes.contains(&raw_root)
        {
            root_prefixes.push(raw_root);
        }

        let mut cur = PathBuf::new();
        let mut pending = VecDeque::new();
        push_path_components(abs_page, &mut cur, &mut pending);

        let mut at_root = fs::canonicalize(&cur).ok().as_deref() == Some(canon_root.as_path());
        let mut symlinks_followed = 0usize;

        while let Some(comp) = pending.pop_front() {
            match comp {
                PendingComp::Parent => {
                    if entered_root {
                        if fs::canonicalize(&cur).ok().as_deref() == Some(canon_root.as_path()) {
                            return Err(PathResolveError::Escape);
                        }
                        cur.pop();
                        if fs::canonicalize(&cur)
                            .ok()
                            .is_none_or(|c| !c.starts_with(canon_root))
                        {
                            return Err(PathResolveError::Escape);
                        }
                    } else if at_root {
                        if cur.pop() {
                            at_root = false;
                        }
                    } else {
                        cur.pop();
                    }
                }
                PendingComp::Normal(seg) => {
                    if at_root {
                        entered_root = true;
                        at_root = false;
                    }
                    if entered_root && filter.is_filtered(&seg.to_string_lossy()) {
                        return Err(PathResolveError::Forbidden);
                    }
                    let next = cur.join(&seg);
                    let meta = fs::symlink_metadata(&next).map_err(map_traversal_io_err)?;
                    if meta.file_type().is_symlink() {
                        symlinks_followed += 1;
                        if symlinks_followed > MAX_SYMLINK_DEPTH {
                            return Err(PathResolveError::Forbidden);
                        }
                        let target = fs::read_link(&next).map_err(map_traversal_io_err)?;
                        if target.has_root() {
                            if entered_root {
                                let Some(rel) = root_prefixes
                                    .iter()
                                    .find_map(|p| target.strip_prefix(p).ok())
                                else {
                                    return Err(PathResolveError::Escape);
                                };
                                cur = canon_root.clone();
                                let mut ignored = PathBuf::new();
                                push_path_components(rel, &mut ignored, &mut pending);
                            } else {
                                if target.is_absolute() {
                                    cur.clear();
                                } else {
                                    let prefix = cur.components().next().and_then(|c| match c {
                                        Component::Prefix(p) => Some(p.as_os_str().to_os_string()),
                                        _ => None,
                                    });
                                    cur.clear();
                                    if let Some(p) = prefix {
                                        cur.push(p);
                                    }
                                }
                                push_path_components(&target, &mut cur, &mut pending);
                                at_root = fs::canonicalize(&cur).ok().as_deref()
                                    == Some(canon_root.as_path());
                            }
                        } else {
                            let mut ignored = PathBuf::new();
                            push_path_components(&target, &mut ignored, &mut pending);
                        }
                        continue;
                    }
                    cur = next;
                    if let Ok(canon_step) = fs::canonicalize(&cur)
                        && let Ok(rel) = canon_step.strip_prefix(canon_root)
                    {
                        if rel.as_os_str().is_empty() {
                            if !entered_root {
                                at_root = true;
                            }
                        } else {
                            entered_root = true;
                            at_root = false;
                            for rel_comp in rel.components() {
                                if let Component::Normal(os) = rel_comp
                                    && filter.is_filtered(&os.to_string_lossy())
                                {
                                    return Err(PathResolveError::Forbidden);
                                }
                            }
                        }
                    }
                }
            }
        }
        final_path = cur;
    }

    let canon_target = fs::canonicalize(&final_path).map_err(map_traversal_io_err)?;
    if let Some(ref canon_root) = canon_root {
        if let Ok(rel) = canon_target.strip_prefix(canon_root) {
            for comp in rel.components() {
                if let Component::Normal(os) = comp
                    && filter.is_filtered(&os.to_string_lossy())
                {
                    return Err(PathResolveError::Forbidden);
                }
            }
        } else if entered_root {
            return Err(PathResolveError::Escape);
        }
    }

    if canon_target
        .file_name()
        .is_some_and(|n| filter.is_filtered(&n.to_string_lossy()))
    {
        return Err(PathResolveError::Forbidden);
    }
    let file = fs::File::open(&canon_target).map_err(map_io_err)?;
    let meta = file.metadata().map_err(map_io_err)?;
    if !meta.is_file() {
        return Err(PathResolveError::Forbidden);
    }
    Ok((file, meta, canon_target))
}

fn resolve_contained_inner(
    root: &Path,
    request_rel_bytes: &[u8],
    filter: &FileFilter,
) -> Result<(PathBuf, Vec<String>), PathResolveError> {
    let (_file, _meta, path, rel_parts) = open_contained_inner(root, request_rel_bytes, filter)?;
    Ok((path, rel_parts))
}

/// Resolves raw `request_rel_bytes` strictly inside `root`, rejecting escapes and `filter` matches.
///
/// On Unix, non-UTF-8 filename bytes are preserved. On other platforms, non-UTF-8 input returns
/// [`PathResolveError::NotFound`].
///
/// # Errors
///
/// Returns [`PathResolveError::Escape`] on `..` or symlink escape,
/// [`PathResolveError::Forbidden`] for hidden names or matching hidden file identity,
/// [`PathResolveError::NotFound`] when missing, or [`PathResolveError::Io`] on other I/O errors.
pub fn resolve_contained_path_bytes_with_filter(
    root: &Path,
    request_rel_bytes: &[u8],
    filter: &FileFilter,
) -> Result<PathBuf, PathResolveError> {
    resolve_contained_inner(root, request_rel_bytes, filter).map(|(path, _)| path)
}

/// Resolves `request_rel_path` strictly inside `root` with the default [`FileFilter`].
///
/// # Errors
///
/// Returns [`PathResolveError::Escape`] on `..` or symlink escape,
/// [`PathResolveError::Forbidden`] for hidden names or matching hidden file identity,
/// [`PathResolveError::NotFound`] when missing, or [`PathResolveError::Io`] on other I/O errors.
pub fn resolve_contained_path(
    root: &Path,
    request_rel_path: &str,
) -> Result<ResolvedPath, PathResolveError> {
    resolve_contained_path_with_filter(root, request_rel_path, &FileFilter::default())
}

/// Resolves `request_rel_path` strictly inside `root`, rejecting escapes and `filter` matches.
///
/// # Errors
///
/// Returns [`PathResolveError::Escape`] on `..` or symlink escape,
/// [`PathResolveError::Forbidden`] for hidden names or matching hidden file identity,
/// [`PathResolveError::NotFound`] when missing, or [`PathResolveError::Io`] on other I/O errors.
pub fn resolve_contained_path_with_filter(
    root: &Path,
    request_rel_path: &str,
    filter: &FileFilter,
) -> Result<ResolvedPath, PathResolveError> {
    let (path, rel_parts) = resolve_contained_inner(root, request_rel_path.as_bytes(), filter)?;
    Ok(ResolvedPath {
        path,
        rel_path: rel_parts.join("/"),
    })
}

/// Reports whether `canon_target` shares an inode with a `filter`-hidden entry under `canon_root`.
///
/// Always returns `Ok(false)` on non-Unix platforms.
///
/// # Errors
///
/// Returns [`PathResolveError::NotFound`] or [`PathResolveError::Io`] if reading metadata or
/// traversing `canon_root` fails with a non-skippable error.
pub fn is_hardlinked_to_hidden_in_root(
    canon_root: &Path,
    canon_target: &Path,
    filter: &FileFilter,
) -> Result<bool, PathResolveError> {
    #[cfg(unix)]
    {
        matches_hidden_inode(canon_root, canon_target, filter)
    }
    #[cfg(not(unix))]
    {
        let _ = (canon_root, canon_target, filter);
        Ok(false)
    }
}

/// Canonicalizes `candidate` when it is a regular file inside `root` not matching `filter`
/// or sharing an inode with a hidden file.
#[must_use]
pub fn is_contained_regular_file(
    root: &Path,
    candidate: &Path,
    filter: &FileFilter,
) -> Option<PathBuf> {
    let canon_root = fs::canonicalize(root).ok()?;
    let canon = fs::canonicalize(candidate).ok()?;
    let rel = canon.strip_prefix(&canon_root).ok()?;
    for comp in rel.components() {
        if let Component::Normal(os) = comp
            && filter.is_filtered(&os.to_string_lossy())
        {
            return None;
        }
    }
    #[cfg(unix)]
    if matches_hidden_inode(&canon_root, &canon, filter).unwrap_or(true) {
        return None;
    }
    fs::metadata(&canon).ok()?.is_file().then_some(canon)
}

#[cfg(test)]
mod tests {
    use std::fs;

    use tempfile::TempDir;

    use super::*;

    #[test]
    fn file_filter_matches_go_cases_and_default_hidden_files() {
        struct Case {
            name: &'static str,
            filename: &'static str,
            prefix: &'static [&'static str],
            suffix: &'static [&'static str],
            exact: &'static [&'static str],
            want: bool,
        }

        let cases = [
            Case {
                name: "match prefix",
                filename: "test.txt",
                prefix: &["test"],
                suffix: &[],
                exact: &[],
                want: true,
            },
            Case {
                name: "match suffix",
                filename: "test.txt",
                prefix: &[],
                suffix: &[".txt"],
                exact: &[],
                want: true,
            },
            Case {
                name: "exact match",
                filename: "test.txt",
                prefix: &[],
                suffix: &[],
                exact: &["test.txt"],
                want: true,
            },
            Case {
                name: "no exact nor partial match",
                filename: "test.txt",
                prefix: &["test2"],
                suffix: &[".txt2"],
                exact: &["test.txt2"],
                want: false,
            },
        ];

        for case in cases {
            let filter = FileFilter::new()
                .with_config_prefix("")
                .with_forbidden_prefixes(case.prefix.iter().copied())
                .with_forbidden_suffixes(case.suffix.iter().copied())
                .with_forbidden_matches(case.exact.iter().copied());
            assert_eq!(
                filter.is_filtered(case.filename),
                case.want,
                "{}",
                case.name
            );
        }

        let default_filter = FileFilter::new();
        assert!(default_filter.is_filtered("_redirects"));
        assert!(default_filter.is_filtered("_redirections"));
        assert!(default_filter.is_filtered(".http-server"));
        assert!(default_filter.is_filtered(".http-server.yaml"));
        assert!(!default_filter.is_filtered("index.html"));

        // Case-insensitive matching for default hidden files and config prefix.
        assert!(default_filter.is_filtered("_Redirects"));
        assert!(default_filter.is_filtered("_REDIRECTIONS"));
        assert!(default_filter.is_filtered(".HTTP-SERVER"));
        assert!(default_filter.is_filtered(".Http-Server.YAML"));
        assert!(default_filter.is_path_filtered("/sub/_Redirects"));
        assert!(default_filter.is_path_filtered("/.HTTP-SERVER/secret.txt"));

        // Empty strings in extra lists never match arbitrary files.
        let empty_rules = FileFilter::new()
            .with_forbidden_prefixes([""])
            .with_forbidden_suffixes([""])
            .with_forbidden_matches([""]);
        assert!(!empty_rules.is_filtered("public.txt"));

        // Unicode case folding and case-insensitive custom rules.
        let custom_rules = FileFilter::new()
            .with_config_prefix("")
            .with_forbidden_prefixes(["PreFix"])
            .with_forbidden_suffixes([".BaK"])
            .with_forbidden_matches(["Secret.Env"]);
        assert!(custom_rules.is_filtered("prefix-file"));
        assert!(custom_rules.is_filtered("PREFIX-file"));
        assert!(custom_rules.is_filtered("dump.bak"));
        assert!(custom_rules.is_filtered("dump.BAK"));
        assert!(custom_rules.is_filtered("secret.env"));
        assert!(custom_rules.is_filtered("SECRET.ENV"));
        let long_s_filter = FileFilter::new().with_forbidden_prefixes(["\u{017f}ecret"]);
        assert!(long_s_filter.is_filtered("secret.txt"));
        assert!(long_s_filter.is_filtered("SECRET.txt"));
        let sigma_filter = FileFilter::new().with_forbidden_matches(["\u{03c2}ecret"]);
        assert!(sigma_filter.is_filtered("\u{03c3}ecret"));

        // Every path component is checked, not just the basename.
        assert!(default_filter.is_path_filtered("/_redirections"));
        assert!(default_filter.is_path_filtered("/nested/_redirects/info"));
        assert!(default_filter.is_path_filtered("/.http-server/secret.txt"));
        assert!(default_filter.is_path_filtered("/sub/.http-server.yaml"));
        assert!(default_filter.is_path_filtered("/sub/./index.html"));
        assert!(default_filter.is_path_filtered("/sub/../index.html"));
        assert!(!default_filter.is_path_filtered("/sub/index.html"));
    }

    #[test]
    fn resolve_contained_path_allows_valid_and_rejects_escape_missing_and_hidden() {
        let parent_dir = TempDir::new().unwrap();
        let outside_dir = TempDir::new().unwrap();
        let root = parent_dir.path().join("root");
        fs::create_dir_all(&root).unwrap();
        let root = root.as_path();
        let canon_root = fs::canonicalize(root).unwrap();

        fs::create_dir_all(root.join("sub")).unwrap();
        fs::write(root.join("sub/index.html"), b"ok").unwrap();
        fs::write(root.join(".http-server.yaml"), b"secret: true").unwrap();
        fs::write(root.join("_redirections"), b"/a /b 302").unwrap();
        fs::write(root.join("_redirects"), b"/c /d 301").unwrap();
        fs::write(outside_dir.path().join("outside.txt"), b"nope").unwrap();

        let resolved = resolve_contained_path(root, "/sub/index.html").unwrap();
        assert_eq!(resolved.path, canon_root.join("sub/index.html"));
        assert_eq!(resolved.rel_path, "sub/index.html");

        assert!(matches!(
            resolve_contained_path(root, "/sub/./index.html"),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path(root, "sub/../sub/index.html"),
            Err(PathResolveError::Escape)
        ));

        let root_resolved = resolve_contained_path(root, "/").unwrap();
        assert_eq!(root_resolved.path, canon_root);
        assert_eq!(root_resolved.rel_path, "");

        assert!(matches!(
            resolve_contained_path(root, "../outside.txt"),
            Err(PathResolveError::Escape)
        ));
        assert!(matches!(
            resolve_contained_path(root, "sub/../../outside.txt"),
            Err(PathResolveError::Escape)
        ));
        assert!(matches!(
            resolve_contained_path(root, "missing.txt"),
            Err(PathResolveError::NotFound)
        ));
        assert!(matches!(
            resolve_contained_path(root, ".http-server.yaml"),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path(root, "_redirections"),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path(root, "_redirects"),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path(root, "a\0b"),
            Err(PathResolveError::Forbidden)
        ));

        #[cfg(unix)]
        {
            use std::os::unix::fs::symlink;

            symlink(
                outside_dir.path().join("outside.txt"),
                root.join("escape-link.txt"),
            )
            .unwrap();
            symlink(root.join("sub/index.html"), root.join("internal-link.html")).unwrap();
            symlink(root.join(".http-server.yaml"), root.join("config-link.txt")).unwrap();
            symlink(root.join("_redirections"), root.join("redir-link.txt")).unwrap();
            fs::hard_link(
                root.join(".http-server.yaml"),
                root.join("config-hardlink.txt"),
            )
            .unwrap();
            fs::hard_link(root.join("_redirections"), root.join("redir-hardlink.txt")).unwrap();

            let internal = resolve_contained_path(root, "internal-link.html").unwrap();
            assert_eq!(internal.path, canon_root.join("sub/index.html"));
            assert_eq!(internal.rel_path, "sub/index.html");

            // Sibling directory sharing root's name prefix must not pass containment.
            let sibling_dir = parent_dir.path().join("root-sibling");
            fs::create_dir_all(&sibling_dir).unwrap();
            fs::write(sibling_dir.join("secret.txt"), b"sibling").unwrap();
            symlink(
                sibling_dir.join("secret.txt"),
                root.join("sibling-link.txt"),
            )
            .unwrap();
            assert!(matches!(
                resolve_contained_path(root, "sibling-link.txt"),
                Err(PathResolveError::Escape)
            ));

            assert!(matches!(
                resolve_contained_path(root, "escape-link.txt"),
                Err(PathResolveError::Escape)
            ));
            assert!(matches!(
                resolve_contained_path(root, "config-link.txt"),
                Err(PathResolveError::Forbidden)
            ));
            assert!(matches!(
                resolve_contained_path(root, "redir-link.txt"),
                Err(PathResolveError::Forbidden)
            ));
            assert!(matches!(
                resolve_contained_path(root, "config-hardlink.txt"),
                Err(PathResolveError::Forbidden)
            ));
            assert!(matches!(
                resolve_contained_path(root, "redir-hardlink.txt"),
                Err(PathResolveError::Forbidden)
            ));
        }
    }

    #[cfg(unix)]
    #[test]
    fn resolve_contained_path_ignores_cyclic_forbidden_symlink_and_blocks_subdir_hardlink() {
        use std::os::unix::fs::symlink;

        let dir = TempDir::new().unwrap();
        let root = dir.path();
        let canon_root = fs::canonicalize(root).unwrap();

        fs::write(root.join("index.html"), b"hello").unwrap();
        let loop_link = root.join(".http-server-loop");
        symlink(&loop_link, &loop_link).unwrap();

        let resolved = resolve_contained_path(root, "index.html")
            .expect("cyclic forbidden symlink must not break serving public files");
        assert_eq!(resolved.path, canon_root.join("index.html"));
        assert_eq!(resolved.rel_path, "index.html");

        let sub = root.join("sub");
        fs::create_dir_all(&sub).unwrap();
        fs::write(sub.join(".http-server.yaml"), b"secret: true").unwrap();
        fs::hard_link(sub.join(".http-server.yaml"), sub.join("public.txt")).unwrap();

        assert!(
            matches!(
                resolve_contained_path(root, "sub/public.txt"),
                Err(PathResolveError::Forbidden)
            ),
            "hardlink to hidden file in subdirectory must be rejected"
        );
    }

    #[test]
    fn resolve_contained_path_with_custom_filter() {
        let dir = TempDir::new().unwrap();
        let root = dir.path();
        let canon_root = fs::canonicalize(root).unwrap();

        fs::create_dir_all(root.join("sub")).unwrap();
        fs::write(root.join("public.txt"), b"ok").unwrap();
        fs::write(root.join("secret.env"), b"KEY=1").unwrap();
        fs::write(root.join("sub/private.bak"), b"backup").unwrap();
        fs::write(root.join(".custom-cfg.yaml"), b"cfg").unwrap();

        let filter = FileFilter::new()
            .with_config_prefix(".custom-cfg")
            .with_forbidden_suffixes([".bak"])
            .with_forbidden_matches(["secret.env"]);

        let ok = resolve_contained_path_with_filter(root, "public.txt", &filter).unwrap();
        assert_eq!(ok.path, canon_root.join("public.txt"));
        assert_eq!(ok.rel_path, "public.txt");

        assert!(matches!(
            resolve_contained_path_with_filter(root, "secret.env", &filter),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path_with_filter(root, "sub/private.bak", &filter),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            resolve_contained_path_with_filter(root, ".custom-cfg.yaml", &filter),
            Err(PathResolveError::Forbidden)
        ));

        #[cfg(unix)]
        {
            fs::hard_link(root.join("sub/private.bak"), root.join("sub/alias.txt")).unwrap();
            assert!(matches!(
                resolve_contained_path_with_filter(root, "sub/alias.txt", &filter),
                Err(PathResolveError::Forbidden)
            ));
        }
    }

    #[cfg(unix)]
    #[test]
    fn unified_resolver_handles_raw_bytes_cross_subdir_hardlinks_symlinks_and_exec_only_dirs() {
        use std::ffi::OsStr;
        use std::os::unix::ffi::OsStrExt;
        use std::os::unix::fs::{PermissionsExt, symlink};

        let dir = TempDir::new().unwrap();
        let root = dir.path();
        let canon_root = fs::canonicalize(root).unwrap();
        let sub = root.join("sub");
        let other = root.join("other");
        let hidden_dir = root.join(".HTTP-SERVER-SECRET");
        let exec_only = root.join("exec_only");
        fs::create_dir_all(&sub).unwrap();
        fs::create_dir_all(&other).unwrap();
        fs::create_dir_all(&hidden_dir).unwrap();
        fs::create_dir_all(&exec_only).unwrap();

        let raw_name = b"raw\xff.txt";
        fs::write(root.join(OsStr::from_bytes(raw_name)), b"bytes").unwrap();
        let resolved_raw =
            resolve_contained_path_bytes_with_filter(root, raw_name, &FileFilter::default())
                .unwrap();
        assert_eq!(resolved_raw, canon_root.join(OsStr::from_bytes(raw_name)));

        fs::write(sub.join("_Redirects"), b"/a /b 302").unwrap();
        fs::hard_link(sub.join("_Redirects"), other.join("public.txt")).unwrap();
        assert!(matches!(
            resolve_contained_path(root, "other/public.txt"),
            Err(PathResolveError::Forbidden)
        ));

        fs::write(hidden_dir.join("inside.txt"), b"hidden").unwrap();
        fs::hard_link(hidden_dir.join("inside.txt"), other.join("from-hidden.txt")).unwrap();
        assert!(matches!(
            resolve_contained_path(root, "other/from-hidden.txt"),
            Err(PathResolveError::Forbidden)
        ));

        // A hidden symlink pointing to a public file does not share its inode.
        fs::write(root.join("public.txt"), b"ok").unwrap();
        symlink(root.join("public.txt"), root.join(".http-server-link")).unwrap();
        assert_eq!(
            is_contained_regular_file(root, &root.join("public.txt"), &FileFilter::default()),
            Some(canon_root.join("public.txt"))
        );
        assert!(
            !is_hardlinked_to_hidden_in_root(
                &canon_root,
                &canon_root.join("public.txt"),
                &FileFilter::default(),
            )
            .unwrap()
        );
        assert!(
            is_hardlinked_to_hidden_in_root(
                &canon_root,
                &canon_root.join("other/from-hidden.txt"),
                &FileFilter::default(),
            )
            .unwrap()
        );

        fs::write(exec_only.join("solo.txt"), b"solo").unwrap();
        fs::set_permissions(&exec_only, fs::Permissions::from_mode(0o111)).unwrap();
        let solo = resolve_contained_path(root, "exec_only/solo.txt");
        fs::set_permissions(&exec_only, fs::Permissions::from_mode(0o755)).unwrap();
        assert_eq!(solo.unwrap().path, canon_root.join("exec_only/solo.txt"));
    }

    #[cfg(unix)]
    #[test]
    fn dt_unknown_dir_fallback_detects_real_dir_without_following_symlinks() {
        use std::ffi::CString;
        use std::os::unix::ffi::OsStrExt;
        use std::os::unix::fs::symlink;

        let dir = TempDir::new().unwrap();
        let root = dir.path();
        let real_dir = root.join("sub");
        let regular = root.join("file.txt");
        let dir_link = root.join("sub-link");
        let fifo = root.join("pipe");
        fs::create_dir(&real_dir).unwrap();
        fs::write(&regular, b"x").unwrap();
        symlink(&real_dir, &dir_link).unwrap();
        let c_fifo = CString::new(fifo.as_os_str().as_bytes()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(c_fifo.as_ptr(), 0o600) }, 0);

        // A FIFO's FileType has is_dir/is_file/is_symlink all false, exercising the DT_UNKNOWN path.
        let unknown_ft = fs::symlink_metadata(&fifo).unwrap().file_type();
        assert!(!unknown_ft.is_dir() && !unknown_ft.is_file() && !unknown_ft.is_symlink());

        let (is_dir, meta) = is_dir_with_metadata_fallback(Ok(unknown_ft), &real_dir).unwrap();
        assert!(is_dir);
        assert!(meta.is_some());

        let (link_is_dir, link_meta) =
            is_dir_with_metadata_fallback(Ok(unknown_ft), &dir_link).unwrap();
        assert!(!link_is_dir);
        assert!(link_meta.is_some());

        let (file_is_dir, file_meta) =
            is_dir_with_metadata_fallback(Ok(unknown_ft), &regular).unwrap();
        assert!(!file_is_dir);
        assert!(file_meta.is_some());

        let (err_is_dir, err_meta) =
            is_dir_with_metadata_fallback(Err(io::Error::other("unknown")), &real_dir).unwrap();
        assert!(err_is_dir);
        assert!(err_meta.is_some());

        let (missing_is_dir, missing_meta) =
            is_dir_with_metadata_fallback(Ok(unknown_ft), &root.join("vanished.txt")).unwrap();
        assert!(!missing_is_dir);
        assert!(missing_meta.is_none());

        assert!(matches!(
            is_dir_with_metadata_fallback(Ok(unknown_ft), &regular.join("child")),
            Err(PathResolveError::Io(_))
        ));
    }

    #[test]
    fn validate_request_segments_rejects_windows_backslashes_and_trailing_dots_or_spaces() {
        assert!(matches!(
            validate_request_segments(b"dir\\file.txt", true),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            validate_request_segments(b"file.txt.", true),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            validate_request_segments(b"dir /file.txt", true),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            validate_request_segments(b".. /secret.txt", true),
            Err(PathResolveError::Forbidden)
        ));
        assert!(matches!(
            validate_request_segments(b"C:/secret.txt", true),
            Err(PathResolveError::Forbidden)
        ));
        assert_eq!(
            validate_request_segments(b"sub/ok.txt", true).unwrap(),
            vec![b"sub".as_slice(), b"ok.txt".as_slice()]
        );
        // Unix allows literal backslashes and trailing dots/spaces in filenames.
        assert_eq!(
            validate_request_segments(b"a\\b/file. ", false).unwrap(),
            vec![b"a\\b".as_slice(), b"file. ".as_slice()]
        );
    }

    #[cfg(unix)]
    #[test]
    fn open_and_verify_entry_detects_post_open_swap_and_hidden_identity() {
        use std::os::unix::fs::MetadataExt;

        let dir = TempDir::new().unwrap();
        let file_a = dir.path().join("a.txt");
        let file_b = dir.path().join("b.txt");
        fs::write(&file_a, b"public").unwrap();
        fs::write(&file_b, b"swapped").unwrap();
        let meta_a = fs::metadata(&file_a).unwrap();
        let meta_b = fs::metadata(&file_b).unwrap();
        #[allow(clippy::useless_conversion)]
        let raw_a = unix_fs::RawStat {
            dev: meta_a.dev(),
            ino: meta_a.ino(),
            mode: u32::from(libc::S_IFREG),
        };
        #[allow(clippy::useless_conversion)]
        let raw_b = unix_fs::RawStat {
            dev: meta_b.dev(),
            ino: meta_b.ino(),
            mode: u32::from(libc::S_IFREG),
        };
        let filter = FileFilter::new();

        // Swapped file between pre-stat and open must be rejected.
        let swapped = open_and_verify_entry(
            || {
                Ok(unix_fs::RawStat {
                    dev: raw_a.dev,
                    ino: raw_a.ino,
                    mode: raw_a.mode,
                })
            },
            || fs::File::open(&file_b).map_err(map_io_err),
            |f| f.metadata().map_err(map_io_err),
            |_| Ok(false),
            &filter,
        );
        assert!(
            matches!(swapped, Err(PathResolveError::Forbidden)),
            "expected Forbidden on post-open swap"
        );

        // Matching file whose identity is explicitly hidden must be rejected even with nlink == 1.
        let hidden_filter =
            FileFilter::new().with_hidden_identities([(meta_b.dev(), meta_b.ino())]);
        let hidden = open_and_verify_entry(
            || {
                Ok(unix_fs::RawStat {
                    dev: raw_b.dev,
                    ino: raw_b.ino,
                    mode: raw_b.mode,
                })
            },
            || fs::File::open(&file_b).map_err(map_io_err),
            |f| f.metadata().map_err(map_io_err),
            |_| Ok(false),
            &hidden_filter,
        );
        assert!(
            matches!(hidden, Err(PathResolveError::Forbidden)),
            "expected Forbidden on explicitly hidden inode"
        );

        // Renamed single-link file with hidden identity is also blocked via open_contained_bytes.
        assert!(matches!(
            hidden_filter.open_contained_bytes(dir.path(), b"b.txt"),
            Err(PathResolveError::Forbidden)
        ));
        assert!(
            hidden_filter
                .open_contained_bytes(dir.path(), b"a.txt")
                .is_ok()
        );
    }

    #[cfg(unix)]
    #[test]
    fn custom_not_found_outside_root_enforces_root_rules_and_symlink_semantics() {
        use std::os::unix::fs::symlink;

        let root_dir = TempDir::new().unwrap();
        let outside_dir = TempDir::new().unwrap();
        let root = root_dir.path();
        let outside = outside_dir.path();

        fs::create_dir_all(root.join(".http-server")).unwrap();
        fs::write(root.join(".http-server/note.html"), b"hidden note").unwrap();
        fs::create_dir_all(root.join("dir")).unwrap();
        fs::write(outside.join("secret.html"), b"outside secret").unwrap();
        symlink(outside.join("secret.html"), root.join("dir/escape")).unwrap();

        let filter = FileFilter::new();
        let custom = outside.join("custom404.html");
        fs::write(&custom, b"ok 404").unwrap();
        assert!(filter.open_custom_not_found(root, &custom).is_ok());

        // Swapping outside-root custom 404 to a symlink into a hidden directory inside root must fail.
        fs::remove_file(&custom).unwrap();
        symlink(root.join(".http-server/note.html"), &custom).unwrap();
        assert!(
            matches!(
                filter.open_custom_not_found(root, &custom),
                Err(PathResolveError::Forbidden)
            ),
            "expected Forbidden when outside custom 404 points into hidden dir inside root"
        );

        // Swapping outside-root custom 404 to a symlink entering root then escaping out must fail.
        fs::remove_file(&custom).unwrap();
        symlink(root.join("dir/escape"), &custom).unwrap();
        assert!(
            matches!(
                filter.open_custom_not_found(root, &custom),
                Err(PathResolveError::Escape)
            ),
            "expected Escape when outside custom 404 enters root and escapes"
        );

        // Lexical clean_absolute must not collapse `symdir/..` before symlink expansion.
        fs::write(outside.join("decoy.html"), b"decoy").unwrap();
        symlink(root.join(".http-server"), outside.join("symdir")).unwrap();
        let sym_dotdot = outside.join("symdir").join("..").join("decoy.html");
        assert!(
            matches!(
                filter.open_custom_not_found(root, &sym_dotdot),
                Err(PathResolveError::Forbidden)
            ),
            "expected Forbidden when symdir points into hidden dir inside root"
        );

        // Trailing slash on a symlink target targeting a regular file must fail with NotFound.
        fs::write(root.join("regular.txt"), b"plain").unwrap();
        symlink("regular.txt/", root.join("trailing-file-link")).unwrap();
        assert!(
            matches!(
                filter.open_contained_bytes(root, b"trailing-file-link"),
                Err(PathResolveError::NotFound)
            ),
            "expected NotFound for symlink with trailing slash pointing to regular file"
        );
    }

    #[cfg(unix)]
    #[test]
    fn symlink_loop_returns_forbidden_and_file_traversal_returns_not_found() {
        use std::os::unix::fs::symlink;

        let dir = TempDir::new().unwrap();
        let root = dir.path();
        fs::write(root.join("regular.txt"), b"plain").unwrap();
        symlink("loop-b", root.join("loop-a")).unwrap();
        symlink("loop-a", root.join("loop-b")).unwrap();

        let filter = FileFilter::new();
        assert!(
            matches!(
                filter.open_contained_bytes(root, b"loop-a"),
                Err(PathResolveError::Forbidden)
            ),
            "symlink loop exceeding MAX_SYMLINK_DEPTH must return Forbidden"
        );
        assert!(
            matches!(
                filter.open_contained_bytes(root, b"regular.txt/child"),
                Err(PathResolveError::NotFound)
            ),
            "traversing through a regular file must return NotFound"
        );
    }

    #[cfg(unix)]
    #[test]
    fn custom_not_found_allows_parent_above_root_and_rejects_in_root_escapes() {
        use std::os::unix::fs::symlink;

        let parent_dir = TempDir::new().unwrap();
        let root = parent_dir.path().join("served");
        let outside = parent_dir.path().join("outside");
        fs::create_dir_all(root.join(".http-server")).unwrap();
        fs::create_dir_all(root.join("sub")).unwrap();
        fs::create_dir_all(outside.join("sub")).unwrap();

        let parent_404 = parent_dir.path().join("404.html");
        fs::write(&parent_404, b"parent 404").unwrap();
        fs::write(outside.join("target.html"), b"outside target").unwrap();
        fs::write(root.join(".http-server/note.html"), b"hidden note").unwrap();
        symlink("../outside/sub", root.join("escape")).unwrap();
        symlink(
            root.join(".http-server/note.html"),
            outside.join("to-hidden.html"),
        )
        .unwrap();

        let filter = FileFilter::new();

        let (_, _, resolved) = filter
            .open_custom_not_found(&root, &root.join("../404.html"))
            .expect("custom 404 at <served_root>/../404.html must succeed");
        assert_eq!(resolved, fs::canonicalize(&parent_404).unwrap());

        // Relative ../404.html from cwd == served_root and ../../404.html from cwd == served_root/sub.
        let rel_from_root = raw_absolute_path_from(&root, Path::new("../404.html"));
        let (_, _, resolved_rel) = open_custom_not_found_unix_abs(&root, &rel_from_root, &filter)
            .expect("relative ../404.html from served_root cwd must succeed");
        assert_eq!(resolved_rel, fs::canonicalize(&parent_404).unwrap());

        let rel_from_sub = raw_absolute_path_from(&root.join("sub"), Path::new("../../404.html"));
        let (_, _, resolved_sub) = open_custom_not_found_unix_abs(&root, &rel_from_sub, &filter)
            .expect("relative ../../404.html from served_root/sub cwd must succeed");
        assert_eq!(resolved_sub, fs::canonicalize(&parent_404).unwrap());

        // Relative escape/../target.html from cwd == served_root must still fail with Escape.
        let rel_escape = raw_absolute_path_from(&root, Path::new("escape/../target.html"));
        assert!(
            matches!(
                open_custom_not_found_unix_abs(&root, &rel_escape, &filter),
                Err(PathResolveError::Escape)
            ),
            "relative escape/../target.html from served_root cwd must return Escape"
        );

        assert!(
            matches!(
                filter.open_custom_not_found(&root, &root.join("escape/../target.html")),
                Err(PathResolveError::Escape)
            ),
            "symlink inside served_root followed by .. must return Escape"
        );
        assert!(
            matches!(
                filter.open_custom_not_found(&root, &root.join("sub/../../404.html")),
                Err(PathResolveError::Escape)
            ),
            "escaping served_root after descending into a child dir must return Escape"
        );
        assert!(
            matches!(
                filter.open_custom_not_found(&root, &outside.join("to-hidden.html")),
                Err(PathResolveError::Forbidden)
            ),
            "outside symlink entering hidden dir inside served_root must return Forbidden"
        );

        // Non-NotFound error opening served_root (e.g. ENOTDIR when served_root is a file)
        // must fail closed instead of silently disabling containment checks.
        let not_a_dir = outside.join("regular-file");
        fs::write(&not_a_dir, b"file").unwrap();
        assert!(
            matches!(
                filter.open_custom_not_found(&not_a_dir, &parent_404),
                Err(PathResolveError::Io(_))
            ),
            "non-NotFound error opening served_root must fail closed"
        );
        assert!(
            filter
                .open_custom_not_found(&parent_dir.path().join("missing-root"), &parent_404)
                .is_ok(),
            "missing served_root (NotFound) still allows outside custom 404"
        );
    }

    #[cfg(unix)]
    #[test]
    fn custom_not_found_non_unix_blocks_multi_hop_symlinks_and_allows_parent_404() {
        use std::os::unix::fs::symlink;

        let parent_dir = TempDir::new().unwrap();
        let root = parent_dir.path().join("served");
        let outside = parent_dir.path().join("outside");
        fs::create_dir_all(root.join(".http-server")).unwrap();
        fs::create_dir_all(root.join("dir")).unwrap();
        fs::create_dir_all(outside.join("sub")).unwrap();

        let parent_404 = parent_dir.path().join("404.html");
        fs::write(&parent_404, b"parent 404").unwrap();
        fs::write(root.join(".http-server/note.html"), b"hidden note").unwrap();
        fs::write(outside.join("secret.html"), b"secret").unwrap();
        fs::write(outside.join("target.html"), b"target").unwrap();

        symlink(outside.join("secret.html"), root.join("dir/escape")).unwrap();
        symlink("../outside/sub", root.join("escape")).unwrap();

        // 2-hop symlink into hidden dir inside served_root.
        let hop2_hidden = outside.join("hop2-hidden");
        let hop1_hidden = outside.join("hop1-hidden");
        symlink(root.join(".http-server/note.html"), &hop2_hidden).unwrap();
        symlink(&hop2_hidden, &hop1_hidden).unwrap();

        // 2-hop symlink entering served_root then escaping via root/dir/escape.
        let hop2_escape = outside.join("hop2-escape");
        let hop1_escape = outside.join("hop1-escape");
        symlink(root.join("dir/escape"), &hop2_escape).unwrap();
        symlink(&hop2_escape, &hop1_escape).unwrap();

        // Symlink loop.
        let loop_a = outside.join("loop-a");
        let loop_b = outside.join("loop-b");
        symlink(&loop_b, &loop_a).unwrap();
        symlink(&loop_a, &loop_b).unwrap();

        let filter = FileFilter::new();

        let (_, _, resolved) =
            open_custom_not_found_non_unix(&root, &root.join("../404.html"), &filter)
                .expect("non-unix walker must allow <served_root>/../404.html");
        assert_eq!(resolved, fs::canonicalize(&parent_404).unwrap());

        let rel_abs = resolve_non_unix_abs_page(&root, Path::new("../404.html"));
        assert!(
            open_custom_not_found_non_unix_abs(&root, &rel_abs, &filter).is_ok(),
            "non-unix walker must allow relative ../404.html from served_root cwd"
        );

        assert!(
            matches!(
                open_custom_not_found_non_unix(&root, &hop1_hidden, &filter),
                Err(PathResolveError::Forbidden)
            ),
            "2-hop symlink into hidden dir inside served_root must return Forbidden"
        );
        assert!(
            matches!(
                open_custom_not_found_non_unix(&root, &hop1_escape, &filter),
                Err(PathResolveError::Escape)
            ),
            "2-hop symlink entering served_root and escaping must return Escape"
        );
        assert!(
            matches!(
                open_custom_not_found_non_unix(&root, &root.join("escape/../target.html"), &filter),
                Err(PathResolveError::Escape)
            ),
            "in-root symlink escaping via .. must return Escape on non-unix walker"
        );
        assert!(
            matches!(
                open_custom_not_found_non_unix(&root, &loop_a, &filter),
                Err(PathResolveError::Forbidden)
            ),
            "symlink loop exceeding MAX_SYMLINK_DEPTH must return Forbidden"
        );
    }

    #[test]
    fn open_contained_entry_uses_dir_fallback_only_for_directories() {
        let dir = TempDir::new().unwrap();
        let file_path = dir.path().join("doc.txt");
        fs::write(&file_path, b"hello").unwrap();

        let opened = open_contained_entry_with(&file_path, fs::File::open, |_| {
            panic!("directory fallback must not run for readable regular files")
        });
        assert!(opened.is_ok());

        let file_denied = open_contained_entry_with(
            &file_path,
            |_| Err(io::Error::from(io::ErrorKind::PermissionDenied)),
            |_| panic!("directory fallback must not run for regular files"),
        );
        assert_eq!(
            file_denied.unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );

        let dir_missing = open_contained_entry_with(
            dir.path(),
            |_| Err(io::Error::from(io::ErrorKind::NotFound)),
            |_| panic!("directory fallback must not run for non-PermissionDenied errors"),
        );
        assert_eq!(dir_missing.unwrap_err().kind(), io::ErrorKind::NotFound);

        let mut dir_fallback_called = false;
        let dir_opened = open_contained_entry_with(
            dir.path(),
            |_| Err(io::Error::from(io::ErrorKind::PermissionDenied)),
            |p| {
                dir_fallback_called = true;
                open_dir_entry(p)
            },
        );
        assert!(dir_fallback_called);
        assert!(dir_opened.unwrap().metadata().unwrap().is_dir());

        let swapped_to_file = open_contained_entry_with(
            dir.path(),
            |_| Err(io::Error::from(io::ErrorKind::PermissionDenied)),
            |_| fs::File::open(&file_path),
        );
        assert_eq!(
            swapped_to_file.unwrap_err().kind(),
            io::ErrorKind::PermissionDenied
        );
    }
}
