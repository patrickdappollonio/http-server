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
cleans it up afterward. By default, it runs six samples in **isolated** mode.
For each workload in each sample, it starts a fresh process for each executable,
stopping one before starting the other. The reference runs first in odd samples
and the candidate runs first in even samples. Both use default server settings
and discard logs.

Each workload gets a persistent HTTP/1.1 connection over IPv4 loopback and
eight warmup requests on that connection before measurement by default.
Each request finishes before the next begins.

| Workload | Response | Timed requests per sample |
| --- | --- | ---: |
| `static-small` | 1 KiB binary file | 2,000 |
| `static-large` | 8 MiB binary file | 32 |
| `directory-json` | JSON listing of 64 fixed entries | 600 |

Use `--mixed` to measure how earlier requests affect later workloads. Each
executable runs all workloads in table order in one process per sample.
With `--listings-only --mixed`, each process serves the 64-entry listing
followed by the 512-entry listing. The report identifies the mode.

```sh
blood run --release -- /path/to/candidate /path/to/release/http-server --mixed
```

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

This measures end-to-end throughput at one request in flight per client, including the
local TCP stack, the Blood client, and warm filesystem caching. The large
file is above the default ETag size limit. Results can vary with CPU scheduling,
memory bandwidth, and other local work. A high client CPU fraction indicates
that the client can constrain the measured rates. Compare both servers using
the same client build because client overhead affects the results. Use the release
self-comparison and sample ranges to gauge run-to-run spread when interpreting
differences between runs.

## Directory listings only

Use `--listings-only` to skip static file setup and downloads. This runs
`directory-json` unchanged and adds `directory-512`, a JSON listing of 512
files with distinct modification times and names that include spaces and
Unicode. The default timed counts are 600 and 100 respectively. Both servers
must match the expected JSON byte for byte, including entry order and timestamps.

For a sustained run of 2,000 requests per listing per sample, run this from
`tests/benchmark` after the setup above.

```sh
blood run --release -- /path/to/candidate /path/to/release/http-server \
  --listings-only --requests 2000
```

## Concurrent clients and Linux server metrics

To compare eight persistent clients on Linux, run this from `tests/benchmark`
after the setup above. Run again without `--clients 8` to compare one client
with the same total number of timed requests.

```sh
blood run --release -- /path/to/candidate /path/to/release/http-server \
  --server-metrics --clients 8 --requests 256
```

`--clients N` accepts 1 to 16. Each client opens its own connection and
completes all its warmups before any client starts timing. The timed count
for each workload is split evenly, with one extra request for each of the
first few clients when needed. Use at least as many requests as clients.
For sustained transfers, choose enough requests for many rounds per client.
The example transfers 2 GiB of timed large-file bodies per server per sample.

Throughput uses total requests divided by wall time from the first client's
start to the last client's final check. Percentiles pool individual request
latencies across clients and samples. CPU measurements span the earliest
start and latest end readings around the timed loops. Connections stay open
until all clients finish. Client CPU can exceed 100% when using multiple cores.
A client that waits over 30 seconds for peers to finish warmup fails the run.

`--server-metrics` requires Linux and readable `/proc` entries for the spawned
process. Pass executables directly so their PIDs identify the servers.

- **Server CPU us/req** is the median across samples of server process CPU
  time divided by timed requests, in microseconds. The Linux process CPU clock
  (`clock_getcpuclockid` and `clock_gettime`) counts user and system time
  across all server threads with nanosecond timestamps. It includes background
  activity during the timed interval. Startup and warmup precede that interval.
- **Peak RSS** is the highest `VmHWM` reading across all processes started
  for each executable. The benchmark reads `/proc/PID/status` in KiB just
  before shutdown. Each reading includes startup, warmups and either a single
  workload in isolated mode or the full sequence in mixed mode. Linux RSS
  accounting is approximate.
