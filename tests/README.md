# HTTP and CLI parity

Run the suite with Python 3.9 or later and a compiled server. It creates its own
fixture, starts and stops the server on loopback, and exits nonzero on a mismatch.
The checked-in expectations come from the Linux amd64 v2.10.3 release
(`89b4b3c74832e370ee88963ccedf4b9bd3365819`). The snapshot needs no Go toolchain,
reference executable, or network connection beyond loopback.

```sh
python3 -B tests/parity.py /path/to/candidate
python3 -B tests/parity.py --only cli --only gzip /path/to/candidate
```

Pass a downloaded v2.10.3 executable to compare with the live release. The
candidate defaults to the `development` build stamp and the reference defaults
to `2.10.3`. Set `--candidate-version` or `--reference-version` when running a
binary with a different stamp.

```sh
python3 -B tests/parity.py /path/to/candidate /path/to/v2.10.3/http-server
python3 -B tests/parity.py --candidate-version 2.10.3 /path/to/release-candidate
```

The suite compares status, end-to-end headers, body bytes, startup output,
graceful exit, and CLI exit codes and streams. It fixes file times and the
timezone and normalizes the selected port, fixture path, timestamps on logs,
build stamps in generated HTML, and filesystem-dependent directory sizes.
For ranges it verifies the multipart body with a fixed replacement for the
random boundary. For gzip it compares the inflated body and encoding headers.
When normalization changes the body, it adjusts a length or ETag only if the
header matches the wire representation. Large bodies use SHA-256 and byte
counts in the snapshot. The Go reference can exit before printing its version
line. Reference runs accept that outcome and candidate runs require the declared
version line, except when the same reference executable is on both sides of a
live comparison.

Record expectations from a verified release binary with its build stamp.

```sh
python3 -B tests/parity.py --candidate-version 2.10.3 \
  --record tests/parity_baseline.json /path/to/v2.10.3/http-server
```
