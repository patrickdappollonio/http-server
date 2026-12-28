# `http-server`, a simple HTTP file server

[![Github Downloads](https://img.shields.io/github/downloads/patrickdappollonio/http-server/total?color=orange&label=github%20downloads)](https://github.com/patrickdappollonio/http-server/releases)
[![Container Downloads](https://img.shields.io/badge/container%20downloads-250k-orange)](https://github.com/users/patrickdappollonio/packages/container/package/docker-http-server)

<img src="assets/file-server.svg" width="160" align="right" /> `http-server` is a static file server compiled to a single binary. It supports:

* **CORS support:** by setting the `Access-Control-Allow-Origin` header to `*`. `HEAD` requests, although unnecessary when doing CORS on `GET` requests, are also supported.
* **Authentication support:** via either plain username and password or through a JWT token, with optional support for validating if the token isn't expired.
* **Directory listing:** if no `index.html` or `index.htm` files are present in the directory, a directory listing page will show instead.
* **Markdown support:** if a `README.md` or `readme.md` file is present in the directory during directory listing, it will be rendered as HTML. Additional support for GitHub-flavored markdown is also available.
* **Fully air-gapped:** the directory listing feature is fully air-gapped, meaning that it does not require any external resources to be loaded. This is useful for environments where internet access is not available.
* **Redirections support:** if a `_redirections` file exists in the target directory, it will be used to redirect requests to other locations. Learn about the syntax [in the docs](docs/redirections.md).

The app is available both as a standalone binary and as a Docker container image.

For an example site built with `http-server`, check the demo page: [`https://patrickdappollonio.github.io/http-server-testing-page/`](https://patrickdappollonio.github.io/http-server-testing-page/). The [repository for the demo page](https://github.com/patrickdappollonio/http-server-testing-page) contains the folder being served.

### Docker image

[Find the latest version available here](https://github.com/users/patrickdappollonio/packages/container/package/docker-http-server). `latest` will always map to the latest version, which could lead you to download a newer major version that might contain a breaking change. I recommend using `v2` for the tag, since it will always map to a stable version with all potential patches applied. This is the safest way to use to avoid any breaking changes.

```bash
# stable version 2
docker pull ghcr.io/patrickdappollonio/docker-http-server:v2

# pin to specific version
docker pull ghcr.io/patrickdappollonio/docker-http-server:v2.0.0

# bleeding edge version (will always update to latest)
docker pull ghcr.io/patrickdappollonio/docker-http-server:latest
```

Usage with `docker compose`:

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

There are three ways to configure the container:

* **Using a YAML configuration file:** create a configuration file named `.http-server.yaml`. This file cannot be accessed using the file explorer mode nor it will show up in the directory listing. The variable names match the command line flags. For example, to set `--disable-markdown`, you can use `disable-markdown: true` in the configuration file.
* **Using environment variables:** The environment variables match the command line flags. For example, to set `--disable-markdown`, you can use `DISABLE_MARKDOWN=true` as an environment variable. Additionally, and to avoid collisions, all environment variables can be prefixed with `FILE_SERVER_`. For example, to set `--path` parameter, which would collide with your Operating System's `$PATH`, you can use instead `FILE_SERVER_PATH`.
* **Overwriting the `command` and `args`:** Overriding the arguments passed to the container is also possible. For Docker, see [overriding `CMD`](https://docs.docker.com/engine/reference/run/#cmd-default-command-or-options) but keep the `ENTRYPOINT` intact. For `docker compose`, see [overriding the `command`](https://docs.docker.com/compose/compose-file/#command). For Kubernetes, see [overriding `command` and `args`](https://kubernetes.io/docs/tasks/inject-data-application/define-command-argument-container/).

An invalid setting stops startup with a message describing the error. This covers values that do not match the setting type (such as a non-numeric port), unknown configuration file keys, keys written twice in different letter cases, empty list items, and a configuration file that cannot be read or parsed, contains multiple YAML documents, or is a dangling symlink.

The command line accepts flags only. A non-flag argument stops startup; pass the served folder with `--path` (or `-d`). Boolean flags stand alone (`--gzip`) or take an equals sign (`--gzip=false`). A value after a space that starts with `-`, `–`, or `—` stops startup, so attach it with an equals sign (for example, `--title=-draft-`). In list flags such as `--force-download-extensions`, an item starting with a dash followed directly by non-space text must come right after the equals sign; repeat the flag for each such item. Every path given with `--path` or `-d` must be a directory, even when another `--path` overrides it. A single-dash flag starting with `d` (such as `-disable-etag`) is parsed as `-d` with the remainder as a path and fails the directory check; other multi-letter single-dash names (such as `-gzip`) fail as unknown shorthand flags.

A path, custom 404 page, custom stylesheet, or path prefix is omitted from startup error messages when it contains `=`, `pass`, or `jwt` (in any letter case), because a mistyped setting can hold a secret. The message names the setting instead.

When the configuration file is invalid YAML, the line number in the message comes from the YAML parser and can point before or after the mistake (for example, an unclosed quote on line 1 can be reported at the end of the file).

In the configuration file and in environment variables, boolean settings accept `true`, `false`, `yes`, `no`, `on`, `off`, `1`, and `0`.

### Static binary

You can download the latest version from the [Releases page](https://github.com/patrickdappollonio/http-server/releases).

### Homebrew

You can also install the app using Homebrew. A Homebrew tap is available with the latest version:

```bash
brew install patrickdappollonio/tap/http-server
```

### Build from source

With a Rust toolchain supporting edition 2024 (CI uses `1.100.1`):

```bash
cargo build --release --locked --bin http-server
```

The binary is written to `target/release/http-server` (`target/release/http-server.exe` on Windows).

#### Usage options

The following options are available.

```text
A simple HTTP server and a directory listing tool.

Usage:
  http-server [flags]

Flags:
  -p, --port int                            port to configure the server to listen on (default 5000)
  -d, --path string                         path to the directory you want to serve (default "./")
      --pathprefix string                   path prefix for the URL where the server will listen on (default "/")
      --cors                                enable CORS support by setting the "Access-Control-Allow-Origin" header to "*" (default false)
      --username string                     username for basic authentication
      --password string                     password for basic authentication
      --title string                        title of the directory listing page
      --hide-links                          hide the links to this project's source code visible in the header and footer (default false)
      --disable-cache-buster                disable the cache buster for assets from the directory listing feature (default false)
      --disable-markdown                    disable the markdown rendering feature (default false)
      --markdown-before-dir                 render markdown content before the directory listing (default false)
      --markdown-allow-html                 keep raw HTML and script links in rendered markdown: use only if everyone who can write markdown files there is trusted (default false)
      --jwt-key string                      signing key for JWT authentication
      --ensure-unexpired-jwt                require and validate JWT claims "exp" and "iat" ("nbf" is always validated when present) (default false)
      --banner string                       markdown text to be rendered at the top of the directory listing page
      --disable-etag                        disable etag header generation (default false)
      --etag-max-size string                maximum size for etag header generation, where bigger size = more memory usage (default "5M")
      --gzip                                enable gzip compression for supported content-types (default false)
      --disable-redirects                   disable redirection file handling (default false)
      --disable-directory-listing           disable the directory listing feature and return 404s for directories without index (default false)
      --custom-404 string                   custom "page not found" to serve
      --custom-404-code int                 custom status code for pages not found (default 0)
      --hide-files-in-markdown              hide file and directory listing in markdown rendering (default false)
      --custom-css-file string              path within the served files to a custom CSS file
      --render-all-markdown                 if enabled, all Markdown files will be rendered using the same rendering as the directory listing READMEs (default false)
      --force-download-extensions strings   file extensions that should be downloaded instead of displayed in browser
  -h, --help                                help for http-server
  -v, --version                             version for http-server
```

### Detailed configuration

All the available configuration options are documented in the docs. You can find them [here](docs/).
