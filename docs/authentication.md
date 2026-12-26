# Authentication support

`http-server` supports Basic authentication and JWT authentication for content served from `--path`. Built-in CSS, JavaScript, and images are public. Choose one authentication mode.

> [!WARNING]
> The Blood 0.0.23 cryptographic primitives used for JWT authentication are unaudited. Use this build for evaluation only.

### Basic authentication

Set both `--username` and `--password` to require HTTP Basic authentication. You can mix sources, for example by setting `username` in `.http-server.yaml` and `FILE_SERVER_PASSWORD` in the environment. Command-line flags take precedence over environment variables, which take precedence over the file. Leave both credentials unset or empty to disable Basic authentication. If only one credential has a value after applying these overrides, the server exits before listening.

Basic authentication sends credentials in a form that anyone who can read the HTTP traffic can recover. Use HTTPS to protect them in transit.

### JWT authentication

Set `--jwt-key` to the shared signing key for HS256 JSON Web Tokens. Send the token in the `Authorization: Bearer <token>` header or in the `token` query parameter. The server uses the header value first when both are supplied. Leave the key unset or empty to disable JWT authentication.

Responses from JWT-protected content carry `Cache-Control: private, no-store`, including directory redirects, partial downloads and errors. [Redirect rules](redirections.md#querystring-parameter-match) run before authentication and never forward the incoming `token` parameter when JWT is enabled.

The server verifies the signature and checks the `exp` and `nbf` claims when supplied. With `--ensure-unexpired-jwt`, a token must also include numeric `exp` (expiration) and `iat` (issued at) claims. The expiration must be in the future and the issue time must be at or before the current time. The optional `nbf` (not before) claim delays when the token becomes valid. These values are seconds since the Unix epoch.

To enable these checks in a configuration file, set `ensure-unexpired-jwt: true`. In the environment, set `ENSURE_UNEXPIRED_JWT=true`. If the effective value is an invalid boolean, the server exits before listening and reports the setting name without printing its value.

If an accepted token includes a `sub` (subject) claim, the server logs it and includes the `iss` (issuer) claim when present.
