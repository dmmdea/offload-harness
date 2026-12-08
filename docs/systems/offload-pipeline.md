# Offload pipeline

## Purpose

The Cascade: the code that takes a grunt-work task, walks it up a ladder of local model Tiers, and
either returns validated structured output or a Defer. This is the core of the harness — everything
else is a surface onto it.

## Questions this doc answers

- Which model runs first, and what makes the harness try a bigger one?
- What exactly triggers a Defer, and what does a caller do with it?
- Where do the confidence thresholds come from, and what are the defaults?
- Why does the coding agent get a different path through the same code?
- Where are token savings recorded?
- Why does `offload_status` report the result cache as `unopened`, and when is that a problem?

## Scope

Task dispatch, the Tier chain and escalation, output validation, grounding, confidence gating, the
terminal reasoning Tier, defer construction, and ledger accounting. Covers the text tasks
(summarize, classify, extract, triage) and the dispatch layer for vision, OCR, speech, and media
tasks.

## Non-scope

- How models are served, and with which flags → [setup-installer.md](setup-installer.md)
- How media generation actually renders → [media-generation.md](media-generation.md)
- The tool surface callers see → [mcp-server.md](mcp-server.md)
- The agent loop that consumes the recordless path → [coding-agent.md](coding-agent.md)

## Key concepts

**Tier** — one model seat, named by a stable alias. **Cascade** — the ordered set of Tiers a task
walks. **Defer** — a structured "you do it" result. **Escalation** — moving to the next Tier after a
recoverable failure. **Grounding** — checking that output values actually appear in the input.

## How the system works

A request names a task and carries input. Before the chain runs, oversized input meets the context
budget: with `gcf_compact` on (default off), JSON arrays of flat objects inside an over-budget input
are first re-encoded columnar by `internal/gcf` — LOSSLESS, round-trip proven — so content that the
head/tail trim would have cut can instead fit the local window at full fidelity; whatever still
overflows is trimmed as before. An in-budget input is never touched.

That entry packing belongs to the ENTRY tier only (TO-3, 0.58.0). The original source is retained,
and every tier the request CLIMBS to — the escalation slot and the terminal reasoning tier — is
re-packed FROM THE ORIGINAL against its own budget: `n_ctx(callee) − task max_tokens − reserve −
tokenized(scaffold)`, with `n_ctx` probed live from the serving endpoint (`/props`, cached with a
TTL) and every count measured by the callee's OWN served tokenizer (`internal/tokclient`) — never
chars/4. A source that fits the bigger window arrives WHOLE; one that still overflows is cut
token-exact, head+tail on rune-safe piece boundaries. Any probe/tokenize failure falls open to the
entry packing — byte-identical to the pre-TO-3 behavior — and the disposition is recorded on the
ledger row as `tier_pack` ("token-exact (full source)" / "token-exact (cut K/N tokens)" /
"entry-inherited (<why>)"): fail-open, never fail-unobservable. Forwarding the small tier's lossy
cut up the ladder was a correctness bug class — the bigger model was paying its VRAM bill and never
being offered the source it could hold. The cache key is likewise the ORIGINAL input (the logical
request's identity): under-cap inputs key byte-identically to before, and two different oversized
originals that share an entry trim no longer collide.

The pipeline then builds a Tier chain for that task and walks it:

```
chain = [triage_model?] → model → escalation_model
```

The triage Tier is only included for `triage` and `classify` tasks, and can be skipped by the
entry-tier router. Duplicate aliases collapse, Tiers whose circuit breaker is open are skipped, and
if everything is pruned the chain falls back to the workhorse model alone.

**A loaded vLLM or Strata seat is never evicted by a rung (the seat guard, `internal/seatguard`).** The
guard is on by default (`cascade_seat_guard`) and inert without `vllm_seats` or `strata_seats`. Once the chain is
built, every rung, and the terminal reasoning Tier, is checked against two readings:

- **Which models hold the cards.** llama-swap's `/running`, read through `seatload.Occupants`,
  the same decode behind `offload_status.local_agent_seat` and `gpu status`. It is cached 5 s.
- **Whether loading the rung would unload a declared vLLM seat.** This is llama-swap's own
  routing, read from `serving_config_path`: matrix `vars` / `sets` / `evict_costs` (legacy
  top-level or `routing.router.settings`), or `groups`. It is solved with llama-swap's own rule:
  among the combinations that contain the rung, the one whose evictions cost least, and on a tie
  the union. A model in no set runs alone. On a genuine cost tie, llama-swap picks one set by
  definition order and logs only that one. The guard's `set=` / `target=` / `evict=` can then
  differ from llama-swap's line, and `evict=` only ever lists more. The reference config has such
  a tie: `qwen3.8-27b` is in both `interactive` and `qwen_aux`.

No model name is compiled in. A rung the guard protects takes the first non-evicting door: its
`cascade_remote_lanes` lane when that lane serves the SAME model (sent `WithLocalBusy`, because
an idle loaded seat is not "busy" to either C-41 gate), else the loaded seat itself as the rung.
D-129 made a vLLM seat an eligible rung (`structured_outputs`, non-thinking render), and a busy
seat queues the call. A protected reasoning Tier with no lane gives its ATTEMPT to the loaded seat.
That is still the reasoning attempt: one try, the reasoning budget, `Reasoning: true`, behind the same
grammar and truncation gate. It uses the seat's `structured_outputs` and the non-thinking render
instead of the think-wrapped GBNF, which a vLLM seat discards. It is skipped only when that seat
already answered the call.

A rung served off this box also skips the climb's window probe. `tierNCtx` asks this box's
`/upstream/<rung>/props`, which LOADS the rung. It reads the entry packing instead, recorded as
`tier_pack: entry-inherited (seat guard: …)`.

Unknown readings fail toward the seat and never into a refusal:

- An unreadable serving config treats every other model as evicting the loaded seat.
- A `/running` that cannot be refreshed keeps the last reading that saw a seat loaded for 300 s.
- A non-2xx `/running`, or one without a `running` list, is unknown, never "nothing loaded"
  (`seatload.Occupants`). The same holds for `Running` / `Inflight`, which share that read.
- With no usable reading, the guard still protects, naming no seat. The rung rides its lane when
  one serves it, and otherwise **runs as configured, unguarded**. This is the one residual
  eviction path, kept because the guard never refuses a call.
- Every seat at risk is named (`Verdict.Seats`); `Seat` is the one substituted.

A lane chosen at the plan is re-checked at the send. When it no longer serves the rung, the client
refuses before any request (`llamaclient.ErrLaneUnavailable`), rather than falling through to this
box. The pipeline then serves the rung, or the reasoning tier, from the loaded seat, and logs the
divergence. A model in no matrix set runs alone under llama-swap's rule; the guard warns once per
such model.

With no vLLM seat loaded, the chain and every request body are byte-identical to the guard-off
build (held by a test).

What fills those slots — and the separate terminal reasoning tier described below — is a
per-machine choice; the validated recommendation per hardware tier lives in the model matrix
(`setup/SETUP-AGENT.md`, "Text-cascade matrix"). As of 2026-07-21 the ≥16GB recommendation binds
the escalation slot to a 12B-MTP tier and the terminal reasoning tier to the 26B (the chain shape
above is unchanged — three slots plus the terminal tier); 8GB tiers keep the default shape. The
matrix also records the models that must NOT fill cascade slots at all (e.g. `gpt-oss-20b`, whose
harmony output format is incompatible with the GBNF path described below).

For each Tier the pipeline generates under a GBNF grammar, then applies a series of gates. Each gate
answers "is this good enough, and if not, is it worth trying a bigger model?"

- **Schema validation.** Output that does not satisfy the compiled schema is a retry/escalate.
- **Grounding.** Extract output whose values do not appear in the source escalates. Grounding is
  *computed and logged* for other tasks but only *actioned* for extract — summarization paraphrases
  legitimately, so acting on it would be noise.
  The check is verbatim for text and by value for numbers. A string is grounded as a phrase of the
  source (case and spacing ignored). A number is compared as a value, never as text: a JSON number is
  grounded iff the source writes that value in either locale, so `2.354,40`, `2,354.40` and `2354.4` are
  one amount, and a lone separator followed by exactly three digits (`1,234`) counts as both 1234 and
  1.234. It is never grounded because its digits sit inside another number (`0` against `4200`), and a
  sign is not checked (magnitudes are compared). Comparison is exact (no tolerance), and a long digit string
  (16+) is an identifier compared digit for digit. A two-part token such as `3.1` is a decimal only. A string that is not a phrase of the source is grounded
  when every number in it is a value the source writes and its identifier-like words (`ABC-42`) are the source's; summaries follow the same number rule.
- **Confidence gate.** For classify, a self-reported confidence below `classify_min_confidence`
  (default **0.88**) escalates. For decision tasks, a logprob decision margin below the task's
  threshold escalates — a learned per-task conformal value when one exists, otherwise
  `confidence_margin_threshold` (default **0.65**). Both defaults were calibrated 2026-08-14
  from the confcal probe's observed distributions; the prior constants (0.45 / 0.35) sat below
  the entire observed support of their signals and had never fired on probe or production
  traffic. `local-offload calibrate` fits the per-task value from BOTH labeled-row sources — the
  ledger and the confhead labels sidecar (`confhead_labels_path`), where the classify/triage
  agreement labels are written (register D-126: read from the ledger alone it found 0 usable rows
  and never fitted anything); the report names each source and its usable-row count.
- **The decision margin's denominator is a flag** (register D-130). The margin has always been
  normalised over the MATCHED class tokens only, so mass sitting on unmatched tokens and on legal
  labels outside the `top_logprobs` window never reached the denominator. Research measured the
  declared (matched) mass at ~0.097 on llama.cpp: the live classify margin p50 of 0.985 is inflated
  by about an order of magnitude, and the gate under-escalates exactly on hard, many-label
  contracts. `confidence_margin_full_denominator` (default **false**) switches the margin to the
  full denominator, and `confidence_margin_threshold_full` (default **0**, no calibrated value) is
  its own threshold — with 0 the margin gate NEVER fires on the full scale, said once per process.
  The matched-scale 0.65 must never be applied to the full scale: on a ~0.1-mass scale it turns
  never-fires into fires-on-everything.
- **Every row carries the scale it was measured on.** `margin_scale` is `matched` or `full`
  (**empty on a pre-flag row reads as matched**), beside `margin_declared_mass` (matched/all, 0..1)
  and `margin_ambiguous` (alternatives credited to no class because they prefixed more than one —
  the zeroing taxonomy-shaped label sets like `{billing, billing_dispute}` cause). The last two are
  computed in BOTH modes, so the data to re-derive a threshold accumulates before any flip. The
  three consumers that compare a margin against stored history — `health` baselines, the exemplar
  harvest gate, and conformal `calibrate` — each keep only the rows on the scale the box emits and
  report what they excluded.
- **The confhead is the fourth margin reader, and it is NOT scale-filtered.** `confhead.FeatureRow`
  feeds `margin` to the learned p(correct) head as a raw feature, training on stored rows and
  predicting on live ones. A flip mid-ledger trains it on a mixture, so retrain the head from
  single-scale rows after any flip (or leave `confhead_enabled` off until you have).
- **Flipping the flag is a re-derivation, not a config edit.** Set it only with a threshold derived
  from rows carrying `margin_scale: full`, passed through the openjev / gold-set gate; and re-measure
  the meta-router's mr-verifier CC1 ceilings afterwards — it reads `meta.margin` as a graded
  confidence, so the same number on a new scale silently moves its ceilings.
- **Confhead gate.** A learned correctness head below its threshold escalates. On a single-model cascade
  (`escalation_model` empty or equal to `model`) the gate is skipped and the call's ledger row carries
  `feat.escalation_unavailable = 1`, so the gap is recorded rather than a silent same-weights escalation. The key
  is a marker, not a feature: `core.IsLedgerMarker` names it and the router's feature order skips it, so a trainer
  never learns a weight that reads 0 on every live call.

An OK result returns immediately. A recoverable failure at a non-final Tier escalates. Infrastructure
failures — connection refused, timeouts, 5xx — do **not** escalate, because a bigger model on a
broken endpoint fails the same way; they defer with `err_class` set.

When the whole chain has deferred, one last attempt runs on the **terminal reasoning Tier**, for
grammar tasks whose output was not truncated. It gets a thinking span supplied by the grammar
(`WrapThinking`) and an extra token budget, runs once, and is not subject to the confidence gate.
Results from it are marked `Reasoning: true`, which is what distinguishes them from ordinary
escalation results in the ledger. With the shipped default binding both run on the same model
(`gemma4-26b-a4b`); under the ≥16GB matrix recommendation they differ — escalation on the 12B,
the terminal tier on the 26B.

If that also fails, the pipeline returns a Defer and records it.

**Vision-task dispatch.** `vqa` / `assess_image` / `video_describe` / `video_watch` ride `vision_model`
(or, on a composite box where two or more non-dormant, non-opt-in layers declare `role: "vision"`,
dynamically follow `placement.ClassVision` to reuse whichever vision-capable seat is already warm
or free without evicting active work). Structured vision tasks (`assess_image`) follow the same
engine-specific schema dispatch as the text path: `response_format` JSON schema on `strata_seats`,
`structured_outputs.json` on `vllm_seats`, and GBNF grammar on llama.cpp seats. The `ocr`
task alone may ride a dedicated `ocr_model` seat when one is bound — purpose-built OCR models beat
a general VLM on dense text but are text-recognition only, which is why it is a separate binding
and never a `vision_model` replacement. It is deliberately unbound by default (no tier seeds it):
empty = OCR rides `vision_model`, byte-identical to before. The alias is resolved once and threaded
through, so the call, the cache key, the circuit breaker, and the ledger all name the model that
actually ran; `offload_status`'s roster reports the effective `ocr` model, falling back to vision.

**A cold vision seat is loaded before the request is sent** (F49). The vision seat unloads after its idle
ttl, and llama-swap holds the first request open for the whole load, so the request's own timeout
(`request_timeout_sec`, 120 s) used to have to cover the load AND the inference: a 32B vision seat's cold
load plus a many-frame `video_describe` prefill outlasted it, and the first call after an idle gap failed
with `Client.Timeout exceeded while awaiting headers` (`err_class: timeout`) while the load carried on
behind it. `runVisionGen` now reads `/running` once after its GPU-lease gate; a seat that is not listed
ready is warmed by the agent door's warm-up (`warmSeat`: one passthrough request that triggers the load,
passes the GPU-lease fence like every deliberate load, and holds until the seat is up) for at most
`vision_coldload_wait_sec` (default 180 s, **chosen, not measured as one figure**: first requests to a
cold seat took 14 to 84 s, load plus their own inference: the first chat completion logged after each of the last
25 cold starts, 21 of which completed; and one load outlasted a 120 s client timeout). The vision request is sent only afterwards, so it keeps its full
timeout for inference. The bound limits how long the caller is held, not whether the call is made: when
the load outlasts it the call goes on and the load carries on behind the request, and a defer after a
wait names it (`(the vision seat was cold: waited Ns for its load before sending)`). A seat that is
already ready costs the one read; a model routed off this box (`seat_endpoints`, a cascade lane) is not
warmed here; `vision_coldload_wait_sec` 0 turns the wait off. `vqa`/`ocr`/`assess_image`,
`video_describe` and each `video_watch` window all pass through `runVisionGen`, so all three get it. A
cold call's worst case is now the wait plus `request_timeout_sec` (and `vision_gpu_wait_sec` before both, when a render holds the card first)
(`TestVisionColdSeatIsWaitedForBeforeTheRequestIsSent`, `TestVisionColdLoadWaitIsBounded`).

**Whole-video watching** (`offload_video_watch`, `runVideoWatch`) sweeps a video window by window
(8 s at 1 fps by default), sends each window through the same per-call vision machinery as
`video_describe`, then synthesizes the per-window notes on the text seat. One call is one call:
it mints a job id, its own ledger row (the summary, or the all-deferred defer) carries it, and each
window row names it as `parent_job_id` (an inner row, see
[pair-workloads](pair-workloads.md)), so a call reads as one call
and one PAIR card, and its tokens are counted once. **It fails fast on a held GPU.** The first
window that defers with `err_class: gpu_busy` (a render holds the lock for longer than the
`vision_gpu_wait` bound) stops the sweep: the remaining windows are reported deferred with a
`skipped: <that reason>` note, call nothing and write no row. When every window deferred the call
returns ONE defer carrying `err_class` (the windows' common class, `gpu_busy` for a held card) and
the reason of the most recent window that actually ran; windows that were answered before the card
was taken keep the partial result as before. Without this a held card cost one full gate wait per
window (12 windows x 90 s = 18 min for one call on 2026-10-03).

**Transcription** (`offload_transcribe`) is its own branch: the audio is converted to a 16 kHz mono wav
and posted to the whisper upstream through llama-swap's per-model passthrough (`internal/sttclient`),
never to the text cascade. The upstream is single-slot, so one process-wide mutex serializes the
inference POSTs, and every call counts itself in line from its first statement until it returns. The
zero-always-warm unload (`stt_unload_after`, default on) runs after every call but only the last one out
does anything: `UnloadIfIdle` sends it holding that mutex, and only when no call is waiting or running
and a model was used since the last unload. It frees every model the burst warmed on that upstream, not
only the last call's own (`stt_model` and `stt_model_hq` can share a burst, and the call that finishes
last knows only its own). Each model is unloaded on its own: a failure on one neither stops the others
nor is forgotten (the model stays marked warm for the next call out, and the log names the model that
stays loaded until its ttl), and the transcription is never failed for it. A burst of concurrent
transcriptions therefore shares one load and pays one cold start (register C-91; the unload used to
follow every call and landed on the next call's inference, which llama-swap answers
`matrix: model unloaded`). A card a render holds is waited for
`gpu_wait_ms` like every other GPU door (the HTTP timeout, `stt_request_timeout_sec`, only caps that wait), and the
refusal is a `capacity` defer, `gpu busy: …` (register C-89). Since 0.165.0 the call can leave the box:
`offload_transcribe`'s `route` (default `auto`) runs the pipeline here or sends the audio to a fleet node through
`internal/sttremote` (see [mcp-server.md](mcp-server.md) and
[FLEET-NODE.md](../FLEET-NODE.md#the-stt-upload-door-post-fleetstt)); the node runs this same branch over the uploaded
file, and the fleet node's own jobs wait at its stt gate (`sttclient.Queued` tells `UnloadIfIdle` they are coming, so the
model stays loaded for them). The verdict "no speech"
(`ErrUpstreamNoSpeech`, the defer reason `empty transcript (no speech detected)`) is an upstream that
answered 200 with an empty transcript, on either protocol, and nothing else. An empty-body 5xx, or an answer cut
off mid-read, is `ErrUpstreamVanished`: an unload, a swap, a restart and a crash all look the same and none of them
says anything about the audio, so it is a failed call a caller can retry. Until 2026-11-25 the bare 5xx of a call that
ran alone was read as no speech, because whisper-server died on audio without speech (F-35) and that is what
llama-swap then answers; a recording full of speech was reported as silent that way. What it died of is avoided in the
request (`no_language_probabilities=true`, ADR 0104): such audio is answered 200 and empty.

**A transcription whose model is taken away under it is sent again** ([ADR 0104](../architecture/decisions/0104-a-lease-waits-for-the-calls-it-would-cut-and-a-cut-call-is-sent-again.md)):
when llama-swap says so (`matrix: model unloaded`, `... is shutting down`), and when there is no answer at all (an empty-body 5xx, a
read that was cut off). At most twice, inside `stt_request_timeout_sec`, behind the same fence and the same slot; an answer lost after more
than half of that time stands as it is. While its request is on the engine the call is marked in the machine-wide run registry
(`modelaffinity.Call`, kind `transcription`), which is how a lease grant, a render and another process's `UnloadIfIdle` know
that whisper-server, which has no gauge, is busy. The forecast client does the same (kind `forecast`), and the text, vision and embedding
clients send such a call again too, outside a contract.

Transcription also checks its own **word times** (D-38, issue #169). whisper-server's `verbose_json` carries a
`words[]` array per segment and `internal/sttclient` hands it on untouched; on a long file those word times have
been seen to lag their segment by minutes (up to 152 s on a 730 s file), which breaks any consumer that cuts audio
at word boundaries. `Transcribe` therefore takes the largest `|segment.start - words[0].start|` over the segments
that carry words and compares it with 0.5 s, the issue's own threshold. `Result.WordsReliable` is `false` at or
above it, `true` below it and absent when no segment carries words (the OpenAI protocol never does);
`Result.WordsDriftSec` is that largest gap in seconds. The check reads the **first word of each segment** only, so
`true` means those first words start within 0.5 s of their segments' starts and says nothing about a later word of
the same segment; widening it to every word waits for a measurement of honest audio. The flag names the symptom,
not the cause: where the per-chunk offsets are lost is not found, so #169 stays open until a long file run through
a speech seat under its lease shows it.

The verdict is published as `words_reliable` and `words_drift_sec` (both omitempty) in the `offload_transcribe`
payload: the pipeline sets them from the `Result`, a drifted transcript also writes one log line naming the symptom
and issue #169, the result cache stores the payload with them, and `internal/sttremote` re-publishes the node's
verdict in the answer it builds on the asking box. An absent key means no verdict (no word times, an entry cached
by a build older than the check, or a node older than the check), never `true`. The keys are additive, so a node
and an asker of different builds keep working. The `.segments.json` file stays a bare segment array and carries no
verdict: a reader that takes only the file path out of the payload has to read `words_reliable` from the payload.

**Word timing and VAD per request.** `words` and `vad` are request parameters (`internal/pipeline/pipeline_audio_words.go`).
`words=true` flattens the segments' `words[]` into `words` (`sttclient.FlatWords`), writes `<stem>.words.json` in whisper.cpp's `-oj`
shape and decodes with `temperature_inc=0` besides the usual `temperature=0`: whisper-server's own default steps the temperature up
by 0.2 when a segment trips the entropy or log-probability check, which is the one place a rerun of the same audio can differ, so a
words call has no such retry (a call without `words` keeps it). A transcript that comes back with no word times is a defer, not an empty
list. `vad=off` sends `vad=false` on that one request (a seat started with `--vad` honours the per-request field); `vad=on` needs
`stt_vad`. The hq tier over the OpenAI protocol has neither word times nor a VAD switch, so both are refused there with a `contract`
defer. Both are part of the result-cache key (they are request params), and a call that sets either gets its own `.srt` / `.txt` /
`.segments.json` stem so it never overwrites the files of the usual decode. `words_reliable` still applies to the words returned.

### The forecast lane (Timestral-209M)

`offload_forecast` forecasts time series on Mistral AI's Timestral-209M: zero-shot, probabilistic, 21 quantile levels
(0.01 to 0.99), no text. It is the one task here that is numbers in and numbers out, so it has its own branch of `Run`
(`runForecast`, [`internal/pipeline/forecast.go`](../../internal/pipeline/forecast.go)) and never touches the text cascade.
Decision and alternatives: [ADR 0098](../architecture/decisions/0098-a-forecaster-is-a-llama-swap-media-seat-and-a-box-with-no-forecast-model-forwards.md)
(Proposed).

**The seat.** The model is a llama-swap media seat of kind `forecast` (`internal/mediaseat`), never an accelerator
([ADR 0024](../architecture/decisions/0024-accelerators-are-additive-to-the-gpu-tier.md): an accelerator is a device beside
the GPU, and this model runs on the GPU). A tier declares it in `media_seats`; the declaration renders the llama-swap entry
(`ttl: 300`, `checkEndpoint: /health`, the tier's card pin in `env`) and binds the config key `forecast_model` (roster route
`forecast`) in the same step, as `stt_model` is bound. The seat requires `bin` and `model` and refuses the vision and stt
fields (`mmproj`, `vad_model`, `ctx_size`, `tasks`). Its command is
`<bin> forecast-serve --forecast-dir <home>/forecast --model <models>/timestral-209m --port ${PORT}`, where `bin` is the
harness binary where each installer lays it down: the `__HARNESS_BIN__` token renders `<home>/harness/local-offload.exe`
on Windows and `<home>/bin/local-offload` on Linux. `doctor` fails a bound alias llama-swap does not serve.

**Residency per tier** (the tier pages under [../tiers/](../tiers/README.md) list the seat by kind):

| Tiers | Forecast seat |
|---|---|
| `blackwell-16`, `blackwell-32`, `blackwell-2x16`, `blackwell-3x16`, `blackwell-48`, `blackwell-72`, `ampere-16`, `dual-gpu` | resident, pinned to the card that holds the whisper seat when the tier pins one |
| `ampere-8`, `blackwell-8`, `ampere-6` | swappable (a forecast can evict the agent seat for its length; the whisper precedent on those cards) |
| `volta-16` (CUDA 13 wheels dropped sm_70, nothing measured), `amd-rdna3`, `amd-rdna3-dgpu`, `amd-gcn` (no torch GPU path), `cpu` (no model runs on the CPU), `rockchip-rk3588` (NPU only) | not seated; these boxes reach the model through the fleet |

**The server.** `forecast-serve` ([`internal/forecastserve`](../../internal/forecastserve/forecastserve.go)) refreshes the
embedded `timestral_server.py` under the forecast directory when it differs from the binary's copy, then runs it under the
venv python (`-I`, `HF_HUB_OFFLINE=1`, loopback only, device `cuda` unless the seat's env pins a card). The python child is
held by a kill-on-close job object (Windows) or `Pdeathsig` (Linux), so llama-swap's stop never orphans a process that holds
the card. The server loads the model and runs one warm-up forecast before it opens its port, so the health check passes only
on a server that can answer. Wire contract:

- `GET /health` answers `200` with the model facts.
- `POST /v1/forecast` takes one JSON object: `series` (`(T)`, `(B,T)` or `(B,V,T)` numbers, `null` is a missing value,
  ragged rows are left-padded), `prediction_length` (up to 4,096; longer horizons decode block by block), `quantiles` (default
  `[0.1,0.5,0.9]`, each one of the 21), `past_covariates`, `known_covariates`, `categorical_past_covariates`,
  `categorical_known_covariates`, `symmetric_averaging` and `clip_nonnegative` (both default on). The output keeps the input's
  rank and returns `{model, prediction_length, context_length_used, shape, quantile_levels, median, quantiles{"0.1":...}, wall_ms,
  chunks, device}`.
- Refusals carry `{"error","detail"}`: `400 bad_request` (a shape, level or horizon the model refuses), `413 too_large` (body
  over 64 MiB or over 4,000,000 input values), `500 forecast_failed`.
- A request runs in chunks of whole series whose rows times context patches stay under `--max-row-patches` (16,384, about
  2.4 GiB on the card), so the peak is bounded and the answer equals one pass.

**The client and the pipeline.** `internal/forecastclient` posts the payload to the seat's llama-swap path
`/upstream/<forecast_model>/v1/forecast`, built only through `modelaffinity.AwaitUpstream` (the GPU-lease fence,
[ADR 0018](../architecture/decisions/0018-machine-wide-fenced-gpu-lease.md)), with the request timeout
`forecast_request_timeout_sec` (default 300, one call, cold load included) and the fence wait `gpu_wait`. A `400` or `413` is
bad input (a contract defer with `err_class: bad_input` and the server's detail in the reason), an empty-body 5xx is the
vanished upstream (an infrastructure defer, `forecast call failed:`), and a lease refusal is `gpu_busy` (a capacity defer).
`runForecast` with no `forecast_model` defers as config (`no forecast model configured`). The result is
`core.Result{OK:true, Data:<the server's object>}` with `Meta.Model` the alias and one ledger row. There is no result cache: the
payload is the identity and can be megabytes of numbers, a hash would cost about what a warm call does (0.2 to 0.7 s), and
the seat's `ttl` frees the card, so there is no unload after a burst. A forecast is marked while it runs and sent again when its model
is taken away, as a transcription is (ADR 0104, above).

**Installing it.** `local-offload install forecast [--home H] [--models M] [--ref <sha|branch>] [--torch-backend auto] [--json]`
needs `uv` on PATH and builds `<home>/forecast/venv` (python 3.13; `<home>` is `--home`, else `$OFFLOAD_HOME`, else the nearest `installed.json` the way `update` finds it, else `~/.local-offload`, and the first progress line names it), installs torch with `uv pip install torch
--torch-backend=auto`, installs the `timestral` package from the head of its default branch (resolved at install time), fetches the weights by
`snapshot_download` at the newest Hugging Face revision (the one `main` names at that moment) into `<models>/timestral-209m` and verifies them against the digest and size the Hub publishes (`lfs.oid`), and writes the
embedded server file. Every step verifies what is there and skips when it is right, so a second run changes nothing. It never
loads the model: the card is the seat's. `--json` prints one final result line (`ok`, `forecast_dir`, `venv_python`, `torch`,
`cuda_available`, `timestral`, `model_dir`, `sha256`). The weights licence is Modified MIT: the attribution "2026 - Mistral AI"
stays in copies, and there are no rights for a company whose global consolidated monthly revenue exceeds USD 20M; the code
is Apache-2.0. The install does not print the licence and nothing in the harness gates on it.

**The tool.** `offload_forecast` ([`internal/mcpserver/forecast.go`](../../internal/mcpserver/forecast.go), documented in
[mcp-server.md](mcp-server.md)) is registered on every box and is also the `local-offload forecast` verb and, local only with
inline series, an agent-loop tool (not in the research profile). It builds the payload from `series` or `series_path` (a
`.csv` read on this box: a header row, then one row per step; target columns default to every numeric column that is not a
covariate; trailing rows whose target cells are all empty are the horizon and must number `prediction_length`; a non-numeric
column such as a date is ignored; or a `.json` array or object of payload keys). A payload that cannot be built (a missing
column, a horizon mismatch) is a contract defer with `err_class: bad_input`, never an MCP error. An answer of more than 2,000
numbers is written as JSON to `out_path` or `<media_dir>/forecast-<sha8>.json`, and the inline result keeps the other server
fields plus `result_path` and `median_head` and `median_tail` (the first and last 8 steps of each series); a result file that
cannot be written is a capacity defer.

**Auto forwards from a model-less box.** The route is `local`, `auto` (the default) or `remote`
(`internal/forecastremote`). `auto` runs on this box when it binds `forecast_model` and its card is not lease-blocked. It
forwards to a fleet node whose health lists `forecast` when the box binds no forecast model or its card is blocked. This
differs from the stt, vision and text tools, which defer on a model-less box in `auto`: a forecast needs a torch card, and a
box that cannot run one reaches the model only through the fleet. A model-less box with no eligible node defers with the
placement reason; a box that has the model but a held card and no eligible node still runs local. `remote` forces a node and,
with none eligible, defers (`capacity`, or `config` with no `delegate_remotes`), never running locally. The series travels
inside the job and the large result file is written on the asking box; `Meta.Node` and `Meta.Placement` say where it ran.
Node side and wire: [FLEET-NODE.md](../FLEET-NODE.md#the-forecast-task-post-fleetforecast).

**Measured** (2026-10-24, 16 GB RTX 5060 Ti, sm_120, torch 2.14.1 with CUDA 13.2): cold load 19 s; 804 MiB of fp32 weights; a
warm batch of 8 to 20 windows 0.2 to 0.7 s at a 0.87 to 1.08 GiB peak; 2.46 GiB with six covariate rows on 20 series of 4,096
steps. The changelog fragment carries the accuracy table.

## Important flows

- [../flows/cascade-escalation-and-defer.md](../flows/cascade-escalation-and-defer.md) — the walk in
  detail.

## Data and state

- **Ledger** — append-only JSONL at the configured `ledger_path`, `fsync`ed per entry so a crash
  cannot lose recorded savings. Carries `tokens_saved` (input tokens kept out of the calling model)
  and per-call metadata. Since 0.124.0 ([ADR 0046](../architecture/decisions/0046-ledger-rows-carry-their-origin-and-job.md))
  `Record` itself stamps every row's provenance — `origin_session` (the calling session, read once per
  process from `LOCAL_OFFLOAD_ORIGIN` / `CLAUDE_CODE_SESSION_ID`), `origin_pid`, `origin_ppid` — and the
  one token figure a share reader wants, `cards_tokens` (prompt work plus generation, 0 on a cache hit;
  the key is always present, which is how a reader tells a new row from an unattributed old one). Agent
  and delegate rows add the job behind them (`job_id`, `route`, `placement`, `steps`, `stop_reason`,
  `repack_ms`, `acceptance_result`). Since [ADR 0064](../architecture/decisions/0064-a-delegator-takes-back-what-it-has-not-started.md)
  the stored `reason` is whole (bounded at 4096 bytes; `ledger.ShortReason` is the 120-byte display and
  grouping form), every delegate row carries `door`, `fleet_job_id` and a closed-set `reason_code` (so does every deferred row of any task, F22: `Record` classifies it from its `err_class` and its reason when its writer set none), a
  fleet node's own rows carry the `fleet_job_id` it was dispatched under (and, since [ADR 0087](../architecture/decisions/0087-the-askers-origin-and-run-class-ride-the-fleet-wire.md), the asker's `origin_session` and `run_class` when it sent them), and a `phase: "started"` marker
  row is written when a job is handed to a seat (`ledger.JobRows` and every job counter skip it). Since register A-102 (2026-09-18) every row also carries `door`, the
  SURFACE that admitted the call — an MCP tool name (`offload_summarize`), a CLI command
  (`cli:summarize`), or `fleet` for a job a fleet node ran for a delegator: `core.Request.Door` is
  stamped at each door, carried through `core.Meta` and mapped onto the row, so "which door produced
  this cascade call" stops being unanswerable. It is documentary and never routes; a forwarded request
  keeps its origin door, and agent-contract rows carry the contract's door (`agent_delegate`, `offload_ask`, `offload_review_diff`, `offload_research`, `cli:delegate`, `cli:research`, or `fleet` for a contract a node received with none) and the composite sub-calls (extract_image's ocr + extract, inpaint's text-box vqa) keep their parent's; a row with no `door` (every row before the door stamp) reads as UNKNOWN door,
  never as one of the values above. Since register F48 (job-error class C23) a row also carries `run_class` when it
  was not real work (`test`, `bake`, `measurement`, or an operator label from `LOCAL_OFFLOAD_RUN_CLASS`; absent is
  production): `Record` settles it beside the origin (`ledger.settleRunClass`, the process class, a test binary's
  escape from its throwaway directory, then what the row declares: `pin_reason: measurement`, the measure and smoke
  doors, the `go-test` origin), and every summary (`ledger.SummarizeFile`, `TopDeferReasons`, `loupe`, `stats`,
  `audit-sample`, the training readers) skips those rows by default and reports the jobs it skipped
  (`Summary.ExcludedNonProduction`); `SummarizeFileWith(..., true)` and `--include-test-traffic` count them.
- **Cache** — keyed result reuse. Bypassed on the *recordless* path (`NewRecordlessPipeline`);
  **shared** on the *in-loop* path (`NewInLoopPipeline`) — see Interfaces below for why those are two
  different things.
  See [The result cache is opened lazily](#the-result-cache-is-opened-lazily) for how the file is
  actually acquired, and what `offload_status` reports about it.
- **Media artifact addressing** (`internal/mediahash`) — audio and video cache keys identify the
  source file by `sha256` of its **bytes**, matching what the image path has always done
  (`"img:"+sha256hex(loaded bytes)`).
  - Audio previously keyed on (path, size, mtime) and video on the **path string**, unhashed. Both
    failed in two directions: a file replaced at the same path could produce a **false hit** —
    serving the old file's transcript or description — and an identical file at a second path always
    missed, which is the reuse an artifact cache exists to capture.
  - **A TOCTOU window remains, and is DETECTED rather than prevented.** The digest and ffmpeg are
    two independent opens of a path, so ordering alone cannot close the gap — hashing first merely
    transposes which side is misattributed (hash-then-read stores the *new* bytes' transcript under
    the *old* digest; read-then-hash does the reverse). Both are false hits reachable from any path
    holding the misattributed bytes. Closing it outright would mean sharing one descriptor with
    ffmpeg. Instead the file is re-`stat`ed **after** the consuming read and compared against what
    the digest saw; on a detected difference the call is treated as unidentifiable and **nothing is
    stored**. One stat, and it covers audio, video, and the case no re-ordering can touch at all: a
    file still being *appended to*, where the digest covers a prefix and ffmpeg reads more.
    `mediahash` also verifies it hashed exactly the number of bytes `stat` reported, so a growing
    file yields an error rather than a confident prefix-identity.
  - **The detector is (size, mtime), so it narrows the window rather than closing it.** A same-size
    overwrite inside one mtime tick is invisible to it, and 1–2 s mtime granularity is common on
    FAT/SMB/FUSE and Drive-backed mounts. Stating this because the alternative — implying "any
    difference is detected" — is the same overclaim this section previously made about ordering.
  - **Cost of an unidentifiable input:** it is never cached, so it re-runs the model on every call,
    and each call writes a fresh nonce-salted `.srt`/`.txt`/`.segments.json` triple. Nothing reaps
    `media_dir`, so a file on a persistently flaky mount accumulates three files per invocation.
    That is a deliberate trade — a wrong cached transcript is worse than a repeated one — but it is
    a real cost and an operator may need to reclaim the directory.
  - The video digest is hoisted above the width-halving retry loop (it is loop-invariant, and
    re-reading a multi-GB clip per retry is pure waste), but the verification runs **per iteration** —
    hoisting alone widened the window to *digest-at-t₀ versus the final successful sampling*, which
    on a 4K vertical reel is the 4th attempt, minutes later.
  - **A bypassed cache is observable.** `cache_bypass` on the ledger row names why, because a
    permanently unidentifiable input is otherwise byte-identical in telemetry to an ordinary cold
    miss — it would re-run the model at full cost forever while the ledger looked healthy and the
    hit-rate dashboard invited the wrong diagnosis.
  - **No identity, no cache.** When the digest fails, the work is computed and returned but nothing
    is looked up or stored, and the on-disk media stem is salted so two failures at one path cannot
    overwrite each other's `.srt`/`.txt`. `mediahash.Digest` returns an **error** rather than a
    synthetic key: an earlier design returned `media:staterr:<hash(path+error)>`, which is a *path*
    key — so a transient read failure wrote a durable entry that a different file at that path later
    hit, reintroducing the exact false hit this change removes.
  - `media_hash_max_full_bytes` defaults to **0 = always hash the whole file**. The cost is a cold
    file read, so it is **I/O-bound, not SHA-bound** — on a local NVMe or a cloud-synced (`My Drive`) mount a large clip
    is nowhere near memory-speed. It is still cheap *relative to the work it guards*, because both
    call sites already read the same file through ffmpeg before hashing it. A positive value
    switches larger files to a **sampled** digest (size + up to three 8 MiB windows, de-duplicated);
    that is opt-in because its failure mode is a false hit between two same-size files agreeing on
    those windows. The mode is encoded in the digest, so sampled and full can never be confused.
  - **Migration:** this changes every existing audio and video key once. Intended — those entries
    were keyed on an identity that could be wrong.
- **Embed memo** — `internal/embedmemo`, a bbolt store at `embed_memo_path` keyed on
  `sha256(embedder_id, epoch, exact input bytes)`. Embedding is a pure function of (model, text) and
  the harness re-embeds the same strings by construction, so a hit skips the call — and, because the
  embedder carries `ttl=300` like every other seat, it also skips the ~1–2 s cold load the first
  embed after an idle gap would pay.
  - **Wired consumers:** the kNN pre-filter on the request path, and the shadow-label drain
    (`shadow-label`). Exemplar selection is **not** a consumer — `internal/exemplars` retrieves
    lexically and contains no embedder.
  - **Where the repeats actually come from — the original justification was wrong, and this states
    the corrected one.** The memo was introduced on the claim that the drain "re-embeds the same
    stored inputs and re-scores the same reference summaries on every run". Reading the code
    refutes all three parts: `shadow.Drain` is **destructive** (it renames the queue to
    `.draining`, reads it, and drops the claim), so each run consumes a **fresh** item set and only
    a crash-recovered claim ever replays; there is **no shared reference set**, because `label.go`
    calls `Similar(entrySummary, escSummary)` on summaries derived from *that item's own* output;
    and the drain's `Embed` path is itself gated on `knn_prefilter_enabled`. The genuine repeat
    sources are the **request-path pre-filter** (repeat inputs are real and measurable — that is
    what the Phase 0.1 identity fields count) and **within-run** repeats inside one drain.
  - **Consequence: with `knn_prefilter_enabled` at its default of `false`, this feature is close to
    inert.** It is correct, cheap and hardened, and it costs nothing when idle — but enabling the
    pre-filter is a separate decision with its own quality implications, and the memo's value is
    gated on it. Do not read a zero hit count on a stock config as a fault.
  - Keys are **never normalized**: casefolding or whitespace collapsing would let two different texts
    share a key and return a vector computed for the other one, which is a silent correctness bug in
    a semantic quantity rather than a cache miss. Vectors are stored as verbatim `float64`, so a hit
    is bit-identical to what the embedder returned.
  - Every key, counter and prune-order entry is scoped to a **namespace** derived from
    (embedder id, epoch), so switching embedders cannot serve the previous model's vectors — the two
    address disjoint keyspaces rather than relying on a check. A namespace records its vector
    dimension on first store; a later disagreement proves the model changed behind a stable id and is
    reported rather than mixed into a cosine routine.
  - Every failure path (disabled, file held by another process, malformed record, embedder error)
    degrades to a plain live call, and each is **counted and published** — `offload_status` and
    `loupe` both report decode/read/write faults, because an unpublished fault counter cannot
    distinguish a working memo from one whose store fails every write.
  - **Persisting the counters requires `embedmemo.CloseShared()` on the owning binary's shutdown
    path.** It is the only writer of the lifetime hit/miss totals; a process that exits without it
    leaves them at zero, and the reports then state that a memo serving thousands of hits was "never
    consulted".
- **Learned thresholds** — per-task conformal values loaded from `thresholds.json` when present,
  falling back to config defaults.
- **Circuit breakers** — per-Tier, consulted during chain construction.

## Interfaces and entry points

- `Run` — the full cascade with recording.
- `RunTier` — one specific Tier, no escalation, **no ledger/shadow/exemplar recording**. It reads and
  writes the result cache only when the pipeline it belongs to opted in (below).
- `NewRecordlessPipeline` / `NewRecordlessOffload` — nil cache **and** nil ledger. For callers that
  must share no state at all: the shadow-labelling flywheel and prompt A/B arms.
- `NewInLoopPipeline` / `NewInLoopOffload` — nil ledger, **shared result cache**. This is what the
  ordinary drive modes (MCP front door, `local-agent` CLI) use.

  A defer on either path is returned as a *successful tool result*
  (`{"deferred": true, "reason": ...}`) rather than an error, because the agent loop should read it
  and move on.

### The result cache is opened lazily

The cache is [bbolt](https://github.com/etcd-io/bbolt), which takes an **exclusive file lock** for the
whole life of a read-write handle: one process at a time, machine-wide. Until 0.121.1 `openPipeline`
opened it **eagerly** — and `openPipeline` runs for every CLI command *and* every MCP server start, so
each process took, or lost, that lock before anything knew whether it would ever run a cacheable task.
With one MCP server per session (21 live on the workstation, 2026-09-14) one won the primary and every
other one created a per-process sibling `cache.p<pid>.db` it then never wrote an entry into: **49
files, 32 KB each**, accruing at roughly 12/h and swept only after 12 h.

Since 0.121.1 (register D-05) the handle **resolves on first use**. A process that never runs a
cacheable task never touches the cache directory at all — the common case for an MCP server that has
served only status and fleet calls.

| handle | built by | opens |
|---|---|---|
| read-write | `cache.New(path)` | primary if free; else this pid's `cache.p<pid>.db`; else nothing |
| read-through reader | `cache.NewReader(path)` | primary if free; else this pid's sibling **if it already exists**; else nothing. Creates no file on any path, and `Put` returns `ErrReadOnly`. |

**Why a reader still needs a fallback.** `bolt.Options.ReadOnly` takes a genuine *shared* lock (on
Windows `bolt_windows.go` calls `LockFileEx` and adds `LOCKFILE_EXCLUSIVE_LOCK` only for the exclusive
case), so many readers coexist with **each other** — but a shared request still conflicts with a
writer's exclusive hold. Exactly one harness process holds the primary read-write, so a reader cannot
assume it is reachable. It reads *through* instead, and a store it cannot reach answers every lookup
with a **miss** — always a safe answer for a cache, whereas creating a sibling to record one is not.
`TestReadOnlyOpensShareWithEachOtherButNotWithAWriter` pins these semantics against the vendored bbolt,
so a future bump that changes them fails loudly instead of silently making this design wrong.

**Sibling lifecycle.** On `Close`, an **empty** sibling is deleted outright. A **non-empty** one makes
exactly one bounded attempt to promote its entries into the primary if that lock happens to be free
(≤ 1,000 keys, ≤ 5 s) and is removed only when every entry crossed — an over-budget or un-promotable
sibling is **kept**, because it still holds cached work, and the age sweep takes it later. Stale
siblings (`SiblingMaxAge`, 1 h) are swept when a handle is *constructed*, not when one is opened:
after D-05 most handles never open, so a sweep gated on a real open would essentially never run.

**Reading the status block.** `offload_status.reuse.result_cache` reports `mode`:

| `mode` | meaning |
|---|---|
| `unopened` | **Normal.** Lazy, no lock held, nothing has needed the cache yet. Not a failure. |
| `primary` | This process holds the shared cache. |
| `sibling` | Another harness process holds the primary; hits here are in-process only. |
| `readonly` | A read-through reader; serves hits, never writes. |
| `unavailable` | No file could be opened — disk, permissions, a bad `cache_path`. `reason` names it. |

It also carries `siblings` and `sibling_bytes` (the census the D-05 regression is measured in — a
rising count is the defect returning), and `entries` / `entries_from` when the store is readable from
this process. Asking never resolves the server's own handle and never creates a file.

### How a result-cache entry is keyed

`cache.Key` hashes a version tag (`offload/cache.Key/v2`) and then, for each part, the part's byte
length (8 bytes, big-endian) followed by its bytes. Each ingredient of a request (task, input,
parameters, model, grammar, template tag and the rest) is its own length-prefixed part, so no byte in
one ingredient can be read as the boundary between two. A caller therefore passes every field as a
separate part and never glues several fields into one part with a separator of its own
(`input + "|" + id`): the encoding cannot see inside a part, so a glued part rebuilds the ambiguity
one level up. The two tags that are themselves one part of a key (the template tag and the exemplar
tag) are hashed through `cache.Key` too, not through a second format. One glued part is left, and it
is the known exception: the video media identity (`vid:<digest>|fps=...|n=...|w=...|frames=...`, and
the per-window `vidw:` form) is built from the file digest and numbers and passed as one part. None of
it is caller text, so it cannot forge a boundary.

The parameters part is `tasks.CacheParamsKey`: the params as JSON with the keys of every map sorted
at every depth, typed, so `{"seed": "5"}` and `{"seed": 5}`, `["a", "b"]` and `["a b"]`, and a string
and the bool it spells all differ. An int 5 and the float64 5 that the MCP door decodes agree, as do a
`[]string` and a `[]any` holding the same strings. It exists because the string `StableParamsKey`
prints nested and non-string values with Go's `%v`, which is type-erased: an extract schema with
`"required": ["a b"]` and the same schema with `"required": ["a", "b"]` rendered alike, got the same
key, and the second was served the first's cached answer before its own schema was checked (a cached
reply is validated against the requesting call's schema only on a miss, not on a hit). Params with no
faithful typed form (NaN or an infinity, a function, a struct, a byte slice, a type with its own JSON
or text form, a `json.Number` that is not a number, a string that is not valid UTF-8, a
self-referencing value) fail closed: the call neither reads nor writes the cache, runs the model every
time, logs one line, and sets `cache_bypass` ("params: ...", a key and a kind, never a value) on the
result's meta, which `Run`, vision and transcribe write to their ledger row; `RunTier` writes no ledger
row. Such a call is not harvested as an exemplar either. There is no fallback to a `%v` rendering,
which would reopen the collision.

`tasks.StableParamsKey` stays for what it always named, the render, video and edit output files and
the exemplar rows, and is not part of the cache key. It percent-escapes `%`, `;` and `=` in keys and
values so that every top-level `key=value;` entry is unambiguous, renders exactly as it always did for
parameters without those characters (Windows paths with backslashes included), and keeps Go's `%v`
rendering for nested and non-string values: a limit that now matters only for file stems and exemplar
rows, and is held by a test. The stems hash the prompt and this string with no boundary between
them, so the escaping does not make file names injective.

The encoding changed once. It used to join the parts with a NUL byte, so `Key("a", "b")` was
`Key("a\x00b")` and a request whose text held a NUL could forge a boundary. Every key is derived from
the encoding, so every existing key changed with that fix and the cache started cold: entries stored
under the old keys are never looked up again, and the cache has no eviction, so they stay in the file
as dead weight until it is removed. The cache is a transparent accelerator, so nothing else changed
(changelog entry "the result-cache key can no longer be forged from request text"). A later change
to the encoding has the same cost, which is why `TestKeyEncodingIsPinned` holds it to exact values.

### Why "recordless" split into two constructors

The original single invariant bundled two unrelated guarantees:

1. **the agent's internal offload calls must not pollute the savings ledger** — those are the harness
   talking to itself, not work a caller delegated, so counting them inflates every savings number; and
2. **those calls must not read or write the result cache.**

(1) is a real accounting invariant and is kept exactly. (2) was collateral damage: it made the loop
re-run the model on byte-identical input, so an agent that summarized the same file twice in one run
paid twice. Nothing about ledger hygiene requires that, and the cache key binds the prompt template
and exemplar set, so an entry written by one caller is valid for any other.

**Cache participation is a property of the pipeline, never of `RunTier`.** That distinction is
load-bearing: the shadow-labelling flywheel drives `RunTier` on the *main* pipeline — the one with an
open cache — to evaluate what a counterfactual tier *would* have answered. A cache hit there would
grade a stored answer instead of the tier, and a cache write would fill the store with counterfactual
results. Only `NewInLoopPipeline` opts in.

`RunTier` has its **own keyspace** (`cacheKeyForTier`), disjoint from `Run`'s, keyed on the **actual
tier** and carrying the template tag. Sharing `Run`'s constructor was not enough: with
`exemplar_shots` at its default of 0 every other ingredient coincided, so both paths computed the
same key whenever the pinned tier was the primary model, and they overwrote each other's entries
repeatedly. The consequence of the split is that an in-loop offload does not reuse a cascade answer
— which was never sound anyway, since a pinned tier must get *that tier's* output.

## Dependencies

`internal/llamaclient` (completion client — including the per-model `seat_endpoints` static
pins and the busy-aware `cascade_remote_lanes` failover), `internal/gbnf` (schema→grammar),
`internal/grounding`, `internal/confidence`, `internal/ledger`, `internal/config`. Media, vision, and
speech tasks dispatch out to their own backends.

## Downstream effects

Every caller — CLI, MCP tools, the coding agent, fleet jobs — goes through here. Changing gate
behavior changes the defer rate everywhere at once, which is why thresholds are config-driven rather
than compiled in.

## Invariants and assumptions

1. **A Defer is a success signal.** Never convert one into an error, and never add a cloud fallback
   to avoid one — see
   [ADR 0001](../architecture/decisions/0001-defer-never-cloud-fallback.md).
2. **Structured output comes from a raw GBNF grammar field** on llama.cpp seats, from vLLM's own
   `structured_outputs: {"json": <schema>}` on the seats `vllm_seats` declares, and from OpenAI
   `response_format: {"type": "json_schema", "json_schema": {"name": "output", "strict": true, "schema": <schema>}}`
   on the seats `strata_seats` declares (all alias-resolved through the llama-swap roster) — because vLLM
   accepts and DISCARDS the `grammar` field and Strata constrains decoding via `response_format`, whereas
   llama.cpp seats still never receive `--json-schema` or `response_format` — see
   [ADR 0002](../architecture/decisions/0002-grammar-reliable-serving-flags.md) and its 2026-09-18
   amendment (register D-129). A seat whose runtime cannot constrain decoding at all (the RKLLM runtime on
   an RK3588 NPU: HTTP 400 `constrained_decoding_unsupported` to any grammar or schema, logprobs ignored)
   is declared in `unconstrained_seats`, written by the tier's `rkllm` media seat. For it the pipeline sends
   NO grammar, NO schema and NO logprobs request, states the exact JSON shape in the system prompt
   (`tasks.Built.ForUnconstrained`; the prompt of every other seat is byte-identical), parses the reply
   leniently (fences and leading prose stripped) and accepts it only after strict validation against the
   schema the grammar would have enforced: every key present, types right, the classify label in the allowed
   set, no extra key. A failure takes the correction retry, then defers naming what failed; grounding and
   classify's self-reported confidence gate still apply, and the decision-margin gate is inert there (it
   needs logprobs). summarize and triage run the same validated path locally and are never admitted on the
   fleet text lane. See [ADR 0069](../architecture/decisions/0069-an-unconstrained-seat-runs-classify-and-extract-from-the-prompt-and-the-text-lane-ships-dark.md).
3. The recordless path writes nothing — no ledger, no cache, no shadow capture.
4. Infrastructure failures do not escalate.
5. The reasoning Tier never fabricates a pass: garbage from it still defers.
6. **One llama-swap serving slot holds one model at a time.** Every generation request passes
   through the Model Affinity Gate (`internal/modelaffinity`) before it is sent. Same model on the
   same base is concurrent; a different model parks until the in-flight batch drains. The gate is
   per process, an accepted limit: two harness processes on one box do not see each other's
   in-flight model, while the run cap and the media-lease fence are machine-wide (the amendment of
   2026-10-14 names the trigger that would reopen it). See
   [ADR 0025](../architecture/decisions/0025-model-residency-is-arbitrated-in-process-by-base.md).
7. **A cascade rung never evicts a loaded vLLM seat** while `cascade_seat_guard` is on. The rung
   rides its lane or is served by the seat, and an unknown reading fails toward the seat. With no
   vLLM seat loaded, the cascade is unchanged.

## Error handling

Recoverable model-quality failures escalate. Infrastructure failures defer with `err_class`
(`oom`, `timeout`, `http_5xx`, `conn_refused`, `gpu_busy`). Exhausting the chain defers with the last
reason and any partial output preserved in `Partial`.

A request can also fail without reaching llama-swap at all: if the Model Affinity Gate's bound
expires while the request is parked behind another model, it returns a `*modelaffinity.WaitError`
naming the base, the model wanted, the model that held the slot, and how many switches were queued
ahead. Its wording carries the substring `classifyErr` buckets congestion by, so it files as
`timeout` rather than `other`.

## Security and privacy notes

The cascade holds no credentials. By default it reaches no network beyond the configured local
endpoint; since 0.65.0 two opt-in config keys can route a seat's completions to a base on the
operator's OWN tailnet, never cloud (ADR 0023): `seat_endpoints` (a static per-model pin — that
seat is always remote) and `cascade_remote_lanes` (busy-aware failover — the lane is taken per
call, only while the local box would make the call wait and a cached alias-aware roster probe
confirms the lane serves the SAME model, fail-closed to local, one serve-log line per reroute).

**Two things make the local box "busy" for a lane (register C-41).** The machine-wide GPU lease
being held, as before — and, per model, a swap that would have to wait: this box's llama-swap
lists ANOTHER model (alias-aware) either `starting`/`stopping`, or `ready` with the seat gauge
(`internal/seatload`, the reader behind `gpu status`'s "N request(s) in flight") reporting at
least one request in flight. That second trigger is the measured C-41 symptom, which carries no
lease at all: an agent seat loaded by another session, a mutually-exclusive `interactive` set, so
every cascade tier needs a swap — and llama-swap swaps only once the loaded model's in-flight
requests finish (300–900 s contracts), so the tier sat in that queue until its own HTTP deadline
and deferred. A loaded but IDLE model is not busy (llama-swap swaps it out at once; when that
model is a declared vLLM seat, the seat guard above keeps the swap from happening at all), the
requested model being the loaded one is never busy (no swap at all), and every unreadable probe
— `/running`, the roster, the gauge — reads as NOT busy: "could not tell" never moves a call off
this machine. One reading is cached 5 s per base.

**A lane call never waits on this box's GPU lease (register C-41c).** The machine-wide lease governs what loads
into THIS box's VRAM; a request the lane sends to another node loads nothing here. So a lane call (and a seat pinned
to another node through `seat_endpoints`) admits through `modelaffinity.AdmitOffBox`, which keeps the in-process
per-base queue and skips the card wait, while the local base keeps `Admit` and waits. Before 0.125.1 the lane fired,
logged its reroute, and then sat out the whole lease bound at home — measured 2026-09-15 under a media lease: 240 s,
`gpu-lease timeout`, and no request at the node.

**A lane base is one of two shapes, and the lane finds out which (register C-41b).** One cached
probe per base per 30 s decides it: a base that answers `GET /fleet/health` with a `node_id` is a
FLEET NODE — residency is that payload's `served_models` (ids and aliases), and the call rides
`POST /fleet/chat` on the node's `:18811` carrying `fleet_auth_token`, which the node forwards
byte for byte to its own loopback llama-swap. Anything else is a plain llama-swap: residency is
`GET /v1/models` and the call rides the client's own completion path with no credential, exactly
as before node lanes existed. The node shape exists because both fleet nodes bind llama-swap to
`127.0.0.1:11436` only, so the llama-swap shape is unreachable from another box and the lane
would never engage there; binding llama-swap to the tailnet would be a new unauthenticated
listener, which is what the vision lane refused to do in 0.116.0 (ADR 0040). The node publishes
`chat_lane` in health under the same one-predicate rule as the agent and vision lanes — health
advertises it exactly when `POST /fleet/chat` will admit — and it is a SYNCHRONOUS forward, never
a job: a single short cascade call has no business in the job store, and the queueing it might do
belongs on the node's llama-swap. Fail-closed on every doubt: no `chat_lane`, the model absent
from `served_models`, or no `fleet_auth_token` on this box for a base past loopback all read as
NOT resident, and the call stays local with one log line per window.

Routing never changes WHICH model answers, only WHERE. Both keys are vetted by the tailnet guard
at config load (naming the offending key) and by the resolve-and-pin `SafeTransport` dial gate on
every request. Task input passes through the ledger only as metadata and token counts, not as
content.

## Prefix reuse — why the prompt shape is load-bearing

The serving stack reuses a KV prefix, so the cost of a call is dominated by how much of
its prompt the server has already seen. **Measured on <node-b>, 2026-07-27, `gemma-4-e4b`:**

| call | `prompt_n` | `cache_n` | prefill | wall |
|---|---:|---:|---:|---:|
| cold — instructions + payload A | 2037 | 0 | 514.7 ms | 7.1 s |
| identical repeat | 1 | 2036 | 30.5 ms | 0.22 s |
| **same instructions, NEW payload** | **41** | 1996 | 85.8 ms | **0.30 s** |

The third row is the one that matters: a harness payload always differs, and only the 41
changed tokens were re-prefilled. That saving exists **only while the stable text comes
first and the variable document last**, which is how every builder in `internal/tasks`
is written — a constant `System` per task, then instructions/labels/schema/question,
then `TEXT:\n<input>` at the end.

It is one `fmt.Sprintf` argument order away from being lost **silently**: nothing would
fail, every call would just quietly pay full prefill again. `internal/tasks/prefixorder_test.go`
is the guard — the input must be the suffix of the user message, appear exactly once, and
the system prompt must be byte-identical across two different inputs.

Two things this does NOT mean:

- **It is not a reason to add `--swa-full` to the small tiers.** That flag was measured as
  load-bearing for the large iSWA models (Laguna, V4-Flash) and is set for them. The
  harness's own tiers reuse prefixes on this box *without* it — the table above was
  measured against a `gemma-4-e4b` entry that does not carry the flag — and forcing a full
  window would cost KV memory on exactly the tiers that have least to spare. Verify per
  model before copying serving flags between them.
- **It changes no defer or escalation decision.** Those gates are confidence- and
  validation-driven, never latency-driven, so cheaper repeat calls do not re-tune anything.

If you benchmark this yourself, use the server's own `timings.prompt_n` as ground truth —
did it re-prefill? — never process memory. An mmap'd model's weights live in the page
cache, not the process working set, so a "did it restart?" check based on RSS reports
phantom restarts and has already produced one retracted root cause.

## Observability and debugging

- `local-offload doctor` — endpoint health, per-alias reachability, and the derived media routes
  (a media binding whose file is absent exits non-zero — see
  [media-generation.md](media-generation.md#capability-is-derived-never-declared)).
- `local-offload models` — the resolved Tier routing table.
- `local-offload ledger --since N` — savings accounting.
- The ledger's per-entry metadata (`escalations`, `margin`, `grounded`, `err_class`, `reasoning`) is
  the primary debugging signal for "why did this defer?"

## Testing notes

`internal/pipeline/` carries focused suites per concern: `runtier_test.go` (the no-side-effect
invariant), `pipeline_reasoning_test.go`, `pipeline_confhead_test.go`, `knn_prefilter_test.go`
(entry-tier selection), `seatguard_test.go` (the seat guard end to end through `Run` over a real
llama-swap config file), plus per-task defer tests. `internal/seatguard/` pins the llama-swap
routing solver and the guard's reading and staleness rules. `internal/grounding/` and
`internal/ledger/` have their own unit tests.

## Common pitfalls

- **Treating a defer as a bug.** It is the designed outcome when confidence is low.
- **Expecting grounding to gate summaries.** It is logged for summaries, actioned only for extract.
- **Reading "ungrounded" as text mismatch on a number.** Numbers are compared by value across locales, so a
  number the source writes as `2.354,40` is grounded by 2354.4; an ungrounded number is one the source never writes.
- Assuming escalation happens on any failure — infrastructure failures deliberately do not escalate.
- Assuming `Reasoning` implies a different model. Under the shipped default it is the same model
  as the escalation Tier (they differ only if the config binds them apart, as the ≥16GB matrix
  recommendation does); the flag is what tells them apart.
- Reading logprobs under an active grammar as if they were unconstrained. They are pre-mask.
- Expecting a margin escalation from an unconstrained seat. No logprobs come back, so no margin is recorded and
  only strict validation, grounding and classify's self-reported confidence can send its answer up.

## Source map

- [`internal/pipeline/pipeline.go`](../../internal/pipeline/pipeline.go) — chain construction, the
  walk, gates, reasoning tier
- [`internal/pipeline/recordless.go`](../../internal/pipeline/recordless.go) — the nil-store
  construction
- [`internal/pipeline/seatguard.go`](../../internal/pipeline/seatguard.go) — the seat guard
  applied to one call's chain (the three doors and the decision log line)
- [`internal/seatguard/`](../../internal/seatguard/guard.go) — the guard's readings and verdict
  (`guard.go`) and llama-swap's routing solver over the serving config (`residency.go`)
- [`internal/core/types.go`](../../internal/core/types.go) — `Result`, `Meta`, `Deferf`
- [`internal/grounding/grounding.go`](../../internal/grounding/grounding.go)
- [`internal/cache/cache.go`](../../internal/cache/cache.go) — the lazy handle, the
  read-through reader, the sibling sweep and the bounded promotion
- [`internal/ledger/ledger.go`](../../internal/ledger/ledger.go)
- [`internal/confidence/confidence.go`](../../internal/confidence/confidence.go) — `Margin` (matched
  scale, unchanged), `MarginDetail` / `MarginFull` (full scale, declared mass, ambiguous count)
- [`internal/config/config.go`](../../internal/config/config.go) — tier aliases and threshold defaults
- [`internal/modelaffinity/affinity.go`](../../internal/modelaffinity/affinity.go) — the Model
  Affinity Gate: admission keyed on the resolved base, batching, the bound
- [`internal/llamaclient/client.go`](../../internal/llamaclient/client.go) — the three generation
  methods and where the gate is taken
- [`internal/llamaclient/lanes.go`](../../internal/llamaclient/lanes.go) — `resolveEndpoint`, whose
  base decision the gate consumes and never re-decides
- [`internal/sttclient/sttclient.go`](../../internal/sttclient/sttclient.go) — the whisper client: the
  single-slot mutex, the in-line count, `UnloadIfIdle`, and where the no-speech verdict is produced
- [`internal/pipeline/forecast.go`](../../internal/pipeline/forecast.go) — `runForecast`, the forecast branch of `Run`
- [`internal/forecastclient/forecastclient.go`](../../internal/forecastclient/forecastclient.go) — the fenced client of
  the forecast seat and its typed errors
- [`internal/forecastserve/`](../../internal/forecastserve/forecastserve.go) — the launcher and the embedded
  [`timestral_server.py`](../../internal/forecastserve/timestral_server.py)
- [`install_forecast.go`](../../install_forecast.go) — `install forecast`, which resolves the revision and the weights' digest from the publisher at install time

## Related docs

- [../architecture/decisions/0001-defer-never-cloud-fallback.md](../architecture/decisions/0001-defer-never-cloud-fallback.md)
- [../architecture/decisions/0002-grammar-reliable-serving-flags.md](../architecture/decisions/0002-grammar-reliable-serving-flags.md)
- [../architecture/decisions/0025-model-residency-is-arbitrated-in-process-by-base.md](../architecture/decisions/0025-model-residency-is-arbitrated-in-process-by-base.md)
- [../architecture/decisions/0010-tier-optimization-before-latency-defer.md](../architecture/decisions/0010-tier-optimization-before-latency-defer.md)
- [../glossary.md](../glossary.md)
