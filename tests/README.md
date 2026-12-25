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

The default run checks 235 results. It starts with the 208 observations from
the Linux amd64 v2.10.3 release (`89b4b3c74832e370ee88963ccedf4b9bd3365819`)
or a live reference. For each of 29 intentional changes it checks that the
reference agrees with the immutable release snapshot, requires the corrected
result, and prints the matching case name. Reverting a fix fails the run.

| Area | Required behavior |
| --- | --- |
| Redirect rules | Return the same 404 as for `_redirects`. Omit `_redirections` from all listing formats and update lengths and ETags. |
| HTML | Render `?output=html` like the default listing. |
| Markdown | Serve raw files with `--disable-markdown`. Render complete pages without stderr errors with `--markdown-before-dir`. |
| Downloads | Apply extensions supplied as a YAML array, including when unrelated flags override config. |
| Content type | Send one charset for sniffed text. |
| CLI errors | Report upper bounds correctly and omit passwords and JWT keys from validation errors. |

The listing sizes, SHA-256 digests and ETags in `parity_cases.py` come from the
release serving the same fixture with `_redirections` moved outside the site.
For the presentation cases, render without `--markdown-before-dir`, then move
the complete Markdown card ahead of the file list on the directory page. The
standalone Markdown pages have no file list to move. The remaining corrected
expectations use release results, exact diagnostics and fixture contents.

The 27 additional candidate checks cover the lower port bound, custom CSS
containment, malformed rules, and the `--ensure-unexpired-jwt` flag against the
same cases as the environment setting. The `safety` group checks private files,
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

The Go logger sometimes exits before printing its version. The suite accepts
that for the reference and requires the declared version line from candidates.
A live comparison of byte-identical executables with equal version labels
automatically runs the original checks and allows either copy to omit that
line. Offline, this exception requires `--strict-release`, the release stamp
and the SHA-256 of the exact Linux amd64 release executable.

Record the original checks from a trusted release into a separate file.
The runner refuses to overwrite `parity_baseline.json`.

```sh
python3 -B tests/parity.py --candidate-version 2.10.3 \
  --record /tmp/release.json /path/to/v2.10.3/http-server
cmp /tmp/release.json tests/parity_baseline.json
```

## Comparison details

The suite compares status, end-to-end headers, body bytes, startup output,
graceful exit, and CLI exit codes and streams. It fixes file times and the
timezone and normalizes the selected port, fixture path, timestamps on logs,
build stamps in generated HTML, and filesystem-dependent directory sizes.
For ranges it verifies the multipart body with a fixed replacement for the
random boundary. For gzip it compares the inflated body and encoding headers.
When normalization changes the body, it adjusts a length or ETag only if the
header matches the wire representation. Large bodies use SHA-256 and byte
counts in the snapshot.
