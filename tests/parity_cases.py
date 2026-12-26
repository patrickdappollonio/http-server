import base64
import hmac
import json
import os
from dataclasses import dataclass, field

FILE_TIME = 1577934245
HTTP_FILE_TIME = "Thu, 02 Jan 2020 03:04:05 GMT"
JWT_KEY = "parity-fixture-key-used-only-in-tests"
ASSETS = "/_/{build-version}/assets"
STYLE = ASSETS + "/style.css"
ASSET = ASSETS + "/file-server.svg"
ORIGIN = {"Origin": "https://example.test"}
GZIP = {"Accept-Encoding": "gzip"}
RELEASE_GZIP_ETAG = '"6bc54542340c5b415f4e26b92279fe95619edffb"'
BASIC = {"Authorization": "Basic " + base64.b64encode(b"reader:parity-pass").decode()}


def jwt(key=JWT_KEY, algorithm="HS256", **claims):
    def encode(value):
        return base64.urlsafe_b64encode(value).rstrip(b"=")

    header = {"alg": algorithm, "typ": "JWT"}
    message = b".".join(encode(json.dumps(part).encode()) for part in (header, claims))
    signature = hmac.digest(key.encode(), message, "sha256" if algorithm == "HS256" else "sha384")
    return b".".join((message, encode(signature))).decode()


def bearer(token):
    return {"Authorization": "Bearer " + token}


def fixture(root):
    config = """path: ../site
pathprefix: /from-config/
title: From config
cors: true
force-download-extensions: [.txt]
"""
    files = {
        "site/README.md": """# Fixture & details

**Bold**, ~~removed~~, [local link](chapter.md), <span>embedded HTML</span>.

| Key | Value |
| --- | ----- |
| one | two   |

- [x] done

> [!NOTE]
> Read this note.

A footnote.[^fixture]

[^fixture]: Footnote content.

```mermaid
graph TD
a-->b
```
""",
        "site/chapter.md": "# Chapter\n\n[Link](docs/) and café.\n",
        "site/INDEX.MD": "# Uppercase Markdown extension\n",
        "site/hello.txt": "0123456789abcdefghijklmnopqrstuvwxyz\n",
        "site/large.txt": "A sentence that compresses well.\n" * 640,
        "site/data.bin": bytes(range(256)),
        "site/empty.dat": b"",
        "site/sniff": "<html><p>Sniff me</p></html>\n",
        "site/legacy.txt": b"caf\xe9 " * 40,
        "site/Dockerfile": "FROM scratch\n",
        "site/draft.CSV": "name,value\none,1\n",
        'site/report "quote".txt': "quoted attachment\n",
        "site/café & tea+.txt": "text with an escaped path\n",
        "site/.ordinary": "ordinary dot file\n",
        "site/.http-server.yaml": "# synthetic configuration\n",
        "site/.http-server.backup": "synthetic backup\n",
        "site/_redirects": "legacy redirect filename\n",
        "site/_redirections": """# Redirect fixture
/old /hello.txt permanent
/pick/:item?key=:value?! /target/:item?selected=:value temporary
/wild/* /archive/:splat permanent
/external https://example.test/landing temporary
/old /ignored temporary
""",
        "site/custom.css": "body { color: rebeccapurple; }\n",
        "site/404.html": "<h1>Synthetic missing page</h1>\n",
        "site/docs/index.html": "<p>HTML index wins.</p>\n",
        "site/docs/index.htm": "<p>Secondary HTML index.</p>\n",
        "site/docs/README.md": "# Markdown after HTML\n",
        "site/htm/index.htm": "<p>HTM fallback.</p>\n",
        "site/catalog/Alpha.txt": "Alpha\n",
        "site/catalog/alpine.txt": "alpine\n",
        "site/catalog/Beta.txt": "Beta\n",
        "site/catalog/index.markdown": "# Subdirectory index\n",
        "site/catalog/space & plus+.txt": "subdirectory file\n",
        "alternate/hello.txt": "file from environment-selected root\n",
        "config/.http-server.yaml": config,
        "json-config/.http-server.json": json.dumps({"path": "../site", "title": "JSON configuration"}),
        "toml-config/.http-server.toml": 'path = "../site"\ntitle = "TOML configuration"\n',
        "bad-config/.http-server.yaml": "title: [unterminated\n",
        "bad-jwt-setting/.http-server.yaml": f"jwt-key: {JWT_KEY}\nensure-unexpired-jwt: private\n",
        "bad-redirects/_redirections": "/old /new unsupported\n",
    }
    for name, contents in files.items():
        path = root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(contents.encode() if isinstance(contents, str) else contents)
    (root / "site/empty").mkdir()
    for path in root.rglob("*"):
        os.utime(path, (FILE_TIME, FILE_TIME))


@dataclass
class Request:
    name: str
    target: str
    method: str = "GET"
    headers: dict = field(default_factory=dict)


@dataclass
class Scenario:
    requests: list
    flags: tuple = ("-d", "site")
    cwd: str = "."
    env: dict = field(default_factory=dict)
    port_env: str = ""


GOOD_TOKEN = jwt(sub="fixture-user", iss="fixture-issuer")
TIMED_TOKEN = jwt(iat=FILE_TIME, nbf=FILE_TIME, exp=4102444800)
ETAG_REQUEST = {"If-None-Match": "{static-etag}"}

SCENARIOS = {
    "default": Scenario([
        Request("health", "/_/health"),
        Request("health-head", "/_/health", "HEAD"),
        Request("file", "/hello.txt"),
        Request("head", "/hello.txt", "HEAD"),
        Request("binary", "/data.bin"),
        Request("empty", "/empty.dat"),
        Request("sniff", "/sniff"),
        Request("legacy-charset", "/legacy.txt"),
        Request("escaped-name", "/caf%C3%A9%20%26%20tea%2B.txt"),
        Request("ordinary-dotfile", "/.ordinary"),
        Request("config-filter", "/.http-server.yaml"),
        Request("config-prefix-filter", "/.http-server.backup"),
        Request("encoded-config-filter", "/%2Ehttp-server.yaml"),
        Request("legacy-redirect-filter", "/_redirects"),
        Request("current-redirect-file", "/_redirections"),
        Request("missing", "/no-such-file"),
        Request("missing-head", "/no-such-file", "HEAD"),
        Request("unsupported-method", "/hello.txt", "POST"),
        Request("html", "/"),
        Request("html-head", "/", "HEAD"),
        Request("json", "/?output=json"),
        Request("terminal", "/?output=terminal"),
        Request("plain-list", "/?output=plain-list"),
        Request("subdir-html", "/catalog/"),
        Request("subdir-json", "/catalog/?output=json"),
        Request("subdir-terminal", "/catalog/?output=terminal"),
        Request("empty-html", "/empty/"),
        Request("empty-json", "/empty/?output=json"),
        Request("empty-plain-list", "/empty/?output=plain-list"),
        Request("explicit-html-format", "/?output=html"),
        Request("unknown-format", "/?output=other"),
        Request("format-case", "/?output=JSON"),
        Request("first-format", "/?output=json&output=terminal"),
        Request("html-index", "/docs/?output=json"),
        Request("htm-index", "/htm/"),
        Request("index-redirect", "/docs/index.html?discard=value"),
        Request("htm-redirect", "/htm/index.htm", "HEAD"),
        Request("slash-redirect", "/catalog?discard=value"),
        Request("readme-direct", "/README.md"),
        Request("markdown-index-direct", "/catalog/index.markdown"),
        Request("markdown-raw", "/chapter.md"),
        Request("style", STYLE),
        Request("style-head", STYLE, "HEAD"),
        Request("svg", ASSET),
        Request("asset-directory", ASSETS + "/"),
        Request("font", ASSETS + "/fonts/fa-brands-400.woff2"),
        Request("unknown-asset", ASSETS + "/absent.css"),
        Request("wrong-asset-version", "/_/old/assets/style.css"),
        Request("redirect-first-rule", "/old?discard=value"),
        Request("redirect-head", "/old", "HEAD"),
        Request("redirect-captures", "/pick/example?key=sample&more=a+b&more=c"),
        Request("redirect-missing-query", "/pick/example"),
        Request("redirect-splat", "/wild/one/two"),
        Request("redirect-external", "/external"),
        Request("etag-match", "/hello.txt", headers=ETAG_REQUEST),
        Request("etag-miss", "/hello.txt", headers={"If-None-Match": '"missing"'}),
        Request("etag-weak", "/hello.txt", headers={"If-None-Match": 'W/{static-etag}'}),
        Request("etag-wildcard", "/hello.txt", headers={"If-None-Match": "*"}),
        Request("etag-match-head", "/hello.txt", "HEAD", ETAG_REQUEST),
        Request("modified-since", "/hello.txt", headers={"If-Modified-Since": HTTP_FILE_TIME}),
        Request("unmodified-since", "/hello.txt", headers={
            "If-Unmodified-Since": "Wed, 01 Jan 2020 00:00:00 GMT",
        }),
        Request("if-match", "/hello.txt", headers={"If-Match": "{static-etag}"}),
        Request("closed-range", "/hello.txt", headers={"Range": "bytes=1-4"}),
        Request("suffix-range", "/hello.txt", headers={"Range": "bytes=-4"}),
        Request("open-range", "/hello.txt", headers={"Range": "bytes=34-"}),
        Request("mixed-range", "/hello.txt", headers={"Range": "bytes=0-2,10-12"}),
        Request("range-head", "/hello.txt", "HEAD", {"Range": "bytes=1-4"}),
        Request("invalid-range", "/hello.txt", headers={"Range": "bytes=not-a-range"}),
        Request("unsatisfiable-range", "/hello.txt", headers={"Range": "bytes=500-"}),
        Request("if-range-date", "/hello.txt", headers={
            "Range": "bytes=1-4", "If-Range": HTTP_FILE_TIME,
        }),
        Request("if-range-etag", "/hello.txt", headers={
            "Range": "bytes=1-4", "If-Range": "{static-etag}",
        }),
    ]),
    "presentation": Scenario([
        Request("html", "/"),
        Request("markdown", "/chapter.md"),
        Request("uppercase-markdown", "/INDEX.MD"),
        Request("custom-css", "/custom.css"),
        Request("embedded-css", "/_/assets/style.css"),
        Request("old-style", STYLE),
        Request("forced-text", "/hello.txt"),
        Request("forced-quoted-name", "/report%20%22quote%22.txt"),
        Request("forced-filename", "/Dockerfile"),
        Request("forced-case", "/draft.CSV"),
        Request("not-forced", "/data.bin"),
        Request("etag-disabled", "/hello.txt", headers=ETAG_REQUEST),
        Request("server-config-disabled", "/old"),
    ], flags=(
        "--title", "Fixture <site>", "--banner", "Welcome **friend**. [Help](/docs/)",
        "--hide-links", "--disable-cache-buster", "--markdown-before-dir",
        "--render-all-markdown", "--disable-etag", "--disable-redirects",
        "--custom-css-file", "custom.css", "--force-download-extensions", ".txt,css",
        "--force-download-extensions", "Dockerfile,CSV",
    ), cwd="site"),
    "hide-files": Scenario([
        Request("readme-listing", "/"),
        Request("empty-listing", "/empty/"),
        Request("json-still-lists", "/catalog/?output=json"),
    ], flags=("-d", "site", "--hide-files-in-markdown")),
    "disable-markdown": Scenario([
        Request("listing", "/"),
        Request("readme-direct", "/README.md"),
        Request("other-markdown", "/chapter.md"),
    ], flags=("-d", "site", "--disable-markdown")),
    "disable-listing": Scenario([
        Request("readme-directory", "/"),
        Request("plain-directory", "/catalog/?output=json"),
        Request("html-index", "/docs/"),
        Request("single-markdown", "/README.md"),
        Request("missing-custom-status", "/missing"),
        Request("missing-custom-head", "/missing", "HEAD"),
        Request("missing-custom-range", "/missing", headers={"Range": "bytes=0-4"}),
    ], flags=("-d", "site", "--disable-directory-listing", "--custom-404", "site/404.html",
              "--custom-404-code", "410")),
    "custom-404": Scenario([
        Request("default-status", "/missing"),
    ], flags=("-d", "site", "--custom-404", "site/404.html")),
    "gzip": Scenario([
        Request("compress-text", "/large.txt", headers=GZIP),
        Request("identity-text", "/large.txt", headers={"Accept-Encoding": "identity"}),
        Request("gzip-zero-quality", "/large.txt", headers={"Accept-Encoding": "gzip;q=0"}),
        Request("gzip-multiple", "/large.txt", headers={"Accept-Encoding": "br, gzip;q=0.5"}),
        Request("small-body", "/hello.txt", headers=GZIP),
        Request("binary-body", "/data.bin", headers=GZIP),
        Request("range", "/large.txt", headers=GZIP | {"Range": "bytes=0-4095"}),
        Request("head", "/large.txt", "HEAD", GZIP),
        Request("html", "/", headers=GZIP),
        Request("asset", STYLE, headers=GZIP),
        Request("cors-error", "/missing", headers=ORIGIN),
        Request("cors-method-order", "/hello.txt", "OPTIONS", ORIGIN),
        Request("cors-filter-order", "/.http-server.yaml", headers=ORIGIN),
        Request("cors-redirect", "/old", headers=ORIGIN),
    ], flags=("-d", "site", "--gzip", "--cors")),
    "etag-size": Scenario([
        Request("text-at-limit", "/hello.txt", headers=ETAG_REQUEST),
        Request("over-limit", "/large.txt"),
        Request("under-limit", "/_/health"),
    ], flags=("-d", "site", "--etag-max-size", "37")),
    "basic": Scenario([
        Request("prefix-root-redirect", "/"),
        Request("prefix-slash-redirect", "/locked"),
        Request("prefix-starts-at-boundary", "/locked-outside/hello.txt"),
        Request("anonymous", "/locked/hello.txt", headers=ORIGIN),
        Request("malformed-auth", "/locked/hello.txt", headers={"Authorization": "Basic ?"}),
        Request("wrong-password", "/locked/hello.txt", headers={"Authorization": "Basic cmVhZGVyOndyb25n"}),
        Request("authenticated", "/locked/hello.txt", headers=BASIC),
        Request("authenticated-head", "/locked/hello.txt", "HEAD", BASIC),
        Request("authenticated-listing", "/locked/", headers=BASIC),
        Request("authenticated-subdir", "/locked/catalog/?output=json", headers=BASIC),
        Request("anonymous-health", "/locked/_/health"),
        Request("anonymous-asset", "/locked" + ASSET),
        Request("anonymous-index-redirect", "/locked/docs/index.html"),
        Request("filter-then-auth", "/locked/.http-server.yaml"),
        Request("redirect-then-auth", "/old"),
    ], flags=("-d", "site", "--username", "reader", "--password", "parity-pass",
              "--pathprefix", "/locked/", "--cors")),
    "basic-legacy-env": Scenario([
        Request("anonymous", "/hello.txt"),
        Request("authenticated", "/hello.txt", headers=BASIC),
    ], env={"HTTP_USER": "reader", "HTTP_PASS": "parity-pass"}, port_env="FILE_SERVER_PORT"),
    "basic-partial": Scenario([
        Request("username-only", "/hello.txt"),
    ], flags=("-d", "site", "--username", "reader")),
    "jwt": Scenario([
        Request("anonymous", "/hello.txt"),
        Request("malformed", "/hello.txt", headers=bearer("broken")),
        Request("signed", "/hello.txt", headers=bearer(GOOD_TOKEN)),
        Request("raw-authorization", "/hello.txt", headers={"Authorization": GOOD_TOKEN}),
        Request("query-token", "/hello.txt?token=" + GOOD_TOKEN),
        Request("header-precedence", "/hello.txt?token=" + GOOD_TOKEN, headers=bearer("broken")),
        Request("wrong-signature", "/hello.txt", headers=bearer(jwt(key="another fixture key"))),
        Request("different-algorithm", "/hello.txt", headers=bearer(jwt(algorithm="HS384"))),
        Request("expired", "/hello.txt", headers=bearer(jwt(exp=FILE_TIME))),
        Request("future-not-before", "/hello.txt", headers=bearer(jwt(nbf=4102444800))),
        Request("health", "/_/health"),
    ], flags=("-d", "site", "--jwt-key", JWT_KEY)),
    "timed-jwt": Scenario([
        Request("valid", "/hello.txt", headers=bearer(TIMED_TOKEN)),
        Request("missing-times", "/hello.txt", headers=bearer(GOOD_TOKEN)),
        Request("missing-issued-at", "/hello.txt", headers=bearer(jwt(exp=4102444800))),
        Request("future-issued-at", "/hello.txt", headers=bearer(jwt(iat=4102444800, exp=4102444800))),
        Request("invalid-expiration", "/hello.txt", headers=bearer(jwt(iat=FILE_TIME, exp="never"))),
    ], env={"FILE_SERVER_JWT_KEY": JWT_KEY, "ENSURE_UNEXPIRED_JWT": "true"}),
    "config": Scenario([
        Request("path-from-config", "/"),
        Request("title-from-config", "/from-config/"),
        Request("cors-and-download-from-config", "/from-config/hello.txt", headers=ORIGIN),
    ], flags=(), cwd="config", port_env="PORT"),
    "env": Scenario([
        Request("path-alias", "/"),
        Request("unprefixed-title-wins", "/from-env/"),
        Request("unprefixed-cors-wins", "/from-env/hello.txt", headers=ORIGIN),
    ], flags=(), cwd="config", port_env="FILE_SERVER_PORT", env={
        "FILE_SERVER_PATH": "../alternate", "FILE_SERVER_PATH_PREFIX": "/from-env/",
        "FILE_SERVER_TITLE": "Prefixed title", "TITLE": "Unprefixed title",
        "FILE_SERVER_PAGE_TITLE": "Title alias", "FILE_SERVER_CORS": "true", "CORS": "false",
        "FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS": "txt,Dockerfile",
    }),
    "flag-precedence": Scenario([
        Request("pathprefix-flag-wins", "/"),
        Request("title-flag-wins", "/from-flag/"),
        Request("boolean-flag-wins", "/from-flag/hello.txt", headers=ORIGIN),
    ], flags=("-d", "../site", "--pathprefix", "/from-flag/", "--title", "Flag title", "--cors=false"),
       cwd="config", env={"FILE_SERVER_PATH": "absent", "FILE_SERVER_PAGE_TITLE": "Alias title",
                           "FILE_SERVER_PATH_PREFIX": "/from-env/", "CORS": "true", "PORT": "0"}),
    "alias-title": Scenario([
        Request("title-alias-wins-over-config", "/from-config/"),
    ], flags=(), cwd="config", env={"FILE_SERVER_PAGE_TITLE": "Alias title"}),
    "json-config": Scenario([Request("listing", "/")], flags=(), cwd="json-config"),
    "toml-config": Scenario([Request("listing", "/")], flags=(), cwd="toml-config"),
    "bad-config": Scenario([Request("ignored-malformed-config", "/")], flags=(), cwd="bad-config"),
    "default-path": Scenario([Request("working-directory", "/hello.txt")], flags=(), cwd="site"),
}

INCOMPLETE_BASIC = "unable to validate configuration: provide both username and password for Basic authentication"
REJECTED_CONFIGS = {
    "bad-config": "invalid configuration file .http-server.yaml: malformed YAML (ErrorKind.UnexpectedEof) at line 2, column 1",
    "toml-config": "invalid configuration file .http-server.toml: expected a YAML mapping",
    "basic-partial": INCOMPLETE_BASIC,
    "basic-password-only": INCOMPLETE_BASIC,
    "bad-jwt-setting": 'invalid value for setting "ensure-unexpired-jwt" in .http-server.yaml: expected a boolean',
    "bad-jwt-env": 'invalid value for setting "ensure-unexpired-jwt": expected a boolean',
}

CLI_CASES = {
    "help": ("--help",),
    "short-help": ("-h",),
    "version": ("--version",),
    "short-version": ("-v",),
    "unknown-flag": ("--no-such-option",),
    "missing-flag-argument": ("--title",),
    "invalid-integer": ("--port=not-an-int",),
    "invalid-boolean": ("--cors=perhaps",),
    "zero-port": ("--port=0",),
    "high-port": ("--port=65536",),
    "bad-path": ("--path=absent",),
    "bad-prefix": ("--pathprefix=missing/slashes",),
    "invalid-title": ("--title=" + "a" * 101,),
    "invalid-banner": ("--banner=" + "b" * 1001,),
    "invalid-etag-size": ("--etag-max-size=5MiB",),
    "empty-etag-size": ("--etag-max-size=",),
    "404-code-without-file": ("--custom-404-code=410",),
    "missing-404-file": ("--custom-404=absent",),
    "unsupported-404-code": ("--custom-404=site/404.html", "--custom-404-code=999"),
    "outside-css": ("--path=site", "--custom-css-file=absent.css"),
    "missing-css": ("--path=site", "--custom-css-file=site/absent.css"),
    "exclusive-auth": ("--jwt-key=" + JWT_KEY, "--username=reader", "--password=parity-pass"),
    "invalid-redirections": ("--path=bad-redirects",),
    "multiple-validation-errors": ("--port=0", "--path=absent", "--pathprefix=invalid"),
}


# Normalized Go responses with the redirect file outside the served directory.
# The presentation fixture uses complete cards, with the Markdown card moved first.
CORRECTED_BODIES = {
    "alias-title/title-alias-wins-over-config": (
        9821, "6123b765f379b4ed7204312359d303eedc79d71d12746e603f15b42dd2f82779",
        "151bf6092b8f6ae048243c10df69463d58dac38f",
    ),
    "basic/authenticated-listing": (
        9691, "f2ac5d3feb7e3f6bc26efe62ca8a81859cbf4942c84dc3544e054a70132525c5",
        "53dd9998e31599ff2bf351cda6e32a4149164eef",
    ),
    "config/title-from-config": (
        9821, "779ee74685dfc86ff941ed8f339484c20fc7e837ba1352a766a08f0b9109ffd4",
        "e242626a780b4d86359839b78acabfe0bcaec94c",
    ),
    "default/html": (
        9495, "bc191a9a847e4b2514bd4564c0cd76837b6a2ec8a335de2997cb8e7ddc02a74e",
        "a3e31e86d16f649492f161400e6ba7e054a6df2b",
    ),
    "default/json": (
        2175, "679721e372d0fb6cfc6811e7d471fa31e603880debd5b6a519296d0008b5ee72",
        "f7a9f47969e428585da826d9b059a3c1e7ec4d42",
    ),
    "default/terminal": (
        1187, "317f8b3cee2b5e42f0897b3452ed02012a9dd093151ddda5a698dc5f30640095",
        "7c6daf0e48c3030c20e8d7f84ca9efac4c11a7bc",
    ),
    "disable-markdown/listing": (
        7996, "f73aa4312bbac2b5851981e7c2a5aa08150e3e6c5c16f1ea202a8a494189adbf",
        "fddf108af28336a813007ae8e396abc5981d290f",
    ),
    "flag-precedence/title-flag-wins": (
        9763, "cf66308f7102a195f5e6db817660d49c80cea3998047bbf8de0c80ad6fef00dd",
        "4f31978a0ca8eac973e01c39bccb75df40153018",
    ),
    "json-config/listing": (
        9499, "b4152cf3e314cfecefbb51cffc688eec4278d8a4f0479e39826a6459b3db99b9",
        "803044a2efc23839527aa4a85fa632aa274a446a",
    ),
    "presentation/html": (
        8757, "9b4c3459519144ab20070bbd31d26797250bec85a54b030064f8443ff22dab21",
        None,
    ),
    "presentation/markdown": (
        1327, "1179b8cd66b1540f0581d086accc440cd7a2bbc076af5f32d3c413e9ec0e8133",
        None,
    ),
    "presentation/uppercase-markdown": (
        1347, "991f4182bad9a2811a57eb0c4e7b782115883194d19b40f2147edb98ca293e2a",
        None,
    ),
}
CORRECTED_BODIES["gzip/html"] = CORRECTED_BODIES["default/html"]
CORRECTED_BODIES["default/first-format"] = CORRECTED_BODIES["default/json"]

EXTRA_CLI = {
    "negative-port": (
        ("--port=-1",),
        'unable to validate configuration: parameter "port" is invalid: value must be at least 1 (current value: "-1")',
    ),
    "sibling-css": (
        ("-d", "safe", "--custom-css-file=safe-other/theme.css"),
        'unable to validate configuration: css file path "safe-other/theme.css" is outside the server\'s path "safe": '
        'it must be served from the server itself',
    ),
    "symlink-css": (
        ("-d", "safe", "--custom-css-file=safe/link.css"),
        'unable to validate configuration: parameter "custom-css-file" is invalid: file:  (current value: "safe/link.css")',
    ),
    "wildcard-position": (
        ("-d", "bad-pattern"),
        'unable to load redirections file: redirection error on file "bad-pattern/_redirections": '
        'invalid use of wildcard on line 2: "*" can only be used at the end of a path',
    ),
}

STREAM_FILE = b"Hello from a large file!\n" * 220000
REDIRECTS = {
    "normal": ("/jump?next=local", "/local"),
    "empty-authority": ("/jump?next=%2Fexample.test", "/example.test"),
    "backslash": ("/jump?next=%5Cexample.test", "/%5Cexample.test"),
    "line-break": ("/jump?next=a%0D%0Ab", "/a%0D%0Ab"),
    "logs": ("/carry?token=first-secret&%74oken=next-secret&q=1",
             "/target?token=first-secret&token=next-secret&q=1"),
}

SAFETY = Scenario([
    Request("encoded-rules", "/%5Fredirections"),
    Request("rules-head", "/_redirections", "HEAD"),
    Request("via-link", "/rules"),
    Request("outside", "/link.css"),
    Request("parent", "/%2E%2E/safe-other/theme.css"),
    Request("malformed-query", "/jump?next=%zz"),
    Request("no-capture", "/jump?next=one;two"),
    *(Request(name, target) for name, (target, _) in REDIRECTS.items()),
], flags=("-d", "safe", "--gzip", "--etag-max-size", "37"))

EXTRA_SCENARIOS = {
    "safety": SAFETY,
    "basic-password-only": Scenario([], env={"HTTP_PASS": "parity-pass"}),
    "bad-jwt-setting": Scenario([], flags=(), cwd="bad-jwt-setting"),
    "bad-jwt-env": Scenario([], env={"JWT_KEY": JWT_KEY, "ENSURE_UNEXPIRED_JWT": "private"}),
    "timed-jwt-flag": Scenario([
        *SCENARIOS["timed-jwt"].requests,
        Request("health", "/_/health"),
        Request("slash-redirect", "/catalog?token=" + TIMED_TOKEN),
        Request("missing", "/no-such-file", headers=bearer(TIMED_TOKEN)),
        Request("closed-range", "/hello.txt", headers=bearer(TIMED_TOKEN) | {"Range": "bytes=1-4"}),
    ], flags=("-d", "site", "--jwt-key", JWT_KEY, "--ensure-unexpired-jwt")),
}


def safety_fixture(root):
    safe = root / "safe"
    safe.mkdir()
    (root / "safe-other").mkdir()
    (root / "safe-other/theme.css").write_text("private")
    (safe / "link.css").symlink_to("../safe-other/theme.css")
    (safe / "rules").symlink_to("_redirections")
    (safe / "_redirections").write_text("/jump?next=:url /:url temporary\n/carry?! /target temporary\n")
    (root / "bad-pattern").mkdir()
    (root / "bad-pattern/_redirections").write_text("# bad pattern\n/old/*/more /new temporary\n")
    (safe / "stream.txt").write_bytes(STREAM_FILE)
