### Changed - LTX-2.5 on several cards runs each block where it is stored, with int8 attention, and a 20 s 1080p clip takes 495 s where it took 1,414 s

- **What it does.** The card-only LTX-2.5 placement (`--model ltx25 --wan-placement multicard`) no longer sends a block's weights to one compute
  card at every sampler step. `--ltx-compute stored` (the default when the cards have room, `one` otherwise with an `LTX-COMPUTE-NOTE`) runs every
  transformer block on the card that stores it (`OffloadComputeOnCards`), and the split text encoder's layers run where they are stored too.
  `--ltx-attention pytorch|kitchen|sparse` picks the attention: ComfyUI's int8 kernel by default, and block-sparse attention on long sequences when the
  clip's second stage has 49,152 tokens or more and no flag was given (`LTX-ATTENTION-NOTE`; it is an approximation, and `--ltx-attention kitchen`
  keeps every attention exact). The tiled decode takes its temporal tiles on several cards at once, a mapped weight file is paged in by 8 threads
  ahead of its copy to the cards (`OFFLOAD_RO_TOUCH=0` turns that off), and `comfy-video.mjs --batch jobs.jsonl [--results r.jsonl]` makes several
  clips of one size in one graph, the text encoder and the DiT loaded once.
- **Why.** One card computed and the others only stored, so every stored block crossed a PCIe link at every step, and attention ran in bf16: a 5 s
  1280x704 clip took 121.7 s on three 16 GiB cards and a 20 s 1920x1088 clip 1,414.5 s. A fresh mapping also copied to a card at 1.7 GiB/s, against
  6.1 GiB/s once its pages were touched.
- **Check.** On a workstation with three 16 GiB cards, the int8 DiT and encoder, one run each: 1280x704x121 in 93.6 to 101.3 s over six runs
  (sampler 2.0-2.2 and 6.1 s/it, before 3.14 and 9.82); four such clips in one graph in 243.3 and 244.1 s, about 49 s per further clip;
  1920x1088x481 in 495.1 s with the defaults and 720.2 s with every attention exact. ComfyUI's shared GPU memory stayed at 94 MiB per adapter in
  every three-card run, so nothing spilled into system RAM. Two cards made the 5 s clip in 100.2 s. Four cards with a display card storing 2.0 GiB
  made it in 89.9 s and the 20 s clip in 516.8 s, where the compute card's shared GPU memory rose by 98 MiB for about 7 s. The 5 s clips of the
  routed encoder, of the batch graph, of two cards and of four cards are bit for bit the three-card clip. The first sampler's rate follows the
  host's Python thread: it ran at 1.6-1.7 or at 2.0-2.2 s/it, and at the faster rate a clip took 88.4 s on a kept instance.
- **Tried and not kept.** Sampling two clips at once on the two computing cards (no gain: each clip's step took twice as long) and block-sparse
  attention at 1280x704x121 (109.2 s against 97.5 s).
- **Details.** `docs/systems/media-generation.md`, "LTX-2.5 on two cards" and "LTX-2.5 on three or four cards".
