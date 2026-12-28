//! FontAwesome icon class resolution for directory listings.

const FILENAME_TO_ICON: &[(&str, &str)] = &[("LICENSE", "fas fa-certificate")];

const EXTENSION_TO_ICON: &[(&str, &str)] = &[
    (".lock", "fas fa-lock"),
    (".go", "fab fa-golang"),
    (".md", "fab fa-markdown"),
    (".conf", "fas fa-gear"),
    (".sh", "fas fa-terminal"),
    (".log", "fas fa-file-lines"),
];

const GROUP_TO_FILENAMES: &[(&str, &[&str])] = &[
    ("fab fa-golang", &["go.mod", "go.sum"]),
    ("fab fa-git-alt", &[".gitignore", ".gitconfig"]),
    ("fab fa-docker", &["Dockerfile", ".dockerignore"]),
    (
        "fas fa-terminal",
        &["Makefile", ".profile", ".bashrc", ".bash_history"],
    ),
];

const GROUP_TO_PREFIXES: &[(&str, &[&str])] = &[
    (
        "fab fa-docker",
        &["docker-compose", "Dockerfile", "dockerfile"],
    ),
    ("fab fa-python", &["Pipfile", "pipfile"]),
];

// `javascript` precedes `code` so `.js` resolves deterministically to the JS icon.
const GROUP_TO_EXTENSIONS: &[(&str, &[&str])] = &[
    (
        "fas fa-file-audio",
        &["aac", "aiff", "flac", "m4a", "mp3", "ogg", "wav", "wma"],
    ),
    ("fab fa-js-square", &["js", "jsx"]),
    (
        "fas fa-code",
        &[
            "c", "cpp", "cs", "css", "go", "h", "html", "java", "js", "json", "php", "rb", "rs",
            "sh", "swift", "toml", "ts", "txt", "xml", "yaml", "yml",
        ],
    ),
    (
        "fas fa-file-image",
        &[
            "bmp", "gif", "ico", "jpeg", "jpg", "png", "svg", "tif", "tiff",
        ],
    ),
    (
        "fas fa-file-video",
        &[
            "avi", "flv", "mkv", "mov", "mp4", "mpeg", "mpg", "ogv", "webm", "wmv",
        ],
    ),
    ("fab fa-python", &["py"]),
    ("fas fa-font", &["eot", "otf", "ttf", "woff", "woff2"]),
    (
        "fas fa-terminal",
        &["sh", "env", "bash_history", "bash_profile", "bashrc"],
    ),
    (
        "fas fa-file-zipper",
        &["7z", "bz2", "gz", "rar", "tar", "zip"],
    ),
];

fn filepath_ext(path: &str) -> &str {
    for (idx, b) in path.bytes().enumerate().rev() {
        if b == b'/' || b == b'\\' {
            break;
        }
        if b == b'.' {
            return &path[idx..];
        }
    }
    ""
}

/// Returns the FontAwesome CSS class for a file or directory.
#[must_use]
pub fn icon_for_file(is_folder: bool, filename: &str) -> &'static str {
    if is_folder {
        return "fas fa-folder";
    }

    if let Some(&(_, icon)) = FILENAME_TO_ICON.iter().find(|&&(name, _)| name == filename) {
        return icon;
    }

    for &(icon, filenames) in GROUP_TO_FILENAMES {
        if filenames.contains(&filename) {
            return icon;
        }
    }

    for &(icon, prefixes) in GROUP_TO_PREFIXES {
        if prefixes.iter().any(|prefix| filename.starts_with(prefix)) {
            return icon;
        }
    }

    let extension = filepath_ext(filename);
    if !extension.is_empty() {
        if let Some(&(_, icon)) = EXTENSION_TO_ICON.iter().find(|&&(ext, _)| ext == extension) {
            return icon;
        }

        let bare_ext = &extension[1..];
        for &(icon, extensions) in GROUP_TO_EXTENSIONS {
            if extensions.contains(&bare_ext) {
                return icon;
            }
        }
    }

    "fas fa-file"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn icon_precedence_and_fallbacks() {
        assert_eq!(icon_for_file(true, "anything.txt"), "fas fa-folder");
        assert_eq!(icon_for_file(false, "LICENSE"), "fas fa-certificate");
        assert_eq!(icon_for_file(false, "go.mod"), "fab fa-golang");
        assert_eq!(icon_for_file(false, ".gitignore"), "fab fa-git-alt");
        assert_eq!(icon_for_file(false, "Dockerfile"), "fab fa-docker");
        assert_eq!(icon_for_file(false, "Makefile"), "fas fa-terminal");
        assert_eq!(icon_for_file(false, "docker-compose.yml"), "fab fa-docker");
        assert_eq!(icon_for_file(false, "Pipfile.lock"), "fab fa-python");
        assert_eq!(icon_for_file(false, "Cargo.lock"), "fas fa-lock");
        assert_eq!(icon_for_file(false, ".lock"), "fas fa-lock");
        assert_eq!(icon_for_file(false, "main.go"), "fab fa-golang");
        assert_eq!(icon_for_file(false, "README.md"), "fab fa-markdown");
        assert_eq!(icon_for_file(false, "nginx.conf"), "fas fa-gear");
        assert_eq!(icon_for_file(false, "run.sh"), "fas fa-terminal");
        assert_eq!(icon_for_file(false, "app.log"), "fas fa-file-lines");
        assert_eq!(icon_for_file(false, ".env"), "fas fa-terminal");
        assert_eq!(icon_for_file(false, ".bash_profile"), "fas fa-terminal");
        assert_eq!(icon_for_file(false, "app.js"), "fab fa-js-square");
        assert_eq!(icon_for_file(false, "app.jsx"), "fab fa-js-square");
        assert_eq!(icon_for_file(false, "lib.rs"), "fas fa-code");
        assert_eq!(icon_for_file(false, "photo.png"), "fas fa-file-image");
        assert_eq!(icon_for_file(false, "song.mp3"), "fas fa-file-audio");
        assert_eq!(icon_for_file(false, "clip.mp4"), "fas fa-file-video");
        assert_eq!(icon_for_file(false, "script.py"), "fab fa-python");
        assert_eq!(icon_for_file(false, "font.woff2"), "fas fa-font");
        assert_eq!(icon_for_file(false, "archive.tar"), "fas fa-file-zipper");
        assert_eq!(icon_for_file(false, "unknown.xyz"), "fas fa-file");
        assert_eq!(icon_for_file(false, "noext"), "fas fa-file");
    }
}
