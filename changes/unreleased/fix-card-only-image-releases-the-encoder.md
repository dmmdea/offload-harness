### Fixed - the two-card image and edit recipes for krea2, Qwen-Image 2512 and Qwen-Image-Edit 2511 release the text encoder before the DiT is placed, and a GGUF image call no longer reuses an instance without ComfyUI-GGUF

- **What happened.** On 2026-11-28 a krea2 render at 1024x1024 through the card-only placement on two 16 GiB cards ran out of memory at the
  sampler (`Allocation on device 0 would exceed allowed memory`). The storage card still held the 8.27 GiB text encoder when 12.88 GiB of
  the DiT arrived there. A `--gpu-only` launch never moves a loaded model off its card by itself; these three graphs had no release node and
  ran only when ComfyUI dropped the encoder on its own. The Qwen-Image 2.1, Wan and LTX-2.5 graphs already release it through a node.
  In the same session a Qwen-Image 2512 GGUF call that followed a krea2 call inside the instance's idle bound failed in 4 s with
  `KeyError: 'unet_gguf'`: the kept instance had been launched without ComfyUI-GGUF, and the image planner did not mark a GGUF launch,
  so the lifecycle reused it.
- **What changed.** Under the multicard placement the krea2, 2512 and 2511 graphs route their conditioning through
  `OffloadFreeAfterEncode`, so the encoder leaves the storage card before the sampler places the DiT. The single placement's graphs are
  unchanged. The image planner marks the launch of a recipe that needs ComfyUI-GGUF, as the Wan planner does for a GGUF expert, so a kept
  instance without that pack is replaced.
- **Measured.** Through the typed doors on the same two cards (RTX 5060 Ti 16 GB): krea2 1024x1024 in 84.5 s of ComfyUI time (8.27 GiB
  freed on the storage card), the 2511 fp8mixed edit of one 1024x1024 source in 134.1 s (7.72 GiB freed), and the 2512 Q5_1 GGUF at
  1328x1328 in 612 s right after a krea2 render (the kept instance was replaced by one that imports ComfyUI-GGUF, 7.72 GiB freed).
