# `http-server`, a simple HTTP file server

[![Github Downloads](https://img.shields.io/github/downloads/patrickdappollonio/http-server/total?color=orange&label=github%20downloads)](https://github.com/patrickdappollonio/http-server/releases)
[![Container Downloads](https://img.shields.io/badge/container%20downloads-250k-orange)](https://github.com/users/patrickdappollonio/packages/container/package/docker-http-server)

<img src="internal/server/assets/file-server.svg" width="160" align="right" /> `http-server` serves static files from a directory. The standalone binary includes the browser assets for its directory listing.

* **CORS.** Set `Access-Control-Allow-Origin` to `*` for file and directory responses with `--cors`.
* **Authentication.** Protect served content with a username and password or an HS256 JWT. The server checks `exp` and `nbf` when present. With `--ensure-unexpired-jwt`, it also requires `exp` and `iat` and rejects future issue times. [Authentication details](docs/authentication.md)
* **Directory listings.** Browse directories without an HTML index and request HTML, JSON, a terminal table, or a plain list. [Directory listing details](docs/directory-listing.md)
* **Markdown.** Render README and Markdown index files in listings and on direct requests. Use `--render-all-markdown` to render other `.md` and `.markdown` files. [Markdown rendering details](docs/directory-listing.md#markdown-support)
* **Bundled assets.** Directory listing styles, fonts, scripts, and Mermaid diagrams can load without internet access.
* **Redirections.** Add a `_redirections` file at the root of the served directory to define redirect rules. [Redirection syntax](docs/redirections.md)

The app is available both as a standalone binary and as a Docker container image.

For an example site built with `http-server`, check the demo page: [`https://patrickdappollonio.github.io/http-server-testing-page/`](https://patrickdappollonio.github.io/http-server-testing-page/). The [repository for the demo page](https://github.com/patrickdappollonio/http-server-testing-page) contains the folder being served.

### Standalone binaries

The release workflow builds six 64-bit binaries, one each for x86-64 and ARM64 on Linux, macOS, and Windows. The macOS binaries built with Blood 0.0.23 require macOS 14.4 or later. There is no 32-bit ARM build.

### Docker image

Use the `v2` tag to follow the version 2 release line or pin a specific release tag. The `latest` tag follows the latest release. [Container image tags](https://github.com/users/patrickdappollonio/packages/container/package/docker-http-server)

```bash
# Follow version 2
docker pull ghcr.io/patrickdappollonio/docker-http-server:v2

# pin to specific version
docker pull ghcr.io/patrickdappollonio/docker-http-server:v2.0.0

# Follow the latest release
docker pull ghcr.io/patrickdappollonio/docker-http-server:latest
```

The following Compose service serves the current directory on port 5000.

```yaml
services:
  http-server:
    image: ghcr.io/patrickdappollonio/docker-http-server:v2
    restart: unless-stopped
    ports:
      - "5000:5000"
    volumes:
      - ./:/html:ro # Use the current directory as the source
    environment:
      - PORT=5000 # Configures the port (the default is 5000)
      - TITLE=HTTP Server Test Site # Changes the site name
      - CORS=true # Enable CORS for testing purposes
      # Other configuration options:
      # - BANNER=Welcome to the HTTP Server Test Site! # Changes the banner
```

#### Configuring the container

The container takes the same configuration as the standalone binary.

* **Configuration file.** Create `.http-server.yaml` in the working directory (`/html` in the container). The YAML keys match the command-line flags. For example, set `disable-markdown: true` to disable Markdown rendering.
* **Environment variables.** Use uppercase names with underscores, such as `DISABLE_MARKDOWN=true`. Add `FILE_SERVER_` to avoid collisions. Use `FILE_SERVER_PATH` for `--path` because the shell already uses `PATH`.
* **Command-line flags.** Pass flags as arguments to the image entrypoint. Set `command` in Compose or `args` in Kubernetes.

The configuration file is optional. Empty files and files containing only comments are valid. The server reads and parses the entire YAML stream before listening and takes settings from the first document, which must be a mapping. Setting names in that mapping must be unique, ignoring case. Command-line flags override environment variables, which override file settings. An effective YAML setting must be a non-null scalar that the option accepts. `force-download-extensions` also accepts a YAML sequence of strings.

### Static binary

You can download the latest version from the [Releases page](https://github.com/patrickdappollonio/http-server/releases).

### Homebrew

You can also install the app using Homebrew. A Homebrew tap is available with the latest version:

```bash
brew install patrickdappollonio/tap/http-server
```

### Usage options

Run `http-server --help` for the available options.

```text
A simple HTTP server and a directory listing tool.

Usage:
  http-server [flags]

Flags:
      --banner string                       markdown text to be rendered at the top of the directory listing page
      --cors                                enable CORS support by setting the "Access-Control-Allow-Origin" header to "*"
      --custom-404 string                   custom "page not found" to serve
      --custom-404-code int                 custom status code for pages not found
      --custom-css-file string              path within the served files to a custom CSS file
      --disable-cache-buster                disable the cache buster for assets from the directory listing feature
      --disable-directory-listing           disable the directory listing feature and return 404s for directories without index
      --disable-etag                        disable etag header generation
      --disable-markdown                    disable the markdown rendering feature
      --disable-redirects                   disable redirection file handling
      --ensure-unexpired-jwt                require JWT claims "exp" and "iat" and reject future issue times
      --etag-max-size string                maximum size for etag header generation, where bigger size = more memory usage (default "5M")
      --force-download-extensions strings   file extensions that should be downloaded instead of displayed in browser
      --gzip                                enable gzip compression for supported content-types
  -h, --help                                help for http-server
      --hide-files-in-markdown              hide file and directory listing in markdown rendering
      --hide-links                          hide the links to this project's source code visible in the header and footer
      --jwt-key string                      signing key for JWT authentication
      --markdown-before-dir                 render markdown content before the directory listing
      --password string                     password for basic authentication
  -d, --path string                         path to the directory you want to serve (default "./")
      --pathprefix string                   path prefix for the URL where the server will listen on (default "/")
  -p, --port int                            port to configure the server to listen on (default 5000)
      --render-all-markdown                 if enabled, all Markdown files will be rendered using the same rendering as the directory listing READMEs
      --title string                        title of the directory listing page
      --username string                     username for basic authentication
  -v, --version                             version for http-server
```

### Build and test from source

Install [Blood 0.0.23](https://github.com/anomalyco/blood/releases/tag/v0.0.23),
including its bundled standard library, along with Make and Git.
`make build` uses the GitHub CLI (`gh`) to clone the pinned package source when
`BLOOD_PKG_OFFICIAL_REPO` is unset. To use an existing mirror of the 0.0.23 tag,
set `BLOOD_PKG_OFFICIAL_REPO` to its absolute local path.

```sh
make build
make test
make ci
```

`make build` fetches packages, generates embedded assets, and writes the
`http-server` binary. `make test` runs Blood unit tests. `make ci` also checks
and lints the code, tests the build and release tools, builds the binary,
and runs HTTP and CLI integration checks on Linux.
Run `./http-server --path /path/to/files` to serve a directory.
See the [parity test guide](tests/README.md) and the
[HTTP benchmark guide](tests/BENCHMARK.md).

> [!WARNING]
> Blood 0.0.23 is pre-alpha. Its cryptography, including the primitives used
> for JWT authentication, is unaudited. Use this build for evaluation only.

### Detailed configuration

See the [configuration and feature guides](docs/).
