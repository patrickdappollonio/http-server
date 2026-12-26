# Static file server

The core nature of `http-server` is to be a static file server. You can serve any folder in the node where `http-server` is running. **None of the files are hidden**, which means if the user that's executing `http-server` can see them, then they will be listed. The only exception is the `.http-server.yaml` configuration file, which is removed from view and direct access, since it may contain sensitive information.

The files served are type-hinted and their `Content-Type` header set through this method. The server also supports `Accept-Ranges` header, meaning you can perform partial requests for bigger files and ensure it's possible to download them in chunks if needed.

## Logs

`http-server` writes one log line per request, plus warnings and authentication events, to the standard output. Text that comes from a request, such as the URL path, is written with new lines, other control characters, invisible characters (such as those that change the text direction) and invalid bytes shown in escaped form (for example `\n` or `\u202e`), so a request can't add lines of its own to the log or change how a line reads.
