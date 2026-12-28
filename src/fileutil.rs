//! File download policy utilities.

use std::fs;
#[cfg(any(not(unix), test))]
use std::io;
use std::path::{Component, Path, PathBuf};

/// Reports whether `filename` should be served as a forced attachment download.
#[must_use]
pub fn should_force_download(
    filename: &str,
    force_extensions: &[String],
    skip_files: &[String],
) -> bool {
    if force_extensions.is_empty() {
        return false;
    }

    let base_filename = Path::new(filename)
        .file_name()
        .and_then(|n| n.to_str())
        .unwrap_or(filename);

    let lower_filename = filename.to_lowercase();
    let lower_base = base_filename.to_lowercase();

    let matches_extension = force_extensions.iter().any(|ext| {
        let lower_ext = ext.to_lowercase();
        if lower_filename == lower_ext || lower_base == lower_ext {
            return true;
        }
        if ext.starts_with('.') {
            lower_base.ends_with(&lower_ext)
        } else {
            lower_base.ends_with(&format!(".{lower_ext}"))
        }
    });
    if !matches_extension {
        return false;
    }

    if skip_files.iter().all(String::is_empty) {
        return true;
    }

    let normalized_filename = normalize_path(filename);
    for skip in skip_files {
        if skip.is_empty() {
            continue;
        }
        if paths_match(&normalized_filename, &normalize_path(skip)) {
            return false;
        }
    }

    true
}

enum NormalizedPath {
    Canonical(PathBuf),
    Cleaned(String),
}

fn normalize_path(raw: &str) -> NormalizedPath {
    if let Ok(canon) = fs::canonicalize(raw) {
        return NormalizedPath::Canonical(canon);
    }
    if let Ok(abs) = std::path::absolute(raw) {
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
        return NormalizedPath::Cleaned(cleaned.to_string_lossy().to_lowercase());
    }
    NormalizedPath::Cleaned(raw.to_lowercase())
}

#[cfg(any(not(unix), test))]
pub(crate) fn normalize_non_unix_dir_open_error(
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

fn paths_match(a: &NormalizedPath, b: &NormalizedPath) -> bool {
    match (a, b) {
        #[cfg(all(unix, not(target_os = "macos")))]
        (NormalizedPath::Canonical(a), NormalizedPath::Canonical(b)) => a == b,
        #[cfg(not(all(unix, not(target_os = "macos"))))]
        (NormalizedPath::Canonical(a), NormalizedPath::Canonical(b)) => {
            a.to_string_lossy().to_lowercase() == b.to_string_lossy().to_lowercase()
        }
        (NormalizedPath::Cleaned(a), NormalizedPath::Cleaned(b)) => a == b,
        _ => false,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn force_download_matches_all_go_cases() {
        struct Case {
            name: &'static str,
            filename: &'static str,
            extensions: &'static [&'static str],
            skip_files: &'static [&'static str],
            want: bool,
        }

        let s = |v: &[&str]| -> Vec<String> { v.iter().map(|x| (*x).to_owned()).collect() };

        let cases = [
            Case {
                name: "should return false when no extensions are provided",
                filename: "file.js",
                extensions: &[],
                skip_files: &[],
                want: false,
            },
            Case {
                name: "should match exact extension",
                filename: "file.js",
                extensions: &["js"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should be case insensitive",
                filename: "file.JS",
                extensions: &["js"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should match compound extensions",
                filename: "file.min.js",
                extensions: &["min.js"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should return false when no match is found",
                filename: "file.txt",
                extensions: &["js", "css"],
                skip_files: &[],
                want: false,
            },
            Case {
                name: "should handle extensions with leading dots",
                filename: "file.js",
                extensions: &[".js"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should match exact filenames without extension",
                filename: "Dockerfile",
                extensions: &["Dockerfile"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should match any of multiple extensions",
                filename: "file.min.js",
                extensions: &["js", "min.js"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should match exact base filename without path",
                filename: "Dockerfile",
                extensions: &["Dockerfile"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should match exact base filename in subdirectory",
                filename: "subdir/Dockerfile",
                extensions: &["Dockerfile"],
                skip_files: &[],
                want: true,
            },
            Case {
                name: "should skip file that matches exact filename in skip list",
                filename: "file.js",
                extensions: &["js"],
                skip_files: &["file.js"],
                want: false,
            },
            Case {
                name: "does not skip file that only matches base filename in skip list",
                filename: "/path/to/file.js",
                extensions: &["js"],
                skip_files: &["file.js"],
                want: true,
            },
            Case {
                name: "does not skip file that only matches path suffix in skip list",
                filename: "/path/to/file.js",
                extensions: &["js"],
                skip_files: &["to/file.js"],
                want: true,
            },
            Case {
                name: "skips file that matches exact normalized path in skip list",
                filename: "/path/to/file.js",
                extensions: &["js"],
                skip_files: &["/path/to/./file.js"],
                want: false,
            },
            Case {
                name: "does not skip nested file sharing custom css basename",
                filename: "/srv/site/sub/theme.css",
                extensions: &["css"],
                skip_files: &["theme.css", "/srv/site/theme.css"],
                want: true,
            },
            Case {
                name: "skip list comparison should be case insensitive",
                filename: "file.JS",
                extensions: &["js"],
                skip_files: &["file.js"],
                want: false,
            },
            Case {
                name: "ignores empty skip entry",
                filename: "file.js",
                extensions: &["js"],
                skip_files: &[""],
                want: true,
            },
        ];

        for case in cases {
            let got =
                should_force_download(case.filename, &s(case.extensions), &s(case.skip_files));
            assert_eq!(got, case.want, "case: {}", case.name);
        }

        let dir = tempfile::tempdir().unwrap();
        let root_css = dir.path().join("theme.css");
        let sub_dir = dir.path().join("sub");
        std::fs::create_dir(&sub_dir).unwrap();
        let sub_css = sub_dir.join("theme.css");
        std::fs::write(&root_css, "body {}").unwrap();
        std::fs::write(&sub_css, "body {}").unwrap();
        let canon_root = std::fs::canonicalize(&root_css).unwrap();
        let canon_sub = std::fs::canonicalize(&sub_css).unwrap();
        let exts = s(&["css"]);
        let skips = vec![root_css.to_string_lossy().into_owned()];
        assert!(!should_force_download(
            &canon_root.to_string_lossy(),
            &exts,
            &skips
        ));
        assert!(should_force_download(
            &canon_sub.to_string_lossy(),
            &exts,
            &skips
        ));

        #[cfg(all(unix, not(target_os = "macos")))]
        {
            let upper_css = dir.path().join("Theme.css");
            std::fs::write(&upper_css, "body {}").unwrap();
            let canon_upper = std::fs::canonicalize(&upper_css).unwrap();
            assert!(
                should_force_download(&canon_upper.to_string_lossy(), &exts, &skips),
                "distinct-case Theme.css on Linux must not be exempted by theme.css"
            );
            assert!(
                should_force_download(&upper_css.to_string_lossy(), &exts, &skips),
                "distinct-case Theme.css on Linux must not be exempted by theme.css"
            );
        }
    }

    #[test]
    fn normalize_non_unix_dir_open_error_maps_only_directory_errors() {
        const MSG: &str = "path is not a regular file";
        let dir = tempfile::tempdir().unwrap();
        let file = dir.path().join("config.yaml");
        fs::write(&file, "port: 8080\n").unwrap();
        let missing = dir.path().join("missing.yaml");

        for (label, path, kind, want_kind) in [
            (
                "dir perm",
                dir.path(),
                io::ErrorKind::PermissionDenied,
                io::ErrorKind::InvalidInput,
            ),
            (
                "dir is_dir",
                dir.path(),
                io::ErrorKind::IsADirectory,
                io::ErrorKind::InvalidInput,
            ),
            (
                "dir missing",
                dir.path(),
                io::ErrorKind::NotFound,
                io::ErrorKind::NotFound,
            ),
            (
                "file perm",
                file.as_path(),
                io::ErrorKind::PermissionDenied,
                io::ErrorKind::PermissionDenied,
            ),
            (
                "file is_dir",
                file.as_path(),
                io::ErrorKind::IsADirectory,
                io::ErrorKind::IsADirectory,
            ),
            (
                "missing",
                missing.as_path(),
                io::ErrorKind::NotFound,
                io::ErrorKind::NotFound,
            ),
        ] {
            let got = normalize_non_unix_dir_open_error(path, io::Error::from(kind), MSG);
            assert_eq!(got.kind(), want_kind, "case: {label}");
            if want_kind == io::ErrorKind::InvalidInput {
                assert_eq!(got.to_string(), MSG, "case: {label}");
            }
        }
    }
}
