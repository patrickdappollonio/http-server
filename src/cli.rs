//! `pflag`-compatible CLI flag, environment variable, and YAML config loader.

use std::collections::{HashMap, HashSet};
use std::fmt::{self, Write as _};
use std::fs::{self, File, OpenOptions};
use std::io::{self, Read};
use std::path::{Path, PathBuf};
use std::sync::LazyLock;

use regex::Regex;
use serde::de::{Deserialize, Deserializer, MapAccess, SeqAccess, Visitor};
use thiserror::Error;

use crate::config::{CONFIG_FILE_PREFIX, Config, ConfigFileHandle, VERSION, may_hold_secret};

const ENV_VAR_PREFIX: &str = "FILE_SERVER_";
const MAX_MERGE_DEPTH: usize = 64;
const YAML_EXTENSIONS: &[&str] = &["yaml", "yml", "json"];
const STRAY_WORD_ERROR: &str = "the command line has a word that is not a flag, not shown because it may hold a secret: the folder to serve is set with \"--path\"; a flag starts with two plain dashes, not a long dash; its value follows a space or comes right after an equals sign, and a true or false flag only takes a value with an equals sign, as in \"--gzip=false\"; \"--help\" lists every flag";
const DASHES: [char; 3] = ['-', '\u{2013}', '\u{2014}'];
const SECRET_SETTINGS: &[&str] = &["username", "password", "jwt-key"];
const SETTING_SEPARATORS: [char; 3] = ['=', ':', ' '];
static DASH_ITEM_RE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"[,\s"'][-\u{2013}\u{2014}]\S"#).expect("dash item regex must compile")
});
static SETTING_NAME_RE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[A-Za-z0-9._-]+$").expect("setting name regex must compile"));

/// Outcome of parsing CLI arguments, environment variables, and YAML config.
#[expect(
    clippy::large_enum_variant,
    reason = "CliAction is constructed once per process and keeping Config unboxed matches the API"
)]
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum CliAction {
    /// Start the server with the resolved configuration.
    Run(Config),
    /// Print help text to stdout and exit with status 0.
    Help(String),
    /// Print version text to stdout and exit with status 0.
    Version(String),
}

/// Error returned while parsing flags, environment variables, or YAML config.
#[derive(Debug, Error)]
#[error("{message}")]
pub struct CliError {
    message: String,
}

impl CliError {
    fn new(message: impl Into<String>) -> Self {
        Self {
            message: message.into(),
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum FlagKind {
    Int,
    Bool,
    Str,
    StringSlice,
}

struct FlagSpec {
    name: &'static str,
    short: Option<char>,
    kind: FlagKind,
    default_display: &'static str,
    description: &'static str,
    allow_unprefixed_env: bool,
    env_aliases: &'static [&'static str],
}

const FLAGS: &[FlagSpec] = &[
    FlagSpec {
        name: "port",
        short: Some('p'),
        kind: FlagKind::Int,
        default_display: "5000",
        description: "port to configure the server to listen on",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "path",
        short: Some('d'),
        kind: FlagKind::Str,
        default_display: "\"./\"",
        description: "path to the directory you want to serve",
        allow_unprefixed_env: false,
        env_aliases: &[],
    },
    FlagSpec {
        name: "pathprefix",
        short: None,
        kind: FlagKind::Str,
        default_display: "\"/\"",
        description: "path prefix for the URL where the server will listen on",
        allow_unprefixed_env: true,
        env_aliases: &["FILE_SERVER_PATH_PREFIX"],
    },
    FlagSpec {
        name: "cors",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "enable CORS support by setting the \"Access-Control-Allow-Origin\" header to \"*\"",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "username",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "username for basic authentication",
        allow_unprefixed_env: false,
        env_aliases: &["HTTP_USER"],
    },
    FlagSpec {
        name: "password",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "password for basic authentication",
        allow_unprefixed_env: true,
        env_aliases: &["HTTP_PASS"],
    },
    FlagSpec {
        name: "title",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "title of the directory listing page",
        allow_unprefixed_env: true,
        env_aliases: &["FILE_SERVER_PAGE_TITLE"],
    },
    FlagSpec {
        name: "hide-links",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "hide the links to this project's source code visible in the header and footer",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "disable-cache-buster",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "disable the cache buster for assets from the directory listing feature",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "disable-markdown",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "disable the markdown rendering feature",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "markdown-before-dir",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "render markdown content before the directory listing",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "markdown-allow-html",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "keep raw HTML and script links in rendered markdown: use only if everyone who can write markdown files there is trusted",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "jwt-key",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "signing key for JWT authentication",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "ensure-unexpired-jwt",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "require and validate JWT claims \"exp\" and \"iat\" (\"nbf\" is always validated when present)",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "banner",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "markdown text to be rendered at the top of the directory listing page",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "disable-etag",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "disable etag header generation",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "etag-max-size",
        short: None,
        kind: FlagKind::Str,
        default_display: "\"5M\"",
        description: "maximum size for etag header generation, where bigger size = more memory usage",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "gzip",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "enable gzip compression for supported content-types",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "disable-redirects",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "disable redirection file handling",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "disable-directory-listing",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "disable the directory listing feature and return 404s for directories without index",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "custom-404",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "custom \"page not found\" to serve",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "custom-404-code",
        short: None,
        kind: FlagKind::Int,
        default_display: "0",
        description: "custom status code for pages not found",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "hide-files-in-markdown",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "hide file and directory listing in markdown rendering",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "custom-css-file",
        short: None,
        kind: FlagKind::Str,
        default_display: "",
        description: "path within the served files to a custom CSS file",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "render-all-markdown",
        short: None,
        kind: FlagKind::Bool,
        default_display: "false",
        description: "if enabled, all Markdown files will be rendered using the same rendering as the directory listing READMEs",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
    FlagSpec {
        name: "force-download-extensions",
        short: None,
        kind: FlagKind::StringSlice,
        default_display: "",
        description: "file extensions that should be downloaded instead of displayed in browser",
        allow_unprefixed_env: true,
        env_aliases: &[],
    },
];

/// Parses CLI arguments (excluding `argv[0]`), environment variables, and
/// `.http-server.{yaml,yml,json}` or extensionless `.http-server` from `cwd`.
///
/// # Errors
///
/// Returns [`CliError`] on stray words, malformed flags, invalid typed values on
/// effective fields, empty credential overrides, or unreadable/invalid configuration files.
pub fn parse_cli(
    args: &[String],
    env: &HashMap<String, String>,
    cwd: &Path,
) -> Result<CliAction, CliError> {
    let mut config = Config::default();
    let mut cli_set: HashSet<&'static str> = HashSet::new();
    let known = known_settings();
    let mut cli_known = known.clone();
    cli_known.extend(["help", "version"]);
    let mut help = false;
    let mut version = false;
    let mut stop_flags = false;
    let mut saw_stray_word = false;
    let mut dash_errors: Vec<String> = Vec::new();
    let mut path_checks: Vec<PathOccurrence> = Vec::new();
    let mut saw_empty_jwt_key: Option<String> = None;
    let mut saw_empty_password: Option<String> = None;
    let mut idx = 0;

    while idx < args.len() {
        let arg = &args[idx];
        idx += 1;

        if stop_flags || arg == "-" || !arg.starts_with('-') {
            saw_stray_word = true;
            continue;
        }
        if arg == "--" {
            stop_flags = true;
            continue;
        }

        if let Some(long) = arg.strip_prefix("--") {
            let (name, inline_val) = match long.split_once('=') {
                Some((k, v)) => (k, Some(v)),
                None => (long, None),
            };
            if name == "help" {
                help = parse_meta_bool("help", inline_val)?;
                continue;
            }
            if name == "version" {
                version = parse_meta_bool("version", inline_val)?;
                continue;
            }
            let spec = find_long_flag(name)
                .ok_or_else(|| CliError::new(unknown_flag_error(name, &cli_known)))?;
            let (val, joined) = match (spec.kind, inline_val) {
                (FlagKind::Bool, None) => (None, false),
                (_, Some(v)) => (Some(v), true),
                (_, None) => {
                    let next = args.get(idx).ok_or_else(|| {
                        CliError::new(format!("flag needs an argument: --{name}"))
                    })?;
                    idx += 1;
                    (Some(next.as_str()), false)
                }
            };
            if let Some(raw) = val {
                if let Some(msg) = dash_value_error(spec, raw, joined) {
                    dash_errors.push(msg);
                    continue;
                }
                if spec.name == "path" {
                    path_checks.push(PathOccurrence {
                        flag: format!("--{}", spec.name),
                        value: raw.to_owned(),
                        short_joined: false,
                    });
                }
                if raw.is_empty() {
                    if spec.name == "jwt-key" {
                        saw_empty_jwt_key = Some("flag \"--jwt-key\"".to_owned());
                    } else if spec.name == "password" {
                        saw_empty_password = Some("flag \"--password\"".to_owned());
                    }
                }
            }
            apply_cli_value(&mut config, &mut cli_set, spec, val, None, &known)?;
        } else {
            let chars = &arg[1..];
            let mut pos = 0;
            while pos < chars.len() {
                let ch = chars[pos..]
                    .chars()
                    .next()
                    .expect("loop guards non-empty slice");
                let rest = &chars[pos + ch.len_utf8()..];

                if ch == 'h' || ch == 'v' {
                    let (flag_name, target) = if ch == 'h' {
                        ("help", &mut help)
                    } else {
                        ("version", &mut version)
                    };
                    if let Some(raw) = rest.strip_prefix('=') {
                        *target = parse_meta_bool(flag_name, Some(raw))?;
                        break;
                    }
                    if let Some(next_ch) = rest.chars().next()
                        && next_ch != 'h'
                        && next_ch != 'v'
                        && find_short_flag(next_ch).is_none()
                    {
                        return Err(CliError::new(invalid_short_flag_error(chars, &cli_known)));
                    }
                    *target = true;
                    pos += ch.len_utf8();
                    continue;
                }

                let Some(spec) = find_short_flag(ch) else {
                    if !rest.is_empty() || pos > 0 {
                        return Err(CliError::new(invalid_short_flag_error(chars, &cli_known)));
                    }
                    return Err(CliError::new(format!("unknown flag \"-{ch}\"")));
                };
                match spec.kind {
                    FlagKind::Bool => {
                        if let Some(raw) = rest.strip_prefix('=') {
                            apply_cli_value(
                                &mut config,
                                &mut cli_set,
                                spec,
                                Some(raw),
                                None,
                                &known,
                            )?;
                            break;
                        }
                        apply_cli_value(&mut config, &mut cli_set, spec, None, None, &known)?;
                        pos += ch.len_utf8();
                    }
                    _ => {
                        let (val, joined, short_joined) = if !rest.is_empty() {
                            (
                                rest.strip_prefix('=').unwrap_or(rest),
                                true,
                                !rest.starts_with('='),
                            )
                        } else {
                            let next = args.get(idx).ok_or_else(|| {
                                CliError::new(format!("flag needs an argument: -{ch}"))
                            })?;
                            idx += 1;
                            (next.as_str(), false, false)
                        };
                        if let Some(msg) = dash_value_error(spec, val, joined) {
                            dash_errors.push(msg);
                            break;
                        }
                        if spec.name == "path" {
                            path_checks.push(PathOccurrence {
                                flag: format!("-{ch}"),
                                value: val.to_owned(),
                                short_joined,
                            });
                        }
                        apply_cli_value(
                            &mut config,
                            &mut cli_set,
                            spec,
                            Some(val),
                            short_joined.then_some(ch),
                            &known,
                        )?;
                        break;
                    }
                }
            }
        }
    }

    if help {
        return Ok(CliAction::Help(format_help()));
    }
    if version {
        return Ok(CliAction::Version(format!("http-server version {VERSION}")));
    }

    if let Some(msg) = dash_errors.into_iter().next() {
        return Err(CliError::new(msg));
    }
    for check in &path_checks {
        if let Some(msg) = path_mistake(&known, check) {
            return Err(CliError::new(msg));
        }
    }
    if saw_stray_word {
        return Err(CliError::new(STRAY_WORD_ERROR));
    }

    let yaml_config = load_yaml_config(cwd, &config.config_file_prefix, &known)?;
    if let Some(loaded) = yaml_config.as_ref() {
        config.loaded_config_path = Some(loaded.path.clone());
        config.loaded_config_identity = loaded.identity;
        config.loaded_config_handle = loaded.handle.clone();
    }

    for spec in FLAGS {
        if cli_set.contains(spec.name) {
            continue;
        }
        let mut env_applied = false;
        for candidate in env_candidates(env, spec) {
            let Some(val) = env.get(&candidate) else {
                continue;
            };
            if val.is_empty() {
                if spec.name == "jwt-key" && saw_empty_jwt_key.is_none() {
                    saw_empty_jwt_key = Some(format!("environment variable {candidate:?}"));
                } else if spec.name == "password" && saw_empty_password.is_none() {
                    saw_empty_password = Some(format!("environment variable {candidate:?}"));
                }
                continue;
            }
            if spec.kind == FlagKind::Bool
                && matches!(candidate.as_str(), "GZIP" | "CORS")
                && parse_env_bool(val).is_none()
            {
                config.startup_warnings.push(format!(
                    "ignoring invalid boolean value for environment variable {candidate:?}: expected true, false, yes, no, on, off, 1, or 0"
                ));
                continue;
            }
            apply_str_value(
                &mut config,
                spec,
                val,
                &format!("environment variable {candidate:?}"),
                true,
            )?;
            env_applied = true;
            break;
        }
        if env_applied {
            continue;
        }
        if let Some(loaded) = yaml_config.as_ref()
            && let Some(yaml_val) = loaded.values.get(spec.name)
        {
            if matches!(yaml_val, RawValue::Str(s) if s.is_empty()) {
                if spec.name == "jwt-key" && saw_empty_jwt_key.is_none() {
                    saw_empty_jwt_key = Some(format!("configuration file {:?}", loaded.path));
                } else if spec.name == "password" && saw_empty_password.is_none() {
                    saw_empty_password = Some(format!("configuration file {:?}", loaded.path));
                }
            }
            apply_yaml_value(&mut config, spec, yaml_val, &loaded.path)?;
        }
    }

    let yaml_has_username = yaml_config
        .as_ref()
        .is_some_and(|loaded| loaded.values.contains_key("username"));
    let explicit_username =
        cli_set.contains("username") || yaml_has_username || !config.username.is_empty();
    let has_ambient_username = env.get("USERNAME").is_some_and(|v| !v.is_empty());

    if !explicit_username
        && !config.password.is_empty()
        && let Some(user) = env.get("USERNAME").filter(|v| !v.is_empty())
    {
        config.username = user.to_owned();
    }

    if let Some(source) = saw_empty_jwt_key
        && config.jwt_signing_key.is_empty()
        && !config.is_basic_auth_enabled()
    {
        return Err(CliError::new(format!(
            "{source} is set but empty: provide a signing key or remove the empty setting"
        )));
    }

    if !explicit_username
        && has_ambient_username
        && config.password.is_empty()
        && config.jwt_signing_key.is_empty()
    {
        if let Some(source) = saw_empty_password {
            return Err(CliError::new(format!(
                "{source} is set but empty while USERNAME is set: provide a password or remove the empty setting"
            )));
        }
        config.startup_warnings.push(
            "USERNAME environment variable is set without a password and was ignored; no authentication is active".to_owned(),
        );
    }

    if !config.custom_css.is_empty() {
        config
            .skip_force_download_files
            .push(config.custom_css.clone());
    }

    Ok(CliAction::Run(config))
}

struct PathOccurrence {
    flag: String,
    value: String,
    short_joined: bool,
}

fn known_settings() -> Vec<&'static str> {
    FLAGS.iter().map(|spec| spec.name).collect()
}

fn starts_with_flag_dash(value: &str) -> bool {
    let mut chars = value.chars();
    matches!(
        (chars.next(), chars.next()),
        (Some(first), Some(second)) if DASHES.contains(&first) && !second.is_whitespace()
    )
}

fn dash_value_error(spec: &FlagSpec, value: &str, joined: bool) -> Option<String> {
    if !joined && starts_with_flag_dash(value) {
        return Some(format!(
            "the value after the \"--{}\" flag starts with a dash and is not shown, as it may be another flag: a value that starts with a dash is joined to its flag with an equals sign",
            spec.name
        ));
    }
    if matches!(spec.kind, FlagKind::StringSlice) && DASH_ITEM_RE.is_match(value) {
        return Some(format!(
            "the \"--{}\" flag has an item that starts with a dash and is not shown, as it may be another flag: give such an item on its own, joined to the flag with an equals sign and with nothing before its dash",
            spec.name
        ));
    }
    None
}

fn unknown_flag_error(name: &str, known: &[&str]) -> String {
    let mut msg = if printable_name(name, known) {
        format!("unknown flag \"--{name}\"")
    } else {
        "unknown flag, not shown because it may include a value (separate them with a space or an equals sign)".to_owned()
    };
    if let Some(guess) = intended_setting(name, known) {
        let _ = write!(msg, ": did you mean \"--{guess}\"?");
    }
    msg
}

fn invalid_short_flag_error(written: &str, known: &[&str]) -> String {
    let mut msg =
        "invalid flag: names longer than one letter are written with two dashes".to_owned();
    if let Some(guess) = intended_setting(written, known) {
        let _ = write!(msg, ", did you mean \"--{guess}\"?");
    }
    msg
}

fn printable_name(name: &str, known: &[&str]) -> bool {
    if !SETTING_NAME_RE.is_match(name) {
        return false;
    }

    if name.chars().any(|c| c.is_ascii_digit())
        && !closest_setting(name, known).is_some_and(|s| s.chars().any(|c| c.is_ascii_digit()))
    {
        return false;
    }

    let likely_secret = closest_setting(name, SECRET_SETTINGS).is_some();
    if !likely_secret && may_hold_secret(name) {
        return false;
    }
    for (idx, _) in name.char_indices() {
        let start = &name[..idx];
        if let Some(guess) = closest_setting(start, SECRET_SETTINGS)
            && (!likely_secret || start.len() >= guess.len())
        {
            return false;
        }
    }

    true
}

fn intended_setting<'a>(text: &str, known: &[&'a str]) -> Option<&'a str> {
    let prefix = match text.find(SETTING_SEPARATORS) {
        Some(idx) => &text[..idx],
        None => text,
    };
    closest_setting(prefix, known)
}

fn closest_setting<'a>(name: &str, known: &[&'a str]) -> Option<&'a str> {
    let normalized = name.to_lowercase().replace('_', "-");
    let mut best: Option<(&'a str, usize)> = None;
    for &candidate in known {
        let dist = edit_distance(&normalized, candidate);
        let max_len = normalized.chars().count().max(candidate.chars().count());
        if dist <= allowed_typos(max_len) && best.is_none_or(|(_, best_dist)| dist < best_dist) {
            best = Some((candidate, dist));
        }
    }
    best.map(|(candidate, _)| candidate)
}

fn allowed_typos(length: usize) -> usize {
    match length {
        0..=4 => 0,
        5..=7 => 1,
        _ => 2,
    }
}

fn edit_distance(a: &str, b: &str) -> usize {
    let b_chars: Vec<char> = b.chars().collect();
    let mut prev: Vec<usize> = (0..=b_chars.len()).collect();
    let mut cur = vec![0usize; b_chars.len() + 1];

    for (i, a_ch) in a.chars().enumerate() {
        cur[0] = i + 1;
        for (j, &b_ch) in b_chars.iter().enumerate() {
            let cost = usize::from(a_ch != b_ch);
            cur[j + 1] = (prev[j + 1] + 1).min(cur[j] + 1).min(prev[j] + cost);
        }
        std::mem::swap(&mut prev, &mut cur);
    }

    prev[b_chars.len()]
}

fn path_mistake(known: &[&str], check: &PathOccurrence) -> Option<String> {
    if fs::metadata(&check.value).is_ok_and(|meta| meta.is_dir()) {
        return None;
    }

    if check.short_joined
        && let Some(guess) = intended_setting(&format!("d{}", check.value), known)
    {
        return Some(format!(
            "the path given to the \"-d\" flag is not a directory; if you meant \"--{guess}\", write it with two dashes"
        ));
    }

    if !may_hold_secret(&check.value) {
        return Some(format!(
            "the path {:?} given to the {:?} flag is not a directory",
            check.value, check.flag
        ));
    }

    let mut msg = "the \"path\" setting given in the command line is not a directory, and is not shown because it may hold a secret".to_owned();
    if let Some(guess) = intended_setting(&check.value, known) {
        let _ = write!(
            msg,
            "; if you meant the \"{guess}\" setting, write it as a flag, as in \"--{guess}\""
        );
    }
    Some(msg)
}

fn find_long_flag(name: &str) -> Option<&'static FlagSpec> {
    FLAGS.iter().find(|spec| spec.name == name)
}

fn find_short_flag(short: char) -> Option<&'static FlagSpec> {
    FLAGS.iter().find(|spec| spec.short == Some(short))
}

fn parse_meta_bool(name: &str, inline: Option<&str>) -> Result<bool, CliError> {
    match inline {
        None => Ok(true),
        Some(raw) => parse_go_bool(raw)
            .ok_or_else(|| CliError::new(format!("invalid boolean value for --{name}"))),
    }
}

fn apply_cli_value(
    config: &mut Config,
    cli_set: &mut HashSet<&'static str>,
    spec: &FlagSpec,
    val: Option<&str>,
    short_joined: Option<char>,
    known: &[&str],
) -> Result<(), CliError> {
    match (spec.kind, val) {
        (FlagKind::Bool, None) => set_bool(config, spec.name, true),
        (FlagKind::StringSlice, Some(raw)) => {
            let parsed = parse_csv_list(raw).map_err(|err| {
                CliError::new(format!("invalid value for --{}: {err}", spec.name))
            })?;
            if cli_set.insert(spec.name) {
                config.force_download_extensions = parsed;
            } else {
                config.force_download_extensions.extend(parsed);
            }
            return Ok(());
        }
        (_, Some(raw)) => {
            if let Err(err) = apply_str_value(
                config,
                spec,
                raw,
                &format!("flag \"--{}\"", spec.name),
                false,
            ) {
                if let Some(ch) = short_joined
                    && let Some(guess) = intended_setting(&format!("{ch}{raw}"), known)
                {
                    return Err(CliError::new(format!(
                        "{err}; if you meant \"--{guess}\", write it with two dashes"
                    )));
                }
                return Err(err);
            }
        }
        (_, None) => {
            return Err(CliError::new(format!(
                "flag needs an argument: --{}",
                spec.name
            )));
        }
    }
    cli_set.insert(spec.name);
    Ok(())
}

fn apply_str_value(
    config: &mut Config,
    spec: &FlagSpec,
    raw: &str,
    source: &str,
    allow_bool_words: bool,
) -> Result<(), CliError> {
    match spec.kind {
        FlagKind::Int => {
            let parsed = parse_go_int(raw).ok_or_else(|| {
                CliError::new(format!(
                    "invalid value for {source}: must be a whole number"
                ))
            })?;
            set_int(config, spec.name, parsed);
        }
        FlagKind::Bool => {
            let parsed = if allow_bool_words {
                parse_env_bool(raw)
            } else {
                parse_go_bool(raw)
            }
            .ok_or_else(|| {
                let expected = if allow_bool_words {
                    "must be true or false (yes, no, on and off also work)"
                } else {
                    "must be true or false"
                };
                CliError::new(format!("invalid value for {source}: {expected}"))
            })?;
            set_bool(config, spec.name, parsed);
        }
        FlagKind::Str => set_str(config, spec.name, raw.to_owned()),
        FlagKind::StringSlice => {
            let parsed = parse_csv_list(raw)
                .map_err(|err| CliError::new(format!("invalid value for {source}: {err}")))?;
            config.force_download_extensions = parsed;
        }
    }
    Ok(())
}

fn apply_yaml_value(
    config: &mut Config,
    spec: &FlagSpec,
    value: &RawValue,
    config_path: &Path,
) -> Result<(), CliError> {
    match spec.kind {
        FlagKind::Int => {
            let parsed = match value {
                RawValue::Int(n) => i64::try_from(*n).map_err(|_| {
                    CliError::new(format!(
                        "invalid value for {:?} in {config_path:?}: integer out of range",
                        spec.name
                    ))
                })?,
                RawValue::Uint(n) => i64::try_from(*n).map_err(|_| {
                    CliError::new(format!(
                        "invalid value for {:?} in {config_path:?}: integer out of range",
                        spec.name
                    ))
                })?,
                other => {
                    return Err(CliError::new(format!(
                        "invalid value for {:?} in {config_path:?}: expected integer, got {}",
                        spec.name,
                        other.kind_name()
                    )));
                }
            };
            set_int(config, spec.name, parsed);
        }
        FlagKind::Bool => {
            let RawValue::Bool(b) = value else {
                return Err(CliError::new(format!(
                    "invalid value for {:?} in {config_path:?}: expected boolean, got {}",
                    spec.name,
                    value.kind_name()
                )));
            };
            set_bool(config, spec.name, *b);
        }
        FlagKind::Str => {
            let RawValue::Str(s) = value else {
                return Err(CliError::new(format!(
                    "invalid value for {:?} in {config_path:?}: expected string, got {}",
                    spec.name,
                    value.kind_name()
                )));
            };
            set_str(config, spec.name, s.clone());
        }
        FlagKind::StringSlice => match value {
            RawValue::Str(s) => {
                let parsed = parse_csv_list(s).map_err(|err| {
                    CliError::new(format!(
                        "invalid value for {:?} in {config_path:?}: {err}",
                        spec.name
                    ))
                })?;
                config.force_download_extensions = parsed;
            }
            RawValue::Seq(items) => {
                let mut out = Vec::with_capacity(items.len());
                for item in items {
                    let RawValue::Str(s) = item else {
                        return Err(CliError::new(format!(
                            "invalid value for {:?} in {config_path:?}: expected string element, got {}",
                            spec.name,
                            item.kind_name()
                        )));
                    };
                    if s.trim().is_empty() {
                        return Err(CliError::new(format!(
                            "invalid value for {:?} in {config_path:?}: has an empty item",
                            spec.name
                        )));
                    }
                    out.push(s.clone());
                }
                config.force_download_extensions = out;
            }
            other => {
                return Err(CliError::new(format!(
                    "invalid value for {:?} in {config_path:?}: expected sequence of strings or CSV string, got {}",
                    spec.name,
                    other.kind_name()
                )));
            }
        },
    }
    Ok(())
}

fn set_int(config: &mut Config, name: &str, value: i64) {
    match name {
        "port" => config.port = value,
        "custom-404-code" => config.custom_not_found_status_code = value,
        _ => unreachable!("unknown int flag {name}"),
    }
}

fn set_bool(config: &mut Config, name: &str, value: bool) {
    match name {
        "cors" => config.cors_enabled = value,
        "hide-links" => config.hide_links = value,
        "disable-cache-buster" => config.disable_cache_buster = value,
        "disable-markdown" => config.disable_markdown = value,
        "markdown-before-dir" => config.markdown_before_dir = value,
        "markdown-allow-html" => config.markdown_allow_html = value,
        "ensure-unexpired-jwt" => config.validate_timed_jwt = value,
        "disable-etag" => config.etag_disabled = value,
        "gzip" => config.gzip_enabled = value,
        "disable-redirects" => config.disable_redirects = value,
        "disable-directory-listing" => config.disable_directory_list = value,
        "hide-files-in-markdown" => config.hide_files_in_markdown = value,
        "render-all-markdown" => config.full_markdown_render = value,
        _ => unreachable!("unknown bool flag {name}"),
    }
}

fn set_str(config: &mut Config, name: &str, value: String) {
    match name {
        "path" => config.path = value,
        "pathprefix" => config.path_prefix = value,
        "username" => config.username = value,
        "password" => config.password = value,
        "title" => config.page_title = value,
        "jwt-key" => config.jwt_signing_key = value,
        "banner" => config.banner_markdown = value,
        "etag-max-size" => config.etag_max_size = value,
        "custom-404" => config.custom_not_found_page = value,
        "custom-css-file" => config.custom_css = value,
        _ => unreachable!("unknown string flag {name}"),
    }
}

fn env_candidates(env: &HashMap<String, String>, spec: &FlagSpec) -> Vec<String> {
    let base = spec.name.replace('-', "_").to_ascii_uppercase();
    let mut names = Vec::with_capacity(2 + spec.env_aliases.len());
    if spec.allow_unprefixed_env && env.contains_key(&base) {
        names.push(base.clone());
    }

    let prefixed = format!("{ENV_VAR_PREFIX}{base}");
    if env.contains_key(&prefixed) {
        names.push(prefixed);
    }

    for alias in spec.env_aliases {
        if env.contains_key(*alias) {
            names.push((*alias).to_owned());
        }
    }

    names
}

fn parse_go_int(raw: &str) -> Option<i64> {
    let (negative, rest) = if let Some(s) = raw.strip_prefix('-') {
        (true, s)
    } else if let Some(s) = raw.strip_prefix('+') {
        (false, s)
    } else {
        (false, raw)
    };

    if rest.is_empty() {
        return None;
    }

    let (radix, digits, allow_leading_underscore) =
        if let Some(s) = rest.strip_prefix("0x").or_else(|| rest.strip_prefix("0X")) {
            (16, s, true)
        } else if let Some(s) = rest.strip_prefix("0o").or_else(|| rest.strip_prefix("0O")) {
            (8, s, true)
        } else if let Some(s) = rest.strip_prefix("0b").or_else(|| rest.strip_prefix("0B")) {
            (2, s, true)
        } else if rest.starts_with('0') {
            (8, rest, false)
        } else {
            (10, rest, false)
        };

    if digits.is_empty() {
        return None;
    }

    let mut mag: u64 = 0;
    let mut saw_digit = false;
    let mut prev_underscore = false;

    for ch in digits.chars() {
        if ch == '_' {
            if prev_underscore || (!saw_digit && !allow_leading_underscore) {
                return None;
            }
            prev_underscore = true;
            continue;
        }
        let digit = ch.to_digit(radix)?;
        mag = mag
            .checked_mul(u64::from(radix))?
            .checked_add(u64::from(digit))?;
        saw_digit = true;
        prev_underscore = false;
    }

    if !saw_digit || prev_underscore {
        return None;
    }

    if negative {
        let min_abs = u64::try_from(i64::MAX).expect("i64::MAX is non-negative") + 1;
        if mag == min_abs {
            Some(i64::MIN)
        } else {
            i64::try_from(mag).ok().map(|v| -v)
        }
    } else {
        i64::try_from(mag).ok()
    }
}

fn parse_go_bool(raw: &str) -> Option<bool> {
    match raw {
        "1" | "t" | "T" | "true" | "TRUE" | "True" => Some(true),
        "0" | "f" | "F" | "false" | "FALSE" | "False" => Some(false),
        _ => None,
    }
}

fn parse_env_bool(raw: &str) -> Option<bool> {
    if let Some(b) = parse_go_bool(raw) {
        return Some(b);
    }
    match raw.to_ascii_lowercase().as_str() {
        "yes" | "on" => Some(true),
        "no" | "off" => Some(false),
        _ => None,
    }
}

fn parse_csv_list(raw: &str) -> Result<Vec<String>, &'static str> {
    if raw.is_empty() {
        return Ok(Vec::new());
    }

    let mut fields = Vec::new();
    let mut current = String::new();
    let mut chars = raw.chars().peekable();
    let mut in_quotes = false;
    let mut at_field_start = true;
    let mut just_closed_quote = false;

    while let Some(ch) = chars.next() {
        if in_quotes {
            if ch == '"' {
                if chars.peek() == Some(&'"') {
                    chars.next();
                    current.push('"');
                } else {
                    in_quotes = false;
                    just_closed_quote = true;
                }
            } else {
                current.push(ch);
            }
            continue;
        }

        if just_closed_quote {
            if ch == ',' {
                fields.push(std::mem::take(&mut current));
                at_field_start = true;
                just_closed_quote = false;
                continue;
            }
            return Err("unexpected character after closing quote");
        }

        match ch {
            ',' => {
                fields.push(std::mem::take(&mut current));
                at_field_start = true;
            }
            '"' if at_field_start => {
                in_quotes = true;
                at_field_start = false;
            }
            '"' => return Err("unexpected quote in unquoted field"),
            _ => {
                current.push(ch);
                at_field_start = false;
            }
        }
    }

    if in_quotes {
        return Err("unterminated quoted field");
    }

    fields.push(current);
    if fields.iter().any(|item| item.trim().is_empty()) {
        return Err("has an empty item");
    }
    Ok(fields)
}

fn format_help() -> String {
    let mut out = String::from(
        "A simple HTTP server and a directory listing tool.\n\nUsage:\n  http-server [flags]\n\nFlags:\n",
    );

    let mut rows = Vec::with_capacity(FLAGS.len() + 2);
    for spec in FLAGS {
        let short = match spec.short {
            Some(c) => format!("-{c}, "),
            None => "    ".to_owned(),
        };
        let kind = match spec.kind {
            FlagKind::Int => " int",
            FlagKind::Bool => "",
            FlagKind::Str => " string",
            FlagKind::StringSlice => " strings",
        };
        let left = format!("  {short}--{}{kind}", spec.name);
        let default = if spec.default_display.is_empty() {
            String::new()
        } else {
            format!(" (default {})", spec.default_display)
        };
        rows.push((left, format!("{}{default}", spec.description)));
    }
    rows.push(("  -h, --help".to_owned(), "help for http-server".to_owned()));
    rows.push((
        "  -v, --version".to_owned(),
        "version for http-server".to_owned(),
    ));

    let width = rows.iter().map(|(left, _)| left.len()).max().unwrap_or(0);
    for (left, desc) in rows {
        writeln!(out, "{left:<width$}   {desc}").expect("writing to String cannot fail");
    }
    out
}

struct LoadedYamlConfig {
    path: PathBuf,
    identity: Option<(u64, u64)>,
    handle: Option<ConfigFileHandle>,
    values: HashMap<String, RawValue>,
}

fn load_yaml_config(
    cwd: &Path,
    prefix: &str,
    known: &[&str],
) -> Result<Option<LoadedYamlConfig>, CliError> {
    let prefix = if prefix.is_empty() {
        CONFIG_FILE_PREFIX
    } else {
        prefix
    };

    let candidates = YAML_EXTENSIONS
        .iter()
        .map(|ext| (cwd.join(format!("{prefix}.{ext}")), false))
        .chain(std::iter::once((cwd.join(prefix), true)));

    for (candidate, is_extensionless) in candidates {
        let link_meta = match fs::symlink_metadata(&candidate) {
            Ok(meta) => meta,
            Err(err) if err.kind() == io::ErrorKind::NotFound => continue,
            Err(err) => {
                return Err(CliError::new(format!(
                    "unable to read configuration file {candidate:?}: {err}"
                )));
            }
        };
        if is_extensionless && link_meta.file_type().is_dir() {
            continue;
        }

        let mut file = match open_regular_config(&candidate) {
            Ok(file) => file,
            Err(err) if err.kind() == io::ErrorKind::NotFound => {
                if link_meta.file_type().is_symlink() {
                    return Err(CliError::new(format!(
                        "configuration file {candidate:?} is a link to a file that does not exist"
                    )));
                }
                continue;
            }
            Err(err) => {
                return Err(CliError::new(format!(
                    "unable to read configuration file {candidate:?}: {err}"
                )));
            }
        };

        let mut contents = String::new();
        file.read_to_string(&mut contents).map_err(|err| {
            CliError::new(format!(
                "unable to read configuration file {candidate:?}: {err}"
            ))
        })?;

        let abs_path = std::path::absolute(&candidate).unwrap_or_else(|_| candidate.clone());
        let values = parse_yaml_stream(&contents, known).map_err(|err| {
            CliError::new(format!(
                "unable to parse configuration file {abs_path:?}: {err}"
            ))
        })?;

        #[cfg(unix)]
        let (identity, handle) = {
            use std::os::unix::fs::MetadataExt;
            use std::sync::Arc;
            let identity = file.metadata().ok().map(|meta| (meta.dev(), meta.ino()));
            (identity, Some(ConfigFileHandle(Arc::new(file))))
        };
        #[cfg(not(unix))]
        let (identity, handle) = (None, None);

        return Ok(Some(LoadedYamlConfig {
            path: abs_path,
            identity,
            handle,
            values,
        }));
    }

    Ok(None)
}

#[cfg(any(not(unix), test))]
fn normalize_non_unix_dir_open_error(
    path: &Path,
    err: io::Error,
    not_regular_msg: &'static str,
) -> io::Error {
    if matches!(
        err.kind(),
        io::ErrorKind::PermissionDenied | io::ErrorKind::IsADirectory
    ) && fs::metadata(path).is_ok_and(|meta| meta.is_dir())
    {
        return io::Error::new(io::ErrorKind::InvalidInput, not_regular_msg);
    }
    err
}

// Check fstat after O_NONBLOCK open: on Linux, reading a FIFO with no writer returns EOF.
fn open_regular_config(path: &Path) -> io::Result<File> {
    const NOT_REGULAR_MSG: &str = "configuration path is not a regular file";
    let mut opts = OpenOptions::new();
    opts.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        opts.custom_flags(libc::O_NONBLOCK);
    }
    #[cfg(unix)]
    let file = opts.open(path)?;
    #[cfg(not(unix))]
    let file = opts
        .open(path)
        .map_err(|err| normalize_non_unix_dir_open_error(path, err, NOT_REGULAR_MSG))?;
    if !file.metadata()?.is_file() {
        return Err(io::Error::new(io::ErrorKind::InvalidInput, NOT_REGULAR_MSG));
    }
    Ok(file)
}

fn parse_yaml_stream(contents: &str, known: &[&str]) -> Result<HashMap<String, RawValue>, String> {
    let entries = parse_raw_yaml_stream(contents)?;
    let mut out = HashMap::new();
    for (key, value) in entries {
        let RawValue::Str(name) = key else {
            return Err(format!(
                "unknown configuration key of type {}",
                key.kind_name()
            ));
        };
        let lower = name.to_lowercase();
        if find_long_flag(&lower).is_none() {
            // A missing colon turns a line into a key with a null value.
            let mut printable = printable_name(&name, known);
            if matches!(value, RawValue::Null) && closest_setting(&name, known).is_none() {
                printable = false;
            }
            let mut msg = if printable {
                format!("unknown configuration key {name:?}")
            } else {
                "unknown configuration key, not shown because it may include a value (separate them with a colon and a space)".to_owned()
            };
            if let Some(guess) = intended_setting(&name, known) {
                let _ = write!(msg, ": did you mean {guess:?}?");
            }
            return Err(msg);
        }
        out.insert(lower, value);
    }
    Ok(out)
}

fn parse_raw_yaml_stream(contents: &str) -> Result<Vec<(RawValue, RawValue)>, String> {
    let mut first_entries: Option<Vec<(RawValue, RawValue)>> = None;

    for document in serde_yaml::Deserializer::from_str(contents) {
        if first_entries.is_some() {
            return Err(
                "configuration file has more than one YAML document: write all the settings in one, without \"---\" between them".to_owned(),
            );
        }
        let mut value = RawValue::deserialize(document).map_err(|err| format_yaml_error(&err))?;
        resolve_merges(&mut value, 0)?;

        let entries = match value {
            RawValue::Null => Vec::new(),
            RawValue::Map(entries) => entries,
            other => {
                return Err(format!(
                    "expected YAML mapping at document root, got {}",
                    other.kind_name()
                ));
            }
        };

        first_entries = Some(entries);
    }

    Ok(first_entries.unwrap_or_default())
}

// Report only line and column because serde_yaml error text can echo raw scalar values.
fn format_yaml_error(err: &serde_yaml::Error) -> String {
    match err.location() {
        Some(loc) => format!(
            "invalid YAML at line {}, column {}",
            loc.line(),
            loc.column()
        ),
        None => "invalid YAML".to_owned(),
    }
}

#[derive(Debug, Clone)]
enum RawValue {
    Null,
    Bool(bool),
    Int(i128),
    Uint(u128),
    Float(f64),
    Str(String),
    Seq(Vec<RawValue>),
    Map(Vec<(RawValue, RawValue)>),
}

impl RawValue {
    fn kind_name(&self) -> &'static str {
        match self {
            Self::Null => "null",
            Self::Bool(_) => "boolean",
            Self::Int(_) | Self::Uint(_) => "integer",
            Self::Float(_) => "float",
            Self::Str(_) => "string",
            Self::Seq(_) => "sequence",
            Self::Map(_) => "mapping",
        }
    }
}

#[derive(Hash, PartialEq, Eq)]
enum KeyId {
    Null,
    Bool(bool),
    Int(i128),
    Uint(u128),
    Float(u64),
    Str(String),
    Seq(Vec<KeyId>),
    Map(Vec<(KeyId, KeyId)>),
}

impl RawValue {
    fn key_id(&self) -> KeyId {
        match self {
            Self::Null => KeyId::Null,
            Self::Bool(b) => KeyId::Bool(*b),
            Self::Int(n) => KeyId::Int(*n),
            Self::Uint(n) => KeyId::Uint(*n),
            Self::Float(f) => KeyId::Float(f.to_bits()),
            Self::Str(s) => KeyId::Str(s.to_lowercase()),
            Self::Seq(items) => KeyId::Seq(items.iter().map(Self::key_id).collect()),
            Self::Map(entries) => KeyId::Map(
                entries
                    .iter()
                    .map(|(k, v)| (k.key_id(), v.key_id()))
                    .collect(),
            ),
        }
    }
}

impl<'de> Deserialize<'de> for RawValue {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: Deserializer<'de>,
    {
        deserializer.deserialize_any(RawValueVisitor)
    }
}

struct RawValueVisitor;

impl<'de> Visitor<'de> for RawValueVisitor {
    type Value = RawValue;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("any valid YAML value")
    }

    fn visit_bool<E>(self, value: bool) -> Result<Self::Value, E> {
        Ok(RawValue::Bool(value))
    }

    fn visit_i64<E>(self, value: i64) -> Result<Self::Value, E> {
        Ok(RawValue::Int(i128::from(value)))
    }

    fn visit_i128<E>(self, value: i128) -> Result<Self::Value, E> {
        Ok(RawValue::Int(value))
    }

    fn visit_u64<E>(self, value: u64) -> Result<Self::Value, E> {
        Ok(RawValue::Uint(u128::from(value)))
    }

    fn visit_u128<E>(self, value: u128) -> Result<Self::Value, E> {
        Ok(RawValue::Uint(value))
    }

    fn visit_f64<E>(self, value: f64) -> Result<Self::Value, E> {
        Ok(RawValue::Float(value))
    }

    fn visit_str<E>(self, value: &str) -> Result<Self::Value, E> {
        Ok(RawValue::Str(value.to_owned()))
    }

    fn visit_string<E>(self, value: String) -> Result<Self::Value, E> {
        Ok(RawValue::Str(value))
    }

    fn visit_unit<E>(self) -> Result<Self::Value, E> {
        Ok(RawValue::Null)
    }

    fn visit_none<E>(self) -> Result<Self::Value, E> {
        Ok(RawValue::Null)
    }

    fn visit_some<D>(self, deserializer: D) -> Result<Self::Value, D::Error>
    where
        D: Deserializer<'de>,
    {
        Deserialize::deserialize(deserializer)
    }

    fn visit_seq<A>(self, mut seq: A) -> Result<Self::Value, A::Error>
    where
        A: SeqAccess<'de>,
    {
        let mut items = Vec::new();
        while let Some(item) = seq.next_element()? {
            items.push(item);
        }
        Ok(RawValue::Seq(items))
    }

    fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>
    where
        A: MapAccess<'de>,
    {
        let mut entries = Vec::new();
        while let Some((key, value)) = map.next_entry::<RawValue, RawValue>()? {
            entries.push((key, value));
        }
        Ok(RawValue::Map(entries))
    }
}

fn resolve_merges(node: &mut RawValue, merge_depth: usize) -> Result<(), String> {
    if merge_depth > MAX_MERGE_DEPTH {
        return Err("YAML merge nesting limit exceeded".to_owned());
    }

    match node {
        RawValue::Seq(items) => {
            for item in items {
                resolve_merges(item, merge_depth)?;
            }
        }
        RawValue::Map(entries) => {
            let mut merge_target = None;
            let mut kept = Vec::with_capacity(entries.len());
            let mut existing = HashSet::with_capacity(entries.len());

            for (key, mut value) in std::mem::take(entries) {
                if !existing.insert(key.key_id()) {
                    return Err("duplicate YAML key".to_owned());
                }
                if matches!(&key, RawValue::Str(s) if s == "<<") {
                    resolve_merges(&mut value, merge_depth + 1)?;
                    merge_target = Some(value);
                } else {
                    resolve_merges(&mut value, merge_depth)?;
                    kept.push((key, value));
                }
            }

            if let Some(target) = merge_target {
                apply_merge_target(target, &mut kept, &mut existing)?;
            }
            *entries = kept;
        }
        _ => {}
    }

    Ok(())
}

fn apply_merge_target(
    target: RawValue,
    entries: &mut Vec<(RawValue, RawValue)>,
    existing: &mut HashSet<KeyId>,
) -> Result<(), String> {
    match target {
        RawValue::Map(merged) => insert_merged(merged, entries, existing),
        RawValue::Seq(sources) => {
            for source in sources {
                match source {
                    RawValue::Map(merged) => insert_merged(merged, entries, existing),
                    other => {
                        return Err(format!(
                            "YAML merge sequence entries must be mappings, got {}",
                            other.kind_name()
                        ));
                    }
                }
            }
        }
        other => {
            return Err(format!(
                "YAML merge value must be a mapping or sequence of mappings, got {}",
                other.kind_name()
            ));
        }
    }
    Ok(())
}

fn insert_merged(
    merged: Vec<(RawValue, RawValue)>,
    entries: &mut Vec<(RawValue, RawValue)>,
    existing: &mut HashSet<KeyId>,
) {
    for (k, v) in merged {
        if existing.insert(k.key_id()) {
            entries.push((k, v));
        }
    }
}

#[cfg(test)]
mod tests {
    use std::fs;
    #[cfg(unix)]
    use std::time::{Duration, Instant};

    use tempfile::TempDir;

    use super::*;

    fn args(items: &[&str]) -> Vec<String> {
        items.iter().map(|s| (*s).to_owned()).collect()
    }

    fn env_of(pairs: &[(&str, &str)]) -> HashMap<String, String> {
        pairs
            .iter()
            .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
            .collect()
    }

    fn run_cfg(items: &[&str], env: &HashMap<String, String>, cwd: &Path) -> Config {
        match parse_cli(&args(items), env, cwd).unwrap() {
            CliAction::Run(cfg) => cfg,
            other => panic!("expected CliAction::Run, got {other:?}"),
        }
    }

    #[test]
    fn parses_all_26_long_flags() {
        let dir = TempDir::new().unwrap();
        let site = dir.path().join("site");
        fs::create_dir(&site).unwrap();
        let site_str = site.to_string_lossy().into_owned();
        let custom_404 = site.join("404.html").to_string_lossy().into_owned();
        let custom_css = site.join("custom.css").to_string_lossy().into_owned();
        let cfg = run_cfg(
            &[
                "--port",
                "8081",
                "--path",
                &site_str,
                "--pathprefix",
                "/app/",
                "--cors",
                "--username",
                "alice",
                "--password",
                "secret",
                "--title",
                "My Site",
                "--hide-links",
                "--disable-cache-buster",
                "--disable-markdown",
                "--markdown-before-dir",
                "--markdown-allow-html",
                "--jwt-key",
                "jwt-secret",
                "--ensure-unexpired-jwt",
                "--banner",
                "# Hi",
                "--disable-etag",
                "--etag-max-size",
                "12M",
                "--gzip",
                "--disable-redirects",
                "--disable-directory-listing",
                "--custom-404",
                &custom_404,
                "--custom-404-code",
                "410",
                "--hide-files-in-markdown",
                "--custom-css-file",
                &custom_css,
                "--render-all-markdown",
                "--force-download-extensions",
                "jpg,min.js",
            ],
            &HashMap::new(),
            dir.path(),
        );

        assert_eq!(cfg.port, 8081);
        assert_eq!(cfg.path, site_str);
        assert_eq!(cfg.path_prefix, "/app/");
        assert!(cfg.cors_enabled);
        assert_eq!(cfg.username, "alice");
        assert_eq!(cfg.password, "secret");
        assert_eq!(cfg.page_title, "My Site");
        assert!(cfg.hide_links);
        assert!(cfg.disable_cache_buster);
        assert!(cfg.disable_markdown);
        assert!(cfg.markdown_before_dir);
        assert!(cfg.markdown_allow_html);
        assert_eq!(cfg.jwt_signing_key, "jwt-secret");
        assert!(cfg.validate_timed_jwt);
        assert_eq!(cfg.banner_markdown, "# Hi");
        assert!(cfg.etag_disabled);
        assert_eq!(cfg.etag_max_size, "12M");
        assert!(cfg.gzip_enabled);
        assert!(cfg.disable_redirects);
        assert!(cfg.disable_directory_list);
        assert_eq!(cfg.custom_not_found_page, custom_404);
        assert_eq!(cfg.custom_not_found_status_code, 410);
        assert!(cfg.hide_files_in_markdown);
        assert_eq!(cfg.custom_css, custom_css);
        assert!(cfg.full_markdown_render);
        assert_eq!(cfg.force_download_extensions, vec!["jpg", "min.js"]);
        assert_eq!(cfg.skip_force_download_files, vec![custom_css]);
    }

    #[test]
    fn parses_pflag_shorthands_equals_bools_and_end_of_flags() {
        let dir = TempDir::new().unwrap();
        let site1 = dir.path().join("site1");
        let site2 = dir.path().join("site2");
        fs::create_dir(&site1).unwrap();
        fs::create_dir(&site2).unwrap();
        let d1_arg = format!("-d={}", site1.display());
        let site2_str = site2.to_string_lossy().into_owned();

        let cfg = run_cfg(
            &[
                "-p5001",
                &d1_arg,
                "--cors=true",
                "--gzip=false",
                "--hide-links=1",
                "--disable-etag=0",
                "--",
            ],
            &HashMap::new(),
            dir.path(),
        );
        assert_eq!(cfg.port, 5001);
        assert_eq!(cfg.path, site1.to_string_lossy());
        assert!(cfg.cors_enabled);
        assert!(!cfg.gzip_enabled);
        assert!(cfg.hide_links);
        assert!(!cfg.etag_disabled);

        let cfg2 = run_cfg(&["-p=7000", "-d", &site2_str], &HashMap::new(), dir.path());
        assert_eq!(cfg2.port, 7000);
        assert_eq!(cfg2.path, site2_str);

        assert!(
            parse_cli(
                &args(&["--", "--port", "9999"]),
                &HashMap::new(),
                dir.path()
            )
            .is_err(),
            "words after -- must be rejected as stray positional arguments"
        );
        assert!(
            parse_cli(&args(&["--cors", "false"]), &HashMap::new(), dir.path()).is_err(),
            "space-separated bool value must be rejected as stray positional argument"
        );

        let err = parse_cli(&args(&["--unknown"]), &HashMap::new(), dir.path()).unwrap_err();
        assert!(err.to_string().contains("unknown"), "{err}");
        assert!(parse_cli(&args(&["-z"]), &HashMap::new(), dir.path()).is_err());
        assert!(parse_cli(&args(&["--port"]), &HashMap::new(), dir.path()).is_err());
        assert!(parse_cli(&args(&["-p"]), &HashMap::new(), dir.path()).is_err());
        assert!(parse_cli(&args(&["--port", "abc"]), &HashMap::new(), dir.path()).is_err());
        assert!(parse_cli(&args(&["--cors=maybe"]), &HashMap::new(), dir.path()).is_err());
    }

    #[test]
    fn parses_help_version_and_combined_short_flags() {
        let dir = TempDir::new().unwrap();
        // Malformed config must not block --help or --version.
        fs::write(dir.path().join(".http-server.yaml"), "port: [broken").unwrap();

        match parse_cli(&args(&["--version"]), &HashMap::new(), dir.path()).unwrap() {
            CliAction::Version(text) => {
                assert_eq!(
                    text,
                    format!("http-server version {}", env!("CARGO_PKG_VERSION"))
                );
            }
            other => panic!("expected Version, got {other:?}"),
        }

        match parse_cli(&args(&["-v"]), &HashMap::new(), dir.path()).unwrap() {
            CliAction::Version(text) => {
                assert!(text.starts_with("http-server version "), "{text}");
            }
            other => panic!("expected Version, got {other:?}"),
        }

        for flag in ["--help", "-h", "-vh", "-hp5000"] {
            match parse_cli(&args(&[flag]), &HashMap::new(), dir.path()).unwrap() {
                CliAction::Help(text) => {
                    assert!(text.contains("--port"), "missing --port in help: {text}");
                    assert!(
                        text.contains("--force-download-extensions"),
                        "missing --force-download-extensions in help: {text}"
                    );
                    assert!(
                        text.contains("--version"),
                        "missing --version in help: {text}"
                    );
                    assert!(
                        text.contains("\"exp\" and \"iat\"") && text.contains("\"nbf\""),
                        "ensure-unexpired-jwt help should state exp and iat are required and nbf is always validated: {text}"
                    );
                }
                other => panic!("expected Help for {flag}, got {other:?}"),
            }
        }
    }

    #[test]
    fn parses_csv_and_repeated_force_download_extensions() {
        let dir = TempDir::new().unwrap();
        let env = env_of(&[("FORCE_DOWNLOAD_EXTENSIONS", "env1,env2")]);

        let cfg = run_cfg(
            &[
                "--force-download-extensions",
                "jpg,\"a,b\",Dockerfile",
                "--force-download-extensions=min.js",
            ],
            &env,
            dir.path(),
        );
        assert_eq!(
            cfg.force_download_extensions,
            vec!["jpg", "a,b", "Dockerfile", "min.js"]
        );

        let cleared = run_cfg(&["--force-download-extensions="], &env, dir.path());
        assert!(cleared.force_download_extensions.is_empty());

        let bad_csv = parse_cli(
            &args(&["--force-download-extensions", "\"unclosed"]),
            &HashMap::new(),
            dir.path(),
        );
        assert!(bad_csv.is_err());
    }

    #[test]
    fn enforces_precedence_env_aliases_and_never_reads_path_env() {
        let dir = TempDir::new().unwrap();
        fs::write(
            dir.path().join(".http-server.yaml"),
            "port: 6000\npath: /yaml/path\npathprefix: /yaml/\nusername: yaml_user\npassword: yaml_pass\ntitle: YAML Title\ncors: true\n",
        )
        .unwrap();

        let env = env_of(&[
            ("PATH", "/usr/bin:/bin"),
            ("PORT", "7000"),
            ("FILE_SERVER_PORT", "7001"),
            ("FILE_SERVER_PATH_PREFIX", "/alias-prefix/"),
            ("HTTP_USER", "alias_user"),
            ("HTTP_PASS", "alias_pass"),
            ("FILE_SERVER_PAGE_TITLE", "Alias Title"),
            ("CORS", "false"),
        ]);

        let cfg = run_cfg(&["--port", "8000"], &env, dir.path());
        assert_eq!(cfg.port, 8000);
        // PATH env must never populate --path; YAML wins over default.
        assert_eq!(cfg.path, "/yaml/path");
        assert_eq!(cfg.path_prefix, "/alias-prefix/");
        assert_eq!(cfg.username, "alias_user");
        assert_eq!(cfg.password, "alias_pass");
        assert_eq!(cfg.page_title, "Alias Title");
        assert!(!cfg.cors_enabled);

        let env_prefix_order = env_of(&[
            ("FILE_SERVER_PORT", "7001"),
            ("FILE_SERVER_PATH", "/env/path"),
            ("FILE_SERVER_PATHPREFIX", "/prefixed/"),
            ("FILE_SERVER_PATH_PREFIX", "/alias/"),
            ("FILE_SERVER_USERNAME", "pref_user"),
            ("HTTP_USER", "alias_user"),
            ("FILE_SERVER_PASSWORD", "pref_pass"),
            ("HTTP_PASS", "alias_pass"),
            ("FILE_SERVER_TITLE", "Pref Title"),
            ("FILE_SERVER_PAGE_TITLE", "Alias Title"),
            ("PATH", "/should/be/ignored"),
        ]);
        let cfg2 = run_cfg(&[], &env_prefix_order, dir.path());
        assert_eq!(cfg2.port, 7001);
        assert_eq!(cfg2.path, "/env/path");
        assert_eq!(cfg2.path_prefix, "/prefixed/");
        assert_eq!(cfg2.username, "pref_user");
        assert_eq!(cfg2.password, "pref_pass");
        assert_eq!(cfg2.page_title, "Pref Title");

        // CLI overrides an invalid env value on the same field.
        let invalid_shadowed = env_of(&[("PORT", "not-a-port")]);
        let cfg3 = run_cfg(&["--port", "9090"], &invalid_shadowed, dir.path());
        assert_eq!(cfg3.port, 9090);

        // Effective invalid env value fails cleanly.
        assert!(parse_cli(&args(&[]), &invalid_shadowed, dir.path()).is_err());

        // Never leak PATH into --path even with no YAML.
        let empty_dir = TempDir::new().unwrap();
        let cfg4 = run_cfg(&[], &env_of(&[("PATH", "/usr/bin")]), empty_dir.path());
        assert_eq!(cfg4.path, "./");

        // Empty env value falls through to next alias / YAML.
        let empty_fallback = env_of(&[("USERNAME", ""), ("HTTP_USER", "fallback_user")]);
        let cfg5 = run_cfg(&[], &empty_fallback, dir.path());
        assert_eq!(cfg5.username, "fallback_user");
    }

    #[test]
    fn loads_yaml_and_yml_with_lists_csv_and_merges() {
        let dir = TempDir::new().unwrap();
        fs::write(
            dir.path().join(".http-server.yml"),
            "port: 6100\ngzip: true\nmarkdown-allow-html: true\nforce-download-extensions:\n  - jpg\n  - min.js\n  - Dockerfile\n",
        )
        .unwrap();
        let cfg = run_cfg(&[], &HashMap::new(), dir.path());
        assert_eq!(cfg.port, 6100);
        assert!(cfg.gzip_enabled);
        assert!(cfg.markdown_allow_html);
        assert_eq!(
            cfg.force_download_extensions,
            vec!["jpg", "min.js", "Dockerfile"]
        );

        let env_allow = env_of(&[("MARKDOWN_ALLOW_HTML", "true")]);
        let cfg_env = run_cfg(&[], &env_allow, TempDir::new().unwrap().path());
        assert!(cfg_env.markdown_allow_html);
        let env_prefixed = env_of(&[("FILE_SERVER_MARKDOWN_ALLOW_HTML", "true")]);
        let cfg_pref = run_cfg(&[], &env_prefixed, TempDir::new().unwrap().path());
        assert!(cfg_pref.markdown_allow_html);

        let dir_csv = TempDir::new().unwrap();
        fs::write(
            dir_csv.path().join(".http-server.yaml"),
            "port: 6200\ntitle: FromA\ncors: true\ngzip: true\nforce-download-extensions: pdf,zip\n",
        )
        .unwrap();
        let cfg_csv = run_cfg(&[], &HashMap::new(), dir_csv.path());
        assert_eq!(cfg_csv.port, 6200);
        assert_eq!(cfg_csv.page_title, "FromA");
        assert!(cfg_csv.cors_enabled);
        assert!(cfg_csv.gzip_enabled);
        assert_eq!(cfg_csv.force_download_extensions, vec!["pdf", "zip"]);

        // Merge resolution is exercised directly because unknown anchor keys are rejected by parse_cli.
        let merged = parse_raw_yaml_stream(
            "root: &root\n  PORT: 6199\n  gzip: true\na: &a\n  <<: *root\n  title: FromA\nb: &b\n  title: FromB\n  cors: true\n<<: [*a, *b]\nport: 6200\n",
        )
        .unwrap();
        let merged_map: HashMap<String, RawValue> = merged
            .into_iter()
            .filter_map(|(k, v)| match k {
                RawValue::Str(s) => Some((s.to_lowercase(), v)),
                _ => None,
            })
            .collect();
        assert!(matches!(merged_map.get("port"), Some(RawValue::Uint(6200))));
        assert!(matches!(
            merged_map.get("title"),
            Some(RawValue::Str(s)) if s == "FromA"
        ));
        assert!(matches!(merged_map.get("cors"), Some(RawValue::Bool(true))));
        assert!(matches!(merged_map.get("gzip"), Some(RawValue::Bool(true))));
    }

    #[test]
    fn rejects_invalid_yaml_documents_duplicates_merges_and_typed_secrets() {
        let bad_cases = [
            ("malformed syntax", "port: [unclosed"),
            ("malformed second doc", "port: 8080\n---\nbad: [unclosed"),
            ("non-mapping root", "- one\n- two"),
            ("non-mapping second doc", "port: 8080\n---\n- one"),
            ("duplicate key exact", "port: 8080\nport: 9090"),
            ("duplicate key case-insensitive", "port: 8080\nPORT: 9090"),
            ("duplicate merge key", "a: &a\n  port: 1\n<<: *a\n<<: *a"),
            ("cyclic merge", "a: &a\n  <<: *a\n<<: *a"),
            ("scalar merge", "<<: 42"),
            ("invalid port type", "port: \"8080\""),
            ("invalid bool type", "cors: \"true\""),
            (
                "invalid slice item",
                "force-download-extensions:\n  - jpg\n  - 123",
            ),
        ];

        for (name, yaml) in bad_cases {
            let dir = TempDir::new().unwrap();
            fs::write(dir.path().join(".http-server.yaml"), yaml).unwrap();
            assert!(
                parse_cli(&args(&[]), &HashMap::new(), dir.path()).is_err(),
                "case {name:?} should fail"
            );
        }

        // Invalid YAML type on shadowed field is ignored when CLI overrides it.
        let dir = TempDir::new().unwrap();
        fs::write(dir.path().join(".http-server.yaml"), "port: \"not-int\"").unwrap();
        let cfg = run_cfg(&["--port", "8123"], &HashMap::new(), dir.path());
        assert_eq!(cfg.port, 8123);

        // Secret values in invalid YAML fields must not leak in errors.
        let secret_dir = TempDir::new().unwrap();
        fs::write(
            secret_dir.path().join(".http-server.yaml"),
            "password:\n  - top-secret-pw\njwt-key:\n  - top-secret-jwt\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), secret_dir.path())
            .unwrap_err()
            .to_string();
        assert!(!err.contains("top-secret-pw"), "password leaked: {err}");
        assert!(!err.contains("top-secret-jwt"), "jwt key leaked: {err}");

        let secret_jwt_dir = TempDir::new().unwrap();
        fs::write(
            secret_jwt_dir.path().join(".http-server.yaml"),
            "jwt-key: [top-secret-jwt]\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), secret_jwt_dir.path())
            .unwrap_err()
            .to_string();
        assert!(!err.contains("top-secret-jwt"), "jwt key leaked: {err}");
    }

    #[cfg(unix)]
    #[test]
    fn rejects_fifo_config_without_blocking() {
        use std::ffi::CString;
        use std::os::unix::ffi::OsStrExt;

        let dir = TempDir::new().unwrap();
        let fifo = dir.path().join(".http-server.yaml");
        let c_path = CString::new(fifo.as_os_str().as_bytes()).unwrap();
        // SAFETY: `c_path` is a valid NUL-terminated path created in `dir`.
        let rc = unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) };
        assert_eq!(rc, 0, "mkfifo failed: {}", std::io::Error::last_os_error());

        let start = Instant::now();
        let result = parse_cli(&args(&[]), &HashMap::new(), dir.path());
        assert!(start.elapsed() < Duration::from_secs(2), "FIFO blocked");
        assert!(result.is_err(), "expected FIFO config to be rejected");
    }

    #[test]
    fn open_regular_config_rejects_directory_with_invalid_input() {
        let dir = TempDir::new().unwrap();
        let err = open_regular_config(dir.path()).unwrap_err();
        assert_eq!(err.kind(), io::ErrorKind::InvalidInput, "got {err}");

        let mapped_dir_perm = normalize_non_unix_dir_open_error(
            dir.path(),
            io::Error::from(io::ErrorKind::PermissionDenied),
            "configuration path is not a regular file",
        );
        assert_eq!(mapped_dir_perm.kind(), io::ErrorKind::InvalidInput);
        let mapped_dir_is_dir = normalize_non_unix_dir_open_error(
            dir.path(),
            io::Error::from(io::ErrorKind::IsADirectory),
            "configuration path is not a regular file",
        );
        assert_eq!(mapped_dir_is_dir.kind(), io::ErrorKind::InvalidInput);

        let regular = dir.path().join(".http-server.yaml");
        fs::write(&regular, "port: 8080\n").unwrap();
        let kept_file_perm = normalize_non_unix_dir_open_error(
            &regular,
            io::Error::from(io::ErrorKind::PermissionDenied),
            "configuration path is not a regular file",
        );
        assert_eq!(kept_file_perm.kind(), io::ErrorKind::PermissionDenied);
    }

    #[test]
    fn redacts_yaml_secrets_for_big_ints_and_explicit_tags() {
        let secret_cases = [
            (
                "u128 password",
                "password: 99999999999999999999999999\n",
                "99999999999999999999999999",
            ),
            (
                "i128 password",
                "password: -99999999999999999999999999\n",
                "99999999999999999999999999",
            ),
            (
                "u128 jwt-key",
                "jwt-key: 12345678901234567890123456789012\n",
                "12345678901234567890123456789012",
            ),
            (
                "tagged int password",
                "password: !!int top-secret-pw\n",
                "top-secret-pw",
            ),
            (
                "tagged bool jwt-key",
                "jwt-key: !!bool top-secret-jwt\n",
                "top-secret-jwt",
            ),
            (
                "unknown anchor password",
                "password: *top-secret-anchor\n",
                "top-secret-anchor",
            ),
            (
                "custom tag password",
                "password: !custom top-secret-tag\n",
                "top-secret-tag",
            ),
            (
                "over-u128 password",
                "password: 99999999999999999999999999999999999999999999999999\n",
                "99999999999999999999999999999999999999999999999999",
            ),
        ];

        for (name, yaml, secret) in secret_cases {
            let dir = TempDir::new().unwrap();
            fs::write(dir.path().join(".http-server.yaml"), yaml).unwrap();
            let err = parse_cli(&args(&[]), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(!err.contains(secret), "case {name} leaked secret: {err}");
        }

        // Shadowed >64-bit integer values must not break parsing when overridden by CLI.
        let dir = TempDir::new().unwrap();
        fs::write(
            dir.path().join(".http-server.yaml"),
            "password: 99999999999999999999999999\njwt-key: 12345678901234567890123456789012\n",
        )
        .unwrap();
        let cfg = run_cfg(
            &["--password", "cli-pw", "--jwt-key", "cli-jwt"],
            &HashMap::new(),
            dir.path(),
        );
        assert_eq!(cfg.password, "cli-pw");
        assert_eq!(cfg.jwt_signing_key, "cli-jwt");

        // Overflowing integer on an effective int field fails cleanly without leaking.
        let port_dir = TempDir::new().unwrap();
        fs::write(
            port_dir.path().join(".http-server.yaml"),
            "port: 99999999999999999999999999\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), port_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("integer out of range"), "{err}");

        // Null on effective field is still rejected unless overridden.
        let null_dir = TempDir::new().unwrap();
        fs::write(
            null_dir.path().join(".http-server.yaml"),
            "password: null\n",
        )
        .unwrap();
        assert!(parse_cli(&args(&[]), &HashMap::new(), null_dir.path()).is_err());
        let overridden = run_cfg(&["--password", "ok"], &HashMap::new(), null_dir.path());
        assert_eq!(overridden.password, "ok");
    }

    #[test]
    fn allows_deep_non_merge_yaml_and_limits_merge_nesting() {
        // 70-level nested mapping with zero `<<` merges must succeed.
        let mut deep_map = String::from("port: 8080\n");
        for depth in 0..70 {
            let indent = "  ".repeat(depth);
            writeln!(deep_map, "{indent}k{depth}:").unwrap();
        }
        writeln!(deep_map, "{}leaf: 1", "  ".repeat(70)).unwrap();

        assert!(parse_raw_yaml_stream(&deep_map).is_ok());

        // 70-level nested sequence with zero `<<` merges must also succeed.
        let mut deep_seq = String::from("port: 8081\nnested: ");
        deep_seq.push_str(&"[".repeat(70));
        deep_seq.push('1');
        deep_seq.push_str(&"]".repeat(70));
        deep_seq.push('\n');

        assert!(parse_raw_yaml_stream(&deep_seq).is_ok());

        // 65-level `<<` merge chain exceeds MAX_MERGE_DEPTH (64) and must fail.
        let mut deep_merge = String::from("m0: &m0\n  port: 8082\n");
        for level in 1..=65 {
            writeln!(deep_merge, "m{level}: &m{level}\n  <<: *m{}", level - 1).unwrap();
        }
        let merge_dir = TempDir::new().unwrap();
        fs::write(merge_dir.path().join(".http-server.yaml"), &deep_merge).unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), merge_dir.path())
            .unwrap_err()
            .to_string();
        assert!(
            err.contains("YAML merge nesting limit exceeded"),
            "unexpected error: {err}"
        );
    }

    #[test]
    fn parses_go_base_prefix_integers_in_flags_and_env() {
        let dir = TempDir::new().unwrap();

        let valid_cli_cases = [
            (vec!["-p=0x1f90"], 8080),
            (vec!["--port=0X1F90"], 8080),
            (vec!["--port=0o17620"], 8080),
            (vec!["--port=0O10"], 8),
            (vec!["--port=0b1010"], 10),
            (vec!["--port=0B1010"], 10),
            (vec!["--port=010"], 8),
            (vec!["--port=0"], 0),
            (vec!["--port=+0x10"], 16),
            (vec!["--port=-0x10"], -16),
            (vec!["--port=-010"], -8),
            (vec!["--port=1_000"], 1000),
            (vec!["--port=0x_1f_90"], 8080),
            (vec!["--port=-9223372036854775808"], i64::MIN),
            (vec!["--port=9223372036854775807"], i64::MAX),
            (vec!["--port=-0x8000000000000000"], i64::MIN),
        ];

        for (cli_args, want) in valid_cli_cases {
            let cfg = run_cfg(&cli_args, &HashMap::new(), dir.path());
            assert_eq!(cfg.port, want, "args: {cli_args:?}");
        }

        let cfg_env_hex = run_cfg(&[], &env_of(&[("PORT", "0x1f90")]), dir.path());
        assert_eq!(cfg_env_hex.port, 8080);

        let cfg_env_oct = run_cfg(&[], &env_of(&[("PORT", "010")]), dir.path());
        assert_eq!(cfg_env_oct.port, 8);

        let invalid_cli_cases = [
            vec!["-p08"],
            vec!["--port=09"],
            vec!["--port=0x"],
            vec!["--port=0o"],
            vec!["--port=0b"],
            vec!["--port=0x+10"],
            vec!["--port=++10"],
            vec!["--port=_10"],
            vec!["--port=10_"],
            vec!["--port=1__0"],
            vec!["--port=9223372036854775808"],
            vec!["--port=-9223372036854775809"],
        ];

        for cli_args in invalid_cli_cases {
            assert!(
                parse_cli(&args(&cli_args), &HashMap::new(), dir.path()).is_err(),
                "expected error for {cli_args:?}"
            );
        }

        assert!(parse_cli(&args(&[]), &env_of(&[("PORT", "08")]), dir.path()).is_err());
    }

    #[test]
    fn ignores_ambient_username_without_password_or_operator_username() {
        let dir = TempDir::new().unwrap();

        let ambient_only = env_of(&[("USERNAME", "desktop-user")]);
        let cfg = run_cfg(
            &["--jwt-key", "a".repeat(32).as_str()],
            &ambient_only,
            dir.path(),
        );
        assert_eq!(cfg.username, "");

        let with_env_pass = env_of(&[("USERNAME", "desktop-user"), ("PASSWORD", "secret")]);
        let cfg_pass = run_cfg(&[], &with_env_pass, dir.path());
        assert_eq!(cfg_pass.username, "desktop-user");
        assert_eq!(cfg_pass.password, "secret");

        let with_cli_pass = run_cfg(&["--password", "secret"], &ambient_only, dir.path());
        assert_eq!(with_cli_pass.username, "desktop-user");
        assert_eq!(with_cli_pass.password, "secret");

        let with_http_user = env_of(&[("USERNAME", "desktop-user"), ("HTTP_USER", "http-admin")]);
        let cfg_http = run_cfg(&[], &with_http_user, dir.path());
        assert_eq!(cfg_http.username, "http-admin");

        let yaml_dir = TempDir::new().unwrap();
        fs::write(
            yaml_dir.path().join(".http-server.yaml"),
            "username: yaml-admin\npassword: secret\n",
        )
        .unwrap();
        let cfg_yaml = run_cfg(&[], &ambient_only, yaml_dir.path());
        assert_eq!(cfg_yaml.username, "yaml-admin");

        let yaml_pass_dir = TempDir::new().unwrap();
        fs::write(
            yaml_pass_dir.path().join(".http-server.yaml"),
            "password: secret\n",
        )
        .unwrap();
        let cfg_yaml_pass = run_cfg(&[], &ambient_only, yaml_pass_dir.path());
        assert_eq!(cfg_yaml_pass.username, "desktop-user");
        assert_eq!(cfg_yaml_pass.password, "secret");

        let yaml_empty_user_dir = TempDir::new().unwrap();
        fs::write(
            yaml_empty_user_dir.path().join(".http-server.yaml"),
            "username: \"\"\npassword: secret\n",
        )
        .unwrap();
        let cfg_yaml_empty_user = run_cfg(&[], &ambient_only, yaml_empty_user_dir.path());
        assert_eq!(cfg_yaml_empty_user.username, "");
        assert_eq!(cfg_yaml_empty_user.password, "secret");
    }

    #[test]
    fn rejects_unknown_yaml_keys_and_includes_file_path_in_type_errors() {
        let dir = TempDir::new().unwrap();
        let cfg_path = dir.path().join(".http-server.yaml");
        fs::write(&cfg_path, "passwrod: super-secret-typo-value\n").unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("passwrod"), "missing unknown key name: {err}");
        assert!(
            err.contains(".http-server.yaml"),
            "missing config file path: {err}"
        );
        assert!(
            !err.contains("super-secret-typo-value"),
            "unknown key value leaked: {err}"
        );

        let non_str_dir = TempDir::new().unwrap();
        fs::write(
            non_str_dir.path().join(".http-server.yaml"),
            "123: super-secret-non-str\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), non_str_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains(".http-server.yaml"), "missing path: {err}");
        assert!(
            !err.contains("super-secret-non-str"),
            "non-string key value leaked: {err}"
        );

        let type_cases = [
            ("int", "port: \"not-an-int\"\n", "port", "not-an-int"),
            (
                "bool",
                "cors: \"secret-bool-val\"\n",
                "cors",
                "secret-bool-val",
            ),
            (
                "string slice scalar",
                "force-download-extensions: 987654\n",
                "force-download-extensions",
                "987654",
            ),
            (
                "string slice item",
                "force-download-extensions:\n  - ok\n  - 987654\n",
                "force-download-extensions",
                "987654",
            ),
        ];
        for (label, yaml, field, raw_val) in type_cases {
            let type_dir = TempDir::new().unwrap();
            fs::write(type_dir.path().join(".http-server.yaml"), yaml).unwrap();
            let err = parse_cli(&args(&[]), &HashMap::new(), type_dir.path())
                .unwrap_err()
                .to_string();
            assert!(
                err.contains(".http-server.yaml"),
                "case {label}: missing config path in type error: {err}"
            );
            assert!(
                err.contains(field),
                "case {label}: missing field name {field}: {err}"
            );
            assert!(
                !err.contains(raw_val),
                "case {label}: raw value {raw_val} leaked in type error: {err}"
            );
        }

        let secret_dir = TempDir::new().unwrap();
        fs::write(
            secret_dir.path().join(".http-server.yaml"),
            "password: [top-secret-list-pw]\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), secret_dir.path())
            .unwrap_err()
            .to_string();
        assert!(
            err.contains(".http-server.yaml"),
            "missing config path in secret type error: {err}"
        );
        assert!(
            !err.contains("top-secret-list-pw"),
            "secret leaked in type error: {err}"
        );
    }

    #[test]
    fn discovers_json_config_after_yaml_and_yml_with_strict_validation() {
        let json_dir = TempDir::new().unwrap();
        fs::write(
            json_dir.path().join(".http-server.json"),
            r#"{"port": 6300, "gzip": true, "force-download-extensions": ["jpg", "pdf"]}"#,
        )
        .unwrap();
        let cfg = run_cfg(&[], &HashMap::new(), json_dir.path());
        assert_eq!(cfg.port, 6300);
        assert!(cfg.gzip_enabled);
        assert_eq!(cfg.force_download_extensions, vec!["jpg", "pdf"]);

        let prec_dir = TempDir::new().unwrap();
        fs::write(
            prec_dir.path().join(".http-server.json"),
            r#"{"port": 6301}"#,
        )
        .unwrap();
        fs::write(prec_dir.path().join(".http-server.yml"), "port: 6302\n").unwrap();
        assert_eq!(run_cfg(&[], &HashMap::new(), prec_dir.path()).port, 6302);
        fs::write(prec_dir.path().join(".http-server.yaml"), "port: 6303\n").unwrap();
        assert_eq!(run_cfg(&[], &HashMap::new(), prec_dir.path()).port, 6303);

        let toml_dir = TempDir::new().unwrap();
        fs::write(toml_dir.path().join(".http-server.toml"), "port = 6304\n").unwrap();
        assert_eq!(run_cfg(&[], &HashMap::new(), toml_dir.path()).port, 5000);

        for (label, json) in [
            ("duplicate exact", r#"{"port": 8080, "port": 9090}"#),
            (
                "duplicate case-insensitive",
                r#"{"port": 8080, "PORT": 9090}"#,
            ),
        ] {
            let dir = TempDir::new().unwrap();
            fs::write(dir.path().join(".http-server.json"), json).unwrap();
            assert!(
                parse_cli(&args(&[]), &HashMap::new(), dir.path()).is_err(),
                "{label} should fail"
            );
        }

        let unknown_dir = TempDir::new().unwrap();
        fs::write(
            unknown_dir.path().join(".http-server.json"),
            r#"{"passwrod": "super-secret-typo-value"}"#,
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), unknown_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("passwrod"), "missing unknown key name: {err}");
        assert!(err.contains(".http-server.json"), "missing path: {err}");
        assert!(
            !err.contains("super-secret-typo-value"),
            "secret leaked: {err}"
        );

        let secret_dir = TempDir::new().unwrap();
        fs::write(
            secret_dir.path().join(".http-server.json"),
            r#"{"password": ["top-secret-pw"], "jwt-key": ["top-secret-jwt"]}"#,
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), secret_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains(".http-server.json"), "missing path: {err}");
        assert!(!err.contains("top-secret-pw"), "password leaked: {err}");
        assert!(!err.contains("top-secret-jwt"), "jwt key leaked: {err}");

        #[cfg(unix)]
        {
            use std::ffi::CString;
            use std::os::unix::ffi::OsStrExt;

            let fifo_dir = TempDir::new().unwrap();
            let fifo = fifo_dir.path().join(".http-server.json");
            let c_path = CString::new(fifo.as_os_str().as_bytes()).unwrap();
            // SAFETY: `c_path` is a valid NUL-terminated path created in `fifo_dir`.
            let rc = unsafe { libc::mkfifo(c_path.as_ptr(), 0o600) };
            assert_eq!(rc, 0, "mkfifo failed: {}", std::io::Error::last_os_error());

            let start = Instant::now();
            let result = parse_cli(&args(&[]), &HashMap::new(), fifo_dir.path());
            assert!(start.elapsed() < Duration::from_secs(2), "FIFO blocked");
            assert!(result.is_err(), "expected JSON FIFO config to be rejected");
        }
    }

    #[test]
    fn rejects_stray_positional_args_without_echoing_them() {
        let dir = TempDir::new().unwrap();
        for argv in [
            vec!["./dir"],
            vec!["super-secret-stray"],
            vec!["--cors", "false"],
            vec!["--", "--port", "9999"],
            vec!["-"],
            vec!["\u{2013}port"],
            vec!["\u{2014}gzip"],
        ] {
            let err = parse_cli(&args(&argv), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("not a flag"), "argv {argv:?}: {err}");
            assert!(!err.contains("super-secret-stray"), "leaked: {err}");
            assert!(!err.contains("./dir"), "leaked: {err}");
        }

        // --help still succeeds even when a stray word is present.
        assert!(matches!(
            parse_cli(&args(&["ignored", "--help"]), &HashMap::new(), dir.path()).unwrap(),
            CliAction::Help(_)
        ));
    }

    #[test]
    fn rejects_dash_prefixed_values_and_allows_spaced_dashes() {
        let dir = TempDir::new().unwrap();

        for argv in [
            vec!["--title", "--gzip"],
            vec!["--title", "-x"],
            vec!["--title", "\u{2013}draft"],
            vec!["--title", "\u{2014}draft"],
            vec!["--path", "--port"],
            vec!["-p", "--gzip"],
            vec!["--password", "-secret-pw"],
            vec!["--force-download-extensions", "-pdf"],
            vec!["--force-download-extensions", "--weird"],
            vec!["--force-download-extensions=pdf,-weird"],
            vec!["--force-download-extensions=pdf,--weird"],
            vec!["--force-download-extensions=pdf, -weird"],
            vec!["--force-download-extensions=Report -final.pdf"],
            vec!["--force-download-extensions=\"-weird\""],
        ] {
            let err = parse_cli(&args(&argv), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("dash"), "argv {argv:?}: {err}");
            assert!(!err.contains("-secret-pw"), "leaked: {err}");
            assert!(!err.contains("-weird"), "leaked: {err}");
            assert!(!err.contains("-final"), "leaked: {err}");
        }

        let cfg = run_cfg(
            &[
                "--title=-draft-",
                "--banner",
                "- note",
                "--force-download-extensions=-weird",
                "--force-download-extensions=--also-weird",
                "--force-download-extensions=Q1 - report.pdf",
            ],
            &HashMap::new(),
            dir.path(),
        );
        assert_eq!(cfg.page_title, "-draft-");
        assert_eq!(cfg.banner_markdown, "- note");
        assert_eq!(
            cfg.force_download_extensions,
            vec!["-weird", "--also-weird", "Q1 - report.pdf"]
        );
    }

    #[test]
    fn redacts_errors_detects_single_dash_flags_and_suggests_typos() {
        let dir = TempDir::new().unwrap();

        let err = parse_cli(&args(&["-disable-etag"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("\"--disable-etag\""), "{err}");
        assert!(err.contains("two dashes"), "{err}");

        let err = parse_cli(&args(&["-password"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("\"--password\""), "{err}");
        assert!(err.contains("two dashes"), "{err}");

        let err = parse_cli(&args(&["-gzip"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("\"--gzip\""), "{err}");
        assert!(err.contains("two dashes"), "{err}");

        for (flag, hint) in [
            ("-help", Some("\"--help\"")),
            ("-version", Some("\"--version\"")),
            ("-hz", None),
        ] {
            let err = parse_cli(&args(&[flag]), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("two dashes"), "flag {flag}: {err}");
            if let Some(expected) = hint {
                assert!(err.contains(expected), "flag {flag}: {err}");
            }
        }

        let err = parse_cli(&args(&["-z"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("-z"), "{err}");

        let err = parse_cli(&args(&["--port", "abc987"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("whole number"), "{err}");
        assert!(!err.contains("abc987"), "value leaked: {err}");

        let err = parse_cli(&args(&["--cors=secretbool"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("true or false"), "{err}");
        assert!(!err.contains("secretbool"), "value leaked: {err}");

        let err = parse_cli(&args(&[]), &env_of(&[("PORT", "secretport")]), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("PORT"), "{err}");
        assert!(!err.contains("secretport"), "value leaked: {err}");

        let err = parse_cli(&args(&["--passwrod"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("--passwrod"), "{err}");
        assert!(err.contains("did you mean \"--password\""), "{err}");

        for secret_flag in [
            "--password:secret",
            "--passwordsecret",
            "--passwords",
            "--password1",
            "--jwt-keymysecret",
            "--jwtmysecret",
            "--my-password-value",
        ] {
            let err = parse_cli(&args(&[secret_flag]), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("not shown"), "flag {secret_flag}: {err}");
            assert!(!err.contains("secret"), "flag {secret_flag} leaked: {err}");
            assert!(
                !err.contains("my-password-value"),
                "flag {secret_flag} leaked: {err}"
            );
        }

        let err = parse_cli(&args(&["--custom-405"]), &HashMap::new(), dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("--custom-405"), "{err}");
        assert!(err.contains("did you mean \"--custom-404\""), "{err}");

        let yaml_dir = TempDir::new().unwrap();
        fs::write(
            yaml_dir.path().join(".http-server.yaml"),
            "passwordsecret:\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), yaml_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("passwordsecret"), "{err}");

        let yaml_null_dir = TempDir::new().unwrap();
        fs::write(
            yaml_null_dir.path().join(".http-server.yaml"),
            "mysecretline:\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), yaml_null_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("mysecretline"), "{err}");

        let yaml_missing_colon_dir = TempDir::new().unwrap();
        fs::write(
            yaml_missing_colon_dir.path().join(".http-server.yaml"),
            "port: 5000\npasswordsecret\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), yaml_missing_colon_dir.path())
            .unwrap_err()
            .to_string();
        assert!(!err.contains("passwordsecret"), "{err}");

        let yaml_secret_key_dir = TempDir::new().unwrap();
        fs::write(
            yaml_secret_key_dir.path().join(".http-server.yaml"),
            "my-password-value: true\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), yaml_secret_key_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("my-password-value"), "{err}");

        let yaml_typo_dir = TempDir::new().unwrap();
        fs::write(
            yaml_typo_dir.path().join(".http-server.yaml"),
            "custom_405: /tmp/x\n",
        )
        .unwrap();
        let err = parse_cli(&args(&[]), &HashMap::new(), yaml_typo_dir.path())
            .unwrap_err()
            .to_string();
        assert!(err.contains("custom_405"), "{err}");
        assert!(err.contains("did you mean \"custom-404\""), "{err}");
    }

    #[test]
    fn validates_every_path_occurrence_even_when_shadowed() {
        let dir = TempDir::new().unwrap();
        let valid = dir.path().join("valid");
        let file = dir.path().join("not-dir.txt");
        let missing = dir.path().join("missing");
        fs::create_dir(&valid).unwrap();
        fs::write(&file, "x").unwrap();
        let valid_str = valid.to_string_lossy().into_owned();
        let file_str = file.to_string_lossy().into_owned();
        let missing_str = missing.to_string_lossy().into_owned();

        let err = parse_cli(
            &args(&["--path", &missing_str, "--path", &valid_str]),
            &HashMap::new(),
            dir.path(),
        )
        .unwrap_err()
        .to_string();
        assert!(err.contains("not a directory"), "{err}");

        let err = parse_cli(
            &args(&["-d", &file_str, "-d", &valid_str]),
            &HashMap::new(),
            dir.path(),
        )
        .unwrap_err()
        .to_string();
        assert!(err.contains("not a directory"), "{err}");

        let err = parse_cli(
            &args(&["--path", "password=topsecret", "--path", &valid_str]),
            &HashMap::new(),
            dir.path(),
        )
        .unwrap_err()
        .to_string();
        assert!(err.contains("not shown"), "{err}");
        assert!(!err.contains("topsecret"), "{err}");
        assert!(err.contains("\"--password\""), "{err}");
    }

    #[test]
    fn loads_extensionless_config_skips_dir_and_rejects_dangling_symlink() {
        let dir = TempDir::new().unwrap();
        fs::write(dir.path().join(".http-server"), "port: 6400\ngzip: true\n").unwrap();
        let cfg = run_cfg(&[], &HashMap::new(), dir.path());
        assert_eq!(cfg.port, 6400);
        assert!(cfg.gzip_enabled);
        assert_eq!(
            cfg.loaded_config_path.as_deref(),
            Some(dir.path().join(".http-server").as_path())
        );
        #[cfg(unix)]
        {
            assert!(cfg.loaded_config_identity.is_some());
            assert!(cfg.loaded_config_handle.is_some());
        }

        // .json takes precedence over extensionless .http-server.
        fs::write(dir.path().join(".http-server.json"), r#"{"port": 6401}"#).unwrap();
        assert_eq!(run_cfg(&[], &HashMap::new(), dir.path()).port, 6401);

        // A directory named exactly .http-server is skipped.
        let ext_dir = TempDir::new().unwrap();
        fs::create_dir(ext_dir.path().join(".http-server")).unwrap();
        let cfg_dir = run_cfg(&[], &HashMap::new(), ext_dir.path());
        assert_eq!(cfg_dir.port, 5000);
        assert!(cfg_dir.loaded_config_path.is_none());

        // A directory named .http-server.yaml is still rejected.
        let yaml_dir = TempDir::new().unwrap();
        fs::create_dir(yaml_dir.path().join(".http-server.yaml")).unwrap();
        assert!(parse_cli(&args(&[]), &HashMap::new(), yaml_dir.path()).is_err());

        #[cfg(unix)]
        {
            use std::os::unix::fs::symlink;

            for name in [".http-server.yaml", ".http-server"] {
                let link_dir = TempDir::new().unwrap();
                symlink(
                    link_dir.path().join("missing-target"),
                    link_dir.path().join(name),
                )
                .unwrap();
                let err = parse_cli(&args(&[]), &HashMap::new(), link_dir.path())
                    .unwrap_err()
                    .to_string();
                assert!(
                    err.contains("link to a file that does not exist"),
                    "name {name}: {err}"
                );
            }
        }
    }

    #[test]
    fn rejects_multi_document_yaml_streams() {
        for (label, content) in [
            ("two valid docs", "port: 8080\n---\ngzip: true\n"),
            ("trailing empty doc", "port: 8080\n---\n"),
        ] {
            let dir = TempDir::new().unwrap();
            fs::write(dir.path().join(".http-server.yaml"), content).unwrap();
            let err = parse_cli(&args(&[]), &HashMap::new(), dir.path())
                .unwrap_err()
                .to_string();
            assert!(
                err.contains("more than one YAML document"),
                "case {label}: {err}"
            );
        }

        let single_dir = TempDir::new().unwrap();
        fs::write(
            single_dir.path().join(".http-server.yaml"),
            "---\nport: 6500\n",
        )
        .unwrap();
        assert_eq!(run_cfg(&[], &HashMap::new(), single_dir.path()).port, 6500);
    }

    #[test]
    fn rejects_empty_and_whitespace_list_items() {
        let dir = TempDir::new().unwrap();

        for bad in [
            "jpg,,pdf",
            ",jpg",
            "jpg,",
            " ",
            "jpg, ,pdf",
            "\"\"",
            "\"   \"",
        ] {
            let err = parse_cli(
                &args(&["--force-download-extensions", bad]),
                &HashMap::new(),
                dir.path(),
            )
            .unwrap_err()
            .to_string();
            assert!(err.contains("empty item"), "value {bad:?}: {err}");
        }

        for bad_env in ["jpg, ,pdf", " ", "jpg,"] {
            let env = env_of(&[("FORCE_DOWNLOAD_EXTENSIONS", bad_env)]);
            assert!(
                parse_cli(&args(&[]), &env, dir.path()).is_err(),
                "env {bad_env:?} should fail"
            );
        }

        for bad_yaml in [
            "force-download-extensions: \"jpg,,pdf\"\n",
            "force-download-extensions:\n  - jpg\n  - \"\"\n",
            "force-download-extensions:\n  - jpg\n  - \"   \"\n",
        ] {
            let ydir = TempDir::new().unwrap();
            fs::write(ydir.path().join(".http-server.yaml"), bad_yaml).unwrap();
            let err = parse_cli(&args(&[]), &HashMap::new(), ydir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("empty item"), "yaml {bad_yaml:?}: {err}");
        }
    }

    #[test]
    fn accepts_yes_no_on_off_booleans_in_env_only() {
        let dir = TempDir::new().unwrap();
        for (raw, want) in [
            ("yes", true),
            ("YES", true),
            ("on", true),
            ("On", true),
            ("no", false),
            ("NO", false),
            ("off", false),
            ("OFF", false),
        ] {
            let cfg = run_cfg(&[], &env_of(&[("GZIP", raw)]), dir.path());
            assert_eq!(cfg.gzip_enabled, want, "GZIP={raw}");
        }

        assert!(parse_cli(&args(&["--cors=yes"]), &HashMap::new(), dir.path()).is_err());
        assert!(parse_cli(&args(&["--gzip=off"]), &HashMap::new(), dir.path()).is_err());
    }

    #[test]
    fn warns_and_falls_back_for_invalid_unprefixed_gzip_and_cors_only() {
        let dir = TempDir::new().unwrap();
        fs::write(
            dir.path().join(".http-server.yaml"),
            "gzip: true\ncors: true\n",
        )
        .unwrap();

        let cfg = run_cfg(
            &[],
            &env_of(&[("GZIP", "-9"), ("CORS", "https://example.com")]),
            dir.path(),
        );
        assert!(cfg.gzip_enabled);
        assert!(cfg.cors_enabled);
        let warnings = cfg.warnings().join("\n");
        assert!(warnings.contains("GZIP"), "{warnings}");
        assert!(warnings.contains("CORS"), "{warnings}");
        assert!(!warnings.contains("-9"), "raw GZIP leaked: {warnings}");
        assert!(
            !warnings.contains("https://example.com"),
            "raw CORS leaked: {warnings}"
        );

        let cfg_pref = run_cfg(
            &[],
            &env_of(&[("GZIP", "-9"), ("FILE_SERVER_GZIP", "false")]),
            dir.path(),
        );
        assert!(!cfg_pref.gzip_enabled);
        assert!(cfg_pref.warnings().iter().any(|w| w.contains("GZIP")));

        let cfg_cli = run_cfg(&["--gzip"], &env_of(&[("GZIP", "-9")]), dir.path());
        assert!(cfg_cli.gzip_enabled);
        assert!(cfg_cli.warnings().is_empty());

        for (k, v) in [
            ("FILE_SERVER_GZIP", "-9"),
            ("FILE_SERVER_CORS", "https://example.com"),
            ("DISABLE_ETAG", "nope"),
        ] {
            assert!(
                parse_cli(&args(&[]), &env_of(&[(k, v)]), dir.path()).is_err(),
                "{k}={v} must remain strict"
            );
        }
    }

    #[test]
    fn handles_empty_jwt_key_empty_password_and_ambient_username_warnings() {
        let dir = TempDir::new().unwrap();

        for env in [
            env_of(&[("JWT_KEY", "")]),
            env_of(&[("FILE_SERVER_JWT_KEY", "")]),
        ] {
            let err = parse_cli(&args(&[]), &env, dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("empty"), "{env:?}: {err}");
        }
        assert!(parse_cli(&args(&["--jwt-key="]), &HashMap::new(), dir.path()).is_err());

        let yaml_jwt_dir = TempDir::new().unwrap();
        fs::write(
            yaml_jwt_dir.path().join(".http-server.yaml"),
            "jwt-key: \"\"\n",
        )
        .unwrap();
        assert!(parse_cli(&args(&[]), &HashMap::new(), yaml_jwt_dir.path()).is_err());

        // Empty JWT_KEY is allowed when another key source or basic auth is active.
        let cfg_other_key = run_cfg(
            &[],
            &env_of(&[("JWT_KEY", ""), ("FILE_SERVER_JWT_KEY", &"k".repeat(32))]),
            dir.path(),
        );
        assert_eq!(cfg_other_key.jwt_signing_key.len(), 32);

        let cfg_basic = run_cfg(
            &["--username", "alice", "--password", "secret"],
            &env_of(&[("JWT_KEY", "")]),
            dir.path(),
        );
        assert!(cfg_basic.is_basic_auth_enabled());

        // Present-but-empty password alongside USERNAME fails when no JWT/password is active.
        for env in [
            env_of(&[("USERNAME", "desktop-user"), ("PASSWORD", "")]),
            env_of(&[("USERNAME", "desktop-user"), ("FILE_SERVER_PASSWORD", "")]),
            env_of(&[("USERNAME", "desktop-user"), ("HTTP_PASS", "")]),
        ] {
            let err = parse_cli(&args(&[]), &env, dir.path())
                .unwrap_err()
                .to_string();
            assert!(err.contains("empty"), "{env:?}: {err}");
        }
        assert!(
            parse_cli(
                &args(&["--password="]),
                &env_of(&[("USERNAME", "desktop-user")]),
                dir.path()
            )
            .is_err()
        );

        let yaml_pw_dir = TempDir::new().unwrap();
        fs::write(
            yaml_pw_dir.path().join(".http-server.yaml"),
            "password: \"\"\n",
        )
        .unwrap();
        assert!(
            parse_cli(
                &args(&[]),
                &env_of(&[("USERNAME", "desktop-user")]),
                yaml_pw_dir.path()
            )
            .is_err()
        );

        // Ambient USERNAME with no login active warns.
        let cfg_warn = run_cfg(&[], &env_of(&[("USERNAME", "desktop-user")]), dir.path());
        assert_eq!(cfg_warn.username, "");
        assert!(
            cfg_warn
                .warnings()
                .iter()
                .any(|w| w.contains("USERNAME") && w.contains("ignored")),
            "{:?}",
            cfg_warn.warnings()
        );

        // Ambient USERNAME with JWT active does not emit the no-login warning.
        let cfg_jwt = run_cfg(
            &["--jwt-key", &"a".repeat(32)],
            &env_of(&[("USERNAME", "desktop-user")]),
            dir.path(),
        );
        assert!(cfg_jwt.warnings().is_empty(), "{:?}", cfg_jwt.warnings());

        // Explicit operator username must not blame ambient USERNAME for an empty password.
        let yaml_explicit_dir = TempDir::new().unwrap();
        fs::write(
            yaml_explicit_dir.path().join(".http-server.yaml"),
            "username: admin\npassword: \"\"\n",
        )
        .unwrap();
        for (argv, env, cwd) in [
            (
                vec!["--username", "admin", "--password="],
                env_of(&[("USERNAME", "desktop-user")]),
                dir.path(),
            ),
            (
                vec![],
                env_of(&[
                    ("USERNAME", "desktop-user"),
                    ("HTTP_USER", "admin"),
                    ("PASSWORD", ""),
                ]),
                dir.path(),
            ),
            (
                vec![],
                env_of(&[("USERNAME", "desktop-user")]),
                yaml_explicit_dir.path(),
            ),
        ] {
            let cfg = run_cfg(&argv, &env, cwd);
            assert_eq!(cfg.username, "admin");
            assert_eq!(cfg.password, "");
            assert!(cfg.warnings().is_empty());
        }

        // Ambient USERNAME with empty PASSWORD succeeds when JWT is active.
        let cfg_jwt_empty_pw = run_cfg(
            &["--jwt-key", &"a".repeat(32)],
            &env_of(&[("USERNAME", "desktop-user"), ("PASSWORD", "")]),
            dir.path(),
        );
        assert_eq!(cfg_jwt_empty_pw.jwt_signing_key.len(), 32);
    }
}
