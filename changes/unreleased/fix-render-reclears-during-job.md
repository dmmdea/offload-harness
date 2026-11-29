### Fixed - A render re-checks its leased cards while it runs, so a model that llama-swap starts there mid-render leaves

- **What it does.** Under a media-class card lease that was handed an unload list, every render job reads that list against llama-swap's `/running`
  once more just before it submits its graph and then every 15 s while it runs (`withGpuSlot`). A listed model found resident on the lease's
  cards is unloaded after at most one period of grace, and the runner says `GPU-LEASE-RECLEAR: <model> was loaded on this lease's card(s)
  while the render was running and was unloaded`. Each check first proves the lease is still the runner's, never overlaps the one before it,
  and the watch stops on every exit path. `GPU_LEASE_RECLEAR_SEC` sets the period; `0` turns the watch off. A whole-node lease, a lease
  with no list and a text-class lease (where the runner unloads nothing) are unchanged. `freeLlamaSwap` now resolves to the ids it unloaded.
- **Why.** The lease clears its cards once, before ComfyUI starts, and the load fence stops only requests that reach it after the lease came
  up. A request that was already inside llama-swap is past the fence, and llama-swap starts its model the moment the model it waited behind
  is gone, which is the lease's own unload. On 2026-11-29 a 2.3 GiB speech model loaded that way on a compute card 41 s after the clear and
  stayed under the render. That 5 s clip had the room; a 20 s 1080p clip does not (its cards peak at 14.4 and 15.3 of 15.9 GiB), so the
  model would have pushed the render into shared memory or out of memory.
- **Check.** On a workstation with three 16 GiB cards, one 1280x704x121 clip under a media-class lease on the three cards, while a client
  that is not the harness asked llama-swap for the speech model 20 s after the graph was submitted and then sent it a long transcription.
  Both loads were cut while still starting: the health request got http 500 after 6.7 s and the transcription `matrix: model unloaded` after
  14.9 s. The runner printed the `GPU-LEASE-RECLEAR` line twice, the model was never ready, its card peaked at 13.0 GiB, ComfyUI's shared GPU
  memory stayed at 94 MiB and the clip is bit for bit the reference clip. The same run without the watch (under a text-class lease): the
  model was ready 80 s after the request, stayed for the remaining 64 s of the render and was still resident when the probe ended 44 s
  later, and its card peaked at 15.0 of 15.9 GiB. `withgpuslot.test.mjs` carries the case with an injected timer.
- **Details.** `docs/systems/gpu-lease.md`, "During a render".
