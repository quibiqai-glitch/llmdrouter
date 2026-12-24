# Common GitHub Actions for perf/RFC items (origin only, never upstream)
STATE 2026-12-24: rows 1-3,9,10 merged in PR1; rows 4-8 branch-local/design, not merged. Coverage 0/10 full, 1/10 partial.
Clone: git clone https://github.com/quibiqai-glitch/llmdrouter.git
Guard every job: if: github.repository == 'quibiqai-glitch/llmdrouter'

| # | Action | Trigger | Proves | Items |
|---|---|---|---|---|
|1|pr-bench-gate interleaved-bench|PR Go paths|allocs/op median, AB/BA, warmup, n>=8, one-sided=fail, verdict CV, escape diff, index.html, sticky comment|all|
|2|concurrency job|PR gate paths|race+shuffle+count2, bench-body race, fuzz 30s/target|P0-11,P6-07,15.3,cat04|
|3|ci-static|PR .github/hack|actionlint,zizmor,shellcheck,ruff|all workflow PRs|
|4|dispatch AA/AB quotability|workflow_dispatch base/head refs|same-runner A/A control then A/B, bootstrap CI, slope k, count>=10/20|cat04,P4-10,P6-07,P1-01|
|5|docker hard-limit ABBA|PR path+dispatch reps|OOMKilled/exit/memory.peak enforce vs off|gomem|
|6|arm64 matrix leg|dispatch/finalist label|ubuntu-24.04-arm ratio+allocs|P6-07,hash/SIMD|
|7|nightly history+benchstat|schedule/dispatch shadow|full pkg count10, coverage floor, FP burn-in, alarm ledger|P1-01|
|8|census/AST tests|normal unit CI|sites classified, new/de-wired fails|P3-06,15.3,P4-08|
|9|profile pass|in gate, report-only|mutex/block/cpu/mem diff_base, trace dispatch|recvMu,cat04,P4-08|
|10|tail pass|in gate, report-only|open-loop p50/p99/p999, errors gate only|flowcontrol RFCs|

Rules: ns/op never gates per-PR (CV>10% = No-verdict); allocs/retained/exact counts gate;
speedup claim needs count>=20 + A/A clean + CI lower bound; prevalence/verifier never CI.
Item branches: agent/perf-{gomem,cat07,cat04,p011,p306,p408,p410,p607,153} on origin.
