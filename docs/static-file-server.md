# Static file server

The core nature of `http-server` is to be a static file server. You can serve any folder the process executing `http-server` can read. Files visible to that user are listed and served, with these exceptions:

* **Configuration and redirections files.** Any file or folder whose name starts with `.http-server`, or equals `_redirections` or `_redirects` (in any letter case), is omitted from listings and returns `404 Not Found`, along with anything inside such a folder. The active configuration and redirections files stay hidden even under another name or hardlink, and startup-loaded files remain hidden until the server stops.
* **Links leading outside the served folder.** Symlinks resolving outside the served folder are omitted from listings and return `404 Not Found`. Links between files inside the served folder work, and the served folder itself can be a symlink.
* **Named pipes, devices, and broken links.** They are omitted from listings; broken links return `404 Not Found`, and named pipes or devices return `500 Internal Server Error` without blocking.
* **Folders the server cannot read.** Directory listings require read permission on the directory. On platforms supporting `O_PATH` or `O_SEARCH` traversal (such as Linux, macOS, and FreeBSD), known files inside execute-only folders (mode `0711`) can still be served while directory listings fail with an error logged; on other Unix platforms, opening files also requires read permission on each folder along the path.

The page set with `--custom-404` can live outside the served folder, provided it is a regular file and not a hidden configuration or redirections file. When configured inside the served folder, it follows the same containment rules as other served files.

The files served are type-hinted and their `Content-Type` header set through this method. The server also supports `Accept-Ranges` header, meaning you can perform partial requests for bigger files and ensure it's possible to download them in chunks if needed.

## Slow and idle connections

On HTTP/1.1 connections, clients have 10 seconds to send request headers, including while an idle keep-alive connection waits for the next request (because `hyper` starts the header read timer as soon as it waits for the next request's headers).

Before protocol detection finishes (while awaiting enough bytes to distinguish HTTP/1.1 from HTTP/2) and on HTTP/2 connections, connections close after 11 minutes without read or write activity. Response body downloads making progress have no total time limit, while a stalled connection with no reads or writes for 11 minutes closes. These limits cannot be changed.

## Logs

`http-server` writes one log line per request, plus warnings and authentication events, to standard output. Request-derived text (such as the URL path) escapes newlines, control characters, invisible and bidi Unicode characters, and invalid UTF-8 bytes (for example as `\n`, `\u202e`, or `\xNN`) so a request cannot inject log lines or alter how a line renders.

With or without authentication, every `token` query parameter value is written as `REDACTED`, and copies of signed-token-shaped values elsewhere in the URL are redacted up to the 64 KiB per-request indexing cap (past that cap, the entire query string is logged as `REDACTED` and copies of skipped tokens in the URL path stay visible): see [JWT authentication](authentication.md#jwt-authentication). Nothing else in a URL is hidden.
