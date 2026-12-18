# Parameter Rules: Carried Out

The dry run ([param-rules-dry-run.md](param-rules-dry-run.md)) counts what the
shared library's parameter rules would do with each chat request on this
broker's row. This change carries out the part of it that changes the request,
and makes the rules the one copy of what a 0G broker row accepts, its
reasoning levels included, and of the most it can output (K26; how thinking is
written for the engine still comes from the config, which can also lower the
output cap):

- a value the row's rules **drop** is removed: one the row ignores (or, should
  a rule say so, refuses) and that is safe to leave out;
- a value they **translate** is rewritten: a reasoning level the row does not
  have becomes the nearest one it has; thinking turned off with a spelling
  the engine ignores becomes the one it reads;
- the **output cap** (`enforceMaxCompletionTokens`, still the switch) is the
  smaller of the rules' `max_tokens` limit for the row on that surface and the
  model's `maxCompletionTokens`. An operator can lower the config's to protect
  the engine (KV), and `/v1/models`, which advertises the config's, then says
  what is enforced. The config cannot raise the cap above the rules' limit: set
  higher, it is advertised but not enforced. Where the two differ the broker
  logs a warning once per model and surface. The router's output
  filters read the advertised value, so a request above a lowered cap goes to
  another provider that fits it where there is one. Where there is none it is
  cut to the cap here, or, with `require_parameters`, refused by the router
  (400). A request pinned to this provider's address skips those filters and
  is cut here. The rules' limit does not move with the config: the
  `parameter_support` the router publishes for the row and this broker's dry
  run (`truncated`) still go by it. The cap does not look at
  `thinking.budget_tokens`: a budget above a lowered cap is forwarded as sent,
  with `max_tokens` below it (how the rows' engines answer that is not
  measured).

Nothing is refused. A value the rules say the row cannot serve (`avoid:*` in
the dry run) is forwarded as it came, exactly as before.

A row the rules do not name (a model not yet public, whose rules stay out of
the public library; a third-party provider) is handled from its config
alone, as before. So is a 0G row on a surface the rules have no cap
for: its cap is the config's. One change reaches every row, named or not:
`reasoning_effort: "minimal"` is the shallowest declared level on a row with
levels (before, up to v0.6.5: thinking off). On a row with only an on/off
switch it stays thinking off, with these exceptions, each a change from
v0.6.5 (see reasoning-translation.md):

- beside another switch that asks for thinking (`thinking.type: "enabled"`,
  `chat_template_kwargs.enable_thinking` or `.thinking` true): thinking on
  (before: off). A self-hosted broker strips top-level `enable_thinking`
  before this step, so that one does not count there; nor do
  `reasoning.enabled` and `reasoning.effort`, on any row;
- beside another switch in a form the library does not read as off (the
  string `"false"`, `0`, `thinking.type: "off"`): also thinking on (before:
  off). Accepted 2026-12-15; such spellings are rare;
- on a row controlled by the `thinking` object whose declared types have no
  `disabled`: the object is written with a type the row has, so thinking on
  (before: `reasoning_effort: "minimal"` forwarded as sent). No row today.

The reverse, a `thinking` row that declares only `disabled`, forwards
`minimal` as sent beside a switch that asks for thinking (before: written as
`disabled`). No row today.

A level sent beside thinking turned off is dropped, and the off written,
only on rows whose rules translate the off: 0GM-1.0-35B-A3B and
0GM-1.0-35B-A3B-SIA on chat, at the addresses the rules name (off wins,
library v0.4.1; before: the off went as sent and a level other than
`minimal` was written as thinking on). On any other row, a second 0GM address the rules do
not name included, such a request is handled as before.

Code: the shared library's `NormalizeWithRules` does the work (rules first,
then the config's steps: [request-translation.md](request-translation.md)),
called by `normalizeParams` in `PrepareHTTPRequest` right after the dry run.
The broker's part is the row key, where the step sits, and the counter
(`inference/internal/ctrl/param_rules_apply.go`,
`inference/monitor/param_plan.go`).

## Why in the broker

The router carries out its supply-line rows' rules itself, and leaves every
request that reaches a broker row to the broker, sealed or not. The broker is
the only place that sees a sealed request whole, and one place doing it keeps
the two kinds the same.

## What is rewritten

- **Surfaces**: `/chat/completions` and `/messages`.
- **Body**: the one the broker forwards, after `stream_options` injection,
  the `developer` → `system` role rewrite, engine-control stripping, the LoRA
  rewrite and the model rewrite. The dry run reads the client's body. The
  two can differ in what the rules see where engine-control stripping has
  removed something: on every broker, `chat_template_kwargs` members outside
  the thinking toggles; on a self-hosted broker, also every top-level field
  that is not on its allowlist (below). A body over 1 MiB is not planned: its
  drops and translations are not made (it is counted `too_large`), while the
  output cap and the rules' levels still apply. The router does not plan such a body
  either (`ParamPlanMaxBody`), so neither side makes the rules' drops and
  translations on it. The limit is measured
  on the forwarded body, which can be larger than the client's
  (`stream_options` added) or smaller (fields stripped), so near the limit
  the dry run and this step can disagree on whether a request was planned.
- **Row and rules**: as in the dry run. The broker's own row, the rules
  compiled into the library. A broker the built-in rules do not name (its
  model and address, or its identity, on this surface) is not rewritten by
  rules at all and returns before its body is parsed: a broker serving a
  model the rules name, at another address, is such a broker (no planning,
  no `too_large`, the config's cap).
- **Only explicit verdicts act.** A value no rule covers is forwarded as it
  came. So is the whole request when **any** value in it is one the library
  cannot read: `reasoning_effort: "LOW"`, `n: "2"`, an unknown tool type, a
  `tool_choice` it does not know, a cap in another surface's spelling
  (`max_output_tokens` on chat), and on a broker that forwards them a case
  variant of a field name. The upstream may read such a body differently
  from the library. Counted `unreadable`.
- **Rewritten whole.** A translation replaces the object it writes into:
  `thinking: {"type": "disabled", ...}` goes as a whole, and
  `chat_template_kwargs` is written with the switch (other members of it the
  client sent are kept by the library's Apply). A drop of `verbosity` acts
  only on the values the rules name; `verbosity: "medium"` (the default) is
  left as sent.
- **What is re-encoded.** A request that is not changed is forwarded byte for
  byte. One that is changed is written again: top-level values the rules do
  not act on keep their bytes, whitespace between them goes, top-level keys
  are written in their plain spelling, and of a repeated top-level key the
  last one is kept (the reading the broker's other steps use). An object the
  rules edit inside (`tool_choice` on `/messages`) is written again whole,
  its members sorted. The `/messages` drop removes both spellings of the
  switch when both are sent. A top-level key that is not valid UTF-8 is
  written with U+FFFD in place of the bad bytes.

With the built-in rules (library v0.5.0) that is, in full. glm-5.3-flash
has two rows, at `0x2161…348c` and, from library v0.5.0, `0xd14B…150E` (a
second broker of the same model, measured on mainnet 2026-12-17); every line
below that names glm-5.3-flash holds for both. Before v0.5.0 the second one
was a row the rules do not name (config only, see below). Its startup log
changes with it: it no longer warns that glm-5.3-flash is in the built-in
rules at another address, while a glm-5.3-flash broker at a third address
(staging, a move) now gets that warning once for each of the two; on the
second row, the once-per-surface line on whether the built-in rules name it
says they do, and with `enforceMaxCompletionTokens` on and a cap spelling
declared, a configured cap other than 32768 (or none) is warned about once
per model and surface.

| Row, endpoint | Change |
|---|---|
| glm-5.3, glm-5.3-flash chat | `reasoning_effort` `minimal` → `low`, `medium` → `low`, `xhigh` → `high` |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `thinking: {"type": "disabled"}` → `chat_template_kwargs.enable_thinking: false` (the engine ignores `thinking` and thinks; it reads this one); a level sent beside it (`reasoning_effort`, `reasoning.effort`, `chat_template_kwargs.reasoning_effort`, or `output_config.effort` where the broker forwards it) is removed (off wins, library v0.4.1: before, a level other than `minimal` was written as thinking on) |
| 0GM-1.0-35B-A3B chat, glm-5.3 chat | `parallel_tool_calls: false` removed |
| 0GM-1.0-35B-A3B messages | parallel tool calls turned off, in either spelling (`tool_choice.disable_parallel_tool_use: true`, or a top-level `parallel_tool_calls: false`) removed |
| 0GM-1.0-35B-A3B-SIA chat | `seed` removed |
| every row, chat (all six) | `verbosity` removed |

Output cap (with `enforceMaxCompletionTokens`), the rules' limits (the cap
where the config's is not lower): 32768 on
0GM-1.0-35B-A3B (chat, messages), glm-5.3 and both glm-5.3-flash rows (chat,
messages); 8192 on 0GM-1.0-35B-A3B-SIA and Unlimited-OCR (chat). These are
the values `/v1/providers` declares today. Unlimited-OCR on `/messages` (no rule
row) keeps the config's.

(`TestPrepareHTTPRequest_ThinkingFromRules` pins the level beside the off;
`TestPrepareHTTPRequest_SecondFlashRow` pins the second glm-5.3-flash row's
level, cap and thinking-off against an address the rules do not name.)
`TestApplyParamRules_BuiltinRows` pins the rest of this table to the built-in rules over
a list of request shapes and fails when a library upgrade changes what
happens to those bodies. A change of a rule's verdict on a parameter outside
the list is caught by `TestParamPlanOutcomeCellsMatchTheDesignNote` (the dry
run's; it pins verdicts, not what is done to a body), which walks
every value the library knows.

Library v0.5.0 also moved `service_tier`, `context_management` and
`thinking.display` (`omitted` included) to the drop class (a value a row
ignores is dropped rather than avoided). No built-in row has a rule for any
of them, and a drop-class value with no rule is forwarded, so nothing here
drops or rewrites them: what is forwarded is what was forwarded before (a
self-hosted broker's allowlist still removes `service_tier` and
`context_management` before the rules run;
`TestParamRules_DropClassMovesLeaveBrokerRowsAlone`). The dry run's count of
them changes; see [param-rules-dry-run.md](param-rules-dry-run.md). (v0.5.0
made the output formats' plain text drop class too; the library leaves plain
text out of planning in both versions, so that changes nothing here.)

A self-hosted broker has already removed `verbosity` before the rules run (it
is not on the engine-control allowlist), so on a self-hosted row that line
does nothing. The same holds for a top-level `enable_thinking: false` on the
0GM rows: the allowlist removes it, the engine thinks, and the rules record
it as ignored, so routing avoids the row for it once the router stops
exempting broker rows. Letting such a field reach the rules (and stripping
what they leave afterwards) is a separate change. The same stripping removes a case variant of a field name
(`Reasoning_Effort`) before the rules see it, so there the rewrite goes ahead
where the dry run, which reads the client's body, counts `avoid:unreadable`
and a broker that forwards the field would change nothing. It also removes
`output_config`, a second spelling of the level: with it sent alongside
`reasoning_effort`, a self-hosted broker rewrites the level and a broker
that forwards it skips the rewrite.

## Order with the existing translations

The rules run first, the config's steps after (both inside
`NormalizeWithRules`). For `reasoning_effort` that
means the rule picks a level, and then the broker's own translation
([reasoning-translation.md](reasoning-translation.md)) does what it did
before with that level. What reaches the upstream, against what reached it
before this change:

- **The row declares its chat template's levels (`reasoningEffortLevels`)
  and the request carries only `reasoning_effort`.** On a row the rules name
  (K26, Kai 12-09) and whose rules mark some levels supported (glm-5.3,
  glm-5.3-flash; not the 0GM rows or Unlimited-OCR, where the declared
  levels, if any, are used), for a level the rules have a verdict on (on
  glm, every level of the ladder) the levels the broker's translation writes
  are the ones the rules say the row supports, not the declared ones (a
  level no rule covers is resolved against the declared ones, as before):
  the rule's level
  reaches the engine as it is (`RulesResult.LevelsFromRules`), and the
  config's `reasoningEffortLevels` only says that the engine takes a graded
  level at all (a row that declares none gets on/off). On a row the rules do
  not name, the declared levels are used as before (the deepest declared
  level not above the client's, else the shallowest). On glm-5.3 and
  glm-5.3-flash (rules: `low`, `high`, `max` supported) `medium` → `low` and
  `xhigh` → `high` as before.
  `minimal` changes: before this change the broker read it as thinking off
  and sent `enable_thinking: false`, which glm ignores, so the model thought
  at its default, deepest depth; now it is sent as `low` (the library reads
  `minimal` as the lowest level on a row with levels, with or without the
  rules). A config
  that declares other levels than the rules (for example `low` and `high`
  without `max`) no longer moves the rules' level.
- **The client set the native switch itself**
  (`chat_template_kwargs.enable_thinking` alongside `reasoning_effort`). The
  broker's translation leaves such a request alone, so the top-level
  `reasoning_effort` used to go as sent. It now goes as the rule's level
  (`minimal` / `medium` → `low`, `xhigh` → `high`). This shape can occur on the glm rows.
  (With `chat_template_kwargs.reasoning_effort` set as well, the level is
  sent twice and the rule is skipped.)
- **The row declares no native thinking switch.** The broker's translation
  does not run; the rule's level is what goes.

`TestApplyParamRules_ThenReasoningTranslation` checks the first case for
every subset of the ladder, and the other two.

An operator's `stripBodyFields` and `injectBodyFields` run after both, and
win as they always have (stripping `chat_template_kwargs` on a 0GM row, for
example, removes the thinking-off the rules wrote, though the counter still
says `rewrite`).
If it sets one of these fields, the counter describes a value that did not
reach the upstream.

## The response signature

For a request that did not arrive sealed, a broker that signs chat responses
itself signs `sha256(forwarded body):sha256(response)` (a centralized
broker signs a routing proof whose request hash is over the same forwarded
body, and a standard one signs nothing). A request the rules change is
forwarded re-encoded, so the request half is over a body the client did not
send and, with no notice of what changed, cannot recompute. That was already
so for a request the broker's other rewrites touch (`stream_options`
injection, the `max_tokens` rename); it now also holds for these. A sealed
request is not affected: its signature binds the ciphertext as it arrived.

## No switch, no failure

There is no switch: a broker release that contains this carries the rules
out. Rolling back is rolling the image back.

Nothing in the rules can fail a request. A planning or applying error, or a
panic, is counted (`broker_param_plan_errors_total{kind="apply"|"apply_panic"}`)
and the body goes on to the config's steps as it came (the library recovers
the panic and keeps nothing of it but the rules' limit, which is read first,
so the cap is the same; the config's alone only if finding the row's rules, or
reading their limit, is what panicked). A
panic is also logged once, with no detail. Should the built-in rules fail to
parse (compiled-in data the library tests), that is logged once and every
row is handled from its config.

## What is recorded

**`broker_param_rules_applied_total`**, with the broker's usual `server` and
`provider_address` labels:

| Label | Meaning |
|---|---|
| `endpoint` | `chat` or `messages` |
| `sealed` | the request arrived sealed |
| `model` | this row's model as a bounded label, as in the dry run |
| `param` | the parameter's name in the library's table. **Empty for a request that arrived sealed**, and for `unreadable` and `too_large` |
| `action` | `drop`, `rewrite`, `skipped` (a translation this step did not carry out), `unreadable` (the row's rules named a drop or a translation for the request, and a value the library cannot read stopped every change), `too_large` (body over 1 MiB, on a row the built-in rules name) |

A request the config's steps (output cap, `max_tokens` spelling, reasoning
translation, request profile) refuse has no `drop`, `rewrite` or `skipped`
counted: the broker answers it with an error and nothing of it is forwarded. What the rules part itself ran into
(`too_large`, `unreadable`, a failure in `broker_param_plan_errors_total`)
is still counted. A request refused after these steps (by the engine or the
upstream) is counted: the changes reached it.

One increment per series for a request: once per parameter and action, and
for a request that arrived sealed, whose names are not recorded, once per
action however many parameters were behind it (two drops in one sealed
request move the nameless `drop` series by one, so the size of a step does
not say how many there were). Label values are bounded the same way as the
dry run's.

**This step logs nothing per request**, sealed or not. (The config's steps
that follow in the same call keep the lines they had before this change:
a cap that found no room, both max_tokens spellings sent, a request profile
drop. Whether D15 / K21 also removes those is a separate decision.) See the
next section for why, and for how a single request is looked into without a line.

## What the counter tells its reader, and why there is no line

`/metrics` is served only to the configured reader. Logs are readable by the
provider (`logsafe.go`), the party the deployment's confidentiality promise
is made against. The counter carries no value and no text from a request.

**The counter.** For a request that arrived sealed the parameter's name is
left out. As with the dry run's counters, the action still narrows it, and on
a self-hosted broker (where `verbosity` never reaches the rules) every
built-in `drop` and `rewrite` cell has these behind it:

| Row, endpoint | Action | The only value(s) behind it |
|---|---|---|
| glm-5.3 chat, 0GM-1.0-35B-A3B chat | `drop` | `parallel_tool_calls: false` |
| 0GM-1.0-35B-A3B-SIA chat | `drop` | `seed` |
| 0GM-1.0-35B-A3B messages | `drop` | parallel tool use turned off (either spelling) |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `drop` | a level (`reasoning_effort`, `reasoning.effort` or `chat_template_kwargs.reasoning_effort`) sent beside `thinking.type: "disabled"` (off wins), together with a `rewrite` |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `drop` | another member of a `thinking` object whose `type: "disabled"` was rewritten (for example `budget_tokens`): the whole object is replaced, and each other member is reported dropped, together with a `rewrite` |
| glm-5.3, glm-5.3-flash chat | `rewrite` | `reasoning_effort` `minimal`, `medium` or `xhigh` |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `rewrite` | `thinking.type: "disabled"` |
| glm-5.3, glm-5.3-flash chat | `skipped` | `reasoning_effort` `minimal`, `medium` or `xhigh`, sent together with a second spelling of the level or with a value the library cannot read |
| 0GM-1.0-35B-A3B, 0GM-1.0-35B-A3B-SIA chat | `skipped` | `thinking.type: "disabled"`, sent together with a switch that asks for thinking (`chat_template_kwargs.enable_thinking` or `chat_template_kwargs.thinking` on; top-level `enable_thinking` has been stripped; a level beside it no longer skips it, off wins), or a value the library cannot read |
| any row with a drop or a rewrite | `unreadable` | one of that row's values above, sent together with a value the library cannot read. On 0GM-1.0-35B-A3B messages that includes parallel tool use turned off inside the sealed `tool_choice` |

This is more than the dry run's counters say alone. Their `drop` cells on
these rows have two values (`parallel_tool_calls` or `verbosity`; `seed` or
`verbosity`), and on the 0GM chat rows also a level beside
`thinking.type: "disabled"`; read together with this counter, which only moves when the
value survived the engine-control stripping, the two are told apart.

**No line.** The dry run logs nothing per request, because a line per
request can be joined by time to the request it is about. The same holds
here. A line for each changed request, even one holding only names from the
library's fixed list, would give the name the counter withholds to the
provider: which parameter the request set, and for three of them the value
(`parallel_tool_calls` was `false`; `reasoning_effort` on a glm row was
`minimal`, `medium` or `xhigh`; thinking on a 0GM row was turned off with
`thinking`). On `/messages` the switch can be
`tool_choice.disable_parallel_tool_use`, and `tool_choice` is sealed by
default, so the line would say something about a sealed field. A client may
also seal any other field it likes. So no line is written, for sealed and
unsealed requests alike.

Looking into a request without one:

- **What a given request becomes.** The rules are the library's built-in
  ones and `NormalizeWithRules` is deterministic: the request body, the row
  (model, endpoint, address), the model's config and the library version the
  broker was built with give the forwarded parameters exactly.
- **Whether and how often a row's requests are changed.** The counter, by
  `model`, `action` and, for unsealed requests, `param`. With the built-in
  rules the table above gives the parameter behind each sealed cell.
- **Whether the step failed or stood aside.**
  `broker_param_plan_errors_total{kind="apply"|"apply_panic"}` and the
  counter's `skipped`, `unreadable` and `too_large` actions.

What is not available is confirmation that one particular request was
changed at the time: that takes the replay above.

## Cost, and one route to know about

A broker the built-in rules name (model and address, or identity) parses
each chat or messages body once more, and a second time when there is
something to change; on a row whose config declares levels (glm), the
reasoning level is read from the body once more, whatever its size (the dry
run, when monitoring is on, parses the client's body as well). Measured on a 1 MiB body: about 4 ms for one long message, and up to
about 120 ms for a body made of some 150 000 tiny top-level keys. Other
brokers return before parsing.

`/v1/proxy/signature/messages` is a free route whose path ends in
`/messages`. On a broker that forwards it upstream it passes through
`PrepareHTTPRequest` like a messages request, as it already did for the dry
run and the translations; a caller can therefore reach this step and its
counter without a session.
