# redis-benchmark-connect

## How to use

Clone the repo and build the application by running:
```bash
go build -o rbc .
```

Run `./rbc --help` for all options. Go 1.25 or newer is required.

## Classical and hybrid TLS handshakes

On Graviton4 or x86_64, point the client at an existing TLS endpoint, supply
its trusted CA, and use the same server, certificate and workload for both
runs. Configure the endpoint to allow the named group for each run and the
same TLS 1.3 cipher suite. The expected-suite option validates the actual
suite. The certificate must identify the hostname used with `--ip`.

```sh
host=redis.example.com
port=6380
ca=/path/to/redis-ca.pem
for group in X25519 X25519MLKEM768; do
  ./rbc --ip "$host" --port "$port" --caCertFile "$ca" --tls --tlsVersion 1.3 \
    --tls-groups "$group" --tls-expected-suite TLS_AES_128_GCM_SHA256 \
    --numConnections 1000 --print-percentiles 50,99,99.9,99.99 \
    --json-out-file "$group.json"
done
```

Each attempt opens one fresh TCP connection and closes it after optional
Redis setup. The loop above measures sequential churn. Add `--parallel
--parallelism 16` for a bounded connection storm. To measure session
resumption separately, add `--tls-resume` and choose new output filenames.
That mode permits tickets and sends a read-only PING on every connection so
the client can receive TLS 1.3 tickets. Check the actual full and resumed
counts. `--hello` adds a read-only HELLO 2. `--setCommand` writes the key
`redis-benchmark-connect`. For an ordinary plaintext run omit the TLS options.

Handshake timing starts after TCP connects and stops before Redis AUTH,
HELLO or SET. The summary and JSON include successful observation counts,
raw maxima, HDR percentiles, full handshakes per elapsed second, failures,
and nonempty one-second buckets from the last 60 seconds of handshake activity.
The whole-run aggregate includes older samples. Every connection in this
dedicated tool is a new dial to the configured endpoint. It does not discover
cluster shards or maintain a persistent workload pool. A mismatched group
fails during TLS; an AUTH error is counted separately after a successful
handshake. Runtime errors produce a nonzero exit status.

p99.9 needs 1,000 successful handshakes in the row and p99.99 needs 10,000.
Under-sampled percentiles print as N/A (JSON null). The client reports the
observed TLS version, group, suite and certificate key algorithm separately
from the request. With `--hello`, JSON also records the Redis version returned by the endpoint.
Record the TLS terminator version, instance
type, and client/server CPU usage alongside the JSON for comparisons.
Client-side `full_per_second` includes TCP setup, Redis commands and scheduling.

## OS Configuration

For large amount of connections need to configure the target OS to release open ports quicker:

```bash
sudo sysctl -w net.ipv4.tcp_fin_timeout=10
sudo sysctl -w net.ipv4.tcp_tw_reuse=1
```

in some cases the dollowing command is also bneeded on the client side to enable more file descriptors

```bash
ulimit -n 40960
```
The JSON `by_session_type` entries report independent counts, maxima and
percentiles for full and resumed handshakes, including within each second.
`verification_enabled` records client policy, and the observed connection
reports whether Go verified a certificate chain. Supply inventory information
with `--server-tls-library` to record the operator-reported TLS terminator
version separately from client observations.

To run the Redis interoperability test locally, build the benchmark and run
`python3 tests/named_groups.py ./rbc /path/to/redis-server`. The test generates
a temporary certificate, starts TLS-only loopback endpoints, and checks both
groups, parallel execution, resumption, errors and reported metadata.
