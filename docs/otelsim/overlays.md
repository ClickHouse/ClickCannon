# Overlays: making a unit convincing

otelsim can emit every metric and event in its catalog without being told
anything about them: heuristics read each metric's instrument, unit and name
and pick a plausible behaviour. That is enough for a metric nobody looks at
closely. It is not enough for the units people do look at. The heuristics do
not know that a Redis cluster has 16384 slots, that almost no client is ever
blocked, or that PostgreSQL commits about once per query.

An **overlay** is a YAML file that says those things for one unit: what its
parts are called, which values its attributes take, how each metric behaves,
which log lines it writes and what its events contain. Everything in an
overlay is optional; whatever it leaves out is still decided by the
heuristics.

- Built-in overlays live in `internal/otelsim/plan/overlays/<unit>.yaml` and
  are compiled into the binary. The file must be named after its unit.
- Your own go in any directory. Point the spec at it (`overlays: my-overlays`,
  relative to the spec) or pass `--overlays <dir>` to the `otelsim` commands.
  An overlay there replaces the built-in overlay of the same unit.

`postgresql.yaml` and `nginx.yaml` are the worked examples; read them next to
this page.

## Workflow

```sh
# 1. What the unit has: metrics, their attributes and enums, events, resources.
clickcannon otelsim describe redis

# 2. What it generates now, and the model behind every metric.
clickcannon otelsim sample --unit redis --overlays my-overlays

# 3. Write my-overlays/redis.yaml, then check it. It must print no warnings.
clickcannon otelsim validate --overlays my-overlays

# 4. Look again. Useful flags: --metric <substring>, --series N, --points N,
#    --logs N, --seconds N (how much simulated time to generate).
clickcannon otelsim sample --unit redis --overlays my-overlays --seconds 3600
```

`sample` prints, for every metric, a `model` line with what was planned for
its first series, then the last few points of some series, and a few records
of every log line and event. Read the numbers as an operator of that system
would: is this what the dashboard of a healthy, moderately busy instance
shows?

`validate` reports the parts of an overlay that match nothing (a misspelt
metric name, an attribute the metric does not have, an entity nothing uses).
An overlay entry that matches nothing silently does nothing, so treat every
warning as a mistake.

## The file

```yaml
unit: postgresql          # required; must match the file name

instances: 1              # how many to simulate when the spec does not say
usual_failures: 0.001     # the share of its calls that fail on a good day, when no service calls it (see per: failures)
emitter: instance         # instance (default) | service | world
languages: [java]         # emitter: service only
uses: db                  # emitter: service only: http | rpc | db | messaging | gen_ai
scope_family: runtime     # emitter: service only: which instrumentation scope
resource: {...}           # extra resource attributes
entities: {...}           # the parts metrics are reported about
scopes: [...]             # which metrics belong to which entity
dimensions: {...}         # values of metric attributes
defaults: {...}           # a metric rule applied to every metric first
metrics: {...}            # metric rules, by name
logs: [...]               # log lines
events: {...}             # event rules, by name
```

Unknown keys are errors.

### Who reports: `emitter`

| emitter | who reports | resource |
|---|---|---|
| `instance` (default) | `instances` infrastructure instances, each scraped by a collector receiver | the receiver's resource attributes: `host.name`, the instance's identity (`server.address`, `server.port`, version attributes), plus `resource:` |
| `service` | every simulated service instance (pod), optionally only those written in `languages` or that make `uses` calls | the service's resource (`service.name`, `k8s.*`, `telemetry.sdk.*`, ...) |
| `world` | the simulated cluster's own entities (nodes, pods, containers, ...) | the entity's attributes |

Language runtimes (`jvm`, `go`, `nodejs`, `v8js`, `dotnet`, `aspnetcore`,
`kestrel`, `signalr`, `cpython`) are reported by the services written in that
language without an overlay saying so. Units whose metrics describe cluster
entities (`host`, `kubernetes`, `container`, ...) find them from the metric
definitions; an overlay only needs `emitter: world` when it wants to choose
entities itself.

The application units `http`, `rpc`, `db`, `messaging` and `gen_ai` are
planned from the service topology, so that their metrics agree with the
traces. An overlay cannot reshape those metrics (see `appMetrics` in
`internal/otelsim/plan/app.go` for the list); it applies only to what is left.

`resource:` values and most other strings can use the instance's variables:
`{instance}` (its name, `postgresql-0`), `{address}`, `{port}`, `{i}` (its
index), `{node}` and `{node_ip}` (the node it runs on, and that node's
address: what a server prints as its own IP), `{cluster}`, `{env}`,
`{region}`, `{version}`. For a service emitter `{port}` is the port the
service listens on: 8080, or 9090 for a service that only serves gRPC.

**More than one instance.** A unit with `instances` above one is a cluster.
Each instance reports under its own name (`redis-0.production.internal`,
`redis-1...`), and the services reach the cluster by one name
(`redis.production.internal`) in their spans and client metrics, so the
traces do not claim that one node takes all the traffic while the unit's own
metrics show it shared. The instances are alike: each gets the same rules,
its own random variation, and an equal part of the calls.

**Service emitters and scopes.** Metrics a service reports carry the
instrumentation scope its language uses for that unit. A language can name a
scope per metric prefix (ASP.NET Core reports routing on one meter and rate
limiting on another); the longest prefix it knows wins. The scopes are in
`internal/otelsim/world/lang.go`.

### Parts of an instance: `entities`

Most systems report about their parts: a database about each table, a broker
about each topic and partition. An entity type says what the parts are.

```yaml
entities:
  database:
    attrs:
      postgresql.database.name: {topology: namespaces, default: [shop]}
  table:
    in: database                      # one set of tables per database
    attrs:
      postgresql.schema.name: [public]
      postgresql.table.name:
        topology: collections
        default: [orders, customers]
        also: [audit_log]
  index:
    in: table
    attrs:
      postgresql.index.name: ["{postgresql.table.name}_pkey"]
  standby:
    point: true                       # attributes go on the data points
    attrs:
      replication_client: [10.0.21.14, 10.0.22.9]
```

- `attrs` are the attributes that identify the entity. There is one entity per
  combination of their values (per parent, with `in`).
- `rows` list the entities one by one instead, for attributes that belong
  together: `rows: [{k8s.cronjob.name: reports, k8s.cronjob.uid: 6f0c..., k8s.namespace.name: shop}, ...]`.
  Every row names the same attributes. `attrs`, if also given, multiply each
  row out further.
- By default an entity's attributes are **resource attributes**: each entity
  is its own resource. That is how the collector's receivers report tables,
  indexes, queues. With `point: true` they are put on every **data point**
  instead, under the parent's resource, for sources that tell their parts
  apart by attribute (a Kafka topic and partition, a replication client).
- A value can name an attribute of the parent: `"{postgresql.table.name}_pkey"`.
- `world: <kind>` binds the entity to the simulated cluster instead of
  `attrs`: one entity per `node`, `host`, `pod`, `container`, `process`,
  `service`, `deployment`, `replicaset`, `daemonset`, `namespace` or
  `cluster`, carrying that entity's own attributes. It cannot be combined
  with `in`, `attrs`, `rows` or `point`.
- `instance` is always defined: the instance itself.

**Where values come from.** Anywhere a list of values is expected you can
write one of:

```yaml
[orders, payments]                                 # a list (numbers and booleans need no quotes)
{range: [0, 5]}                                    # the whole numbers 0 to 5
{topology: collections, default: [...], also: [...]}   # what the simulated services use
```

The `topology` form is what makes a database's own metrics name the databases
and tables that the traces name. The lists are `namespaces` and `collections`
(of database calls), `operations` (database operations such as SELECT or GET),
`destinations` and `groups` (messaging: topics or queues, and consumer
groups), and `clients` (the services that call the instance). `default` is
used when no simulated service uses the instance; `also` is always added.
Nested under an entity that came from a namespace or a destination,
`collections` and `groups` are filtered to that parent.

Entities that come from the topology also get a **share** of the instance's
traffic in proportion to how often the services use them (parts the topology
does not mention, such as an `also` value, get a twentieth of a typical one).
`per: calls` (below) uses that share, so the busy table is busy in every
metric. Consumer groups (`groups`) are the exception: every group reads every
message, so each group under a topic has the topic's whole share, not a part
of it.

Entities the topology says nothing about divide their parent's calls
equally: four `rows` of proxies each have a quarter of the instance's calls,
and a metric that is `per: calls` on that entity type adds up to the
instance's calls over all of them. A number that is for every one of them
whatever the traffic is not `per: calls`.

### Which entity reports a metric: `scopes`

```yaml
scopes:
  - {prefix: postgresql.index., entity: index}
  - {prefix: postgresql.table., entity: table}
defaults:
  entity: database
```

For each metric the reporting entity is, in order: the `entity` of its own
entry under `metrics`; the first `scopes` rule whose prefix its name starts
with; `defaults.entity`; and otherwise what the metric definitions imply.

A prefix can catch more than you meant: `postgresql.table.` also matches
`postgresql.table.count`, which is a per-database number. Give such a metric
its own `entity:`. Check the `sample` output for the resource each metric is
reported under.

When two entities differ only in attributes a metric does not carry, the
metric is reported once, not twice.

### Attribute values: `dimensions`

```yaml
dimensions:
  state: [idle, active]
  db.namespace: ["{postgresql.database.name}"]     # the reporting entity's own value
  direction:
    values: [receive, transmit]
    weights: {receive: 1.4}                        # receive series are 1.4x transmit
```

`dimensions` gives the values of metric (data point) attributes for the whole
unit. A metric is reported once per combination of its attributes' values
(capped by the spec's `limits.series_per_metric`). For each attribute the
values are taken from, in order:

1. the metric rule's own `attrs`;
2. the overlay's `dimensions`;
3. the topology, for service emitters with `uses`;
4. the attribute's enum in the definitions (all of it, or the first four when
   it has more than eight members);
5. built-in pools (`internal/otelsim/plan/pools.yaml`), upstream examples,
   and finally made-up values such as `name-1`, `name-2`.

Anything that reaches step 5 deserves a look. A value may refer to an
attribute of the reporting entity (`"{postgresql.database.name}"`); `validate`
warns when it names something the entity does not have. An empty list leaves
the attribute off every metric of the unit.

**Typed attributes.** The definitions give some attributes a type other than
string: `partition` is an integer, `mongodb.cursor.tailable` a boolean,
`process.command_args` an array of strings (`describe` shows the type of
each). Telemetry is stored with every value as a string, but over OTLP such
an attribute travels as its type, so its value has to be one, written the
way that type prints:

| Type | Write | Not |
|---|---|---|
| `int` | `7`, `-3` | `007`, `+7`, `7.0`, `seven` |
| `double` | `0.5`, `3`, `1e-7` | `0.50`, `3.0`, `.5` |
| `bool` | `true`, `false` | `yes`, `1`, `True` |
| `string[]` | `'["a","b"]'` | `a,b`, `'[ "a", "b" ]'` |

The values chosen in step 5 always fit the type. For your own, `validate`
warns about a value that is not of its attribute's type, and about one that
is but is not written this way, with the spelling to use. This applies to
resource attributes and log and event attributes as much as to dimensions.

## Metric rules

```yaml
metrics:
  postgresql.connection.max: {entity: instance, value: 200}
  postgresql.commits: {base: 0.92, per: calls}
  postgresql.vector.*: {base: 0, load: 0}     # a prefix; the longest match wins
```

A key is a metric name, or a prefix ending in `*`. An exact name beats any
prefix, and the longest prefix wins. `defaults` is a rule applied to every
metric before its own.

Rules shape every metric but the application metrics that are planned from
the topology, which have to agree with the traces of the same calls:
`http.server.*` and `http.client.*`, `rpc.*.call.duration`, the
`db.client.*` operation and connection-pool metrics, `messaging.client.*`
and `messaging.process.duration`, and `gen_ai.client.*` (the `sample` of
such a metric says "follows the topology"). To change those, change the
topology: an operation's latency and error ratio, a service's replicas.
`validate` warns about a rule for one.

### Models

`model` says how the value evolves. Without it the heuristics choose (the
`model` line of `sample` shows what they chose).

| model | what it is | key fields |
|---|---|---|
| `constant` | never changes: a limit, a capacity, a count of things | `value` |
| `level` | wanders around a base, following load: connections, queue depth, memory | `base`, `plus`, `load`, `noise`, `jitter`, `min`, `max` |
| `ratio` | a bounded utilisation between `min` and `max` (default 0 to 1) | `base`, `load`, `noise`, `min`, `max` |
| `rate` | a monotonic counter: the running total of a per-second rate | `base` (per second), `plus`, `each`, `load`, `noise`, `max`, `adds_up` |
| `uptime` | seconds (or the metric's time unit) since the entity started | |
| `timestamp` | when the entity started, or with `period` when something that happens every `period` seconds last happened | `period` |
| `age` | the time since something that happens every `period` seconds last happened: a sawtooth that climbs to `period` and falls back to nothing (the time since the last backup). With a `base`, what has piled up since at so many a second, following `load`: `{model: age, period: 300, base: 0.2, per: calls}` is the changes since a save every five minutes. With a `role` as well it piles up faster in an incident (a replica's lag), and `max` is where it stops. It climbs steadily, so it takes no `noise` | `period` (default 3600), `base`, `load`, `role`, `max` |
| `state` | 1 on the series whose `by` value is `current`, 0 on its siblings | `by`, `current` |
| `share` | one part of a fixed total split between sibling series: memory by state | `by`, `total`, `shares`, `slack` |
| `share_rate` | one part of a fixed rate split between sibling counters: CPU time by state | `by`, `total` (per second), `shares`, `slack` |
| `distribution` | a histogram of observations arriving at a rate | `base` (observations per second), `plus`, `median`, `sigma`, `bounds` |

Counters (`rate`, `share_rate`) start at zero where the run starts, as if
everything had just been restarted.

A histogram metric can only be a `distribution` (nothing else has
observations to put in buckets); any other model on one stops the plan with
an error. A `distribution` on a metric that is not a histogram reports the
running sum of its observations.

A sum the definitions declare monotonic only goes up, and whoever reads it
takes every fall for a restart: `validate` warns about a `level`, `ratio`,
`age`, `state` or `share` on one. Count it up with a `rate`, or say
`not_monotonic: true` when the real receiver does report a reading under
that declaration.

A whole-number metric reports whole numbers whatever its model works out. A
level of 100 or more is rounded to the nearest; a smaller one is rounded up
or down at random in proportion to its fraction, so that a level of 0.3 is 1
three times in ten and not always 0.

A whole-number counter depends on what it counts. Things that happen
(`{requests}`, `{evictions}`, a unit of `1`) arrive as whole events with the
scatter of arrivals: at 0.01 a second, one now and then. An amount (`By`,
`s`, `ms`) is the amount so far rounded down, with no scatter: bytes written
at a steady rate grow steadily.

**At a limit.** A `level` that has reached its `max` reads exactly the limit
when it counts things (the connections of a full pool), and a shade under
it, by up to its own noise or 2%, when it measures an amount (memory,
power): nothing real that is pinned draws a ruled line. A `rate` held by its
`max` counts a shade under it in the same way. A `ratio` stops at 99.5% of
its range, since little is ever full to the brim, unless its own `base` is
nearer the end than that.

### A rule and the heuristics

A rule changes the heuristics' guess field by field: what it does not
mention stays as guessed. Three things follow from that.

- **A different `model` starts again** from that model's own defaults
  (`level`: load 0.6, noise 0.06, spread 0.5; `ratio`: load 0.7, noise 0.05,
  spread 0.3, max 1; `rate`: load 0.9, noise 0.05, spread 0.7; `share`:
  load 0.5, noise 0.04; `distribution`: load 0.9, spread 0.6, sigma 0.85).
  Only the size and the time unit are kept: the role, the limits and the
  rest of what the heuristics guessed were guessed for the model they
  chose, and go with it.
- **The same model keeps the guessed role.** A metric whose name made the
  heuristics give it a role (`errors` for something called `failed`,
  `saturation` for a queue) keeps it, and its `min` and `max`, until the
  rule says otherwise; `role: none` clears it. `sample` shows the role
  every series ended up with.
- **A number you write is taken as written.** The heuristics hold a guessed
  ratio between 2% and 90% of its range, and give a level they think is busy
  a ceiling of three times its size. Neither applies once the rule gives
  `base` or `value`: a ratio is then only held to `min` and `max`, and a
  level has the limits the rule gives it and no others. Giving `max` (even
  `max: 0`, no limit) also removes the guessed ceiling.

### Fields

| field | meaning |
|---|---|
| `base` | the value at rest: the level, the ratio, so many a second for a `rate`, observations a second for a `distribution`. Suffixes `k M G T` and `Ki Mi Gi Ti` are accepted: `18G`, `512Mi`. |
| `value` | the same number, for something that does not change: given without a `model` it makes the metric a `constant`. `{value: 200}` is 200; `{base: 200}` is whatever the heuristics chose, around 200. |
| `spread` | how much sibling series differ in size, as a log-normal sigma: 0 makes them equal, 1 makes them differ several-fold. Series of the same entity and metric family (same name up to the last dot) that carry the same attribute values share their draw, so a big table is big in every metric. **Giving `base`, `value` or `total` sets the spread to 0** unless you also give `spread`: an explicit number is exact. |
| `load` | how closely the value follows activity: 0 ignores it, 1 is proportional (the value is multiplied by `activity ^ load`; activity is about 1 at mean load and follows the daily and weekly cycle). A negative `load` makes the value fall as activity rises: idle workers, a temperature margin. |
| `noise` | size of the random variation, as a proportion of the value. |
| `jitter` | for a `level`: random variation as an amount instead, so that a value that rests at or near nothing still moves. With a `min` below zero the value changes sign: `{base: 0, jitter: 0.00002, min: -1}` is a clock offset of some tens of microseconds either way. |
| `plus` | for a `level`, a `rate` or a `distribution`: a part that is there whatever the load, added to what `base` and `load` make: the work a database does on its own account (checkpoints, replication, monitoring queries) beside what its clients ask of it. `{base: 0.9, per: calls, plus: 3}` is 0.9 per call and three a second besides. Scaled by `weights`, not by `per`. An `errors`, `latency` or `saturation` role multiplies it with the rest; what is counted `per: successes` leaves it alone, since the calls that fail are not what brings it. |
| `each` | for a `rate`: makes the counter an amount that comes with events. `base` is then the events a second and `each` what every one of them adds: `{base: 1, per: calls, each: 1400}` is 1400 bytes for every call, and nothing when no call came. `weights` and `per` scale the events, not what each adds. Every event adds exactly `each`, unless `sigma` says how much one differs from the next as a proportion of it (`sigma: 0.6` for response sizes; none for pages of 8192 bytes). See Twins, below. |
| `min`, `max` | clamp the value. For a `rate`, `max` is the most it counts in a second, whatever an incident, the noise and the scatter of arrivals make of the base: a container's CPU time cannot outrun its limit. |
| `role` | how the series reacts to an incident: `errors`, `latency` or `saturation`; `none` for not at all (see Incidents, below). Without it the heuristics' guess stands. |
| `surge` | what an incident adds at full strength (below). |
| `per` | multiplies `base` (and `surge` and `jitter`): `calls` (calls a second the simulated services make to the reporting entity), `failures` or `successes` (those of the calls that fail, or that do not; below), or the node's `cpu` count, `memory` bytes or `disk` bytes. `none` multiplies by nothing, for a metric or a case that `defaults` or the rule would scale. |
| `growth` | fraction per day by which a `level` or `constant` grows: `0.005` is half a percent a day. Table sizes, disk usage. |
| `entity` | the entity that reports the metric. |
| `attrs` | values for this metric's attributes, overriding `dimensions`. An empty list (`state: []`) leaves the attribute off the metric, for an optional attribute the real source does not set. A null among the values (`error.type: [~, timeout]`) is a series without the attribute. Naming an attribute that is conditional or opt-in is what puts it on the metric (below). |
| `weights` | scale series by attribute value: `{type: {write: 1, sync: 0.02}}`. The attribute is one of the metric's, or a resource attribute of what reports it (below). |
| `rows` | the combinations of attribute values that exist, for attributes that are not independent (below). |
| `twin` | the name of another metric of the unit that this one follows, point for point: connections handled and accepted, bytes and the requests they came with (see Twins, below). |
| `adds_up` | for a `rate`: the name of a gauge of the unit (a `constant`, a `level` or a `ratio`) whose reading the counter adds up. Every second it grows by what the gauge reads, times `each` when that is given: `container.cpu.time: {adds_up: container.cpu.usage}`, `process.cpu.time: {adds_up: process.cpu.utilization, each: 8}` (a utilisation that is a share of eight CPUs), `hw.energy: {adds_up: hw.power}`. The rate of the counter is then the gauge, in an incident as at rest. It makes the rule a `rate` and pairs series as a twin does. |
| `not_monotonic` | `true` for a metric its receiver declares a sum that only goes up and that really reports a reading that goes down as well (an average, a size, a queue). It is then written as the receiver writes it, with the declaration and with the reading, and `validate` does not ask for a `rate`. Only for a quirk the real source has. |
| `by`, `shares`, `slack`, `total`, `current` | for `share`, `share_rate` and `state` (below). |
| `median`, `sigma`, `bounds` | for `distribution`: the observed value is log-normal around `median`; `bounds` are the bucket boundaries (below). A `median` you write is exact, and moves the buckets to hold it when they are not ones the conventions advise; a guessed one differs a little from one reporter to the next. `sigma: 0` is no scatter at all: every observation is the median. |
| `period` | for `timestamp` and `age`. |
| `cases` | different numbers for some of the metric's series (below). |

**`per: calls`** is the main tool for consistency. A database's commits, a
broker's messages in, a web server's requests should all be so many *per call
the services make*, not a fixed number. The instance then gets busier when the
spec's load is raised, quieter at night, and agrees with the traces. The
instances of a unit share the calls equally. When no simulated service uses
the unit a stand-in rate is used, so the overlay works for any topology: two
calls per user request for every instance (for a web server or proxy, one per
request, shared between the instances).

**`per: failures` and `per: successes`** count the calls by how they end.
Some of the calls fail on any day and many of them in an incident, and what
a server reports about them has to say so in step with the traces: its 5xx
responses rise while its 2xx responses fall, and the two still add up to the
requests.

```yaml
haproxy.requests.total:              # by class of status
  base: 0
  per: calls
  cases:
    - {when: {status_code: 2xx}, base: 1, per: successes}
    - {when: {status_code: 5xx}, base: 1, per: failures}
saphana.transaction.count:           # 2.6 transactions for every call
  cases:
    - {when: {type: commit}, base: 2.6, per: successes, plus: 3}
    - {when: {type: rollback}, base: 2.6, per: failures}
```

- `per: failures` is so many for each call that fails: the calls, times the
  share of them that is failing at that moment. `per: successes` is so many
  for each call that does not. With the same `base` the two add up to
  `per: calls`, at rest and in an incident.
- They are roles of their own, so neither takes another `role`: failures
  rise with an incident's error ratio, successes fall by it, and latency
  and saturation move neither.
- A `surge` beside `per: failures` is still so many for each call, on top.
  `per: successes` takes none: an incident adds no successes.
- A `plus` beside `per: successes` stays whatever happens. It is what comes
  whatever the calls do (the scrapes, the health checks), and is not theirs
  to fail.
- **How many fail while nothing is wrong** is read from the topology, for a
  unit the services call: the failure ratios of the steps that call it, as
  the traces have them. For a unit nothing calls it is the overlay's
  `usual_failures`, a share between 0 and 0.5 (`usual_failures: 0` is
  never, until an incident). Without that it is the share of the users'
  requests that fail, which is what a web server in front of the services
  sees, and three in a thousand when the topology has no requests.

A web server's log lines can do the same request by request; see "A line
for every request", below.

**`weights`** size series against each other. They go by one of the metric's
own attributes, or by a resource attribute of what reports the metric: an
attribute of its entity or of the entity's parent, or of the service a
runtime metric belongs to (`service.name`):

```yaml
postgresql.operations:
  base: 0.9
  per: calls
  weights: {operation: {ins: 0.2, upd: 0.15, del: 0.01, hot_upd: 0.1}}
systemd.service.memory.usage:
  model: level
  base: 64Mi
  weights: {systemd.unit.name: {kubelet.service: 3, chronyd.service: 0.05}}
jvm.memory.used:
  weights: {service.name: {checkout-service: 2.5}}
```

A value no weight names counts as 1. A weight of 0 is something that is not
in use: its series reads nothing (a `ratio`, its `min`), and an incident
does not fill it either. Weights on the attribute a `share`,
`share_rate` or `state` model splits `by` do nothing, since `shares` (or
`current`) size those parts; `validate` says so. When a rule changes the
model of a metric the heuristics had split, the attribute they split by
becomes an ordinary one, and weights on it apply.

**`rows`** list the combinations that exist when attributes are tied together:

```yaml
postgresql.database.locks:
  rows:
    - {lock_type: relation, mode: AccessShareLock, relation: "16402"}
    - {lock_type: relation, mode: RowExclusiveLock, relation: "16402"}
    - {lock_type: transactionid, mode: ExclusiveLock, relation: ""}
```

Every row must name the same attributes. A metric that has only some of them
uses that part of each row; attributes no row names still take all their
values. Rows can name the attribute a `state` or `share` model splits `by`:
the parts are then the ones the rows give, each with the other values of its
row (a status that is 1 for `2xx` with code 200, and 0 for `4xx` and `5xx`
with no code).

An attribute whose type is a list (`http.tls.san`) is left off a metric
unless the rule's `attrs` or `rows`, or the overlay's `dimensions`, say what
it holds: `http.tls.san: '["shop.example.com","www.shop.example.com"]'`.

**Attributes a metric has only sometimes.** `describe` marks some of a
metric's attributes `(conditional)` or `(opt-in)`: the real source sets them
only in some cases (`error.type` when the request failed) or only when
configured to (`cpu.mode` on a container's CPU time). Such an attribute is
left off the metric until the rule's own `attrs` or `rows` say what it
holds; `dimensions` alone do not switch it on. A null (`~`) among the values
is then a series without it, which is how most of them really are:

```yaml
dns.lookup.duration:
  attrs:
    error.type: [~, host_not_found, timeout]      # most lookups carry no error.type
  weights: {error.type: {host_not_found: 0.004, timeout: 0.002}}
cicd.pipeline.run.duration:                       # in a row: this combination has none
  rows:
    - {cicd.pipeline.result: success, error.type: ~}
    - {cicd.pipeline.result: failure, error.type: _OTHER}
```

Nulls are for attributes of metrics. An entity's attributes, the values of
`dimensions`, an event's rows and a case's `when` cannot hold one.

**`share` and `share_rate`** split a total between the values of one attribute:

```yaml
postgresql.rows:
  model: share
  by: state
  total: 4M
  shares: {live: 0.97, dead: 0.03}
system.cpu.time:
  model: share_rate
  by: cpu.mode
  total: 1                 # one CPU-second per second...
  per: cpu                 # ...per CPU
  shares: {user: 0.22, system: 0.07, iowait: 0.01}
  slack: idle              # takes whatever the others leave
```

The parts always add up to the total.

- **With a slack**, the other parts follow load (and saturation, below) and
  the slack takes what they leave. `slack` names it; without `slack`, a part
  called `idle`, `free`, `available`, `unused` or `waiting` is taken to be
  it. `shares` size the other parts as fractions of the total. If `shares`
  also sizes the slack, the parts rest in the proportions written, whatever
  they add up to: `{idle: 89, wait: 93.5, user: 0.1}` leaves the idle part
  89 parts in 182.6. Otherwise parts that add up to more than 0.95 are
  scaled back to leave the slack a twentieth.
- **Without a slack** (no part has such a name, or the rule says
  `slack: none`) the parts keep the proportions of `shares` whatever
  happens: rows live and dead, a disk's used, free and reserved space.
- A part `shares` does not mention is zero, except the slack.
- `spread` and `per` scale the total, not the parts: every entity splits its
  own total the same way.

**`state`** is a one-hot indicator: `{model: state, by: cluster_state, current: ok}`.
The same state is current on every entity, for the whole run.

### Cases: different numbers for some series

`weights` make series differ in size. `cases` make them differ in anything
else: one attribute value that does not follow load, one instance that is
the primary, one service with a bigger heap.

```yaml
mongodb.operation.count:
  base: 0.4
  per: calls
  weights: {operation: {query: 1, insert: 0.3, update: 0.25, delete: 0.02}}
  cases:
    - when: {i: [1, 2]}               # the secondaries serve no reads
      base: 0.02
    - when: {operation: command}      # the drivers' own chatter, on every member
      per: none
      base: 6
      load: 0
kafka.partition.replicas_in_sync:
  value: 3
  cases:
    - when: {topic: "orders*"}        # where an incident costs a replica
      model: level
      base: 3
      load: 0
      noise: 0
      surge: -1
      role: errors
```

A case is the rule with some fields replaced, for the series its `when`
picks out.

- **`when`** maps names to a value or a list of values, and a case applies
  to a series that has one of the listed values for every name. A name is
  an attribute of the series, else a resource attribute of what reports it
  (`service.name`, `host.name`, an entity's attribute), else a variable of
  the instance: `i` (0 for the first instance of the unit), `instance`,
  `node`. A `*` in a value stands for any text: `orders*` takes everything
  that starts with `orders`, `*-dlq` everything that ends in it, `*retry*`
  everything that has it.
- **Every case that matches applies**, in the order written, so a later one
  overrides an earlier one field by field. A series no case matches follows
  the rule as written.
- **A case can give** any field that shapes one series: `model`, `base` or
  `value`, `plus`, `each`, `load`, `noise`, `jitter`, `min`, `max`, `role`,
  `surge`, `per`, `growth`, `spread`, `median`, `sigma`, `period`, and for a
  split `total`, `shares`, `slack` and `current`. It cannot give what is
  decided for the metric as a whole: `entity`, `attrs`, `rows`, `weights`,
  `twin`, `adds_up`, `not_monotonic`, `by`, `bounds`, or cases of its own.
- **A case can change `per`.** Requests by status are `per: successes` for
  the 2xx series and `per: failures` for the 5xx, under one rule.
- **A number a case gives is for the series it picks out.** `weights` on the
  attributes its `when` names do not scale that number (the case has said
  which series it means); weights on other attributes and `per` still do.
  What the case does not give is the rule's, weighted as ever. To take
  `per` off, say `per: none`.
- **Roles and surges carry over.** A case that changes the model of a rule
  with a `surge` to one that cannot have it must say `surge: 0`.
- **A split is one thing.** For a `share`, `share_rate` or `state` model a
  case applies to a whole split (one entity's, one device's) and `when`
  cannot name the attribute the model splits `by`. A case cannot make a
  split of a metric that is not one, or the other way round.
- **A histogram has one set of buckets.** They are picked for the rule's
  own `median`; a case's `median` leaves them where they are. `validate`
  warns when a case's median is outside them: give the rule `bounds` that
  hold every case.

`validate` warns about a `when` that names something no series has, and
about a case that matches no series. `sample` prints at least one series
for every combination of cases that occurs, with a line that says which
cases apply to it and the model they make:

```
mongodb.operation.count  (sum, cumulative, monotonic, unit "{operations}")  18 series
    model rate, 0.02505 a second, load 0.9, noise 0.05  (first series)
  R1   {operation=insert}
        7  8  9  9  11  12
  R1   {operation=command}
        case 2: rate, 6 a second, load 0, noise 0.05
        1757  2140  2469  2834  3148  3467
  R2   {operation=insert}
        case 1: rate, 0.001253 a second, load 0.9, noise 0.05
        0  0  0  0  1  1
```

### Incidents: `role` and `surge`

An incident in the spec raises the latency, error ratio, load or saturation
of what it targets. Load reaches every series through `load`. The other
three only reach a series that has a `role`:

| role | `level` | `ratio` | `rate` | `distribution` | `share`, `share_rate` |
|---|---|---|---|---|---|
| `errors` | times `1 + errors / 0.02` | the same | the same | as many times the observations | |
| `latency` | times the slow-down | | times the slow-down | the `median` times the slow-down: longer observations, not more of them | |
| `saturation` | times `1 + 40 x saturation^2`: slowly at first, then fast | moves towards about 97% of `max` by the saturation | times `1 + 4 x saturation` | the `median` times `1 + 2 x saturation` | with a slack: the busy parts grow until about 97% of the total is in use, as a ratio does |

An `age` with a `base` piles up faster by what a `rate` of the same role is
multiplied by. `per: failures` and `per: successes` (above) are roles of
their own: the first rises with the error ratio and the second falls by it.

A split with a slack follows saturation without being asked, so that a
utilisation metric of the same thing agrees with it; `role: none` keeps it
still. A split without a slack never moves.

A role multiplies, and a multiple of nothing is nothing. **`surge`** is what
an incident adds at full strength, on top of what the role multiplies: an
amount for a `level` or a `ratio`, so many a second for a `rate`,
observations a second for a `distribution`. It needs a `role`, which says
what kind of incident brings it on, and it grows with that incident's
strength: its saturation, its added error ratio, or for `latency` the part
of the time the slow-down wastes (0.8 for a five-fold one).

```yaml
redis.keys.evicted: {model: rate, base: 0, surge: 180, role: saturation}
kestrel.rejected_connections: {model: rate, base: 0, surge: 4, role: saturation}
```

Like `base`, a surge is multiplied by `per` and by `weights`. One that is
for each call (`per: calls` or `per: failures`) also follows the load as the
metric's `load` has it follow: the same incident adds fewer evictions at
three in the morning than at noon. That holds for a `level` as for a `rate`
and a `distribution`, so that a gauge of what is stuck and a counter (or a
log line) of the same thing rise together.

A **negative surge**, for a `level` or a `ratio`, is what an incident takes
away. The role then multiplies nothing and only says which kind of incident
it is; the value falls by the surge at full strength, no further than `min`:

```yaml
k8s.node.memory.available: {model: level, base: 9Gi, surge: -8Gi, role: saturation}
memcached.operation_hit_ratio: {base: 94, surge: -30, role: saturation}
```

### Twins: metrics that move together

Two metrics of one thing have to agree: the connections accepted and the
connections handled, the bytes sent and the requests they were sent for,
the cold starts and how long each took. `twin` names the metric this one
follows.

```yaml
apache.requests: {base: 1.05, per: calls}
apache.traffic: {base: 1.05, per: calls, each: 7500, twin: apache.requests}
```

- **A twin shares the random stream** of the series it follows, and the
  draw that sizes it. Given the same model and numbers the two report the
  same values, point for point (a whole-number twin reports the other's
  value rounded).
- **It takes the `load` and the `noise`** of what it follows wherever its
  own rule gives none, when both count (`rate`, `distribution`) or both
  read (`level`, `ratio`). `base`, `per`, `plus`, `role` and `surge` are
  its own: write them again where they are meant to be the same.
- **Which series follows which.** A series follows the series of the other
  metric that has the same values for the attributes the two metrics
  share, reported by the same entity: bytes by direction both follow the
  one count of requests. The metric followed can have fewer attributes
  than its twin and not more: a twin that lacks one of them cannot tell
  which series to follow, and follows none. When the two metrics are
  reported by different entity types, a series follows the entity that
  agrees with its own on every attribute the two types have in common (a
  frontend's connections follow the sessions of the proxy of the same
  name). A twin of a twin follows what that one follows.
- **`validate` warns** when none of a twin's series has one to follow, and
  names the attributes of the first.

**An amount and its count.** With `each`, a counter grows by exactly so much
for each event of the count it follows, so the amount never moves without
the count and their quotient is what you wrote (`sigma` lets one event
differ from the next). In an incident the two usually part ways: a slow
database runs no more statements, and each takes longer. So when the amount
has a `latency` or `saturation` role that the count does not, the incident
makes each event's amount larger, by the slow-down or by
`1 + 4 x saturation` (`1 + 2 x saturation` beside a histogram, as its
observations lengthen), and the events stay the count's:

```yaml
mysql.query.client.count: {base: 1.1, per: calls, plus: 0.233}
mysql.query.execution.time: {model: rate, base: 1.1, per: calls, plus: 0.233, each: 0.00285, sigma: 0.6, role: latency, twin: mysql.query.client.count}
```

That is for an amount (seconds, bytes). A number of things for each event (a
unit in braces: a cycle for every two pauses) stays what it is and is
multiplied as any `rate` is. A `surge` beside such an `each` comes as
written: so many more events a second, each adding `each`, not also made
larger.

**How many, and how long.** A counter of the things a histogram measures is
its twin: with the histogram's `base`, `per` and `surge` it counts exactly
the histogram's observations, report by report. A `latency` or `saturation`
role moves what a histogram observes and not how many observations there
are, and the counter beside it is not multiplied by them either, so the two
can carry the same role; an `errors` role multiplies both:

```yaml
faas.init_duration: {base: 0.001, per: calls, median: 0.7, sigma: 0.35}
faas.coldstarts: {base: 0.001, per: calls, twin: faas.init_duration}
```

**A total that is the sum of what was observed.** A `distribution` on a
metric that is not a histogram reports the running sum of its observations.
As the twin of a count it is the time (or the bytes) of exactly those
events, each one drawn around the `median`, where `each` adds the same
amount for all of them:

```yaml
redis.cmd.calls: {base: 1.0167, per: calls}
redis.cmd.usec: {model: distribution, base: 1.0167, per: calls, median: 1.3, sigma: 0.55, role: latency, twin: redis.cmd.calls}
```

**A counter of what a gauge reads** is `adds_up`, not `twin`: CPU time
beside a utilisation, energy beside power. The counter then grows by what
the gauge reads, second by second, whatever the gauge's model, noise and
incidents make it read.

### Histogram buckets

The boundaries of a `distribution` are, in order:

1. the rule's own `bounds: [0.001, 0.01, 0.1, 1]` (ascending; `bounds: []`
   is one bucket that holds everything, which is how the SDKs report a
   histogram whose advice is "no buckets");
2. the boundaries the semantic conventions advise for that metric
   (`internal/otelsim/plan/bounds.yaml`; they also apply to the application
   metrics planned from the topology). The advice is prose in the
   conventions and not part of the definitions otelsim syncs, so this table
   is kept by hand;
3. for a duration, a list that suits the `median`: the SDKs' default
   boundaries where they fit, and otherwise a 1, 2.5, 5 progression over
   five decades that starts a decade below the median (the progression the
   conventions recommend). A rule's `median` re-picks these;
4. for anything else, powers of four from 64 for a size in bytes, powers of
   four from 1 for tokens, and the SDKs' default boundaries (0, 5, 10, 25,
   ... 10000) otherwise. A rule's `median` these do not hold (it is below
   the first, or a twentieth of what is observed would be above the last)
   moves them as a whole, by a power of two for sizes and of ten otherwise,
   until the median is in the middle: `faas.mem_usage: {median: 137M}` is
   reported in buckets from 256Ki to 64Gi.

The buckets are the metric's: every series has the same ones, as every
series of a real instrument does. `validate` warns when a median an overlay
gives (in a case, or beside `bounds` of its own) is outside them, since
nearly everything observed is then in one bucket. Boundaries the conventions
advise are left alone and raise no warning: a garbage collection of two
milliseconds really is in the first bucket of `jvm.gc.duration`.

`sample` prints the buckets of every histogram's first series. A counter of
what a histogram observes is its twin (above).

## Log lines

```yaml
logs:
  - rate: 0.004                 # lines per second per instance (or entity) at mean load
    per: calls                  # ...per call a second the services make to it: calls | failures | successes
    severity: info              # trace | debug | info | warn | error | fatal
    load: 1                     # how closely the rate follows activity (default 1)
    role: latency               # errors | saturation | latency: more lines during an incident
    surge: 0                    # lines per second an incident adds at full strength
    every: ""                   # in place of a rate: once each period, on a timer ("5m"; below)
    at: ""                      # the moment of the period it is written at ("2m")
    entity: database            # what it is about; default the instance
    resource: instance          # whose log it is in: instance (default) or entity
    keep: {}                    # values the line uses without writing them (below)
    scope: ""                   # logger name (instrumentation scope); usually empty
    body: "{time:sql} [{int:1000:65000}] app@{postgresql.database.name} LOG:  duration: {lognorm:640:0.5:3} ms  execute <unnamed>: {statement}"
    attrs: {log.file.name: postgresql.log}
    from_topology: {statement: statement}
    where: {}                   # only the statements or requests that fit (below)
    when: {}                    # only the instances or entities that fit (below)
    cases: []                   # more names, by what the statement or request is (below)
    rows:
      - {statement: "SELECT id FROM orders WHERE customer_id = $1"}
```

A line with an `entity` is written once per entity (per table, per topic),
at `rate` each, and can name the entity's attributes in its body. The records
still belong to the instance's log: its resource, not the entity's. A table
has no log of its own. An entity that is a process of its own does (a Lambda
function, a Flink taskmanager, a Spark application): with `resource: entity`
its lines are reported under the instance's resource plus the entity's
resource attributes, which is the resource its metrics have.

Besides its entity's attributes a line can name any attribute of the
resource it is written under: a container's line can say `{host.name}`, a
service's `{service.name}` or `{k8s.pod.name}`.

Whose name a log carries depends on how the unit reports:

- **A unit a receiver scrapes** (PostgreSQL, Redis, nginx): a receiver's
  metrics carry no service name, but whoever ships the log file names what
  it came from. Lines are under `service.name` = the unit and
  `service.instance.id` = the instance (or the id `resource:` gives the
  instance's metrics, when it gives one), with `host.name`.
- **A unit the semantic conventions define** (`faas`, `cicd`, `gen_ai`, ...)
  reports through an SDK, which has one identity for all its signals: lines
  carry the `service.name`, `service.instance.id` and
  `deployment.environment.name` of the unit's metrics. `resource:` (and with
  `resource: entity`, the entity) overrides them for both.
- **`emitter: service`**: the line is the service's own, under its resource
  and its logging library's scope.

Write the line exactly as the real system writes it, including its own
timestamp and prefix; that is what a log shipper would send. Use the real
severity words of that system in the body and set `severity` to match. The
severity text of the record is the level in capitals (`WARN`); for a line a
service writes it is what that service's logging library calls the level
(`Warning` in .NET, `warn` in Node.js, `WARNING` in Python).

**Lines that say several things at once.** `rows` are sets of named values
that belong together. Every line takes one row, picked at random (repeat a
row to make it likelier), and the body and the attributes use its values as
`{name}`:

```yaml
- rate: 0.0003
  severity: error
  body: "{time:date} {time:hms}.{time:ms} spid{int:51:90}      Error: {code}, Severity: {sev}, State: {state}.\n{text}"
  rows:
    - {code: "1205", sev: "13", state: "51", text: "Transaction (Process ID {int:51:90}) was deadlocked on lock resources with another process and has been chosen as the deadlock victim. Rerun the transaction."}
    - {code: "1222", sev: "16", state: "51", text: "Lock request time out period exceeded."}
```

Every row names the same values, and a value may hold placeholders of its
own. (With `from_topology`, below, rows are instead what the line says when
the topology has nothing to offer.)

**Lines that only appear when something is wrong.** A `role` multiplies the
rate as it multiplies a counter's: by `1 + errors / 0.02`, by
`1 + 4 x saturation`, or by the slow-down, so that a line and the counter of
the same thing stay in step.
That makes a routine line more frequent, and leaves a line that is rare at
rest rare in an incident. Give such a line a `surge`: so many lines a second
at the incident's full strength, on top of the rate. A line that is never
written at rest has `rate: 0` and a `surge`:

```yaml
- rate: 0
  surge: 0.8
  role: saturation
  severity: warn
  body: "{time:sql} [{int:1000:65000}] FATAL:  sorry, too many clients already"
```

`sample` shows such a line under "none in this stretch; an incident would
write:". Like `rate`, a surge is multiplied by `per`, and with a `per` it
follows the load as the rate does: so many lines for each call there is.

`per: failures` and `per: successes` are a line for each call that fails,
or that does not, as they are for a metric (above): the usual share of the
calls, and what an incident makes of it. `per: failures` is the `errors`
role already; `per: successes` takes no role and no surge.

**Lines on a timer.** Some lines follow nothing: a checkpoint every five
minutes, a statistics dump on the hour, a job's nightly run. Such a line has
`every` in place of a rate, and is written once each period, whatever the
load and whatever an incident does:

```yaml
- every: 5m                 # whole seconds: 30s, 5m, 1h, 1d
  at: 2m                    # two minutes into each period: 00:02, 00:07, 00:12, ...
  body: "{time:sql} [{int:1000:65000}] LOG:  checkpoint starting: time"
```

- Periods are counted from the Unix epoch, which for a period that divides
  a day is from midnight UTC: `every: 1h` with `at: 10m` is ten past every
  hour, `every: 1d` with `at: 3h` is 03:00 every day.
- Without `at` the line has a moment of its own in the period, another for
  each instance and each entity that writes it, so that three replicas do
  not write their checkpoints in the same second.
- The record's time is that moment and up to 0.4 s more (never more than a
  quarter of the period), as a timer fires.
- A line with `every` takes no `rate`, `per`, `role` or `surge`, and a
  `load` only of 0. What it says can still follow the moment: `{took}`,
  `{count}` and `{spent}` (below) read how busy and how slow its writer is
  just then.

`sample` shows such a line as `every 5m`.

### Placeholders

Filled anew for every record:

| placeholder | value |
|---|---|
| `{int:lo:hi}` | a whole number between lo and hi |
| `{float:lo:hi:d}` | a number between lo and hi with d decimals (default 2) |
| `{lognorm:median:sigma:d}` | a skewed number around the median (durations, sizes) |
| `{took:median:sigma:d}` | the same, for how long something took: while an incident slows whoever writes the record, it is that many times longer |
| `{count:median:sigma:d}` | the same, for how many of something there were in a period: it follows how busy whoever writes the record is at that moment (below) |
| `{spent:median:sigma:d}` | the same, for the time all of them took together: it follows both, how busy the writer is and how slow |
| `{hex:n}` | n lowercase hex digits |
| `{uuid}` | a random UUID |
| `{ip}` | a private IPv4 address |
| `{pick:a\|b\|c}` | one of the alternatives; repeat one to make it likelier |
| `{seq}`, `{seq:n}` | a number that goes up by one per record of this line, from 1 or from n (a connection id beside an uptime of weeks: `{seq:48211}`) |
| `{time}` | the record's time, `2026-12-16T14:03:07.123Z` |
| `{time:layout}` | the record's time in a named layout (below) |
| `{time:-n}`, `{time:-n:layout}` | a time up to n seconds before the record's |
| `{time:-name}`, `{time:-name:layout}` | the time exactly as many seconds before the record's as the number the record keeps under that name (below) |
| `{name=placeholder}` | the placeholder's value, kept under a name (below) |

Time layouts: `rfc3339` (default), `iso` (`2026-12-16T14:03:07Z`), `clf`
(`16/Dec/2026:14:03:07 +0000`), `sql` (`2026-12-16 14:03:07.123 UTC`),
`syslog` (`Dec 16 14:03:07`), `date` (`2026-12-16`), `clock`
(`14:03:07.123`), `unix`, `unixms`. To build any other format, use the parts:
`year`, `yy` (`26`), `month` (`12`), `day` (`16`), `mon` (`Dec`), `MON`
(`DEC`), `weekday` (`Wed`), `hms` (`14:03:07`), `ms` (`123`), `us`
(`123456`), `ns`. An NGINX error log's
`2026/12/16 14:03:07` is `{time:year}/{time:month}/{time:day} {time:hms}`.

Filled once, when the plan is made: the instance variables (`{instance}`,
`{address}`, `{port}`, `{i}`, `{node}`, `{node_ip}`, `{cluster}`, `{env}`,
`{region}`, `{version}`), the attributes of the entity that writes the line
(`{postgresql.database.name}`) and of the resource it is written under
(`{host.name}`), and the names `rows` and `from_topology` give. A name the
line keeps a value under (`{port=int:32768:60999}`) means that value
throughout the line, not the instance's variable of the same name.

What is filled when the plan is made can stand inside a placeholder that is
filled for every record: `{took:{secs}:0.45:3}` is a duration around the
`secs` of the line's row, and `{pick:{a}|{b}}` one of two of its values.
What is made for every record cannot: there is no `{pick:{a}|{b}}` of two
values the record keeps, and no `{x=lognorm:{y}:0.3}` around a number it
keeps under `y`. `validate` warns about both.

Braces that are not a placeholder are kept as they are, so a JSON body needs
no escaping, and a placeholder inside one is still filled:
`{"attr":{"ns":"{db.namespace}.{collection}"}}`. Text that is written as one
of the placeholders above but is not one (`{int:5}`, `{hex}`, `{pick}`) is
also kept as it stands, which is rarely what was meant: `validate` warns
about it and says what the placeholder needs.

**Named values.** Within one record, `{name=placeholder}` gives the same
value wherever the same name is used, and `{name}` repeats it. Use it when a
line's attributes repeat what its body says:

```yaml
body: '{peer=ip} - - [{time:clf}] "GET /cart HTTP/1.1" {status=pick:200|200|304} {size=int:240:48000}'
attrs:
  client.address: "{peer}"
  http.response.status_code: "{status}"
  http.response.body.size: "{size}"
```

Where in the record the value is kept does not matter: the body can repeat
what an attribute keeps, and an attribute what another one keeps.

A time can go back by a kept number of seconds, so that when something
began agrees with how long it took, to the last digit written:

```yaml
# MySQL's slow query log: when the statement ended, how long it ran, and
# (SET timestamp) when it began.
body: "# Time: {time:date}T{time:hms}.{time:us}Z\n# Query_time: {took=lognorm:1.8:0.4:6}  Lock_time: 0.000004 Rows_sent: {int:0:200}  Rows_examined: {int:1000:900000}\nSET timestamp={time:-took:unix};\n{statement};"
```

Every `{time:-took:...}` of one record goes back by the same amount, so a
timestamp can be put together from parts. `validate` warns when nothing in
the record keeps a number under the name.

**Values a record uses and does not show.** Sometimes the number a time
goes back by is not itself in the record: a session reports when its last
statement began, not how long ago that was. A `keep` section (of a log line
or an event) gives names to values that are made for every record and
written nowhere; each is one placeholder:

```yaml
# pg_stat_activity's query_start, as the server prints a timestamptz
# (2026-12-16 14:03:07.123456+00). The date, the time and the microseconds
# go back by the same amount.
keep:
  ago: "{float:0.01:10:3}"
attrs:
  postgresql.query_start: "{time:-ago:date} {time:-ago:hms}.{time:-ago:us}+00"
```

**The figures of a period.** A report of what happened in the last minute
(so many executions, so many rows, so much time) has more of everything in a
busy minute, and more time in a slow one. `{count}` is a number as
`{lognorm}` makes one, multiplied by how busy the writer is at the record's
moment: the hour of the day, an incident's extra load. `{spent}` is
multiplied by that and, as `{took}` is, by how many times slower an incident
makes the writer. Both are given the figure for mean load:

```yaml
attrs:                           # of an event: a list of values for each
  postgresql.calls: ["{count:420:0.2:0}"]
  postgresql.rows: ["{count:420:0.2:0}"]
  postgresql.shared_blks_hit: ["{count:1680:0.24:0}"]
  postgresql.total_exec_time: ["{spent:1300:0.25:4}"]
```

The counts and times of one record share their scatter. One draw says how
far the record's period was from the usual, and each placeholder applies its
own sigma to it: two counts with the same sigma keep their proportion
exactly (the statement above returns a row for every call, in every
report), and one with a larger sigma swings wider, the same way. A `{spent}`
has half its sigma again of its own, so that the time for each execution is
not the same in every record. Alone, `{count}` and `{spent}` are names like
any other, as `{took}` is.

### Saying what the services really do: `from_topology`

`from_topology` maps a placeholder name of your choosing to something the
service topology knows, and the line is then written about real statements or
requests, in proportion to how often they happen:

| field | value |
|---|---|
| `statement` | the text of a database statement the services run on the instance, as the client sends it and its span carries it |
| `obfuscated` | the same statement as the collector's database receivers report it (below) |
| `namespace`, `collection`, `operation` | its database, table and operation |
| `client` | the service that runs it |
| `client_address` | the address one of that service's instances calls from (its pod's IP); the line then has a variant for each instance |
| `id`, `id_number`, `digest` | an identifier that is always the same for the same statement: 16 hex digits, a whole number, 64 hex digits |
| `id_short`, `id_base32` | the same, in two more shapes: a whole number below 2^32 (an Oracle plan hash value), and 13 digits and letters (an Oracle SQL_ID) |
| `id_caps`, `id_hexed` | the 16 hex digits of `id` in capitals (SQL Server writes a query hash `0x483E47F64ED0F240`), and that text with its `0x` hex-encoded once more, which is what the collector's sqlserver receiver reports as a query hash (`307834383345...`) |
| `calls_per_minute`, `rows_per_minute`, `seconds_per_minute` | how often the services run it on this instance in a minute at mean load, the rows it returns or changes in that time, and the time it takes them |
| `method`, `route`, `path` | a request users make: `GET`, `/products/{id}`, `/products/48213` |
| `status`, `error_status` | what the service answers that request, as its span in the trace has it: `200` (`201` for a POST) when all is well, and `500` when it fails |
| `seconds` | how long the request takes while nothing is wrong, as its trace has it |

Statement fields and request fields cannot be mixed in one mapping. A line
written by an entity that came from a namespace only reports that namespace's
statements. `rows` give the names their values when the topology has nothing
to offer; without `rows` the line is then not written, and `validate` says
so.

**A server's log has the statement; a receiver's event does not.** The
server logs what the client sent (`WHERE id = $1`). The collector's database
receivers pass every statement through an obfuscator before they report it:
a literal or a numbered parameter becomes `?`, tokens are one space apart,
and a list of replaced values is one value. `obfuscated` is the statement
after that, so use it for `db.query.text` in a receiver's events and
`statement` in the server's own log:

```
INSERT INTO reservations (order_id, sku, quantity, expires_at) VALUES ($1, $2, $3, $4)
INSERT INTO reservations ( order_id, sku, quantity, expires_at ) VALUES ( ? )
```

Bind variables (`:1`) and named parameters (`@p0`) are not literals to it
and stay. It also drops the comma between two values it replaced
(`SET a = ? b = ?`); that is what the real one does.

**A line for every request.** A web server or a proxy in front of the
services logs each request once, with the status the service answered and
the time it took. A line that reads request fields and is `per: successes`
or `per: failures` (or has a `role`) is planned once per route, and each of
those follows what its own route goes through in the traces: its share of
the requests, how many of them fail, and how slow they are. An incident
that makes the payment provider fail then makes `POST /checkout` fail here,
while it fails there and as often, and leaves `GET /products/{id}` alone:

```yaml
- rate: 1                   # a line for each request the service answered well
  per: successes
  from_topology: {method: method, path: path, status: status, secs: seconds}
  rows:                     # what stands in when the topology has no requests
    - {method: GET, path: /, status: "200", secs: "0.04"}
  body: '{peer=ip} - - [{time:clf}] "{method} {path} HTTP/1.1" {status} {size=int:240:48000} {took:{secs}:0.45:3}'
- rate: 0.85                # of the failures, most are the service's own 500...
  per: failures
  from_topology: {method: method, path: path, status: error_status, secs: seconds}
  rows:
    - {method: GET, path: /, status: "500", secs: "0.04"}
  body: '{peer=ip} - - [{time:clf}] "{method} {path} HTTP/1.1" {status} {size=int:21:180} {took:{secs}:0.6:3}'
- rate: 0.15                # ...and the rest the proxy's own 502 for a dropped connection
  per: failures
  from_topology: {method: method, path: path, secs: seconds}
  rows:
    - {method: GET, path: /, secs: "0.04"}
  body: '{peer=ip} - - [{time:clf}] "{method} {path} HTTP/1.1" 502 {size=pick:157|157|559} {took:{secs}:0.6:3}'
```

- The rates of the `per: failures` lines add up to 1, so that with the
  `per: successes` line every request is logged once. The lines by status
  then agree with the spans by status, route by route. Records are drawn
  independently, so they agree in what a minute or an hour adds up to and
  not request by request: a line does not belong to one trace.
- `status` and `error_status` are what the service's span says. `seconds`
  is what the route usually takes, and `{took}` makes the line's own time
  from it: scattered around it, and as many times longer as an incident
  makes the route at that moment.
- What the server answers by itself (a redirect, a static file, a health
  check, a client that went away) is no request the services see: give it
  a line of its own, `per: calls`, beside these.

The units in front of the services (NGINX, Apache, HAProxy, IIS) follow all
the requests together in everything else they report: a `role: latency`
level rises while the requests behind it are slow, a `per: failures`
counter while they fail.

**Only some of them: `where`.** Not everything happens to every statement:
only a write, or a SELECT that locks its rows, waits for another
transaction. `where` names fields and the values they may have (a value or a
list; `*` stands for any text, as in a metric's cases), and only the
statements or requests that fit every name are used:

```yaml
- rate: 0.0004
  surge: 0.1
  per: calls
  role: saturation
  entity: database
  where: {statement: ["UPDATE*", "DELETE*", "*FOR UPDATE"]}
  body: "{time:sql} [{pid=int:1000:65000}] app@{postgresql.database.name} LOG:  process {pid} still waiting for ShareLock on transaction {int:700000:99000000} after 1000.{int:100:400} ms"
```

`where` can stand without `from_topology`, as here: the line does not say
which statement waited, but it is only written where one could have. The
database the services only read has no such line. When the topology says
what the services do and none of it fits, the line (or the event) is not
written at all; `rows` stand in only when the topology has nothing to say.

**Only some of the writers: `when`.** The members of a cluster do not all
write the same log: the primary takes the writes, the secondaries
replicate, one broker is the controller. `when` says which of the unit's
instances, or which of the line's entities, write a line, in the words of a
metric's case: each name is an attribute of the line's entity, else a
resource attribute of what the line is written under, else a variable of
the instance (`i`, `instance`, `node`), and the writer must have one of the
values listed for every name:

```yaml
- rate: 0.2
  when: {i: 0}                      # the primary
  body: '{"t":{"$date":"{time}"},"s":"I","c":"STORAGE","msg":"WiredTiger checkpoint"}'
- rate: 0.05
  when: {i: [1, 2]}                 # the secondaries
  body: '{"t":{"$date":"{time}"},"s":"I","c":"REPL","msg":"Scheduling fetcher"}'
- rate: 0.01
  entity: database
  when: {postgresql.database.name: inventory}
  body: "{time:sql} [{int:1000:65000}] LOG:  automatic analyze of table \"{postgresql.database.name}.public.reservations\""
```

`validate` warns about a `when` that names something no writer has, and
about one that fits nobody. An event's rule takes a `when` too (instances
only), so that `name` and `name#standby` can be two different instances'.

**More names, by what the statement is: `cases`.** A mapping can only copy
a field. `cases` give the rows more names whose values depend on the
statement or request, as a metric's cases give some series other numbers:

```yaml
from_topology: {statement: statement}
cases:
  - values: {plan: "Index Scan using {collection}_pkey on {collection}"}
  - when: {operation: [INSERT, UPDATE, DELETE]}
    values: {plan: "ModifyTable on {collection}"}
  - when: {statement: "*ORDER BY*"}
    values: {plan: "Sort over Seq Scan on {collection}"}
body: "duration: {lognorm:640:0.5:3} ms  plan:\n{plan}\nstatement: {statement}"
```

- A case without `when` is for every row. Every case that fits applies, in
  the order written, and a later one replaces what an earlier one gave.
- `when` names fields, with the values `where` takes.
- In a value, `{field}` is that field of the row's statement or request, and
  for a field that is a number `{field*4}` is the field multiplied:
  `"{lognorm:{calls_per_minute*4}:0.2:0}"` is about four of something for
  every call, and `values: {ms: "{seconds*1000}"}` a request's usual time
  in milliseconds, for a log that counts in those (`{took:{ms}:0.5:0}`).
  Other placeholders are left for the record.
- Every row of a log line has every name the cases give, empty where none
  fits; `validate` warns about a name nothing uses. `rows` that stand in for
  a topology give the same names.

## Events

Events are the log records the definitions name (`db.server.query_sample`).
Every event of a unit is emitted without an overlay, with made-up attribute
values; a rule makes them credible.

```yaml
events:
  db.server.query_sample:
    rate: 0.1                    # per second per instance (default 0.02)
    per: calls                   # calls | row (below)
    severity: info
    role: errors
    surge: 0                     # events per second an incident adds, as for logs
    load: 0.5                    # how closely the rate follows activity (default 0.5)
    every: ""                    # in place of a rate: on a timer, as for logs ("1m")
    at: ""                       # the moment of the period ("20s")
    body: ""
    from_topology:               # attribute -> topology field, as for logs
      db.query.text: obfuscated
      db.namespace: namespace
      postgresql.query_id: id_number
    where: {}                    # only the statements that fit, as for logs
    when: {}                     # only the instances that fit, as for logs
    cases: []                    # more attributes, by what the statement is
    rows:                        # used when the topology has nothing
      - {db.query.text: "SELECT 1", db.namespace: shop, postgresql.query_id: "3649855304915468931"}
    sets:                        # further groups; one row of each per record
      wait:
        - {postgresql.state: active, postgresql.wait_event: "", postgresql.wait_event_type: ""}
        - {postgresql.state: active, postgresql.wait_event: DataFileRead, postgresql.wait_event_type: IO}
      blocking:
        - {}                     # an empty row leaves the set's attributes out
        - {postgresql.blocking.pids: "{int:1000:65000}"}
    attrs:                       # the other attributes: one value picked per record
      user.name: [app]
      network.peer.port: ["{int:32768:60999}"]
      postgresql.client_hostname: []     # an empty list leaves the attribute out
```

- `rows` (or `from_topology`) are attributes that belong together: a query,
  its id and its plan. Each record takes one row.
- `sets` are further groups of rows under names of your choosing. Each record
  takes one row from every set, independently. A set row that gives an
  attribute `rows` gave (or a set earlier in the order of their names)
  replaces it in that record: `state: [{}, {}, {}, {sqlserver.command: IDLE_BLOCKER}]`
  changes the command of one record in four.
- `every`, with `at`, puts the event on a timer as it does a log line
  (above): what a receiver collects on an interval. `load: 0` only makes a
  rate steady; its records still come at random moments.
- `keep` holds values the record uses without showing them, as a log line's
  does (above).
- Number the sets (`1-state`, `2-blocked`) when one is meant to override
  another: a session that waits for a lock is `active` and waiting on that
  lock, whatever the first set drew for it. An attribute that any row of a
  set gives is the sets' business: leave it out of `attrs`, and give it in
  every row of some set.
- `attrs` values are picked independently for each record. They may use
  placeholders and the topology value forms.
- `cases` give the rows `from_topology` makes more attributes, by what the
  statement is, as a log line's give it more names: a plan that suits the
  statement, figures that follow from how often it runs. What a case gives
  is the rows' business, like what a set gives: leave it out of `attrs`,
  and give it in the `rows` that stand in for a topology.
- `per: row` is for what a receiver reports about each statement (the
  statements that ran in the last minute, each once). With `every`, all the
  rows are written each period, in their order and a millisecond or two
  apart, as one collection writes them; the `{count}` and `{spent}` figures
  of one collection share their scatter across its rows, so a minute that
  was busy was busy for every statement. With a `rate` instead, each row is
  reported that often, at random moments. Without `per: row` a row comes as
  often as the services run its statement, which suits a sample of what is
  running now.
- Attributes the event declares but the rule does not mention still get
  made-up values. List them all, and check the `sample` output.
- Attributes the rule gives that the event does not declare are kept.

**What a statement did, and how.** Together these make a receiver's
per-statement report agree with the traces. Each statement the services run
is reported once a minute, in the receiver's words, with the calls, rows and
time the topology says it has in a minute, and with a plan for its own
table:

```yaml
db.server.top_query:
  every: 1m                    # the receiver's collection interval
  at: 50s
  per: row                     # every statement, at each collection
  from_topology:
    db.query.text: obfuscated
    db.namespace: namespace
    postgresql.queryid: id_number
  cases:
    - values:
        postgresql.calls: "{count:{calls_per_minute}:0.2:0}"
        postgresql.rows: "{count:{rows_per_minute}:0.2:0}"
        postgresql.total_exec_time: "{spent:{seconds_per_minute}:0.25:4}"
        postgresql.shared_blks_hit: "{count:{calls_per_minute*4}:0.24:0}"
        postgresql.shared_blks_dirtied: "0"
    - when: {operation: [INSERT, UPDATE, DELETE]}
      values:
        postgresql.shared_blks_dirtied: "{count:{calls_per_minute*1.2}:0.3:0}"
```

`calls_per_minute` and its like are the figures at mean load; `{count}` and
`{spent}` make of them what this minute had: more at the busy hours, and
more time while an incident slows the server. The report then agrees with
the traces in what an hour adds up to, and not minute by minute: it does not
count the spans.

**More than one rule for an event.** What an incident brings on is often a
kind of record of its own, not more of the usual: sessions that wait for a
lock, beside sessions that run. A key `name#label`, with a label of your
choosing, is another rule for the event `name`. Each rule is a source of its
own, with its own rate, role, surge, rows and attributes:

```yaml
db.server.query_sample:            # what sessions usually do
  rate: 0.6
  from_topology: {db.query.text: obfuscated}
  attrs:
    postgresql.blocking.pids: ["{}"]
db.server.query_sample#blocked:    # hardly ever, until the server is saturated
  rate: 0.0005
  surge: 0.12
  per: calls
  role: saturation
  from_topology: {db.query.text: obfuscated}
  where: {statement: ["UPDATE*", "DELETE*", "*FOR UPDATE"]}
  attrs:
    postgresql.wait_event_type: [Lock]
    postgresql.blocking.pids: ["{{int:1000:65000}}"]
    postgresql.blocking.wait_duration: ["{waited=int:1:28}"]
    postgresql.blocking.start_time: ["{time:-waited:iso}"]
```

The spec switches an event on or off with all its rules. `sample` shows
each rule under its label.

## Rules of thumb

**Correctness of the format**

- Values that are numbers must be written the way a number prints: `0.5`, not
  `0.50`; `3`, not `3.0`. The same row must read identically whether it was
  inserted directly or went through a collector. A whole attribute value that
  is one `{float}` or `{lognorm}` placeholder is printed that way for you.
- Attribute names and values are what the real receiver or library reports.
  When in doubt read its documentation; do not invent attributes.
- Run `validate` and fix every warning.

**Making it believable**

- Start from a healthy, moderately busy production system. Most error
  counters are zero or nearly so; most queues are empty; most caches hit.
- Limits and capacities are round, familiar numbers (`max_connections` 200,
  16384 slots, 64 MB buffers) and stay constant.
- Things that add up must add up: use `share` for parts of a whole, `twin`
  for metrics that are equal, and keep a used/limit pair consistent with its
  utilisation metric.
- An amount and the count it comes with (bytes and requests, time and
  operations, rows and queries) are a `twin` with `each`: the amount then
  never moves without the count, and their quotient is what you wrote.
- A counter and the gauge of the same thing (CPU time and utilisation,
  energy and power) are `adds_up`: the counter's rate is then the gauge.
- Use `per: calls` for anything driven by traffic, with a factor you can
  defend (commits per query, bytes per request).
- What is counted by how it ended (responses by status, commits and
  rollbacks, hits and errors) is `per: successes` and `per: failures`, so
  that the parts still add up to the calls in an incident. A web server's
  access log does the same line by line.
- Use topology values for names, so that the instance's telemetry and the
  traces of its clients tell one story.
- Sizes grow (`growth`); counters of rare events have small rates
  (`base: 0.0002`), not zero, unless the feature is unused.
- Give incident behaviour to the handful of metrics an operator would watch
  (`role: saturation` on connections and queue depth, `errors` on failures,
  `latency` on durations). Leave the rest alone, and say `role: none` where
  the heuristics guessed a role the metric should not have.
- What is zero on a healthy system and not during an incident (evictions,
  rejected connections, lock timeouts) is a `surge` on a base of 0. What
  runs out (free memory, available slots, a hit ratio) is a negative one.
- Where one attribute value, one instance or one service is not like the
  rest (the primary, the system database, the idle state), say so with a
  case rather than settling for numbers that suit none of them.
- Write the logs a healthy system writes all day (access lines, checkpoints,
  compactions, GC), the occasional warning, and the errors that appear when
  something is wrong (`role: errors`, or a `surge` for lines that are never
  written otherwise).
- What happens by the clock is on a timer (`every`): a scheduled job's
  line, and what a receiver collects on an interval (the top queries, a
  job's last run), with `{count}` and `{spent}` for the figures of that
  interval. What a receiver samples (the sessions running now) has a rate.

## What the format cannot say

Worth knowing before trying:

- **A case changes numbers, not structure.** `cases` give some series of a
  metric other numbers or another model; which attributes a metric has,
  which entity reports it and which metrics a unit reports are the same for
  every instance.
- **An incident is the same everywhere it reaches.** The spec's incident
  picks its targets; an overlay cannot make one replica the one in trouble,
  only make one respond differently (a case with another `role` or
  `surge`).
- **One role for a series.** A series answers one kind of incident: a
  queue that grows when the server is saturated cannot also grow when it is
  slow. Pick the one an operator would expect, or split the metric's series
  with cases.
- **Metric values are not tied to each other** except through `twin` (the
  same events), `adds_up` (a counter of a gauge), `share` (parts of a
  whole) and `per: failures` with `per: successes` (the calls by how they
  end). A total and its parts reported as separate metrics, or a maximum
  and its average, agree only as closely as their rules and their noise
  make them. A twin's events cannot be divided among the rows of another
  metric, and nothing ties the values of one instance to another's.
- **No thresholds.** Nothing happens because a value crossed a line: a
  warning that is written when the disk is 90% full is a line with a
  `saturation` role beside a ratio with one, not a consequence of it.
- **Within one record**, values are tied by kept names, `rows`, `sets` and
  the scatter `{count}` and `{spent}` share, and no further: there is no
  arithmetic beyond a time that goes back by a kept number and a field
  multiplied in a row's case, and what is made for each record cannot stand
  inside another placeholder.
- **Records are independent.** Each line and event has its own rate; a
  sequence that belongs together (a restart's five lines, a blocked session
  and its blocker, the lines of one connection with its id) does not
  arrive together, and nothing advances from one record to the next except
  `{seq}`. A line about a request is not the line of one trace: lines and
  spans agree in how many there are, route by route, and not one to one.
  (The rows of a `per: row` event on a timer do arrive together.)
- **A timer is all the schedule there is.** `every` and `at` put a line or
  an event at fixed moments, the same for the whole run, and it depends on
  nothing: a line cannot come five seconds after another, a job cannot be
  late or skipped while an incident lasts, and what is on a timer takes no
  role or surge. Two lines on the same timer are written within the same
  half second, in no fixed order. (A metric has `age` and `timestamp` with
  a `period`.)
- **Who is the primary does not change.** `when` and a metric's cases can
  tell the instances apart (`i: 0`), for the whole run: there is no
  failover.
- **Figures from the topology are for mean load.** `calls_per_minute` and
  its like, and a request's `seconds`, are numbers of the plan. `{count}`,
  `{spent}` and `{took}` make a record's figure follow the hour of the day
  and an incident, as the writer goes through them, not the one statement
  or request: a statement that only a failing route runs is reported like
  the rest.
- **A rate only counts up**, so it takes no negative `surge`: what an
  incident takes away from a counter's pace is a `per: successes`, or a
  level.
- **A merge key cannot be overridden** in a metric rule or a case:
  `{<<: *common, base: 6}` is a duplicate key when `common` gives a `base`.
  Keep what differs out of the anchor.
- **Counters start at zero** where the run starts, beside uptimes of weeks.
- **A state does not change.** The `current` state holds for the whole run,
  in an incident too.
- **Metrics cannot be switched off here.** Which metrics a unit reports is
  the spec's business; an overlay can only make one report zeros.
