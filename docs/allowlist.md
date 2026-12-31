# The allowlist / consent-tier schema

`schema/allowlist/v1.yaml` is the single source of truth for two things,
both enforced in `public` before a row is ever written:

1. **Layer 2 semantic validation** — which metric names, span name
   patterns, and log event names we accept at all, and which attributes
   each may carry.
2. **Consent-tier field mapping** — the minimum tier (`anonymous` /
   `basic` / `full` / `optin_plus`) a record must declare for each
   attribute to be retained.

Nothing in `internal/otlp` (the ingest path) hardcodes an event name or
attribute key — everything resolves through `internal/allowlist.Schema`,
loaded from this file at startup and hot-reloadable
(`internal/allowlist/loader.go` watches the file via `fsnotify`; a reload
that fails to parse/validate is logged and discarded, so a bad edit never
takes ingest down or silently opens it up — the previously-loaded schema
keeps serving).

## File shape

```yaml
schema_version: 1
supported_signal_types: [metrics, logs, traces]
standard_resource_attributes: [service.name, telemetry.sdk.name, ...]

consent_tiers:
  - { name: anonymous, rank: 0 }
  - { name: basic,     rank: 1 }
  - { name: full,      rank: 2 }
  - { name: optin_plus, rank: 3 }

attributes:
  cli.command.exit_code:
    type: int
    min_tier: anonymous
    sensitive: false
  cli.error.reason:
    type: string
    max_length: 64
    pattern: "^[a-z0-9][a-z0-9._-]*$"   # optional, string only; anchor it
    min_tier: basic
    sensitive: false

metrics:
  - name: cli.command.invocations
    type: sum
    unit: "1"
    allowed_attributes: [cli.command.name, cli.command.exit_code, ...]
  - name: cli.counter
    type: sum
    temporality: delta                 # optional, sum only: reject other temporalities
    required_attributes: [cli.counter.name]  # optional: reject points that lose these
    allowed_attributes: [cli.counter.name, cli.counter.label, ...]
  - name: cli.measure
    type: histogram
    unit: ms
    temporality: delta                 # optional, sum and histogram: reject other temporalities
    explicit_bounds: [1, 5, 10, ...]   # optional, histogram only: the only bucket bounds accepted
    allowed_attributes: [cli.measure.name, cli.measure.label, ...]

spans:
  - name_pattern: "cli.command.*"     # trailing "*" wildcard only
    allowed_attributes: [...]

logs:
  - event_name: cli.error.raised
    allowed_attributes: [...]
```

`attributes` is the shared dictionary — every `allowed_attributes` entry
under `metrics`/`spans`/`logs` must reference a key defined here
(`Schema.finalize()` fails fast at load time if not). This is what lets one
attribute (e.g. `cli.version`) be reused across many event types without
redefining its type/bounds/tier each time.

## Enforcement pipeline (`internal/consent.EvaluateEvent`)

For each span / log record / metric data point:

1. **Name lookup.** `MetricByName` / `MatchingSpanDef` / `LogEventByName`.
   Not found → **reject the whole record.** We do not accept arbitrary
   names, per the hard requirement — nothing gets silently
   accepted-and-dropped.
2. **Tier resolution.** `cli.analytics.tier` is read from record-scope
   attributes first, falling back to resource-scope
   (`internal/consent.ResolveTier`). Missing or unrecognized → reject
   (Layer 1: required attribute).
3. **Ceiling capping.** `effective_tier = min(declared_tier, tenant.tier_ceiling)`.
   If declared > ceiling and the tenant's `tier_enforcement_mode` is
   `reject`, the whole record is rejected; if `strip`, it's accepted at
   the capped tier.
4. **Per-attribute filtering.** For every attribute still on the record:
   dropped (not reject-the-record) if it isn't in this event's
   `allowed_attributes` and isn't a `standard_resource_attributes` entry,
   fails its `type`/`max_length`/`enum`/`pattern` check
   (`internal/allowlist.CheckAttribute`), or has a `min_tier` above the
   effective tier. A single malformed or over-scoped field degrades the
   record; it doesn't nuke an otherwise-valid one.
5. **Required attributes.** A metric data point that no longer carries one
   of its metric's `required_attributes` after step 4 is rejected: it would
   mean nothing. Before any of this, a metric with a declared `temporality`
   is rejected whole if it was sent with another one, and a `monotonic`
   sum's data point is rejected if its value is negative or not finite. A
   metric with declared `explicit_bounds` is rejected whole if it isn't in the
   declared `unit`, and a data point of it is rejected if its bucket bounds
   differ, its bucket counts don't add up to its count, or its sum, min or max
   is negative or not finite.

Every drop/reject is logged with the reason and the attribute *key* —
never the value, since the value may be exactly the sensitive thing being
dropped.

## Consent tiers

| Tier | Adds |
|---|---|
| `anonymous` | Aggregate-only shape: `cli.command.name`, `cli.command.exit_code`, `cli.command.outcome`, `cli.command.duration_ms`, `cli.version`, `cli.os`, `cli.arch`, `cli.is_ci`, vendor counters (`cli.counter.name`, `cli.counter.label`; **see the warning under "Vendor counters"**) and vendor durations (`cli.measure.name`, `cli.measure.label`; **see "Vendor measures"**), and the steps of a run (`cli.step.*`; **see "Steps"**). |
| `basic` | Opaque `cli.session_id`/`cli.install_id` (random UUIDs, not identity-linked), `cli.flag.names` and `cli.flag.defaults` (names only, not values), shell/terminal metadata, the coarse `cli.error.type` category and the vendor's finer `cli.error.reason` (see below), and process resource usage on the command span (`cli.process.peak_rss_bytes`, `cli.process.cpu_time_ms`), and build footprint on `cli.session.started` (`cli.binary.size_bytes`, `cli.startup.duration_ms`), and the environment of a session on `cli.session.started` (`cli.shell`, `cli.terminal`, `cli.stdout.is_tty`, `cli.runtime.name`/`version`, `cli.config.customized_count`, `cli.auth.state`; `GET /v1/metrics/session-environment`)., and the nearest known command to a mistyped one on `cli.command.unknown` (`cli.command.suggestion`; see "Unknown commands"; the event itself is accepted at `anonymous` as a bare count). |
| `full` | Error diagnostics (`cli.error.message`/`stacktrace`), the full allowlisted attribute set for allowed events. |
| `optin_plus` | Fields marked `sensitive: true` explicitly: `cli.args.raw`, `cli.env.vars`, `cli.host.name`, `cli.user.name`, `cli.path.raw`. Only accepted if **both** the tenant's ceiling is `optin_plus` and the record itself declares it. |

## Flags (`cli.flag.names`, `cli.flag.defaults`)

`cli.flag.names` lists the flags the user set. `cli.flag.defaults`, on the
`cli.command.*` span only, lists the other flags the command accepts, which
ran with their default. Together they are every flag of the run. Neither
carries a value, not even a default one: a default can be computed on the
user's machine (a home directory, an environment variable).

## Outcome (`cli.command.outcome`)

A non-zero exit code is not always a failure: a vulnerability scanner or a
linter uses it to say it found something. The server can't tell, since the
same code can also mean the tool broke, so the CLI declares it: `success` or
`failure`, on the `cli.command.*` span and on `cli.command.completed`.

Without it the exit code decides, non-zero being a failure. The outcome feeds
the error rate, retries, repeated failures and an install's first success. The
exit code is always stored and reported as sent.

## Steps (`cli.step.*` spans)

A command that does several distinct things (the checks of a scan, the phases
of a build) reports each as a span named `cli.step.<name>`, child of its
`cli.command.*` span. The span's own times are the step's duration.

| Attribute | Meaning |
|---|---|
| `cli.step.name` | which step |
| `cli.step.status` | `ok`, `skipped` or `error` |
| `cli.step.reason` | why it was skipped or failed |
| `cli.step.runs`, `cli.step.failed_runs` | how often it ran and failed, when one span covers a step repeated over several items |
| `cli.step.requests` | network requests sent |
| `cli.step.findings`, `cli.step.clean_findings` | what it looked for and found, and looked for and did not find |

They are accepted at `anonymous`, like vendor counters, so the same rule
applies: every value is an identifier fixed in the CLI's code, never user
input. The schema `pattern` drops anything else, for lists when any item
fails it.

`GET /v1/traces` lists runs and leaves steps out; `GET /v1/traces/{trace_id}`
returns them. It returns at most 500 spans, so report a step repeated over
many items as one span with `cli.step.runs`.

## Error reasons (`cli.error.reason`)

`cli.error.type` is a coarse category (network, timeout, ...). A vendor with
its own fixed list of failure causes ("no token", "invalid url", "failed to
read config file") sends one of them as `cli.error.reason`, on the
`cli.errors` metric and the `cli.error.raised` event, next to the category.
It is `basic` tier because it is meant to be an identifier defined in the
CLI's code, never the error text.

**The SDK does not scrub the value**: it sends whatever the CLI passes. Two
guards on the server keep a vendor bug (say, putting the error message or
user input in the field) from leaking free text or blowing up storage:

1. **Format.** The schema `pattern` `^[a-z0-9][a-z0-9._-]*$`, with
   `max_length: 64`: lowercase letters, digits, `.`, `_` and `-`, starting
   with a letter or digit. A value that doesn't match is dropped like any
   other invalid attribute, and the record is kept without it. No spaces,
   slashes, quotes or uppercase get through, so paths and sentences can't.
2. **Cardinality.** Each tenant has a vocabulary of at most
   `public.max_error_reasons_per_tenant` distinct reasons (default 100),
   kept in the `error_reasons` table. A reason already in it is stored
   as-is; a new one is admitted while there is room (within a batch, most
   frequent first, then by name), and otherwise stored as `other`. Folded
   records are counted per tenant in `error_reason_overflow`
   (`folded_count`, `last_folded_at`) and logged as a warning. `other` is
   reserved: always accepted, never counted toward the cap, so a vendor
   that sends it literally mixes with folded values. Reasons not seen for
   the tenant's logs retention window are dropped by `argvio retention
   sweep`, which frees their slots.

The cap is applied in the ingest pipeline after allowlist filtering and
before the rows are written (`internal/otlp/reasons.go`). Records without
the attribute (older SDKs) are unaffected.

`GET /v1/metrics/error-types?group_by=reason` breaks each category down by
reason, per command; without `group_by` the response is unchanged. Like the
category, it is read from `cli.error.raised` events, so it only counts what
the SDK sent as events. No continuous aggregate reads `cli.errors` from the
`metrics` table, so carrying the reason on it needed no rollup change or
backfill.

## Vendor counters (`cli.counter`)

> **Warning: counters are accepted at the `anonymous` tier.** They are
> reported from CI and from users who allow no install identifier, under the
> lowest consent level there is. `cli.counter.name` and `cli.counter.label`
> must be **fixed identifiers chosen in the CLI's code**: never user input,
> file paths, host names, URLs, tokens, or anything derived from them. The SDK
> does not scrub them.

`cli.counter` is one generic counter for things specific to a vendor's
product ("OpenAPI security schemes seen, by type", "rules generated, by HTTP
verb"), so a new one needs no server change. It is a `sum`, `monotonic`,
unit `1`, and must be sent with **delta** temporality: each data point adds
its value to the counter named by `cli.counter.name`, optionally broken down
by `cli.counter.label`. It may also carry `cli.command.name`, `cli.version`,
`cli.os`, `cli.arch` and `cli.is_ci`, and nothing that identifies an install
or a session.

What the server enforces:

1. **Shape.** A `cli.counter` metric sent with cumulative temporality is
   rejected whole (summing cumulative points would double count), and a data
   point with a negative or non-finite value is rejected.
2. **Format.** Name and label have the same `pattern` and `max_length: 64`
   as `cli.error.reason`: `^[a-z0-9][a-z0-9._-]*$`. A label that fails it is
   dropped (the point is kept, unlabelled); a name that fails it, or is
   missing, rejects the point, since `cli.counter.name` is a
   `required_attributes` entry.
3. **Cardinality**, per tenant, in the `counter_names` and `counter_labels`
   tables: at most `public.max_counter_names_per_tenant` distinct names
   (default 200) and `public.max_counter_labels_per_name` distinct labels per
   name (default 50). A value already in the vocabulary is stored as-is; a new
   one is admitted while there is room (within a batch, most frequent first,
   then by name). Past the name cap the point is stored under the name
   `other` without a label; past a label cap it keeps its name and its label
   becomes `other`. A name sent as `other` literally also loses its label.
   Folded points are counted per tenant in `counter_overflow`
   (`folded_names`, `folded_labels`, `last_folded_at`), logged as a warning,
   and reported by the API. Values not seen for the tenant's logs retention
   window are dropped by `argvio retention sweep`, freeing their slots.

The caps are server config rather than schema: they bound storage per tenant,
like `public.max_error_reasons_per_tenant`, and changing them needs no
schema reload. They are applied in the ingest pipeline after allowlist
filtering and before the rows are written (`internal/otlp/counters.go`).

`GET /v1/metrics/counters` lists the counter names with their totals over a
window and the fold counts; with `name=` it returns that counter's time
series (hour/day/week/month) and its top labels. Both read the
`cagg_counters_hourly` / `cagg_counters_daily` rollups (docs/schema.md). No
per-install distinct count is offered: the points carry no install id, by
design.

## Vendor measures (`cli.measure`)

> **Warning: measures are accepted at the `anonymous` tier**, exactly like
> counters (see the warning under "Vendor counters"). `cli.measure.name` and
> `cli.measure.label` must be **fixed identifiers chosen in the CLI's code**:
> never user input, file paths, host names, URLs, tokens, or anything derived
> from them. The SDK does not scrub them.

`cli.measure` is the counterpart of `cli.counter` for durations: one generic
instrument for how long things specific to a vendor's product take (external
tools, network probes, scans), so a new one needs no server change. It is a
`histogram`, unit `ms`, and must be sent with **delta** temporality: each data
point holds the durations recorded since the last export for the measure named
by `cli.measure.name`, optionally broken down by `cli.measure.label`. It may
also carry `cli.command.name`, `cli.version`, `cli.os`, `cli.arch` and
`cli.is_ci`, and nothing that identifies an install or a session. Compose a
label such as `hmac-sha256` to correlate several dimensions within the
64-byte / per-name label limits; arbitrary numeric attributes are not
supported.

The buckets are fixed by the server so that SDKs in different languages
agree and their counts can be added: `explicit_bounds` in the schema, in
milliseconds,

    1, 5, 10, 50, 100, 500, 1000, 5000, 10000, 60000, 300000

that is 12 buckets, `(-inf, 1]` to `(300000, +inf)`. SDKs configure their
histogram view with exactly these.

What the server enforces:

1. **Shape.** A `cli.measure` metric that is not a histogram in `ms` with
   delta temporality is rejected whole. A data point whose bucket bounds
   differ from the above, whose bucket counts don't add up to its count, or
   whose sum, min or max is negative or not finite, is rejected.
2. **Format.** Name and label have the same `pattern` and `max_length: 64` as
   counters: `^[a-z0-9][a-z0-9._-]*$`. A label that fails it is dropped (the
   point is kept, unlabelled); a name that fails it, or is missing, rejects
   the point, since `cli.measure.name` is a `required_attributes` entry.
3. **Cardinality**, per tenant, in the `measure_names` and `measure_labels`
   tables: at most `public.max_measure_names_per_tenant` distinct names
   (default 100) and `public.max_measure_labels_per_name` distinct labels per
   name (default 50), independent of the counter caps. Folding works as for
   counters: past the name cap the point is stored under the name `other`
   without a label, past a label cap its label becomes `other`, folded points
   are counted in `measure_overflow` (`folded_names`, `folded_labels`,
   `last_folded_at`), logged as a warning and reported by the API, and
   `argvio retention sweep` frees the slots of values no longer sent. The cap
   is applied in the ingest pipeline after allowlist filtering and before the
   rows are written (`internal/otlp/measures.go`).

`GET /v1/metrics/measures` lists the measure names with their count, sum,
min, max and p50/p95/p99 over a window, and the fold counts; with `name=` it
returns that measure's series (hour/day/week/month) and the same statistics
per label, all narrowable by version, OS, arch, command and CI. Both read the
`cagg_measures_hourly` / `cagg_measures_daily` rollups (docs/schema.md). The
percentiles are **estimates**: the rollups keep the summed count of each
bucket, and the percentile is interpolated inside the bucket it falls in
(`internal/storage/measure_percentiles.go`), so they are only as precise as
the bucket is narrow (a p95 of 700 ms means somewhere in 500-1000 ms) and
clamped to the observed min and max. Changing the bounds takes a new
migration, since the rollups have one column per bucket.

## Vendor values (`cli.value`)

> **Warning: values are accepted at the `anonymous` tier**, with the same
> naming rules as counters.

Counters lose the per-run shape ("vulnerabilities **per scan**", "share of
scans that found something") and `cli.measure` is milliseconds only.
`cli.value` is a delta histogram of a quantity a CLI records **once per
run**, zeros included: `cli.value.name`, an optional label or dimensions,
and `cli.value.unit` (`1` by default, `By` or `%`; the instrument's own unit
is always `1`). Its bounds are fixed, `0, 1, 2, 5, 10, 20, 50, 100, 200, 500,
1000, 5000, 10000, 100000`; points with other bounds or a negative value are
rejected. The first bucket, `(-inf, 0]`, counts the runs that recorded
nothing, which makes the **hit rate** (`1 - bucket0 / count`) exact.

Names and labels are capped like counters'
(`public.max_value_names_per_tenant`, `public.max_value_labels_per_name`,
overridable per tenant; `value_names`, `value_labels`, `value_overflow`,
`value_dim_values`). `GET /v1/metrics/values` returns count, sum, mean,
min, max, estimated p50/p90/p99 and the hit rate, per bucket, label and
dimension group, off `cagg_values_hourly` / `cagg_values_daily`.

## Reach (`cli.install_id` on vendor metrics)

At basic tier and above, the SDKs attach `cli.install_id` to `cli.counter`,
`cli.measure` and `cli.value` data points (it's stripped below basic, like
everywhere else). It is one value per process, so in-memory aggregation
doesn't grow. The rollups keep a HyperLogLog sketch of it and how many data
points carried one (`migrations/0022`), never the ids themselves, and
`reach=true` on the detail endpoints returns installs reached, the share of
data points that reported one, and the share of the tenant's active
installs. Because anonymous points never carry an id, installs reached is a
**lower bound**; no endpoint lists install ids.

## Dimensions (`cli.dim.*`)

> **Warning: dimensions are accepted at the `anonymous` tier**, like the
> counters and measures they break down. Keys and values must be fixed
> identifiers chosen in the CLI's code (a severity, a check id), never user
> input or anything derived from it.

One label can't say "vulnerabilities by severity **and** by check". So a
`cli.counter`, `cli.measure` or `cli.value` data point may carry up to
`public.max_metric_dims` (default 3) named dimensions as `cli.dim.<key>`
attributes: `cli.dim.severity=high`, `cli.dim.check=bola`.

`cli.dim.*` is an **attribute family**: a key ending in `.*` under
`attributes:` stands for every key with that prefix whose remainder matches
its `key_pattern`, and listing the family key in a metric's
`allowed_attributes` accepts all of them. Every member gets the family's
type, value `pattern`, `max_length` and `min_tier`. A family must have a
`key_pattern`, and only a family may.

At ingest (`internal/otlp/dims.go`), after allowlist filtering:

1. A point is **rejected**, never stored without the dimension, if a
   `cli.dim.*` attribute was dropped (invalid key or value, too long), if it
   has more than `public.max_metric_dims` dimensions, or if it has both a
   `cli.dim.label` and a label. Storing it without one would merge it into
   another series.
2. The dimensions are folded into one **canonical tuple**, keys sorted,
   `check=bola;severity=high`, stored as the point's label; the `cli.dim.*`
   attributes are not stored. A label sent next to dimensions becomes the
   dimension `label` (`label=bearer;severity=low`). A point with a label and
   no dimensions is stored exactly as before, and reads as the dimension
   `label`.
3. Each dimension value is checked against the tenant's vocabulary
   (`counter_dim_values` / `measure_dim_values`): at most
   `public.max_dim_values_per_key` distinct values per (name, key). A new
   value past the cap is stored as `other` **inside the tuple**
   (`check=other;severity=high`), so the other dimensions keep their exact
   breakdown, and the point is counted in `folded_dim_values`.
4. The tuple then goes through the label cap as any label does: the
   `*_labels_per_name` caps bound the tuples per name. A tuple past it is
   stored as `other`, which reads as `other` for every dimension.

Every vendor-metric cap (`max_counter_*`, `max_measure_*`, `max_metric_dims`,
`max_dim_values_per_key`) can be overridden for one tenant with
`argvio tenant config --max-...` (`tenant_config`, docs/configuration.md), so
a project with many checks gets room without raising every tenant's limit.

The rollups need no change: they already group by label. With `name=`,
`/v1/metrics/counters` and `/v1/metrics/measures` take `group_by=<key>` (up
to two keys) to add `groups`, each with its dimension values, window total
or statistics and series, and `where=<key>:<value>` (repeatable; values of a
key are ORed, keys ANDed) to narrow the series, labels and groups. A point
without the grouped key is in the group whose value is `null`.

### Plan as a dimension (feature usage by plan)

Argvio has no plan or entitlement model: a plan is **vendor data**. A CLI that
wants "feature usage by plan" tags its feature counters with `cli.dim.plan`,
next to a `cli.dim.feature`:

```
cli.counter.name = feature.used
cli.dim.feature  = export
cli.dim.plan     = pro
```

stored as the label `feature=export;plan=pro`. No schema or tenant-config
change is needed; `cli.dim.*` already covers it.

- **Coarse, fixed plan names only** (`free`, `pro`, `enterprise`), chosen in
  the CLI's code. Never an account, organization or customer id, a seat count,
  an email or anything else unique per customer: dimensions are accepted at
  the `anonymous` consent tier, so the value is collected from every user
  whatever they consented to.
- A plan name is not personal data, but the plan of a single customer on a
  bespoke plan can identify them. Use a generic name for those (`custom`).
- Keep the plan **independent of the account**: an SDK reads it from its own
  local state, and omits `cli.dim.plan` when it does not know it, rather than
  sending `unknown` or a guess. A point without the key is grouped under `null`.

Read it with `group_by` repeated or comma-separated:

```
GET /v1/metrics/counters?name=feature.used&group_by=feature&group_by=plan
```

Each group has `dims: {feature, plan}`, its `total` and its `series`; add
`where=plan:pro` to narrow to one plan. Past `public.max_dim_values_per_key`
distinct plans (default 50, so only a misbehaving SDK gets there) a new plan is
stored as `other` inside the tuple: the feature breakdown stays exact and the
extra plans read as `plan=other`, counted in `folded_dim_values`.
`TestProcessMetrics_FeaturePlan_Live` covers this end to end.

The SDKs (argvio-go, argvio-node) can attach it today by passing `cli.dim.plan`
as a counter attribute. A typed helper (for instance one that sets the plan
once per process, so every feature counter carries it) would be a convenience
in those repositories, not a server change.

## Unknown commands (`cli.command.unknown`)

> **Warning: a mistyped command is arbitrary user input.** It can be a typo of
> a command, but also a pasted token, a path, or a sentence. **Never send what
> the user typed, or any part or transformation of it** (a prefix, a hash, a
> length, the flags that followed it). The server cannot tell a command name
> from typed text, so keeping it out is the SDK's job; the server's guards below
> are a second line, not a licence.

`cli.command.unknown` is the log event for one attempt to run a command that
does not exist. It is for the SDK or the CLI's command framework to emit when
its own dispatcher finds no match, and it has no counterpart in the
`cli.command.*` spans or in `cli.command.invocations`: an attempt is not an
invocation.

**What to send**, and nothing else:

| Attribute | Tier | Rule |
|---|---|---|
| `cli.command.suggestion` | `basic` | Optional. The nearest **known** command name, taken from the CLI's own command table (e.g. `deploy.push`), at most 128 bytes. Omit it when no command is close enough. |
| `cli.version`, `cli.os`, `cli.arch`, `cli.is_ci` | `anonymous` | As on other events. |
| `cli.analytics.tier` | | As on every record. |

**What not to send.** `cli.command.name` is not allowed on this event (it is
the name of a command that ran), nor are `cli.flag.names`, `cli.args.raw`,
`cli.help.flag` or any error attribute: the server drops them. Leave the OTLP
log body empty. The event is marked `drop_body: true` in the schema, so the
body is discarded at every tier, `full` and `optin_plus` included, where other
events keep it.

**Anonymous tier is the counter.** At `anonymous` the suggestion is stripped
(it is `basic`), and what remains is a bare attempt, which still counts toward
the attempt rate. There is no separate counter metric: emit the event at the
consent tier the user is at. A CLI that cannot compute a suggestion emits it
without one.

What the server enforces:

1. **Allowlist and tier.** Only the attributes above are kept. The
   suggestion is stripped below `basic` and dropped when over 128 bytes (the
   attempt is kept). The body is always dropped.
2. **Results never contain a suggestion the tenant has not reported.** The
   suggestion is stored as sent, so a client that puts typed text in it gets it
   stored (in `log_attributes`, like any attribute) but never returned.
   `GET /v1/metrics/unknown-commands` lists a suggestion only when it equals a
   `command_name` the tenant has reported, the set behind
   `GET /v1/meta/dimensions`; every other one is counted in `other` as a number
   of attempts and of distinct suggestions, never as text. Known commands past
   the `limit` fold into `other` too, so the response is bounded.
3. **Rate.** The endpoint reports attempts per bucket next to the command
   invocations of the same bucket (the command stats rollups), and their ratio.

Because the second guard compares with commands the tenant has reported, make
suggestions the same strings as `cli.command.name` (the same dotted path), or
they are folded. See `docs/journey-telemetry-design.md` "Unknown commands" for
the reasoning.

## Long-running processes (`cli.service.*`)

Most commands run for milliseconds and report once, at exit. A long-running
command (`serve`, a daemon, a watcher, a language server) can run for days, so
an exit-time report shows nothing while it runs, nothing at all if it is
killed, and drags command latency up when it finally arrives. An SDK in
**service mode** reports such a command through three log events instead of a
`cli.command.*` span:

| Event | When | Attributes, besides command, version, OS, arch, CI and the session and install ids |
|---|---|---|
| `cli.service.started` | once, when the command begins | `cli.service.heartbeat_interval_ms`, `cli.deployment.kind` |
| `cli.service.heartbeat` | every interval while it runs | `cli.service.uptime_ms`, `cli.service.heartbeat_interval_ms`, `cli.process.rss_bytes`, `cli.process.peak_rss_bytes`, `cli.process.cpu_time_ms` |
| `cli.service.stopped` | once, when it ends and can still report | `cli.service.uptime_ms`, `cli.service.stop_reason`, `cli.command.exit_code`, `cli.process.peak_rss_bytes`, `cli.process.cpu_time_ms` |

Rules for SDKs:

- **No command span** for the service command, so it never counts in command
  latency, error rate or frequency. `cli.session.started` is still sent once
  per process, as for any command.
- **The session id ties a run together.** Lifecycle events without
  `cli.session_id` (anonymous tier) are stored but can't be folded into a run.
- **Heartbeats are flushed when sent**, not batched until exit, and so is the
  stop event before the process exits. The interval is the SDK's choice (15
  minutes is a good default); send it on every event that allows it, since the
  server judges a silent run against it.
- **Stop reasons** (`cli.service.stop_reason`): `shutdown` for a graceful stop
  (a signal, an API call), `error` when the command ended on an error,
  `panic` for a crash the process could still report, `idle` when it stopped
  itself for lack of work, `upgrade` when it restarted into a new version,
  `other` for anything else.
- **Deployment kind** (`cli.deployment.kind`): `kubernetes`, `container`,
  `systemd`, `launchd`, `windows_service` or `unmanaged`, as the SDK detects
  it.

What the server does with them:

1. **Bounds.** Uptime (0 to 400 days), heartbeat interval (1 second to 1 day),
   RSS, peak RSS and CPU time (the bounds of the command span's resource
   usage) outside their range are dropped, keeping the rest of the record.
2. **Runs.** Ingest folds the events into `service_runs`, one row per
   (tenant, session id); see docs/schema.md. Events may arrive out of order or
   twice.
3. **Lost runs.** A run with no stop whose last event is older than three
   heartbeat intervals (one hour when the interval is unknown) is counted as
   lost: killed, crashed or cut off. This is decided when reading, so a run
   that resumes heartbeats is running again.
4. **Active installs.** `cli.service.heartbeat` counts toward active installs
   (`/v1/metrics/active-installs`, reach, the `active_installs` ratio
   operand), so a server started on Monday and still up on Friday is active
   every day in between. It never counts as a session.

`GET /v1/metrics/runtime` and `GET /v1/metrics/runtime/series` read the runs;
see `openapi/openapi.yaml`.

### Settings (`cli.service.config`)

How a server is configured is most of how it is used. `cli.service.config` is
a snapshot of the process's settings, sent after `cli.service.started` and
again after each configuration reload, one `cli.setting.<key>` attribute per
setting:

```
cli.setting.storage = postgres
cli.setting.tls     = on
cli.setting.auth    = oidc
```

> **Warning: settings are accepted at the `anonymous` tier.** Keys and values
> follow the `cli.dim.*` rules (`^[a-z0-9][a-z0-9._-]*$`, 64 characters) and
> must be chosen in the product's code: a backend name, `on`/`off`, a mode.
> Never a path, a host, a URL, a port, a size the user typed or a secret, even
> reduced to that format.

The server drops a key or value that fails its pattern (the rest of the event
is kept) and the settings past the first 32 in key order. The latest snapshot
of a run is kept on its `service_runs` row; `GET /v1/metrics/runtime/settings`
counts, per setting and value, the runs (and installs) overlapping the range
that use it.

### Memory by uptime and gauges

`GET /v1/metrics/runtime/memory` compares `cli.process.rss_bytes` from
heartbeats per version and uptime band (`<1h`, `1-6h`, `6-24h`, `1-3d`,
`3-7d`, `>7d`): resident memory that keeps climbing from band to band in one
version points to a leak. It reads raw heartbeat logs, so it covers the logs
retention window at most.

Other readings sampled over time (open connections, queue depth, items
watched) need no new metric: SDKs record the current reading of each gauge at
every heartbeat as a `cli.value` data point (see "Vendor values"), so its
distribution, percentiles and reach come from the value queries.

## Operations (`cli.operation.duration`)

> **Warning: operation names are accepted at the `anonymous` tier.** A name must
> be a **template from the product's code or router** (`GET /users/{id}`,
> `textDocument/hover`, `/pkg.Service/Method`, `job.reindex`), never a concrete
> request path, a query string, a host name or anything a caller sent. The SDK
> does not scrub it.

Inside a long-running process the unit of work is an operation, not a command.
`cli.operation.duration` reports them without one record per request: the SDK
aggregates calls in the process and exports a **delta histogram** periodically,
in milliseconds, with exactly the `cli.measure` bounds.

| Attribute | Tier | Rule |
|---|---|---|
| `cli.operation.name` | `anonymous` | Required. Up to 128 characters matching `^[A-Za-z0-9/][A-Za-z0-9 ._/{}:*-]*$`: letters, digits, space, `.`, `_`, `/`, `{`, `}`, `:`, `*` and `-`. Requests matching no route are reported as `unmatched`. |
| `cli.operation.kind` | `anonymous` | `http`, `grpc`, `rpc`, `job`, `event` or `other`. |
| `cli.operation.outcome` | `anonymous` | `ok`, `client_error` (the caller was at fault: HTTP 4xx), `server_error` (the process failed: HTTP 5xx) or `canceled`. |
| `cli.install_id` | `basic` | For the number of installs using an operation. |
| `cli.command.name`, `cli.version`, `cli.os`, `cli.arch`, `cli.is_ci` | `anonymous` | As on other metrics. |

What the server enforces:

1. **Shape.** As for `cli.measure`: delta temporality, unit `ms`, the fixed
   bounds, and consistent counts. A point whose name fails the pattern is
   rejected, since the name is required.
2. **Templates, not paths.** A name with a segment (split on `/`, space and
   `:`) that is all digits, a UUID or a hex string of 16 characters or more
   with a digit in it is stored as `other`, and a warning is logged: it means
   a raw path was sent instead of its route. `v2` or `deadbeef` stay as they
   are.
3. **Cardinality.** At most `public.max_operation_names_per_tenant` distinct
   names per tenant (default 200, overridable per tenant with
   `argvio tenant config --max-operation-names`), kept in `operation_names`. A
   new name past the cap is stored as `other` and counted in
   `operation_overflow`, as for vendor counters.

`GET /v1/metrics/operations` lists them with calls, error rate (server errors
over calls), client error rate, latency percentiles and installs; with `name`
it returns one operation and its series.

## Worked example: adding a new supported log event

Say a tenant's SDK wants to emit `cli.plugin.loaded` with the plugin name
and load duration. Two things to add to `schema/allowlist/v1.yaml`, no Go
code changes:

```yaml
attributes:
  cli.plugin.name:
    type: string
    max_length: 64
    min_tier: basic
    sensitive: false

  cli.plugin.load_duration_ms:
    type: int
    min_tier: basic
    sensitive: false

logs:
  # ...existing entries...
  - event_name: cli.plugin.loaded
    allowed_attributes:
      - cli.plugin.name
      - cli.plugin.load_duration_ms
      - cli.command.name
```

Save the file. If `public.allowlist_hot_reload` is true (default), the
running server picks it up within one `fsnotify` event — no restart, no
deploy. `argvio` doesn't need to know about this either; it's purely
data-driven.

## Non-standard resource attributes

`standard_resource_attributes` (e.g. `service.name`,
`telemetry.sdk.name/language/version`) are always kept at `anonymous` tier
regardless of the per-event `allowed_attributes` lists — these come from
the OTel SDK itself, not CLI-specific instrumentation, and carry no PII.
Anything else not on an event's allowlist is dropped per the rules above.
