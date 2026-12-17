# otelsim: an OpenTelemetry simulator

otelsim is a ClickCannon data source that generates the telemetry of a
simulated system: the metrics, logs and traces of a set of services, the
cluster and hosts they run on, and the databases, brokers and model providers
they use.

- **It covers the specifications.** What it can emit is a catalog generated
  from the OpenTelemetry semantic conventions, their GenAI registry and the
  metadata of every Collector receiver: about 2,000 metrics, 44 events and
  126 span definitions, grouped into 73 units such as `kafka`, `postgresql`,
  `host`, `kubernetes`, `http`, `jvm` and `gen_ai`. A tool regenerates the
  catalog from new upstream releases and reports what changed.
- **Everything is listed, and everything can be switched.** The spec, a YAML
  file, lists every unit and under it every metric and event, all on. Switch
  off a unit, or single metrics of it.
- **The signals agree with each other.** A pod has the same name in its
  metrics, its logs and its spans. A log line written while serving a request
  carries that request's trace and span id. When PostgreSQL has an incident,
  its spans slow down and fail, its error log fills, its latency histograms
  shift and its saturation metrics climb, at the same time, and the web
  server in front logs 5xx responses for the routes that use it.
- **Runs are reproducible.** A spec, a seed and a time window always give the
  same data, whatever the number of threads and whichever way it is sent.
- **It is fast.** It writes through ClickCannon's native ClickHouse inserts
  (ch-go) or its OTLP exporter; see [Throughput](#throughput).

## Quick start

```sh
go build -o clickcannon .

./clickcannon otelsim init                    # writes otelsim.yaml: every unit and metric, all on
./clickcannon otelsim plan otelsim.yaml       # what it would generate
./clickcannon otelsim sample --unit kafka otelsim.yaml
./clickcannon otelsim sample --trace "POST /checkout" otelsim.yaml
```

None of these sends anything anywhere. To run it, give ClickCannon a
configuration with the `otelsim` section enabled and a sink:

```yaml
# config.yaml
app:
  log_level: info
  log_to_console: true
otelsim:
  enabled: true
  spec: otelsim.yaml
  create_tables: true        # create the database and ClickStack's tables if missing
insert:
  enabled: true
  threads: 4
  batch_size: 100000
  clickhouse:
    address: localhost:9000
    database: otelsim
```

```sh
./clickcannon --config config.yaml
```

With the default spec this writes the last 24 hours (about 44 million rows)
and then keeps going in real time until it is interrupted.

## The spec

The spec says *what* to simulate. `clickcannon otelsim init` writes the
default one, with comments; [otelsim.default.yaml](../../otelsim.default.yaml)
is the same file. The path of the spec goes in `otelsim.spec`; a run without
one uses the default spec.

### Units, metrics and events

A **unit** is something you would switch on or off as a whole: a database, a
broker, the host metrics, a language runtime, a group of application
conventions. Each unit lists its metrics and events.

```yaml
defaults:
  units: true      # what happens to a unit that is not listed
  metrics: true    # ... and to a metric or event not listed under its unit

units:
  kafka:
    enabled: true
    metrics:
      kafka.brokers: true
      kafka.consumer_group.lag: true
      kafka.partition.current_offset: false     # one metric off
      ...
  mysql:
    enabled: false                               # a whole unit off
    metrics:
      ...
```

- To run only a few units, set `defaults.units: false` and `enabled: true` on
  the ones you want. A spec does not have to list everything: what it leaves
  out follows `defaults`.
- `clickcannon otelsim describe <unit>` prints a unit's metrics, their
  attributes and allowed values, and its events; without a unit it lists the
  units.
- A unit can also take `instances: N` (how many independent database servers,
  clusters and so on to simulate; units that live on the simulated cluster,
  such as `host` or `jvm`, take their instances from it) and
  `interval: 15s` (report this unit's metrics more or less often than the
  rest).
- Everything is on by default with one exception. Twelve metrics exist
  upstream in two forms, the second behind a feature gate; the second form is
  listed as `<name>@v1` and switched off. Switched on, the metric is reported
  in both forms under the one name, as a collector with the gate enabled
  does.
- Whole signals can be switched under `signals:` (`metrics`, `traces`,
  `logs`).

### Time

```yaml
time:
  backfill: 24h     # history to write before going live: "24h", "7d", "0"
  live: true        # then keep generating in real time
  interval: 1m      # how often every metric is reported
  # end: "2026-12-01T00:00:00Z"   # end of the backfill window; default: now
```

The backfill is written as fast as the sink accepts it. Set `end` together
with a `seed` to regenerate exactly the same data later. The window ends on
the second that `end` names, or the current one, and is a whole number of
`interval`s long, so the shortest backfill is one interval; a shorter one is
refused.

### Load

Every user request is one trace, and every metric that follows load rises
and falls with the request rate.

```yaml
load:
  rps: 5          # mean user requests per second
  diurnal: 0.5    # day/night swing: 0 is flat
  weekly: 0.25    # how much quieter weekends are
  peak_hour: 14   # hour of the day (UTC) when traffic peaks
  noise: 0.12     # slow random drift around the daily curve
```

`rps` is the main volume control for traces and logs. Metric volume is set
by the number of time series (units, `world.nodes`, `instances`) and by
`time.interval`.

### World

```yaml
world:
  cluster: prod-eu-west-1
  environment: production
  cloud:
    provider: aws     # aws | gcp | azure
    region: eu-west-1
  nodes: 4
```

Pods, hosts and infrastructure instances are spread over the nodes, and
their names follow the cloud provider's conventions.

### Incidents

An incident disturbs part of the system for a while, in every signal at
once.

```yaml
incidents:
  - name: "postgresql slow queries"
    start: "-5h"         # relative to the end of the backfill window, or RFC 3339
    duration: 25m
    every: 8h            # optional: repeat
    target: postgresql   # a unit, a service, an external dependency, a node, or "*"
    latency: 6           # times slower
    errors: 0.03         # added failure ratio
    saturation: 0.85     # 0 to 1: how full queues, pools and memory get
    load: 1.5            # optional: times the traffic
```

Delete the list for an uneventful run.

The default spec has five: slow queries on PostgreSQL, an outage of the
payment provider, Redis under memory pressure, and lock contention on SQL
Server and on Oracle. What each of the three knobs does to a unit is told at
the top of its overlay. For the relational databases (PostgreSQL, MySQL,
SQL Server, Oracle) `saturation` is what makes sessions queue for locks:
while it lasts, the receiver's `db.server.query_sample` events show the
sessions that wait (for whom, since when, for which lock) and the session
they wait for, which a receiver does not report otherwise; `errors` brings
deadlocks into the server's log and its counters, and `latency` makes the
statements slow in the top-queries events as it does on the spans.

### Topology

The services and how they call each other. The built-in topology is an
online shop: fourteen services in five languages, seven kinds of database,
two brokers and two model providers. To simulate something else, write the
built-in one out and edit it:

```sh
./clickcannon otelsim init --topology topology.yaml
```

```yaml
services:
  - name: checkout-service
    namespace: shop
    language: java            # go | java | dotnet | nodejs | python
    replicas: 3
    version: 2.31.0
    operations:
      - name: POST /checkout   # "METHOD /route" is HTTP, "package.Service/Method" is gRPC
        weight: 4              # share of user traffic; entry operations only
        latency: 6ms           # the operation's own time; its steps come on top
        errors: 0.002          # the operation's own failure ratio
        logs: ["checkout started for cart {cart_id}"]
        steps:
          - call: inventory-service/POST /reserve
          - db: {system: postgresql, namespace: orders, collection: orders,
                 operation: INSERT, statement: "INSERT INTO orders (...) VALUES (...)", latency: 4ms}
          - publish: {system: kafka, destination: orders.created}
          - {http: {method: POST, url: "https://api.paylane.example/v1/charges", latency: 180ms}, probability: 0.9}
          - genai: {operation: chat, provider: anthropic, model: claude-sonnet-4-5, input_tokens: 900, output_tokens: 250}
          - internal: validate-cart
      - name: orders.created process
        consume: {system: kafka, destination: orders.created, group: fulfilment}
```

A step is a call to another service's operation, a database statement, a
message published, a model call, a call to an external HTTP API or an
in-process span; `probability` and `count` say how often it runs, and a step
can have `steps` of its own. The topology also decides which infrastructure
exists: a `postgresql` step makes PostgreSQL servers and the `db` client
metrics, a `kafka` publish makes topics and consumer groups.

### Overlays

How one unit behaves (which values its attributes take, how each metric
moves, which log lines it writes) is described by an **overlay**. Units
without one are planned by heuristics from each metric's instrument, unit of
measure and name. 65 of the 73 units have one; of the rest, `db`, `http` and
`rpc` are computed from the topology and the others (`a2a`, `aws`, `cli`,
`graphql`, `exception`) define no metrics. To change or add one, see
[overlays.md](overlays.md).

### Limits

```yaml
limits:
  series_per_metric: 48    # most attribute combinations one metric reports for one entity
  max_series: 2000000      # a run whose plan has more time series than this stops before writing
```

## Running

The `otelsim` section of ClickCannon's configuration says *how* to run a
spec. Every option is documented in [example.yaml](../../example.yaml).

| Option | Default | |
|---|---|---|
| `enabled` | `false` | |
| `spec` | the default spec | path of the spec |
| `threads` | 4 (or the CPU count if less) | generator threads; the data does not depend on it |
| `block_rows` | 8192 | rows collected per table before they are handed to the sink |
| `create_tables` | `false` | create the database and tables if missing (native only) |
| `retention` | none | how long ClickHouse keeps the rows of the tables `create_tables` creates, such as `7d` (native only) |
| `tables.*` | `otel_logs`, `otel_traces`, `otel_metrics_gauge`, `otel_metrics_sum`, `otel_metrics_histogram` | table names (native only) |
| `live.lag` | `2s` | how far behind the clock live data is written |
| `live.flush_interval` | `1s` | how often live rows are handed to the sink |
| `progress_interval` | `10s` | how often progress is logged |
| `drain_timeout` | `2m` | how long the sink gets to send what is left when the run stops |
| `catalog` | built in | a catalog directory to use in place of the built-in catalog |

`app.data_type` is not used by an otelsim run, and `disk` and `generate`
must be off. `metric_gen` and `user` can run beside it.

### Into ClickHouse

With `insert.enabled: true` the rows go straight into ClickHouse over the
native protocol, as in the quick start. The tables are ClickStack's (which
are also the OpenTelemetry Collector's ClickHouse exporter's): one for logs,
one for traces and one each for gauges, sums and histograms.
`create_tables: true` creates them. Existing tables are used as they are;
otelsim reads each table's column types first and stops with an explanation
if a table cannot hold the data.

Each of the five tables has its own queue and its own set of insert
workers: `insert.threads: 4` means four connections per table.

The account otelsim logs in with needs `INSERT` on the tables. To create
what is missing it also needs `CREATE TABLE`, and `CREATE DATABASE` if the
database itself is missing. It asks only for what is not there, so an
account that may do nothing but insert is enough once the tables exist. It
never reads the data and needs no `SELECT`:

```sql
CREATE USER otelsim IDENTIFIED WITH sha256_password BY '...';
GRANT CREATE DATABASE, CREATE TABLE, INSERT ON otelsim.* TO otelsim;
```

The tables that `create_tables` creates keep their rows for good, since
backfilled data would otherwise expire, unless `retention` says how long to
keep them:

```yaml
otelsim:
  create_tables: true
  retention: 7d           # or 36h, 90m; left out or "0", rows are kept for good
```

Each table then gets a TTL on its timestamp, and ClickHouse deletes data as
it passes that age. It deletes a part at a time and the tables are
partitioned by day, so rows can stay up to a day or so longer.

- Only tables that a run creates get the retention. A table that already
  exists keeps what it has: if that differs, the run logs a warning with the
  table's own TTL and the statement that would change it
  (`ALTER TABLE ... MODIFY TTL ...`), for you to run if that is what you
  want.
- A backfill that starts further back than the retention writes rows that
  ClickHouse then deletes. The run warns about that as well.

### Over OTLP

With `otel.enabled: true` the same rows are sent as OTLP, over gRPC or HTTP,
to a collector:

```yaml
otelsim:
  enabled: true
  spec: otelsim.yaml
otel:
  enabled: true
  protocol: grpc          # or http
  url: localhost:4317
  insecure: true
  threads: 4
  batch_size: 10000
```

Attributes travel as their types (an integer status code, a boolean, an
array of strings), and what a collector with the ClickHouse exporter then
stores is row for row what the native path writes. If both `insert` and
`otel` are enabled, OTLP is used.

### Dry run

With neither sink enabled, everything is generated and counted and nothing
is sent: a way to measure the generator, or to check a spec at full length.

### Live

With `time.live: true` the run continues after the backfill. Each second of
simulated time is generated once it is over, plus `live.lag`, so every
timestamp is in the past and nothing arrives out of order by more than the
lag. Rows are handed to the sink every `live.flush_interval`.

Rows inserted natively only become visible when their INSERT ends, and at
live rates an INSERT can take a long time to reach `insert.batch_size`. A
live run therefore ends each INSERT after 5 seconds; set
`insert.batch_max_age` to choose another age.

### Stopping and starting again

The first interrupt (Ctrl-C or SIGTERM) stops generation and sends what has
been generated; a second one stops at once.

A run does not look at what the tables already hold:

- Running the same spec twice over overlapping periods writes those periods
  twice.
- To continue an earlier run without overlap, start with `time.backfill` set
  to the length of the gap (or `0` for live only).
- A live run starts at the current second, and a second is only written once
  it is over. A run with `time.backfill: 0` that starts after another has
  stopped therefore writes nothing the other wrote; the time in between
  stays empty. In the same way a run whose `time.end` is the second a live
  run started at stops exactly where that one begins.
- Cumulative counters start at zero when a run starts, as they do when the
  process they describe restarts.
- Traces that are still in flight when the backfill window ends are written
  to their end, with their logs, so spans and logs can end a little after
  the window. Metrics never do.

### When the sink fails

What cannot be sent is not sent twice. An INSERT that the server fails (it
ran out of memory, it restarted, the connection broke) may have been kept in
part, so sending its rows again could write some of them twice; an OTLP
batch is retried five times and then given up. Either way the run goes on,
logs a warning when it happens (`insert worker failed, restarting` with the
rows that INSERT had been given, or `export failed, dropping batch`), and at
its end says how much may be missing and exits with status 1:

```
level=ERROR msg="otelsim error" err="the sink failed 3 times and those sends were not repeated: up to 412000 of the 47338212 rows generated are missing (see the warnings above for the cause)"
```

A run that ends without that error delivered every row it generated. To
repair one that did not, write the same window again into empty tables: with
a seed and `time.end` set it is the same data. Smaller INSERTs
(`insert.batch_size`) put fewer rows at risk in each.

A sink that is merely slow loses nothing: the generators wait for it.

### Reproducible runs

Everything generated is a function of the spec, the seed and the time, never
of the wall clock or of scheduling. The seed is `seed` in the spec, else
`app.seed`, else ClickCannon's run id (different every run). With a seed and
`time.end` set, the same data comes out again, with any number of threads,
natively or over OTLP.

### Values from the environment

The configuration file and the spec file can take values from environment
variables, so one file serves every deployment and a password need not be
written into it:

```yaml
insert:
  clickhouse:
    address: "${CLICKHOUSE_ADDRESS}"              # the run stops if it is not set
    password: "${CLICKHOUSE_PASSWORD:-}"          # empty if it is not set
    database: "${CLICKHOUSE_DATABASE:-otelsim}"   # otelsim if it is not set or empty
    secure: ${CLICKHOUSE_SECURE:-true}
```

- `${NAME}` is replaced by the variable's value. If the variable is not set
  the file is refused, with an error that names the variable and the line.
- `${NAME:-default}` uses the default when the variable is not set or empty.
- `$${` stands for the two characters `${` themselves.
- Quote a reference whose value is text, as above. A reference that is the
  whole of a quoted value takes any text: spaces, quotes, `#`, `:`. Anywhere
  else (unquoted, or beside other text) the value may only hold letters,
  digits and `_ . / ~ + - : @ % =`, and anything else is refused, because
  it could change what the rest of the line means.
- An unquoted value is read as YAML reads it: `5` is a number and `true` a
  boolean, which is what a setting such as `threads` or `secure` needs.
- Comment lines are left alone.

`otelsim upgrade` rewrites a spec, so it refuses one that has references:
upgrade a copy without them.

## Docker

The `otelsim` target of the [Dockerfile](../../Dockerfile) is an image that
runs otelsim into ClickHouse and takes its settings from the environment:

```sh
docker build --target otelsim -t clickcannon-otelsim .

docker run --rm \
  -e CLICKHOUSE_ADDRESS=my-service.clickhouse.cloud:9440 \
  -e CLICKHOUSE_PASSWORD \
  clickcannon-otelsim
```

(`-e NAME` without a value passes the variable on from the shell.) That
creates the database `otelsim` and ClickStack's five tables in it if they
are missing, with a retention of seven days, and writes live from then on:
every unit, metric and signal of the default spec, at 500 user requests a
second, with every metric reported every 10 seconds. That is about 18,000
rows a second on average, from some 10,000 at night to 26,000 at the
afternoon peak (UTC): roughly 1.5 billion rows and 80 GiB of disk a day.

| Variable | Default | |
|---|---|---|
| `CLICKHOUSE_ADDRESS` | (required) | `host:port` of the native protocol: 9440 with TLS, 9000 without |
| `CLICKHOUSE_SECURE` | `true` | TLS |
| `CLICKHOUSE_USER` | `default` | |
| `CLICKHOUSE_PASSWORD` | empty | |
| `CLICKHOUSE_DATABASE` | `otelsim` | created if it is missing |
| `OTELSIM_TABLE_LOGS` | `otel_logs` | table names |
| `OTELSIM_TABLE_TRACES` | `otel_traces` | |
| `OTELSIM_TABLE_METRICS_GAUGE` | `otel_metrics_gauge` | |
| `OTELSIM_TABLE_METRICS_SUM` | `otel_metrics_sum` | |
| `OTELSIM_TABLE_METRICS_HISTOGRAM` | `otel_metrics_histogram` | |
| `OTELSIM_CREATE_TABLES` | `true` | create the database and the tables if they are missing |
| `OTELSIM_RETENTION` | `7d` | how long ClickHouse keeps the rows of the tables this creates; `0` keeps them for good |
| `OTELSIM_RPS` | `500` | user requests a second, on average over a day: about 12 spans and 20 log records each |
| `OTELSIM_INTERVAL` | `10s` | how often every metric is reported |
| `OTELSIM_BACKFILL` | `0` | history to write first, such as `7d` |
| `OTELSIM_LIVE` | `true` | keep writing in real time |
| `OTELSIM_END` | when the run starts | where the backfill ends (RFC 3339) |
| `OTELSIM_SEED` | `otelsim` | decides the simulated system: the same seed gives the same hosts, pods and services |
| `OTELSIM_SPEC` | `/etc/clickcannon/spec.yaml` | the spec to run |
| `OTELSIM_THREADS` | `0` | generator threads; 0 is four, or the number of CPUs if that is less |
| `OTELSIM_INSERT_THREADS` | `4` | connections per table |
| `OTELSIM_INSERT_BATCH_SIZE` | `100000` | the most rows in one INSERT |
| `OTELSIM_LOG_LEVEL` | `info` | |

The two files behind this are
[docker/otelsim/config.yaml](../../docker/otelsim/config.yaml) and
[docker/otelsim/spec.yaml](../../docker/otelsim/spec.yaml), at
`/etc/clickcannon` in the image. The spec sets only the seed, the time and
the load, and everything else is as in the default spec.

### Running it

- Run one container per database. Two with the same seed write the same
  simulated system twice.
- The container runs as an unprivileged user (uid 65532), has no shell and
  writes nothing to disk, so its root filesystem can be read-only.
- Live, at the default load, it uses about a tenth of a CPU and 1.2 GiB of
  memory.
- `docker stop` (SIGTERM) ends it cleanly: it sends what it has generated,
  which takes a second or two, and exits with status 0.
- When it starts again it carries on from that moment. The time it was away
  stays empty, and cumulative counters start again from zero, as they do
  when the process they describe restarts.

### History

The image writes no history: a container is restarted now and then, a run
does not look at what the tables already hold, and each start would write
the same history again. To load some, run the image once more beside the
live container, as a job that ends:

```sh
docker run --rm \
  -e CLICKHOUSE_ADDRESS=my-service.clickhouse.cloud:9440 \
  -e CLICKHOUSE_PASSWORD \
  -e OTELSIM_BACKFILL=7d -e OTELSIM_LIVE=false \
  -e OTELSIM_END=2026-12-17T11:42:50Z \
  clickcannon-otelsim
```

`OTELSIM_END` is where the history stops. Give it the time the live
container started at, which is `backfill_to` in the `planned` line of its
log, and the two meet with no gap and no overlap.

The history is written as fast as ClickHouse takes it, and a day of the
default load is about 1.5 billion rows. A history run uses the CPUs it is
given and about 3 GiB of memory: on two CPUs it generates some 700,000 rows
a second, a day in a little over half an hour. With the retention at seven
days, the oldest hours of a seven-day history are the first that ClickHouse
deletes, and the run says so in a warning.

### A spec or a configuration of your own

The variables cover how a run is set up. To change what is simulated
(switch units or metrics off, add incidents, another topology), write the
whole spec out, edit it and mount it:

```sh
docker run --rm clickcannon-otelsim otelsim init -o - > my-spec.yaml

docker run --rm \
  -v "$PWD/my-spec.yaml:/config/spec.yaml:ro" -e OTELSIM_SPEC=/config/spec.yaml \
  -e CLICKHOUSE_ADDRESS=my-service.clickhouse.cloud:9440 -e CLICKHOUSE_PASSWORD \
  clickcannon-otelsim
```

A spec written by `init` asks for 24 hours of history and 5 requests a
second and has no seed, which is not what a container that restarts should
run. Give it the `seed`, the `time` section and the `load.rps` of
[docker/otelsim/spec.yaml](../../docker/otelsim/spec.yaml) and the variables
above keep working. The file has to be readable by uid 65532.

For anything else, such as sending OTLP to a collector, mount a
configuration of your own over `/etc/clickcannon/config.yaml`.

The commands work in the image as well, and read the same variables:

```sh
docker run --rm clickcannon-otelsim otelsim plan /etc/clickcannon/spec.yaml
docker run --rm -e OTELSIM_RPS=50 clickcannon-otelsim otelsim plan /etc/clickcannon/spec.yaml
```

## Commands

`clickcannon otelsim <command>` works on a spec and sends nothing.

| Command | |
|---|---|
| `init [-o file] [--topology file] [--force]` | write the default spec, and optionally the built-in topology |
| `validate [spec] [--strict]` | check a spec against the catalog and plan it; `--strict` fails on warnings |
| `describe [unit]` | list the units, or print one unit's metrics, attributes and events |
| `plan [spec] [--silent]` | units, instances, time series and rows per second a spec would generate |
| `sample [spec] --unit <unit>` | print some of a unit's metrics, log lines and events |
| `sample [spec] --trace <name>` | print one trace and the logs written in it (`--failed` for one with an error) |
| `upgrade <spec> [--check]` | add units, metrics and events a newer catalog brings; keeps the spec's choices |

All of them take `--catalog <dir>` (use another catalog), and the planning
ones `--overlays <dir>`, `--seed` and `--now <time>`.

## What is generated

**Metrics.** Every enabled metric of every enabled unit, as a gauge, a
cumulative sum or an explicit-bucket histogram, with its upstream name,
unit of measure, description, instrumentation scope and attributes. Each
series has a model: a level that follows load, a rate, a ratio, a share of a
total, a distribution, a state. Related metrics agree (parts add up to
their total, a utilisation is its usage over its limit, a counter and its
twin move together), and the application metrics (`http.server.request.duration`,
`db.client.operation.duration`, `messaging.*`, `gen_ai.*`, ...) are computed
from the same topology and load as the traces.

**Traces.** One trace per user request, following the topology: server,
client, producer, consumer and internal spans with the attributes the
semantic conventions define for HTTP, gRPC, each database system, each
messaging system and GenAI calls, the instrumentation scope of the service's
language, span links from consumers to producers, and exception events on
failed spans. Latency is log-normal per step. A failed step fails the
operation it is part of 85 times in 100, and so on up to the user's request;
the rest the caller handles, with a warning in its log, and answers as if
nothing had happened.

**Logs.** Three kinds, all in the logs table: lines written by services
while handling a request (with the trace and span id, in the format of the
service's language), lines written by infrastructure (an NGINX access log,
PostgreSQL's server log, ...) and the events of the catalog (records with an
`EventName`).

Three things to know when reading the data:

- What a database receiver reports about statements is about the statements
  the services run: a statement has the same text and id in the server's
  log, in the receiver's events and on its db spans (the events carry it
  obfuscated, as the receivers do). Top queries, plans and procedures come
  at each collection, once a minute, with that minute's executions, rows
  and time; query samples show what sessions are doing at that moment.
- Infrastructure metrics and logs agree with the traces statistically, not
  request by request: PostgreSQL's commit counter follows the same load
  curve as the spans that hit PostgreSQL, but is not a count of them, and a
  502 in the NGINX access log is for a route that is failing in the traces
  at that moment, not for one particular trace.
- Traces cover what a topology can express (HTTP, gRPC, databases,
  messaging, GenAI, external HTTP, in-process work). Span definitions of the
  catalog outside that (cloud SDK calls, CI/CD pipelines, ...) are listed by
  `describe` but not generated.

## Keeping up with the specifications

The catalog is data generated from three upstream sources, pinned in
`internal/otelsim/catalog/data/lock.yaml`:

| Source | What it gives |
|---|---|
| `open-telemetry/semantic-conventions` | metrics, events, spans, entities and attributes of the conventions |
| `open-telemetry/semantic-conventions-genai` | the GenAI and MCP conventions |
| `open-telemetry/opentelemetry-collector-contrib` | every receiver's `metadata.yaml`: the metrics real pipelines emit for Kafka, PostgreSQL, hosts, Kubernetes, ... |

```sh
go run ./cmd/otelsim-sync                  # newest upstream releases
go run ./cmd/otelsim-sync --check          # exit 1 if upstream has moved on; writes nothing
go run ./cmd/otelsim-sync --semconv v1.46.0 --contrib v0.167.0 --genai v0.1.0
go run ./cmd/otelsim-sync --pinned         # regenerate from the versions in lock.yaml
```

The sync downloads the releases, rewrites the catalog, prints a report
(versions, new and removed source groups, metrics added, removed and changed
in each) and regenerates `otelsim.default.yaml`. It works offline from files
with `--semconv-file`, `--genai-file` and `--contrib-dir`. Set
`GITHUB_TOKEN` to avoid GitHub's anonymous rate limit.

`.github/workflows/otelsim-sync.yml` runs it every Monday and opens a pull
request with the report when anything changed.

What happens to new things:

- A **new metric** in an existing unit is planned by the unit's overlay
  defaults or by heuristics, and is on.
- A **new receiver or convention namespace** becomes a unit of its own,
  named after it, in the category `other`, until
  `internal/otelsim/catalog/unitmap.yaml` places it.
- A **renamed or removed** metric disappears; if an overlay still names it,
  `validate` and the tests say so.
- Your own spec keeps working: what it does not list follows its `defaults`.
  `clickcannon otelsim upgrade my-spec.yaml` adds the new entries to the
  file, keeping every choice in it, and reports what it added.

To try a newer catalog without rebuilding, sync into a directory of your own
and point `otelsim.catalog`, or the commands' `--catalog`, at it:

```sh
go run ./cmd/otelsim-sync --out my-catalog/data --spec-out ""
./clickcannon otelsim upgrade --catalog my-catalog/data my-spec.yaml
./clickcannon otelsim plan --catalog my-catalog/data my-spec.yaml
```

A `unitmap.yaml` beside the data directory (`my-catalog/unitmap.yaml`)
replaces the built-in unit map.

## Throughput

Measured with the default spec, whose 24 hours are 43.8 million rows (9.8
million log records, 5.0 million spans and 29.0 million metric points of
20,286 time series): 27 GiB uncompressed, 1.1 GiB on disk in ClickHouse.
The machine has 16 cores with two threads each (Xeon Platinum 8581C).

| Sink | `otelsim.threads` | Rows per second |
|---|---|---|
| Dry run (generation only) | 4 | 2.4 million |
| | 8 | 4.5 million |
| | 16 | 7.2 million |
| | 32 | 8.6 million |
| Native inserts, ClickHouse 27.1 on the same machine | 4 | 1.6 million |
| | 16 | 1.9 million |
| Native inserts, ClickHouse Cloud | 16 | 1.25 million |
| OTLP/gRPC, a local collector that discards what it receives | 16 | 2.1 million |
| OTLP/HTTP, the same | 16 | 1.9 million |

The native runs used four connections per table (`insert.threads: 4`), the
OTLP runs four workers per signal (`otel.threads: 4`) and batches of 10,000.
Every one of them delivered every row it generated. Behind a collector that
writes to ClickHouse, the collector is the limit.

Generation scales with `otelsim.threads` until the sink is the limit; the
`progress` log line shows `queued_blocks`, which stays near zero while the
sink keeps up. Memory grows with the threads: a dry run takes about 1.2 GB
with 4 threads, 4 GB with 16 and 8.5 GB with 32, and a run into a sink
3 to 7.5 GB.

In live mode the rate is whatever the spec describes. The default spec is a
small system: 5 requests a second and a metric interval of a minute, about
510 rows per second at mean load. Raise `load.rps`, `world.nodes` or unit
`instances`, or lower `time.interval`, for more: with `load.rps: 500` and
`time.interval: 10s` the same system writes a steady 16,000 rows per second
live, on the default four threads.

## Tests

`go test ./...` covers the catalog, the planner, the generators, the sinks
and the commands. The tests against a real server (the insert workers', and
those of the tables' retention) are skipped unless one is named:

```sh
CLICKCANNON_TEST_CLICKHOUSE=127.0.0.1:9000 go test ./internal/insert/ ./internal/otelsim/...
# optional: CLICKCANNON_TEST_CLICKHOUSE_USER, _PASSWORD, _SECURE=true
```

Each of those tests creates and drops a database of its own.
