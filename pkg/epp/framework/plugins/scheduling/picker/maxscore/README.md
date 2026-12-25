# Max Score Picker

**Type:** `max-score-picker`

Selects the endpoint(s) with the highest score calculated during the scoring phase.

> [!NOTE]
> This plugin is enabled by default if no other picker is specified. You do not need to explicitly declare it in your configuration.

## What it does

1. Receives a list of `ScoredEndpoint` candidates.
2. Orders candidates by score in descending order, ordering equal scores by namespace/name. With a small `maxNumOfEndpoints` it selects the top equal-score tiers directly instead of sorting every candidate; the selected endpoints and their order are the same either way.
3. Rotates candidates within each equal-score tier up to `maxNumOfEndpoints` using round-robin rotation for deterministic tie-breaking. Each set of candidates keeps its own rotation, so profiles that share the picker (such as prefill and decode) each spread their ties evenly. The rotation belongs to the picker instance: another `max-score-picker` instance that sees the same candidates keeps its own.
4. Returns the top `maxNumOfEndpoints` candidates.

## Behavioral Intent

This picker maximizes adherence to scoring objectives (such as cache affinity or lowest load). For candidates with equal scores, deterministic round-robin rotation distributes requests across tied endpoints to prevent traffic concentration on a single winner.

## Inputs consumed

- Consumes the list of `ScoredEndpoint` results from the scoring phase.

## Configuration

The plugin config supports:

- `maxNumOfEndpoints` (default 1)
  - The maximum number of endpoints to pick and return. Must be > 0. If more candidates are available than this limit, only the top subset is returned.

> [!TIP]
> In most production scenarios, `maxNumOfEndpoints` is left at its default value of `1` to select a single target endpoint for the request.

## Metrics

The picker exports counters under the `llm_d_epp_max_score_picker_` prefix, labelled by `plugin_name`:
`picks_total` by selection `path` (`argmax`, or the `sort_*` reason sorting served the pick),
`pool_size_picks_total` by `selection` and candidate `pool_size` bucket, `top_tier_picks_total` by
highest-scoring tier size bucket (`unknown` where tier selection did not establish the size), and
`tie_at_cutoff_total`. See [docs/metrics.md](../../../../../../../docs/metrics.md) for the full table.
