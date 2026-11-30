### Fixed - An LTX-2.5 render whose cards hold memory the placement did not plan for says so

- **What it does.** Under `--model ltx25 --wan-placement multicard`, the runner reads each card's `memory.used` again once ComfyUI is up,
  inside the lease and after the slot has cleared the cards. On each card where memory in use beside this job's ComfyUI is more than the
  plan leaves free at the clip's peak, it prints `LTX-ROOM-NOTE` with the card, the role, the amount and what the plan leaves there. The
  video door repeats the line on its stderr (`gpugen: LTX-ROOM-NOTE: ...`) and adds it to a failure's reason. Nothing else changes: the render
  goes on.
- **Why.** The planner sizes cards by their whole memory, from a table read before the lease clears them, so it cannot see memory that a
  process outside the harness holds. A 20 s 1080p door call ran while a video editor, set to use every card, held 2.7 GiB on the compute
  card. The clip leaves that card 0.6 GiB at its peak. PyTorch recovered from 35 allocation failures, and 96 MiB went to shared GPU memory
  for 13 s. The clip came out right, but nothing reported the shortfall: it showed up only because the run was being sampled.
- **Check.** On three 16 GiB cards with the editor holding 2.4 to 2.7 GiB on each, the planner and the check were run on the live card table.
  1280x704x121 gave no note. 1920x1088x481 named the compute card (2.3 GiB in use, 0.6 GiB left) and one storage card (2.1 GiB in use, 1.0 GiB left).
  Then one 10 s 1080p clip (1920x1088x241) was rendered by this build's runner under a media-class lease:
  - The note named the compute card (2.9 GiB in use, 0.8 GiB left) and that storage card (2.2 GiB in use, 2.0 GiB left).
  - ComfyUI's shared GPU memory rose on exactly those two cards, to 190 and 156 MiB from 72 to 84 MiB, and stayed at 94 MiB on the third.
  - The clip came out right in 319.8 s of ComfyUI time (241 frames, AAC audio).
- **Details.** `docs/systems/media-generation.md` ("Memory the plan did not count").
