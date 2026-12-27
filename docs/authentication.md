# Authentication support

`http-server` supports two modes of authorizing access to its contents. On [directory listing](directory-listing.md) mode, only the directory contents are protected, while anything specific to `http-server`'s behaviour such as static assets like CSS, JavaScript or images are not protected. Everything served from the provided `--path` is protected.

### Plain username and password

You can enable basic authentication by using the `--username` and `--password` flags. If both flags are provided, the server will require the provided username and password to access its contents. A username without a password, or a password without a username, stops the server at startup, and an empty value counts as not set.

Some systems, such as Windows, set the `USERNAME` environment variable to the name of the logged in user. If it is the only place a username comes from and no password is set, it is ignored and the server starts without basic authentication, or with JWT if a key is set. Together with a password, `USERNAME` is used as the username. `FILE_SERVER_USERNAME`, `HTTP_USER` and the `--username` flag are always taken as a username.

This is the simplest form of authentication. The username and password are sent in plain text over the network if you are not serving `http-server` via HTTPS. As such, it's not recommended for production use. If you still decide to use it, use a strong password.

### JWT authentication

This is a more secure form of authentication. It uses [JSON Web Tokens](https://jwt.io/) to authenticate requests. The JWT token must be provided in the `Authorization` header or via the `token` querystring parameter. If passed via the header, it must be prefixed with the word `Bearer`, in any letter case, followed by a space.

The way JWT tokens authenticate is, provided you pass the signing key to `http-server`, the server will validate the token's signature and, if the token is signed with the provided key, it will be considered valid. It will be invalid and rejected instead. As long as the signing key is not compromised, the token should be safe.

Additionally, you can require dated tokens by using the `--ensure-unexpired-jwt` flag. A token is then rejected unless it carries the claims `exp` and `iat`, neither of them zero, with `exp` not yet passed and `iat` not in the future. Without the flag, `exp` and `nbf` are checked only when a token carries them, and a date of zero counts as no date. Use this to your advantage to create short-lived tokens that expire after a certain amount of time, so if they were to be compromised, they would be useless after they expire.

Finally, if the JWT token contains the claims `iss` (issuer, the issuing entity) and `sub` (subject, the entity the token is about, commonly used to provide a username), they will be printed to the application logs for auditing capabilities. That way, you can track users of your application and who accessed what.

In the request, sign-in and redirection lines of the logs, and in warnings about a request, the value of every `token` querystring parameter is written as `REDACTED`, whatever it holds. A token sent in the `Authorization` header or in a `token` parameter is also written as `REDACTED` wherever else the URL of the request holds a copy of it, including its path and other parameters.

Copies are hidden only for a value with the shape of a signed token: three base64url parts separated by dots, the first of which decodes to a JSON object that names an algorithm (`alg`). Copies of any other value stay readable, so a visitor can't remove part of a URL from the logs by also sending it as a token. Every value with that shape anywhere after `token=` in the path of a URL is also hidden, as in a link whose question mark was sent encoded, and so are its copies in the rest of the URL.

If you use [redirections](redirections.md#redirections-and-jwt-authentication), the token is never sent to other sites.

### Authentication and CORS

With `--cors`, a website that has a visitor's token can read the answers of `http-server` by sending the token in the `token` querystring parameter.

### Caching

When authentication is enabled, everything it protects is sent with the header `Cache-Control: private, no-cache`: a browser can keep a copy, but it checks with the server before using it again, and shared caches such as proxies and CDNs must not store it. With JWT authentication, redirections that involve a token are sent with `Cache-Control: no-store`. Static assets from `http-server` itself are not affected.
