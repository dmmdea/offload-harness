### Changed
- Consolidated llama-swap YAML parsing and macro expansion into a single shared leaf parser (`internal/servingcfg.ParseSwapYAML`, `MacroTable`, `ExpandMacros`) used across `servingcfg`, `seatguard`, `update`, `servingtmpl`, and `install render`.
- Added opt-in `--ltx-keep-resident` for 3+ card LTX-2.5 multicard renders (`render/wan-multicard.mjs`, `render/wf-ltx25-i2v.mjs`, `render/comfy-video.mjs`) to keep the 20.1 GiB DiT and 14.3 GiB text encoder co-resident across consecutive clips when combined card VRAM fits without host RAM spill (bounded by `COMFY_IDLE_FREE_SEC=300`).

### Removed
- Removed the parked `compaction-eval contextbench` benchmark subcommand and its 24 files (`compaction_contextbench*.go`, `internal/compeval/contextbench_*.go`, `scripts/contextbench_parity_regen.py`), retaining the active trace PII redactor and self-test primitives in `internal/compeval`.
