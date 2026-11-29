### Added - LTX-2.5 runs on up to four cards, so a 20 s 1080p clip fits a box of three 16 GB cards, and a box with more than two non-display cards is no longer refused by card-only placement

- **What was missing.** The card-only placement took exactly two non-display cards. A box with three or four of them was refused outright,
  and two 16 GB cards cannot hold a 1920x1088x481 LTX-2.5 clip at all: the sampler and the latent upscaler take the whole compute card, so the
  20 GiB DiT would have to sit on one storage card with 14.9 GiB usable (22.7 GiB needed with both VAEs and the context).
- **The typed doors.** Card-only placement no longer refuses a box with more than two non-display cards. A two-card recipe (Wan 2.2
  video, WAN-Animate-2, the image, edit and music recipes) takes the two preferred cards and runs as before; LTX-2.5 takes up to four. The new config key
  `gpu_multicard_order` orders the preference. Under a parent lease LTX-2.5 runs on all the cards the lease holds, two to four non-display cards; a two-card recipe still needs exactly two. The host-RAM sizing has an
  LTX-2.5 rule for three or four cards: on Windows it declares 24 GiB touched and 46 GiB of commit, the figures measured on 2026-11-28 (below). The typed door never
  uses a display card.
- **The runner** (`render/comfy-video.mjs --model ltx25 --wan-placement multicard`). More cards add storage for the weights, never compute: one card computes
  (cuda:0, chosen by size, then board power, then the wider PCIe link) and the others hold the DiT's donor blocks, widest link first, with both VAEs on the last. With no
  `--wan-resident-gb` the default 9 GiB share is lowered to what the clip leaves the compute card, down to 0 at 1920x1088x481 (`LTX-RESIDENT-NOTE`), sized from the two measured
  clips. A clip the compute card cannot compute is refused before ComfyUI starts, a clip above the largest measured one is noted as unmeasured (`LTX-GEOMETRY-NOTE`), and a
  long clip is decoded one temporal tile at a time with the finished frames kept on a card (`OffloadVAEDecodeTiledOnCards`), because the stock tiled decode would build 15.0 GiB beside the
  VAE. A display card joins only with the runner's own `--wan-display-gb <GiB>`, as the last storage card and inside 60 percent of it. Detail: `docs/systems/media-generation.md`,
  "LTX-2.5 on three or four cards".
- **Measured** on 2026-11-28 on one Windows workstation with three RTX 5060 Ti 16 GB cards (two on 8 PCIe lanes, one on 4 lanes in an external dock), image to video at 24 fps, the int8 DiT,
  ComfyUI `--gpu-only`, no weights streamed from host RAM. 1280x704x121: 130.0 s of ComfyUI time warm (180.5 s cold), peaks 11.06 GiB on the compute card and 11.09 and 6.50 GiB on the storage
  cards; with a 12 GiB share 123.2 s and 14.34, 8.06 and 6.50 GiB. 1920x1088x481 (20 s) with no share on the compute card: 1,414.5 s, peaks 15.31, 14.28 and 7.97 GiB, the decoded frames 11.23 GiB on the
  compute card. ComfyUI's working set peaked at 22.8 GiB for about 25 s while the text encoder was built, and system commit rose by 45.5 GiB at the long clip; shared GPU memory stayed flat, so nothing
  spilled. Three cards buy capability (the long clip), not speed: one card computes, and about 44 percent of the 130 s is weight placement. A game was running on the display card during timing, so the times are an
  upper bound for this hardware. Not measured: four cards, a display card as storage, any size between or above the two clips, a Linux host.
