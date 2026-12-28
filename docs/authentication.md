# Authentication support

`http-server` supports two modes of authorizing access to its contents. On [directory listing](directory-listing.md) mode, only the directory contents are protected, while anything specific to `http-server`'s behaviour such as static assets like CSS, JavaScript or images are not protected. Everything served from the provided `--path` is protected.

### Plain username and password

You can enable basic authentication by using the `--username` and `--password` flags. Both flags are required, and passing only one stops startup. If no other authentication is active, an explicitly empty `PASSWORD` variable stops startup too; otherwise empty values count as unset. Basic authentication cannot be combined with `--jwt-key`.

Some systems, such as Windows, set the `USERNAME` environment variable to the logged-in user. `http-server` checks `USERNAME` last, after `--username`, `FILE_SERVER_USERNAME`, `HTTP_USER`, and the configuration file. When `USERNAME` is the only username source and no password is set, the server ignores it and starts without basic authentication (or with JWT if a key is set), logging a warning. When a password is set and no other username is configured, `USERNAME` supplies the username.

This is the simplest form of authentication. The username and password are sent in plain text over the network if you are not serving `http-server` via HTTPS. As such, it's not recommended for production use. If you still decide to use it, use a strong password.

### JWT authentication

This is a more secure form of authentication. It uses [JSON Web Tokens](https://jwt.io/) to authenticate requests. The JWT token must be provided in the `Authorization` header or via the `token` querystring parameter. If passed via the header, it must be prefixed with `Bearer` followed by a space.

The way JWT tokens authenticate is, provided you pass the signing key to `http-server`, the server will validate the token's signature and, if the token is signed with the provided key, it will be considered valid. It will be invalid and rejected instead. As long as the signing key is not compromised, the token should be safe.

`exp` and `nbf` claims are validated whenever they are present in a token, and `exp: 0` is rejected both with and without `--ensure-unexpired-jwt`. With `--ensure-unexpired-jwt`, tokens must carry non-zero `exp` (not expired) and non-zero `iat` (not in the future). Passing `--ensure-unexpired-jwt` without a JWT signing key, or setting an explicitly empty `JWT_KEY` when no other authentication is active, stops startup. Use this flag for short-lived tokens that stop working once they expire.

When a JWT token contains a non-null `sub` claim (subject, commonly used for a username), `http-server` writes an audit entry to the application logs. If the token also contains a non-null `iss` claim (issuer), the issuer is included alongside `sub` in that log entry. Tokens without a `sub` claim do not emit an audit log entry, even if `iss` is present.

In request, sign-in, and redirection log lines, every `token` query parameter value is written as `REDACTED`. A token sent in the `Authorization` header or in a `token` query parameter is also written as `REDACTED` wherever else the request URL repeats it, including the path and other query parameters, when the value has the shape of a signed token: three base64url parts separated by dots, with the first part decoding to a JSON object that has a non-empty `alg` field. Copies of other values stay readable.

The server indexes at most 64 KiB of token values per request and skips decoding values past that cap. Past 64 KiB, the entire query string is logged as `REDACTED`, and copies of skipped tokens in the URL path are left as written.

If you use [redirections](redirections.md#redirections-and-jwt-authentication), tokens are withheld from off-site redirect targets.

### Caching

With basic authentication enabled, protected responses send `Cache-Control: private, no-cache`: browsers may keep a copy and revalidate before reusing it, and shared caches such as proxies and CDNs must not store it. With JWT authentication enabled, protected responses send `Cache-Control: private, no-store` (neither browsers nor shared caches store them), and redirections that involve a token send `Cache-Control: no-store`. Static assets from `http-server` itself are unaffected.
