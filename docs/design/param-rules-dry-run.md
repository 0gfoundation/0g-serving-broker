# Parameter Rules: Dry Run

The shared library `github.com/0gfoundation/0g-param-normalization` holds
per-row parameter rules: for a row (one provider serving one model) and one
parameter value, whether the row serves the value as sent, refuses it, ignores
it, or serves it after a translation. The router plans a request over its
candidate rows with these rules (`paramnorm.Plan`).

The broker is one row. For every chat request it now plans for itself and
**counts** what following the rules would do with the request. It does nothing
else: the body is not changed and no request is refused. Carrying the rules'
drops and translations out, taking reasoning levels from them, and holding
the output cap to their limit, is a separate step, right after it
([param-rules-apply.md](param-rules-apply.md)); the dry run still counts
every outcome, including the ones that step does not act on (`avoid:*`). The translations in [request-translation.md](request-translation.md) are
unaffected.

Code: `inference/internal/ctrl/param_plan_dryrun.go`, called from
`PrepareHTTPRequest` just before `normalizeParams`; the counters are in
`inference/monitor/param_plan.go`.

## Why in the broker

A sealed request reaches the router with its sealed fields replaced by
placeholders and pinned to this provider, so the router's own dry run skips it.
The broker is the only place that sees the whole request, after it has been
opened and merged. Plaintext requests are planned the same way, and a label
says which kind it was.

## What is planned

- **Surfaces**: `/chat/completions` and `/messages`. Other paths are not
  planned.
- **Body**: the request as the client sent it, before any broker rewrite
  (`stream_options` injection, engine-control stripping, the translations). A
  body over 1 MiB is skipped.
- **Row**: the broker's own, as rule data names rows (`paramnorm.RowKey`): the
  identity the model entry publishes in `/models` (a forwarding provider's
  `providerIdentity`; none for a self-hosted broker, whatever its
  configuration sets), the broker's model name (the resolved model, or
  `service.model` for a single-model provider), and the provider's on-chain
  address. A broker rule data cannot name (no published identity and no
  address) is not planned; that is logged once at `WARN`. A request whose
  model cannot name a row (on a wildcard entry, a client's model string with a
  space, `*` or non-ASCII) is skipped silently.
- **Rules**: the ones compiled into the library (`paramnorm.BuiltinRules`).
  They hold the public 0G Foundation broker rows, keyed by address: six for
  chat (five models, glm-5.3-flash at two addresses from library v0.5.0), and
  four for `/messages` (`0GM-1.0-35B-A3B`, `glm-5.3`, and both
  `glm-5.3-flash` rows).
  A rule's model is matched to the broker's model name exactly (case
  included), so a broker whose `service.model` is spelled differently from
  the rule's counts as having no rules.
  A broker they do not name, and the other rows on `/messages`, has no rules:
  its requests carrying a value of a kind that needs a rule (`tools`,
  `response_format`, a reasoning level, ...) count as `servable="false"` with
  outcome `avoid:no_rule`. That shows the rules' coverage; it is not a fault
  of the broker. A value of a kind that is dropped where a row ignores it
  (sampling parameters and the like) is not counted when no rule covers it:
  it is forwarded as sent. From library v0.5.0 that includes `service_tier`
  `flex` / `priority`, `context_management` and `thinking.display`
  `omitted`, which were counted `avoid:no_rule` (and the request
  `servable="false"`) before; what is forwarded did not change. Such a
  request can now also count `truncated="true"`, which is only said of a
  row that serves the request.

There is no switch. With monitoring off (`monitor.enable: false`) the counts
would go nowhere, so nothing is planned. The dry run cannot fail a request: a
planning error or a panic is counted and the request goes on.

## The counters

The dry run logs nothing per request. Three counters, with the broker's usual
`server` and `provider_address` labels:

**`broker_param_plan_requests_total`**: every planned request (the
denominator).

| Label | Meaning |
|---|---|
| `endpoint` | `chat` or `messages` |
| `sealed` | the request arrived sealed |
| `model` | this row's model as a bounded label: a configured model id, or `*` on a wildcard entry. Never the client's own string |
| `servable` | `false`: at least one value is avoided, so with the rules carried out this row would not serve the request |
| `has_unknown_fields` | the body carries a field the library's table does not know |
| `truncated` | the row would serve the request with its output cap cut to the rules' limit for the row (a lower `maxCompletionTokens` in the config is not seen here) |

**`broker_param_plan_total`**: one increment for each value the rules would
not forward as sent. Labels `endpoint`, `sealed`, `model` as above, and:

| Label | Meaning |
|---|---|
| `param` | the parameter's name in the library's table. **Empty for a request that arrived sealed** |
| `class` | the value's class: a word such as `present`, `function`, `json_schema_strict` or a reasoning level, or `?` for a spelling the table does not know. **Empty for a request that arrived sealed** |
| `outcome` | what would happen instead, below |

| Outcome | Meaning |
|---|---|
| `drop` | removed |
| `rewrite:<translation>` | the rule names a translation. The library's `Apply` carries out those whose result is certain (a level to another level) and leaves the rest as sent |
| `avoid:rejected` | a rule says the row refuses the value |
| `avoid:ignored` | a rule says the value has no effect on the row |
| `avoid:translate` | the rule's translation is one that is not carried out, so the value would arrive as sent |
| `avoid:no_rule` | no rule covers the value, and its kind is refused when unknown |
| `avoid:unreadable` | a spelling the table does not know (class `?`) |
| `avoid:limits` | the value does not fit the row's limits |

**`broker_param_plan_errors_total{kind}`**: requests that could not be
planned: `plan` (the library returned an error it is not expected to) or
`panic` (also logged once, with the panic's Go type only). Carrying the rules
out counts its own failures here under `apply` and `apply_panic`
([param-rules-apply.md](param-rules-apply.md)); filter on `kind`.

```promql
# share of sealed requests this row would not serve with the rules carried out
sum(rate(broker_param_plan_requests_total{sealed="true", servable="false"}[1d]))
  / sum(rate(broker_param_plan_requests_total{sealed="true"}[1d]))

# unsealed requests: what would change, most frequent first
topk(20, sum by (endpoint, param, class, outcome) (increase(broker_param_plan_total{sealed="false"}[1d])))

# sealed requests: by outcome only
sum by (endpoint, outcome) (increase(broker_param_plan_total{sealed="true"}[1d]))
```

`rate()` and `increase()` miss the first increment of a series (it is created
at 1), so a rare label combination reads low after a restart; the raw counter
value does not.

Label values are bounded: `param`, `class` and the translation in `outcome`
come from the library's fixed tables, `model` from the configuration. The
series count grows with the rules, not with traffic.

Three things are logged, each once per process: the built-in rules failing to
parse, rule data being unable to name this broker's row, and a panic in the
dry run (its Go type only). With several broker instances in one process the
line is written for the first instance that meets it.

## What the counters tell their reader

`/metrics` is served only to the configured reader (`monitor.metricsReader`).
Request bodies must never reach it, any more than the logs (`logsafe.go`). The
counters carry no free text from a request:

- a parameter's **name** and a value's **class** are words from the library's
  fixed tables. For a parameter whose values are a fixed set (a reasoning
  level, a `tool_choice` mode, a `service_tier`, a thinking switch) the class
  is the value itself, or the table's word for it (`/v1/messages`
  `tool_choice: {"type":"any"}` is `required`). `tableWord` additionally refuses anything
  that is not a short ASCII word; it does not check table membership, so this
  property must be re-checked when the library is upgraded;
- body fields the table does not know are client-chosen names, so only
  **whether there are any** is counted;
- the model is a bounded label (`boundedModelLabel`), not the requested
  string;
- a planning error or a panic is counted by kind; its message goes nowhere (a
  JSON error's message quotes its input).

Why not a log line per request: a line, however well scrubbed, carries a
timestamp and can be joined to the request it is about. For a sealed request
it would tell whoever reads the logs which known parameters that one request
set and the class of each.

A counter has the same problem: the difference between two scrapes can be
one request. So **for a request that arrived sealed, `param` and `class` are
left empty and only the `outcome` is counted.** A reader learns, per sealed
request at worst: that it arrived sealed (no other series says so), its
endpoint and model (already in `broker_requests_total`), whether this row
would serve it, whether it carries an unknown field, whether its output cap
would be cut (above the rules' limit for the row, on a request the row otherwise serves), how many of its values would not be forwarded as sent,
and the outcome of each.

**The outcome still narrows the parameter, and in some cells names it.** A
row's rules are few, so on one model and endpoint an outcome can have a
single value behind it. With the built-in rules (library v0.5.0; a
glm-5.3-flash line holds for both of its rows, each with the same cells):

| Row, endpoint | Outcome | The only value(s) behind it |
|---|---|---|
| glm-5.3, glm-5.3-flash chat | `rewrite:level:low` | `reasoning_effort: "minimal"` or `"medium"` |
| glm-5.3, glm-5.3-flash chat | `rewrite:level:high` | `reasoning_effort: "xhigh"` |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `rewrite:chat_template_kwargs` | `thinking.type: "disabled"` |
| 0GM-1.0-35B-A3B chat | `avoid:ignored` | `enable_thinking: false` (top level; a self-hosted broker drops it before the rules) |
| glm-5.3-flash, Unlimited-OCR chat | `drop` | `verbosity` |
| 0GM-1.0-35B-A3B messages | `drop` | parallel tool calls turned off (either spelling) |
| 0GM-1.0-35B-A3B-SIA, Unlimited-OCR chat | `avoid:rejected` | `tools` with a function tool |
| glm-5.3-flash messages | `avoid:rejected` | `thinking.type: "disabled"` |
| glm-5.3-flash messages | `avoid:ignored` | `tool_choice` naming a tool |
| glm-5.3 messages | `avoid:ignored` | `thinking.type: "disabled"` |
| glm-5.3 chat | `avoid:ignored` | thinking off (4 values) |
| 0GM-1.0-35B-A3B, glm-5.3 chat | `drop` | `parallel_tool_calls` or `verbosity` |
| 0GM-1.0-35B-A3B-SIA chat | `drop` | `seed` or `verbosity` |

The table lists the cells with five values or fewer; the other `avoid:ignored`
cells have six (glm-5.3-flash chat: thinking off, or a forced `tool_choice`;
0GM-1.0-35B-A3B-SIA chat: top-level `enable_thinking: false`, `logprobs`,
`top_logprobs`, `n`, or `response_format` JSON). When the count for an
outcome equals the cell's size, every value in the cell was set (`drop` +2 on
glm-5.3 chat is both `parallel_tool_calls` and `verbosity`).
The table is per value. One `drop` depends on two values together: on the
0GM-1.0-35B-A3B and 0GM-1.0-35B-A3B-SIA chat rows a level
(`reasoning_effort`, `reasoning.effort`,
`chat_template_kwargs.reasoning_effort`, or `output_config.effort` where the
broker forwards it) sent beside `thinking.type:
"disabled"` is also a `drop` (off wins), always with a
`rewrite:chat_template_kwargs`. So on those rows a `drop` next to that
rewrite can be a level too, and `drop` +2 no longer means both values in the
cell; it says less, not more.
`avoid:no_rule` (fifty values or more in every cell) and
`avoid:unreadable` do not narrow it. `TestParamPlanOutcomeCellsMatchTheDesignNote`
pins the cell sizes to the built-in rules as `Decide` answers them value by
value, and fails on a built-in row it does not list. It does not see outcomes
only a whole-request plan produces (the off-wins `drop` above;
`avoid:limits` and `avoid:translate`, neither of which occurs with the
v0.5.0 built-in rules): recheck those on a library upgrade.
A request counted in `broker_requests_total` and absent from
`broker_param_plan_requests_total`
was not planned: among the causes are a body over 1 MiB or not a JSON
object, and a request refused before the dry run runs.

`broker_param_rules_applied_total` narrows the `drop` cells further on a
self-hosted broker: see [param-rules-apply.md](param-rules-apply.md).

So this is less than `param` and `class`, not nothing. Two stricter shapes,
if this is still too much:

- sealed outcomes reduced to three words, `drop` / `rewrite` / `avoid`.
  `avoid` then no longer narrows (more than a hundred values in every cell).
  `rewrite` on glm-5.3 and glm-5.3-flash chat still says `reasoning_effort`
  was `medium` or `xhigh`, and the `drop` rows above remain;
- no value series at all for sealed requests, only
  `broker_param_plan_requests_total`.

Holding sealed counts back and releasing them in batches does not help: a
batch is split apart again by anything else visible per request that goes
with a parameter: the model, the endpoint, an upstream 4xx for a value the
rules say the row refuses.

What this costs: for sealed requests the counters say how many would be
changed or not served, and only loosely why. For the fields the gateway
leaves in the clear, a per-parameter count could be made at the router, which
is sent them already; for the sealed fields (`tools`, `tool_choice`) there is
no other place than here. Neither is part of this change.

Requests that did not arrive sealed are counted with `param` and `class`:
on a low-traffic broker the reader of `/metrics` can tell, for one such
request, which known parameters it set and the class of each. Those requests
are not confidential from the provider in the way sealed ones are, but
`logsafe.go`'s rule about bodies covers them too, and this is a step past it
for names and classes (for a parameter with a fixed set of values the class
is the value; never free text).

Tests: `TestParamPlanCount_CarriesNoRequestContent`,
`TestParamPlanDryRun_WildcardModelIsNotALabel`,
`TestParamPlanDryRun_SealedCountsOutcomeOnly`,
`TestRecordParamPlan_SealedCountsOutcomeOnly`,
`TestParamPlanDryRun_PanicDoesNotEscape`,
`TestParamPlanDryRun_PlanErrorIsCountedNotLogged`.

## Cost

One more parse of the body per chat request, synchronous: about 12 µs for a
2 KB body, 0.5 ms for 100 KB, 4 ms at the 1 MiB limit, for a body that is
mostly message text. A body of the same size made of many small keys or
tools costs more: 50 to 100 ms at the 1 MiB limit.
