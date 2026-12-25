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
