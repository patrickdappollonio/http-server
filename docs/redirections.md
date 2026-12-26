# Redirections

- [Redirections](#redirections)
  - [Redirections and path prefix](#redirections-and-path-prefix)
  - [Syntax](#syntax)
    - [Exact match](#exact-match)
    - [Splat match](#splat-match)
    - [Path parameter match](#path-parameter-match)
    - [Querystring parameter match](#querystring-parameter-match)
    - [Maintaining querystring parameters](#maintaining-querystring-parameters)
    - [Escaping colons in URLs](#escaping-colons-in-urls)
  - [Inspecting redirections](#inspecting-redirections)

Put a file named `_redirections` at the root of the directory selected by `--path` to enable redirect rules. Use `--disable-redirects` to skip the file.

The rules support the following matches and responses.

* Redirect requests to other locations, either permanently (HTTP status code `301`) or temporarily (HTTP status code `302`).
* Redirect using a rule system that allows:
  * Splat matching, which allows you to match any path after a certain point.
  * Exact matching, which allows you to match a specific path.
  * Parameter matching, which allows you to match a path with a specific parameter.
  * Querystring matching, which allows you to match a path with a specific querystring.
  * Querystring conversion matching, which allows you to match a querystring and redirect to a path without querystrings.

The rule syntax draws on the redirection systems from [Cloudflare](https://developers.cloudflare.com/pages/configuration/redirects/) and [Netlify](https://docs.netlify.com/routing/redirects/).

## Redirections and path prefix

Rules match request paths from the server root. With `--pathprefix=/blog/`, a rule for `/old` still matches `/old`. In the absence of a matching rule, a request for `/` redirects to `/blog/`.

## Syntax

The syntax is quite simple, it follows the pattern:

```xml
[old] [new] [permanent|temporary]
```

Where:

* `[old]` is the path, relative to the root of `http-server` where the redirection should happen.
* `[new]` is the path where the request should be redirected to. This path can be relative to `http-server` or absolute to a different URL.
* `[permanent|temporary]` is the type of redirection. Use `permanent` for a `301` status code or `temporary` for a `302` status code.

Any value in the URL not covered by a match expression will be removed from the URL when redirecting. The same applies for querystring parameters.

The server matches the decoded request path. It resolves a relative destination against the original escaped directory, so a redirect from `/chapter%3Fnotes/old` to `new` leads to `/chapter%3Fnotes/new`. A destination with a URI scheme, such as `mailto:example@example.org`, remains absolute.

### Exact match

The following example will redirect an exact match from `/old` to `/new`:

```bash
# redirects example.com/old to example.com/new
/old /new permanent
```

### Splat match

The following example will redirect any path that starts with `/old` to the same path in `/new`, so if you requested `/old/foo.txt`, you will land on `/new/foo.txt`:

```bash
# redirects example.com/old/* to example.com/new/*
/old/:splat /new/:splat permanent
```

If instead, the new location does not contain the exact same files as the old location, you can use the following syntax to redirect any prefix to a new location **without maintaining the same path**:

```bash
# redirects example.com/old/* to example.com/new
/old/* /new permanent
```

> [!TIP]
> You can use `:splat` when you want `http-server` to copy the path after the match to the new location, or `*` when you want to redirect to a new location without maintaining the same path.

### Path parameter match

To match a path parameter and redirect to a new location, you can name the given parameter like in many frameworks. The following example will redirect `/posts/:id` to `/articles/:id`:

```bash
# redirects example.com/posts/123 to example.com/articles/123
/posts/:id /articles/:id permanent
```

> [!WARNING]
> The parameter `:splat` is reserved for splat matching, so you can't use it as a parameter name.

### Querystring parameter match

With [JWT authentication](authentication.md#jwt-authentication) enabled, the server reserves the query parameter `token`. Redirect rules cannot match, capture or forward any occurrence of that name, including encoded spellings such as `%74oken`. This also applies to `?!`. Clients following a redirect to protected content must supply credentials again.

There are two things you can do with querystring parameters: first, you can redirect a querystring parameter to a path parameter. The following example will redirect `/posts?id=123` to `/articles/123`:

```bash
# redirects example.com/posts?id=123 to example.com/articles/123
/posts?id=:id /articles/:id permanent
```

And second, you can redirect a querystring parameter to a new location with the same querystring parameter:

```bash
# redirects example.com/posts?id=123 to example.com/articles?id=123
/posts?id=:id /articles?id=:id permanent
```

### Maintaining querystring parameters

By default, the redirection system will remove any querystring parameter unless matched. You can prevent this behaviour with the special syntax `?!`, which will maintain non-conflictive querystring parameters.

To do so, append `?!` to the old path:

```bash
/posts/:id?! /articles/:id permanent
```

This will produce the following redirect:

```text
/posts/25?category=tech&utm_source=github --> /articles/25?category=tech&utm_source=github
```

There's one caveat: if the querystring parameter conflicts with the path parameter, **the unmatched querystring parameter will be removed**. Consider the following example:

```bash
/posts/:id?! /posts?id=:id temporary
```

This will redirect the following URL:

```
/posts/23?category=tech&id=9999 --> /posts?id=23&category=tech
```

Note how the duplicated parameter, `id=9999` was removed in favour of the parameter defined in the path. When maintaining querystring parameters with `?!`, only those parameters that don't conflict with the rules provided in the redirection matching will be maintained.

### Escaping colons in URLs

Since colons (`:`) play such an important part of the redirection engine, using them in a URL in a place that you might not want to match a parameter can be tricky. To avoid this, you can escape colons with a backslash (`\`), like so:

```bash
/tech\:articles/:id   /articles/tech/:id   permanent
```

This will redirect `/tech:articles/123` to `/articles/tech/123`.

## Inspecting redirections

`http-server` logs will report redirections. Consider the following redirections file:

```bash
/:splat https://www.patrickdap.com/:splat temporary
```

Making a `HTTP GET` request will produce the redirection:

```bash
$ curl -i http://localhost:1234/foo/bar/baz
HTTP/1.1 302 Found
Location: https://www.patrickdap.com/foo/bar/baz
```

And the `http-server` logs will report the redirection:

```bash
2024/09/27 22:35:59 REDIR "/foo/bar/baz" -> "https://www.patrickdap.com/foo/bar/baz" (status: 302)
```
