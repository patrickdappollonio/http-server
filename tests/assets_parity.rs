mod parity_support;

use std::path::Path;

use parity_support::{RUST_BIN, SpawnedServer, sha256_hex};
use sha1::{Digest as _, Sha1};
use tempfile::TempDir;

const VERSION: &str = env!("CARGO_PKG_VERSION");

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

fn expected_content_type(rel_path: &str) -> &'static str {
    let ext = Path::new(rel_path)
        .extension()
        .and_then(|s| s.to_str())
        .unwrap_or("");
    match ext {
        "css" => "text/css; charset=utf-8",
        "js" => "text/javascript; charset=utf-8",
        "svg" => "image/svg+xml",
        "ttf" => "font/ttf",
        "woff" => "font/woff",
        "woff2" => "font/woff2",
        "eot" => "application/vnd.ms-fontobject",
        other => panic!("unexpected embedded asset extension {other:?} for {rel_path}"),
    }
}

fn sha1_etag(bytes: &[u8]) -> String {
    format!("\"{}\"", hex::encode(Sha1::digest(bytes)))
}

#[test]
fn all_embedded_assets_match_sha256_and_headers_over_http() {
    assert_eq!(
        EXPECTED_ASSETS.len(),
        55,
        "manifest must cover all 55 embedded assets"
    );
    let dir = TempDir::new().expect("create temp dir");
    let server = SpawnedServer::start(Path::new(RUST_BIN), dir.path(), &[], &[], None, "/_/health");

    let base = format!("/_/{VERSION}/assets");

    for (rel_path, expected_digest) in EXPECTED_ASSETS {
        let target = format!("{base}/{rel_path}");
        let resp = server.request("GET", &target, &[]);
        assert_eq!(resp.status, 200, "GET {target}");
        assert_eq!(
            resp.header_values("content-type"),
            vec![expected_content_type(rel_path)],
            "Content-Type for {target}"
        );
        assert_eq!(
            resp.header_values("cache-control"),
            vec!["public, max-age=31536000"],
            "Cache-Control for {target}"
        );
        assert_eq!(
            resp.header("x-content-type-options"),
            Some("nosniff"),
            "X-Content-Type-Options for {target}"
        );
        assert_eq!(
            resp.header("accept-ranges"),
            Some("bytes"),
            "Accept-Ranges for {target}"
        );
        assert_eq!(
            resp.header("content-length"),
            Some(resp.body.len().to_string().as_str()),
            "Content-Length for {target}"
        );
        assert_eq!(
            resp.header("etag"),
            Some(sha1_etag(&resp.body).as_str()),
            "ETag for {target}"
        );
        assert_eq!(
            sha256_hex(&resp.body),
            *expected_digest,
            "SHA-256 mismatch for {target}"
        );
    }

    let full_style = server.request("GET", &format!("{base}/style.css"), &[]);
    let head = server.request("HEAD", &format!("{base}/style.css"), &[]);
    assert_eq!(head.status, 200);
    assert_eq!(head.header("content-type"), Some("text/css; charset=utf-8"));
    assert_eq!(head.header("content-length"), Some("5892"));
    assert_eq!(
        head.header("cache-control"),
        Some("public, max-age=31536000")
    );
    assert_eq!(head.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(head.header("accept-ranges"), Some("bytes"));
    assert_eq!(
        head.header("etag"),
        Some(sha1_etag(&full_style.body).as_str())
    );
    assert!(head.body.is_empty());

    let closed_range = server.request(
        "GET",
        &format!("{base}/style.css"),
        &[("Range", "bytes=0-15")],
    );
    assert_eq!(closed_range.status, 206);
    assert_eq!(
        closed_range.header("content-range"),
        Some("bytes 0-15/5892")
    );
    assert_eq!(closed_range.header("content-length"), Some("16"));
    assert_eq!(closed_range.body.len(), 16);

    assert_eq!(&closed_range.body[..], &full_style.body[..16]);

    let suffix_range = server.request(
        "GET",
        &format!("{base}/style.css"),
        &[("Range", "bytes=-10")],
    );
    assert_eq!(suffix_range.status, 206);
    assert_eq!(
        suffix_range.header("content-range"),
        Some("bytes 5882-5891/5892")
    );
    assert_eq!(
        &suffix_range.body[..],
        &full_style.body[full_style.body.len() - 10..]
    );

    let bad_range = server.request(
        "GET",
        &format!("{base}/style.css"),
        &[("Range", "bytes=99999-")],
    );
    assert_eq!(bad_range.status, 416);
    assert_eq!(bad_range.header("content-range"), Some("bytes */5892"));

    let root_redirect = server.request("GET", &base, &[]);
    assert_eq!(root_redirect.status, 301);
    assert_eq!(
        root_redirect.header("location"),
        Some(format!("{base}/").as_str())
    );

    let root_listing = server.request("GET", &format!("{base}/"), &[]);
    assert_eq!(root_listing.status, 200);
    assert_eq!(
        root_listing.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    assert_eq!(
        root_listing.header("cache-control"),
        Some("public, max-age=31536000")
    );
    assert_eq!(
        root_listing.body_str(),
        "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n\
<a href=\"code.js\">code.js</a>\n\
<a href=\"file-server.svg\">file-server.svg</a>\n\
<a href=\"fontawesome-6.2.0.css\">fontawesome-6.2.0.css</a>\n\
<a href=\"fonts/\">fonts/</a>\n\
<a href=\"gfm.css\">gfm.css</a>\n\
<a href=\"mermaid-11.17.2.min.js\">mermaid-11.17.2.min.js</a>\n\
<a href=\"roboto-font.css\">roboto-font.css</a>\n\
<a href=\"style.css\">style.css</a>\n\
</pre>\n"
    );

    let fonts_redirect = server.request("GET", &format!("{base}/fonts"), &[]);
    assert_eq!(fonts_redirect.status, 301);
    assert_eq!(
        fonts_redirect.header("location"),
        Some(format!("{base}/fonts/").as_str())
    );

    let fonts_listing = server.request("GET", &format!("{base}/fonts/"), &[]);
    assert_eq!(fonts_listing.status, 200);
    assert_eq!(
        fonts_listing.header("content-type"),
        Some("text/html; charset=utf-8")
    );
    let fonts_body = fonts_listing.body_str();
    let expected_fonts: Vec<&str> = EXPECTED_ASSETS
        .iter()
        .filter_map(|(path, _)| path.strip_prefix("fonts/"))
        .collect();
    assert_eq!(expected_fonts.len(), 48);
    assert_eq!(
        fonts_body.matches("<a href=\"").count(),
        48,
        "fonts listing must contain exactly 48 links: {fonts_body}"
    );
    for font in expected_fonts {
        let link = format!("<a href=\"{font}\">{font}</a>");
        assert!(
            fonts_body.contains(&link),
            "fonts listing missing {link}: {fonts_body}"
        );
    }

    let missing = server.request("GET", &format!("{base}/absent.css"), &[]);
    assert_eq!(missing.status, 404);
    assert_eq!(missing.body_str(), "404 page not found\n");
    assert_eq!(missing.header("x-content-type-options"), Some("nosniff"));

    let wrong_version = server.request("GET", "/_/old/assets/style.css", &[]);
    assert_eq!(wrong_version.status, 404);
    assert_eq!(wrong_version.body_str(), "404 not found");

    let traversal = server.request("GET", &format!("{base}/fonts/../style.css"), &[]);
    assert_eq!(traversal.status, 404);
    assert_eq!(traversal.header("x-content-type-options"), Some("nosniff"));

    let encoded_traversal = server.request("GET", &format!("{base}/%2e%2e/Cargo.toml"), &[]);
    assert_eq!(encoded_traversal.status, 404);
    assert_eq!(
        encoded_traversal.header("x-content-type-options"),
        Some("nosniff")
    );

    let _ = server.stop();
}

#[test]
fn assets_respect_disable_cache_buster_and_path_prefix() {
    let dir = TempDir::new().expect("create temp dir");
    let no_buster = SpawnedServer::start(
        Path::new(RUST_BIN),
        dir.path(),
        &["--disable-cache-buster".to_owned()],
        &[],
        None,
        "/_/health",
    );

    let unversioned = no_buster.request("GET", "/_/assets/style.css", &[]);
    assert_eq!(unversioned.status, 200);
    assert_eq!(
        unversioned.header("content-type"),
        Some("text/css; charset=utf-8")
    );
    assert_eq!(
        unversioned.header("cache-control"),
        Some("public, max-age=31536000")
    );
    assert_eq!(
        sha256_hex(&unversioned.body),
        "1809d355c51e2fcdabfad64f9ef62c60ef1826c5d009ba8cf3d7a36844bfd6c7"
    );

    let versioned_rejected =
        no_buster.request("GET", &format!("/_/{VERSION}/assets/style.css"), &[]);
    assert_eq!(versioned_rejected.status, 404);
    assert_eq!(
        versioned_rejected.header("x-content-type-options"),
        Some("nosniff")
    );
    let _ = no_buster.stop();

    let prefixed = SpawnedServer::start(
        Path::new(RUST_BIN),
        dir.path(),
        &["--pathprefix".to_owned(), "/sub/".to_owned()],
        &[],
        None,
        "/sub/_/health",
    );

    let asset = prefixed.request(
        "GET",
        &format!("/sub/_/{VERSION}/assets/file-server.svg"),
        &[],
    );
    assert_eq!(asset.status, 200);
    assert_eq!(asset.header("content-type"), Some("image/svg+xml"));
    assert_eq!(
        asset.header("cache-control"),
        Some("public, max-age=31536000")
    );
    assert_eq!(asset.header("x-content-type-options"), Some("nosniff"));
    assert_eq!(
        sha256_hex(&asset.body),
        "1784f48808b4b4abef3ac4aadc4b7fc33bf5d881879a4b851976633579d8530b"
    );

    let outside_prefix =
        prefixed.request("GET", &format!("/_/{VERSION}/assets/file-server.svg"), &[]);
    assert_eq!(outside_prefix.status, 404);
    assert_eq!(outside_prefix.body_str(), "404 page not found\n");
    assert_eq!(
        outside_prefix.header("x-content-type-options"),
        Some("nosniff")
    );
    let _ = prefixed.stop();
}
