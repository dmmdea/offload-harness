### Fixed - A stop that arrives while a vLLM seat is still launching ends the launch, so no engine comes up after the stop

- **What it does.** `seat_fg.sh` writes a launch marker (`seat-launching-<port>` in the seat's work directory: its pid and its start time)
  before it prepares anything. `seat_stop.sh` reads it: when the process it names is still that launcher (same pid, same start time, command
  `seat_fg.sh`, not a zombie), the stop freezes it, kills it with everything it started and waits for it to be gone. The stop the launcher runs on
  itself (`SEAT_STOP_ATTACHED`) leaves the launcher alone, and a marker whose pid now belongs to another process ends nothing. On Windows with a
  WSL seat, `seat-cmdstop.ps1` reports "seat stopped" only when the port is silent, the start task has ended and the stop task has begun. While the
  start task still runs with the port silent it runs the stop task again (up to 3 times); after 55 s it ends the start task and exits 1.
- **Why.** The launcher prepares for 40 to 150 s (share mount, cache server, memory check) before it becomes the engine, and the stop looked only
  for an engine on the port. A stop inside that window killed nothing and reported success, and the launcher then brought up an engine the model
  proxy did not list: no idle unload applied to it, and a GPU lease's unload could not see it. On 2026-11-29 a stop one second after a start
  request was followed 39 s later by an engine on the two cards a video render had just been granted. It put 8.9 GiB on each card, the host's
  available memory fell from 47 GiB to under 2 GiB, and the render held its lease for 25 min 27 s and returned no clip. The same race had run four
  times in the hour before.
- **Check.** On a workstation with a WSL seat, under a GPU lease on the seat's two cards, one run: a start request followed by an unload 1 s
  later, then the same with 20 s. Both stops logged `seat_stop: a launch of this seat is in progress (launcher pid N, not the engine yet)`, and the
  wrapper logged "seat stopped" 6 s and 8 s after the stop request. For 180 s after each stop the start task was `Ready`, the proxy listed no
  running model and both cards held 0 MiB. With the same scripts the lease's own unload stopped a running seat in 7 s, and the warm-back at
  release started it normally (up 4 min 12 s after the request). `seat_fg.stale-mp.tests.sh` carries the incident as case 12a.
- **Upgrading a seat.** `seat_fg.sh` and `seat_stop.sh` are shipped as they are: copy both into the seat's directory (inside the distro on
  Windows), together, with a rename so a running stop keeps the file it opened. `seat-cmdstop.ps1` is written by `install vllm-seat`.
- **Details.** `docs/OPERATOR-GUIDE.md`, "A stop during a launch".
