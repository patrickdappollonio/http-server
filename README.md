# `http-server`, a simple HTTP file server

[![Github Downloads](https://img.shields.io/github/downloads/patrickdappollonio/http-server/total?color=orange&label=github%20downloads)](https://github.com/patrickdappollonio/http-server/releases)
[![Container Downloads](https://img.shields.io/badge/container%20downloads-250k-orange)](https://github.com/users/patrickdappollonio/packages/container/package/docker-http-server) [![Go Report Card](https://goreportcard.com/badge/github.com/patrickdappollonio/http-server)](https://goreportcard.com/report/github.com/patrickdappollonio/http-server)

<img src="internal/server/assets/file-server.svg" width="160" align="right" /> `http-server` is a static file server with zero dependencies: **just one binary to run**. It also supports:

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

A setting that cannot be used stops the server at startup with a message that says what is wrong, instead of being ignored. This covers values that don't fit the setting (such as a port that is not a number), names in the configuration file that are not settings, a setting written twice in the configuration file, an empty item in a list, and a configuration file that cannot be read or parsed, has settings in more than one YAML document, or is a link to a missing file. A setting that is not set is never a mistake. An empty environment variable and a blank entry in the configuration file count as not set, except for the username, the password and the JWT key: see [authentication](docs/authentication.md). A folder to serve that the server can't read, and a custom CSS file that visitors could not get, such as a link leading outside the served folder, stop it too. So does `--ensure-unexpired-jwt` without a JWT key or a username and password, because checking the dates of tokens turns no login on.

The configuration file is read only when the server starts, from the folder it starts in, and when you ask a running server to [read its settings again](docs/static-file-server.md#changing-the-settings-of-a-running-server) with the signal `SIGUSR1`. Whoever can write to that folder can change the settings of the next start or reload: see [who can change the settings](docs/static-file-server.md#who-can-change-the-settings).

The command line only takes flags. A word that is not a flag stops the server, so the folder to serve is given with `--path`, and a true or false flag is written alone (`--gzip`) or with an equals sign (`--gzip=false`). A value that comes after a space and starts with a dash, plain or long (`–`, `—`), also stops the server, because it may be the next flag: join such a value to its flag with an equals sign, as in `--title=-draft-`. In a list such as `--force-download-extensions`, an item can start with a dash directly followed by text only when the dash comes right after the flag's equals sign, so repeat the flag for each item that does. A dash with a space after it, as in `Q1 - report.pdf`, is fine. Every path given with `--path` or `-d` must be a folder: one that is not stops the server, even when another path given before or after it is the one that would be served. A long flag written with one dash stops the server. One that starts with `d`, such as `-disable-etag`, is read as `-d` with a folder path, here `isable-etag`.

A message about a value that cannot be used names the setting, where the value was read from (the command line, an environment variable or the configuration file, and nothing for a default) and what is wrong with it or what the setting accepts, but not the value: a mistyped setting can put a password there. Only the messages about `--path`, `--custom-404` and `--custom-css-file`, which take a file or a folder, also show the value, so that a mistyped path is easy to spot. Even there it is left out when it has a space, an equals sign or a colon (other than the one of a Windows drive, as in `C:\site`), or contains `pass` or `jwt` in any letter case, because a missing colon in the configuration file can join the next line to it. The path that a link given as `--custom-404` leads to is left out by the same rule. A message about settings that don't go together, such as a username without a password, names the settings but not where they were read from.

In the configuration file, YAML ends a plain setting name at a colon followed by a space, a tab, a line break, or the end of the file; a colon without one does not end it, even inside `{...}` or `[...]` (where `{jwt-key:my-secret}` parses as a single key `"jwt-key:my-secret"` with a null value). An indented line without one is read as text of the value of the setting above it, so a setting that lost its colon, or the space after it, becomes part of another value: with `title: My site` followed by an indented `jwt-key my-secret`, the title would be `My site jwt-key my-secret` and no key would be set, and the same goes for `jwt-key:my-secret`. So the server stops when a line that YAML reads as text of a value without quotes begins with the name of a setting, in any letter case, followed by a space, a tab, an equals sign, a colon or the end of the line. Characters that look blank, such as the non-breaking spaces in text pasted from a web page, count as spaces there and before the name. That is any line of such a value after its first, and the first one too when the value begins on the line after its setting, as in `title:` followed by an indented `jwt-key my-secret`. The message gives the line number and the name of the setting, and says whether the colon or the space is missing. Add it, or, if the line is text, as in a long title whose second line begins with `password` or `path`, put the value in quotes: a value in quotes or in a `|` or `>` block is never stopped this way.

If the parser reports a line number, check that line and the lines above it. A missing closing quote can cause an error later in the file.

The configuration file uses the **YAML 1.2 Core schema**. Existing `<<` merges still work.

* Use `true` or `false` for boolean settings. `True`, `TRUE`, `False` and `FALSE` also work. YAML reads `yes`, `off` and `"true"` as text, and `1` and `0` as numbers. For example, `title: yes` displays the word `yes`, but `gzip: yes` stops startup.
* Use unquoted integers for `port` and `custom-404-code`. Leading zeros are decimal, so `port: 05000` selects port 5000. Use `0o` for octal.
* Dates such as `2026-01-02` stay as text. Quote text that looks like a number or a boolean to keep its exact spelling, such as `password: "00123"`.

Command-line flags and environment variables still accept `true`, `True`, `TRUE`, `t`, `T` or `1`, and `false`, `False`, `FALSE`, `f`, `F` or `0`.

### Static binary

You can download the latest version from the [Releases page](https://github.com/patrickdappollonio/http-server/releases).

### Homebrew

You can also install the app using Homebrew. A Homebrew tap is available with the latest version:

```bash
brew install patrickdappollonio/tap/http-server
```

#### Usage options

The following options are available.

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
      --ensure-unexpired-jwt                require JWT tokens to carry the claims "exp" and "iat", and check them and "nbf", if present, against the current time
      --etag-max-size string                maximum size for etag header generation, where bigger size = more processor usage (default "5M")
      --force-download-extensions strings   file extensions that should be downloaded instead of displayed in browser
      --gzip                                enable gzip compression for supported content-types
  -h, --help                                help for http-server
      --hide-files-in-markdown              hide file and directory listing in markdown rendering
      --hide-links                          hide the links to this project's source code visible in the header and footer
      --jwt-key string                      signing key for JWT authentication
      --markdown-allow-html                 keep raw HTML and script links in rendered markdown: use only if everyone who can write markdown files there is trusted
      --markdown-before-dir                 render markdown content before the directory listing
      --markdown-max-size string            maximum size of a markdown file to render, where bigger size = more memory and processor usage: larger or too complex files are served as plain text (default "128K")
      --password string                     password for basic authentication
  -d, --path string                         path to the directory you want to serve (default "./")
      --pathprefix string                   path prefix for the URL where the server will listen on (default "/")
  -p, --port int                            port to configure the server to listen on (default 5000)
      --render-all-markdown                 if enabled, all Markdown files will be rendered using the same rendering as the directory listing READMEs
      --title string                        title of the directory listing page
      --username string                     username for basic authentication
  -v, --version                             version for http-server
```

### Detailed configuration

All the available configuration options are documented in the docs. You can find them [here](docs/).
