# HTTP and CLI parity

Run the suite with Python 3.9 or later, a compiled server, and a temporary
directory that supports symlinks. It creates separate fixtures for the two
executables, starts and stops servers on loopback, and exits nonzero on any
mismatch. The offline run needs only the candidate and the files in this
directory.

```sh
python3 -B tests/parity.py /path/to/candidate
python3 -B tests/parity.py /path/to/candidate /path/to/v2.10.3/http-server
python3 -B tests/parity.py --only cli --only gzip /path/to/candidate
```

The candidate build stamp defaults to `development` and the reference to
`2.10.3`. Use `--candidate-version` or `--reference-version` for other stamps.

## Intended behavior

The default run checks 242 results. It starts with the 208 observations from
the Linux amd64 v2.10.3 release (`89b4b3c74832e370ee88963ccedf4b9bd3365819`)
or a live reference. For each intentional change it checks that the
reference agrees with the immutable release snapshot, requires the corrected
result, and prints the matching case name. Reverting a fix fails the run.

| Area | Required behavior |
| --- | --- |
| Redirect rules | Return the same 404 as for `_redirects`. Omit `_redirections` from all listing formats and update lengths and ETags. |
| HTML | Render `?output=html` like the default listing. |
| Markdown | Serve raw files with `--disable-markdown`. Render complete pages without stderr errors with `--markdown-before-dir`. |
| Downloads | Apply extensions supplied as a YAML array, including when unrelated flags override config. |
| Conditional downloads | Compare strong and weak file validators according to the request condition. Retain the full identity ETag on partial downloads. Ignore ranges on HEAD. |
| Methods | Include `Allow: GET, HEAD` in method rejections. |
| Content type | Send one charset for sniffed text. |
| CLI help and startup | Describe the required `exp` and `iat` claims in timed JWT mode. Disabling listings still allows direct Markdown rendering. |
| CLI errors | Report upper bounds correctly and omit passwords and JWT keys from validation errors. |
| Basic authentication | Exit with status 1 before listening when only a username is configured. |
| JWT authentication | Send `Cache-Control: private, no-store` on protected responses, including failures. Keep the public health check and Basic authentication headers unchanged. |
| Configuration | Exit with status 1 before listening for malformed YAML or a nonmapping document. Identify the configuration file and report the parser error and position for malformed YAML. The server reads the `.toml` fixture as YAML, where it parses as a scalar. |

The listing sizes, SHA-256 digests and ETags in `parity_cases.py` come from the
release serving the same fixture with `_redirections` moved outside the site.
For the presentation cases, render without `--markdown-before-dir`, then move
the complete Markdown card ahead of the file list on the directory page. The
standalone Markdown pages have no file list to move. The help digest comes
from the release's `--help` output with only the `--ensure-unexpired-jwt`
description replaced by the one in the README. The remaining corrected
expectations use release results, exact diagnostics and fixture contents.

The 34 additional candidate checks cover the lower port bound, custom CSS
containment, malformed rules, password-only Basic authentication and invalid
`ensure-unexpired-jwt` values in the environment and configuration file. They
also test the `--ensure-unexpired-jwt` flag against the same cases as the
environment setting. Additional flag probes check the public health endpoint
and require private caching headers on a directory redirect, a missing file
and a partial download. Invalid file settings must name their source file.
The `safety` group checks private files,
symlinks, traversal, redirect escaping and token redaction in request and
redirect logs. It also downloads a 5.5 MB file with and without gzip and checks
that a health request succeeds on the same connection.

```sh
python3 -B tests/parity.py --only safety --only timed-jwt-flag /path/to/candidate
```

## Original release comparison

Use `--strict-release` to run just the original checks. All departures from the
release, including intended fixes, count as mismatches.

```sh
python3 -B tests/parity.py --strict-release /path/to/candidate
python3 -B tests/parity.py --strict-release /path/to/candidate /path/to/v2.10.3/http-server
python3 -B tests/parity.py --strict-release --candidate-version 2.10.3 /path/to/v2.10.3/http-server
```

Development builds must print their declared version for both `--version` and
`-v`, both alone and after a positional argument. This applies even when comparing
two copies of the same build. A missing or incorrect
version on a live reference stops the run and identifies the failing flag.

The Go logger sometimes exits before printing its version. The suite allows
empty version output only for the published Linux amd64 executable labeled
`2.10.3`. It checks the SHA-256 of the extracted binary against
`LINUX_AMD64_RELEASE_SHA256` in `parity.py`. This exception applies to a live
reference or a release being recorded. For a candidate it requires either
a second verified release as the live reference or an offline run with
`--strict-release`. Comparing two verified releases automatically selects the
208 original checks. Other live comparisons run the supplemental checks by
default.

Record the original checks from a trusted release into a separate file.
The runner refuses to overwrite `parity_baseline.json`.

```sh
python3 -B tests/parity.py --candidate-version 2.10.3 \
  --record /tmp/release.json /path/to/v2.10.3/http-server
cmp /tmp/release.json tests/parity_baseline.json
```

## Linux integration checks

`make ci` runs the parity and negative validator tests plus these loopback
and startup checks after the Blood build.

```sh
python3 -B tests/configuration.py ./http-server
python3 -B tests/access.py ./http-server --scratch "${TMPDIR:-/tmp}"
python3 -B tests/transport.py ./http-server --build-short-drain
python3 -B tests/lifecycle.py ./http-server
```

Configuration checks exercise credential overrides and redacted errors.
The access test creates private temporary directories for FIFO inputs and
verifies startup fails promptly. Transport checks cover request bodies,
connection reuse, slow log readers, compression failures and shutdown.
The deadline probes build a separate temporary copy with a 350 ms drain
timeout from the prepared sources. Use `--short-drain-binary PATH` to supply
one directly. Lifecycle checks exercise concurrent downloads, graceful
shutdown, single-member gzip streams and multipart ranges.

## Comparison details

The suite compares status, end-to-end headers, body bytes, startup output,
graceful exit, and CLI exit codes and streams. It fixes file times and the
timezone and normalizes the selected port, fixture path, timestamps on logs,
build stamps in generated HTML, and filesystem-dependent directory sizes.
For ranges it verifies the multipart body with a fixed replacement for the
random boundary. For gzip it verifies the ETag against the compressed bytes before
comparing the inflated body and encoding headers. It replays the v2.10.3
compressed file tag, checks reuse with the current tag, and compares generated
HEAD metadata with the uncompressed GET. The embedded directory HEAD probe
checks the relative redirect and omitted length. Run the negative validator test
with `python3 -B -m unittest discover -s tests -p test_parity.py`.
When normalization changes the body, it adjusts a length or ETag only if the
header matches the wire representation. Large bodies use SHA-256 and byte
counts in the snapshot.
