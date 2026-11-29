### Added - The two-card Ampere tier seeds its media bindings, and a video family entry keeps the machine's upscaler

- **What it does.** `ampere-2x16` now seeds the image, edit, inpaint, upscale, animate, video and music bindings its reference box runs,
  every GPU route on the card-only placement (`multicard`, with `gpu_card_scoped_leases` on and ComfyUI started `--gpu-only` with dynamic
  VRAM off): krea2 as the image default beside five Qwen-Image and FLUX.3 klein families, Qwen-Image-Edit 2511 as the edit default beside
  the 2.1-turbo edit family, LTX-2.5 as the video default beside a Wan 2.2 family, and one ESRGAN upscaler for stills and for video. The
  tier page (`docs/tiers/ampere-2x16.md`) lists every key. Separately, a `videogen_families` entry that names no `upscale_model` now keeps
  the box's `videogen_upscale_model`, `videogen_upscale_width` and `videogen_upscale_height`; an entry that names its own model keeps its
  own model and size.
- **Why.** A fresh install of the tier had no image or video key, so its media routes read `NOT CONFIGURED` until an operator copied the
  bindings in by hand. And on a box seated to LTX-2.5 with a `wan22` entry, a Wan render with `upscale: true` was written at its native
  size and reported as a success, because the entry replaced the whole binding, the machine's upscaler included (1920x1080 asked,
  768x432 written).
- **Check.** On the reference box (two 16 GB Ampere cards), one `generate-video --model wan --upscale` request through the video door, with
  the renderer replaced by a stub that records its arguments, a `wan22` entry without upscale keys and the three flat keys set: 0.241.1
  passed no upscale argument, this build passed `--upscale-model 4x-UltraSharp.pth --upscale-width 1920 --upscale-height 1080`. With those
  arguments reaching the renderer the same request wrote 1920x1080 (17 frames, 1,526 s, 13,230 MiB peak on one card and 3,756 MiB on the
  other). `install seed --profile ampere-2x16` prints the seeded config. Not seeded: the full Qwen-Image 2.1 bf16 edit family, which
  placement refuses on this pair (its recipe needs 14.5 GiB on the compute card, and 14.0 GiB is usable after the 1 GiB reserve).
- **Details.** `docs/systems/media-generation.md` ("The post-decode upscaler is the machine's, not the family's"), `docs/tiers/ampere-2x16.md`.
