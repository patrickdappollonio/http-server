# Static file server

Use `--path` to select the directory to serve. The default is the current working directory. Ordinary dotfiles are visible and accessible. The server filters paths with components named `_redirects` or `_redirections`, or whose names begin with `.http-server`. It omits these entries from directory listings and restricts served files and directories to the selected root, including when following symbolic links.

The server sets `Content-Type` for files and supports byte-range requests, so clients can download part of a file at a time. The [force-download guide](force-download.md) shows how to send selected file types as attachments.

Range requests on `GET` use the uncompressed file and its full ETag, including for multipart responses. `HEAD` ignores ranges. The `--etag-max-size` limit applies to the complete representation.

With `--gzip`, the ETag identifies the compressed bytes. An upgrade that changes compression can trigger one fresh download even when the file contents are unchanged. Clients can reuse the new ETag on subsequent requests.
