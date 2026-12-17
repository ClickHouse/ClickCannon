# otelsim: design

How otelsim is put together, and why. For how to use it see
[README.md](README.md); for how a unit's behaviour is described see
[overlays.md](overlays.md).

## What it has to do

1. Emit **everything the OpenTelemetry specifications define** that can be
   emitted as a metric, a log or a span, and keep up as they change.
2. Let a person **choose** what is emitted, at the level of a logical unit
   (Kafka) and of a single metric, from a file that lists everything.
3. Produce data that is **reasonably realistic for each signal**, and
   consistent between signals.
4. Write it **fast**, natively into ClickHouse or over OTLP, as a backfill
   and then live.

It is built as an extension of ClickCannon, which already had what (4)
needs: ch-go column blocks, pooled and reused; insert workers that stream
them over the native protocol; an OTLP exporter; its own metrics.

## The pieces

```
 upstream releases                      hand-written
 ─────────────────                      ────────────
 semantic-conventions ─┐                unitmap.yaml   which groups form a unit
 semconv-genai ────────┼─ specsync ──▶  overlays/*.yaml how a unit behaves
 collector-contrib ────┘     │          topology.yaml  services and their calls
                             ▼
                    catalog (data/*.yaml, lock.yaml)
                             │
        spec (otelsim.yaml) ─┤
                             ▼
   world ───────────────▶  plan  ──────────────▶  engine  (metrics, logs)
   cluster, pods, load,    series, models,        tracesim (traces, their logs)
   incidents               log sources                 │
                                                       ▼
                                             sink: five tables' blocks
                                              │                  │
                                   insert workers (ch-go)   OTLP exporter
```

| Package | Role |
|---|---|
| `internal/otelsim/catalog` | The definitions: groups (one per upstream source file), units, metrics, events, spans, entities, attributes. Generated data plus the hand-written unit map. |
| `internal/otelsim/specsync`, `cmd/otelsim-sync` | Builds the catalog from upstream releases and reports what changed. The only code that uses the network. |
| `internal/otelsim/spec` | The scenario file: parse, check against the catalog, render with every unit listed, upgrade. |
| `internal/otelsim/world` | The simulated system: cluster, nodes, pods, infrastructure instances, the load curve, incidents, the service topology. |
| `internal/otelsim/plan` | Turns spec, catalog and world into time series with models, log sources and events. |
| `internal/otelsim/engine` | Steps the planned metric streams and log sources through time. |
| `internal/otelsim/tracesim` | Generates requests as traces, and the logs written while serving them. |
| `internal/otelsim/sink` | Column blocks in the shape of the five tables, pools, queues, table layouts and definitions. |
| `internal/otelsim` | The run: configuration, threads, live pacing, progress, and the `clickcannon otelsim` commands. |
| `internal/otelsim/rnd`, `kv` | Deterministic randomness; the attribute pair type. |

## Catalog and sync

The specifications are data, so the catalog is data too. `otelsim-sync`
reads three upstream sources at pinned release tags:

- the **resolved registry** of the semantic conventions (`registry-dev.yaml`,
  attached to each release from v1.46.0 on), where every reference is
  already expanded, so no Weaver install is needed;
- the same for the **GenAI** conventions, which live in a repository of
  their own;
- every receiver's and scraper's **`metadata.yaml`** in collector-contrib,
  streamed out of the release archive. This is where product metrics live,
  with the names real pipelines emit.

It writes one YAML file per source group under `catalog/data/groups/` and a
`lock.yaml` with each source's version, URL and digest. The output is
deterministic, so a sync with nothing new changes no file, and a pull
request shows exactly what upstream changed. The data is embedded in the
binary; a directory can be used in its place at run time.

Deprecated definitions are dropped. A metric that upstream defines twice
under one name (its current form and a feature-gated one) is kept as two
entries, `name` and `name@v1`, the second off by default.

Everything that needs judgement is kept out of the generated data:

- `unitmap.yaml` says which groups form a unit and where the unit belongs.
  A group it does not mention becomes a unit named after itself, which is
  how a new receiver appears after a sync with no edit.
- Overlays say how a unit behaves.

So a sync never overwrites hand-written work, and hand-written work never
blocks a sync: at worst an overlay names a metric that is gone, which the
plan reports as a warning and the tests as a failure.

## Spec

The spec is rendered from the catalog with every unit, metric and event
listed and enabled, grouped by category, with comments. Parsing is strict:
an unknown key is an error, and a unit or metric the catalog does not know
is reported. What a spec does not list follows its `defaults`, so an old
spec keeps working with a new catalog, and `upgrade` adds the new entries
without changing any existing choice.

The spec holds what to simulate. How to run it (threads, tables, sink) is in
ClickCannon's configuration, so one spec can be dry-run, inserted natively
and sent over OTLP unchanged.

## World

Every signal is derived from one model of the system, which is what keeps
them consistent.

- A cluster of `nodes`, each with a capacity; the services' pods and the
  infrastructure instances are placed on them. Names, addresses and ids are
  hashes of the seed and the thing's name, so they are stable and the same
  everywhere.
- **Load**: requests per second as a function of time: the mean, a daily
  curve, a weekly dip and slow noise.
- **Actors**: every service, instance and external dependency is an actor
  whose state at a time `t` is a sample: activity (load), latency factor,
  added error ratio and saturation. Incidents change the samples of their
  targets for their duration, with a ramp at either end. An actor can also
  follow requests it does not serve itself (`World.Following`): a web
  server or a load balancer is as slow and as failing as the requests
  users make are at that moment, by the same arithmetic (`Eval` over an
  operation's terms) that gives the application metrics their latency and
  errors. One route of it follows that route's operation alone.
- The **topology**: operations, their steps, latencies and error ratios.
  From it the world also derives how often each operation and each
  downstream call runs per user request.

## Plan

Planning decides, once, before anything is generated:

- which entity reports a metric (a pod, a node, a table, a topic) and so
  which resource it has;
- which attribute combinations exist, within `limits.series_per_metric`;
- the model of each series: its kind (constant, level, ratio, rate, uptime,
  timestamp, age, state, share, share of a rate, distribution), its size,
  how strongly it follows load, its noise, and what an incident does to it:
  a role (errors, latency, saturation) that multiplies it, and a surge that
  an incident adds or takes away;
- the bucket boundaries of each histogram: the ones the semantic
  conventions advise for the metric, or a list fitted to what it observes.
  They are decided once for the metric, as an instrument's are: a rule can
  give some series another median (a "case"), not other buckets.

Three layers decide, the most specific first:

1. **The topology**, for the application conventions (`http`, `rpc`, `db`,
   `messaging`, `gen_ai`, ...). Their series are computed from the same
   operations, call rates, latencies and error ratios as the traces, so an
   HTTP latency histogram and the HTTP spans describe the same traffic.
2. **An overlay**, if the unit has one: entities, attribute values, a rule
   per metric, log lines, event contents.
3. **Heuristics**, for everything else, from the metric's instrument, unit
   of measure, name and attributes. A metric a sync adds is emitted sensibly
   with no further work.

A number can be for each call the services make of a unit, and for those
calls by how they end (`per: calls`, `failures`, `successes`). The share
that fails while nothing is wrong is the one the traces have: the error
ratios of the steps that call the unit, weighted by how often they run; for
a unit nothing calls, its overlay's `usual_failures`, or else the share of
the users' requests that fails. With a usual ratio `u` and an incident's
added ratio `a` the failures are the calls times `u + a(1 - u)` and the
successes the rest (`failScale`), so the two add up to the calls at every
moment, and a web server's lines by status agree with the spans by status.
A line about one route follows that route's own operation.

Not every instance of a unit is alike: a rule's cases and a log line's
`when` tell them apart (the primary, the controller) by an attribute or by
the instance's number, for the whole run. And a receiver's quirk can be
kept: a sum that is declared to only go up and really reports a reading is
written that way when its rule says `not_monotonic`, and the checks that
counters never decrease leave it out.

Attribute values are chosen to be of the attribute's type and written in
the form an OTLP round trip gives them (`catalog.Canonical`), and the plan
warns about values that are not. An attribute the definitions call
conditional or opt-in is on a metric only when an overlay says what it
holds. The plan also lints overlays: an entry that matches nothing, a rule
for a metric the topology decides, a median its buckets do not hold: each
is a warning, never silently ignored.

What a database or a web server writes about the work it does comes from
the topology too. A log line or an event can be written about the
statements the services run or the requests users make: which ones (only
writes wait for a lock), in whose words (a server logs the statement the
client sent; a collector receiver reports it obfuscated, as
`plan/obfuscate.go` reproduces), with what belongs to each (a plan for its
table, the calls, rows and time it has in a minute). So a statement in a
slow-query log, in a receiver's top-queries event and on a db span is the
same statement, under the id each of them gives it (a PostgreSQL query id,
an Oracle SQL_ID, a SQL Server query hash as its receiver encodes it). The
plan knows the figures at mean load; a record makes of them what its moment
had (below), so a report and the spans agree in what an hour adds up to. An
event can have several rules, each a source of its own: what is usual, and
what an incident brings on (the sessions that wait for a lock and the one
they wait for, which a receiver only reports while there is a queue).

A source has a rate, or it is on a timer (`every`, `at`): what a receiver
collects on an interval and what a job does by the clock come at fixed
moments, whatever the load.

Whose name a record carries follows how the real thing reports. A unit a
receiver scrapes has the receiver's resource on its metrics and, on its log
lines, the name whoever ships the log file gave it. A unit the semantic
conventions define reports through an SDK, so its metrics, events and log
lines share one service identity. A simulated service's own logs, metrics
and spans share the service's resource.

The result is a list of **streams** (the series one emitter reports for one
scope, on one interval), **log sources** and **events**, with a count of
series checked against `limits.max_series`.

## Generation

Each generator thread walks simulated time one second at a time.

- **Metrics.** A stream is stepped when its interval is due, at a phase of
  its own, so reports are spread over the interval as real scrapes are.
  Each series has its own random stream. A level is its base scaled by
  load, noise and incident; a counter adds the rate integrated over the
  interval and is written as a cumulative sum with the run's start as its
  start time; a histogram draws how many observations arrived the way a
  counter of events draws its growth, spreads them over its buckets (which
  always add up to the count) and accumulates. Integer metrics stay
  integers, shares add up to their total, and a metric's "twin" follows
  it: two metrics that share a seed draw the same numbers, so a counter can
  count exactly what a histogram observes, and bytes can come only with the
  requests that carry them.
- **Logs.** A log source writes records at a rate that follows its actor's
  load and state, from a template with placeholders (numbers, ids,
  addresses, times, named values shared between the body and the
  attributes). What a record takes from its rows and sets is picked before
  anything is rendered, so a value one part keeps can be used by any other.
  A duration, a count and a total time in a record follow the actor's state
  at the record's moment: how slow it is, how busy. The counts and times of
  one record share one deviate, each with its own sigma, so that what must
  stay in proportion does (rows and executions). A source on a timer writes
  once each period, or every row of its report: the tick's moment and its
  values come from a generator reseeded with the tick's number, so they do
  not depend on how time is stepped, and the rows of one tick share the
  deviate, so a busy minute is busy for every statement in the report.
- **Traces.** Requests are split into 16 independent shards. Each second a
  shard draws how many requests arrive (Poisson, from the load at that
  second), picks an entry operation for each, and walks the topology:
  durations are log-normal around each step's latency, scaled by the
  actors' state; failures are drawn from each step's error ratio and
  propagate to callers that do not handle them. A trace is written whole
  once its last span has ended, together with the log lines written in it.

Trace arrivals follow the overall load. An incident that raises the load on
one service raises that service's metrics but not the number of requests
entering the system.

### Determinism

Nothing generated depends on the wall clock or on scheduling:

- every stream, log source and shard has its own generator, seeded from the
  run's seed and its identity;
- a shard reseeds every second from the seed and that second, so a run can
  start at any time and produce the same requests for the seconds it
  covers;
- threads only decide who steps which stream. The rows of a table are the
  same set whatever the number of threads; their order within the table is
  not defined.

`rnd` pins its outputs in a test: changing the hash or the generator would
change everyone's data.

## Sink

There are five tables (logs, traces, gauge, sum, histogram), and each is a
pipeline of its own: a block type whose columns are the table's, a pool of
blocks, a queue, and ClickCannon's workers at the other end. A generator
thread fills one block per table and queues a block when it reaches
`block_rows`; the workers return blocks to the pool. The pool is small and
taking from it blocks, so a slow sink slows generation down and memory
stays flat.

- **Native.** `insert.NewScheduler` streams the blocks as INSERTs. Before
  the run, otelsim reads each table's columns: timestamp columns may be
  `DateTime` or `DateTime64` of any precision, and the blocks are built to
  match. A table that lacks a needed column, or has one of another type, is
  refused with a message naming it. `create_tables` uses ClickStack's
  definitions, embedded as `sink/ddl/*.sql`, without their TTL.
- **OTLP.** The same blocks are read back row by row through neutral row
  types (`block.LogRow`, `TraceRow`, `MetricRow`) and grouped into OTLP
  requests by resource and scope. Blocks hold attribute values as strings,
  as the tables do; the exporter is given the catalog's attribute types and
  sends integers, doubles, booleans and arrays as what they are. Because
  values are generated in canonical form, a collector's ClickHouse exporter
  stores exactly the strings the native path writes.
- **Dry run.** Blocks are filled and counted, and returned to the pool.

Neither sink sends anything twice. A block is given back to the pool once
it has been handed to an INSERT, and an INSERT the server fails may have
been kept in part, so its rows cannot be sent again without the risk of
writing some twice. The insert scheduler counts each failed INSERT and the
rows it had been given, the OTLP scheduler each batch it gave up on after
its retries; the run goes on, and ends with an error that says how many rows
may be missing. (An INSERT that fails before it has taken a block has sent
nothing, and its block goes to the next worker.)

## Live

After the backfill each thread follows the clock: the second `t` is
generated at `t + 1s + live.lag`. A thread that is behind, as every thread
is when the backfill ends, generates without waiting until it has caught
up. Rows are flushed to the sink every `live.flush_interval` even if a
block is not full.

For native inserts a live run also needs INSERTs to end promptly, since
rows are not visible until they do: `insert.batch_max_age` ends an INSERT
that has been open that long (5 s by default in a live run).

On the first interrupt generation stops, in-flight traces that have ended
are written, and the sink is given `drain_timeout` to send what is queued.

## Changes to ClickCannon outside otelsim

| Where | Change |
|---|---|
| `main.go`, `otelsim.go` | The `otelsim` subcommand; an otelsim run when `otelsim.enabled`. |
| `internal/app/config.go` | The `otelsim` section; `app.data_type` is not required for an otelsim run. |
| `internal/insert` | `batch_max_age`: an INSERT also ends when it has been open this long. A fix: the scheduler finds out that the queue is closed by receiving from it, and a block that arrived at that moment was dropped; it is now handed to the next worker, which sends it first. And `Scheduler.Lost`: how many INSERTs failed, and how many rows they had been given. |
| `internal/otel` | Metrics over OTLP (gauge, sum, histogram), gRPC and HTTP. Typed attribute values. Log records keep their event name; an event with no body is sent without one. `Scheduler.Lost`: the batches given up on, and their rows. |
| `internal/block` | Neutral row readers for metrics; `EventName` on log rows. |
| `.gitignore` | The embedded YAML and SQL files are not ignored. |

Existing modes behave as before; the existing tests pass unchanged.

## Tests

- **catalog, specsync**: parsing of registry and receiver fixtures, the
  change report, download through a fake GitHub, the shipped catalog's
  integrity, directory catalogs.
- **spec**: round trip of the default spec, toggles, upgrade, the checked-in
  default spec is current.
- **plan**: the default plan has no warnings and no duplicate series;
  overlay features one by one; lints; typed values.
- **engine**: invariants over every series of the default plan (counters
  never decrease, values within bounds, integers are integers, histograms
  are consistent), log templates, timers (the same records whatever the
  step), counts and times that follow the writer.
- **tracesim**: tree structure, timing, ids, logs inside spans, shard and
  start independence, drain.
- **sink, otel**: blocks read back equal what was written, for every time
  type; an OTLP export of simulator blocks restores every row and type.
- **otelsim**: the same rows with 1, 3 and 8 threads; a live run on a fake
  clock equals a backfill of the same seconds; the commands.
- **insert** (needs a server): every block is inserted exactly once,
  including with worker retirement; `batch_max_age`; a failed INSERT is
  counted, with its rows, and nothing is written twice.

Beyond the unit tests, the same run was written natively and over OTLP
(gRPC and HTTP) through an OpenTelemetry Collector into ClickHouse, and the
five tables compared row for row.

A stored day of the default spec (43.8 million rows) was then checked in
ClickHouse: every trace has one root and no span lacks its parent, every
log record with a trace id points at a stored span, every histogram's
buckets add up to its count, and no counter goes down except the seven an
overlay marks `not_monotonic`. Across signals, what the database receivers'
top-query events report for a statement is within 1 to 4% of that
statement's db spans over the day (within 10% over three hours: an
instance's activity wanders on its own, and its events follow it as its
metrics do), and an NGINX access log has as many lines for a route as there
are root spans for it, within a few percent, with its 5xx lines in the
minutes the spans fail.

## What is not there

- **Exponential histograms and summaries.** No definition in the catalog
  uses them, so nothing is written to those two tables.
- **Profiles.**
- **Per-request agreement between infrastructure metrics and traces.** They
  share load, latency and incidents, not individual requests.
- **Span types outside the topology's vocabulary** (cloud SDK calls, CI/CD,
  feature flags, ...). They are in the catalog and can be listed, but no
  spans are generated for them.
- **Delta temporality.** Sums and histograms are cumulative, as the
  receivers and the SDKs' defaults report them.
- **Sequences of log lines.** Infrastructure log lines and events are
  independent of each other, each with its own rate or timer: the lines of
  one checkpoint, one snapshot or one connection do not arrive in order or
  share an id (the overlay guide's limits say what does hold).
- **Synced bucket advice.** The conventions give the advised histogram
  boundaries in prose, not in the registry that is synced, so
  `internal/otelsim/plan/bounds.yaml` is kept by hand. A test checks that
  every name in it is still a histogram of the catalog; a new histogram
  gets fitted boundaries until someone adds its advice.
