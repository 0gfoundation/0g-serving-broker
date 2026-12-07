# Parameter Rules: Dry Run

The shared library `github.com/0gfoundation/0g-param-normalization` holds
per-row parameter rules: for a row (one provider serving one model) and one
parameter value, whether the row serves the value as sent, refuses it, ignores
it, or serves it after a translation. The router plans a request over its
candidate rows with these rules (`paramnorm.Plan`).

The broker is one row. For every chat request it now plans for itself and
**logs** what following the rules would do with the request. It does nothing
else: the body is not changed and no request is refused. Carrying the rules
out in the broker is a later change; this one measures what that change would
do. The translations in [request-translation.md](request-translation.md) are
unaffected.

Code: `inference/internal/ctrl/param_plan_dryrun.go`, called from
`PrepareHTTPRequest` just before `normalizeParams`.

## Why in the broker

A sealed request reaches the router with its sealed fields replaced by
placeholders and pinned to this provider, so the router's own dry run skips it.
The broker is the only place that sees the whole request, after it has been
opened and merged. Plaintext requests are planned the same way, and the line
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
  They hold the public 0G Foundation broker rows, keyed by address: five for
  chat, and two of them (`0GM-1.0-35B-A3B`, `glm-5.3-flash`) for `/messages`.
  A broker they do not name, and the other rows on `/messages`, has no rules. It
  logs a line with `servable=false` and `avoid:no_rule` for each request
  carrying a value of a kind that needs a rule (`tools`, `response_format`, a
  reasoning level, ...), besides `avoid:unreadable` values and unknown fields.
  That shows the rules' coverage; it is not a fault of the broker.

There is no switch. The dry run cannot fail a request: a planning error or a
panic is logged and the request goes on.

## The log line

One `INFO` line per request, and only when there is something to say: the
rules would not forward some value as sent, the output cap would be cut, or
the body carries a field the library's table does not know (in the last two
cases `would=[]` may be empty).

```
param plan dry run: endpoint=chat model="glm-5.3-flash" sealed=true rules=v3 servable=false values=3 unknown_fields=0 would=[reasoning_effort(medium)=rewrite:level:low tool_choice(function)=avoid:ignored]
```

| Field | Meaning |
|---|---|
| `endpoint` | `chat` or `messages` |
| `model` | this row's model as a bounded label: a configured model id, or `*` on a wildcard entry. Never the client's own string |
| `sealed` | the request arrived sealed |
| `rules` | the rule bundle's version |
| `servable` | `false`: at least one value is avoided, so with the rules carried out this row would not serve the request |
| `values` | how many parameter values the request carries |
| `unknown_fields` | how many body fields the library's table does not know |
| `truncate_to` | present when the row would serve the request with its output cap cut to the row's |
| `would` | each value that would not be forwarded as sent: `param(class)=outcome` |

Outcomes:

| Outcome | Meaning |
|---|---|
| `drop` | removed, and the client told |
| `rewrite:<translation>` | the rule names a translation. The library's `Apply` carries out those whose result is certain (a level to another level) and leaves the rest as sent |
| `avoid:rejected` | a rule says the row refuses the value |
| `avoid:ignored` | a rule says the value has no effect on the row |
| `avoid:translate` | the rule's translation is one that is not carried out, so the value would arrive as sent |
| `avoid:no_rule` | no rule covers the value, and its kind is refused when unknown |
| `avoid:unreadable` | a spelling the table does not know (class `?`) |
| `avoid:limits` | the value does not fit the row's limits |

## What reaches the logs

Logs are readable by the provider, and request bodies must never reach them
(`logsafe.go`). The line carries no request content:

- a parameter's **name** and a value's **class** come from the library's fixed
  tables, not from the request. A class is a word such as `present`,
  `function`, `json_schema_strict` or a reasoning level, or `?` for anything
  the table does not know. `logWord` additionally refuses anything that is
  not a short ASCII word (no free text, quotes or line breaks); it does not
  check table membership, so this property must be re-checked when the
  library is upgraded;
- body fields the table does not know are client-chosen names, so only their
  **count** is logged;
- a planning error or a panic logs its Go type, not its message (a JSON
  error's message quotes its input).

- the model is a bounded label (`boundedModelLabel`), not the requested string.

So for a sealed request the line adds this to what the provider can read:

- which known parameters the request set, and the class of each (that
  `tool_choice` names a function, that `response_format` is a strict schema,
  the reasoning level, that thinking was turned off);
- how many parameter values and how many unknown fields it carries;
- whether its output cap is above the row's (`truncate_to`), and, once rules
  carry such limits, that a cap or thinking budget is outside the row's
  limits (`avoid:limits`; not reachable with the built-in rules today).

Tests: `TestParamPlanLine_CarriesNoRequestContent`,
`TestParamPlanDryRun_WildcardModelIsNotLogged`.

## Cost

One more parse of the body per chat request, synchronous: about 12 µs for a
2 KB body, 0.5 ms for 100 KB, 4 ms at the 1 MiB limit.
