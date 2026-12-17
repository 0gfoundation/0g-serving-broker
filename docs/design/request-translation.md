# Request Body Translation

The broker accepts a **portable OpenAI-schema** chatbot request and, before
forwarding it upstream, rewrites certain fields into the **third-party schema** the
target model actually understands. This lets a client speak plain OpenAI while the
broker adapts to whatever the routed upstream (vLLM, DashScope, MiniMax, …) expects.

This document lists **what is translated today**. Each translation is driven by the
model's advertised `supportedParameters`, not a per-model table: the broker only
translates a field when the resolved model advertises the corresponding upstream
parameter. If it advertises nothing translatable, the body passes through untouched.

The rules live in the shared library `github.com/0gfoundation/0g-param-normalization`
(`paramnorm.Normalize`), which the router also uses, so they are defined once. The
broker's part (`inference/internal/ctrl/param_normalize.go`) is resolving which
model entry a request targets and mapping the service's switches
(`enforceMaxCompletionTokens`, `requestProfile`, `requestProfileEnforce`) onto the
library's.

## Supported translations

### 1. Output token cap

Same value, different field name. `max_tokens` (original) and `max_completion_tokens`
(its replacement) mean the same thing, but some upstreams accept only one.

| OpenAI schema (client sends) | Third-party schema (broker writes) | Applies when the model advertises |
|------------------------------|-------------------------------------|-----------------------------------|
| `"max_completion_tokens": 256` | `"max_tokens": 256` | `max_tokens` only (e.g. DeepSeek-on-vLLM) |
| `"max_tokens": 256` | `"max_completion_tokens": 256` | `max_completion_tokens` only |

Details: `max_tokens.go` in the shared library.

### 2. Reasoning / thinking control

The OpenAI input is `reasoning_effort`. It is normalized to a binary on/off intent:
`none` → **off**; any other non-empty value (`minimal` / `low` / `medium` /
`high` / ...) → **on**. `minimal` is the lowest level of thinking, as OpenAI
and OpenRouter define it: the shallowest declared level where the model
declares levels; on a model with only an on/off switch it is written as
**off**, nearer the lowest level than the default depth (on beside another
switch that is not off, or where off cannot be written; library v0.4.1; the
exceptions are listed in [param-rules-apply.md](param-rules-apply.md)). That intent is then written in the upstream's dialect. On
`chat_template_kwargs` the graded depth additionally survives when the model
declares the levels its chat template accepts (`reasoningEffortLevels`) — see
[reasoning-translation.md](reasoning-translation.md#graded-depth-on-chat_template_kwargs).
On the `thinking` object the type values come from the model's `thinkingTypes` —
see [reasoning-translation.md](reasoning-translation.md#per-model-thinking-types):

| OpenAI schema (client sends) | Third-party schema (broker writes) | Upstream dialect (advertised param) |
|------------------------------|-------------------------------------|-------------------------------------|
| `"reasoning_effort": "high"` | `"chat_template_kwargs": {"enable_thinking": true}` | Qwen3 / GLM on vLLM (`chat_template_kwargs`) |
| `"reasoning_effort": "none"` | `"chat_template_kwargs": {"enable_thinking": false}` | Qwen3 / GLM on vLLM (`chat_template_kwargs`) |
| `"reasoning_effort": "low"` | `"chat_template_kwargs": {"enable_thinking": true, "reasoning_effort": "low"}` | as above **and** `reasoningEffortLevels` declared (graded depth) |
| `"reasoning_effort": "high"` | `"enable_thinking": true` | DashScope / Aliyun (top-level `enable_thinking`) |
| `"reasoning_effort": "high"` | `"thinking": {"type": "enabled"}` | MiniMax / Zhipu GLM (`thinking`, OpenAI surface), no `thinkingTypes` declared |
| `"reasoning_effort": "none"` | `"thinking": {"type": "disabled"}` | as above, or `thinkingTypes` declaring `disabled` |
| `"reasoning_effort": "high"` | `"thinking": {"type": "adaptive"}` | `thinking` with `thinkingTypes` declaring `adaptive` (MiniMax-M3) |
| `"reasoning_effort": "high"` | `"reasoning": {"enabled": true}` | OpenRouter (`reasoning`) |
| `"reasoning_effort": "none"` | `"reasoning": {"enabled": false}` | OpenRouter (`reasoning`) |

**Not translated:** `preserve_thinking` (a DashScope *multi-turn* context flag, not an
on/off toggle) and MiniMax's `reasoning_split` (output-format control). Advertising
either does not trigger reasoning translation. Nor is `thinking` translated on a model
whose `supportedFormats` declares the genuine Anthropic `/v1/messages` surface: that
dialect's `thinking` requires a mandatory `budget_tokens` sub-field the broker cannot
compute, unlike the type-only `thinking` above — see
[reasoning-translation.md](reasoning-translation.md) for the full rule.

Full design: [reasoning-translation.md](reasoning-translation.md).

### 3. Values the engine does not list yet — request profiles

Clients move faster than self-hosted engines. Claude Code started sending
`thinking.display: "updates"` / `"highlights"`; SGLang v0.5.18's Anthropic schema
lists only `summarized` / `omitted` and 400s the whole request, although it only
logs on `display`. Unknown field *names* are not the problem — SGLang's request models
ignore extra keys — closed enums are.

`service.requestProfile` (or a model entry's `requestProfile`, which overrides it) names
the engine, and `request_profile.go` in the shared library holds that engine's
accepted values per API surface. A field with a rule is dropped when its value is a
string outside the accepted set, so the upstream's default applies — the per-engine
half of OpenRouter's "providers ignore unknown parameters". Only fields whose absence
is a valid reading of the request get a rule:

| Profile | Surface | Field | Accepted |
|---|---|---|---|
| `sglang` | anthropic | `thinking.display` | `summarized`, `omitted` |
| `sglang` | anthropic | `output_config.effort` | `minimal` … `max` |
| `sglang` | openai | `reasoning_effort` (strings only) | `none` … `max` |

Structural fields (roles, content-block types such as Claude Code's `tool_addition`,
`thinking.type`, `tool_choice`) get no rule: dropping them would change the answer, so
the engine's own 400 stands — Claude Code already strips and retries on the
`tool_addition` one.

`service.requestProfileEnforce: false` (the default) only logs
`request profile "<p>" would drop [...]`, so a profile can be watched on live traffic
before it changes a request. **Rollout precondition:** a broker built before b3263dcc (lenient config,
2026-09-26) decodes config strictly and panics on these keys — and so does the
controller, which loads the same file with the same code. On a CVM whose compose pins
such an image, an image hot-swap plus a config push works only until the next reboot,
when broker, event and controller all fail to start and the controller API with them.
Redeploy the compose with a post-b3263dcc image first, and remove the keys before ever
rolling the image back past that commit. When the deployed SGLang version moves, re-check the sets
against its `entrypoints/{anthropic,openai}/protocol.py`.

## Shared rules

All translations above follow the same contract:

- **Keyed on the resolved canonical model id** (`CtxKeyResolvedModel`), not the body's
  `model` field — model validation may already have rewritten that to the upstream id,
  while per-model config is keyed by the canonical id. An empty resolved model selects
  the service-level `ModelInfo`.
- **Driven by `supportedParameters`** — the broker picks the target field/dialect from
  what the model advertises, via a small in-code `switch`, not a per-model table.
- **Explicit client value wins** — if the client already set the third-party field, the
  broker leaves it untouched instead of overriding it from the portable field.
- **Consume-and-replace** — once translated, the portable OpenAI field is removed from
  the outgoing body so a strict upstream (e.g. vLLM) doesn't reject an unknown field.

## Advertising the portable field in `/v1/models`

Because the broker *accepts* `reasoning_effort` via translation, it should also
*advertise* it — otherwise an OpenAI-schema client can't discover the portable knob and
is pushed toward the leaky upstream-native field. This is automatic:
`paramnorm.AdvertisedSupportedParameters(params, formats)` (the shared library's
`reasoning.go`) augments the
`supported_parameters` served by `GET /v1/models` — when a model advertises a native
thinking toggle (`chat_template_kwargs` / `enable_thinking` / `thinking` / `reasoning`)
but not `reasoning_effort`, the handler appends `reasoning_effort`.

This keeps **"broker can translate `reasoning_effort`" ⇔ "`reasoning_effort` is
advertised"** true with no per-provider config work: the same `isNativeReasoningParam`
set drives both translation and advertisement, *and* both consult the same `formats`
input, so the `thinking`-on-Anthropic exclusion above can't drift between the two either
— a model that isn't translated is also not advertised. The augmentation applies only to
the advertised view; the config value the broker reads for *detection* is untouched. A
model whose upstream genuinely accepts `reasoning_effort` natively simply lists it in
config and no augmentation is needed.

## Where it runs

The translations run inside `PrepareHTTPRequest`
(`inference/internal/ctrl/proxy.go`), after model validation has stamped the resolved
model id, and before the operator strip/inject steps. Full chatbot rewrite order:

```
EnsureStreamOptions → RewriteLoRARequest → ValidateModelAllowlist / EnforceConfiguredModel
  → enforceRequestFormat
  → normalizeParams (paramnorm.NormalizeWithRules: on a row the built-in rules
      name, their drops and translations first (param-rules-apply.md);
      then output cap (there, the lower of the rules' limit and the config's) → max_tokens rename → reasoning → request profile)
  → StripBodyFields → InjectBodyFields → forward upstream
```

## Adding a new translation

1. Implement `func (c *Ctrl) TranslateX(body []byte, resolvedModel string) ([]byte, error)`
   following the four shared rules above.
2. Detect the target from `supportedParameters`, not a per-model table.
3. Wire it into `PrepareHTTPRequest` in the resolved-model block; place it before
   `StripBodyFields` so operator denylists can still act on the translated result.
4. Add a row to the relevant table above, and cover it with unit tests including the
   multi-model (`GetModelPricing`) and service-level `ModelInfo` fallback paths.
