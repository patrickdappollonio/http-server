//! Server configuration, validation rules, and startup output formatting.

use std::collections::VecDeque;
use std::fmt;
use std::fs;
use std::io;
use std::path::{Component, Path, PathBuf};
use std::sync::{Arc, LazyLock};

use http::StatusCode;
use regex::Regex;
use thiserror::Error;

use crate::common;
#[cfg(unix)]
use crate::http_util::{FileFilter, PathResolveError, is_hardlinked_to_hidden_in_root};

/// Default server version from package metadata.
pub const VERSION: &str = env!("CARGO_PKG_VERSION");

/// Default configuration file base name searched in the working directory.
pub const CONFIG_FILE_PREFIX: &str = ".http-server";

const STARTUP_PREFIX: &str = " >";
const WARN_PREFIX: &str = "[WARNING] >>> ";
const REPOSITORY_URL: &str = "https://github.com/patrickdappollonio/http-server/";
const MIN_JWT_KEY_LEN: usize = 32;
const MAX_TITLE_CHARS: usize = 100;
const MAX_BANNER_CHARS: usize = 1000;
const MIN_PORT: i64 = 1;
const MAX_PORT: i64 = 65535;
const MAX_SYMLINK_DEPTH: usize = 40;

// `(?-u)` keeps `\w` ASCII-only to match Go's RE2 `^/[\w\-\_]+(/[\w\-\_]+)*/$`.
static PATH_PREFIX_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"(?-u)^/[\w-]+(/[\w-]+)*/$").expect("path prefix regex must compile")
});

/// Error returned when validating a [`Config`].
#[derive(Debug, Error)]
#[error("{message}")]
pub struct ConfigError {
    message: String,
}

impl ConfigError {
    fn new(message: impl Into<String>) -> Self {
        Self {
            message: message.into(),
        }
    }
}

/// Keeps an opened configuration file descriptor alive while preserving `Config` traits.
#[derive(Clone)]
pub struct ConfigFileHandle(pub Arc<std::fs::File>);

impl fmt::Debug for ConfigFileHandle {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("<open file>")
    }
}

impl PartialEq for ConfigFileHandle {
    fn eq(&self, _other: &Self) -> bool {
        true
    }
}

impl Eq for ConfigFileHandle {}

/// Complete server configuration matching the Go v2.10.3 `Server` fields.
#[derive(Clone, PartialEq, Eq)]
pub struct Config {
    pub port: i64,
    pub path: String,
    pub path_prefix: String,
    pub page_title: String,
    pub banner_markdown: String,
    pub disable_directory_list: bool,
    pub custom_not_found_page: String,
    pub custom_not_found_status_code: i64,
    pub username: String,
    pub password: String,
    pub cors_enabled: bool,
    pub hide_links: bool,
    pub etag_disabled: bool,
    pub etag_max_size: String,
    pub etag_max_size_bytes: i64,
    pub gzip_enabled: bool,
    pub disable_cache_buster: bool,
    pub disable_markdown: bool,
    pub markdown_before_dir: bool,
    pub markdown_allow_html: bool,
    pub hide_files_in_markdown: bool,
    pub full_markdown_render: bool,
    pub disable_redirects: bool,
    pub jwt_signing_key: String,
    pub validate_timed_jwt: bool,
    pub custom_css: String,
    pub config_file_prefix: String,
    pub version: String,
    pub force_download_extensions: Vec<String>,
    pub skip_force_download_files: Vec<String>,
    pub loaded_config_path: Option<PathBuf>,
    pub loaded_config_identity: Option<(u64, u64)>,
    pub loaded_config_handle: Option<ConfigFileHandle>,
    pub startup_warnings: Vec<String>,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            port: 5000,
            path: "./".to_owned(),
            path_prefix: "/".to_owned(),
            page_title: String::new(),
            banner_markdown: String::new(),
            disable_directory_list: false,
            custom_not_found_page: String::new(),
            custom_not_found_status_code: 0,
            username: String::new(),
            password: String::new(),
            cors_enabled: false,
            hide_links: false,
            etag_disabled: false,
            etag_max_size: "5M".to_owned(),
            etag_max_size_bytes: 0,
            gzip_enabled: false,
            disable_cache_buster: false,
            disable_markdown: false,
            markdown_before_dir: false,
            markdown_allow_html: false,
            hide_files_in_markdown: false,
            full_markdown_render: false,
            disable_redirects: false,
            jwt_signing_key: String::new(),
            validate_timed_jwt: false,
            custom_css: String::new(),
            config_file_prefix: CONFIG_FILE_PREFIX.to_owned(),
            version: VERSION.to_owned(),
            force_download_extensions: Vec::new(),
            skip_force_download_files: Vec::new(),
            loaded_config_path: None,
            loaded_config_identity: None,
            loaded_config_handle: None,
            startup_warnings: Vec::new(),
        }
    }
}

impl fmt::Debug for Config {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Config")
            .field("port", &self.port)
            .field("path", &self.path)
            .field("path_prefix", &self.path_prefix)
            .field("page_title", &self.page_title)
            .field("banner_markdown", &self.banner_markdown)
            .field("disable_directory_list", &self.disable_directory_list)
            .field("custom_not_found_page", &self.custom_not_found_page)
            .field(
                "custom_not_found_status_code",
                &self.custom_not_found_status_code,
            )
            .field("username", &self.username)
            .field("password", &redact_secret(&self.password))
            .field("cors_enabled", &self.cors_enabled)
            .field("hide_links", &self.hide_links)
            .field("etag_disabled", &self.etag_disabled)
            .field("etag_max_size", &self.etag_max_size)
            .field("etag_max_size_bytes", &self.etag_max_size_bytes)
            .field("gzip_enabled", &self.gzip_enabled)
            .field("disable_cache_buster", &self.disable_cache_buster)
            .field("disable_markdown", &self.disable_markdown)
            .field("markdown_before_dir", &self.markdown_before_dir)
            .field("markdown_allow_html", &self.markdown_allow_html)
            .field("hide_files_in_markdown", &self.hide_files_in_markdown)
            .field("full_markdown_render", &self.full_markdown_render)
            .field("disable_redirects", &self.disable_redirects)
            .field("jwt_signing_key", &redact_secret(&self.jwt_signing_key))
            .field("validate_timed_jwt", &self.validate_timed_jwt)
            .field("custom_css", &self.custom_css)
            .field("config_file_prefix", &self.config_file_prefix)
            .field("version", &self.version)
            .field("force_download_extensions", &self.force_download_extensions)
            .field("skip_force_download_files", &self.skip_force_download_files)
            .field("loaded_config_path", &self.loaded_config_path)
            .field("loaded_config_identity", &self.loaded_config_identity)
            .field("loaded_config_handle", &self.loaded_config_handle)
            .field("startup_warnings", &self.startup_warnings)
            .finish()
    }
}

impl Config {
    /// Creates a new configuration populated with defaults.
    #[must_use]
    pub fn new() -> Self {
        Self::default()
    }

    /// Reports whether both basic-auth username and password are set.
    #[must_use]
    pub fn is_basic_auth_enabled(&self) -> bool {
        !self.username.is_empty() && !self.password.is_empty()
    }

    /// Returns the URL path for the custom CSS file, incorporating `path_prefix`.
    #[must_use]
    pub fn custom_css_url(&self) -> String {
        if self.custom_css.is_empty() {
            return String::new();
        }

        let relative = strip_root_prefix(Path::new(&self.path), Path::new(&self.custom_css))
            .unwrap_or_else(|| self.custom_css.clone());
        let trimmed = relative.strip_prefix('/').unwrap_or(&relative);
        let mut css = if self.path_prefix.is_empty() {
            trimmed.to_owned()
        } else {
            common::posix_path_join([self.path_prefix.as_str(), trimmed])
        };

        if !css.starts_with('/') {
            css.insert(0, '/');
        }

        css
    }

    /// Validates all configuration fields and populates `etag_max_size_bytes`.
    ///
    /// # Errors
    ///
    /// Returns [`ConfigError`] describing the first or all validation failures.
    pub fn validate(&mut self) -> Result<(), ConfigError> {
        if self.validate_timed_jwt && self.jwt_signing_key.is_empty() {
            return Err(ConfigError::new(
                "ensure-unexpired-jwt requires a non-empty jwt-key",
            ));
        }

        if self.custom_not_found_status_code != 0 && self.custom_not_found_page.is_empty() {
            return Err(ConfigError::new(
                "unable to set custom 404 status code if no custom page was set",
            ));
        }

        if !self.custom_not_found_page.is_empty() {
            self.validate_custom_not_found_page()?;
        }

        if self.custom_not_found_status_code != 0
            && http_status_text(self.custom_not_found_status_code).is_none()
        {
            return Err(ConfigError::new(format!(
                "unsupported custom not found status code: {}",
                self.custom_not_found_status_code
            )));
        }

        if self.etag_max_size.is_empty() {
            return Err(ConfigError::new(
                "etag max size is required: set it with --etag-max-size",
            ));
        }

        let resolved_custom_css = if !self.custom_css.is_empty() {
            Some(self.validate_custom_css()?)
        } else {
            None
        };

        let size = common::parse_size(&self.etag_max_size)
            .map_err(|err| ConfigError::new(format!("unable to parse ETag max size: {err}")))?;

        let errors = self.validate_fields(resolved_custom_css.as_deref());
        if !errors.is_empty() {
            return Err(ConfigError::new(format_multi_error(&errors)));
        }

        if let Some(resolved) = resolved_custom_css {
            let resolved_str = resolved.to_string_lossy().into_owned();
            if resolved_str != self.custom_css {
                for entry in &mut self.skip_force_download_files {
                    if *entry == self.custom_css {
                        *entry = resolved_str.clone();
                    }
                }
                self.custom_css = resolved_str;
            }
        }
        self.etag_max_size_bytes = size;
        Ok(())
    }

    fn validate_custom_not_found_page(&self) -> Result<(), ConfigError> {
        let custom_404 = Path::new(&self.custom_not_found_page);
        let served_root = Path::new(&self.path);
        let page = shown("custom-404", &self.custom_not_found_page);
        let private_err = || {
            ConfigError::new(format!(
                "custom not found file {page} cannot reference a hidden or private name (such as a configuration, redirections, or hidden file)"
            ))
        };
        let process_err = |err: io::Error| {
            if may_hold_secret(&self.custom_not_found_page) {
                ConfigError::new(format!("unable to process custom 404 page at {page}"))
            } else {
                ConfigError::new(format!(
                    "unable to process custom 404 page at {page}: {err}"
                ))
            }
        };

        if lexical_path_is_private(
            custom_404,
            served_root,
            PrivatePathScope::ServedRootOrCwd,
            &self.config_file_prefix,
        ) {
            return Err(private_err());
        }

        let meta = match fs::metadata(custom_404) {
            Ok(meta) if !meta.is_file() => {
                return Err(ConfigError::new(format!(
                    "custom not found file {page} is not a regular file"
                )));
            }
            Ok(meta) => meta,
            Err(err) if err.kind() == io::ErrorKind::NotFound => {
                return Err(ConfigError::new(format!(
                    "custom not found file {page} does not exist"
                )));
            }
            Err(err) => return Err(process_err(err)),
        };

        let resolved_root = if self.path.is_empty() {
            None
        } else {
            match resolve_served_root(served_root) {
                Ok(root) => Some(root),
                Err(err) if err.kind() == io::ErrorKind::NotFound => None,
                Err(err) => {
                    return Err(path_resolution_error(
                        "server path",
                        "path",
                        &self.path,
                        &err,
                    ));
                }
            }
        };

        let inside_served_root = !self.path.is_empty()
            && (is_lexical_subpath(served_root, custom_404)
                || matches!(
                    resolved_root.as_ref(),
                    Some(ServedRoot::Canonical(canon_root))
                        if is_canonical_ancestor_in_root(custom_404, canon_root)
                ));
        let outside_err = || {
            ConfigError::new(format!(
                "custom not found file {page} is outside the server's path {}: symlinks inside the served folder cannot escape it",
                shown("path", &self.path)
            ))
        };

        let (resolved_target, root_path_for_checks) = match resolved_root.as_ref() {
            Some(ServedRoot::Lexical(abs_root)) if inside_served_root => {
                let target = match resolve_below_root(abs_root, custom_404) {
                    Ok(path) => path,
                    Err(ResolveBelowError::OutsideRoot) => return Err(outside_err()),
                    Err(ResolveBelowError::Io(err)) => return Err(process_err(err)),
                };
                if path_is_private_under_root(&target, abs_root, &self.config_file_prefix) {
                    return Err(private_err());
                }
                (target, Some(abs_root.as_path()))
            }
            Some(ServedRoot::Canonical(canon_root)) => {
                let canon = fs::canonicalize(custom_404).map_err(process_err)?;
                if inside_served_root && !canon.starts_with(canon_root) {
                    return Err(outside_err());
                }
                if canonical_path_is_private(
                    &canon,
                    Some(canon_root),
                    PrivatePathScope::ServedRootOrCwd,
                    &self.config_file_prefix,
                )? {
                    return Err(private_err());
                }
                (canon, Some(canon_root.as_path()))
            }
            Some(ServedRoot::Lexical(abs_root)) => {
                let canon = fs::canonicalize(custom_404).map_err(process_err)?;
                if canonical_path_is_private(
                    &canon,
                    Some(abs_root),
                    PrivatePathScope::ServedRootOrCwd,
                    &self.config_file_prefix,
                )? {
                    return Err(private_err());
                }
                (canon, Some(abs_root.as_path()))
            }
            None => {
                let canon = fs::canonicalize(custom_404).map_err(process_err)?;
                if canonical_path_is_private(
                    &canon,
                    None,
                    PrivatePathScope::ServedRootOrCwd,
                    &self.config_file_prefix,
                )? {
                    return Err(private_err());
                }
                (canon, None)
            }
        };

        #[cfg(unix)]
        if is_hardlinked_to_private_file(
            &resolved_target,
            Some(custom_404),
            &meta,
            root_path_for_checks,
            PrivatePathScope::ServedRootOrCwd,
            &self.config_file_prefix,
        )
        .map_err(process_err)?
        {
            return Err(private_err());
        }
        #[cfg(not(unix))]
        let _ = (&resolved_target, &meta, root_path_for_checks);

        Ok(())
    }

    fn validate_custom_css(&self) -> Result<PathBuf, ConfigError> {
        let served_root = Path::new(&self.path);
        let raw_css = Path::new(&self.custom_css);
        let css_shown = shown("custom-css-file", &self.custom_css);
        let path_shown = shown("path", &self.path);
        let private_err = || {
            ConfigError::new(format!(
                "custom css file {css_shown} cannot reference a hidden or private name (such as a configuration, redirections, or hidden file)"
            ))
        };
        let outside_err = || {
            ConfigError::new(format!(
                "css file path {css_shown} is outside the server's path {path_shown}: it must be served from the server itself"
            ))
        };
        let resolve_err = |err: io::Error| {
            if may_hold_secret(&self.custom_css) {
                ConfigError::new(format!("unable to resolve custom-css-file {css_shown}"))
            } else {
                ConfigError::new(format!(
                    "unable to resolve custom-css-file {css_shown}: {err}"
                ))
            }
        };

        if lexical_path_is_private(
            raw_css,
            served_root,
            PrivatePathScope::ServedRootOnly,
            &self.config_file_prefix,
        ) {
            return Err(private_err());
        }

        let resolved = resolve_custom_css_path(served_root, raw_css);
        if lexical_path_is_private(
            &resolved,
            served_root,
            PrivatePathScope::ServedRootOnly,
            &self.config_file_prefix,
        ) {
            return Err(private_err());
        }

        if !is_file_in_path(served_root, &resolved) {
            return Err(outside_err());
        }

        let resolved_root = resolve_served_root(served_root)
            .map_err(|err| path_resolution_error("server path", "path", &self.path, &err))?;

        let (resolved_target, root_path) = match &resolved_root {
            ServedRoot::Canonical(canon_root) => {
                let canon = fs::canonicalize(&resolved).map_err(resolve_err)?;
                if !canon.starts_with(canon_root) {
                    return Err(outside_err());
                }
                if canonical_path_is_private(
                    &canon,
                    Some(canon_root),
                    PrivatePathScope::ServedRootOnly,
                    &self.config_file_prefix,
                )? {
                    return Err(private_err());
                }
                (canon, canon_root.as_path())
            }
            ServedRoot::Lexical(abs_root) => {
                let target = match resolve_below_root(abs_root, &resolved) {
                    Ok(path) => path,
                    Err(ResolveBelowError::OutsideRoot) => return Err(outside_err()),
                    Err(ResolveBelowError::Io(err)) => return Err(resolve_err(err)),
                };
                if path_is_private_under_root(&target, abs_root, &self.config_file_prefix) {
                    return Err(private_err());
                }
                (target, abs_root.as_path())
            }
        };

        #[cfg(unix)]
        {
            let meta = fs::metadata(&resolved_target).map_err(resolve_err)?;
            if meta.is_file()
                && is_hardlinked_to_private_file(
                    &resolved_target,
                    Some(&resolved),
                    &meta,
                    Some(root_path),
                    PrivatePathScope::ServedRootOnly,
                    &self.config_file_prefix,
                )
                .map_err(resolve_err)?
            {
                return Err(private_err());
            }
        }
        let safe_path = resolved_target
            .strip_prefix(root_path)
            .map(|rel| served_root.join(rel))
            .unwrap_or(resolved_target);
        Ok(safe_path)
    }

    fn validate_fields(&self, resolved_custom_css: Option<&Path>) -> Vec<String> {
        let mut errors = Vec::new();

        if self.port == 0 {
            errors.push(field_error("port", "required", "", &self.port.to_string()));
        } else if self.port < MIN_PORT {
            errors.push(field_error(
                "port",
                "min",
                &MIN_PORT.to_string(),
                &self.port.to_string(),
            ));
        } else if self.port > MAX_PORT {
            errors.push(field_error(
                "port",
                "max",
                &MAX_PORT.to_string(),
                &self.port.to_string(),
            ));
        }

        if self.path.is_empty() {
            errors.push(field_error("path", "required", "", &self.path));
        } else if !fs::metadata(&self.path).is_ok_and(|meta| meta.is_dir()) {
            errors.push(field_error("path", "dir", "", &self.path));
        } else if let Err(err) = fs::read_dir(&self.path) {
            let suffix = if may_hold_secret(&self.path) {
                String::new()
            } else {
                format!(": {err}")
            };
            errors.push(format!(
                "Parameter \"path\" is invalid: directory {} cannot be opened or read{suffix}",
                shown("path", &self.path)
            ));
        }

        if !self.path_prefix.is_empty() && !is_valid_path_prefix(&self.path_prefix) {
            errors.push(field_error(
                "pathprefix",
                "ispathprefix",
                "",
                &self.path_prefix,
            ));
        }

        if !self.page_title.is_empty() && self.page_title.chars().count() > MAX_TITLE_CHARS {
            errors.push(field_error(
                "title",
                "max",
                &MAX_TITLE_CHARS.to_string(),
                &self.page_title,
            ));
        }

        if !self.banner_markdown.is_empty()
            && self.banner_markdown.chars().count() > MAX_BANNER_CHARS
        {
            errors.push(field_error(
                "banner",
                "max",
                &MAX_BANNER_CHARS.to_string(),
                &self.banner_markdown,
            ));
        }

        if !self.username.is_empty() && self.password.is_empty() {
            errors.push(field_error("password", "required_with", "username", ""));
        }

        if self.username.is_empty() && !self.password.is_empty() {
            errors.push(field_error("username", "required_with", "password", ""));
        }

        if !self.username.is_empty() && !self.jwt_signing_key.is_empty() {
            errors.push(field_error(
                "username",
                "excluded_with",
                "JWTSigningKey",
                redact_secret(&self.username),
            ));
        }

        if !self.password.is_empty() && !self.jwt_signing_key.is_empty() {
            errors.push(field_error(
                "password",
                "excluded_with",
                "JWTSigningKey",
                redact_secret(&self.password),
            ));
        }

        if !self.jwt_signing_key.is_empty() && !self.username.is_empty() {
            errors.push(field_error(
                "jwt-key",
                "excluded_with",
                "Username",
                redact_secret(&self.jwt_signing_key),
            ));
        }

        if !self.jwt_signing_key.is_empty() && !self.password.is_empty() {
            errors.push(field_error(
                "jwt-key",
                "excluded_with",
                "Password",
                redact_secret(&self.jwt_signing_key),
            ));
        }

        if let Some(css_path) = resolved_custom_css
            && !fs::metadata(css_path).is_ok_and(|meta| meta.is_file())
        {
            errors.push(field_error("custom-css-file", "file", "", &self.custom_css));
        }

        errors
    }

    /// Formats the startup configuration banner lines and trailing warnings.
    #[must_use]
    pub fn format_startup(
        &self,
        redirects_path: Option<&str>,
        redirects_count: usize,
    ) -> Vec<String> {
        let mut lines = vec![
            "SETUP:".to_owned(),
            format!("{STARTUP_PREFIX} Configured to use port: {}", self.port),
            format!("{STARTUP_PREFIX} Serving path: {}", self.path),
        ];

        if !self.path_prefix.is_empty() && self.path_prefix != "/" {
            lines.push(format!(
                "{STARTUP_PREFIX} Path prefix: {}",
                self.path_prefix
            ));
        }

        if self.disable_directory_list {
            lines.push(format!("{STARTUP_PREFIX} Directory listing disabled"));
        }

        if !self.custom_not_found_page.is_empty() {
            lines.push(format!(
                "{STARTUP_PREFIX} Using custom 404 page: {}",
                self.custom_not_found_page
            ));
        }

        if self.custom_not_found_status_code != 0 {
            let reason = http_status_text(self.custom_not_found_status_code).unwrap_or("");
            lines.push(format!(
                "{STARTUP_PREFIX} Using custom 404 status code: \"{} {reason}\"",
                self.custom_not_found_status_code
            ));
        }

        if self.gzip_enabled {
            lines.push(format!(
                "{STARTUP_PREFIX} Gzip compression enabled for supported content types"
            ));
        }

        if self.etag_disabled {
            lines.push(format!("{STARTUP_PREFIX} ETag headers disabled"));
        } else {
            lines.push(format!(
                "{STARTUP_PREFIX} ETag headers enabled for files smaller than {}",
                self.etag_max_size
            ));
        }

        if self.cors_enabled {
            lines.push(format!(
                "{STARTUP_PREFIX} CORS headers enabled: adding \"Access-Control-Allow-Origin=*\" header"
            ));
        }

        if !self.custom_css.is_empty() {
            lines.push(format!(
                "{STARTUP_PREFIX} Using custom CSS file: {}",
                self.custom_css
            ));
        }

        if self.is_basic_auth_enabled() {
            lines.push(format!(
                "{STARTUP_PREFIX} Basic authentication enabled with username: {}",
                self.username
            ));
        }

        if !self.jwt_signing_key.is_empty() {
            lines.push(format!(
                "{STARTUP_PREFIX} JWT authentication enabled with given key"
            ));
            if self.validate_timed_jwt {
                lines.push(format!(
                    "{STARTUP_PREFIX} JWT claims \"exp\" and \"iat\" are required and will be validated (\"nbf\" is always validated when present)"
                ));
            }
        }

        if !self.page_title.is_empty() {
            lines.push(format!(
                "{STARTUP_PREFIX} Custom page title: {}",
                self.page_title
            ));
        }

        if self.hide_links {
            lines.push(format!(
                "{STARTUP_PREFIX} Consider helping the project here: {REPOSITORY_URL}"
            ));
        }

        if self.disable_cache_buster {
            lines.push(format!(
                "{STARTUP_PREFIX} Cache busting for static assets disabled"
            ));
        }

        if self.disable_markdown {
            lines.push(format!("{STARTUP_PREFIX} Markdown rendering disabled"));
        } else {
            if self.full_markdown_render {
                lines.push(format!(
                    "{STARTUP_PREFIX} All markdown file rendering enabled"
                ));
            } else {
                lines.push(format!(
                    "{STARTUP_PREFIX} Markdown rendering enabled for files named: {}",
                    crate::markdown::ALLOWED_INDEX_FILES.join(", ")
                ));
            }

            if self.markdown_before_dir {
                lines.push(format!(
                    "{STARTUP_PREFIX} Markdown rendering before directory listing enabled"
                ));
            }

            if self.markdown_allow_html {
                lines.push(format!(
                    "{STARTUP_PREFIX} Raw HTML in rendered markdown enabled: everyone who can write those files must be trusted"
                ));
            }
        }

        if !self.disable_redirects
            && let Some(path) = redirects_path
        {
            lines.push(format!(
                "{STARTUP_PREFIX} Redirections enabled from {path:?} (found {redirects_count} redirections)"
            ));
        }

        lines.extend(self.warnings());
        lines
    }

    /// Returns non-fatal configuration warning lines.
    #[must_use]
    pub fn warnings(&self) -> Vec<String> {
        let mut warnings = Vec::new();
        if !self.jwt_signing_key.is_empty() && self.jwt_signing_key.len() < MIN_JWT_KEY_LEN {
            warnings.push(format!(
                "{WARN_PREFIX}JWT key is less than {MIN_JWT_KEY_LEN} characters. It can be brute forced easily."
            ));
        }
        if self.markdown_allow_html && !self.disable_markdown {
            warnings.push(format!(
                "{WARN_PREFIX}Raw HTML in rendered markdown is enabled: everyone who can write markdown files must be trusted."
            ));
        }
        for warning in &self.startup_warnings {
            warnings.push(format!("{WARN_PREFIX}{warning}"));
        }
        warnings
    }
}

/// Reports whether a path-like setting value may carry a mistyped secret.
#[must_use]
pub fn may_hold_secret(value: &str) -> bool {
    let lower = value.to_lowercase();
    value.contains('=') || lower.contains("pass") || lower.contains("jwt")
}

fn shown(setting: &str, value: &str) -> String {
    if may_hold_secret(value) {
        format!(
            "(the {setting:?} value is not shown because it may hold a secret: it has an equals sign, \"pass\" or \"jwt\")"
        )
    } else {
        format!("{value:?}")
    }
}

fn path_resolution_error(label: &str, setting: &str, value: &str, err: &io::Error) -> ConfigError {
    let display = shown(setting, value);
    if may_hold_secret(value) {
        ConfigError::new(format!("unable to resolve {label} {display}"))
    } else {
        ConfigError::new(format!("unable to resolve {label} {display}: {err}"))
    }
}

fn redact_secret(value: &str) -> &'static str {
    if value.is_empty() { "" } else { "[REDACTED]" }
}

// Go net/http.StatusText hyphenates 203; the http crate omits the hyphen.
fn http_status_text(code: i64) -> Option<&'static str> {
    if code == 203 {
        return Some("Non-Authoritative Information");
    }
    let raw = u16::try_from(code).ok()?;
    StatusCode::from_u16(raw).ok()?.canonical_reason()
}

fn is_valid_path_prefix(prefix: &str) -> bool {
    prefix == "/" || PATH_PREFIX_RE.is_match(prefix)
}

fn is_private_name(name: &str, config_prefix: &str) -> bool {
    let lower = name.to_ascii_lowercase();
    let prefix = if config_prefix.is_empty() {
        CONFIG_FILE_PREFIX
    } else {
        config_prefix
    };
    let lower_prefix = prefix.to_ascii_lowercase();
    lower.starts_with(&lower_prefix)
        || lower.starts_with(CONFIG_FILE_PREFIX)
        || lower == "_redirects"
        || lower == "_redirections"
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum PrivatePathScope {
    ServedRootOnly,
    ServedRootOrCwd,
}

fn path_has_private_segment(path: &Path, config_prefix: &str) -> bool {
    path.components().any(|component| {
        matches!(
            component,
            Component::Normal(seg) if is_private_name(&seg.to_string_lossy(), config_prefix)
        )
    })
}

fn path_filename_is_private(path: &Path, config_prefix: &str) -> bool {
    path.file_name()
        .is_some_and(|name| is_private_name(&name.to_string_lossy(), config_prefix))
}

fn strip_cur_dir_components(path: &Path) -> PathBuf {
    let mut out = PathBuf::new();
    for component in path.components() {
        if !matches!(component, Component::CurDir) {
            out.push(component.as_os_str());
        }
    }
    out
}

fn lexical_path_is_private(
    path: &Path,
    served_root: &Path,
    scope: PrivatePathScope,
    config_prefix: &str,
) -> bool {
    if path_filename_is_private(path, config_prefix) {
        return true;
    }

    if let Ok(abs_path) = clean_absolute(path) {
        if !served_root.as_os_str().is_empty()
            && let Ok(abs_root) = clean_absolute(served_root)
            && let Ok(rel) = abs_path.strip_prefix(&abs_root)
        {
            return path_has_private_segment(rel, config_prefix);
        }
        if scope == PrivatePathScope::ServedRootOrCwd
            && let Ok(cwd) = std::env::current_dir()
            && let Ok(abs_cwd) = clean_absolute(&cwd)
            && let Ok(rel) = abs_path.strip_prefix(&abs_cwd)
        {
            return path_has_private_segment(rel, config_prefix);
        }
    }

    let norm_path = strip_cur_dir_components(path);
    let norm_root = strip_cur_dir_components(served_root);
    if !norm_root.as_os_str().is_empty()
        && let Ok(rel) = norm_path.strip_prefix(&norm_root)
    {
        return path_has_private_segment(rel, config_prefix);
    }

    path.is_relative() && path_has_private_segment(&norm_path, config_prefix)
}

fn canonical_path_is_private(
    canon_path: &Path,
    canon_root: Option<&Path>,
    scope: PrivatePathScope,
    config_prefix: &str,
) -> Result<bool, ConfigError> {
    if path_filename_is_private(canon_path, config_prefix) {
        return Ok(true);
    }

    if let Some(root) = canon_root
        && let Ok(rel) = canon_path.strip_prefix(root)
    {
        return Ok(path_has_private_segment(rel, config_prefix));
    }

    if scope == PrivatePathScope::ServedRootOrCwd {
        let cwd = std::env::current_dir().map_err(|err| {
            ConfigError::new(format!("unable to determine working directory: {err}"))
        })?;
        let canon_cwd = fs::canonicalize(&cwd).map_err(|err| {
            ConfigError::new(format!(
                "unable to resolve working directory {cwd:?}: {err}"
            ))
        })?;
        if let Ok(rel) = canon_path.strip_prefix(&canon_cwd) {
            return Ok(path_has_private_segment(rel, config_prefix));
        }
    }

    Ok(false)
}

#[cfg(unix)]
fn is_skippable_scan_error(err: &io::Error) -> bool {
    matches!(
        err.kind(),
        io::ErrorKind::PermissionDenied | io::ErrorKind::NotFound
    )
}

#[cfg(unix)]
fn is_hardlinked_to_hidden_in_root_with_prefix(
    canon_root: &Path,
    canon_target: &Path,
    config_prefix: &str,
) -> io::Result<bool> {
    let to_io = |err: PathResolveError| match err {
        PathResolveError::Io(io_err) => io_err,
        PathResolveError::NotFound => io::Error::new(io::ErrorKind::NotFound, err),
        other => io::Error::other(other),
    };
    if is_hardlinked_to_hidden_in_root(canon_root, canon_target, &FileFilter::default())
        .map_err(to_io)?
    {
        return Ok(true);
    }
    if !config_prefix.is_empty() && !config_prefix.eq_ignore_ascii_case(CONFIG_FILE_PREFIX) {
        let custom_filter = FileFilter::new().with_config_prefix(config_prefix);
        return is_hardlinked_to_hidden_in_root(canon_root, canon_target, &custom_filter)
            .map_err(to_io);
    }
    Ok(false)
}

#[cfg(unix)]
fn is_hardlinked_to_private_file(
    canon_target: &Path,
    raw_target: Option<&Path>,
    target_meta: &fs::Metadata,
    canon_root: Option<&Path>,
    scope: PrivatePathScope,
    config_prefix: &str,
) -> io::Result<bool> {
    use std::collections::HashSet;
    use std::os::unix::fs::MetadataExt;

    if target_meta.nlink() <= 1 {
        return Ok(false);
    }

    let mut visited_dirs: HashSet<(u64, u64)> = HashSet::new();
    if let Some(root) = canon_root {
        if let Ok(root_meta) = fs::metadata(root) {
            visited_dirs.insert((root_meta.dev(), root_meta.ino()));
        }
        if is_hardlinked_to_hidden_in_root_with_prefix(root, canon_target, config_prefix)? {
            return Ok(true);
        }
    }

    if scope == PrivatePathScope::ServedRootOnly {
        return Ok(false);
    }

    let target_id = (target_meta.dev(), target_meta.ino());
    let outside_root = canon_root.is_none_or(|root| !canon_target.starts_with(root));
    let mut candidate_dirs = Vec::with_capacity(3);
    if outside_root {
        if let Some(parent) = canon_target.parent()
            && !parent.as_os_str().is_empty()
        {
            candidate_dirs.push(parent.to_path_buf());
        }
        if let Some(parent) = raw_target.and_then(Path::parent)
            && !parent.as_os_str().is_empty()
        {
            candidate_dirs.push(parent.to_path_buf());
        }
    }
    candidate_dirs.push(std::env::current_dir()?);

    for dir in candidate_dirs {
        let dir_meta = match fs::metadata(&dir) {
            Ok(meta) if meta.is_dir() => meta,
            Ok(_) => continue,
            Err(err) if is_skippable_scan_error(&err) => continue,
            Err(err) => return Err(err),
        };
        if !visited_dirs.insert((dir_meta.dev(), dir_meta.ino())) {
            continue;
        }
        if dir_has_direct_private_hardlink(&dir, target_id, config_prefix)? {
            return Ok(true);
        }
    }

    Ok(false)
}

#[cfg(unix)]
fn dir_has_direct_private_hardlink(
    dir: &Path,
    target_id: (u64, u64),
    config_prefix: &str,
) -> io::Result<bool> {
    use std::os::unix::fs::MetadataExt;

    let entries = match fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if is_skippable_scan_error(&err) => return Ok(false),
        Err(err) => return Err(err),
    };
    for entry in entries {
        let entry = match entry {
            Ok(entry) => entry,
            Err(err) if is_skippable_scan_error(&err) => continue,
            Err(err) => return Err(err),
        };
        if !is_private_name(&entry.file_name().to_string_lossy(), config_prefix) {
            continue;
        }
        let meta = match fs::symlink_metadata(entry.path()) {
            Ok(meta) => meta,
            Err(err) if is_skippable_scan_error(&err) => continue,
            Err(err) => return Err(err),
        };
        if !meta.file_type().is_symlink() && meta.is_file() && (meta.dev(), meta.ino()) == target_id
        {
            return Ok(true);
        }
    }
    Ok(false)
}

fn resolve_custom_css_path(base: &Path, css: &Path) -> PathBuf {
    if base.as_os_str().is_empty()
        || css.is_absolute()
        || is_lexical_subpath(base, css)
        || is_file_in_path(base, css)
        || css.components().any(|c| matches!(c, Component::ParentDir))
    {
        return css.to_path_buf();
    }
    base.join(css)
}

fn strip_root_prefix(base: &Path, css: &Path) -> Option<String> {
    if base.as_os_str().is_empty() {
        return None;
    }

    if let (Ok(abs_base), Ok(abs_css)) = (clean_absolute(base), clean_absolute(css))
        && let Ok(rel) = abs_css.strip_prefix(&abs_base)
    {
        return Some(path_to_posix(rel));
    }

    if let (Ok(canon_base), Ok(canon_css)) = (fs::canonicalize(base), fs::canonicalize(css))
        && let Ok(rel) = canon_css.strip_prefix(&canon_base)
    {
        return Some(path_to_posix(rel));
    }

    None
}

fn path_to_posix(path: &Path) -> String {
    let mut parts = Vec::new();
    for component in path.components() {
        if let Component::Normal(seg) = component {
            parts.push(seg.to_string_lossy().into_owned());
        }
    }
    parts.join("/")
}

fn path_is_private_under_root(path: &Path, root: &Path, config_prefix: &str) -> bool {
    path_filename_is_private(path, config_prefix)
        || path
            .strip_prefix(root)
            .is_ok_and(|rel| path_has_private_segment(rel, config_prefix))
}

enum ServedRoot {
    Canonical(PathBuf),
    Lexical(PathBuf),
}

#[derive(Debug)]
enum ResolveBelowError {
    OutsideRoot,
    Io(io::Error),
}

fn same_file_identity(a: &Path, b: &Path) -> bool {
    let (Ok(meta_a), Ok(meta_b)) = (fs::metadata(a), fs::metadata(b)) else {
        return false;
    };
    #[cfg(unix)]
    {
        use std::os::unix::fs::MetadataExt;
        meta_a.dev() == meta_b.dev() && meta_a.ino() == meta_b.ino()
    }
    #[cfg(not(unix))]
    {
        let _ = (meta_a, meta_b);
        true
    }
}

// Fall back to the configured path when canonicalize resolves to a different inode (such as /proc/<pid>/root).
fn resolve_served_root(served_root: &Path) -> io::Result<ServedRoot> {
    let _ = fs::metadata(served_root)?;
    if let Ok(canon) = fs::canonicalize(served_root)
        && same_file_identity(served_root, &canon)
    {
        return Ok(ServedRoot::Canonical(canon));
    }
    Ok(ServedRoot::Lexical(
        clean_absolute(served_root).unwrap_or_else(|_| served_root.to_path_buf()),
    ))
}

fn resolve_below_root(base: &Path, target: &Path) -> Result<PathBuf, ResolveBelowError> {
    let abs_base = clean_absolute(base).map_err(ResolveBelowError::Io)?;
    let raw_abs_base = std::path::absolute(base).map_err(ResolveBelowError::Io)?;
    let raw_abs_target = std::path::absolute(target).map_err(ResolveBelowError::Io)?;
    let rel = raw_abs_target
        .strip_prefix(&abs_base)
        .or_else(|_| raw_abs_target.strip_prefix(&raw_abs_base))
        .map_err(|_| ResolveBelowError::OutsideRoot)?;

    let mut cur = abs_base;
    let mut depth = 0usize;
    let mut symlinks_followed = 0usize;
    let mut pending: VecDeque<PathBuf> = rel
        .components()
        .map(|c| PathBuf::from(c.as_os_str()))
        .collect();

    while let Some(part) = pending.pop_front() {
        let Some(component) = Path::new(&part).components().next() else {
            continue;
        };
        match component {
            Component::CurDir => {}
            Component::ParentDir => {
                if depth == 0 {
                    return Err(ResolveBelowError::OutsideRoot);
                }
                cur.pop();
                depth -= 1;
            }
            Component::Normal(seg) => {
                let next = cur.join(seg);
                let meta = fs::symlink_metadata(&next).map_err(ResolveBelowError::Io)?;
                if meta.file_type().is_symlink() {
                    symlinks_followed += 1;
                    if symlinks_followed > MAX_SYMLINK_DEPTH {
                        return Err(ResolveBelowError::Io(io::Error::other(
                            "too many levels of symbolic links",
                        )));
                    }
                    let link_target = fs::read_link(&next).map_err(ResolveBelowError::Io)?;
                    if link_target.is_absolute() {
                        return Err(ResolveBelowError::OutsideRoot);
                    }
                    let parts: Vec<PathBuf> = link_target
                        .components()
                        .map(|c| PathBuf::from(c.as_os_str()))
                        .collect();
                    for item in parts.into_iter().rev() {
                        pending.push_front(item);
                    }
                } else {
                    if !pending.is_empty() && !meta.is_dir() {
                        return Err(ResolveBelowError::Io(io::Error::new(
                            io::ErrorKind::NotADirectory,
                            "not a directory",
                        )));
                    }
                    cur = next;
                    depth += 1;
                }
            }
            Component::RootDir | Component::Prefix(_) => {
                return Err(ResolveBelowError::OutsideRoot);
            }
        }
    }

    Ok(cur)
}

fn is_canonical_ancestor_in_root(path: &Path, canon_root: &Path) -> bool {
    let Ok(abs_path) = clean_absolute(path) else {
        return false;
    };
    abs_path
        .ancestors()
        .skip(1)
        .any(|ancestor| fs::canonicalize(ancestor).is_ok_and(|canon| canon.starts_with(canon_root)))
}

fn is_file_in_path(base: &Path, file: &Path) -> bool {
    if base.as_os_str().is_empty() {
        return false;
    }

    match resolve_served_root(base) {
        Ok(ServedRoot::Canonical(canon_base)) => {
            if let Ok(canon_file) = fs::canonicalize(file) {
                return canon_file.starts_with(&canon_base);
            }
        }
        Ok(ServedRoot::Lexical(abs_base)) => {
            return match resolve_below_root(&abs_base, file) {
                Ok(_) => true,
                Err(ResolveBelowError::OutsideRoot) => false,
                Err(ResolveBelowError::Io(_)) => is_lexical_subpath(base, file),
            };
        }
        Err(_) => {}
    }

    is_lexical_subpath(base, file)
}

fn is_lexical_subpath(base: &Path, file: &Path) -> bool {
    let (Ok(abs_base), Ok(abs_file)) = (clean_absolute(base), clean_absolute(file)) else {
        return false;
    };
    abs_file.starts_with(&abs_base)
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

fn field_error(field: &str, tag: &str, param: &str, value: &str) -> String {
    let human = match tag {
        "max" => format!(
            "value must be at most {param} (for numbers) or at most {param} characters (for text)"
        ),
        "min" => format!(
            "value must be at least {param} (for numbers) or at least {param} characters (for text)"
        ),
        "ispathprefix" => "must start and end with a forward slash, and include within alphanumeric, dashes or underscores, or additional forward slashes".to_owned(),
        "excluded_with" => format!("cannot be used in conjunction with {param}"),
        "required_with" => format!("must be set when {param} is set"),
        _ => format!("{tag}: {param}"),
    };

    if matches!(field, "path" | "pathprefix" | "custom-css-file") && may_hold_secret(value) {
        return format!(
            "Parameter {field:?} is invalid: {human} {}",
            shown(field, value)
        );
    }

    format!("Parameter {field:?} is invalid: {human} (current value: \"{value}\")")
}

fn format_multi_error(errors: &[String]) -> String {
    if let [single] = errors {
        let mut chars = single.chars();
        return match chars.next() {
            Some(first) => {
                let mut out = first.to_lowercase().collect::<String>();
                out.push_str(chars.as_str());
                out
            }
            None => String::new(),
        };
    }

    let mut out = String::from("multiple errors occurred:\n");
    for (idx, err) in errors.iter().enumerate() {
        out.push_str("  - ");
        out.push_str(err);
        if idx + 1 != errors.len() {
            out.push('\n');
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use std::fs;
    #[cfg(unix)]
    use std::os::unix::fs::symlink;

    use tempfile::TempDir;

    use super::*;

    fn valid_config(dir: &TempDir) -> Config {
        Config {
            path: dir.path().to_string_lossy().into_owned(),
            ..Config::default()
        }
    }

    #[test]
    fn defaults_match_go_app() {
        let cfg = Config::default();
        assert_eq!(cfg.port, 5000);
        assert_eq!(cfg.path, "./");
        assert_eq!(cfg.path_prefix, "/");
        assert!(!cfg.cors_enabled);
        assert_eq!(cfg.username, "");
        assert_eq!(cfg.password, "");
        assert_eq!(cfg.page_title, "");
        assert!(!cfg.hide_links);
        assert!(!cfg.disable_cache_buster);
        assert!(!cfg.disable_markdown);
        assert!(!cfg.markdown_before_dir);
        assert!(!cfg.markdown_allow_html);
        assert_eq!(cfg.jwt_signing_key, "");
        assert!(!cfg.validate_timed_jwt);
        assert_eq!(cfg.banner_markdown, "");
        assert!(!cfg.etag_disabled);
        assert_eq!(cfg.etag_max_size, "5M");
        assert_eq!(cfg.etag_max_size_bytes, 0);
        assert!(!cfg.gzip_enabled);
        assert!(!cfg.disable_redirects);
        assert!(!cfg.disable_directory_list);
        assert_eq!(cfg.custom_not_found_page, "");
        assert_eq!(cfg.custom_not_found_status_code, 0);
        assert!(!cfg.hide_files_in_markdown);
        assert_eq!(cfg.custom_css, "");
        assert!(!cfg.full_markdown_render);
        assert!(cfg.force_download_extensions.is_empty());
        assert!(cfg.skip_force_download_files.is_empty());
        assert_eq!(cfg.config_file_prefix, ".http-server");
        assert_eq!(cfg.version, env!("CARGO_PKG_VERSION"));
    }

    #[test]
    fn basic_auth_enabled_requires_both_username_and_password() {
        let mut cfg = Config::default();
        assert!(!cfg.is_basic_auth_enabled());
        cfg.username = "alice".to_owned();
        assert!(!cfg.is_basic_auth_enabled());
        cfg.username.clear();
        cfg.password = "secret".to_owned();
        assert!(!cfg.is_basic_auth_enabled());
        cfg.username = "alice".to_owned();
        assert!(cfg.is_basic_auth_enabled());
    }

    #[test]
    fn custom_css_url_matches_go_tests_and_empty_cases() {
        let cases = [
            ("empty css", "/", "", ""),
            ("no prefix relative path", "/", "style.css", "/style.css"),
            (
                "prefix relative path",
                "/blog/",
                "style.css",
                "/blog/style.css",
            ),
            (
                "prefix absolute path",
                "/blog/",
                "/style.css",
                "/blog/style.css",
            ),
            ("root absolute path", "/", "/style.css", "/style.css"),
            ("empty prefix relative path", "", "style.css", "/style.css"),
            ("empty prefix absolute path", "", "/style.css", "/style.css"),
        ];

        for (name, prefix, custom_css, want) in cases {
            let cfg = Config {
                path_prefix: prefix.to_owned(),
                custom_css: custom_css.to_owned(),
                ..Config::default()
            };
            assert_eq!(cfg.custom_css_url(), want, "case: {name}");
        }
    }

    #[test]
    fn debug_redacts_secrets() {
        let cfg = Config {
            password: "super-secret-password".to_owned(),
            jwt_signing_key: "super-secret-jwt-key".to_owned(),
            ..Config::default()
        };
        let rendered = format!("{cfg:?}");
        assert!(!rendered.contains("super-secret-password"), "{rendered}");
        assert!(!rendered.contains("super-secret-jwt-key"), "{rendered}");
        assert!(rendered.contains("[REDACTED]"), "{rendered}");
    }

    #[test]
    fn validate_accepts_valid_config_and_parses_etag_size() {
        let dir = TempDir::new().unwrap();
        let css = dir.path().join("custom.css");
        fs::write(&css, "body {}").unwrap();
        let not_found = dir.path().join("404.html");
        fs::write(&not_found, "missing").unwrap();

        let mut cfg = valid_config(&dir);
        cfg.custom_css = css.to_string_lossy().into_owned();
        cfg.custom_not_found_page = not_found.to_string_lossy().into_owned();
        cfg.custom_not_found_status_code = 418;
        cfg.etag_max_size = "10M".to_owned();
        cfg.path_prefix = "/my_app/v-1/".to_owned();

        cfg.validate().unwrap();
        assert_eq!(cfg.etag_max_size_bytes, 10 * 1024 * 1024);
    }

    #[test]
    fn validate_custom_404_rules() {
        let dir = TempDir::new().unwrap();

        let mut code_without_page = valid_config(&dir);
        code_without_page.custom_not_found_status_code = 404;
        let err = code_without_page.validate().unwrap_err().to_string();
        assert!(
            err.contains("unable to set custom 404 status code if no custom page was set"),
            "unexpected error: {err}"
        );

        let missing = dir.path().join("missing.html");
        let mut missing_page = valid_config(&dir);
        missing_page.custom_not_found_page = missing.to_string_lossy().into_owned();
        let err = missing_page.validate().unwrap_err().to_string();
        assert!(err.contains("does not exist"), "unexpected error: {err}");

        let page = dir.path().join("404.html");
        fs::write(&page, "nope").unwrap();
        for bad_code in [99, 306, 499, 999, -1] {
            let mut bad_status = valid_config(&dir);
            bad_status.custom_not_found_page = page.to_string_lossy().into_owned();
            bad_status.custom_not_found_status_code = bad_code;
            let err = bad_status.validate().unwrap_err().to_string();
            assert!(
                err.contains(&format!(
                    "unsupported custom not found status code: {bad_code}"
                )),
                "code {bad_code}: {err}"
            );
        }
    }

    #[test]
    fn validate_etag_max_size_rules() {
        let dir = TempDir::new().unwrap();

        let mut empty = valid_config(&dir);
        empty.etag_max_size.clear();
        let err = empty.validate().unwrap_err().to_string();
        assert!(
            err.contains("etag max size is required"),
            "unexpected error: {err}"
        );

        let mut bad = valid_config(&dir);
        bad.etag_max_size = "10T".to_owned();
        let err = bad.validate().unwrap_err().to_string();
        assert!(
            err.contains("unable to parse ETag max size"),
            "unexpected error: {err}"
        );
        assert_eq!(bad.etag_max_size_bytes, 0);
    }

    #[test]
    fn validate_custom_css_component_containment_and_existence() {
        let root = TempDir::new().unwrap();
        let serve = root.path().join("serve");
        let sibling = root.path().join("serve-evil");
        fs::create_dir(&serve).unwrap();
        fs::create_dir(&sibling).unwrap();

        let sibling_css = sibling.join("evil.css");
        fs::write(&sibling_css, "body{}").unwrap();

        let mut prefix_attack = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: sibling_css.to_string_lossy().into_owned(),
            ..Config::default()
        };
        let err = prefix_attack.validate().unwrap_err().to_string();
        assert!(err.contains("outside the server's path"), "{err}");

        let traversal = serve.join("../serve-evil/evil.css");
        let mut traversal_attack = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: traversal.to_string_lossy().into_owned(),
            ..Config::default()
        };
        let err = traversal_attack.validate().unwrap_err().to_string();
        assert!(err.contains("outside the server's path"), "{err}");

        #[cfg(unix)]
        {
            let link = serve.join("link.css");
            symlink(&sibling_css, &link).unwrap();
            let mut symlink_attack = Config {
                path: serve.to_string_lossy().into_owned(),
                custom_css: link.to_string_lossy().into_owned(),
                ..Config::default()
            };
            let err = symlink_attack.validate().unwrap_err().to_string();
            assert!(err.contains("outside the server's path"), "{err}");
        }

        let mut missing_inside = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: serve.join("missing.css").to_string_lossy().into_owned(),
            ..Config::default()
        };
        let err = missing_inside.validate().unwrap_err().to_string();
        assert!(err.contains("custom-css-file"), "{err}");

        let subdir = serve.join("styles");
        fs::create_dir(&subdir).unwrap();
        let mut dir_not_file = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: subdir.to_string_lossy().into_owned(),
            ..Config::default()
        };
        let err = dir_not_file.validate().unwrap_err().to_string();
        assert!(err.contains("custom-css-file"), "{err}");

        let nested_css = subdir.join("ok.css");
        fs::write(&nested_css, "body{}").unwrap();
        let mut ok_inside = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: nested_css.to_string_lossy().into_owned(),
            ..Config::default()
        };
        ok_inside.validate().unwrap();
    }

    #[test]
    fn validate_port_path_prefix_lengths_and_accurate_min_max_messages() {
        let dir = TempDir::new().unwrap();

        let mut port_zero = valid_config(&dir);
        port_zero.port = 0;
        let err = port_zero.validate().unwrap_err().to_string();
        assert!(err.contains("port"), "{err}");

        let mut port_low = valid_config(&dir);
        port_low.port = -1;
        let err = port_low.validate().unwrap_err().to_string();
        assert!(err.contains("at least 1"), "inverted min message: {err}");
        assert!(!err.contains("less than 1"), "inverted min message: {err}");

        let mut port_high = valid_config(&dir);
        port_high.port = 65536;
        let err = port_high.validate().unwrap_err().to_string();
        assert!(err.contains("at most 65535"), "inverted max message: {err}");
        assert!(
            !err.contains("bigger than 65535"),
            "inverted max message: {err}"
        );

        let mut empty_path = valid_config(&dir);
        empty_path.path.clear();
        assert!(
            empty_path
                .validate()
                .unwrap_err()
                .to_string()
                .contains("path")
        );

        let file_path = dir.path().join("not-a-dir.txt");
        fs::write(&file_path, "x").unwrap();
        let mut path_is_file = valid_config(&dir);
        path_is_file.path = file_path.to_string_lossy().into_owned();
        assert!(
            path_is_file
                .validate()
                .unwrap_err()
                .to_string()
                .contains("path")
        );

        for bad in ["blog", "/blog", "blog/", "/a//b/", "/bad$char/", "/é/"] {
            let mut cfg = valid_config(&dir);
            cfg.path_prefix = bad.to_owned();
            let err = cfg.validate().unwrap_err().to_string();
            assert!(
                err.contains("pathprefix"),
                "expected pathprefix error for {bad:?}, got {err}"
            );
        }

        for good in ["", "/", "/blog/", "/a/b_c/d-e/"] {
            let mut cfg = valid_config(&dir);
            cfg.path_prefix = good.to_owned();
            cfg.validate()
                .unwrap_or_else(|e| panic!("prefix {good:?} failed: {e}"));
        }

        let mut long_title = valid_config(&dir);
        long_title.page_title = "é".repeat(101);
        let err = long_title.validate().unwrap_err().to_string();
        assert!(err.contains("at most 100"), "inverted max message: {err}");

        let mut ok_title = valid_config(&dir);
        ok_title.page_title = "é".repeat(100);
        ok_title.validate().unwrap();

        let mut long_banner = valid_config(&dir);
        long_banner.banner_markdown = "a".repeat(1001);
        let err = long_banner.validate().unwrap_err().to_string();
        assert!(err.contains("at most 1000"), "inverted max message: {err}");

        let mut ok_banner = valid_config(&dir);
        ok_banner.banner_markdown = "a".repeat(1000);
        ok_banner.validate().unwrap();
    }

    #[test]
    fn validate_auth_mutual_exclusion_and_secret_redaction() {
        let dir = TempDir::new().unwrap();
        let mut cfg = valid_config(&dir);
        cfg.username = "alice".to_owned();
        cfg.password = "my-secret-password".to_owned();
        cfg.jwt_signing_key = "my-secret-jwt-key".to_owned();

        let err = cfg.validate().unwrap_err().to_string();
        assert!(err.contains("multiple errors occurred:"), "{err}");
        assert!(err.contains("username"), "{err}");
        assert!(err.contains("password"), "{err}");
        assert!(err.contains("jwt-key"), "{err}");
        assert!(
            !err.contains("alice"),
            "username leaked in validation error: {err}"
        );
        assert!(
            !err.contains("my-secret-password"),
            "password leaked in validation error: {err}"
        );
        assert!(
            !err.contains("my-secret-jwt-key"),
            "jwt key leaked in validation error: {err}"
        );
        assert!(err.contains("[REDACTED]"), "{err}");
    }

    #[test]
    fn format_startup_and_warnings_match_go_line_for_line() {
        let defaults = Config::default();
        assert_eq!(
            defaults.format_startup(None, 0),
            vec![
                "SETUP:",
                " > Configured to use port: 5000",
                " > Serving path: ./",
                " > ETag headers enabled for files smaller than 5M",
                " > Markdown rendering enabled for files named: README.md, README.markdown, readme.md, readme.markdown, index.md, index.markdown",
            ]
        );
        assert!(defaults.warnings().is_empty());

        let full = Config {
            port: 8080,
            path: "/srv/www".to_owned(),
            path_prefix: "/docs/".to_owned(),
            disable_directory_list: true,
            custom_not_found_page: "/srv/www/404.html".to_owned(),
            custom_not_found_status_code: 410,
            gzip_enabled: true,
            etag_disabled: true,
            cors_enabled: true,
            custom_css: "/srv/www/style.css".to_owned(),
            username: "admin".to_owned(),
            password: "pw".to_owned(),
            jwt_signing_key: "short-key".to_owned(),
            validate_timed_jwt: true,
            page_title: "My Files".to_owned(),
            hide_links: true,
            disable_cache_buster: true,
            disable_markdown: true,
            markdown_before_dir: true,
            markdown_allow_html: true,
            full_markdown_render: true,
            disable_redirects: false,
            startup_warnings: vec!["GZIP ignored".to_owned()],
            ..Config::default()
        };

        assert_eq!(
            full.format_startup(Some("/srv/www/_redirections"), 3),
            vec![
                "SETUP:",
                " > Configured to use port: 8080",
                " > Serving path: /srv/www",
                " > Path prefix: /docs/",
                " > Directory listing disabled",
                " > Using custom 404 page: /srv/www/404.html",
                " > Using custom 404 status code: \"410 Gone\"",
                " > Gzip compression enabled for supported content types",
                " > ETag headers disabled",
                " > CORS headers enabled: adding \"Access-Control-Allow-Origin=*\" header",
                " > Using custom CSS file: /srv/www/style.css",
                " > Basic authentication enabled with username: admin",
                " > JWT authentication enabled with given key",
                " > JWT claims \"exp\" and \"iat\" are required and will be validated (\"nbf\" is always validated when present)",
                " > Custom page title: My Files",
                " > Consider helping the project here: https://github.com/patrickdappollonio/http-server/",
                " > Cache busting for static assets disabled",
                " > Markdown rendering disabled",
                " > Redirections enabled from \"/srv/www/_redirections\" (found 3 redirections)",
                "[WARNING] >>> JWT key is less than 32 characters. It can be brute forced easily.",
                "[WARNING] >>> GZIP ignored",
            ]
        );

        let md_enabled = Config {
            disable_markdown: false,
            markdown_before_dir: true,
            full_markdown_render: true,
            markdown_allow_html: true,
            ..Config::default()
        };
        let md_lines = md_enabled.format_startup(None, 0);
        assert!(md_lines.contains(&" > All markdown file rendering enabled".to_owned()));
        assert!(
            md_lines.contains(&" > Markdown rendering before directory listing enabled".to_owned())
        );
        assert!(md_lines.iter().any(|l| l.contains("Raw HTML")));
        assert!(
            md_enabled.warnings().iter().any(|w| w.contains("Raw HTML")),
            "{:?}",
            md_enabled.warnings()
        );

        let exact_32 = Config {
            jwt_signing_key: "a".repeat(32),
            ..Config::default()
        };
        assert!(exact_32.warnings().is_empty());

        let no_redirects = Config {
            disable_redirects: true,
            ..Config::default()
        };
        let lines = no_redirects.format_startup(Some("/srv/www/_redirections"), 3);
        assert!(!lines.iter().any(|l| l.contains("Redirections enabled")));

        let jwt_no_exp = Config {
            jwt_signing_key: "short".to_owned(),
            validate_timed_jwt: false,
            ..Config::default()
        };
        let lines = jwt_no_exp.format_startup(None, 0);
        assert!(lines.contains(&" > JWT authentication enabled with given key".to_owned()));
        assert!(
            !lines
                .iter()
                .any(|l| l.contains("JWT claims \"exp\" and \"iat\""))
        );

        let timed_without_jwt = Config {
            validate_timed_jwt: true,
            ..Config::default()
        };
        let lines = timed_without_jwt.format_startup(None, 0);
        assert!(
            !lines
                .iter()
                .any(|l| l.contains("JWT claims \"exp\" and \"iat\""))
        );
    }

    #[test]
    fn validate_rejects_directory_for_custom_404_page() {
        let dir = TempDir::new().unwrap();
        let subdir = dir.path().join("404-dir");
        fs::create_dir(&subdir).unwrap();

        let mut cfg = valid_config(&dir);
        cfg.custom_not_found_page = subdir.to_string_lossy().into_owned();
        let err = cfg.validate().unwrap_err().to_string();
        assert!(
            err.contains("not a regular file"),
            "expected non-regular file error, got: {err}"
        );

        #[cfg(unix)]
        {
            let dir_link = dir.path().join("dir-link");
            symlink(&subdir, &dir_link).unwrap();
            let mut link_cfg = valid_config(&dir);
            link_cfg.custom_not_found_page = dir_link.to_string_lossy().into_owned();
            assert!(link_cfg.validate().is_err());

            let file = dir.path().join("404.html");
            fs::write(&file, "not found").unwrap();
            let file_link = dir.path().join("file-link.html");
            symlink(&file, &file_link).unwrap();
            let mut ok_cfg = valid_config(&dir);
            ok_cfg.custom_not_found_page = file_link.to_string_lossy().into_owned();
            ok_cfg.validate().unwrap();
        }
    }

    #[test]
    fn http_status_text_203_matches_go_status_text() {
        assert_eq!(http_status_text(203), Some("Non-Authoritative Information"));

        let cfg = Config {
            custom_not_found_status_code: 203,
            ..Config::default()
        };
        let lines = cfg.format_startup(None, 0);
        assert!(
            lines.contains(
                &" > Using custom 404 status code: \"203 Non-Authoritative Information\""
                    .to_owned()
            ),
            "startup lines: {lines:?}"
        );
    }

    #[test]
    fn validate_rejects_incomplete_basic_auth() {
        let dir = TempDir::new().unwrap();

        let mut user_only = valid_config(&dir);
        user_only.username = "alice".to_owned();
        let err = user_only.validate().unwrap_err().to_string();
        assert!(err.contains("password"), "unexpected error: {err}");

        let mut pass_only = valid_config(&dir);
        pass_only.password = "super-secret-pw".to_owned();
        let err = pass_only.validate().unwrap_err().to_string();
        assert!(err.contains("username"), "unexpected error: {err}");
        assert!(
            !err.contains("super-secret-pw"),
            "password leaked in error: {err}"
        );

        let mut both = valid_config(&dir);
        both.username = "alice".to_owned();
        both.password = "secret".to_owned();
        both.validate().unwrap();
    }

    #[test]
    fn validate_rejects_private_custom_404_and_custom_css_paths() {
        let dir = TempDir::new().unwrap();

        for name in [
            ".http-server.yaml",
            ".HTTP-SERVER.YML",
            ".http-server-extra",
            "_redirects",
            "_REDIRECTS",
            "_redirections",
            "_REDIRECTIONS",
        ] {
            let file = dir.path().join(name);
            fs::write(&file, "x").unwrap();

            let mut cfg_404 = valid_config(&dir);
            cfg_404.custom_not_found_page = file.to_string_lossy().into_owned();
            assert!(
                cfg_404.validate().is_err(),
                "custom-404 should reject {name}"
            );

            let mut cfg_css = valid_config(&dir);
            cfg_css.custom_css = file.to_string_lossy().into_owned();
            assert!(
                cfg_css.validate().is_err(),
                "custom-css-file should reject {name}"
            );
        }

        let private_dir = dir.path().join(".HTTP-SERVER-dir");
        fs::create_dir(&private_dir).unwrap();
        let nested_404 = private_dir.join("404.html");
        let nested_css = private_dir.join("theme.css");
        fs::write(&nested_404, "missing").unwrap();
        fs::write(&nested_css, "body {}").unwrap();

        let mut cfg_404 = valid_config(&dir);
        cfg_404.custom_not_found_page = nested_404.to_string_lossy().into_owned();
        assert!(cfg_404.validate().is_err());

        let mut cfg_css = valid_config(&dir);
        cfg_css.custom_css = nested_css.to_string_lossy().into_owned();
        assert!(cfg_css.validate().is_err());

        #[cfg(unix)]
        {
            let secret = dir.path().join(".http-server.yaml");
            let link_404 = dir.path().join("public-404.html");
            let link_css = dir.path().join("public.css");
            symlink(&secret, &link_404).unwrap();
            symlink(&secret, &link_css).unwrap();

            let mut cfg_404_link = valid_config(&dir);
            cfg_404_link.custom_not_found_page = link_404.to_string_lossy().into_owned();
            assert!(cfg_404_link.validate().is_err());

            let mut cfg_css_link = valid_config(&dir);
            cfg_css_link.custom_css = link_css.to_string_lossy().into_owned();
            assert!(cfg_css_link.validate().is_err());

            let hardlink_404 = dir.path().join("hardlink-404.html");
            let hardlink_css = dir.path().join("hardlink.css");
            fs::hard_link(&secret, &hardlink_404).unwrap();
            fs::hard_link(&secret, &hardlink_css).unwrap();

            let mut cfg_404_hardlink = valid_config(&dir);
            cfg_404_hardlink.custom_not_found_page = hardlink_404.to_string_lossy().into_owned();
            assert!(
                cfg_404_hardlink.validate().is_err(),
                "custom-404 should reject hardlink to .http-server.yaml"
            );

            let mut cfg_css_hardlink = valid_config(&dir);
            cfg_css_hardlink.custom_css = hardlink_css.to_string_lossy().into_owned();
            assert!(
                cfg_css_hardlink.validate().is_err(),
                "custom-css-file should reject hardlink to .http-server.yaml"
            );

            let redirects = dir.path().join("_redirects");
            let hardlink_redirects = dir.path().join("hardlink-redirects.html");
            fs::hard_link(&redirects, &hardlink_redirects).unwrap();
            let mut cfg_404_redir_hl = valid_config(&dir);
            cfg_404_redir_hl.custom_not_found_page =
                hardlink_redirects.to_string_lossy().into_owned();
            assert!(
                cfg_404_redir_hl.validate().is_err(),
                "custom-404 should reject hardlink to _redirects"
            );

            let custom_secret = dir.path().join(".MY-CUSTOM.yaml");
            fs::write(&custom_secret, "port: 5000\n").unwrap();
            let hardlink_custom = dir.path().join("hardlink-custom.css");
            fs::hard_link(&custom_secret, &hardlink_custom).unwrap();
            let mut cfg_custom_prefix = valid_config(&dir);
            cfg_custom_prefix.config_file_prefix = ".my-custom".to_owned();
            cfg_custom_prefix.custom_css = hardlink_custom.to_string_lossy().into_owned();
            assert!(
                cfg_custom_prefix.validate().is_err(),
                "custom-css-file should reject hardlink matching custom config_file_prefix"
            );

            // Hardlinks between two non-private files remain allowed, even when a
            // private-named symlink points at the same target.
            let benign = dir.path().join("benign.css");
            let benign_hl = dir.path().join("benign-copy.css");
            let private_symlink_to_benign = dir.path().join(".http-server-link");
            fs::write(&benign, "body {}").unwrap();
            fs::hard_link(&benign, &benign_hl).unwrap();
            symlink(&benign, &private_symlink_to_benign).unwrap();
            let mut cfg_benign = valid_config(&dir);
            cfg_benign.custom_css = benign_hl.to_string_lossy().into_owned();
            cfg_benign.validate().unwrap();

            // Hardlink inside a subdirectory pointing to a private file at the served root.
            let sub = dir.path().join("sub");
            fs::create_dir(&sub).unwrap();
            let sub_hl_css = sub.join("nested.css");
            fs::hard_link(&secret, &sub_hl_css).unwrap();
            let mut cfg_sub_hl = valid_config(&dir);
            cfg_sub_hl.custom_css = sub_hl_css.to_string_lossy().into_owned();
            assert!(
                cfg_sub_hl.validate().is_err(),
                "nested custom-css-file hardlinked to root .http-server.yaml should be rejected"
            );

            // Symlink loop in custom-css-file must fail closed on canonicalize.
            let loop_css = dir.path().join("loop.css");
            symlink(&loop_css, &loop_css).unwrap();
            let mut cfg_loop = valid_config(&dir);
            cfg_loop.custom_css = loop_css.to_string_lossy().into_owned();
            let err = cfg_loop.validate().unwrap_err().to_string();
            assert!(
                err.contains("unable to resolve custom-css-file"),
                "expected canonicalize fail-closed error, got: {err}"
            );

            // Private file in a non-private subdirectory hardlinked to root assets must be rejected.
            let sub_secret = sub.join(".http-server.yaml");
            fs::write(&sub_secret, "port: 5000\n").unwrap();
            let root_theme = dir.path().join("theme.css");
            let root_404 = dir.path().join("404.html");
            fs::hard_link(&sub_secret, &root_theme).unwrap();
            fs::hard_link(&sub_secret, &root_404).unwrap();

            let mut cfg_root_theme = valid_config(&dir);
            cfg_root_theme.custom_css = root_theme.to_string_lossy().into_owned();
            assert!(
                cfg_root_theme.validate().is_err(),
                "root theme.css hardlinked to sub/.http-server.yaml should be rejected"
            );

            let mut cfg_root_404 = valid_config(&dir);
            cfg_root_404.custom_not_found_page = root_404.to_string_lossy().into_owned();
            assert!(
                cfg_root_404.validate().is_err(),
                "root 404.html hardlinked to sub/.http-server.yaml should be rejected"
            );

            // Outside custom-404 hardlinked to a direct private file in its parent dir must be rejected.
            let outside = TempDir::new().unwrap();
            let outside_secret = outside.path().join(".http-server.yaml");
            let outside_404 = outside.path().join("404.html");
            fs::write(&outside_secret, "port: 5000\n").unwrap();
            fs::hard_link(&outside_secret, &outside_404).unwrap();
            let mut cfg_outside_hl = valid_config(&dir);
            cfg_outside_hl.custom_not_found_page = outside_404.to_string_lossy().into_owned();
            assert!(
                cfg_outside_hl.validate().is_err(),
                "outside 404.html hardlinked to parent .http-server.yaml should be rejected"
            );
        }
    }

    #[test]
    fn validate_allows_custom_404_and_css_under_private_named_ancestor_dir() {
        let root = TempDir::new().unwrap();
        let ancestor = root.path().join(".http-server-site");
        let www = ancestor.join("www");
        let shared = ancestor.join("shared");
        fs::create_dir_all(&www).unwrap();
        fs::create_dir_all(&shared).unwrap();

        let css = www.join("theme.css");
        let inside_404 = www.join("404.html");
        let outside_404 = shared.join("404.html");
        fs::write(&css, "body {}").unwrap();
        fs::write(&inside_404, "missing").unwrap();
        fs::write(&outside_404, "missing").unwrap();

        let mut cfg_inside = Config {
            path: www.to_string_lossy().into_owned(),
            custom_css: css.to_string_lossy().into_owned(),
            custom_not_found_page: inside_404.to_string_lossy().into_owned(),
            ..Config::default()
        };
        cfg_inside.validate().unwrap();

        let mut cfg_rel_css_outside_404 = Config {
            path: www.to_string_lossy().into_owned(),
            custom_css: "theme.css".to_owned(),
            custom_not_found_page: outside_404.to_string_lossy().into_owned(),
            ..Config::default()
        };
        cfg_rel_css_outside_404.validate().unwrap();

        let inner_private = www.join(".http-server-inner");
        fs::create_dir(&inner_private).unwrap();
        let inner_css = inner_private.join("theme.css");
        let inner_404 = inner_private.join("404.html");
        fs::write(&inner_css, "body {}").unwrap();
        fs::write(&inner_404, "missing").unwrap();

        let mut cfg_inner_css = Config {
            path: www.to_string_lossy().into_owned(),
            custom_css: inner_css.to_string_lossy().into_owned(),
            ..Config::default()
        };
        assert!(cfg_inner_css.validate().is_err());

        let mut cfg_inner_404 = Config {
            path: www.to_string_lossy().into_owned(),
            custom_not_found_page: inner_404.to_string_lossy().into_owned(),
            ..Config::default()
        };
        assert!(cfg_inner_404.validate().is_err());

        let cwd = std::env::current_dir().unwrap();
        let abs_root_with_private_ancestor = cwd.join(".http-server-site").join("www");
        assert!(
            !lexical_path_is_private(
                Path::new(".http-server-site/www/theme.css"),
                &abs_root_with_private_ancestor,
                PrivatePathScope::ServedRootOnly,
                CONFIG_FILE_PREFIX,
            ),
            "relative custom-css path under absolute served root's private ancestor must be allowed"
        );
        assert!(
            lexical_path_is_private(
                Path::new(".http-server-site/www/.http-server-inner/theme.css"),
                &abs_root_with_private_ancestor,
                PrivatePathScope::ServedRootOnly,
                CONFIG_FILE_PREFIX,
            ),
            "relative custom-css path with private segment inside served root must be rejected"
        );
    }

    #[test]
    fn custom_css_url_strips_served_root_and_validate_resolves_relative_css() {
        let dir = TempDir::new().unwrap();
        let site = dir.path().join("site");
        let sub = site.join("assets");
        fs::create_dir_all(&sub).unwrap();
        let css = site.join("theme.css");
        let sub_css = sub.join("app.css");
        fs::write(&css, "body {}").unwrap();
        fs::write(&sub_css, "body {}").unwrap();

        let cfg_rel_with_root = Config {
            path: "site".to_owned(),
            custom_css: "site/theme.css".to_owned(),
            ..Config::default()
        };
        assert_eq!(cfg_rel_with_root.custom_css_url(), "/theme.css");

        let cfg_prefixed = Config {
            path: "site".to_owned(),
            path_prefix: "/docs/".to_owned(),
            custom_css: "site/assets/app.css".to_owned(),
            ..Config::default()
        };
        assert_eq!(cfg_prefixed.custom_css_url(), "/docs/assets/app.css");

        let mut cfg_abs = valid_config(&dir);
        cfg_abs.path = site.to_string_lossy().into_owned();
        cfg_abs.custom_css = css.to_string_lossy().into_owned();
        cfg_abs.validate().unwrap();
        assert_eq!(cfg_abs.custom_css_url(), "/theme.css");

        let mut cfg_relative_to_root = Config {
            path: site.to_string_lossy().into_owned(),
            custom_css: "theme.css".to_owned(),
            skip_force_download_files: vec!["theme.css".to_owned()],
            ..Config::default()
        };
        cfg_relative_to_root.validate().unwrap();
        assert_eq!(cfg_relative_to_root.custom_css_url(), "/theme.css");
        assert_eq!(
            cfg_relative_to_root.custom_css,
            css.to_string_lossy().into_owned()
        );
        assert_eq!(
            cfg_relative_to_root.skip_force_download_files,
            vec![css.to_string_lossy().into_owned()]
        );

        let mut cfg_parent_escape = Config {
            path: site.to_string_lossy().into_owned(),
            custom_css: "site/../outside.css".to_owned(),
            ..Config::default()
        };
        assert!(cfg_parent_escape.validate().is_err());
    }

    #[cfg(unix)]
    #[test]
    fn validate_rejects_relative_escaping_custom_css_symlink_without_double_prefix() {
        const SUBPROC_ENV: &str = "HTTP_SERVER_TEST_CSS_SYMLINK_SUBPROC";

        if std::env::var_os(SUBPROC_ENV).is_some() {
            assert_eq!(
                resolve_custom_css_path(Path::new("safe"), Path::new("safe/link.css")),
                Path::new("safe/link.css")
            );
            assert_eq!(
                resolve_custom_css_path(Path::new("safe"), Path::new("theme.css")),
                Path::new("safe/theme.css")
            );
            assert_eq!(
                resolve_custom_css_path(Path::new("link_to_safe"), Path::new("safe/theme.css")),
                Path::new("safe/theme.css")
            );

            let mut cfg = Config {
                path: "safe".to_owned(),
                custom_css: "safe/link.css".to_owned(),
                ..Config::default()
            };
            let err = cfg.validate().unwrap_err().to_string();
            assert!(err.contains("is outside the server's path"), "{err}");
            assert!(!err.contains("No such file or directory"), "{err}");
            return;
        }

        let dir = TempDir::new().unwrap();
        let safe = dir.path().join("safe");
        let other = dir.path().join("safe-other");
        fs::create_dir_all(&safe).unwrap();
        fs::create_dir_all(&other).unwrap();
        fs::write(safe.join("theme.css"), "body {}").unwrap();
        fs::write(other.join("theme.css"), "body { color: red; }").unwrap();
        symlink("../safe-other/theme.css", safe.join("link.css")).unwrap();
        symlink("safe", dir.path().join("link_to_safe")).unwrap();

        let status = std::process::Command::new(std::env::current_exe().unwrap())
            .args([
                "--exact",
                "config::tests::validate_rejects_relative_escaping_custom_css_symlink_without_double_prefix",
                "--nocapture",
            ])
            .env(SUBPROC_ENV, "1")
            .current_dir(dir.path())
            .status()
            .unwrap();
        assert!(status.success(), "subprocess failed: {status}");
    }

    #[test]
    fn validate_rejects_timed_jwt_without_key() {
        let dir = TempDir::new().unwrap();
        let mut cfg = valid_config(&dir);
        cfg.validate_timed_jwt = true;
        let err = cfg.validate().unwrap_err().to_string();
        assert!(err.contains("jwt-key"), "{err}");
    }

    #[test]
    fn validate_redacts_secret_like_paths_and_hidden_name_wording() {
        let dir = TempDir::new().unwrap();

        let mut bad_path = valid_config(&dir);
        bad_path.path = dir
            .path()
            .join("missing=secret")
            .to_string_lossy()
            .into_owned();
        let err = bad_path.validate().unwrap_err().to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("missing=secret"), "{err}");

        let mut bad_prefix = valid_config(&dir);
        bad_prefix.path_prefix = "/jwt-secret".to_owned();
        let err = bad_prefix.validate().unwrap_err().to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("jwt-secret"), "{err}");

        let mut bad_css = valid_config(&dir);
        bad_css.custom_css = dir
            .path()
            .join("my-password.css")
            .to_string_lossy()
            .into_owned();
        let err = bad_css.validate().unwrap_err().to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("my-password.css"), "{err}");

        let mut bad_404 = valid_config(&dir);
        bad_404.custom_not_found_page = dir
            .path()
            .join("404-jwt-leak.html")
            .to_string_lossy()
            .into_owned();
        let err = bad_404.validate().unwrap_err().to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("404-jwt-leak.html"), "{err}");

        let hidden_404 = dir.path().join(".http-server-404.html");
        fs::write(&hidden_404, "missing").unwrap();
        let mut hidden_cfg = valid_config(&dir);
        hidden_cfg.custom_not_found_page = hidden_404.to_string_lossy().into_owned();
        let err = hidden_cfg.validate().unwrap_err().to_string();
        assert!(
            err.contains("hidden"),
            "expected hidden-name wording: {err}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn validate_rejects_custom_404_symlink_escape_inside_served_root() {
        let root = TempDir::new().unwrap();
        let serve = root.path().join("serve");
        let outside = root.path().join("serve-outside");
        fs::create_dir(&serve).unwrap();
        fs::create_dir(&outside).unwrap();

        let outside_404 = outside.join("404.html");
        fs::write(&outside_404, "secret 404").unwrap();

        let escaping_link = serve.join("404.html");
        symlink(&outside_404, &escaping_link).unwrap();

        let mut cfg_escape = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_not_found_page: escaping_link.to_string_lossy().into_owned(),
            ..Config::default()
        };
        let err = cfg_escape.validate().unwrap_err().to_string();
        assert!(err.contains("outside the server's path"), "{err}");

        // A custom 404 page configured outside the served root keeps working.
        let mut cfg_outside = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_not_found_page: outside_404.to_string_lossy().into_owned(),
            ..Config::default()
        };
        cfg_outside.validate().unwrap();

        // Symlink-aliased served root must still reject escaping symlinks inside the real root.
        let link_to_serve = root.path().join("link-to-serve");
        symlink(&serve, &link_to_serve).unwrap();
        let escape_dir = serve.join("escape-dir");
        symlink("../serve-outside", &escape_dir).unwrap();
        for (path, page) in [
            (&link_to_serve, escaping_link.clone()),
            (&serve, link_to_serve.join("404.html")),
            (&link_to_serve, escape_dir.join("404.html")),
        ] {
            let mut cfg = Config {
                path: path.to_string_lossy().into_owned(),
                custom_not_found_page: page.to_string_lossy().into_owned(),
                ..Config::default()
            };
            let err = cfg.validate().unwrap_err().to_string();
            assert!(err.contains("outside the server's path"), "{err}");
        }
    }

    #[cfg(unix)]
    #[test]
    fn validate_rejects_unreadable_served_root() {
        use std::os::unix::fs::PermissionsExt;

        // SAFETY: geteuid has no preconditions.
        if unsafe { libc::geteuid() } == 0 {
            return;
        }

        let dir = TempDir::new().unwrap();
        let serve = dir.path().join("serve");
        fs::create_dir(&serve).unwrap();
        fs::set_permissions(&serve, fs::Permissions::from_mode(0o111)).unwrap();

        let mut cfg = Config {
            path: serve.to_string_lossy().into_owned(),
            ..Config::default()
        };
        let result = cfg.validate();
        fs::set_permissions(&serve, fs::Permissions::from_mode(0o755)).unwrap();
        let err = result.unwrap_err().to_string();
        assert!(
            err.contains("cannot be opened or read"),
            "unexpected error: {err}"
        );
    }

    #[cfg(unix)]
    #[test]
    fn resolve_below_root_rejects_absolute_and_parent_escapes() {
        let root = TempDir::new().unwrap();
        let serve = root.path().join("serve");
        let sub = serve.join("sub");
        let outside = root.path().join("outside");
        fs::create_dir_all(&sub).unwrap();
        fs::create_dir_all(&outside).unwrap();

        let ok_file = sub.join("ok.html");
        let ext_file = outside.join("ext.html");
        fs::write(&ok_file, "ok").unwrap();
        fs::write(&ext_file, "ext").unwrap();

        let rel_link = serve.join("rel-ok.html");
        let abs_link = serve.join("abs.html");
        let up_link = serve.join("up.html");
        symlink("sub/ok.html", &rel_link).unwrap();
        symlink(&ok_file, &abs_link).unwrap();
        symlink("../outside/ext.html", &up_link).unwrap();

        assert_eq!(
            resolve_below_root(&serve, &rel_link).unwrap(),
            serve.join("sub/ok.html")
        );
        assert!(matches!(
            resolve_below_root(&serve, &abs_link),
            Err(ResolveBelowError::OutsideRoot)
        ));
        assert!(matches!(
            resolve_below_root(&serve, &up_link),
            Err(ResolveBelowError::OutsideRoot)
        ));

        // Symlink before `..` must be expanded before applying `..`, never pre-collapsed lexically.
        let outside_sub = outside.join("sub");
        fs::create_dir(&outside_sub).unwrap();
        fs::write(outside.join("target.html"), "outside").unwrap();
        fs::write(serve.join("target.html"), "inside").unwrap();
        let escape_link = serve.join("escape");
        symlink("../outside/sub", &escape_link).unwrap();
        assert!(matches!(
            resolve_below_root(&serve, &serve.join("escape/../target.html")),
            Err(ResolveBelowError::OutsideRoot)
        ));

        // Symlink loops must fail once MAX_SYMLINK_DEPTH is exceeded.
        let loop_a = serve.join("loop-a");
        let loop_b = serve.join("loop-b");
        symlink("loop-b", &loop_a).unwrap();
        symlink("loop-a", &loop_b).unwrap();
        let Err(ResolveBelowError::Io(err)) = resolve_below_root(&serve, &loop_a) else {
            panic!("expected symlink loop Io error");
        };
        assert!(
            err.to_string()
                .contains("too many levels of symbolic links")
        );

        // Escaping custom-css-file via symlink + `..` is rejected.
        fs::write(outside.join("target.css"), "body {}").unwrap();
        let mut cfg_escape_css = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: serve
                .join("escape/../target.css")
                .to_string_lossy()
                .into_owned(),
            ..Config::default()
        };
        let err = cfg_escape_css.validate().unwrap_err().to_string();
        assert!(err.contains("outside the server's path"), "{err}");

        // Valid custom-css-file via an internal symlink + `..` normalizes to its resolved target.
        let deep = sub.join("deep");
        fs::create_dir(&deep).unwrap();
        let sub_css = sub.join("theme.css");
        fs::write(&sub_css, "body {}").unwrap();
        symlink("sub/deep", serve.join("inner")).unwrap();
        let mut cfg_inner_css = Config {
            path: serve.to_string_lossy().into_owned(),
            custom_css: serve
                .join("inner/../theme.css")
                .to_string_lossy()
                .into_owned(),
            ..Config::default()
        };
        cfg_inner_css.validate().unwrap();
        assert_eq!(cfg_inner_css.custom_css_url(), "/sub/theme.css");
        assert_eq!(cfg_inner_css.custom_css, sub_css.to_string_lossy());

        assert!(!same_file_identity(&serve, &outside));
        assert!(same_file_identity(&serve, &serve));
    }

    #[test]
    fn config_file_handle_supports_clone_debug_and_eq() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join(".http-server.yaml");
        fs::write(&path, "port: 5000\n").unwrap();
        let file = fs::File::open(&path).unwrap();
        let cfg1 = Config {
            loaded_config_path: Some(path.clone()),
            loaded_config_identity: Some((1, 2)),
            loaded_config_handle: Some(ConfigFileHandle(std::sync::Arc::new(file))),
            ..Config::default()
        };
        let cfg2 = cfg1.clone();
        assert_eq!(cfg1, cfg2);
        let dbg = format!("{cfg1:?}");
        assert!(dbg.contains("<open file>"), "{dbg}");
    }
}
