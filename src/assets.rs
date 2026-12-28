//! Embedded static web assets for the server UI.

use std::borrow::Cow;
use std::path::Path;

use rust_embed::RustEmbed;

use crate::ctype::get_content_type_for_filename;

/// Static assets embedded at compile time from `assets/`.
#[derive(RustEmbed)]
#[folder = "assets/"]
pub struct Assets;

/// Returns the embedded bytes for `path` relative to `assets/`.
#[must_use]
pub fn get(path: &str) -> Option<Cow<'static, [u8]>> {
    let rel = path.trim_start_matches('/');
    if rel.is_empty() {
        return None;
    }
    Assets::get(rel).map(|file| file.data)
}

/// Returns an iterator over all embedded relative asset paths.
pub fn paths() -> impl Iterator<Item = Cow<'static, str>> {
    Assets::iter()
}

/// Resolves the HTTP `Content-Type` header value for an embedded asset path.
#[must_use]
pub fn content_type(path: &str) -> Option<&'static str> {
    get(path)?;
    let rel = path.trim_start_matches('/');
    let name = Path::new(rel).file_name()?.to_str()?;
    get_content_type_for_filename(name)
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use sha2::{Digest, Sha256};

    use super::*;

    const EXPECTED_ASSETS: &[(&str, &str)] = &[
        (
            "code.js",
            "34547f089a2808856438f92a6ef7ac8e1f73fe41d86d380b042be3b89b1a5bf5",
        ),
        (
            "file-server.svg",
            "1784f48808b4b4abef3ac4aadc4b7fc33bf5d881879a4b851976633579d8530b",
        ),
        (
            "fontawesome-6.2.0.css",
            "c6925b96860fb5f17b305ddfe2253e9f27dc49d79acc6db223cc29d75e8b9000",
        ),
        (
            "fonts/fa-brands-400.ttf",
            "c7ae37d35b8edd322f5c85b8f54f8cb76f5e8446581ae20da5e7e3a9bdee900b",
        ),
        (
            "fonts/fa-brands-400.woff2",
            "3fe890d088ecf0cc9bc1b9069201e52972dbad6237865524090e15982d0de718",
        ),
        (
            "fonts/fa-regular-400.ttf",
            "fdc1f7533021117d87697715eac26ba3d4eef9225c7eedbbfb1b0d0cfff0ab8c",
        ),
        (
            "fonts/fa-regular-400.woff2",
            "fe69d94841462d397faeff253ee09a6dc7941be931f942a55e6b9def8f3b048d",
        ),
        (
            "fonts/fa-solid-900.ttf",
            "6d53c706f3b7178ccfc82c94d3fc7968828dacd351717f27c757a65cfd853147",
        ),
        (
            "fonts/fa-solid-900.woff2",
            "d27bc752105c079f8a516e9142406a9fc12cbb409f9bf8681f2ddfe0360b52a6",
        ),
        (
            "fonts/fa-v4compatibility.ttf",
            "4d73f280597014ae892270cee177513ad329955de91ad9d2a45a1f5760a32ffa",
        ),
        (
            "fonts/fa-v4compatibility.woff2",
            "7d1c2ce5f34e1b3567536e8d3039c6c34f8257742982c5ff5a5b47a82e5a67d7",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-italic.eot",
            "858d034a2fac3926df15fc38a2051c4092fa18a9b48306bfe948afa4992aefc7",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-italic.svg",
            "01d55b00a0fe2b72957c538fb884f7091c9716d932ddec3c724bf78990e88486",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-italic.ttf",
            "61940444f44a73aa5fe2550f20b7ae354fd4da31b589174cfd12b10c5a4adc3f",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-italic.woff",
            "4772be70b3b4c2435a903c2b08e97b6bde00fdec59ccc8fed581d060f723c8e7",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-italic.woff2",
            "5f787423db0872156a13a54397b5855a557bb4bea45d3c9a97ed26ecc44c1a81",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.eot",
            "fefd9cd7deb377ac924df28489c6642490587bb5bee6b4b7aa76c070823d57c9",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.svg",
            "73e8e7c79ac04014f94e25371f224026f9c2319a15eec8e068ffbbbf57e8d236",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.ttf",
            "7990c6d6465a35ef070d1d3a21df413a507fd5ae66bcef8fa477e246fc095317",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.woff",
            "66268f925b139bd3074492eff60e272912655e1fd7fb7c945d45df98df5c9b6b",
        ),
        (
            "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.woff2",
            "1a4ba229bd215d29fb5c5be04b6421ff60041ca9545393e184a43445e22917b7",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500.eot",
            "8732146eeb4ea91bfc5089ed16319407ef9f9831c6fe25e9a32c0b98b7c9e094",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500.svg",
            "679eb020429b65c21deb42212a49fbdda9be5d985ef55803c2ad83f8c428fbf0",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500.ttf",
            "ecf88da1f85fa75dfce5aa0d9dd2973dd40e5702ce351d4de3ccfe58206044ce",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500.woff",
            "8f838c807ff9fffa19ef81e9ba11530361339b32d8243c273baf687bd8118126",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500.woff2",
            "4fc8591cc545b7b4f70d80b085bf6577fad41d5d30ddd4f0d0c8ab792084c35e",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500italic.eot",
            "657cdf6a0d8593b0697e092f82f9d67e614a91d8ef9d0646f10d08d54e0112df",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500italic.svg",
            "61243fa2e143cf51f1535df33ae4c75d2548567a976d991f03fa87ac04761ea8",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500italic.ttf",
            "4f324c36d48179b8b5b54c09def70bec30c67aea4e3a1a0338e9030cbfc95162",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500italic.woff",
            "fcf72c50ae44d59359da88b3154019a4b7879fcd9217cbd48b2ce56ed39d4b59",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-500italic.woff2",
            "c5252433e79ae3b6d116a39e07a12489edd095aae737ec28cf25cc1c1f9151ce",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700.eot",
            "b92e2bdc8ee45b4e92696053dd4e2d3f521f1201d8d69aa2811afcf86224c15d",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700.svg",
            "90fd3ac31f8553c19f65018e385022cfae140a6341b0cc05d7701a90ad28dde2",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700.ttf",
            "39a2f9d2c6a99fb8de9bf674373c4082cde84253311808ca80db6582266962ef",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700.woff",
            "b588388326a9d3d30442904afd354fbb2f1feeb88ffca342e1c2f0391a692910",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700.woff2",
            "9dcacf1d025168ee2f84aaf40bad826f08b43c94db12eb59dbe2a06a3e98bfb2",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700italic.eot",
            "0ab9e4d77ba4094df1af4f74d149594e4650e97977c49e77bc09ea9c1cc2b5bf",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700italic.svg",
            "f3fa251b00cf984bad8c0224de665a2b2c3b3d6d08b64dd601d0ecaed0b3572c",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700italic.ttf",
            "1ec63a6ba218dc3e0d6798db39ba013e78c2cfffde5b2c9c826a3de2ed9c1546",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700italic.woff",
            "1919eb309c0e8fb2264dfdf5f04f618a526dd567b34419a1adb4934a917c745b",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-700italic.woff2",
            "a4208a4184a14e8638f7b807e3b3c9e96fb1e1d7690fa9c2ae8216b763dd3a0c",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-italic.eot",
            "c1391742819ac6d7556a9acd29f298f929080afa2fe799b1ef3d9d7a948c5094",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-italic.svg",
            "75c12901ed264247e6625f4353cc62136a710fe147e1e76618df7d6fed78b902",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-italic.ttf",
            "cdd2575cf20113161b945ca72ed3f5d0b2b8a5ff81cfe235b75b3a783be408b0",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-italic.woff",
            "2afac001166789795a3a291158180b789fdc9dea16d19e5cd538f92738e20ca0",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-italic.woff2",
            "c33e230ed8aa87eb62c341b5cd33e65b59c9e65231b2de468b68e95e4eda1cd9",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-regular.eot",
            "29ee46a493dcfd440656eec534816636e3e36cdd798e01611008915b2e5be688",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-regular.svg",
            "f23d5a8b97a1078d2c4c8ae90495010fc762986f3eb85e84476c641ee5a72a5b",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-regular.ttf",
            "7277cfb805def6410f317129b8e1f78bdd47d1a4e24c233077d06e88a36e57ae",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-regular.woff",
            "e41533d5c6eab361631aa3cf8bf7b8a2e6babfcc42a1aa950b2b0cd80c109b8f",
        ),
        (
            "fonts/roboto-v30-vietnamese_latin-ext_latin_greek-ext_greek_cyrillic-ext_cyrillic-regular.woff2",
            "d4d175f498b00516c629ce8af152cbe745d73932fa58cc9fdfc8e4b49c0da368",
        ),
        (
            "gfm.css",
            "be036049844e02bfcededbcc193a28a90cbeba94e0fbe4db586e5029382cfaf3",
        ),
        (
            "mermaid-11.17.2.min.js",
            "581ed7d74bd9048d0e3a91363927d72ef22942d7722546b27f7cc29e35390eb8",
        ),
        (
            "roboto-font.css",
            "a3d332f5e3f08592677d001fb45dea151a7abc8f19f91b2fe1640326381e4b84",
        ),
        (
            "style.css",
            "1809d355c51e2fcdabfad64f9ef62c60ef1826c5d009ba8cf3d7a36844bfd6c7",
        ),
    ];

    #[test]
    fn embedded_assets_match_sha256_manifest() {
        let embedded_paths: Vec<String> = paths().map(Cow::into_owned).collect();
        assert_eq!(
            embedded_paths.len(),
            55,
            "expected exact count of 55 embedded assets"
        );

        let expected: BTreeMap<&str, &str> = EXPECTED_ASSETS.iter().copied().collect();
        assert_eq!(expected.len(), 55);

        for (rel_path, expected_sha256) in &expected {
            let bytes =
                get(rel_path).unwrap_or_else(|| panic!("missing embedded asset: {rel_path}"));
            let actual = hex::encode(Sha256::digest(bytes.as_ref()));
            assert_eq!(actual, *expected_sha256, "sha256 mismatch for {rel_path}");
        }

        for path in &embedded_paths {
            assert!(
                expected.contains_key(path.as_str()),
                "unexpected embedded asset: {path}"
            );
        }
    }

    #[test]
    fn lookup_supports_leading_slash_and_rejects_missing_or_traversal() {
        assert!(get("/code.js").is_some());
        assert!(get("../Cargo.toml").is_none());
        assert!(get("missing.js").is_none());
    }

    #[test]
    fn content_type_resolves_for_all_asset_extensions() {
        assert_eq!(content_type("code.js"), Some("text/javascript"));
        assert_eq!(content_type("style.css"), Some("text/css"));
        assert_eq!(content_type("file-server.svg"), Some("image/svg+xml"));
        assert_eq!(content_type("fonts/fa-solid-900.ttf"), Some("font/ttf"));
        assert_eq!(content_type("fonts/fa-solid-900.woff2"), Some("font/woff2"));
        assert_eq!(
            content_type(
                "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.woff"
            ),
            Some("font/woff")
        );
        assert_eq!(
            content_type(
                "fonts/roboto-mono-v22-vietnamese_latin-ext_latin_greek_cyrillic-ext_cyrillic-regular.eot"
            ),
            Some("application/vnd.ms-fontobject")
        );
        assert_eq!(content_type("/code.js"), Some("text/javascript"));
        assert_eq!(content_type("missing.unknown"), None);
        assert_eq!(content_type("missing.js"), None);
        assert_eq!(content_type("fonts/../code.js"), None);
        assert_eq!(content_type("code.js/"), None);
        assert_eq!(content_type("/code.js/"), None);
        assert_eq!(content_type(""), None);
        assert_eq!(content_type("/"), None);
    }
}
