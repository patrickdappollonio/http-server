# HTTP benchmark

Run the benchmark on one machine with Blood 0.0.23 and two compiled
`http-server` executables. Use an optimized candidate and an official release
for a release comparison. For a check on measurement noise, pass the same
executable in both positions. Start in the repository root and pass absolute
paths or paths relative to `tests/benchmark`. The setup uses Git and the
GitHub CLI (`gh`) to fetch the pinned Blood mirror unless you have set
`BLOOD_PKG_OFFICIAL_REPO` to the absolute local path of a trusted mirror.

```sh
BLOOD_PKG_OFFICIAL_REPO="$(blood run tools/build/main.blood -- repo)" &&
export BLOOD_PKG_OFFICIAL_REPO &&
cd tests/benchmark &&
blood pkg fetch
blood run --release -- /path/to/candidate /path/to/release/http-server
blood run --release -- /path/to/release/http-server /path/to/release/http-server
```

The benchmark creates one temporary fixture shared by both executables and
cleans it up afterward. It runs six samples per executable, stopping each
server before starting the next and alternating which goes first in each pair.
Both use the same default server settings, with logs discarded. Each workload
gets a persistent HTTP/1.1 connection over IPv4 loopback and eight warmup
requests on that connection before measurement. Each request finishes before
the next begins.

| Workload | Response | Timed requests per sample |
| --- | --- | ---: |
| `static-small` | 1 KiB binary file | 2,000 |
| `static-large` | 8 MiB binary file | 32 |
| `directory-json` | JSON listing of 64 fixed entries | 600 |

All responses, including warmups, must have status 200, the expected media
type, identity encoding, and the exact expected body. The benchmark exits
nonzero on any error and prints metrics only after both binaries complete.
Use `--samples`, `--warmup`, and `--requests` to control run length.
`--requests` overrides the timed count for every workload. Use `--scratch DIR`
to place the fixture in an existing directory of your choice.

Throughput is the median and range of per-sample requests per second, with the
median also shown in MiB/s of response bodies. Latency is the median and
nearest-rank p95 of all timed requests for each workload and executable. The
latency clock stops when the client finishes reading the body, and throughput
includes the time spent checking it. Client CPU is the median fraction of
one core used by the Blood client during the timed requests in each sample.
It includes user and system CPU time for that process. Very short runs
can show 0% on systems with coarse process clocks.

This measures end-to-end throughput at one request in flight, including the
local TCP stack, the Blood client, and warm filesystem caching. The large
file is above the default ETag size limit. Results can vary with CPU scheduling,
memory bandwidth, and other local work. A high client CPU fraction indicates
that the client can constrain the measured rates. Compare both servers using
the same client build because client overhead affects the results. Use the release
self-comparison and sample ranges to gauge run-to-run spread when interpreting
differences in warm, sequential requests.
