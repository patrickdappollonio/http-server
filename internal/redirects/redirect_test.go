package redirects

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestRedirectionEngine(t *testing.T) {
	const signedToken = "eyJhbGciOiJIUzI1NiJ9.e30.c2lnbmF0dXJlLXNlY3JldA"
	tooManyParams := strings.Repeat("&", 10_000)

	tests := []struct {
		name                 string
		rules                string
		visitedPath          string
		keepTokenOnSite      bool
		nilLogger            bool
		expectHittingHandler bool
		expectStatusCode     int
		expectLocation       string
		expectLog            string
		expectError          bool
	}{
		{
			name:                 "empty content",
			rules:                "",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:             "simple rule - permanent",
			rules:            "/old /new permanent",
			visitedPath:      "/old",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "/new",
		},
		{
			name:             "simple rule - temporary",
			rules:            "/old /new temporary",
			visitedPath:      "/old",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
		{
			name:                 "simple rule - no match",
			rules:                "/old /new temporary",
			visitedPath:          "/something",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name: "simple rule - with comment",
			rules: `# This is a comment
							/old /new temporary`,
			visitedPath:      "/old",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
		{
			name:             "simple rule - inline comment",
			rules:            "/old /new temporary # This is a comment",
			visitedPath:      "/old",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
		{
			name:             "simple rule - with deleting query parameters",
			rules:            "/old /new temporary",
			visitedPath:      "/old?foo=bar",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
		{
			name:             "simple rule - keep query parameters during redirect - temporary",
			rules:            "/old?! /new temporary",
			visitedPath:      "/old?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new?name=foo",
		},
		{
			name:             "on the root - keep query parameters during redirect - permanent",
			rules:            "/?! /api/v1 permanent",
			visitedPath:      "/?name=foo",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "/api/v1?name=foo",
		},
		{
			name:        "invalid rule - completely invalid",
			rules:       "this is an invalid rule",
			expectError: true,
		},
		{
			name:        "invalid rule - only one parameter",
			rules:       "/old",
			expectError: true,
		},
		{
			name:        "invalid rule - missing status code",
			rules:       "/old /new",
			expectError: true,
		},
		{
			name:        "invalid rule - invalid status code",
			rules:       "/old /new invalid",
			expectError: true,
		},
		{
			name:        "invalid rule - too many parameters",
			rules:       "/old /new temporary extra",
			expectError: true,
		},
		{
			name: "multiple rules - first one matches",
			rules: `# This is a comment
							/old /new temporary
							/old2 /new2 temporary`,
			visitedPath:      "/old",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
		{
			name: "multiple rules - second one matches",
			rules: `# This is a comment
							/old /new temporary
							/old2 /new2 temporary`,
			visitedPath:      "/old2",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new2",
		},
		{
			name: "multiple rules - no match",
			rules: `# This is a comment
							/old /new temporary
							/old2 /new2 temporary`,
			visitedPath:          "/something",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name: "multiple rules - first one matches, keep query parameters",
			rules: `# This is a comment
							/old?! /new temporary
							/old2 /new2 temporary`,
			visitedPath:      "/old?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new?name=foo",
		},
		{
			name: "multiple rules - second one matches, keep query parameters",
			rules: `# This is a comment
							/old /new temporary
							/old2?! /new2 temporary`,
			visitedPath:      "/old2?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new2?name=foo",
		},
		{
			name: "multiple rules - no match, keep query parameters",
			rules: `# This is a comment
							/old?! /new temporary
							/old2 /new2 temporary`,
			visitedPath:          "/something?name=foo",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:             "single rule - include one parameter",
			rules:            "/posts/:id /posts?id=:id temporary",
			visitedPath:      "/posts/123",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?id=123",
		},
		{
			name:             "single rule - include multiple parameters",
			rules:            "/posts/:id/comments/:comment /posts?id=:id&comment=:comment temporary",
			visitedPath:      "/posts/123/comments/456",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?id=123&comment=456",
		},
		{
			name:             "single rule - include multiple parameters, keep query parameters",
			rules:            "/posts/:id/comments/:comment?! /posts?id=:id&comment=:comment temporary",
			visitedPath:      "/posts/123/comments/456?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?id=123&comment=456&name=foo",
		},
		{
			name:             "single rule - include multiple parameters, keep query parameters, overwrite repeated parameters",
			rules:            "/posts/:id?! /posts?id=:id temporary",
			visitedPath:      "/posts/123?id=456",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?id=123",
		},
		{
			name:             "single rule - from querystring to path parameters",
			rules:            "/posts?id=:id /posts/:id temporary",
			visitedPath:      "/posts?id=123",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/123",
		},
		{
			name:             "single rule - from querystring to path parameters, keep query parameters",
			rules:            "/posts?id=:id?! /posts/:id temporary",
			visitedPath:      "/posts?id=123&name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/123?name=foo",
		},
		{
			name:             "single rule - from querystring to path parameters, keep query parameters, overwrite repeated parameters",
			rules:            "/posts?id=:id?! /posts/:id temporary",
			visitedPath:      "/posts?id=123&id=456",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/123",
		},
		{
			name:                 "single rule - query parameters, incomplete request url",
			rules:                "/posts?id=:id /posts temporary",
			visitedPath:          "/posts",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:             "splat",
			rules:            "/posts/* /posts temporary",
			visitedPath:      "/posts/123",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts",
		},
		{
			name:             "splat - alternate form",
			rules:            "/posts/:splat /posts temporary",
			visitedPath:      "/posts/123/456",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts",
		},
		{
			name:             "splat - alternate form - use the splat parameter",
			rules:            "/posts/:splat /articles/:splat temporary",
			visitedPath:      "/posts/123/456",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/articles/123/456",
		},
		{
			name:             "splat - keep query parameters",
			rules:            "/posts/*?! /posts temporary",
			visitedPath:      "/posts/123?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?name=foo",
		},
		{
			name:             "query param just key",
			rules:            "/posts?! /posts temporary",
			visitedPath:      "/posts?name",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?name=",
		},
		{
			name:             "query param just key after previous key",
			rules:            "/posts?! /posts temporary",
			visitedPath:      "/posts?name&foo=bar",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts?name=&foo=bar",
		},
		{
			name:             "weird query parameters",
			rules:            "/posts?! /posts-alt temporary",
			visitedPath:      "/posts?&&&",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts-alt",
		},
		{
			name:             "query and splat",
			rules:            "/posts/*?! /posts/example temporary",
			visitedPath:      "/posts/technology/2024/12/22/hello-world?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/example?name=foo",
		},
		{
			name:             "query and splat - alternate form",
			rules:            "/posts/:splat?! /posts/example/:splat temporary",
			visitedPath:      "/posts/technology/2024/12/22/hello-world?name=foo",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/example/technology/2024/12/22/hello-world?name=foo",
		},
		{
			name:        "splat parameter used not at the end",
			rules:       "/:splat/foo/bar /posts/:splat temporary",
			visitedPath: "/hello/foo/bar",
			expectError: true,
		},
		{
			name:        "splat wildcard used not at the end",
			rules:       "/foo/*/bar /posts temporary",
			visitedPath: "/foo/123/bar",
			expectError: true,
		},
		{
			name:             "redirect to absolute url",
			rules:            "/articles/:id https://www.example.com/blog/articles/:id permanent",
			visitedPath:      "/articles/123",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles/123",
		},
		{
			name:             "redirect to absolute url - keep query parameters",
			rules:            "/articles/:id?! https://www.example.com/blog/articles/:id permanent",
			visitedPath:      "/articles/123?name=foo",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles/123?name=foo",
		},
		{
			name:             "redirect to absolute url - overwrite repeated parameters",
			rules:            "/articles/:id?! https://www.example.com/blog/articles/:id permanent",
			visitedPath:      "/articles/123?id=456",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles/123",
		},
		{
			name:             "redirect to absolute url - use splat wildcard",
			rules:            "/articles/* https://www.example.com/blog/articles permanent",
			visitedPath:      "/articles/123/456",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles",
		},
		{
			name:             "redirect to absolute url - use splat wildcard - keep query parameters",
			rules:            "/articles/*?! https://www.example.com/blog/articles permanent",
			visitedPath:      "/articles/123/456?name=foo",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles?name=foo",
		},
		{
			name:             "redirect to absolute url - use splat parameter",
			rules:            "/articles/:splat https://www.example.com/blog/articles/:splat permanent",
			visitedPath:      "/articles/123/456",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles/123/456",
		},
		{
			name:             "redirect to absolute url - use splat parameter - keep query parameters",
			rules:            "/articles/:splat?! https://www.example.com/blog/articles/:splat permanent",
			visitedPath:      "/articles/123/456?name=foo",
			expectStatusCode: http.StatusMovedPermanently,
			expectLocation:   "https://www.example.com/blog/articles/123/456?name=foo",
		},
		{
			name:             "escaped colon in path parameter",
			rules:            `/:id/foo\:bar /posts/:id temporary`,
			visitedPath:      "/123/foo:bar",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/123",
		},
		{
			name:             "escaped colon in querystring parameter",
			rules:            `/:id?name=foo\:bar /posts/:id temporary`,
			visitedPath:      "/123?name=foo:bar",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/posts/123",
		},
		{
			name:        "unescaped parameter within text",
			rules:       "/foo:id/foo/* /foo:id/foo temporary",
			expectError: true,
		},
		{
			name: "path parameter empty - should not redirect",
			rules: `
              /docs/:name /docs/:name/overview permanent
              /docs/:name/ /docs/:name/overview/ permanent`,
			visitedPath:          "/docs/",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:             "captured text that names other placeholders is sent as it was captured",
			rules:            "/s/:a/:b /x/:a/:b temporary",
			visitedPath:      "/s/:b:b/:a:a",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/x/:b:b/:a:a",
		},
		{
			name:             "captured rest of the path that names a placeholder is sent as it was captured",
			rules:            "/s/:id/:splat /x/:splat/:id temporary",
			visitedPath:      "/s/7/:id/:id",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/x/:id/:id/7",
		},
		{
			name:             "parameters whose names start alike each keep their value",
			rules:            "/s/:a/:ab/:abc /x/:abc/:ab/:a temporary",
			visitedPath:      "/s/1/2/3",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/x/3/2/1",
		},
		{
			name:             "captured text with an ampersand stays inside its parameter",
			rules:            "/s/:q /find?q=:q&safe=1 temporary",
			visitedPath:      "/s/a%26safe=0",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/find?q=a%26safe%3D0&safe=1",
		},
		{
			name:             "captured text with an ampersand stays inside its parameter, keep query parameters",
			rules:            "/s/:q?! /find?q=:q&safe=1 temporary",
			visitedPath:      "/s/a%26safe=0?lang=en",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/find?q=a%26safe%3D0&safe=1&lang=en",
		},
		{
			name:             "captured rest of the path used as a parameter",
			rules:            "/s/:splat /find?in=:splat temporary",
			visitedPath:      "/s/a/b%23c",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/find?in=a%2Fb%23c",
		},
		{
			name:             "captured text with a question mark, a hash and a percent sign stays inside the path",
			rules:            "/s/:name /files/:name/info temporary",
			visitedPath:      "/s/a%3Fb%23c%25d",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/files/a%3Fb%23c%25d/info",
		},
		{
			name:             "captured rest of the path with a question mark, a hash and a percent sign stays inside the path of an absolute url",
			rules:            "/s/:splat https://www.example.com/:splat/info temporary",
			visitedPath:      "/s/a/b%3Fc%23d%25e",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://www.example.com/a/b%3Fc%23d%25e/info",
		},
		{
			name:             "captured text with a question mark, a hash and a percent sign stays inside the path, keep query parameters",
			rules:            "/s/:name?! /files/:name/info temporary",
			visitedPath:      "/s/a%3Fb%23c%2541?x=1",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/files/a%3Fb%23c%2541/info?x=1",
		},
		{
			name:             "captured tab stays inside the path of an absolute url, keep query parameters",
			rules:            "/s/:splat?! https://www.example.com/:splat?a=1 temporary",
			visitedPath:      "/s/b%09c?x=1",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://www.example.com/b%09c?a=1&x=1",
		},
		{
			name:             "captured url at the start of the destination is kept as it is, and values after it are encoded",
			rules:            "/go?url=:url&n=:n :url/:n?next=:n temporary",
			visitedPath:      "/go?url=https%3A%2F%2Fwww.example.com%2F%2561&n=b%3Fc",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://www.example.com/%61/b%3Fc?next=b%3Fc",
		},
		{
			name:                 "captured site name with a dot - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/other.test/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with an at sign - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/me@other/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with a colon - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/other:80/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with a question mark - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/other%3F/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with a letter outside ASCII - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/%C3%A9t%C3%A9/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with a tab - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/a%09b/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name with an underscore - no match",
			rules:                "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:          "/t/a_b/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name that is empty - no match",
			rules:                "/go?tenant=:tenant&to=:to https://:tenant/:to temporary",
			visitedPath:          "/go?tenant=&to=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after two slashes with a dot - no match",
			rules:                "/go?site=:site //:site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured end of the site name - no match",
			rules:                "/go?end=:end https://www.example.com:end/x temporary",
			visitedPath:          "/go?end=.other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured rest of the path as the site name - no match",
			rules:                "/go/:splat https://:splat temporary",
			visitedPath:          "/go/other/x",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name behind a captured scheme with a dot - no match",
			rules:                "/go/:scheme/:site :scheme://:site/x temporary",
			visitedPath:          "/go/https/other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after three slashes and a scheme, with a dot - no match",
			rules:                "/go?site=:site https:///:site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after one slash and a scheme, with a dot - no match",
			rules:                "/go?site=:site https:/:site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name right after a scheme, with a dot - no match",
			rules:                "/go?site=:site https::site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after two backslashes and a scheme, with a dot - no match",
			rules:                `/go?site=:site https:\\:site/x temporary`,
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after a scheme in capitals and one slash, with a dot - no match",
			rules:                "/go?site=:site HTTP:/:site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured start of the site name after one slash and a scheme, with an at sign - no match",
			rules:                "/go?shop=:shop https:/:shop.example.com/x temporary",
			visitedPath:          "/go?shop=me@other.test%2F",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after three slashes, with a dot - no match",
			rules:                "/go?site=:site ///:site/x temporary",
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:                 "captured site name after two backslashes, with a dot - no match",
			rules:                `/go?site=:site \\:site/x temporary`,
			visitedPath:          "/go?site=other.test",
			expectHittingHandler: true,
			expectStatusCode:     http.StatusOK,
		},
		{
			name:             "captured site name after one slash and a scheme, with letters and a hyphen",
			rules:            "/go?shop=:shop https:/:shop.example.com/x temporary",
			visitedPath:      "/go?shop=my-shop",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https:/my-shop.example.com/x",
		},
		{
			name:             "captured path after a scheme that is not for web pages, with a dot",
			rules:            "/go/:splat app:/:splat temporary",
			visitedPath:      "/go/a.b/c",
			expectStatusCode: http.StatusFound,
			expectLocation:   "app:/a.b/c",
		},
		{
			name:             "captured path of this site after a slash and a backslash, with a dot",
			rules:            `/go/:splat /\:splat temporary`,
			visitedPath:      "/go/a.b",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/%5Ca.b",
		},
		{
			name:             "captured path behind a site name after three slashes and a scheme, with a dot",
			rules:            "/go/:splat https:///www.example.com/:splat temporary",
			visitedPath:      "/go/a.b",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https:///www.example.com/a.b",
		},
		{
			name:             "captured site name with a dot - next rule matches",
			rules:            "/t/:tenant https://:tenant.example.com/ temporary\n/t/:tenant /tenants/:tenant temporary",
			visitedPath:      "/t/a.b",
			expectStatusCode: http.StatusFound,
			expectLocation:   "/tenants/a.b",
		},
		{
			name:             "captured site name with letters, digits and a hyphen",
			rules:            "/t/:tenant/:splat https://:tenant.example.com/:splat temporary",
			visitedPath:      "/t/Shop-2/a.b/c",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://Shop-2.example.com/a.b/c",
		},
		{
			name:             "captured site name beside a parameter whose name starts alike",
			rules:            "/t/:id/:idx https://:idx.example.com/:id temporary",
			visitedPath:      "/t/a.b/shop",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://shop.example.com/a.b",
		},
		{
			name:             "captured port that is empty",
			rules:            "/go?port=:port https://www.example.com:port/x temporary",
			visitedPath:      "/go?port=",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://www.example.com/x",
		},
		{
			name:             "captured path of an absolute url with a dot and an at sign",
			rules:            "/go/:splat https://www.example.com/:splat temporary",
			visitedPath:      "/go/a.b/c@d",
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://www.example.com/a.b/c@d",
		},
		{
			name:             "token parameter among too many parameters, sent again under another name, is dropped and redacted",
			rules:            "/go?! https://example.test/x temporary",
			visitedPath:      "/go?session=" + signedToken + "&token=" + signedToken + tooManyParams,
			keepTokenOnSite:  true,
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://example.test/x",
			expectLog:        `REDIR "/go?session=REDACTED&token=REDACTED` + tooManyParams + `" -> "https://example.test/x" (status: 302)` + "\n",
		},
		{
			name:             "token parameter among too many parameters, captured from the path, is dropped and redacted",
			rules:            "/go/:splat https://example.test/:splat temporary",
			visitedPath:      "/go/" + signedToken + "?token=" + signedToken + tooManyParams,
			keepTokenOnSite:  true,
			expectStatusCode: http.StatusFound,
			expectLocation:   "https://example.test/",
			expectLog:        `REDIR "/go/REDACTED?token=REDACTED` + tooManyParams + `" -> "https://example.test/" (status: 302)` + "\n",
		},
		{
			name:             "token parameter among too many parameters on this site is redacted in redirect log",
			rules:            "/old?! /new temporary",
			visitedPath:      "/old?copy=" + signedToken + "&token=" + signedToken + tooManyParams,
			keepTokenOnSite:  true,
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new?copy=" + signedToken + "&token=" + signedToken,
			expectLog:        `REDIR "/old?copy=REDACTED&token=REDACTED` + tooManyParams + `" -> "/new?copy=REDACTED&token=REDACTED" (status: 302)` + "\n",
		},
		{
			name:             "matching redirect with nil logger",
			rules:            "/old /new temporary",
			visitedPath:      "/old",
			nilLogger:        true,
			expectStatusCode: http.StatusFound,
			expectLocation:   "/new",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redirector, err := New(tt.rules)
			if tt.expectError {
				if err == nil {
					t.Fatalf("expecting error, got nil")
				}
				return
			}

			if err != nil {
				t.Fatalf("not expecting error, got: %v", err)
			}

			if tt.keepTokenOnSite {
				if err := redirector.KeepTokenOnSite(); err != nil {
					t.Fatalf("KeepTokenOnSite() error = %v, want nil", err)
				}
			}

			var logOut bytes.Buffer
			var logger io.Writer = os.Stderr
			if tt.nilLogger {
				logger = nil
			} else if tt.expectLog != "" {
				logger = &logOut
			}

			handlerHit := false
			handler := redirector.Middleware(logger)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !tt.expectHittingHandler {
					t.Fatalf("not expecting hitting the handler, it should've redirected: URL requested: %q", r.URL.String())
				}

				handlerHit = true
				w.WriteHeader(http.StatusOK)
			}))

			rec := httptest.NewRecorder()

			req, err := http.NewRequest(http.MethodGet, tt.visitedPath, nil)
			if err != nil {
				t.Fatalf("not expecting error, got: %v", err)
			}

			handler.ServeHTTP(rec, req)

			if tt.expectHittingHandler && !handlerHit {
				t.Fatalf("expecting hitting the handler, but it didn't")
			}

			if rec.Code != tt.expectStatusCode {
				t.Fatalf("expected status code %d, got %d - response: %s", tt.expectStatusCode, rec.Code, rec.Body.String())
			}

			if loc := rec.Header().Get("Location"); loc != tt.expectLocation {
				t.Fatalf("expected location %q, got %q", tt.expectLocation, loc)
			}

			if tt.expectLog != "" && logOut.String() != tt.expectLog {
				t.Errorf("Middleware() logged %q, want %q", logOut.String(), tt.expectLog)
			}
		})
	}
}

func TestMiddlewareRedirectionErrorHidesDetailsAndLogsEscapedWarning(t *testing.T) {
	t.Parallel()

	const (
		signedToken = "eyJhbGciOiJIUzI1NiJ9.e30.c2lnbmF0dXJlLXNlY3JldA"
		signature   = "c2lnbmF0dXJlLXNlY3JldA"
		wantBody    = "internal error handling redirection -- see application logs for more information"
	)

	tests := []struct {
		name      string
		setupReq  func(*http.Request)
		wantInLog []string
	}{
		{
			name: "malformed query with control characters and token parameter",
			setupReq: func(req *http.Request) {
				req.URL.RawQuery = "a=\nFORGED&token=" + signedToken
			},
			wantInLog: []string{
				`"/old?a=\nFORGED&token=REDACTED"`,
				"invalid control character in URL",
			},
		},
		{
			name: "malformed query with invisible unicode and authorization token in path",
			setupReq: func(req *http.Request) {
				req.URL.Path = "/" + signedToken + "/old"
				req.URL.RawQuery = "x=\x00\u202e\u3164"
				req.Header.Set("Authorization", "Bearer "+signedToken)
			},
			wantInLog: []string{
				`"/REDACTED/old?x=\x00\u202e\u3164"`,
				"invalid control character in URL",
			},
		},
		{
			name: "malformed opaque request URI with token parameter",
			setupReq: func(req *http.Request) {
				req.URL = &url.URL{
					Opaque:   "relative-uri",
					RawQuery: "token=" + signedToken,
				}
			},
			wantInLog: []string{
				`"relative-uri?token=REDACTED"`,
				"invalid URI for request",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			redirector, err := New("/old /new temporary")
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}

			var out bytes.Buffer
			nextCalled := false
			handler := redirector.Middleware(&out)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodGet, "/old", nil)
			tt.setupReq(req)
			rec := httptest.NewRecorder()

			handler.ServeHTTP(rec, req)

			if nextCalled {
				t.Error("Middleware() invoked next handler on internal redirection error, want it skipped")
			}
			if rec.Code != http.StatusInternalServerError {
				t.Errorf("Middleware() status = %d, want %d", rec.Code, http.StatusInternalServerError)
			}
			if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
				t.Errorf("Middleware() body = %q, want %q", got, wantBody)
			}
			for _, forbidden := range []string{signedToken, signature, "invalid request URI", "FORGED"} {
				if strings.Contains(rec.Body.String(), forbidden) {
					t.Errorf("Middleware() body %q leaked %q", rec.Body.String(), forbidden)
				}
			}

			logged := out.String()
			lines := strings.Split(strings.TrimSuffix(logged, "\n"), "\n")
			if logged == "" || len(lines) != 1 {
				t.Fatalf("Middleware() logged %d lines (%q), want 1 warning line", len(lines), logged)
			}
			if !strings.HasPrefix(lines[0], "[WARNING] >>> ") {
				t.Errorf("Middleware() log line = %q, want prefix %q", lines[0], "[WARNING] >>> ")
			}
			for _, want := range tt.wantInLog {
				if !strings.Contains(lines[0], want) {
					t.Errorf("Middleware() log line = %q, want it to contain %q", lines[0], want)
				}
			}
			for _, forbidden := range []string{signedToken, signature, "invalid request URI"} {
				if strings.Contains(lines[0], forbidden) {
					t.Errorf("Middleware() log line %q must not contain %q", lines[0], forbidden)
				}
			}
		})
	}
}
