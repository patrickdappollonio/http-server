# Authentication support

`http-server` supports two modes of authorizing access to its contents. On [directory listing](directory-listing.md) mode, only the directory contents are protected, while anything specific to `http-server`'s behaviour such as static assets like CSS, JavaScript or images are not protected. Everything served from the provided `--path` is protected.

### Plain username and password

You can enable basic authentication by using the `--username` and `--password` flags. If both flags are provided, the server will require the provided username and password to access its contents. A username without a password, or a password without a username, stops the server at startup.

Without a username, a password or a JWT key, the server starts without a login. One that is given but empty stops the server instead, whether it is a flag (`--password=`), an environment variable that exists without a value, or a blank entry in the configuration file. An empty environment variable is ignored when another variable of the same setting has a value, so `HTTP_USER` works next to an empty `USERNAME`. The value that counts is the one in effect: `--jwt-key=` replaces a key in `JWT_KEY` with an empty one. An empty value is not a mistake when another login is complete: the server starts with the JWT key when the username and the password are both empty or not given, and with the username and password when the JWT key is empty. Half of a username and password login stops the server next to a JWT key too, whether the other half is missing or empty. The one exception is `USERNAME`, described below.

Some systems, such as Windows, set the `USERNAME` environment variable to the name of the logged in user. The server uses `USERNAME` only when none of `--username`, `FILE_SERVER_USERNAME`, `HTTP_USER`, or the configuration file sets a username, and an empty `USERNAME` does not hide any of those sources. Without a password the server does not start: give a password, or remove the variable (`env -u USERNAME http-server` on Linux and macOS, `set "USERNAME="` before starting it in the Windows command prompt). If a JWT key is set and `USERNAME` is the only place a username comes from, it is ignored when there is no password.

This is the simplest form of authentication. The username and password are sent in plain text over the network if you are not serving `http-server` via HTTPS. As such, it's not recommended for production use. If you still decide to use it, use a strong password.

### JWT authentication

This is a more secure form of authentication. It uses [JSON Web Tokens](https://jwt.io/) to authenticate requests. Send the token on one line. The server rejects line breaks in the signature. The JWT token must be provided in the `Authorization` header or via the `token` querystring parameter. If passed via the header, it must be prefixed with the word `Bearer`, in any letter case, followed by a space.

The way JWT tokens authenticate is, provided you pass the signing key to `http-server`, the server will validate the token's signature and, if the token is signed with the provided key, it will be considered valid. It will be invalid and rejected instead. As long as the signing key is not compromised, the token should be safe.

Additionally, you can require dated tokens by using the `--ensure-unexpired-jwt` flag. A token is then rejected unless it carries the claims `exp` and `iat`, neither of them zero, with `exp` not yet passed and `iat` not in the future. If it also carries `nbf`, that date must have been reached. The flag does not turn on a login by itself: with it, the server stops at startup if there is neither a JWT key nor a username and password. Without the flag, the server still checks `exp` and `nbf` when present. A zero timestamp means January 1, 1970 at midnight UTC. A token with `exp: 0` has expired and the server rejects it even without the flag. Omit `exp` if you intend to issue a token without an expiration time.

Finally, if the JWT token contains the claims `iss` (issuer, the issuing entity) and `sub` (subject, the entity the token is about, commonly used to provide a username), they will be printed to the application logs for auditing capabilities. That way, you can track users of your application and who accessed what.

In the request, sign-in and redirection lines of the logs, and in warnings about a request, the value of every `token` querystring parameter is written as `REDACTED`, whatever it holds. A token sent in the `Authorization` header or in a `token` parameter is also written as `REDACTED` wherever else the URL of the request holds a copy of it, including its path and other parameters.

Copies are hidden only for a value with the shape of a signed token: three base64url parts separated by dots, the first of which decodes to a JSON object that names an algorithm (`alg`). Copies of any other value stay readable, so a visitor can't remove part of a URL from the logs by also sending it as a token. Every value with that shape anywhere after `token=` in the path of a URL is also hidden, as in a link whose question mark was sent encoded, and so are its copies in the rest of the URL.

If you use [redirections](redirections.md#redirections-and-jwt-authentication), the token is not sent to other sites.

There is one exception to all of the above. A token copied into an address in a deliberately odd spelling, for example with `%4` right before it or a line break inside it, can stay readable in the log and, in rare cases, reach another site through a redirection rule.

### Authentication and CORS

With `--cors`, a website that has a visitor's token can read the answers of `http-server` by sending the token in the `token` querystring parameter.

### Caching

When authentication is enabled, everything it protects is sent with the header `Cache-Control: private, no-cache`: a browser can keep a copy, but it checks with the server before using it again, and shared caches such as proxies and CDNs must not store it. With JWT authentication, redirections that involve a token are sent with `Cache-Control: no-store`. Static assets from `http-server` itself are not affected.
