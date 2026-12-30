# Static file server

The core nature of `http-server` is to be a static file server. You can serve any folder in the node where `http-server` is running. Files are not hidden, which means if the user that's executing `http-server` can see them, then they will be listed, with these exceptions:

* **Configuration and redirections files.** Any file or folder whose name starts with `.http-server`, or is `_redirections` or `_redirects`, in any letter case, is not listed and answers `404 Not Found`, and so does everything inside such a folder. The configuration and redirections files in use stay hidden even if they are also reachable under another name. If their paths are later pointed at other files, those are hidden too, and the files read at startup or at a [reload](#changing-the-settings-of-a-running-server) stay hidden until the server stops. The same goes for the paths and files of a reload that was rejected, even for a redirections file it did not get to read.
* **Links leading outside the served folder.** They are not listed and answer `404 Not Found`. This can't be turned off: to serve such files, copy them into the served folder or mount them there. Links between files in the served folder work, and the served folder itself can be a link. On Windows, directory junctions follow the same rules as symbolic links. If `--path` leads through `/proc/<pid>/root` into another container, or to the folders of a process with its own mounts, links inside that root that give a full path, or step back (`..`) past that root, are refused: use relative ones. In the served folder they answer `404 Not Found`; on the way to the served folder or `_redirections`, startup stops, a reload is rejected, and a running server answers `404 Not Found`. Once the process that `--path` names by its number ends, requests answer `404 Not Found` or an error until the server is restarted, also if another process gets that number.
* **Named pipes, devices and broken links.** They are not listed and answer `404 Not Found`.
* **Paths with too many links.** A path that goes through more than 40 links, or more than 1,000 folders counting those its links go through, answers `404 Not Found`, and links that do so are not listed.
* **Folders the server can't read.** The server opens the served folder and every folder below it on the way to a file, so it needs permission to read each of them, not only to enter them. A folder it can enter but not read (for example, one with mode `0711` owned by another user) and everything inside it answer with an error, and the log names the missing permission. If the served folder itself can't be read, the server stops at startup.

The page set with `--custom-404` is checked and read into memory once at startup and again on each [reload](#changing-the-settings-of-a-running-server) (`SIGUSR1`), so edits to the file take effect only after a reload (or a restart on Windows). The page can be outside the served folder, but it must be a regular file, and it can't have a name that is hidden from visitors: one that starts with `.http-server`, such as `.http-server-404.html`, or `_redirections` or `_redirects`. A link to such a file can't be used either, and neither can the configuration and redirections files in use, whatever their names are and also through a link. Links outside the served folder are followed to the page, while a link inside the served folder can only lead to a page that visitors could open themselves, and a path inside another process's root (`/proc/<pid>/root/...`) cannot follow a full-path link or step back (`..`) past that root. If the page fails any of these checks or cannot be read, startup stops; on a reload, the reload is rejected and the server keeps serving the previously loaded page. The page is always sent whole and with the status code set for it, also when a request asks for a part of it or only for a newer version. The custom page is also served for directories without an index file when `--disable-directory-listing` is enabled. Setting `--custom-404-code` without `--custom-404` stops the server at startup.

The files served are type-hinted and their `Content-Type` header set through this method. File extensions count in any letter case, so `photo.JPG` is served like `photo.jpg`. Charset detection (UTF-8 or a detected text encoding) runs only on text content types, such as `text/*`, JSON, XML, JavaScript, YAML, and similar text formats; binary files never receive a `charset` parameter. Every answer carries the header `X-Content-Type-Options: nosniff`, so browsers use that type instead of guessing one: a script or stylesheet only loads in a page if its file has the usual extension. The server also supports `Accept-Ranges` header, meaning you can perform partial requests for bigger files and ensure it's possible to download them in chunks if needed.

## Compression and ETags

With `--gzip`, responses of compressible content types are compressed with `gzip` or `zstd` according to the request's `Accept-Encoding` header. Already-compressed image and font formats (`image/png`, `image/gif`, `image/webp`, `image/avif`, `image/heic`, `image/heif`, `image/heic-sequence`, `image/heif-sequence`, `image/apng`, `font/woff`, `font/woff2`) are sent uncompressed, while SVG (`image/svg+xml`) and text types are compressed. Compressed responses append `-gzip` or `-zstd` to their `ETag` header, and `If-None-Match` matches those suffixed tags. `HEAD` requests return matching compression headers (`Content-Encoding`, `Vary`, and the suffixed `ETag`) with no body.

By default, `http-server` adds a quoted SHA-1 `ETag` header to non-empty successful (`2xx`) responses up to `--etag-max-size` (default `5M`, given as a whole number alone or followed by `B`, `K`, `M`, or `G`). Requests with a matching `If-None-Match` header (strong, weak `W/`, or `*`) receive `304 Not Modified`. Use `--disable-etag` to turn ETag generation off.

## Who can change the settings

The configuration file (`.http-server.yaml`) is read only at startup and when you [ask for it](#changing-the-settings-of-a-running-server), from the folder the server starts in. Whoever can write to that folder can place a configuration file there, and it takes effect at the next start or reload. It can, for example, change which folder is served.

If other people can write to the folder you serve, start the server from a folder they cannot write to, and give the served folder with `--path`:

```bash
cd /etc/http-server
http-server --path /srv/files
```

The Docker image starts in the folder it serves, `/html`. Start it in `/` instead:

```bash
docker run -w / -v /srv/files:/html -p 5000:5000 ghcr.io/patrickdappollonio/docker-http-server:v2 --path /html
```

Your own configuration file then goes in the start folder. With Docker, add `-v /etc/http-server/settings.yaml:/.http-server.yaml:ro`.

With this setup, `--custom-404` and `--custom-css-file` need the full path of the file, such as `/html/404.html` and `/html/theme.css`.

## Changing the settings of a running server

After changing the configuration file, the `_redirections` file, or the `--custom-404` page, send the signal `SIGUSR1` to the server, and it reads them again without a restart:

```bash
kill -USR1 <process id>
docker kill --signal=USR1 <container>
```

Finish saving the file before you send the signal, or replace it in one step, for example by renaming a finished copy over it. The server uses the file as it is at that moment, and a file that is only half written can be valid: an empty one is, and it has no login.

Nothing else makes a running server read them. Windows has no such signal, so there a change needs a restart.

* **What changes.** New requests use the new settings, rules, and `--custom-404` page. Requests in progress, downloads included, end with the ones they began with. Flags and environment variables stay as they were at startup, and still take precedence over the configuration file.
* **What needs a restart.** A new port, new flags and new environment variables. If the port in the configuration file changed, the server applies the other settings, keeps its port and says so in the log.
* **Mistakes.** The checks are the same as at startup. If something is wrong, or the configuration file that was in use is gone, the log says what, and the server keeps all the settings it had.
* **Logins.** If the username and password, or the JWT key, are no longer in a valid configuration file, the server goes on without a login, as it would after a restart, and the log warns about it.

The log has a line when a reload is requested, and another one that says whether it was applied. If it was, the log also says how many redirections are in use now, or that there are none: a `_redirections` file that is gone is not a mistake.

With Docker, a configuration file mounted on its own stays the old one in the container if your editor replaces the file when it saves it. Restart the container then, or mount the folder that has the file and start the server in it with `-w`.

## Slow and idle connections

A visitor has 10 seconds to send a request, including its body if it has one, and the connection is closed if the request is not complete by then. A connection that is kept open between requests waits up to 11 minutes after an answer for the next one. There, the 10 seconds start only when the first four bytes of that next request have arrived: a visitor who sends fewer than four is disconnected when the 11 minutes run out, not after 10 seconds. These limits can't be changed. Downloads have no time limit, however slow or large they are.

## Query parameter limit

Requests with 10,000 or more ampersand-separated query parameters are rejected with `400 Bad Request`. The server logs a warning (with tokens redacted) and omits the query string from the request log line.

## Logs

`http-server` writes one log line per request, plus warnings and authentication events, to the standard output. `HEAD` requests always log `0 bytes`. Text that comes from a request, such as the URL path, is written with new lines, other control characters, invisible characters (such as those that change the text direction) and invalid bytes shown in escaped form (for example `\n` or `\u202e`), so a request can't add lines of its own to the log.

When `http-server` refuses to serve a file that exists, the visitor only sees `404 Not Found`, and a warning in the log gives the reason, such as a link leading outside the served folder or into a folder the server can't read. Two cases differ: files that are never shown because of their own name, such as `/.http-server.yaml`, answer `404 Not Found` without a warning, and a missing permission answers with an error instead when no link leads to the file. A listing that leaves out entries because they could not be looked up logs one warning, which names the first of them and its error and says how many more there were. Links leading outside, private files and the other entries that are never listed are left out without one.

With or without authentication, the value of every `token` querystring parameter is written as `REDACTED`, and so is every signed token anywhere after `token=` in the path, with any letters, digits, `-` and `_` right after it. Every other place in the URL that repeats one of those tokens, or a signed token the request carries, is hidden too: see [JWT authentication](authentication.md#jwt-authentication). Nothing else in a URL is hidden. Warnings about a request hide the same values.
