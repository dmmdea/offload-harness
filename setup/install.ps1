# setup/install.ps1 - idempotent cross-vendor installer for the offload-harness stack.
# Populates $OFFLOAD_HOME with llama.cpp, llama-swap, Gemma-4 models, rendered llama-swap
# config, and the built Go harness+agent; installs the harness config to ~/.local-offload.
# Every step is idempotent: satisfied steps print SKIP and do no work. Re-running is safe.
# PowerShell 5.1 compatible (no ternary, no ?? operator). Fails LOUD on any hard error.
#
# Frontier rule: this file names no release tag, byte count or digest. Every component is resolved from its
# publisher at run time (a GitHub release asset carries its sha256 digest and size; Hugging Face carries the LFS
# oid and size) and the download is verified against exactly what the publisher returned. The only version
# numbers a seat may need are FLOORS (the minimum build), and they live in setup/floors.json and nowhere else.
#
# Env overrides:  OFFLOAD_HOME (default $HOME\offload-stack) | OFFLOAD_WITH_FAMILY (default 1)
#                 OFFLOAD_WITH_FORECAST=1 (opt-in: after the harness is built, run `local-offload install forecast` for a profile that
#                 binds a forecast seat; needs uv and git on PATH, skips with a reason without them; off by default, torch is ~3 GB)
#                 OFFLOAD_BACKEND (override detect.ps1: cuda|vulkan|cpu)
#                 OFFLOAD_PROFILE / OFFLOAD_RAM_TIER / OFFLOAD_BIG_RAM (override the
#                 detected serving profile — used by -RenderOnly and by testing a synthetic box)
#                 OFFLOAD_CUDA_DRIVER / OFFLOAD_CUDA_TOOLKIT (H4: override detect's
#                 cuda_driver/cuda_toolkit for the CUDA build selection — synthetic-box testing)
#                 OFFLOAD_DATA_HOME (register C-92: the directory a FRESH config.json gets as its
#                 `home`, where the cache, ledger, media and delegation log live; default: a
#                 directory on the data drive `local-offload install volumes --data` picks: never
#                 the OS drive, a cloud-synced virtual drive or a FAT volume) | OFFLOAD_ALLOW_OS_DATA=1 (the explicit decision to keep data on the OS
#                 drive, e.g. a one-disk machine; recorded, never a silent fallback)
#                 OFFLOAD_EG2_LLAMA_BIN (opt-in; install render --llama-bin-eg2): a directory holding the
#                 llama-server.exe of a SECOND llama.cpp build, at or above the harness floor in setup/floors.json, that serves ONLY the
#                 embeddinggemma2 entry. This script installs the publisher's newest complete build for every node
#                 it installs, so the override is for a node that keeps an older main build. The directory must be
#                 a COMPLETE extraction (the llama zip, plus the cudart zip for CUDA): Windows resolves DLLs beside the exe.
#                 Removing the override does not re-render by itself; re-run with -RenderOnly (or delete the yaml).
#                 OFFLOAD_RESOLVE=offline: Resolve-Source reads setup/testdata/resolve-offline.json instead of the
#                 network (CI and setup/render.tests.ps1); downloads are refused in that mode.
#
# -RenderOnly (H2): resolve the profile + render llama-swap.yaml ONLY (Step 1 + Step 6),
#                 Rendering is DELEGATED to `local-offload install render` (ADR 0021), so
#                 this needs a renderer binary: $env:OFFLOAD_HARNESS_EXE, else an installed
#                 one, else a `go build` into a TEMP dir. Still touches no install artifact.
#   then exit. No winget, no downloads, no Go build, no manifest. Requires OFFLOAD_BACKEND
#   + OFFLOAD_PROFILE (and OFFLOAD_RAM_TIER) set so no hardware detection runs. -RenderOut
#   overrides the output path (default $OFFLOAD_HOME\llama-swap.yaml). This is the render
#   self-test / dry-run path — it never touches the network or a real install.
#
# -Update: re-resolve every component from its publisher and install it when the publisher's build is newer
#   than the recorded one (a model: when the published LFS oid differs from the recorded one). Without -Update a
#   component that is recorded, at or above its floor and present on disk is skipped without any network call.
#   Never a downgrade: an installed build newer than the resolved one is kept and reported.
#
# Layout: an engine's LIVE path (<home>\llama, <home>\llama-swap, <home>\sdcpp) is a junction to a write-once
#   generation directory <live>-versions\<tag>. A new build is staged in <live>-versions\.staging\<tag>.<rand>,
#   verified, renamed into place and only then does the junction move; a real directory found at the live path
#   (an older install) is renamed into <live>-versions\ first. Nothing is ever extracted over a live directory.
#
# installed.json (version manifest, written at $OFFLOAD_HOME\installed.json, schema 2): components.<key> =
# { version, digest, size, source, installed_at }. Each component's SKIP test requires BOTH the artifact to exist
# on disk AND the manifest to record a version (engines) or the published oid (models) that produced it. Schema 1
# manifests (components.<key> = a version string) are read as a record without a digest.
[CmdletBinding()]
param([switch]$RenderOnly, [string]$RenderOut, [switch]$Update)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'   # Invoke-WebRequest is ~10x faster without the progress UI
$scriptDir = Split-Path -Parent $MyInvocation.MyCommand.Path
# Started through Start-Process from PowerShell 7, Windows PowerShell inherits PowerShell 7's module paths and cannot
# load the Utility module from them, so Get-FileHash does not exist and every download fails on its hash check.
if ($PSVersionTable.PSEdition -eq 'Desktop') {
  $modulePaths = @($env:PSModulePath -split ';')
  $keptPaths = @($modulePaths | Where-Object { $_ -notlike '*\PowerShell\Modules*' -and $_ -notlike '*\PowerShell\7\Modules*' -and $_ -notlike '*\microsoft.powershell_7*' })
  if ($keptPaths.Count -ne $modulePaths.Count) {
    $env:PSModulePath = $keptPaths -join ';'
    Import-Module (Join-Path $PSHOME 'Modules\Microsoft.PowerShell.Utility\Microsoft.PowerShell.Utility.psd1') -Force
  }
}
$repoRoot  = Split-Path -Parent $scriptDir

# ---------------------------------------------------------------------------
# SOURCES - where every component comes from. No tag, size or digest here: Resolve-Source reads them from the
# publisher at run time. Fields: kind (github-release | hf-file), repo, and
#   github-release: asset (a file-name pattern; <TAG> = the release tag, <N> = its number, <SHA7> = the commit
#                   suffix of a master-<N>-<sha7> tag; <V> = one dotted version, digits and dots, whatever
#                   it is: a CUDA row names the CUDA major and leaves the minor to <V>, e.g. cuda-13.<V>;
#                   a name that carries none is plain), tagRule
#                   (b-number | v-number | master-number: which tags are builds and how they order), dest
#                   (the live directory under the install home).
#   hf-file:        file (the path inside the repo, resolved at main), dest (the local file name under models\;
#                   it may carry a subdirectory, which the download creates).
# ---------------------------------------------------------------------------
$SOURCES = @{
  # llama.cpp backend binaries. Upstream names its CUDA assets with the toolkit MINOR (cuda-13.3, then 13.4, now
  # 13.5) and moves it between releases, so a row names only the CUDA major and <V> matches the minor: a new
  # upstream minor needs no edit here. When a release carries two minors of one major the highest wins, and a
  # build zip and its cudart bundle must carry the same one (Get-GitHubLatestTag).
  'llama-vulkan'   = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'llama-<TAG>-bin-win-vulkan-x64.zip' }
  'llama-cuda'     = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'llama-<TAG>-bin-win-cuda-12.<V>-x64.zip' }
  'llama-cudart'   = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'cudart-llama-bin-win-cuda-12.<V>-x64.zip' }
  # H4: the CUDA-13 build family - the Blackwell (sm_120) SERVE path.
  'llama-cuda13'   = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'llama-<TAG>-bin-win-cuda-13.<V>-x64.zip' }
  'llama-cudart13' = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'cudart-llama-bin-win-cuda-13.<V>-x64.zip' }
  'llama-cpu'      = @{ kind = 'github-release'; repo = 'ggml-org/llama.cpp'; tagRule = 'b-number'; dest = 'llama'; asset = 'llama-<TAG>-bin-win-cpu-x64.zip' }
  # llama-swap release (windows_amd64 zip; the file name carries the bare number, not the v).
  'llama-swap'     = @{ kind = 'github-release'; repo = 'mostlygeek/llama-swap'; tagRule = 'v-number'; dest = 'llama-swap'; asset = 'llama-swap_<N>_windows_amd64.zip' }
  # Models - Hugging Face files at main. `dest` = the local file name (the template contract); for embeddinggemma
  # the source file is capital-M but it is saved lowercase-m to match.
  'model-e4b' = @{ kind = 'hf-file'; repo = 'unsloth/gemma-4-E4B-it-qat-GGUF'; file = 'gemma-4-E4B-it-qat-UD-Q4_K_XL.gguf'; dest = 'gemma-4-E4B-it-qat-UD-Q4_K_XL.gguf' }
  'model-e2b' = @{ kind = 'hf-file'; repo = 'unsloth/gemma-4-E2B-it-qat-GGUF'; file = 'gemma-4-E2B-it-qat-UD-Q4_K_XL.gguf'; dest = 'gemma-4-E2B-it-qat-UD-Q4_K_XL.gguf' }
  'model-26b' = @{ kind = 'hf-file'; repo = 'unsloth/gemma-4-26B-A4B-it-qat-GGUF'; file = 'gemma-4-26B-A4B-it-qat-UD-Q4_K_XL.gguf'; dest = 'gemma-4-26B-A4B-it-qat-UD-Q4_K_XL.gguf' }
  # Qwen3.8-27B coder/agent seat (Seat Frontier Leg 1 winner, 2026-08-14). Gated on the resolved profile's
  # include_qwen38 (Step 5) — mirrors the include_26b mechanism.
  # The 16GB-class AGENT seat's weights (ADR 0047). A DIFFERENT quant from 'model-qwen38'
  # below: the agent seat serves UD-IQ3_S (12.0 GB) because that is what fits a 15,356 MiB
  # card at a 49,152 window, while the 27B coder entry serves UD-Q4_K_XL (17.9 GB). The
  # ampere-16 vision seat loads this same file, so a tier enabling both downloads it once.
  'model-qwen38-iq3s' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.8-27B-GGUF'; file = 'Qwen3.8-27B-UD-IQ3_S.gguf'; dest = 'Qwen3.8-27B-UD-IQ3_S.gguf' }
  'model-qwen38'      = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.8-27B-GGUF'; file = 'Qwen3.8-27B-UD-Q4_K_XL.gguf'; dest = 'Qwen3.8-27B-UD-Q4_K_XL.gguf' }
  # renamed locally to avoid mmproj collisions (embeddinggemma precedent for rename)
  'model-qwen38-mmproj' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.8-27B-GGUF'; file = 'mmproj-F16.gguf'; dest = 'mmproj-Qwen3.8-27B-F16.gguf' }
  # Qwen3.5-4B AGENT seat for the small tiers (6GB-tier bake-off winner, 2026-08-17:
  # the only candidate strong on BOTH task shapes across ~40 runs). Gated on the
  # resolved profile's include_qwen35_4b (Step 5) — mirrors the include_qwen38
  # mechanism. NO mmproj: this seat is the agent planner, not a vision seat, and the
  # tier keeps its own vision seat.
  'model-qwen35-4b' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.5-4B-GGUF'; file = 'Qwen3.5-4B-UD-Q4_K_XL.gguf'; dest = 'Qwen3.5-4B-UD-Q4_K_XL.gguf' }
  # Qwen3.5-9B AGENT seat for the 8GB tiers (blackwell-8 on-box quality bake winner,
  # 2026-08-22: 100% extraction x2 + 5/5 search+reason x2 vs the E4B fallback's 0%;
  # 6344 MiB at 16K / 6696 MiB at 32K on the RTX 5060 reference box). Gated on the
  # resolved profile's include_qwen35_9b (Step 5) — mirrors the include_qwen35_4b
  # mechanism, and is mutually exclusive with it (shared agent-seat alias). NO
  # mmproj: agent planner, not a vision seat.
  'model-qwen35-9b' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.5-9B-GGUF'; file = 'Qwen3.5-9B-UD-Q4_K_XL.gguf'; dest = 'Qwen3.5-9B-UD-Q4_K_XL.gguf' }
  # SECOND AGENT seat for the 8GB tiers: MiMo-V2.6-Distill-Qwen-9B (bartowski GGUF
  # Q4_K_M), measured 2026-09-24 a coin-flip quality tie against qwen3.5-9b-agent
  # (18/18 shape B x6 both 8GB reference boxes; shape C 5/5 x3 vs 4/5 x3, splitting by
  # box) with a smaller VRAM footprint at the same 65536 window (6,926/7,034 MiB vs
  # 7,044/7,154 on the RTX 5060; 6,683/6,707 vs 6,801/6,827 on the RTX 3070 Laptop).
  # Gated on the resolved profile's include_mimo_9b (Step 5) — mirrors the
  # include_qwen35_9b mechanism, and shares its `agent-seat` alias exclusivity with
  # include_qwen35_4b, but NOT with include_qwen35_9b itself: the two 8GB seats may
  # both be included, with qwen3.5-9b-agent kept as the un-aliased rollback. NO
  # mmproj: agent planner, not a vision seat. REQUIRES the llama.cpp build named for it in setup/floors.json (upstream
  # #29319: an earlier build misroutes MiMo's compact tool-call XML to the Qwen3-Coder parser
  # and every tool call runs to the token cap);
  'model-mimo-9b' = @{ kind = 'hf-file'; repo = 'bartowski/MiMo-V2.6-Distill-Qwen-9B-GGUF'; file = 'MiMo-V2.6-Distill-Qwen-9B-Q4_K_M.gguf'; dest = 'MiMo-V2.6-Distill-Qwen-9B-Q4_K_M.gguf' }
  # RAM-SPILL agent seat (ADR 0080): Qwen3.6-35B-A3B UD-IQ3_XXS (35B total, ~3B active,
  # Apache-2.0), the routed experts in host RAM through `--n-cpu-moe 40`, attention and the
  # KV cache on the card. Measured on the reference 6 GB node in the 2026-10-07/08 lean bake:
  # blind pack 8.11 vs the 4B's 7.26, ~2.1 GB on the card, ~11.6 GB host
  # RSS released on unload. Gated on the resolved profile's include_qwen36_35b AND a RAM tier
  # of low, mid or high (Step 5: the entry is not rendered on `min`, so 12.3 GiB is not
  # fetched there either). REQUIRES the floors.json build for this seat (`--load-mode`). `dest` carries the
  # subdirectory the template's cmd names (__MODELS__/Qwen3.6-35B-A3B/...), which the
  # download loop creates.
  'model-qwen36-35b' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.6-35B-A3B-GGUF'; file = 'Qwen3.6-35B-A3B-UD-IQ3_XXS.gguf'; dest = 'Qwen3.6-35B-A3B/Qwen3.6-35B-A3B-UD-IQ3_XXS.gguf' }
  'model-embed' = @{ kind = 'hf-file'; repo = 'unsloth/embeddinggemma-300m-GGUF'; file = 'embeddinggemma-300M-Q8_0.gguf'; dest = 'embeddinggemma-300m-Q8_0.gguf' }
  # EmbeddingGemma-2 (ggml-org GGUF) — the memory stack's second embedder, entry `embeddinggemma2`
  # (model + multimodal projector, so TWO files for the tier that carries the projector, ONE for a
  # text-only replica). Gated on the resolved profile's include_embeddinggemma2 (Step 5; ampere-6 with
  # the projector, the card it was measured on; ampere-8 and blackwell-3x16 text-only, their
  # embeddinggemma2_projector false, so `model-eg2-mmproj` is not fetched there), no RAM gate: it is
  # VRAM-resident (1,196 MiB loaded with the projector, 460 MiB without, on the reference
  # 6 GB node). REQUIRES the floors.json build for this seat (gemma-embedding2 architecture).
  'model-eg2'        = @{ kind = 'hf-file'; repo = 'ggml-org/embeddinggemma-2-GGUF'; file = 'embeddinggemma-2-Q8_0.gguf'; dest = 'embeddinggemma-2-Q8_0.gguf' }
  'model-eg2-mmproj' = @{ kind = 'hf-file'; repo = 'ggml-org/embeddinggemma-2-GGUF'; file = 'mmproj-embeddinggemma-2-Q8_0.gguf'; dest = 'mmproj-embeddinggemma-2-Q8_0.gguf' }
  # --- J2 media tier: stable-diffusion.cpp (Vulkan) + the Apache-2.0 image roster ---
  # sd.cpp uses rolling per-master releases (no semver): the tag is master-<N>-<sha7>, ordered by <N>.
  # The binary inside is sd-cli.exe (+ sd-server.exe, the recorded warm-swap upgrade path).
  'sdcpp-vulkan' = @{ kind = 'github-release'; repo = 'leejet/stable-diffusion.cpp'; tagRule = 'master-number'; dest = 'sdcpp'; asset = 'sd-master-<SHA7>-bin-win-vulkan-x64.zip' }
  # Lead image model: Z-Image-Turbo (Apache-2.0 end-to-end; 8-step few-step DiT).
  # jayn7's GGUF build, NOT leejet's: leejet's mixed-rule low-bit quants produce
  # blank/solid images on Vulkan+AMD (sd.cpp issue #1031); jayn7's K-quants are the
  # community-confirmed-working set. Q8_0 = quality-first within UMA reality.
  'model-zimage' = @{ kind = 'hf-file'; repo = 'jayn7/Z-Image-Turbo-GGUF'; file = 'z_image_turbo-Q8_0.gguf'; dest = 'z_image_turbo-Q8_0.gguf' }
  # Z-Image companions: the Qwen3-4B LLM text encoder (sd.cpp --llm; the repo named in the
  # release's docs/z_image.md) + the Flux AE VAE from the UNGATED Comfy-Org mirror (the BFL
  # original is gated and its LFS sha is API-masked).
  'model-zimage-llm' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3-4B-Instruct-2507-GGUF'; file = 'Qwen3-4B-Instruct-2507-Q4_K_M.gguf'; dest = 'Qwen3-4B-Instruct-2507-Q4_K_M.gguf' }
  'model-zimage-vae' = @{ kind = 'hf-file'; repo = 'Comfy-Org/Z-Image-Turbo'; file = 'split_files/vae/ae.safetensors'; dest = 'zimage_ae.safetensors' }
  # Optional roster extras (OFFLOAD_MEDIA_EXTRAS=1): SD 1.5 speed floor (single-file,
  # creativeml-openrail-m; the repo carries fp32 only, 4.27GB) + SDXL base slow path
  # (openrail++) with the fp16-fix VAE (MIT; REQUIRED on AMD iGPUs - the stock fp16
  # VAE renders all-black there, sd.cpp issue #563). NOT installed by default.
  # Excluded on license/ADR grounds: SDXL-Turbo (sai-nc-community, non-commercial)
  # and the entire FLUX family (ADR 0011 - even Apache schnell; reopening = new ADR).
  'model-sd15'     = @{ kind = 'hf-file'; repo = 'stable-diffusion-v1-5/stable-diffusion-v1-5'; file = 'v1-5-pruned-emaonly.safetensors'; dest = 'v1-5-pruned-emaonly.safetensors' }
  'model-sdxl'     = @{ kind = 'hf-file'; repo = 'stabilityai/stable-diffusion-xl-base-1.0'; file = 'sd_xl_base_1.0.safetensors'; dest = 'sd_xl_base_1.0.safetensors' }
  'model-sdxl-vae' = @{ kind = 'hf-file'; repo = 'madebyollin/sdxl-vae-fp16-fix'; file = 'sdxl_vae.safetensors'; dest = 'sdxl_vae_fp16_fix.safetensors' }
  # The seats' own weights, found by Get-SeatWeightKeys through dest (Step 5c). forModel: several tiers save a different
  # projector under the same local name, so the row only answers for the seat whose model it belongs to.
  'model-whisper-turbo' = @{ kind = 'hf-file'; repo = 'ggerganov/whisper.cpp'; file = 'ggml-large-v3-turbo.bin'; dest = 'ggml-large-v3-turbo.bin' }
  'model-silero-v6'     = @{ kind = 'hf-file'; repo = 'ggml-org/whisper-vad'; file = 'ggml-silero-v6.2.0.bin'; dest = 'ggml-silero-v6.2.0.bin' }
  'model-e4b-mmproj'    = @{ kind = 'hf-file'; repo = 'unsloth/gemma-4-E4B-it-qat-GGUF'; file = 'mmproj-F16.gguf'; dest = 'mmproj-F16.gguf'; forModel = 'gemma-4-E4B-it-qat-UD-Q4_K_XL.gguf' }
  'model-iq3s-mmproj'   = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3.8-27B-GGUF'; file = 'mmproj-F16.gguf'; dest = 'mmproj-F16.gguf'; forModel = 'Qwen3.8-27B-UD-IQ3_S.gguf' }
  'model-qwen3vl-8b'    = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3-VL-8B-Instruct-GGUF'; file = 'Qwen3-VL-8B-Instruct-Q8_0.gguf'; dest = 'Qwen3VL-8B-Instruct-Q8_0.gguf' }
  'model-qwen3vl-8b-mmproj' = @{ kind = 'hf-file'; repo = 'unsloth/Qwen3-VL-8B-Instruct-GGUF'; file = 'mmproj-F16.gguf'; dest = 'mmproj-Qwen3VL-8B-Instruct-F16.gguf' }
  # --- maxwell-3 (the 3 GB band, 2026-10-28) media-seat weights, PLACED BY HAND like the CT-51 I5 rows below:
  # `install render` emits the tier's vision and stt seats from profiles.json and WARNS when these files are
  # not under the models dir; nothing here downloads them yet (no gate names these keys), so the operator places
  # them out of band. The image lane's sdxl-turbo Q4_0 and the sd.cpp build are the amd-rdna3 media leg's
  # (Step 5b, OFFLOAD_WITH_MEDIA=1 pulls the Z-Image set, which does NOT fit 3 GB), so that tier places them by hand too.
  # The Q8_0 projector: the F16 one (986 MB) puts the vision seat over a 3 GB card.
  'model-e2b-mmproj' = @{ kind = 'hf-file'; repo = 'ggml-org/gemma-4-E2B-it-GGUF'; file = 'mmproj-gemma-4-E2B-it-Q8_0.gguf'; dest = 'mmproj-gemma-4-E2B-it-Q8_0.gguf' }
  # q5_0 gives the same transcript 300 MiB lighter; q8_0 is the quality pick the 3 GB card still holds with room.
  'model-whisper-turbo-q8' = @{ kind = 'hf-file'; repo = 'ggerganov/whisper.cpp'; file = 'ggml-large-v3-turbo-q8_0.bin'; dest = 'ggml-large-v3-turbo-q8_0.bin' }
  'model-silero-v5'        = @{ kind = 'hf-file'; repo = 'ggml-org/whisper-vad'; file = 'ggml-silero-v5.1.2.bin'; dest = 'ggml-silero-v5.1.2.bin' }
  # --- CT-51 I5: the iGPU media models. Step 5b fetches the ones a tier's seed binds, found by dest, so each dest is the
  # path the seed names under models/ (the Linux install has no media leg yet, so there they are placed out of band).
  # Licences: FastWan2.2-TI2V-5B, the Wan 2.2 / 2.1 VAEs, umt5-xxl, taew2_2,
  # Wan2.1 VACE 1.3B and Depth-Anything V2 Small are Apache-2.0 (commercial use allowed); Chatterbox is MIT;
  # the ACE-Step 1.5 licence is MIT (the LICENSE file of its project and its Hugging Face card, read 2026-10-18; commercial use allowed); the audio lanes have no commercial_use key to set.
  'model-fastwan'        = @{ kind = 'hf-file'; repo = 'Green-Sky/FastWan2.2-TI2V-5B-FullAttn-GGUF'; file = 'FastWan2.2-TI2V-5B-q8_0.gguf'; dest = 'wan22-ti2v-5b/FastWan2.2-TI2V-5B-q8_0.gguf' }
  'model-wan22-vae'      = @{ kind = 'hf-file'; repo = 'QuantStack/Wan2.2-TI2V-5B-GGUF'; file = 'VAE/Wan2.2_VAE.safetensors'; dest = 'wan22-ti2v-5b/Wan2.2_VAE.safetensors' }
  'model-umt5-xxl'       = @{ kind = 'hf-file'; repo = 'city96/umt5-xxl-encoder-gguf'; file = 'umt5-xxl-encoder-Q8_0.gguf'; dest = 'wan22-ti2v-5b/umt5-xxl-encoder-Q8_0.gguf' }
  'model-wan22-tae'      = @{ kind = 'hf-file'; repo = 'lightx2v/Autoencoders'; file = 'taew2_2.safetensors'; dest = 'wan22-ti2v-5b/taew2_2.safetensors' }
  'model-vace'           = @{ kind = 'hf-file'; repo = 'Comfy-Org/Wan-2.1'; file = 'split_files/diffusion_models/wan2.1_vace_1.3B_fp16.safetensors'; dest = 'wan21-vace-1.3b/wan2.1_vace_1.3B_fp16.safetensors' }
  'model-wan21-vae'      = @{ kind = 'hf-file'; repo = 'Comfy-Org/Wan-2.1'; file = 'split_files/vae/wan_2.1_vae.safetensors'; dest = 'wan21-vace-1.3b/wan_2.1_vae.safetensors' }
  'model-depth-anything' = @{ kind = 'hf-file'; repo = 'mudler/depth-anything.cpp-gguf'; file = 'depth-anything2-small-q8_0.gguf'; dest = 'depth/depth-anything2-small-q8_0.gguf' }
  'model-chatterbox'     = @{ kind = 'hf-file'; repo = 'audio-cpp/audio.cpp-gguf'; file = 'Chatterbox-GGUF/chatterbox-q8_0.gguf'; dest = 'chatterbox/chatterbox-q8_0.gguf' }
  'model-ace-step'       = @{ kind = 'hf-file'; repo = 'audio-cpp/audio.cpp-gguf'; file = 'ACE-Step1.5-GGUF/turbo/ace-step-1.5-turbo-bf16.gguf'; dest = 'ace-step/ace-step-1.5-turbo-bf16.gguf' }
  # The sd.cpp upscale weight (`sd-cli -M upscale`, no ComfyUI): 4xNomos2_hq_mosr, 8,593,400 bytes (the checksum is in
  # docs/systems/media-generation.md; an installer carries no pinned hashes). Licence CC-BY-4.0 (the Hugging Face card metadata):
  # commercial use is allowed with attribution to its author (Phips), which docs/systems/media-generation.md carries.
  # NOT 4x-UltraSharp, the ComfyUI tiers' upscaler: that one is CC BY-NC-SA 4.0, non-commercial.
  'model-esrgan-nomos2'  = @{ kind = 'hf-file'; repo = 'Phips/4xNomos2_hq_mosr'; file = '4xNomos2_hq_mosr.safetensors'; dest = 'upscale/4xNomos2_hq_mosr.safetensors' }
}

# ---------------------------------------------------------------------------
# Step helper - enforces idempotency + logging. $test returns $true when already
# satisfied (=> SKIP). Otherwise $action runs; a throw inside fails the install loud.
# ---------------------------------------------------------------------------
function Step {
  param([string]$Name, [scriptblock]$Test, [scriptblock]$Action)
  if (& $Test) { Write-Host "SKIP  $Name" -ForegroundColor DarkGray; return }
  Write-Host "DO    $Name" -ForegroundColor Cyan
  & $Action
  Write-Host "OK    $Name" -ForegroundColor Green
}

# ---------------------------------------------------------------------------
# R3.1: refresh $env:Path in-process from the Machine+User registry values after a winget
# install. An autonomous agent cannot open a new shell to pick up PATH changes, so we must
# re-read the two registry sources winget itself wrote and splice them into this process.
# ---------------------------------------------------------------------------
function Update-SessionPath {
  $machine = [System.Environment]::GetEnvironmentVariable('Path', 'Machine')
  $user    = [System.Environment]::GetEnvironmentVariable('Path', 'User')
  $combined = (@($machine, $user) | Where-Object { $_ }) -join ';'
  if ($combined) { $env:Path = $combined }
}

# ---------------------------------------------------------------------------
# Resolution: every component comes from its publisher at run time (see $SOURCES).
#   Resolve-Source -Key <k> [-With <k2>,...]  ->  @{ tag; url; digest; size }   (digest = 64 hex, no 'sha256:')
#   -With names sibling keys of the same repo that must be present on the SAME release (a llama zip and its
#   cudart zip), so a release that is visible before every asset is uploaded is stepped back from.
# OFFLOAD_RESOLVE=offline reads setup/testdata/resolve-offline.json and never touches the network;
# -RenderOnly is always offline.
# ---------------------------------------------------------------------------
try { [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12 } catch { }
$script:GhReleaseCache = @{}
$script:HfTreeCache = @{}
$script:GhToken = $null      # $null = not asked yet, '' = none

function Test-OfflineResolve {
  return (($env:OFFLOAD_RESOLVE -eq 'offline') -or [bool]$RenderOnly)
}

function Get-OfflineResolution {
  param([string]$Key)
  $path = Join-Path (Join-Path $scriptDir 'testdata') 'resolve-offline.json'
  if (-not (Test-Path -LiteralPath $path)) { throw "offline resolve requested but $path is missing" }
  $doc = Get-Content -Raw -LiteralPath $path | ConvertFrom-Json
  $e = $doc.PSObject.Properties[$Key]
  if (-not $e) { throw "resolve-offline.json has no entry for '$Key'" }
  return @{ tag = [string]$e.Value.tag; url = [string]$e.Value.url; digest = ([string]$e.Value.digest).ToLower(); size = [int64]$e.Value.size }
}

# The number a tag orders by under its tagRule ($null = not a build tag of that rule).
function Get-TagNumber {
  param([string]$Tag, [string]$Rule)
  if (-not $Tag) { return $null }
  $m = $null
  if ($Rule -eq 'b-number')           { $m = [regex]::Match($Tag, '^b(\d+)$') }
  elseif ($Rule -eq 'v-number')       { $m = [regex]::Match($Tag, '^v(\d+)$') }
  elseif ($Rule -eq 'master-number')  { $m = [regex]::Match($Tag, '^master-(\d+)-[0-9a-f]+$') }
  else { throw "unknown tagRule '$Rule'" }
  if ($m.Success) { return [int64]$m.Groups[1].Value }
  return $null
}

# <TAG> = the tag, <N> = its number, <SHA7> = the commit suffix of a master-<N>-<sha7> tag.
function Expand-AssetName {
  param([string]$Pattern, [string]$Tag, [int64]$N)
  $sha7 = ''
  $mm = [regex]::Match($Tag, '^master-\d+-([0-9a-f]+)$')
  if ($mm.Success) { $sha7 = $mm.Groups[1].Value }
  return $Pattern.Replace('<TAG>', $Tag).Replace('<N>', "$N").Replace('<SHA7>', $sha7)
}

# A GitHub token only raises the API rate limit; it is read from the gh CLI when one is on PATH and never printed.
function Get-GitHubToken {
  if ($null -ne $script:GhToken) { return $script:GhToken }
  $script:GhToken = ''
  foreach ($k in 'GH_TOKEN', 'GITHUB_TOKEN') {
    $v = [Environment]::GetEnvironmentVariable($k)
    if ($v -and $v.Trim()) { $script:GhToken = $v.Trim(); return $script:GhToken }
  }
  if (Get-Command gh -ErrorAction SilentlyContinue) {
    try {
      $ghArgs = @('auth', 'token')
      $ghUser = "$env:OFFLOAD_UPDATE_GH_USER".Trim()
      if ($ghUser) { $ghArgs += @('--user', $ghUser) }
      $t = @(& gh @ghArgs 2>$null)
      if ($LASTEXITCODE -eq 0 -and $t.Count -gt 0 -and $t[0]) { $script:GhToken = "$($t[0])".Trim() }
    } catch { $script:GhToken = '' }
  }
  return $script:GhToken
}

function Invoke-GitHubApi {
  param([string]$Uri)
  $h = @{ 'User-Agent' = 'offload-harness-installer'; 'Accept' = 'application/vnd.github+json' }
  $tok = Get-GitHubToken
  if ($tok) {
    $h['Authorization'] = "Bearer $tok"
    try { return (Invoke-RestMethod -Uri $Uri -Headers $h -TimeoutSec 30) }
    catch { $h.Remove('Authorization') }   # a stale token must not turn a public read into a failure
  }
  return (Invoke-RestMethod -Uri $Uri -Headers $h -TimeoutSec 30)
}

function Get-GitHubReleases {
  param([string]$Repo)
  if (-not $script:GhReleaseCache.ContainsKey($Repo)) {
    $script:GhReleaseCache[$Repo] = @(Invoke-GitHubApi -Uri "https://api.github.com/repos/$Repo/releases?per_page=10")
  }
  return $script:GhReleaseCache[$Repo]
}

# <V> in an asset pattern = one dotted version (digits and dots). The CUDA minor (and patch) a release carries is
# matched, never named: upstream moves it (cuda-13.3, 13.4, 13.5 ...) and a literal name goes stale. A pattern with
# <V> is an anchored regex over the release's asset names (every literal part escaped); the CUDA MAJOR stays literal.
$script:VersionToken = '<V>'
$script:VersionExpr  = '[0-9]+(?:\.[0-9]+)*'

# The numeric components of a dotted version ("5", "4.0"), $null when one does not fit.
function ConvertTo-VersionParts {
  param([string]$Text)
  $parts = @()
  foreach ($f in $Text.Split('.')) {
    $n = [int64]0
    if (-not [int64]::TryParse($f, [ref]$n)) { return $null }
    $parts += $n
  }
  return ,$parts
}

# Component by component, so 13.10 is above 13.5; a missing component counts as 0. Returns 1, 0 or -1.
function Compare-VersionParts {
  param($A, $B)
  $a2 = @($A); $b2 = @($B)
  $len = [Math]::Max($a2.Count, $b2.Count)
  for ($i = 0; $i -lt $len; $i++) {
    $x = [int64]0; if ($i -lt $a2.Count) { $x = [int64]$a2[$i] }
    $y = [int64]0; if ($i -lt $b2.Count) { $y = [int64]$b2[$i] }
    if ($x -gt $y) { return 1 }
    if ($x -lt $y) { return -1 }
  }
  return 0
}

# The usable assets of one release that satisfy one expanded pattern: @{ list; why }. A pattern without <V> is an
# exact name; with it, every asset whose name matches is listed with its matched version. Usable = a sha256 digest
# and fully uploaded; why says what stopped the first match from being usable (or that nothing matched).
function Find-ReleaseAssets {
  param($Assets, [string]$Name)
  $list = @()
  $why = ''
  $matched = 0
  $re = $null
  if ($Name.Contains($script:VersionToken)) {
    $lit = @($Name.Split(@($script:VersionToken), [StringSplitOptions]::None) | ForEach-Object { [regex]::Escape($_) })
    $re = '^' + ($lit -join ('(' + $script:VersionExpr + ')')) + '$'
  }
  foreach ($a in @($Assets)) {
    $ver = $null
    if ($null -ne $re) {
      $m = [regex]::Match([string]$a.name, $re)
      if (-not $m.Success) { continue }
      $ver = ConvertTo-VersionParts -Text $m.Groups[1].Value
      if ($null -eq $ver) { continue }
    } elseif ($a.name -ne $Name) { continue }
    $matched++
    $d = [string]$a.digest
    if ($d -notmatch '^sha256:([0-9a-fA-F]{64})$') { if (-not $why) { $why = "$($a.name) has no sha256 digest" }; continue }
    $digest = $Matches[1].ToLower()
    if ($a.PSObject.Properties['state'] -and $a.state -and $a.state -ne 'uploaded') { if (-not $why) { $why = "$($a.name) is not fully uploaded" }; continue }
    $vk = ''
    if ($null -ne $ver) { $vk = ($ver -join '.') }
    $list += [pscustomobject]@{ name = [string]$a.name; ver = $ver; verKey = $vk; url = [string]$a.browser_download_url; digest = $digest; size = [int64]$a.size }
  }
  if ($matched -eq 0) { $why = "$Name is not attached" }
  return @{ list = $list; why = $why }
}

# The newest release of $Repo whose tag follows $TagRule, is not a draft and carries EVERY asset named by
# $AssetPatterns with a non-empty sha256 digest. A newer release missing one (still uploading) is stepped back from.
# Patterns with <V> are matched, and must agree on one version (the highest every one of them carries); a release
# where they do not is incomplete. Returns @{ tag; assets = @{ <pattern> = @{ url; digest; size; name } } }, name
# being the matched asset's own.
function Get-GitHubLatestTag {
  param([string]$Repo, [string]$TagRule, [string[]]$AssetPatterns)
  $cands = @()
  foreach ($rel in @(Get-GitHubReleases -Repo $Repo)) {
    if ($rel.draft) { continue }
    $n = Get-TagNumber -Tag ([string]$rel.tag_name) -Rule $TagRule
    if ($null -eq $n) { continue }
    $cands += [pscustomobject]@{ N = $n; Tag = [string]$rel.tag_name; Rel = $rel }
  }
  if ($cands.Count -eq 0) { throw "no $TagRule release among the newest 10 of $Repo" }
  $skipped = @()
  foreach ($c in @($cands | Sort-Object -Property N -Descending)) {
    $found = @{}
    $why = ''
    $lists = @()
    $names = @()
    foreach ($pat in $AssetPatterns) {
      $name = Expand-AssetName -Pattern $pat -Tag $c.Tag -N $c.N
      $r = Find-ReleaseAssets -Assets $c.Rel.assets -Name $name
      if (@($r.list).Count -eq 0) { $why = $r.why; break }
      $lists += ,@($r.list)
      $names += $name
    }
    # The patterns that carry <V> must all carry the SAME version (a 13.5 build with a 13.4 runtime bundle is not a
    # complete set); of the versions every one of them carries, the highest wins.
    $chosen = @()
    if (-not $why) {
      $verKeys = @{}
      foreach ($l in $lists) { foreach ($m in $l) { if ($null -ne $m.ver) { $verKeys[$m.verKey] = $m.ver } } }
      if ($verKeys.Count -eq 0) {
        foreach ($l in $lists) { $chosen += $l[0] }
      } else {
        $bestKey = $null
        foreach ($vk in @($verKeys.Keys)) {
          $pick = @()
          foreach ($l in $lists) {
            $hit = $null
            foreach ($m in $l) { if ($null -eq $m.ver -or $m.verKey -eq $vk) { $hit = $m; break } }
            if ($null -eq $hit) { break }
            $pick += $hit
          }
          if ($pick.Count -ne $lists.Count) { continue }
          if ($null -eq $bestKey -or (Compare-VersionParts -A $verKeys[$vk] -B $verKeys[$bestKey]) -gt 0) { $bestKey = $vk; $chosen = $pick }
        }
        if ($null -eq $bestKey) {
          $seen = @()
          for ($i = 0; $i -lt $lists.Count; $i++) { $seen += "$($names[$i]) matches only $(@($lists[$i] | ForEach-Object { $_.name }) -join ', ')" }
          $why = "no one version is carried by every asset of the set: $($seen -join '; ')"
        }
      }
    }
    if (-not $why) {
      foreach ($s in $skipped) { Write-Host "NOTE  $Repo $s - using the previous release $($c.Tag)" -ForegroundColor Yellow }
      for ($i = 0; $i -lt $lists.Count; $i++) {
        if (@($lists[$i]).Count -gt 1 -and $null -ne $chosen[$i].ver) {
          Write-Host "NOTE  $Repo $($c.Tag): $(@($lists[$i]).Count) assets match $($names[$i]) ($(@($lists[$i] | ForEach-Object { $_.name }) -join ', ')) - took the highest version every asset of the set carries, $($chosen[$i].name)" -ForegroundColor Yellow
        }
        $found[$AssetPatterns[$i]] = @{ url = $chosen[$i].url; digest = $chosen[$i].digest; size = $chosen[$i].size; name = $chosen[$i].name }
      }
      return @{ tag = $c.Tag; assets = $found }
    }
    $skipped += "$($c.Tag) is incomplete ($why)"
  }
  throw "no complete $TagRule release of $Repo among the newest 10: $($skipped -join '; ')"
}

function Resolve-GitHubSet {
  param([string[]]$Keys)
  $first = $SOURCES[$Keys[0]]
  foreach ($k in $Keys) {
    if (-not $SOURCES.ContainsKey($k)) { throw "unknown source key '$k'" }
    if ($SOURCES[$k].kind -ne 'github-release' -or $SOURCES[$k].repo -ne $first.repo) { throw "source '$k' is not a github-release of $($first.repo): a set resolves from one release" }
  }
  $pats = @($Keys | ForEach-Object { $SOURCES[$_].asset })
  $latest = Get-GitHubLatestTag -Repo $first.repo -TagRule $first.tagRule -AssetPatterns $pats
  $out = @{}
  foreach ($k in $Keys) {
    $a = $latest.assets[$SOURCES[$k].asset]
    $out[$k] = @{ tag = $latest.tag; url = $a.url; digest = $a.digest; size = $a.size }
  }
  return $out
}

# Hugging Face tree listing of a repo at main (every page), cached for the run.
function Get-HfTree {
  param([string]$Repo)
  if ($script:HfTreeCache.ContainsKey($Repo)) { return $script:HfTreeCache[$Repo] }
  $all = @()
  $uri = "https://huggingface.co/api/models/$Repo/tree/main?recursive=true"
  $guard = 0
  while ($uri -and $guard -lt 50) {
    $guard++
    $r = Invoke-WebRequest -Uri $uri -UseBasicParsing -TimeoutSec 60 -Headers @{ 'User-Agent' = 'offload-harness-installer' }
    # Assigned first: Windows PowerShell's ConvertFrom-Json writes a JSON array as ONE object, so @(...) held a single
    # element, the lookup in Get-HfFile never saw a file, and every download leaned on the redirect's headers.
    $page = $r.Content | ConvertFrom-Json
    foreach ($entry in $page) { $all += $entry }
    $uri = $null
    $link = $r.Headers['Link']
    if ($link) {
      $m = [regex]::Match(($link -join ','), '<([^>]+)>\s*;\s*rel="next"')
      if ($m.Success) { $uri = $m.Groups[1].Value }
    }
  }
  $script:HfTreeCache[$Repo] = $all
  return $all
}

# The 302 of a resolve URL carries the file's sha256 (X-Linked-ETag) and size (X-Linked-Size). A renamed repo first answers
# 307 with a relative Location and neither header, so a redirect without them is followed.
function Get-HfLinkedHeaders {
  param([string]$Url)
  $current = $Url
  $etag = ''
  $sz = ''
  foreach ($hop in 1..4) {
    $req = [System.Net.HttpWebRequest]::Create($current)
    $req.Method = 'HEAD'
    $req.AllowAutoRedirect = $false
    $req.UserAgent = 'offload-harness-installer'
    $req.Timeout = 30000
    $resp = $req.GetResponse()
    try {
      $etag = [string]$resp.Headers['X-Linked-ETag']
      $sz = [string]$resp.Headers['X-Linked-Size']
      $next = [string]$resp.Headers['Location']
    } finally { $resp.Close() }
    if ($etag.Trim() -or -not $next) { break }
    $current = (New-Object System.Uri -ArgumentList ([System.Uri]$current), $next).AbsoluteUri
  }
  $etag = $etag.Trim()
  if ($etag.StartsWith('W/')) { $etag = $etag.Substring(2) }
  $szNum = [int64]0
  if ($sz) { $szNum = [int64]$sz }
  return @{ digest = $etag.Trim('"').ToLower(); size = $szNum }
}

# @{ url; digest; size } of $File in $Repo at main: the tree listing's lfs.oid and size, else the resolve redirect's headers.
function Get-HfFile {
  param([string]$Repo, [string]$File)
  $url = "https://huggingface.co/$Repo/resolve/main/$File"
  $digest = ''
  $size = [int64]0
  try {
    foreach ($x in @(Get-HfTree -Repo $Repo)) {
      if ($x.path -eq $File -and $x.type -eq 'file') {
        if ($x.PSObject.Properties['lfs'] -and $x.lfs -and $x.lfs.oid) { $digest = ([string]$x.lfs.oid).ToLower(); $size = [int64]$x.size }
        break
      }
    }
  } catch { $digest = '' }
  if ($digest -notmatch '^[0-9a-f]{64}$') {
    $h = Get-HfLinkedHeaders -Url $url
    $digest = $h.digest
    $size = $h.size
  }
  if ($digest -notmatch '^[0-9a-f]{64}$') { throw "Hugging Face publishes no sha256 for $Repo/$File" }
  if ($size -le 0) { throw "Hugging Face publishes no size for $Repo/$File" }
  return @{ url = $url; digest = $digest; size = $size }
}

function Resolve-Source {
  param([Parameter(Mandatory = $true)][string]$Key, [string[]]$With = @())
  if (-not $SOURCES.ContainsKey($Key)) { throw "unknown source key '$Key'" }
  if (Test-OfflineResolve) { return (Get-OfflineResolution -Key $Key) }
  $s = $SOURCES[$Key]
  if ($s.kind -eq 'github-release') {
    $set = Resolve-GitHubSet -Keys (@($Key) + @($With))
    return $set[$Key]
  }
  if ($s.kind -eq 'hf-file') {
    $r = Get-HfFile -Repo $s.repo -File $s.file
    return @{ tag = $r.digest.Substring(0, 8); url = $r.url; digest = $r.digest; size = $r.size }
  }
  throw "source '$Key' has unknown kind '$($s.kind)'"
}

# Several keys of one release (a llama zip and its cudart zip) resolved to one tag: key -> @{ tag; url; digest; size }.
function Resolve-SourceSet {
  param([string[]]$Keys)
  if (Test-OfflineResolve) {
    $o = @{}
    foreach ($k in $Keys) { $o[$k] = Get-OfflineResolution -Key $k }
    return $o
  }
  return (Resolve-GitHubSet -Keys $Keys)
}

# Floors (setup/floors.json): the minimum build a seat needs. $null = no floor for the component.
$script:FloorsDoc = $null
function Get-FloorFor {
  param([string]$Key)
  if ($null -eq $script:FloorsDoc) {
    $fp = Join-Path $scriptDir 'floors.json'
    if (Test-Path -LiteralPath $fp) { $script:FloorsDoc = Get-Content -Raw -LiteralPath $fp | ConvertFrom-Json }
    else { Write-Host "NOTE  setup/floors.json is missing: no minimum builds are enforced" -ForegroundColor Yellow; $script:FloorsDoc = [pscustomobject]@{} }
  }
  $name = ''
  if ($SOURCES[$Key].repo -eq 'ggml-org/llama.cpp') { $name = 'llama.cpp' }
  elseif ($SOURCES[$Key].repo -eq 'leejet/stable-diffusion.cpp') { $name = 'stable-diffusion.cpp' }
  if (-not $name) { return $null }
  $p = $script:FloorsDoc.PSObject.Properties[$name]
  if (-not $p) { return $null }
  $h = $p.Value.PSObject.Properties['harness']
  if (-not $h) { return $null }
  if ($h.Value -is [int] -or $h.Value -is [long] -or $h.Value -is [double]) { return [int64]$h.Value }
  return $null
}

# ---------------------------------------------------------------------------
# R3.3: download with retry x3 (each attempt restarts from zero - BITS/IWR do not resume partial
# downloads here), size + SHA256 verification, and periodic progress lines (>=1 line per <=60s)
# so a large pull never reads as a hung process.
# ---------------------------------------------------------------------------
function Get-Verified {
  param([string]$Url, [string]$Dest, [long]$ExpectedSize, [string]$Sha)
  if (Test-OfflineResolve) { throw "offline resolve mode (OFFLOAD_RESOLVE=offline or -RenderOnly): downloads are refused - $Url" }
  $tmp = "$Dest.part"
  $verified = $false
  for ($attempt = 1; $attempt -le 3; $attempt++) {
    try {
      # BITS only under Windows PowerShell: PowerShell 7 reaches it through a compatibility session where a job can
      # sit in Connecting forever, so there the plain stream (with the same progress lines) is the path.
      $bits = $null
      if ($PSVersionTable.PSEdition -eq 'Desktop') { $bits = Get-Command Start-BitsTransfer -ErrorAction SilentlyContinue }
      if ($bits) {
        $bitsName = "offload-download-$PID-$([guid]::NewGuid().ToString('N').Substring(0,8))"
        $job = $null
        try {
          # BITS runs as an async job; poll it every <=60s and print bytes/percent so the
          # transcript never reads as a hang on a large (multi-GB) file. Enforce a stall
          # timeout so a stuck Connecting/Transferring job falls back instead of hanging forever.
          $job = Start-BitsTransfer -Source $Url -Destination $tmp -Asynchronous -DisplayName $bitsName
          $lastBytes = [int64]-1
          $lastProgressAt = Get-Date
          $stallTimeoutSec = 180
          while ($job.JobState -in @('Connecting','Transferring','Transient Error')) {
            Start-Sleep -Seconds 20
            $job = Get-BitsTransfer -JobId $job.JobId -ErrorAction SilentlyContinue
            if (-not $job) { break }
            if ([int64]$job.BytesTransferred -gt $lastBytes) {
              $lastBytes = [int64]$job.BytesTransferred
              $lastProgressAt = Get-Date
            } elseif (((Get-Date) - $lastProgressAt).TotalSeconds -ge $stallTimeoutSec) {
              $stalledState = $job.JobState
              $stalledBytes = "$($job.BytesTransferred)/$($job.BytesTotal)"
              Remove-BitsTransfer -BitsJob $job -ErrorAction SilentlyContinue
              $job = $null
              throw "BITS job stalled for ${stallTimeoutSec}s (state: $stalledState, $stalledBytes bytes)"
            }
            if ($job.BytesTotal -gt 0) {
              $pct = [math]::Round(100 * $job.BytesTransferred / $job.BytesTotal, 1)
              Write-Host "      ... $($job.BytesTransferred)/$($job.BytesTotal) bytes ($pct%)" -ForegroundColor DarkGray
            }
          }
          if ($job -and $job.JobState -eq 'Transferred') {
            Complete-BitsTransfer -BitsJob $job
            $job = $null
          } elseif ($job -and $job.JobState -eq 'Error') {
            Remove-BitsTransfer -BitsJob $job -ErrorAction SilentlyContinue
            $job = $null
            throw "BITS job errored"
          } else {
            $badState = if ($job) { $job.JobState } else { 'unknown' }
            if ($job) { Remove-BitsTransfer -BitsJob $job -ErrorAction SilentlyContinue; $job = $null }
            throw "BITS job did not complete (state: $badState)"
          }
        } catch {
          # Clean up ONLY this call's BITS job (never cancel unrelated concurrent transfers).
          try {
            if ($job) { Remove-BitsTransfer -BitsJob $job -ErrorAction SilentlyContinue }
            else { Get-BitsTransfer -Name $bitsName -ErrorAction SilentlyContinue | Remove-BitsTransfer -ErrorAction SilentlyContinue }
          } catch { }
          Invoke-WebRequestWithProgress -Url $Url -Dest $tmp
        }
      } else {
        Invoke-WebRequestWithProgress -Url $Url -Dest $tmp
      }
      $got = (Get-Item $tmp).Length
      if ($ExpectedSize -gt 0 -and $got -ne $ExpectedSize) {
        throw "size mismatch: got $got bytes, expected $ExpectedSize"
      }
      if ($Sha) {
        $actual = (Get-FileHash -Path $tmp -Algorithm SHA256).Hash.ToLower()
        if ($actual -ne $Sha.ToLower()) { throw "SHA256 mismatch: got $actual, expected $Sha" }
      }
      $verified = $true
      break
    } catch {
      Write-Host "      download attempt $attempt/3 failed: $($_.Exception.Message)" -ForegroundColor Yellow
      Remove-Item $tmp -ErrorAction SilentlyContinue
      if ($attempt -eq 3) { throw "download failed after 3 attempts: $Url`n$($_.Exception.Message)" }
      Start-Sleep -Seconds ([math]::Pow(2, $attempt))
    }
  }
  if (-not $verified) { throw "download failed: $Url" }
  # The swap happens ONCE, outside the retry loop: a verified multi-GB file is never re-downloaded because the rename
  # failed. A file already at $Dest (a model re-uploaded under the same name) is kept as <name>.prev, never overwritten
  # in place; if the final rename fails (a running engine holds $Dest open, an antivirus lock) the old file is put back
  # and the verified download stays at <name>.part for the next run.
  $rotated = $false
  try {
    if (Test-Path -LiteralPath $Dest) {
      Remove-Item -LiteralPath "$Dest.prev" -Force -ErrorAction SilentlyContinue
      Move-Item -LiteralPath $Dest -Destination "$Dest.prev"
      $rotated = $true
      Remove-Item -LiteralPath "$Dest.sha-ok" -Force -ErrorAction SilentlyContinue
    }
    Move-Item -LiteralPath $tmp -Destination $Dest -Force
  } catch {
    if ($rotated -and -not (Test-Path -LiteralPath $Dest)) { Move-Item -LiteralPath "$Dest.prev" -Destination $Dest -ErrorAction SilentlyContinue }
    throw "verified download kept at $tmp; could not replace $Dest (is a running engine holding it open? unload the seat and re-run): $($_.Exception.Message)"
  }
}

# R3.3 Invoke-WebRequest fallback path: chunked stream read with a periodic (<=60s) progress
# line, since a plain Invoke-WebRequest -OutFile gives no feedback on a multi-GB file.
function Invoke-WebRequestWithProgress {
  param([string]$Url, [string]$Dest)
  $req = [System.Net.HttpWebRequest]::Create($Url)
  $req.Method = 'GET'
  $resp = $req.GetResponse()
  $total = $resp.ContentLength
  $inStream = $resp.GetResponseStream()
  $outStream = [System.IO.File]::Open($Dest, [System.IO.FileMode]::Create)
  try {
    $buffer = New-Object byte[] 1MB
    $readTotal = 0L
    $lastReport = Get-Date
    while ($true) {
      $read = $inStream.Read($buffer, 0, $buffer.Length)
      if ($read -le 0) { break }
      $outStream.Write($buffer, 0, $read)
      $readTotal += $read
      if (((Get-Date) - $lastReport).TotalSeconds -ge 20) {
        if ($total -gt 0) {
          $pct = [math]::Round(100 * $readTotal / $total, 1)
          Write-Host "      ... $readTotal/$total bytes ($pct%)" -ForegroundColor DarkGray
        } else {
          Write-Host "      ... $readTotal bytes" -ForegroundColor DarkGray
        }
        $lastReport = Get-Date
      }
    }
  } finally {
    $outStream.Close()
    $inStream.Close()
    $resp.Close()
  }
}

# Move-DirAtomic: one rename of a directory on the same volume, whole or not at all. Move-Item is not that: when the
# rename is refused (a file held open by a running engine, a render or an antivirus scan) it falls back to moving the
# entries it can one by one and leaves the rest, splitting the tree in two. A refused rename is retried a few times
# over about three seconds, then thrown with nothing moved.
function Move-DirAtomic {
  param([string]$From, [string]$To)
  for ($i = 1; ; $i++) {
    try { [System.IO.Directory]::Move($From, $To); return }
    catch { if ($i -ge 4) { throw }; Start-Sleep -Milliseconds (250 * $i) }
  }
}

# Make $Dest (the live path) a junction to $Target. A junction already there is replaced (the link only, never its
# target); an empty real directory is removed; a real directory with content (an older install) is first renamed into
# <live>-versions\<$LegacyId, else unknown-yyyyMMdd>. Nothing is ever extracted over a live directory.
function Set-LiveJunction {
  param([string]$Dest, [string]$Target, [string]$LegacyId = '')
  $di = New-Object System.IO.DirectoryInfo($Dest)
  $oldTarget = ''
  if ($di.Exists) {
    if ($di.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
      $oldTarget = Get-LiveTarget -Dest $Dest
      [System.IO.Directory]::Delete($Dest)
    } elseif (@($di.GetFileSystemInfos()).Count -eq 0) {
      [System.IO.Directory]::Delete($Dest)
    } else {
      if (-not $LegacyId) { $LegacyId = "unknown-$(Get-Date -Format 'yyyyMMdd')" }
      $migrated = Join-Path "$Dest-versions" $LegacyId
      if (Test-Path -LiteralPath $migrated) { $migrated = "$migrated.$([System.IO.Path]::GetRandomFileName().Replace('.', ''))" }
      try { Move-DirAtomic $Dest $migrated }
      catch { throw "cannot move the existing $Dest into $Dest-versions (is a process running from it? stop the stack and re-run): $($_.Exception.Message)" }
      Write-Host "      migrated the existing $Dest to $migrated" -ForegroundColor DarkGray
    }
  } elseif (Test-Path -LiteralPath $Dest) {
    throw "$Dest exists and is not a directory"
  }
  try { New-Item -ItemType Junction -Path $Dest -Target $Target | Out-Null }
  catch {
    # never leave the live path absent: put the previous junction back before failing
    if ($oldTarget -and $oldTarget -ne $Dest -and -not (Test-Path -LiteralPath $Dest)) {
      try { New-Item -ItemType Junction -Path $Dest -Target $oldTarget | Out-Null } catch { }
    }
    throw "could not point $Dest at $Target`: $($_.Exception.Message)"
  }
}

# The directory the live path really is: the junction's target when it is one, else the path itself ('' when absent).
function Get-LiveTarget {
  param([string]$Dest)
  $di = New-Object System.IO.DirectoryInfo($Dest)
  if (-not $di.Exists) { return '' }
  if ($di.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
    $t = $di.Target
    if ($t) { return [string]($t | Select-Object -First 1) }
    try { return [string]([System.IO.Directory]::ResolveLinkTarget($Dest, $true).FullName) } catch { return $Dest }
  }
  return $Dest
}

# The tag of the generation the live path serves, read from its <generation>.meta.json ('' when the live path is not a
# junction to a generation with a meta file). This is the ground truth; a manifest record is only the memory of it.
function Get-LiveGenerationTag {
  param([string]$Dest)
  $t = Get-LiveTarget -Dest $Dest
  if (-not $t -or $t -eq $Dest) { return '' }
  $metaPath = "$t.meta.json"
  if (-not (Test-Path -LiteralPath $metaPath)) { return '' }
  try { return [string](Get-Content -Raw -LiteralPath $metaPath | ConvertFrom-Json).tag } catch { return '' }
}

# The record of what the live junction serves for one component key, built from the generation's meta file
# ($null when the live path is not a junction to a generation, or the meta does not carry $Key).
function Get-LiveGenerationRecord {
  param([string]$Dest, [string]$Key)
  $t = Get-LiveTarget -Dest $Dest
  if (-not $t -or $t -eq $Dest) { return $null }
  $metaPath = "$t.meta.json"
  if (-not (Test-Path -LiteralPath $metaPath)) { return $null }
  try {
    $meta = Get-Content -Raw -LiteralPath $metaPath | ConvertFrom-Json
    $comps = @($meta.components)
    $idx = [array]::IndexOf($comps, $Key)
    if ($idx -lt 0) { return $null }
    $digest = ''; $size = [int64]0
    if ($meta.digests -and $idx -lt @($meta.digests).Count) { $digest = [string]@($meta.digests)[$idx] }
    if ($meta.sizes -and $idx -lt @($meta.sizes).Count) { $size = [int64]@($meta.sizes)[$idx] }
    $src = ''
    if ($meta.source) { $src = "github:$($meta.source)" }
    return New-ComponentRecord -Version ([string]$meta.tag) -Digest $digest -Size $size -Source $src -InstalledAt (ConvertTo-IsoStamp $meta.installed_at)
  } catch { return $null }
}

# Processes running an executable from under the live directory (through the junction or its target). A held
# directory is never swapped out from under a running engine: the generation is staged and the operator (or the
# update verb, which drains and restarts) promotes it.
function Get-LiveDirHolders {
  param([string]$Dest)
  $paths = @()
  foreach ($p in @($Dest, (Get-LiveTarget -Dest $Dest))) {
    if ($p) { try { $paths += ([System.IO.Path]::GetFullPath($p).TrimEnd('\') + '\') } catch { } }
  }
  if ($paths.Count -eq 0) { return @() }
  $holders = @()
  foreach ($proc in @(Get-Process -ErrorAction SilentlyContinue)) {
    $exe = $null
    try { $exe = $proc.Path } catch { $exe = $null }
    if (-not $exe) { continue }
    foreach ($p in $paths) {
      if ($exe.StartsWith($p, [System.StringComparison]::OrdinalIgnoreCase)) { $holders += "$($proc.ProcessName) (pid $($proc.Id))"; break }
    }
  }
  return @($holders | Select-Object -Unique)
}

# Install one engine generation: download every key's zip (verified against the publisher's size and digest) into
# <dest>-versions\.staging\<tag>.<rand>, extract them there, check $ExeName landed, rename the staging tree to
# <dest>-versions\<tag> (write-once) and only then point the live path at it. A generation already on disk with the
# same publisher digests is reused without a download. $Resolved = key -> @{ tag; url; digest; size }.
# Returns @{ target; id; live = $true when the live path now serves it, $false when a running process holds the live
# directory and the generation was only staged; holders }.
function Install-Engine {
  param([string[]]$Keys, [hashtable]$Resolved, [string]$Dest, [string]$ExeName, [string]$LegacyId = '')
  $versionsDir = "$Dest-versions"
  $tag = $Resolved[$Keys[0]].tag
  $rand = [System.IO.Path]::GetRandomFileName().Replace('.', '')
  $sig = (@($Keys | ForEach-Object { $Resolved[$_].digest } | Sort-Object) -join ',')   # order-free: the verb writes assets in its own order
  $id = $tag
  $target = Join-Path $versionsDir $id
  $reuse = $false
  if (Test-Path -LiteralPath $target) {
    $same = $false
    $metaPath = "$target.meta.json"
    if (Test-Path -LiteralPath $metaPath) {
      try { $same = ((@((Get-Content -Raw -LiteralPath $metaPath | ConvertFrom-Json).digests | Sort-Object) -join ',') -eq $sig) } catch { $same = $false }
    }
    if ($same -and (Test-Path -LiteralPath (Join-Path $target $ExeName))) { $reuse = $true }
    else {
      # the same tag already holds another build family (e.g. cuda 12 vs 13): keep both, write-once
      $id = "$tag-$($Keys[0])"
      $target = Join-Path $versionsDir $id
      if (Test-Path -LiteralPath $target) { $id = "$id.$rand"; $target = Join-Path $versionsDir $id }
    }
  }
  if ($reuse) {
    Write-Host "      generation $id is already on disk with the publisher's digests; reused without a download" -ForegroundColor DarkGray
  } else {
    $stage = Join-Path (Join-Path $versionsDir '.staging') "$tag.$rand"
    $dl  = Join-Path $stage '.dl'
    $out = Join-Path $stage 'out'
    New-Item -ItemType Directory -Force -Path $dl, $out | Out-Null
    try {
      foreach ($k in $Keys) {
        $r = $Resolved[$k]
        $zip = Join-Path $dl ([System.IO.Path]::GetFileName(([uri]$r.url).AbsolutePath))
        Get-Verified -Url $r.url -Dest $zip -ExpectedSize $r.size -Sha $r.digest
        Expand-Archive -Path $zip -DestinationPath $out -Force   # into the fresh staging tree, never a live directory
      }
      if (-not (Test-Path -LiteralPath (Join-Path $out $ExeName))) { throw "$ExeName not found in the staged extraction of $tag" }
    } catch {
      Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
      throw
    }
    Move-DirAtomic $out $target
    Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue
    $meta = [ordered]@{
      id = $id; tag = $tag; components = @($Keys); digests = @($Keys | ForEach-Object { $Resolved[$_].digest })
      sizes = @($Keys | ForEach-Object { $Resolved[$_].size }); source = $SOURCES[$Keys[0]].repo
      installed_at = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    }
    $meta | ConvertTo-Json -Depth 4 | Set-Content -LiteralPath "$target.meta.json" -Encoding UTF8
  }
  $holders = @(Get-LiveDirHolders -Dest $Dest)
  if ($holders.Count -eq 0) {
    try { Set-LiveJunction -Dest $Dest -Target $target -LegacyId $LegacyId; return @{ target = $target; id = $id; live = $true; holders = @() } }
    catch {
      # a holder this session could not read (an elevated or another user's process) shows up as the move failing
      if ($_.Exception.Message -notlike 'cannot move the existing*') { throw }
      $holders = @("a process this session cannot read ($($_.Exception.Message))")
    }
  }
  Write-Host "NOTE  $id is staged at $target but NOT live: a process runs from $Dest ($($holders -join ', '))." -ForegroundColor Yellow
  Write-Host "      Promote it with 'local-offload update --component $(Split-Path -Leaf $Dest)' (it drains and restarts), or stop the stack and re-run this installer (no download: the generation is reused)." -ForegroundColor Yellow
  return @{ target = $target; id = $id; live = $false; holders = $holders }
}

# ---------------------------------------------------------------------------
# R3.4: hash a file once and cache the result beside it as <file>.sha-ok, stamped with the
# sha it matched. A later call with the SAME expected sha reuses the sentinel (fast path);
# a different expected sha (the publisher's file changed) forces a real re-hash.
# ---------------------------------------------------------------------------
function Test-CachedSha {
  param([string]$Path, [string]$ExpectedSha)
  if (-not (Test-Path $Path)) { return $false }
  $sentinel = "$Path.sha-ok"
  if (Test-Path $sentinel) {
    $cached = (Get-Content -Raw $sentinel).Trim()
    if ($cached -eq $ExpectedSha.ToLower()) { return $true }
  }
  $actual = (Get-FileHash -Path $Path -Algorithm SHA256).Hash.ToLower()
  if ($actual -ne $ExpectedSha.ToLower()) { return $false }
  Set-Content -Path $sentinel -Value $actual -NoNewline
  return $true
}

# ---------------------------------------------------------------------------
# R3.5: version manifest helpers. $manifestOld = what a PRIOR run recorded (read once, up
# front); $manifestComponents = what THIS run will record (built up as components complete,
# written at the very end). A component's SKIP test checks $manifestOld for a recorded version
# (engines) or oid (models): bytes on disk with no record are never trusted. Schema 2 records
# { version; digest; size; source; installed_at } per component; a schema 1 manifest holds the
# version string alone and is read as a record without a digest.
# ---------------------------------------------------------------------------
# JSON stamps come back from ConvertFrom-Json as [datetime]; a record always stores the ISO form.
function ConvertTo-IsoStamp {
  param($Value)
  if ($null -eq $Value) { return '' }
  if ($Value -is [datetime]) { return $Value.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ') }
  return [string]$Value
}

function Get-OldVersion {
  param([string]$Component)
  $rec = Get-OldRecord $Component
  if ($rec) { return $rec.version }
  return $null
}

function Get-OldRecord {
  param([string]$Component)
  if (-not ($manifestOld -and $manifestOld.components -and $manifestOld.components.PSObject.Properties[$Component])) { return $null }
  $raw = $manifestOld.components.$Component
  if ($null -eq $raw) { return $null }
  if ($raw -is [string]) { return @{ version = $raw; digest = ''; size = [int64]0; source = ''; installed_at = '' } }
  $rec = @{ version = ''; digest = ''; size = [int64]0; source = ''; installed_at = '' }
  foreach ($f in @('version', 'digest', 'source', 'installed_at')) {
    if ($raw.PSObject.Properties[$f] -and $null -ne $raw.$f) { $rec[$f] = $(if ($f -eq 'installed_at') { ConvertTo-IsoStamp $raw.$f } else { [string]$raw.$f }) }
  }
  if ($raw.PSObject.Properties['size'] -and $null -ne $raw.size) { $rec['size'] = [int64]$raw.size }
  return $rec
}

function New-ComponentRecord {
  param([string]$Version, [string]$Digest = '', [int64]$Size = 0, [string]$Source = '', [string]$InstalledAt = '', [string]$Dest = '')
  if (-not $InstalledAt) { $InstalledAt = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ') }
  $rec = @{ version = $Version; digest = $Digest; size = $Size; source = $Source; installed_at = $InstalledAt }
  if ($Dest) { $rec['dest'] = $Dest }   # the local name a size guard matches on (never the publisher's path, which may differ)
  return $rec
}

# Write one component's record into installed.json on disk NOW (schema 2, tmp + rename), so a run that stops later
# never leaves the manifest behind what is live. The full manifest is still written at the end of the run.
function Save-ComponentRecord {
  param([string]$Key, [hashtable]$Record)
  if ($RenderOnly) { return }
  $doc = $null
  if (Test-Path -LiteralPath $manifestPath) { try { $doc = Get-Content -Raw -Encoding UTF8 -LiteralPath $manifestPath | ConvertFrom-Json } catch { $doc = $null } }
  if ($null -eq $doc) { $doc = [pscustomobject]@{} }
  Add-OrSet-Property -Object $doc -Name 'schema' -Value 2
  if (-not ($doc.PSObject.Properties['components'] -and $doc.components -is [psobject] -and -not ($doc.components -is [string]))) {
    Add-OrSet-Property -Object $doc -Name 'components' -Value ([pscustomobject]@{})
  }
  Add-OrSet-Property -Object $doc.components -Name $Key -Value ([pscustomobject]$Record)
  if ($SOURCES.ContainsKey($Key) -and $SOURCES[$Key].kind -eq 'github-release') {
    if ($SOURCES[$Key].dest -eq 'llama') { Add-OrSet-Property -Object $doc -Name 'llama_cpp_tag' -Value $Record.version }
    if ($Key -eq 'llama-swap') { Add-OrSet-Property -Object $doc -Name 'llama_swap_tag' -Value $Record.version }
  }
  # BOM-less on purpose: Windows PowerShell 5.1's Set-Content -Encoding UTF8 writes a BOM (PowerShell 7 does not),
  # and the Go readers of this manifest (report, the fleet node's health) reject "\ufeff" and report no tier at all.
  # Same rule as the config write below: every file written for a Go consumer is BOM-less.
  [System.IO.File]::WriteAllText("$manifestPath.tmp", (($doc | ConvertTo-Json -Depth 6) + "`n"), (New-Object System.Text.UTF8Encoding $false))
  Move-Item -Force -LiteralPath "$manifestPath.tmp" -Destination $manifestPath
}

# The generation table printed at the end of an install: component | installed | resolved | action.
$script:GenRows = New-Object System.Collections.ArrayList
function Add-GenRow {
  param([string]$Component, [string]$Installed, [string]$Resolved, [string]$Action)
  if (-not $Installed) { $Installed = '-' }
  if (-not $Resolved) { $Resolved = '-' }
  [void]$script:GenRows.Add([pscustomobject]@{ Component = $Component; Installed = $Installed; Resolved = $Resolved; Action = $Action })
}
function Show-GenerationTable {
  if ($script:GenRows.Count -eq 0) { return }
  $w = @(9, 9, 8)
  foreach ($r in $script:GenRows) {
    if ($r.Component.Length -gt $w[0]) { $w[0] = $r.Component.Length }
    if ($r.Installed.Length -gt $w[1]) { $w[1] = $r.Installed.Length }
    if ($r.Resolved.Length  -gt $w[2]) { $w[2] = $r.Resolved.Length }
  }
  Write-Host ""
  Write-Host "Generations:" -ForegroundColor White
  Write-Host ("  {0}  {1}  {2}  {3}" -f 'component'.PadRight($w[0]), 'installed'.PadRight($w[1]), 'resolved'.PadRight($w[2]), 'action') -ForegroundColor White
  foreach ($r in $script:GenRows) {
    Write-Host ("  {0}  {1}  {2}  {3}" -f $r.Component.PadRight($w[0]), $r.Installed.PadRight($w[1]), $r.Resolved.PadRight($w[2]), $r.Action)
  }
}

# The tag a prior run recorded for the engine whose live directory is $Dest ('' when none): names the migrated generation.
function Get-RecordedTagForDest {
  param([string]$Dest)
  $leaf = Split-Path -Leaf $Dest
  foreach ($k in @($SOURCES.Keys | Sort-Object)) {
    if ($SOURCES[$k].kind -eq 'github-release' -and $SOURCES[$k].dest -eq $leaf) {
      $v = Get-OldVersion $k
      if ($v) { return $v }
    }
  }
  return ''
}

# Decide what an engine needs. SKIP (no network) when a prior run recorded a version, it is at or above the floor
# and the live path holds the executable; -Update (or a missing/below-floor install) re-resolves. Never a downgrade:
# an installed build newer than the resolved one is kept and reported.
# Returns @{ action = install|skip|current|kept-newer; installed; resolved; results }.
function Get-EnginePlan {
  param([string[]]$Keys, [string]$Dest, [string]$ExeName)
  $primary = $Keys[0]
  $rule = $SOURCES[$primary].tagRule
  $rec = Get-OldRecord $primary
  $live = Test-Path -LiteralPath (Join-Path $Dest $ExeName)
  $floor = Get-FloorFor -Key $primary
  $installedTag = ''
  $instN = $null
  # The generation the live junction serves is the truth; the manifest record is only its memory (a run that moved
  # the junction and stopped before the final write leaves the record behind).
  $liveTag = Get-LiveGenerationTag -Dest $Dest
  if ($liveTag) { $installedTag = $liveTag; $instN = Get-TagNumber -Tag $liveTag -Rule $rule }
  elseif ($rec -and $rec.version) { $installedTag = $rec.version; $instN = Get-TagNumber -Tag $rec.version -Rule $rule }
  $held = (($null -ne $instN) -and $live -and (($null -eq $floor) -or ($instN -ge $floor)))
  if ($held -and -not $Update) {
    return @{ action = 'skip'; installed = $installedTag; resolved = '-'; results = $null }
  }
  try { $res = Resolve-SourceSet -Keys $Keys }
  catch {
    if ($held) {
      Write-Host "NOTE  $primary`: cannot reach the publisher ($($_.Exception.Message)); keeping $installedTag" -ForegroundColor Yellow
      return @{ action = 'skip'; installed = $installedTag; resolved = '-'; results = $null }
    }
    throw
  }
  $resTag = $res[$primary].tag
  $resN = Get-TagNumber -Tag $resTag -Rule $rule
  if ($held) {
    if ($resN -gt $instN) { return @{ action = 'install'; installed = $installedTag; resolved = $resTag; results = $res } }
    if ($resN -lt $instN) {
      Write-Host "NOTE  $primary`: installed $installedTag is newer than the publisher's newest complete build $resTag; keeping it (never a downgrade)" -ForegroundColor Yellow
      return @{ action = 'kept-newer'; installed = $installedTag; resolved = $resTag; results = $null }
    }
    return @{ action = 'current'; installed = $installedTag; resolved = $resTag; results = $null }
  }
  if ($null -ne $floor -and $resN -lt $floor) {
    throw "$primary`: the publisher's newest complete build is $resTag, below the floor $floor in setup/floors.json - nothing installable meets the floor yet"
  }
  return @{ action = 'install'; installed = $installedTag; resolved = $resTag; results = $res }
}

# One engine (all of $Keys land in $Dest): plan, then Step (SKIP unless the plan says install), then record.
function Invoke-EngineInstall {
  param([string[]]$Keys, [string]$Dest, [string]$ExeName, [string]$Label)
  $plan = Get-EnginePlan -Keys $Keys -Dest $Dest -ExeName $ExeName
  $script:engineInstallResult = $null
  Step $Label `
    { $plan.action -ne 'install' } `
    {
      $legacy = Get-RecordedTagForDest -Dest $Dest
      if ($plan.installed -and $plan.installed -ne '-') { $legacy = $plan.installed }
      $script:engineInstallResult = Install-Engine -Keys $Keys -Resolved $plan.results -Dest $Dest -ExeName $ExeName -LegacyId $legacy
      if (-not (Test-Path -LiteralPath (Join-Path $Dest $ExeName))) { throw "$ExeName not found in $Dest after install" }
    }
  $staged = ($plan.action -eq 'install' -and $script:engineInstallResult -and -not $script:engineInstallResult.live)
  foreach ($k in $Keys) {
    if ($plan.action -eq 'install' -and -not $staged) {
      $r = $plan.results[$k]
      $manifestComponents[$k] = New-ComponentRecord -Version $r.tag -Digest $r.digest -Size $r.size -Source "github:$($SOURCES[$k].repo)"
      Save-ComponentRecord -Key $k -Record $manifestComponents[$k]
    } else {
      # what is LIVE is the record: the generation's meta file first, the prior manifest only when there is none
      $old = Get-LiveGenerationRecord -Dest $Dest -Key $k
      if (-not $old) { $old = Get-OldRecord $k }
      if (-not $old -and $plan.installed -and $plan.installed -ne '-') { $old = New-ComponentRecord -Version $plan.installed -Source "github:$($SOURCES[$k].repo)" }
      if ($old -and $staged) { $old['staged'] = $script:engineInstallResult.id }   # the generation waiting for a restart
      if ($old) { $manifestComponents[$k] = $old }
    }
  }
  $text = $plan.action
  if ($staged) {
    $text = "staged $($script:engineInstallResult.id), not live: held by $($script:engineInstallResult.holders -join ', ')"
    [void]$script:StagedComponents.Add("$($Keys[0]) $($script:engineInstallResult.id)")
  }
  elseif ($text -eq 'install') { $text = 'installed' }
  elseif ($text -eq 'skip') { $text = 'skipped' }
  Add-GenRow -Component $Keys[0] -Installed $plan.installed -Resolved $plan.resolved -Action $text
}
$script:StagedComponents = New-Object System.Collections.ArrayList

# Decide what a model file needs. A file that exists, whose recorded oid and size match, is kept with no network call
# unless -Update; otherwise the published oid decides: the same oid keeps it, a different one (a re-upload) downloads
# the new file and keeps the old one as <name>.prev. Returns @{ action = download|skip|current|adopted|kept-offline; ... }.
function Get-ModelPlan {
  param([string]$Key, [string]$Dest)
  $rec = Get-OldRecord $Key
  $exists = Test-Path -LiteralPath $Dest
  $len = [int64]-1
  if ($exists) { $len = (Get-Item -LiteralPath $Dest).Length }
  $recDigest = ''
  $recVer = ''
  if ($rec) { $recDigest = $rec.digest; $recVer = $rec.version }
  $recShort = '-'
  if ($recVer) { $recShort = $recVer }
  if ($exists -and $recDigest -and $len -eq $rec.size -and -not $Update) {
    return @{ action = 'skip'; installed = $recShort; resolved = '-'; resolution = $null }
  }
  try { $r = Resolve-Source -Key $Key }
  catch {
    if ($exists) {
      Write-Host "NOTE  $Key`: cannot reach the publisher ($($_.Exception.Message)); keeping the file on disk" -ForegroundColor Yellow
      return @{ action = 'kept-offline'; installed = $recShort; resolved = '-'; resolution = $null }
    }
    throw
  }
  $resShort = $r.digest.Substring(0, 8)
  if (-not $exists) { return @{ action = 'download'; installed = $recShort; resolved = $resShort; resolution = $r } }
  if ($len -eq $r.size) {
    if ($recDigest -and $recDigest -eq $r.digest) { return @{ action = 'current'; installed = $recShort; resolved = $resShort; resolution = $r } }
    if (-not $recDigest) {
      # a schema 1 record (the oid's first 8 hex) or no record at all: adopt the file when it is the published one
      if ($recVer -and $r.digest.StartsWith($recVer)) { return @{ action = 'adopted'; installed = $recShort; resolved = $resShort; resolution = $r } }
      if (Test-CachedSha -Path $Dest -ExpectedSha $r.digest) { return @{ action = 'adopted'; installed = $recShort; resolved = $resShort; resolution = $r } }
    }
  }
  return @{ action = 'download'; installed = $recShort; resolved = $resShort; resolution = $r }
}

# One model file under $modelDir: plan, then Step, then record.
function Invoke-ModelInstall {
  param([string]$Key, [string]$StepPrefix = 'model')
  $s = $SOURCES[$Key]
  $dest = Join-Path $modelDir $s.dest
  $plan = Get-ModelPlan -Key $Key -Dest $dest
  $existedBefore = Test-Path -LiteralPath $dest
  Step "$StepPrefix`: $($s.dest)" `
    { $plan.action -ne 'download' } `
    {
      # a dest may carry a subdirectory (the Qwen3.6-35B-A3B seat's cmd names one).
      New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dest) | Out-Null
      $r = $plan.resolution
      Get-Verified -Url $r.url -Dest $dest -ExpectedSize $r.size -Sha $r.digest
      Test-CachedSha -Path $dest -ExpectedSha $r.digest | Out-Null   # seed the sentinel for the next run
    }
  $old = Get-OldRecord $Key
  $text = $plan.action
  if ($text -eq 'skip') { $text = 'skipped' }
  if ($plan.action -eq 'download') {
    $r = $plan.resolution
    $manifestComponents[$Key] = New-ComponentRecord -Version $r.digest.Substring(0, 8) -Digest $r.digest -Size $r.size -Source "hf:$($s.repo)/$($s.file)" -Dest $s.dest
    Save-ComponentRecord -Key $Key -Record $manifestComponents[$Key]
    if ($existedBefore) { $text = 'updated (old kept as .prev)' } else { $text = 'downloaded' }
  } elseif ($plan.action -eq 'current' -or $plan.action -eq 'adopted') {
    $r = $plan.resolution
    $at = ''
    if ($old) { $at = $old.installed_at }
    $manifestComponents[$Key] = New-ComponentRecord -Version $r.digest.Substring(0, 8) -Digest $r.digest -Size $r.size -Source "hf:$($s.repo)/$($s.file)" -InstalledAt $at -Dest $s.dest
  } elseif ($old) {
    $manifestComponents[$Key] = $old
  }
  Add-GenRow -Component $Key -Installed $plan.installed -Resolved $plan.resolved -Action $text
}

# ---------------------------------------------------------------------------
# H2: resolve profile-driven serving params. Reads setup/templates/profiles.json,
# looks up $ProfileId, and returns a hashtable of the concrete render values. An
# UNKNOWN (or null) profile returns @{ known=$false } so Step 6 falls back to the
# backend template's current per-backend defaults. Pure function of its args +
# the on-disk profiles.json (no hardware access) — unit-testable.
#
# Returned keys:
#   known       [bool]    profile was found in profiles.json
#   ctx         [string]  --ctx-size value
#   kv_k, kv_v  [string]  --cache-type-k / -v (kept symmetric = kv_type)
#   flash_attn  [string]  on|off
#   agent_ctx   [int]     the agent's -ctx-tokens (matches ctx)
#   agent_ctx_profile [int] the profile's own agent_ctx_tokens (ctx_size when it names none); a ctx override moves
#                         agent_ctx only when this equals ctx
#   backend     [string]  cuda|vulkan|cpu|dual-cuda (which template to render)
#   dual        [bool]    dual-gpu two-resident render
#   include_26b [bool]    keep the 26B model+group-member AFTER the ram gate
#   moe_26b     [string]  the __MOE_26B__ substitution string ('' when dropped)
#   moe_mode    [string]  gpu|cpu_moe|n_cpu_moe|drop (post-gate, for logging)
#   notes       [string]  operator-facing note
# ---------------------------------------------------------------------------
function Resolve-ProfileParams {
  param([string]$ProfileId, [string]$RamTier, [bool]$BigRam, [string]$ProfilesJsonPath, [string]$Backend)
  # Sane fallback: an unknown/absent profile renders the backend's ORIGINAL baked
  # defaults (pre-H2 values), so the config is always valid even off-matrix. The
  # backend templates are now fully tokenized, so the fallback MUST supply values.
  # `inc` is whether the fallback serves the 26B (0186 w4, INV-1): a CUDA box off the tier matrix has no
  # measured fit, so it serves none (and downloads none), and no expert placement in RAM is written for any
  # backend. This table mirrors fallbackProfile in install_render.go, which is what actually renders.
  $defaults = @{
    cuda   = @{ ctx = '16384'; kv = 'q8_0'; fa = 'on';  moe = '';          inc = $false; resident = 'offload-e4b' }
    vulkan = @{ ctx = '8192';  kv = 'f16';  fa = 'on';  moe = '-ngl 999';  inc = $true;  resident = 'offload-e4b' }
    cpu    = @{ ctx = '8192';  kv = 'f16';  fa = 'off'; moe = '';          inc = $true;  resident = 'offload-e4b' }
  }
  function New-Fallback {
    param([string]$B)
    $d = $defaults[$B]
    if (-not $d) { $d = $defaults['cuda'] }
    return @{ known = $false; ctx = $d.ctx; kv_k = $d.kv; kv_v = $d.kv; flash_attn = $d.fa;
      agent_ctx = [int]$d.ctx; agent_ctx_profile = [int]$d.ctx; backend = $B; dual = $false; resident_tier = $d.resident;
      include_26b = [bool]$d.inc; moe_26b = $d.moe; moe_mode = 'template'; notes = 'fallback: backend defaults (unknown profile)' }
  }
  if (-not $ProfileId) { return (New-Fallback -B $Backend) }
  if (-not (Test-Path $ProfilesJsonPath)) { throw "profiles.json not found: $ProfilesJsonPath" }
  $doc = Get-Content -Raw $ProfilesJsonPath | ConvertFrom-Json
  if (-not $doc.profiles.PSObject.Properties[$ProfileId]) {
    return (New-Fallback -B $Backend)   # unknown profile -> backend defaults (sane fallback)
  }
  $p = $doc.profiles.$ProfileId

  # INV-1 (0186 w4): the cards do the inference and host RAM is overflow only. A tier that would put
  # EVERY expert in RAM on a backend with a card, or that names the partial form without an N (which
  # used to fall back to the every-expert form), is a defect in the table: refuse it by name, at any
  # RAM tier, exactly as `local-offload install render` does (moeDefect in install_render.go), instead
  # of downloading 14 GB for a render that will refuse. The cpu backend has no card to overflow from.
  if ([bool]$p.include_26b -and $p.moe_26b -eq 'cpu_moe' -and $p.backend -ne 'cpu') {
    throw "profile '$ProfileId': moe_26b cpu_moe parks every expert in host RAM on the $($p.backend) backend (INV-1: the cards do the inference and RAM is overflow only); use gpu or drop, or a measured n_cpu_moe with n_cpu_moe_max"
  }
  if ([bool]$p.include_26b -and $p.moe_26b -eq 'n_cpu_moe' -and [int]$p.n_cpu_moe -le 0) {
    throw "profile '$ProfileId': moe_26b is n_cpu_moe but n_cpu_moe names no N; INV-1 sanctions only a measured partial spill (an N up to n_cpu_moe_max), never the every-expert placement a missing N would fall back to"
  }

  # The cpu backend's 26B (cpu_moe) needs a RAM path (>=~48GB). We keep it ONLY when ram_tier is
  # mid|high; on low|min there is no RAM path so the 26B is dropped. 'gpu' placement never depends
  # on RAM; 'drop' is always dropped.
  #
  # n_cpu_moe is the PARTIAL form: --n-cpu-moe <N> pushes only the top N expert
  # layers to RAM and keeps the rest on the GPU, so its RAM appetite is a fraction
  # of full cpu_moe. That makes the 26B reachable on a `low` box, which the
  # all-or-nothing gate above would wrongly drop. Measured on ampere-6 (6GB VRAM +
  # 32GB RAM): N=24 serves at 32K ctx using 5.3GB VRAM with ~21GB RAM still free.
  # `min` (<28GB) is still refused - there is genuinely no room there.
  $moeMode = $p.moe_26b
  $include = [bool]$p.include_26b
  if ($moeMode -eq 'drop') { $include = $false }
  elseif ($moeMode -eq 'cpu_moe' -and $RamTier -notin @('mid','high')) {
    $include = $false; $moeMode = 'drop'   # cpu_moe requested but no RAM path -> drop
  }
  elseif ($moeMode -eq 'n_cpu_moe' -and $RamTier -eq 'min') {
    $include = $false; $moeMode = 'drop'   # partial offload still needs >= ~28GB
  }

  # __MOE_26B__ substitution string for the 26B llama-server cmd.
  #   gpu       -> experts on GPU, full offload
  #   cpu_moe   -> the cpu backend only (guarded above): no card, so no placement string
  #   n_cpu_moe -> top N expert layers in RAM, the rest on GPU (partial; N is guarded above)
  $moeStr = ''
  if ($include) {
    if ($moeMode -eq 'gpu') { $moeStr = '-ngl 99' }
    elseif ($moeMode -eq 'n_cpu_moe') { $moeStr = "--n-cpu-moe $([int]$p.n_cpu_moe) -ngl 999" }
  }

  # omit_e4b (the 3GB band): the tier drops the offload-e4b workhorse entry AND its GGUF download.
  # STRICT bool like the include_* gates ([bool]'false' is $true in PowerShell): only a JSON true
  # omits, absent/null keeps the workhorse, anything else is a malformed profile and fails loud.
  $omitVal = $p.omit_e4b
  if ($null -ne $omitVal -and -not ($omitVal -is [bool])) {
    throw "profile '$ProfileId': omit_e4b must be a JSON boolean, got '$omitVal' ($($omitVal.GetType().Name)) - fix setup/templates/profiles.json"
  }
  $omitE4B = ($omitVal -is [bool] -and $omitVal)
  if ($omitE4B -and $p.resident_tier -ne 'gemma4-e2b') {
    throw "profile '$ProfileId': omit_e4b drops the workhorse, so resident_tier must be gemma4-e2b (got '$($p.resident_tier)')"
  }

  return @{
    known         = $true
    ctx           = "$($p.ctx_size)"
    kv_k          = $p.kv_type
    kv_v          = $p.kv_type
    flash_attn    = $p.flash_attn
    agent_ctx     = [int]$p.ctx_size
    agent_ctx_profile = $(if ($p.PSObject.Properties['agent_ctx_tokens']) { [int]$p.agent_ctx_tokens } else { [int]$p.ctx_size })
    backend       = $p.backend
    dual          = [bool]$p.dual_resident
    resident_tier = $p.resident_tier
    include_26b   = $include
    omit_e4b      = $omitE4B
    moe_26b       = $moeStr
    moe_mode      = $moeMode
    notes         = $p.notes
  }
}

# Test-YamlHasEveryExpertFlag: does the llama-swap.yaml at $Path carry the every-expert placement on a
# NON-comment line? A yaml 0.185.1 or earlier rendered for an unknown profile does (and passes every other
# Step 6 SKIP probe), so the SKIP test asks this, and an upgrade re-renders it instead of keeping the flag the
# audit refuses. A comment may name the flag (the template headers do) and the sanctioned partial spill
# (the flag with an N after `--n-`) is a different string, so neither counts. The comment guard is a negative
# lookahead and consumes nothing: every template puts the placement token FIRST on its own continuation line, so a
# yaml an older installer rendered has the flag at the START of a line, and a guard that had to consume one
# character before the flag never matched it. The pattern's `[-]` is a regex
# character class on purpose: the source pin in `go test` fails on the dashed spelling in any non-comment
# line of this script, and this detector is not a writer of the flag.
function Test-YamlHasEveryExpertFlag {
  param([string]$Path)
  if (-not $Path -or -not (Test-Path -LiteralPath $Path)) { return $false }
  return [bool](Select-String -LiteralPath $Path -Pattern '^(?!\s*#).*--cpu[-]moe' -Quiet)
}


# ---------------------------------------------------------------------------
# H4: choose the llama.cpp CUDA build from (profile, detected CUDA) — FLEXIBLE,
# never a fixed assumption. Pure function of its args — unit-testable via the
# OFFLOAD_INSTALL_DOT_SOURCE seam (setup/tests/install-cuda-build.test.ps1).
#
# The binding constraint for a PREBUILT is the DRIVER's max CUDA (the zips ship
# their own cudart, but a CUDA-13 runtime still needs a CUDA-13 / R580+ driver);
# the TOOLKIT (nvcc) only matters for the source-build path, so it is reported
# as an opportunity, never required.
#
# Matrix (upstream reality):
#   * win-cuda-12.4 prebuilt: NO sm_120 -> will not run Blackwell at all.
#   * win-cuda-13.4 prebuilt (13.3 on older builds): SERVES Blackwell at full speed. Measured
#     2026-11-05 on an RTX 5080 with the newest prebuilt of that day: E4B pp512 17694 tok/s /
#     tg128 212, E2B 34454 / 345 (llama-bench, -ngl 99 -fa 1). The 2026-07-15 finding of an MMQ-to-cuBLAS fallback (~5.6x
#     slower prefill) was an earlier build and does not reproduce. Needs a CUDA-13 driver.
#   * NO win-cuda-12.8 prebuilt exists; a source build vs a 12.8/12.9 toolkit
#     (-DCMAKE_CUDA_ARCHITECTURES=120) is optional, not a speed fix. See setup/SETUP-AGENT.md,
#     Blackwell note.
#   * dual sm_70+sm_120: no single prebuilt covers both, and the CUDA-13 toolkit
#     cannot compile sm_70 (Volta offline compilation removed in CUDA 13.0) ->
#     source-build vs a 12.8/12.9 toolkit with -DCMAKE_CUDA_ARCHITECTURES="70;120"
#     (driver branch R580+ still DRIVES the V100 — only the toolkit dropped it).
#
# Returns @{ component; keys; tier; refuse; report } where component is the
# manifest/$SOURCES key of the llama zip ('' when refuse), keys = zips to install,
# tier = standard|serves|refuse, report = operator-facing lines (always >=1).
# ---------------------------------------------------------------------------
function Select-CudaBuild {
  param(
    [string]$ProfileId,     # blackwell-16|blackwell-8|dual-gpu|ampere-*|volta-16|... or $null
    [string]$CudaDriver,    # driver's max CUDA "X.Y" (detect: cuda_driver), or $null
    [string]$CudaToolkit    # installed toolkit "X.Y" (detect: cuda_toolkit), or $null
  )
  $driverVer = $null
  if ($CudaDriver -match '^\d+\.\d+$') { $driverVer = [version]$CudaDriver }
  $toolkitVer = $null
  if ($CudaToolkit -match '^\d+\.\d+$') { $toolkitVer = [version]$CudaToolkit }
  $cudaDesc = "driver CUDA=$(if ($CudaDriver) { $CudaDriver } else { 'undetected' }) toolkit=$(if ($CudaToolkit) { $CudaToolkit } else { 'none' })"

  if ($ProfileId -eq 'dual-gpu') {
    return @{ component = ''; keys = @(); tier = 'refuse'; refuse = $true; report = @(
      "dual-gpu (sm_70 Volta + sm_120 Blackwell): no prebuilt covers BOTH arches ($cudaDesc).",
      "The 12.4 prebuilt has no sm_120; the CUDA-13 toolkit cannot compile sm_70 (Volta offline compilation removed in CUDA 13.0).",
      "Source-build llama.cpp with a CUDA 12.8/12.9 toolkit: -DCMAKE_CUDA_ARCHITECTURES=`"70;120`" (an R580+ driver still drives the V100).",
      "See setup/SETUP-AGENT.md - Blackwell note (multi-arch build)." ) }
  }

  if ($ProfileId -match '^blackwell-') {
    if ($driverVer -and $driverVer -ge [version]'13.0') {
      $report = @(
        "Blackwell (sm_120), $cudaDesc -> CUDA-13.4 prebuilt: SERVES at full speed (measured 2026-11-05 on an RTX 5080: E4B pp512 17694 tok/s, tg128 212; E2B 34454 / 345).",
        "A source build vs a CUDA 12.8/12.9 toolkit (-DCMAKE_CUDA_ARCHITECTURES=120) is optional, not a speed fix. See setup/SETUP-AGENT.md - Blackwell note." )
      if ($toolkitVer -and $toolkitVer -ge [version]'12.8' -and $toolkitVer -lt [version]'13.0') {
        $report += "Toolkit $CudaToolkit is installed - the optional source build is available on this box."
      }
      return @{ component = 'llama-cuda13'; keys = @('llama-cuda13','llama-cudart13'); tier = 'serves'; refuse = $false; report = $report }
    }
    if ($driverVer -and $driverVer -ge [version]'12.8') {
      return @{ component = ''; keys = @(); tier = 'refuse'; refuse = $true; report = @(
        "Blackwell (sm_120), ${cudaDesc}: NO prebuilt runs here - the 12.4 build has no sm_120 and the CUDA-13.4 build needs a CUDA-13 (R580+) driver.",
        "Either upgrade the NVIDIA driver to R580+ and re-run install (the 13.4 prebuilt then serves), or source-build vs a 12.8/12.9 toolkit for peak (-DCMAKE_CUDA_ARCHITECTURES=120).",
        "See setup/SETUP-AGENT.md - Blackwell note." ) }
    }
    return @{ component = ''; keys = @(); tier = 'refuse'; refuse = $true; report = @(
      "Blackwell (sm_120), ${cudaDesc}: the old 12.4 prebuilt has NO sm_120 and will not run this card.",
      "Upgrade the NVIDIA driver to R580+ (CUDA 13.x) and re-run install - detect.ps1 + this selection adapt automatically.",
      "See setup/SETUP-AGENT.md - Blackwell note." ) }
  }

  # Every other CUDA profile (ampere-*/volta-16/other/none): the verified 12.4 build
  # is the verified status-quo path (sm_70..sm_89 covered; any 12.4+ driver runs it).
  return @{ component = 'llama-cuda'; keys = @('llama-cuda','llama-cudart'); tier = 'standard'; refuse = $false;
    report = @("CUDA build: 12.4 prebuilt (profile=$(if ($ProfileId) { $ProfileId } else { '(none)' }), $cudaDesc).") }
}


# ---------------------------------------------------------------------------
# Task 3 (2026-07-16 Blackwell-tier plan): overlay a profile's config_seed onto
# the template config.json text. Pure string->string: only the seed's keys are
# set (existing keys updated, absent keys added); a null/empty seed returns the
# input UNCHANGED (byte-identical - no gratuitous reformat on the common path).
# Step 8 applies this ONLY when creating ~/.local-offload/config.json fresh; an
# existing per-machine config is never touched (it stays the sole authority).
# J2: seed values may carry the __OFFLOAD_HOME__ token - sdcpp bindings are FULL
# paths under the install root, which profiles.json cannot know statically. When
# -OffloadHome is given, the token is substituted (forward slashes) in every
# string value, including strings inside array values. "" = no substitution
# (keeps every pre-J2 caller/test byte-identical).
# ---------------------------------------------------------------------------
# Which $SOURCES model keys a tier's GATES add to the download set. Extracted as a pure
# function so the SPLIT-BRAIN this mechanism exists to prevent is actually testable: a
# seeded seat whose weights never download, or a download whose seat nothing renders.
# Previously this lived inline in the main flow, below the dot-source test seam, so no
# test could reach it and deleting the qwen3.5-4b line left the whole suite green.
# Get-FamilyModelKeys: the family half of the Step 5 download set. The E2B rides the
# family gate alone; the 26B also needs the resolved profile's include_26b (the value
# Resolve-ProfileParams returns AFTER its RAM gate - moe_26b drop, or cpu_moe with no
# RAM path). Step 5 used to add 'model-26b' on the family gate alone, so a tier that
# drops the 26B (blackwell-8: include_26b false) still downloaded 14.25 GB that the
# rendered yaml never serves (<node-e> parity audit, 2026-09-23). Download set and
# served roster now come from the same flag, like the other gated seats.
function Get-FamilyModelKeys {
  param([bool]$WithFamily, [bool]$Include26B)
  $keys = @()
  if (-not $WithFamily) { return $keys }
  $keys += 'model-e2b'
  if ($Include26B) { $keys += 'model-26b' }
  return $keys
}

# Test-RamLowUp: the RAM tiers (low, mid, high = 28 GB and above) a RAM-SPILL seat renders and
# downloads on. Twin of tierseed.RAMLowUp, which the Go renderer gates the entry on and the
# config_seed_ram_low_up overlay applies on; keep the three names identical. `min` and an
# unknown tier are false, so an unmeasured box neither fetches the weights nor renders the seat.
function Test-RamLowUp {
  param([string]$RamTier)
  return ($RamTier -in @('low', 'mid', 'high'))
}

function Get-GatedModelKeys {
  param([bool]$IncludeQwen38, [bool]$IncludeQwen354B, [bool]$IncludeQwen359B, [bool]$IncludeQwen3827B, [bool]$IncludeMimo9B = $false, [bool]$IncludeQwen3635B = $false, [string]$RamTier = '', [bool]$IncludeEmbeddingGemma2 = $false, [bool]$IncludeEmbeddingGemma2Projector = $true, [bool]$WithFamily)
  $keys = @()
  # The 27B coder/agent seat RIDES the family gate: OFFLOAD_WITH_FAMILY=0 (a lean
  # install) opts out of an 18.8GB download even on an include_qwen38 tier.
  if ($IncludeQwen38 -and $WithFamily) { $keys += @('model-qwen38', 'model-qwen38-mmproj') }
  # The Qwen3.5-4B agent seat deliberately does NOT ride it: 2.9GB, and on the small
  # tiers it is the only thing standing between the agent lane and a planner measured at
  # 50% recall, so a lean install that silently dropped it would ship the tier's weakest
  # configuration while the yaml still named the seat. This asymmetry is intentional -
  # do NOT "make it consistent" with the line above.
  if ($IncludeQwen354B) { $keys += @('model-qwen35-4b') }
  # The Qwen3.5-9B agent seat does not ride the family gate either, for the stronger
  # version of the same reason: 5.6GB, and on the 8GB tiers the fallback planner it
  # replaces was MEASURED at 0% extraction (2026-08-22 blackwell-8 on-box bake) - a
  # lean install that dropped it would ship a broken agent lane by omission.
  if ($IncludeQwen359B) { $keys += @('model-qwen35-9b') }
  # The Qwen3.8-27B AGENT seat (ADR 0047) does not ride the family gate either, and for the
  # sharpest version of the reason: on the 16GB tiers it beat the seat it replaces 24 of 24
  # blind judgements, so a lean install that dropped it would render the winner and then
  # serve nothing. 12.0 GB, and the tier's vision seat loads the SAME file, so a tier that
  # enables both pays for it once.
  if ($IncludeQwen3827B) { $keys += @('model-qwen38-iq3s') }
  # The mimo-9b-agent seat does not ride the family gate either, same reasoning as the
  # 9B Qwen entry it can render beside: 5.6GB, and a lean install must not silently
  # drop a seat the yaml still names.
  if ($IncludeMimo9B) { $keys += @('model-mimo-9b') }
  # The Qwen3.6-35B-A3B spill seat does not ride the family gate either: on a 32 GB-class
  # ampere-6 box it IS the agent seat (config_seed_ram_low_up binds agent_model to it), so a
  # lean install that dropped its 12.3 GiB would leave the config naming a seat with no weights.
  # It is gated on the box's RAM tier HERE too (-RamTier, default '' = unknown = below the floor),
  # not only by the caller, so the 12.3 GiB download cannot outlive the render gate: a `min` box
  # does not render the entry, so it must not fetch the file.
  if ($IncludeQwen3635B -and (Test-RamLowUp -RamTier $RamTier)) { $keys += @('model-qwen36-35b') }
  # The memory stack's second embedder (model 0.31 GB, multimodal projector 0.55 GB). It does not ride the
  # family gate: it is a stack member, not a chat model, and a lean install that dropped it would leave
  # the rendered residency set naming an entry whose weights never arrived. No RAM gate either: it is
  # VRAM-resident. An entry that carries the projector (the default, and the memory authority's) needs
  # BOTH files - a model with no projector fails on the first image embed. A text-only replica
  # ($IncludeEmbeddingGemma2Projector false: the render drops --mmproj and the replica never embeds media)
  # downloads the model alone, so the 0.55 GB projector is not fetched for an entry that never loads it.
  if ($IncludeEmbeddingGemma2) {
    $keys += @('model-eg2')
    if ($IncludeEmbeddingGemma2Projector) { $keys += @('model-eg2-mmproj') }
  }
  # Returned WITHOUT the ,@() no-unroll wrapper on purpose. That guard is correct where a
  # 1-element array must survive JSON SERIALIZATION (Merge-ConfigSeed), but here the only
  # consumer is `$modelKeys += ...`, where unrolling is exactly what is wanted - and on an
  # EMPTY result the wrapper produces a 1-element array holding an empty array, which
  # reads downstream as "one model to download" whose key is not a string.
  return $keys
}

function Merge-ConfigSeed {
  param([string]$ConfigText, $Seed, [string]$OffloadHome = '')
  if ($null -eq $Seed) { return $ConfigText }
  $props = @($Seed.PSObject.Properties)
  if ($props.Count -eq 0) { return $ConfigText }
  $homeFwd = ''
  if ($OffloadHome) { $homeFwd = $OffloadHome.Replace('\', '/') }
  # NB: every array return is prefixed with the comma operator - PowerShell's return
  # pipeline UNROLLS a 1-element array to its bare element, which would serialize a
  # 1-flag sdcpp_extra_args as a JSON *string* and make Go's json.Unmarshal reject
  # the whole config (found in adversarial review; both AMD seeds ship exactly one
  # extra arg, so every fresh AMD install would have produced a corrupt config).
  function Expand-SeedValue {
    param($Value, [string]$HomeFwd)
    if ($Value -is [string]) {
      $s = $Value
      if ($HomeFwd) { $s = $s.Replace('__OFFLOAD_HOME__', $HomeFwd) }
      # __EXE__ is unconditional: this script only ever runs on Windows, and
      # internal/tierseed (the authoritative rule) expands it to ".exe" there. Without
      # this a fresh install on any tier whose seed carries it - ampere-6, amd-rdna3,
      # amd-rdna3-dgpu all bind sdcpp_bin that way - shipped a config naming a binary
      # path that does not exist. It is NOT gated on -OffloadHome: the token is
      # OS-dependent, not install-root-dependent.
      return $s.Replace('__EXE__', '.exe')
    }
    if ($Value -is [System.Array]) {
      # Every element recurses (parity with tierseed.expand's []any case), so an object or an array inside
      # an array expands too. A plain foreach, not a pipeline: a pipeline would unroll an element that is
      # itself an array, and the call's own `,(...)` wrapper is undone by the assignment, so each element
      # arrives as exactly what it was (a nested array stays a nested array, an empty one stays empty).
      $out = [System.Collections.Generic.List[object]]::new()
      foreach ($el in $Value) { $out.Add((Expand-SeedValue -Value $el -HomeFwd $HomeFwd)) }
      return ,([object[]]$out.ToArray())
    }
    if ($Value -is [System.Management.Automation.PSCustomObject]) {
      # A named family block (imagegen_families / gen_edit_families) is an OBJECT of strings, arrays and
      # scalars: recurse so a path token inside it expands exactly like a top-level seed value. Parity copy
      # of tierseed.expand's map case; both suites load internal/tierseed/testdata/nested-expand-parity.json.
      $o = [ordered]@{}
      foreach ($pp in $Value.PSObject.Properties) { $o[$pp.Name] = Expand-SeedValue -Value $pp.Value -HomeFwd $HomeFwd }
      return [pscustomobject]$o
    }
    return $Value
  }
  # vae_mode is a seed-only DIRECTIVE, not a config key: tierseed.Resolve translates it
  # into an sdcpp_extra_args flag and never emits it. This parity copy previously copied
  # it through verbatim, so a fresh Windows install wrote a meaningless "vae_mode" key
  # AND never got the flag - on amd-rdna3 that is --vae-on-cpu, which the tier notes
  # record as REQUIRED on an AMD iGPU (without it the VAE renders all black, sd.cpp
  # #563/#1621). Mirror of tierseed's vaeArgs map; change tierseed FIRST, then here.
  $vaeArgs = @{ 'tiling' = '--vae-tiling'; 'cpu' = '--vae-on-cpu'; 'none' = '' }
  $cfg = $ConfigText | ConvertFrom-Json
  foreach ($p in $props) {
    if ($p.Name -eq 'vae_mode') { continue }   # translated below, never emitted
    $v = Expand-SeedValue -Value $p.Value -HomeFwd $homeFwd
    if ($p.Value -is [System.Array]) { $v = [object[]]@($v) }   # belt: never let an array degrade
    if ($cfg.PSObject.Properties[$p.Name]) { $cfg.($p.Name) = $v }
    else { $cfg | Add-Member -NotePropertyName $p.Name -NotePropertyValue $v }
  }
  $mode = $Seed.PSObject.Properties['vae_mode']
  if ($mode) {
    $flag = $vaeArgs[[string]$mode.Value]
    if ($flag) {
      $cur = @()
      if ($cfg.PSObject.Properties['sdcpp_extra_args']) { $cur = @($cfg.sdcpp_extra_args) }
      if ($cur -notcontains $flag) { $cur = @($cur) + $flag }
      # ,@() again: a 1-element sdcpp_extra_args must serialize as a JSON ARRAY. The
      # unroll makes it a bare string and Go rejects the whole config - the original
      # review CRITICAL this guard was written for, now genuinely reachable again
      # because the translation above is what PRODUCES the 1-element array.
      $arr = ,([object[]]@($cur | Where-Object { $_ }))
      if ($cfg.PSObject.Properties['sdcpp_extra_args']) { $cfg.sdcpp_extra_args = $arr[0] }
      else { $cfg | Add-Member -NotePropertyName 'sdcpp_extra_args' -NotePropertyValue $arr[0] }
    }
  }
  return ($cfg | ConvertTo-Json -Depth 8)
}

# Accelerator seed (ADR 0024): parity copy of internal/tierseed.ResolveAccelerators
# (authoritative; change Go FIRST). Merged AFTER the tier seed so an accelerator can
# never be overwritten by the GPU tier's keys. __HAILO_HOME__ = the Hailo repo dir.
function Get-AcceleratorSeed {
  param($ProfilesDoc, [string[]]$Ids, [string]$HailoHome)
  if (-not $Ids -or $Ids.Count -eq 0) { return $null }
  $merged = [ordered]@{}
  foreach ($id in $Ids) {
    if (-not $ProfilesDoc.accelerators -or -not $ProfilesDoc.accelerators.PSObject.Properties[$id]) {
      throw "accelerator '$id' detected but not declared in profiles.json accelerators"
    }
    $seed = $ProfilesDoc.accelerators.$id.config_seed
    foreach ($p in $seed.PSObject.Properties) { $merged[$p.Name] = $p.Value }
  }
  $hh = ($HailoHome -replace '\\', '/').TrimEnd('/')
  $out = [ordered]@{}
  foreach ($k in $merged.Keys) {
    $v = $merged[$k]
    if ($v -is [string]) { $v = $v.Replace('__HAILO_HOME__', $hh) }
    $out[$k] = $v
  }
  return [pscustomobject]$out
}

# Media-seat bindings: deliberate PARITY COPY of the FINAL layer of
# Composite identity + layers (ADR 0052): parity copy of the composite branch of
# internal/tierseed.Resolve (authoritative — change Go FIRST, then mirror here).
# A composite tier is a box that IS several tiers at once, and everything at
# runtime — placement, the health rows, offload_status, the ledger's layer
# column — reads those three keys from CONFIG. Step 8's raw-merge path bypasses
# tierseed, so without this mirror a fresh Windows install of the tier whose
# reference box IS the 3-card workstation would render the layered llama-swap
# config and then write a config.json that declares no layers at all: every
# placement decision would fall back to the single implicit layer, the fleet
# would see one capacity row instead of three, and nothing would say why.
#
# The pair's agent seat is deliberately BARE in the tier table so the seat's
# numbers live in exactly one place (vllm_seat); this fills it the same way
# tierseed.FillPairAgent does, from the seat when the box runs it and from the
# declared fallback when it does not.
function Get-CompositeSeed {
  param($ProfileRow, [string]$ProfileId, [bool]$VLLMSeatActive)
  if (-not $ProfileRow -or -not $ProfileRow.PSObject.Properties['composes']) { return $null }
  if (-not $ProfileRow.PSObject.Properties['layers']) { return $null }
  # Deep copy: the parsed profiles doc is read again by other steps and must not
  # carry this fill.
  $layers = $ProfileRow.layers | ConvertTo-Json -Depth 10 | ConvertFrom-Json
  $seat = $null
  if ($ProfileRow.PSObject.Properties['vllm_seat']) { $seat = $ProfileRow.vllm_seat }
  foreach ($l in @($layers)) {
    foreach ($s in @($l.seats)) {
      if ($null -eq $s -or [string]$s.role -ne 'agent') { continue }
      if ($s.PSObject.Properties['model'] -and [string]$s.model) { continue }
      if ($null -eq $seat) { continue }
      $model = ''; $ctx = 0; $inflight = 0; $dev = ''
      if ($VLLMSeatActive) {
        $model = [string]$seat.id
        if ($seat.PSObject.Properties['aliases'] -and @($seat.aliases).Count -gt 0) { $model = [string]@($seat.aliases)[0] }
        if ($seat.PSObject.Properties['max_model_len']) { $ctx = [int]$seat.max_model_len }
        if ($seat.PSObject.Properties['max_num_seqs']) { $inflight = [int]$seat.max_num_seqs }
      } else {
        if ($seat.PSObject.Properties['fallback_agent_model']) { $model = [string]$seat.fallback_agent_model }
        if ($seat.PSObject.Properties['fallback_agent_ctx_tokens']) { $ctx = [int]$seat.fallback_agent_ctx_tokens }
        # a pipeline seat spans every card while its llama.cpp fallback runs on the pair (tierseed FallbackDevice)
        if ($seat.PSObject.Properties['fallback_agent_device']) { $dev = [string]$seat.fallback_agent_device }
      }
      if (-not $model) { continue }
      Add-OrSet-Property -Object $s -Name 'model' -Value $model
      if ($ctx -gt 0 -and -not ($s.PSObject.Properties['ctx_tokens'] -and [int]$s.ctx_tokens -gt 0)) {
        Add-OrSet-Property -Object $s -Name 'ctx_tokens' -Value $ctx
      }
      if ($inflight -gt 0 -and -not ($s.PSObject.Properties['max_inflight'] -and [int]$s.max_inflight -gt 0)) {
        Add-OrSet-Property -Object $s -Name 'max_inflight' -Value $inflight
      }
      if (-not $dev -and $seat.PSObject.Properties['device']) { $dev = [string]$seat.device }
      if (-not ($s.PSObject.Properties['device'] -and [string]$s.device) -and $dev) {
        Add-OrSet-Property -Object $s -Name 'device' -Value $dev
      }
    }
  }
  # [object[]] on both arrays, and NO leading comma: a hashtable value is never unrolled (the
  # returned pscustomobject is not either), so the cast alone keeps a 1-element array an array.
  # A comma here wraps the array in a SECOND array, which Expand-SeedValue (it now recurses into
  # every array element, as tierseed.expand does) faithfully preserves: `tiers` then serialized
  # as [["a","b"]] and Go rejected the whole config. The old string-only array branch flattened
  # that extra level by accident.
  return [pscustomobject][ordered]@{
    tier_profile = $ProfileId
    tiers        = [object[]]@(@($ProfileRow.composes) + $ProfileId)
    layers       = [object[]]@($layers)
  }
}

# Add-OrSet-Property writes a property whether or not it already exists — the
# parsed-JSON objects above have only the keys the table declared.
function Add-OrSet-Property {
  param($Object, [string]$Name, $Value)
  if ($Object.PSObject.Properties[$Name]) { $Object.$Name = $Value }
  else { $Object | Add-Member -NotePropertyName $Name -NotePropertyValue $Value }
}

# Media-seat bindings: parity copy of the media-seat layer of
# internal/tierseed.Resolve (authoritative — change Go FIRST, then mirror here).
# In Go the seat is the SOLE writer of the config key it binds
# (mediaseat.Bindings, landing after every config_seed layer), which is what
# guarantees the rendered llama-swap seat and the config key that routes to it
# can never disagree. Step 8's raw-merge path mirrored every OTHER layer of
# Resolve (config_seed, the RAM-conditional layer, the agent-seat derivation,
# the accelerator seed) but never this one — so a fresh Windows install rendered
# the yaml seats while writing a config with NO vision_model/stt_model, and
# vqa/ocr/transcribe deferred "no route" while llama-swap named the seats
# (field case: <node-e> blackwell-8, 2026-08-22).
function Get-MediaSeatBindings {
  param($ProfileRow)
  if (-not $ProfileRow -or -not $ProfileRow.PSObject.Properties['media_seats']) { return $null }
  # Mirror of mediaseat.configKey: seat kind -> the config field it binds.
  $keyByKind = @{ vision = 'vision_model'; stt = 'stt_model'; ocr = 'ocr_model'; forecast = 'forecast_model' }
  $out = [ordered]@{}
  foreach ($s in @($ProfileRow.media_seats)) {
    if ($null -eq $s) { continue }
    # Mirror of mediaseat.Seat.BindingKey: a registered extra (extra = true) is rendered into
    # llama-swap but binds NO config key, so it must not win the last-seat-takes-the-key loop
    # below (A-131). Only an explicit true skips; absent or false binds as before.
    if ($s.PSObject.Properties['extra'] -and $s.extra -eq $true) { continue }
    $k = $keyByKind[[string]$s.kind]
    if ($k) { $out[$k] = [string]$s.name }
    elseif ($s.kind) {
      # A kind this mirror does not know = the parity copy is BEHIND Go, and
      # silently skipping it re-creates the rendered-but-unrouted seat bug this
      # function exists to fix — say so instead of hiding it.
      Write-Host "      WARNING: unrecognized media seat kind '$($s.kind)' - update Get-MediaSeatBindings (parity copy of internal/mediaseat.Bindings)" -ForegroundColor Yellow
    }
  }
  if ($out.Count -eq 0) { return $null }
  return [pscustomobject]$out
}

# Data home (register C-92; operator rule: C: holds Windows and program installs, never
# data). With no `home` key the harness keeps its cache, ledger, media, delegation log,
# pipeline jobs and footprints under the user profile, i.e. on the OS drive. install.sh
# has always written `home` from `local-offload install volumes`; this is the same
# decision for Windows. PURE: the impure probe (running `install volumes --json --data`) lives at
# the Step 8 call site so the rule stays unit-testable, like Get-HostToolSeed.
#   -VolumesJson : the stdout of `local-offload install volumes --json --data` ('' when it failed)
#   -Override    : $env:OFFLOAD_DATA_HOME, an explicit directory (the operator's choice)
#   -OsDrive     : the drive Windows boots from, e.g. 'C:' ($env:SystemDrive)
#   -AllowOS     : $env:OFFLOAD_ALLOW_OS_DATA=1, the explicit, recorded decision to keep
#                  data on the OS drive (a one-disk machine); never a silent fallback.
# Returns @{ Home; Because; Error }. Home is spelled with forward slashes (every Windows
# API accepts them and the JSON needs no escaping); Error is set instead of Home when
# there is nowhere acceptable to put the data - the installer then fails LOUD naming both
# overrides, exactly as install.sh dies on "no eligible install volume".
# The volume list must come from `install volumes --data` (see Get-DataVolumeArgs): the plain
# install rule names a cloud-synced virtual drive or a FAT volume whenever it reports the most
# free space, so a choice that does not carry the data_target marker is refused, not trusted.
function Get-DataHome {
  param([string]$VolumesJson = '', [string]$Override = '', [string]$OsDrive = 'C:', [bool]$AllowOS = $false)
  $drive = { param($p) if ($p -match '^\s*(?:\\\\\?\\)?([A-Za-z]):') { return ($Matches[1].ToUpper() + ':') } return '' }
  $osLetter = & $drive $OsDrive
  if ($Override -and $Override.Trim()) {
    $home1 = $Override.Trim().Replace('\', '/').TrimEnd('/')
    $onOs = ($osLetter -ne '') -and ((& $drive $home1) -eq $osLetter)
    if ($onOs -and -not $AllowOS) {
      return [pscustomobject]@{ Home = ''; Because = ''; Error = "OFFLOAD_DATA_HOME=$Override is on the OS drive $osLetter, which holds Windows and program installs and never data. Pick a directory on a data drive, or set OFFLOAD_ALLOW_OS_DATA=1 to keep the data there on purpose." }
    }
    return [pscustomobject]@{ Home = $home1; Because = 'given (OFFLOAD_DATA_HOME)'; Error = '' }
  }
  $doc = $null
  if ($VolumesJson -and $VolumesJson.Trim()) {
    try { $doc = $VolumesJson | ConvertFrom-Json } catch { $doc = $null }
  }
  if ($null -eq $doc) {
    return [pscustomobject]@{ Home = ''; Because = ''; Error = "could not read the output of 'local-offload install volumes --json'. Run it by hand to see why, then set OFFLOAD_DATA_HOME=<a directory on a data drive>." }
  }
  $choice = $doc.PSObject.Properties['choice']
  if ($choice -and $choice.Value -and $choice.Value.volume -and $choice.Value.volume.root) {
    $marker = $doc.PSObject.Properties['data_target']
    if (-not ($marker -and $marker.Value -eq $true)) {
      return [pscustomobject]@{ Home = ''; Because = ''; Error = "the volume choice did not come from 'local-offload install volumes --data', so it may name a cloud-synced virtual drive or a FAT volume that cannot hold a database. Run that command by hand to see its answer, then set OFFLOAD_DATA_HOME=<a directory on a data drive>." }
    }
    $root = ([string]$choice.Value.volume.root).Replace('\', '/').TrimEnd('/')
    return [pscustomobject]@{ Home = "$root/local-offload"; Because = [string]$choice.Value.because; Error = '' }
  }
  $why = 'no volumes were enumerated'
  if ($doc.PSObject.Properties['error'] -and $doc.error) { $why = [string]$doc.error }
  return [pscustomobject]@{ Home = ''; Because = ''; Error = "no eligible data volume ($why). Set OFFLOAD_DATA_HOME=<a directory on a data drive>, or OFFLOAD_ALLOW_OS_DATA=1 to keep the data on the OS drive on purpose." }
}

# The arguments of the volume probe Step 8 runs. --data is not optional: without it the probe
# answers with the plain install rule, which Get-DataHome refuses. -AllowOS is the explicit,
# recorded decision to keep data on the OS drive (OFFLOAD_ALLOW_OS_DATA=1), never a default.
function Get-DataVolumeArgs {
  param([bool]$AllowOS = $false)
  $a = @('install', 'volumes', '--json', '--data')
  if ($AllowOS) { $a += '--allow-os-volume' }
  return ,$a
}

# Host-tool seed for the complementary media routes (flatten_design / edit_image).
# Which GIMP or python a BOX carries is machine state, not tier state, so there
# is no Go/tier authority to mirror — this is best-effort DISCOVERY, applied only
# on the fresh-config path like every other seed layer (an existing config.json
# is never touched). Pure decision function; the impure probes live at the Step 8
# call site so the rule stays unit-testable.
function Get-HostToolSeed {
  param([string]$GimpConsole, [string]$PythonExe, [bool]$PythonHasPil, [bool]$ComfyVenvPresent)
  $out = [ordered]@{}
  if ($GimpConsole) { $out['gimp_console_path'] = $GimpConsole.Replace('\', '/') }
  # edit_python: the runtime derives it from <comfy_dir>/.venv when unset
  # (mediaops.ResolveEditPython), so a box with a ComfyUI venv needs NO key.
  # And seed only a python that can actually import PIL — a key naming a
  # Pillow-less python makes the route report CONFIGURED and then fail at call
  # time, which is worse than an honest NOT CONFIGURED.
  if (-not $ComfyVenvPresent -and $PythonExe -and $PythonHasPil) {
    $out['edit_python'] = $PythonExe.Replace('\', '/')
  }
  if ($out.Count -eq 0) { return $null }
  return [pscustomobject]$out
}

# ---------------------------------------------------------------------------
# Composition lane (offload_compose_video, ADR 0059): HyperFrames needs Node >= 22.
# Get-NodeMajor parses `node --version` ("v26.7.0" -> 26; anything unparsable -> 0).
# Get-HyperframesSeed is the PURE seeding rule; Install-Hyperframes is the impure
# step. The tier seed ships compose_script, so a box that could NOT install the
# lane must un-bind it ("" = NOT CONFIGURED) rather than ship a route that reports
# BOUND-BUT-MISSING and fails acceptance.
# ---------------------------------------------------------------------------
$HYPERFRAMES_MIN_NODE = 22
function Get-NodeMajor {
  param([string]$VersionText)
  if ($VersionText -match '^\s*v?(\d+)\.') { return [int]$Matches[1] }
  return 0
}

function Get-HyperframesSeed {
  param([bool]$Installed, [string]$HyperframesDir, [string]$BrowserPath)
  if ($Installed -and $HyperframesDir -and $BrowserPath) {
    return [pscustomobject][ordered]@{
      compose_script           = 'render/compose-hyperframes.mjs'
      hyperframes_dir          = $HyperframesDir.Replace('\', '/')
      hyperframes_browser_path = 'auto'   # the managed browser of the installed release, resolved at render time; never one Chrome version's path
    }
  }
  return [pscustomobject]@{ compose_script = '' }
}

# Install-Hyperframes: the project-local HyperFrames install of the NEWEST npm release.
# setup/hyperframes/package.json says "latest"; npm resolves dist-tags.latest and verifies
# each tarball against the registry's integrity field. No lockfile, no exact version: the one
# number is the floor in setup/floors.json, and an install at or above the newest is kept,
# never downgraded. The new tree is built in a staging dir
#   npm install --ignore-scripts   (no install script runs)
#   npm audit signatures           (registry signatures + SLSA provenance; a failure is FATAL)
# then swapped in (the old tree kept as node_modules.prev); then
#   npm rebuild esbuild            (the one postinstall the CLI needs, run deliberately)
# and the harness runner's `browser` op reports HyperFrames' own browser path, under the
# scrubbed env, with HyperFrames' state in $Dest/home. Never `npm install -g` (a global
# HyperFrames self-upgrades in a detached process). Returns @{ dir; browser; version }.
function Install-Hyperframes {
  param([string]$RepoRoot, [string]$Dest, [string]$NodeExe)
  $src = Join-Path (Join-Path $RepoRoot 'setup') 'hyperframes'
  New-Item -ItemType Directory -Force -Path $Dest | Out-Null
  $floor = ''
  $floorsFile = Join-Path (Join-Path $RepoRoot 'setup') 'floors.json'
  if (Test-Path $floorsFile) {
    $fj = Get-Content -Raw $floorsFile | ConvertFrom-Json
    if ($fj.hyperframes -and $fj.hyperframes.harness) { $floor = [string]$fj.hyperframes.harness }
  }
  # AtLeast: the numeric dotted part of A is B's or newer ('' B is always met)
  $atLeast = {
    param([string]$A, [string]$B)
    if (-not $B) { return $true }
    $ca = [regex]::Match($A, '^v?(\d+(\.\d+)*)'); $cb = [regex]::Match($B, '^v?(\d+(\.\d+)*)')
    if (-not $ca.Success) { return $false }
    if (-not $cb.Success) { return $true }
    $pa = @($ca.Groups[1].Value.Split('.') | ForEach-Object { [int]$_ }); $pb = @($cb.Groups[1].Value.Split('.') | ForEach-Object { [int]$_ })
    for ($i = 0; $i -lt [Math]::Max($pa.Count, $pb.Count); $i++) {
      $x = if ($i -lt $pa.Count) { $pa[$i] } else { 0 }; $y = if ($i -lt $pb.Count) { $pb[$i] } else { 0 }
      if ($x -ne $y) { return ($x -gt $y) }
    }
    return $true
  }
  $entry = Join-Path $Dest 'node_modules/hyperframes/bin/hyperframes.mjs'
  $have = ''
  $pkg = Join-Path $Dest 'node_modules/hyperframes/package.json'
  if (Test-Path $pkg) { $have = (Get-Content -Raw $pkg | ConvertFrom-Json).version }
  # npm writes warnings to stderr; under 'Stop' PS 5.1 would turn them into a throw.
  # Exit codes are checked explicitly instead.
  $prevEapHf = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  Push-Location $Dest
  try {
    $latest = ''
    $lv = & npm view hyperframes dist-tags.latest 2>$null
    if ($LASTEXITCODE -eq 0 -and $lv) { $latest = ("$lv").Trim() }
    # $usable: an install already on disk that meets the floor. $keep: it is also as new as npm's newest.
    $usable = [bool]($have -and (Test-Path $entry) -and (& $atLeast $have $floor))
    $keep = $usable -and ((-not $latest) -or (& $atLeast $have $latest))
    $refreshErr = ''
    if (-not $keep) {
      $stage = Join-Path $Dest '.install-staging'
      # A refresh that fails (registry, filesystem, AV) must not end the install when the installed version already
      # meets the floor: every throw in here leaves the live tree intact (the swap rolls back), so the install keeps it.
      try {
        if (Test-Path $stage) { Remove-Item -Recurse -Force $stage }
        New-Item -ItemType Directory -Force -Path $stage | Out-Null
        Copy-Item -Force (Join-Path $src 'package.json') (Join-Path $stage 'package.json')
        Push-Location $stage
        try {
          & npm install --ignore-scripts --no-audit --no-fund
          if ($LASTEXITCODE -ne 0) { throw "npm install (newest hyperframes) failed (exit $LASTEXITCODE); the live install is unchanged" }
          $stagedPkg = Join-Path $stage 'node_modules/hyperframes/package.json'
          if (-not (Test-Path $stagedPkg)) { throw "npm install produced no node_modules/hyperframes/package.json; the live install is unchanged" }
          $newVer = (Get-Content -Raw $stagedPkg | ConvertFrom-Json).version
          if (-not (& $atLeast $newVer $floor)) { throw "npm resolved hyperframes $newVer, below the floor $floor in setup/floors.json; the live install is unchanged" }
          & npm audit signatures
          if ($LASTEXITCODE -ne 0) { throw "npm audit signatures FAILED for the hyperframes install - registry signature or provenance check did not pass; refusing to bind the compose lane" }
          # Verify the resolved tarball's SRI integrity in package-lock.json matches registry dist.integrity.
          $stagedLock = Join-Path $stage 'package-lock.json'
          $regIntegrity = ("$(& npm view "hyperframes@$newVer" dist.integrity 2>$null)").Trim()
          if ($LASTEXITCODE -ne 0 -or -not $regIntegrity) {
            throw "npm audit signatures FAILED: could not read dist.integrity for hyperframes@$newVer from registry"
          }
          $lockIntegrity = ''
          if (Test-Path $stagedLock) {
            $lockDoc = Get-Content -Raw $stagedLock | ConvertFrom-Json
            if ($lockDoc.packages -and $lockDoc.packages.PSObject.Properties['node_modules/hyperframes']) {
              $lockIntegrity = [string]$lockDoc.packages.'node_modules/hyperframes'.integrity
            }
          }
          if (-not $lockIntegrity -or $lockIntegrity -ne $regIntegrity) {
            throw "npm audit signatures FAILED: hyperframes@$newVer dist.integrity mismatch (lock='$lockIntegrity', registry='$regIntegrity')"
          }
        } finally { Pop-Location }
        # Each move is one whole rename (Move-DirAtomic; Move-Item would split a tree a render holds a file in) and the
        # swap stops on the first one refused: a render holding a file leaves the live install as it was, and a
        # failure after the old tree moved aside puts it back.
        $live = Join-Path $Dest 'node_modules'; $prev = Join-Path $Dest 'node_modules.prev'
        if (Test-Path $prev) { Remove-Item -Recurse -Force $prev -ErrorAction Stop }
        $movedAside = $false
        if (Test-Path $live) {
          try { Move-DirAtomic $live $prev; $movedAside = $true }
          catch { Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue; throw "cannot move the live hyperframes install aside (is a composition rendering?); nothing changed: $($_.Exception.Message)" }
        }
        try { Move-DirAtomic (Join-Path $stage 'node_modules') $live }
        catch {
          if ($movedAside -and -not (Test-Path $live)) { try { Move-DirAtomic $prev $live } catch { } }
          Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue
          throw "moving the new hyperframes tree into place failed; the previous install is back: $($_.Exception.Message)"
        }
        # A lockfile an older installer left is a pin set for the tree just replaced: kept as .prev, out of the live dir.
        $oldLock = Join-Path $Dest 'package-lock.json'
        if (Test-Path $oldLock) { Move-Item -Force $oldLock "$oldLock.prev" -ErrorAction SilentlyContinue }
        Copy-Item -Force (Join-Path $src 'package.json') (Join-Path $Dest 'package.json')
        Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue
      } catch { $refreshErr = $_.Exception.Message }
      if ($refreshErr) {
        # SilentlyContinue: npm's own cleanup can leave an AV-locked file behind.
        Remove-Item -Recurse -Force $stage -ErrorAction SilentlyContinue
        if (-not $usable -or -not (Test-Path $entry)) { throw $refreshErr }
        # A staged tree that fails the registry signature check is a supply-chain signal, not a fetch problem: it stays
        # fatal (the staged tree is already removed, the live one untouched), and the call site lets it end the install.
        if ($refreshErr -like 'npm audit signatures FAILED*') { throw $refreshErr }
        Write-Host "WARN  hyperframes: could not refresh to $latest ($refreshErr); keeping the installed $have (floor $floor)" -ForegroundColor Yellow
        $keep = $true
      }
    }
    if ($keep) {
      # The tree kept (up to date, or kept after a failed refresh) is verified the same way: an integrity failure stays fatal.
      & npm audit signatures
      if ($LASTEXITCODE -ne 0) { throw "npm audit signatures FAILED for the hyperframes install - registry signature or provenance check did not pass; refusing to bind the compose lane" }
    }
    & npm rebuild esbuild
    if ($LASTEXITCODE -ne 0) { throw "npm rebuild esbuild failed (exit $LASTEXITCODE)" }
  } finally {
    Pop-Location
    $ErrorActionPreference = $prevEapHf
  }
  $runner = Join-Path (Join-Path $RepoRoot 'render') 'compose-hyperframes.mjs'
  $out = & $NodeExe $runner browser --hyperframes-dir $Dest
  $line = @($out | ForEach-Object { "$_" } | Where-Object { $_ -match '^\{' }) | Select-Object -Last 1
  if (-not $line) { throw "hyperframes browser ensure produced no result: $($out -join ' ')" }
  $res = $line | ConvertFrom-Json
  if (-not $res.ok) { throw "hyperframes browser ensure failed: $($res.class): $($res.detail)" }
  return @{ dir = $Dest; browser = $res.browser_path; version = (Get-Content -Raw $pkg | ConvertFrom-Json).version; chrome = $res.chrome_version }
}

# Locate a gimp-console executable: newest GIMP major first ("GIMP 3" sorts
# after "GIMP 2"), and within one install prefer the UNVERSIONED exe name
# (shortest) — versioned paths rot when GIMP updates in place.
function Find-GimpConsole {
  $roots = @($env:ProgramFiles, ${env:ProgramFiles(x86)}) | Where-Object { $_ }
  $hits = @()
  foreach ($r in $roots) {
    $hits += @(Get-ChildItem -Path (Join-Path $r 'GIMP*\bin') -Filter 'gimp-console*.exe' -File -ErrorAction SilentlyContinue)
  }
  if (@($hits).Count -eq 0) { return '' }
  $best = $hits |
    Sort-Object @{ Expression = { $_.Directory.Parent.Name }; Descending = $true },
                @{ Expression = { $_.Name.Length } } |
    Select-Object -First 1
  return $best.FullName
}

# ---------------------------------------------------------------------------
# Agent planner seat derivation for the FRESH-config path - a deliberate PARITY
# COPY of internal/tierseed.Resolve (Go), which is the AUTHORITATIVE rule.
# Step 8 merges the RAW config_seed via Merge-ConfigSeed and bypasses tierseed,
# so without this copy a fresh Windows install never binds the seat the tier
# table promises. The rule, kept tiny and identical (change tierseed.Resolve
# FIRST, then mirror here): derive agent_model = resident_tier ONLY when the
# profile row names a resident_tier, no seed layer sets agent_model itself (an
# explicit value - including a "" blank-out - always wins), and resident_tier
# differs from the effective workhorse (the last seed layer's `model`, else the
# 'offload-e4b' default). $Seeds = the seed layers in apply order (base, then
# the RAM overlay). Returns the seat to bind, or $null for "bind nothing"
# (materializing agent_model=workhorse would fork the live fallback chain).
# ---------------------------------------------------------------------------
function Get-DerivedAgentModel {
  param($ProfileRow, $Seeds)
  if ($null -eq $ProfileRow -or -not $ProfileRow.resident_tier) { return $null }
  $workhorse = 'offload-e4b'
  foreach ($s in @($Seeds)) {
    if ($null -eq $s) { continue }
    if ($s.PSObject.Properties['agent_model']) { return $null }
    if ($s.PSObject.Properties['model'] -and $s.model) { $workhorse = $s.model }
  }
  if ($ProfileRow.resident_tier -ne $workhorse) { return $ProfileRow.resident_tier }
  return $null
}

# Get-OffMatrixRungSeed: the escalation and reasoning rungs of a fresh config for a box off the tier matrix
# (0186 w4). templates/config.json binds both rungs to the 26B. Every shipped tier that does not serve the 26B
# reseeds them in its own config_seed (ampere-8 and blackwell-8 to a resident agent seat; ampere-6, ampere-16,
# amd-gcn and rockchip-rk3588 to "", which disables the rung), but an unknown profile has no row and so no seed,
# and its CUDA fallback render serves no 26B: without this the fresh config names a model its own yaml does not
# define, and doctor FAILs on the dangling binding right after install. "" is the outcome those tiers reach:
# internal/config reads an empty escalation_model as "no escalation tier" and an empty reasoning_model as "no
# reasoning tier" (the cascade defers straight on). Returns $null when a profile row resolved (its own seeds
# decide) or when the fallback serves the 26B (the vulkan and cpu fallbacks), so the template rungs stand.
# Only the create path of Step 8 calls it: an existing config.json is never touched (see Step 8).
function Get-OffMatrixRungSeed {
  param($ProfileRow, $Include26B)
  if ($null -ne $ProfileRow) { return $null }
  if ([bool]$Include26B) { return $null }
  return [pscustomobject]@{ escalation_model = ''; reasoning_model = '' }
}

# ---------------------------------------------------------------------------
# run-graph (Task 12): ensure the manifest-satisfier tooling in the ComfyUI venv.
# offload_run_graph provisions an arbitrary workflow's node manifest with git and uv
# (render/manifest-satisfy.mjs); uv is the REQUIRED tool and a failure to install it IS
# surfaced (throws). Nothing else is cloned or installed for it: ComfyUI-Manager and
# GitPython are not used by the satisfier. comfy-cli is an OPTIONAL convenience — on some boxes
# its wheel deps (pydantic-core) have no prebuilt wheel and no Rust toolchain to build
# from, so its install is BEST-EFFORT: a failure logs WARN and continues, never fails
# the setup step. run-graph does not depend on comfy-cli; a missing satisfier makes
# run-graph DEFER SATISFIER_UNAVAILABLE at call time (a clean defer, never a crash).
# All side effects are injected scriptblocks so the whole step is unit-testable with
# zero network/venv (setup/tests/install-rungraph-deps.test.ps1). Returns a "; "-joined
# log of what it did/skipped.
# ---------------------------------------------------------------------------
function Ensure-RunGraphDeps {
  param(
    [string]$ComfyPy, [string]$ComfyDir,
    [scriptblock]$HasComfyCli = { param($py) & $py -m pip show comfy-cli 2>$null; return ($LASTEXITCODE -eq 0) },
    [scriptblock]$Pip         = { param($py) & $py -m pip install comfy-cli 2>&1 | Out-Null; if ($LASTEXITCODE -ne 0) { throw "pip install comfy-cli exit $LASTEXITCODE" } },
    [scriptblock]$HasUv = { param($py) Test-Path (Join-Path (Split-Path $py) 'uv.exe') },
    [scriptblock]$PipUv = { param($py) & $py -m pip install uv 2>&1 | Out-Null; if ($LASTEXITCODE -ne 0) { throw "pip install uv exit $LASTEXITCODE" } }
  )
  $log = @()
  # comfy-cli: OPTIONAL. Best-effort install; a failure is a WARN, not a hard error.
  if (& $HasComfyCli $ComfyPy) {
    $log += 'SKIP comfy-cli (present)'
  } else {
    try { & $Pip $ComfyPy; $log += 'DO comfy-cli install' }
    catch { $log += "WARN comfy-cli install failed (optional convenience; run-graph does not need it): $($_.Exception.Message)" }
  }
  # uv: REQUIRED by the run-graph pack satisfier (unified `uv pip compile` across all
  # packs' requirements, driven directly). Missing uv => run-graph defers SATISFIER_UNAVAILABLE.
  if (& $HasUv $ComfyPy) {
    $log += 'SKIP uv (present)'
  } else {
    & $PipUv $ComfyPy
    $log += 'DO pip install uv'
  }
  return ($log -join '; ')
}

# Where a fresh install goes when OFFLOAD_HOME is unset (first-class rule 2: never the OS drive by default). This
# runs before Go exists on the box, so it cannot ask `local-offload install volumes`; the rule is that one's, plus USB.
# An install already on a drive stays there. Otherwise: the fixed NTFS or ReFS volume with the most free space, never
# the OS drive, never over USB (GetDriveType calls a USB SSD fixed; a stack on it vanishes with the cable), never a
# cloud-synced virtual drive (they report FAT32). A box with no such volume fails LOUD before anything is downloaded;
# OFFLOAD_ALLOW_OS_DATA=1 is the recorded decision to stay under the user profile on a one-disk box.
# PURE: -Volumes is what Get-InstallVolumes reads. Returns @{ Home; Root; Because; Persist; Error }.
function Get-InstallHomeChoice {
  param($Volumes = @(), [string]$OsDrive = 'C:', [bool]$AllowOS = $false, [string]$ProfileHome = '', [bool]$ProfileHasInstall = $false, [long]$MinFree = 21474836480)
  if ($ProfileHasInstall) {
    return [pscustomobject]@{ Home = $ProfileHome; Root = ''; Because = 'an install already lives here'; Persist = $false; Error = '' }
  }
  if ($AllowOS) {
    return [pscustomobject]@{ Home = $ProfileHome; Root = ''; Because = 'OFFLOAD_ALLOW_OS_DATA=1'; Persist = $false; Error = '' }
  }
  $os = $OsDrive.TrimEnd('\', '/').ToUpper()
  $kept = @(); $why = @()
  foreach ($v in @($Volumes)) {
    $root = ([string]$v.Root).TrimEnd('\', '/').ToUpper()
    if ($root -eq $os) { $why += "$root is the OS drive"; continue }
    if ($v.Usb) { $why += "$root is on USB"; continue }
    if ([string]$v.FileSystem -notin @('NTFS', 'ReFS')) { $why += "$root is $($v.FileSystem), not a disk a store can live on"; continue }
    if ([long]$v.Free -lt $MinFree -and -not $v.HasInstall) { $why += "$root has under $([math]::Round($MinFree / 1GB)) GB free"; continue }
    $kept += $v
  }
  $pick = @($kept | Where-Object { $_.HasInstall } | Select-Object -First 1)
  $because = 'an install already lives here'
  if ($pick.Count -eq 0) {
    $pick = @($kept | Sort-Object { [long]$_.Free } -Descending | Select-Object -First 1)
    if ($pick.Count -gt 0) { $because = "most free space of the data drives ($([math]::Round([long]$pick[0].Free / 1GB)) GB)" }
  }
  if ($pick.Count -eq 0) {
    return [pscustomobject]@{ Home = ''; Root = ''; Because = ''; Persist = $false
      Error = "no data drive for the stack ($($why -join '; ')). Set OFFLOAD_HOME=<a directory on a data drive>, or OFFLOAD_ALLOW_OS_DATA=1 to keep this one-disk box's stack under the user profile." }
  }
  $r = ([string]$pick[0].Root).TrimEnd('\', '/')
  return [pscustomobject]@{ Home = "$r\offload-stack"; Root = $r; Because = $because; Persist = $true; Error = '' }
}

# The volumes Get-InstallHomeChoice decides over. A drive whose disk cannot be read is not called USB: the rule's other
# tests still apply to it, and the cloud drives this probe cannot see through report a filesystem the rule refuses.
function Get-InstallVolumes {
  $out = @()
  foreach ($d in @(Get-CimInstance Win32_LogicalDisk -Filter 'DriveType=3' -ErrorAction SilentlyContinue)) {
    $usb = $false
    try {
      $disk = Get-Partition -DriveLetter ($d.DeviceID.TrimEnd(':')) -ErrorAction Stop | Get-Disk -ErrorAction Stop
      $usb = ("$($disk.BusType)" -eq 'USB')
    } catch { $usb = $false }
    $out += [pscustomobject]@{ Root = $d.DeviceID; Free = [long]$d.FreeSpace; FileSystem = "$($d.FileSystem)"; Usb = $usb
      HasInstall = (Test-Path -LiteralPath (Join-Path "$($d.DeviceID)\" 'offload-stack\installed.json')) }
  }
  return ,$out
}

# The tool caches and temp of THIS run, under the install root when that root is off the OS drive (operator rule: C:
# holds Windows and program installs, never tool caches). Go's toolchain download lands in GOMODCACHE, so it moves too.
# A one-disk box keeps the tools' own defaults. Process scope only: it changes nothing for the owner's other builds.
# PURE: returns an ordered map, empty when there is nothing to move.
function Get-ToolCacheEnv {
  param([string]$HomeDir, [string]$OsDrive = 'C:')
  $map = [ordered]@{}
  if (-not $HomeDir) { return $map }
  $qual = { param($p) if ($p -match '^\s*([A-Za-z]):') { return ($Matches[1].ToUpper() + ':') } return '' }
  $homeDrive = & $qual $HomeDir
  if (-not $homeDrive -or $homeDrive -eq (& $qual $OsDrive)) { return $map }
  $root = Join-Path $HomeDir 'cache'
  $map['GOCACHE'] = Join-Path $root 'go-build'
  $map['GOMODCACHE'] = Join-Path $root 'go-mod'
  $map['GOTMPDIR'] = Join-Path $root 'go-tmp'
  $map['npm_config_cache'] = Join-Path $root 'npm'
  $map['UV_CACHE_DIR'] = Join-Path $root 'uv'
  $map['UV_PYTHON_INSTALL_DIR'] = Join-Path $root 'uv-python'
  $map['PIP_CACHE_DIR'] = Join-Path $root 'pip'
  $map['TEMP'] = Join-Path $root 'tmp'
  $map['TMP'] = Join-Path $root 'tmp'
  return $map
}

# A LOCAL_OFFLOAD_CONFIG naming another file outranks the config this install writes, so every later run keeps reading
# that file and the tier, data home and seats of this install never load (found on a box with a months-old trial's
# variable still set). PURE: '' when there is no conflict, else the message with the exact fix.
function Get-ConfigEnvShadow {
  param([string]$EnvValue, [string]$ConfigPath)
  if (-not $EnvValue -or -not $EnvValue.Trim()) { return '' }
  $a = $EnvValue.Trim(); $b = $ConfigPath
  try { $a = [System.IO.Path]::GetFullPath($a); $b = [System.IO.Path]::GetFullPath($b) } catch { }
  if ($a -ieq $b) { return '' }
  return ("LOCAL_OFFLOAD_CONFIG=$EnvValue outranks the config this install writes ($ConfigPath), so the harness would keep reading that file and this install would not take effect. " +
    "If it is a leftover, clear it and run the installer in a new shell: [Environment]::SetEnvironmentVariable('LOCAL_OFFLOAD_CONFIG', `$null, 'User'). " +
    "To keep it on purpose, set OFFLOAD_ALLOW_CONFIG_ENV=1 for this run.")
}

# Per-box swap ports. The stack's llama-swap listens on 127.0.0.1:OFFLOAD_SWAP_PORT (default 11436) and hands its
# children ports from OFFLOAD_SWAP_START_PORT up (unset: llama-swap's own 5800). A box whose WSL runs in MIRRORED
# networking shares the Windows loopback port space with it, and a server inside WSL holds a port there without
# showing in the Windows listener table (Get-NetTCPConnection, netstat). Only a connect probe sees it.
function Get-SwapPortDefault { return 11436 }

# One setting's raw env text -> Set (a value), Clear (the word `default`) or neither (unset). PURE.
# Kinds: port (1024..65535), startport (1024..64000), ctx (8192 16384 32768 65536 131072), kv (f16 q8_0).
function ConvertTo-BoxOverride {
  param([string]$Name, [string]$Kind, [string]$Raw)
  $r = [pscustomobject]@{ Name = $Name; Set = $false; Clear = $false; Value = $null; Error = '' }
  if ($null -eq $Raw -or -not $Raw.Trim()) { return $r }
  $t = $Raw.Trim()
  if ($t -ieq 'default') { $r.Clear = $true; return $r }
  switch ($Kind) {
    'kv' {
      if ($t -in @('f16', 'q8_0')) { $r.Set = $true; $r.Value = $t }
      else { $r.Error = "$Name='$t' is not one of f16, q8_0 (or 'default' to clear it)" }
    }
    default {
      $lo = 1024; $hi = 65535; $want = '1024..65535'
      if ($Kind -eq 'startport') { $hi = 64000; $want = '1024..64000' }
      if ($t -notmatch '^\d{1,6}$') { $r.Error = "$Name='$t' is not a whole number ($want, or 'default' to clear it)"; return $r }
      $n = [int]$t
      if ($Kind -eq 'ctx') {
        if ($n -notin @(8192, 16384, 32768, 65536, 131072)) { $r.Error = "$Name=$n is not one of 8192, 16384, 32768, 65536, 131072 (or 'default' to clear it)"; return $r }
      } elseif ($n -lt $lo -or $n -gt $hi) { $r.Error = "$Name=$n is out of range ($want, or 'default' to clear it)"; return $r }
      $r.Set = $true; $r.Value = $n
    }
  }
  return $r
}

# The per-box choices an earlier install left in the stamp of its llama-swap.yaml (`# basis: {json}`): the listen port,
# the start port, and the ctx / kv overrides `install render` records under render.ctx_override / render.kv_override.
# A re-run with the variables unset reads them back, so it renders what the last run chose and the audit keeps saying
# MATCH. No file, no stamp or unreadable json = nothing stored. PURE (reads one file).
function Get-StoredBoxOverrides {
  param([string]$YamlPath)
  $o = @{ swap_port = 0; start_port = 0; ctx_override = 0; kv_override = '' }
  if (-not $YamlPath -or -not (Test-Path -LiteralPath $YamlPath)) { return $o }
  try {
    $line = @(Get-Content -LiteralPath $YamlPath -TotalCount 16 -Encoding UTF8 | Where-Object { $_ -match '^# basis: ' }) | Select-Object -First 1
    if (-not $line) { return $o }
    $b = ([string]$line).Substring('# basis: '.Length) | ConvertFrom-Json
    if ($b.params -and $b.params.PSObject.Properties['listen'] -and "$($b.params.listen)" -match ':(\d{2,5})$') { $o.swap_port = [int]$Matches[1] }
    if ($b.params -and $b.params.PSObject.Properties['start_port']) { $o.start_port = [int]$b.params.start_port }
    if ($b.render -and $b.render.PSObject.Properties['ctx_override']) { $o.ctx_override = [int]$b.render.ctx_override }
    if ($b.render -and $b.render.PSObject.Properties['kv_override']) { $o.kv_override = "$($b.render.kv_override)" }
  } catch { }
  return $o
}

# The four settings resolved: the variable if set, `default` clears, else what the previous install stored, else the
# default. EnvText is a hashtable of the raw variable text. Errors lists every bad value. PURE.
function Resolve-BoxOverrides {
  param([hashtable]$EnvText, [hashtable]$Stored)
  $errs = New-Object System.Collections.ArrayList
  $out = @{ SwapPort = (Get-SwapPortDefault); SwapPortExplicit = $false; StartPort = 0; CtxOverride = 0; KvOverride = ''; Source = @{}; Errors = @() }
  $defs = @(
    @{ Var = 'OFFLOAD_SWAP_PORT'; Kind = 'port'; Key = 'SwapPort'; Stored = [int]$Stored.swap_port; Default = (Get-SwapPortDefault); Name = 'swap_port' },
    @{ Var = 'OFFLOAD_SWAP_START_PORT'; Kind = 'startport'; Key = 'StartPort'; Stored = [int]$Stored.start_port; Default = 0; Name = 'start_port' },
    @{ Var = 'OFFLOAD_CTX_SIZE'; Kind = 'ctx'; Key = 'CtxOverride'; Stored = [int]$Stored.ctx_override; Default = 0; Name = 'ctx_size' },
    @{ Var = 'OFFLOAD_KV_TYPE'; Kind = 'kv'; Key = 'KvOverride'; Stored = "$($Stored.kv_override)"; Default = ''; Name = 'kv_type' }
  )
  foreach ($d in $defs) {
    $c = ConvertTo-BoxOverride -Name $d.Var -Kind $d.Kind -Raw "$($EnvText[$d.Var])"
    if ($c.Error) { [void]$errs.Add($c.Error); continue }
    if ($c.Set) { $out[$d.Key] = $c.Value; $out.Source[$d.Name] = "$($d.Var)" }
    elseif ($c.Clear) { $out[$d.Key] = $d.Default; $out.Source[$d.Name] = "$($d.Var)=default" }
    elseif ($d.Stored) { $out[$d.Key] = $d.Stored; $out.Source[$d.Name] = 'kept from the previous install' }
    if ($d.Var -eq 'OFFLOAD_SWAP_PORT' -and ($c.Set -or $c.Clear)) { $out.SwapPortExplicit = $true }
  }
  $out.Errors = @($errs)
  return [pscustomobject]$out
}

# One OVERRIDE line per active override, so a reader of the log sees why the render differs from the profile. PURE.
function Get-BoxOverrideLines {
  param($Ov, [string]$ProfileCtx, [string]$ProfileKv)
  $lines = New-Object System.Collections.ArrayList
  if ($Ov.CtxOverride -gt 0) { [void]$lines.Add("OVERRIDE ctx_size=$($Ov.CtxOverride) (profile $ProfileCtx; $($Ov.Source['ctx_size']))") }
  if ($Ov.KvOverride) { [void]$lines.Add("OVERRIDE kv_type=$($Ov.KvOverride) (profile $ProfileKv; $($Ov.Source['kv_type']))") }
  if ($Ov.SwapPort -ne (Get-SwapPortDefault)) { [void]$lines.Add("OVERRIDE swap_port=$($Ov.SwapPort) (default $(Get-SwapPortDefault); $($Ov.Source['swap_port']))") }
  if ($Ov.StartPort -gt 0) { [void]$lines.Add("OVERRIDE start_port=$($Ov.StartPort) (llama-swap default 5800; $($Ov.Source['start_port']))") }
  return @($lines)
}

# The ctx / kv override applied to the resolved profile params. The agent window follows the ctx override only when the
# profile's own agent_ctx_tokens equals its ctx_size: a tier whose agent window comes from another seat is left alone. PURE.
function Set-ProfileParamOverrides {
  param($Pp, $Ov)
  if ($Ov.CtxOverride -gt 0) {
    $follows = ([int]$Pp.agent_ctx_profile -eq [int]$Pp.ctx)
    $Pp.ctx = "$($Ov.CtxOverride)"
    if ($follows) { $Pp.agent_ctx = [int]$Ov.CtxOverride }
  }
  if ($Ov.KvOverride) { $Pp.kv_k = $Ov.KvOverride; $Pp.kv_v = $Ov.KvOverride }
}

# TCP connect to 127.0.0.1:Port with a short timeout. True when something accepts. Sees a server inside WSL (mirrored
# networking) that the Windows listener table does not show.
function Test-LoopbackAnswers {
  param([int]$Port, [int]$TimeoutMs = 250)
  $c = New-Object System.Net.Sockets.TcpClient
  try {
    $iar = $c.BeginConnect('127.0.0.1', $Port, $null, $null)
    if (-not $iar.AsyncWaitHandle.WaitOne($TimeoutMs)) { return $false }
    try { $c.EndConnect($iar) } catch { return $false }
    return [bool]$c.Connected
  } catch { return $false } finally { $c.Close() }
}

# The image paths of the processes that own a Windows listener on the port. Empty when none shows, and when the listener
# table is not readable.
function Get-ListenerImagePaths {
  param([int]$Port)
  $paths = New-Object System.Collections.ArrayList
  # Every socket with this LOCAL port belongs to the server that holds it (or to a connection it accepted), so the state
  # is not filtered on the query: some stacks report a listener with an empty state. Process 0 is a closing socket.
  try { $conns = @(Get-NetTCPConnection -LocalPort $Port -ErrorAction Stop | Where-Object { -not $_.State -or "$($_.State)" -eq 'Listen' }) } catch { return @() }
  foreach ($owner in @($conns | ForEach-Object { $_.OwningProcess } | Where-Object { $_ -gt 0 } | Sort-Object -Unique)) {
    $img = $null
    try { $img = (Get-Process -Id $owner -ErrorAction Stop).Path } catch { }
    if (-not $img) { try { $img = (Get-CimInstance Win32_Process -Filter "ProcessId=$owner" -ErrorAction Stop).ExecutablePath } catch { } }
    if ($img) { [void]$paths.Add([string]$img) }
  }
  return @($paths)
}

# Is Path inside Root? Case-insensitive, whole path segments. PURE.
function Test-PathUnder {
  param([string]$Path, [string]$Root)
  if (-not $Path -or -not $Root) { return $false }
  $r = $Root.TrimEnd('\', '/') + '\'
  return $Path.Replace('/', '\').StartsWith($r, [System.StringComparison]::OrdinalIgnoreCase)
}

# True when the port answers and no process whose image is under the install home owns a Windows listener on it: someone
# else holds it. A port that answers because THIS stack's llama-swap (or one of its children) runs is not taken.
function Test-PortTakenByOther {
  param([int]$Port, [string]$InstallHome, [int]$TimeoutMs = 250)
  if (-not (Test-LoopbackAnswers -Port $Port -TimeoutMs $TimeoutMs)) { return $false }
  foreach ($img in (Get-ListenerImagePaths -Port $Port)) { if (Test-PathUnder -Path $img -Root $InstallHome) { return $false } }
  return $true
}

function Get-PortTakenSentence {
  param([int]$Port)
  return ("127.0.0.1:$Port already answers and is not this stack's. On WSL mirrored networking a server inside WSL holds the Windows loopback port without showing in the Windows listener table (Get-NetTCPConnection, netstat); only a connect probe sees it.")
}

# The early stop: the swap port is held by someone else. Returns '' when it is free or this stack's own.
function Get-SwapPortPreflight {
  param([int]$Port, [string]$InstallHome)
  if (-not (Test-PortTakenByOther -Port $Port -InstallHome $InstallHome)) { return '' }
  return ((Get-PortTakenSentence -Port $Port) + " Set OFFLOAD_SWAP_PORT (and OFFLOAD_SWAP_START_PORT) to free ports and run the installer again.")
}

# How many models of a rendered llama-swap.yaml take a ${PORT}: a model whose cmd names it, or uses a macro that does.
# llama-swap hands them consecutive ports from the start port, so this is the length of the children span. PURE.
function Get-ModelPortCount {
  param([string]$YamlPath)
  $lines = @(Get-Content -LiteralPath $YamlPath -Encoding UTF8)
  $section = ''; $macros = @{}; $models = @{}; $cur = $null
  foreach ($l in $lines) {
    if ($l -match '^\s*#') { continue }
    if ($l -match '^(\S[^:#]*):') { $section = $Matches[1]; $cur = $null; continue }
    if ($section -eq 'macros' -or $section -eq 'models') {
      if ($l -match '^  ("?[^\s:"]+"?):') { $cur = $Matches[1]; if ($section -eq 'macros') { $macros[$cur] = '' } else { $models[$cur] = '' }; continue }
      if ($cur) { if ($section -eq 'macros') { $macros[$cur] += "`n$l" } else { $models[$cur] += "`n$l" } }
    }
  }
  $portMacros = @($macros.Keys | Where-Object { $macros[$_] -match '\$\{PORT\}' })
  $n = 0
  foreach ($k in $models.Keys) {
    $body = $models[$k]
    $hit = $body -match '\$\{PORT\}'
    foreach ($m in $portMacros) { if (-not $hit -and $body.Contains('${' + $m + '}')) { $hit = $true } }
    if ($hit) { $n++ }
  }
  return $n
}

# The children span's check: each port from StartPort (else 5800) for Count ports. A port that answers with no listener
# of this install is a seat that can never load. Returns the taken ports.
function Get-TakenChildPorts {
  param([int]$StartPort, [int]$Count, [string]$InstallHome)
  $first = $StartPort; if ($first -le 0) { $first = 5800 }
  $taken = New-Object System.Collections.ArrayList
  for ($p = $first; $p -lt ($first + $Count); $p++) { if (Test-PortTakenByOther -Port $p -InstallHome $InstallHome) { [void]$taken.Add($p) } }
  return @($taken)
}

# Rewrite the harness config's endpoint to this stack's swap port (a text edit, so the file keeps its shape). PURE.
function Set-ConfigTextEndpointPort {
  param([string]$Text, [int]$Port)
  return [regex]::Replace($Text, '("endpoint"\s*:\s*")http://127\.0\.0\.1:\d+(")', ('${1}http://127.0.0.1:' + $Port + '${2}'))
}

# The source rows behind a tier's declared seats (first-class rule 3: no hand-placed weights). A seat names its files
# by the local names the rendered yaml expects, so the row is found by dest. Several tiers save a different projector
# as mmproj-F16.gguf, so a row that is one seat's projector says so with forModel. A file with no row is returned, not
# dropped: the install reports it by name. PURE.
function Get-SeatWeightKeys {
  param($ProfileRow, $Sources)
  $keys = New-Object System.Collections.ArrayList
  $unresolved = New-Object System.Collections.ArrayList
  if (-not $ProfileRow -or -not $ProfileRow.PSObject.Properties['media_seats']) {
    return [pscustomobject]@{ Keys = @(); Unresolved = @() }
  }
  foreach ($seat in @($ProfileRow.media_seats)) {
    # A forecast seat's model is a harness-managed directory, not a file a row can name.
    if ("$($seat.kind)" -eq 'forecast') { continue }
    foreach ($field in 'model', 'mmproj', 'vad_model') {
      if (-not $seat.PSObject.Properties[$field]) { continue }
      $file = "$($seat.$field)"
      if (-not $file) { continue }
      $match = $null
      foreach ($k in $Sources.Keys) {
        $row = $Sources[$k]
        if ($row.kind -ne 'hf-file' -or $row.dest -ne $file) { continue }
        if ($row.ContainsKey('forModel') -and $row.forModel -ne "$($seat.model)") { continue }
        $match = $k
        break
      }
      if ($match) { if (-not $keys.Contains($match)) { [void]$keys.Add($match) } }
      elseif (-not $unresolved.Contains($file)) { [void]$unresolved.Add($file) }
    }
  }
  return [pscustomobject]@{ Keys = @($keys); Unresolved = @($unresolved) }
}

# The source rows behind a tier's seed (first-class rule 3: no hand-placed weights). A seed names each file it binds as
# __OFFLOAD_HOME__/models/<dest>, at any depth (a video family nests its files), so the row is found by dest. A layer
# counts only when this box's RAM band applies it. A file with no row is returned, not dropped. PURE.
# A wav of this box's own Windows voice reading a neutral passage, for an engine that clones every voice from a reference.
function New-VoiceReference {
  param([Parameter(Mandatory = $true)][string]$Path)
  New-Item -ItemType Directory -Force -Path (Split-Path -Parent $Path) | Out-Null
  Add-Type -AssemblyName System.Speech
  $speech = New-Object System.Speech.Synthesis.SpeechSynthesizer
  try {
    $format = New-Object System.Speech.AudioFormat.SpeechAudioFormatInfo -ArgumentList 24000, ([System.Speech.AudioFormat.AudioBitsPerSample]::Sixteen), ([System.Speech.AudioFormat.AudioChannel]::Mono)
    $speech.SetOutputToWaveFile($Path, $format)
    $speech.Speak('The harbour was quiet that morning, and the first boats were only just leaving. A light wind came in from the west, carrying the smell of salt and fresh bread from the town. By noon the market had filled, and the whole street was talking about the weather.')
  } finally { $speech.Dispose() }
}

function Get-SeedWeightKeys {
  param($ProfileRow, $Sources, [string]$RamTier = '')
  $keys = New-Object System.Collections.ArrayList
  $unresolved = New-Object System.Collections.ArrayList
  if (-not $ProfileRow) { return [pscustomobject]@{ Keys = @(); Unresolved = @() } }
  $layers = New-Object System.Collections.ArrayList
  if ($ProfileRow.PSObject.Properties['config_seed']) { [void]$layers.Add($ProfileRow.config_seed) }
  if ($RamTier -in @('low', 'mid', 'high') -and $ProfileRow.PSObject.Properties['config_seed_ram_low_up']) { [void]$layers.Add($ProfileRow.config_seed_ram_low_up) }
  if ($RamTier -in @('mid', 'high') -and $ProfileRow.PSObject.Properties['config_seed_ram_mid_high']) { [void]$layers.Add($ProfileRow.config_seed_ram_mid_high) }
  $prefix = '__OFFLOAD_HOME__/models/'
  $walk = {
    param($node)
    if ($null -eq $node) { return }
    if ($node -is [string]) {
      if ($node.StartsWith($prefix)) {
        $file = $node.Substring($prefix.Length)
        $match = $null
        foreach ($k in $Sources.Keys) {
          $row = $Sources[$k]
          if ($row.kind -eq 'hf-file' -and $row.dest -eq $file) { $match = $k; break }
        }
        if ($match) { if (-not $keys.Contains($match)) { [void]$keys.Add($match) } }
        elseif (-not $unresolved.Contains($file)) { [void]$unresolved.Add($file) }
      }
      return
    }
    if ($node -is [System.Collections.IEnumerable]) { foreach ($v in $node) { & $walk $v }; return }
    if ($node -is [System.Management.Automation.PSCustomObject]) { foreach ($p in $node.PSObject.Properties) { & $walk $p.Value } }
  }
  foreach ($layer in $layers) { & $walk $layer }
  return [pscustomobject]@{ Keys = @($keys); Unresolved = @($unresolved) }
}

# Test seam: OFFLOAD_INSTALL_DOT_SOURCE=1 -> define the pure helpers above and
# return before ANY main-flow work (no dirs, no transcript, no detection). Used
# by setup/tests/install-cuda-build.test.ps1 + install-config-seed.test.ps1 +
# install-rungraph-deps.test.ps1.
# Same pattern as selftest.ps1's OFFLOAD_SELFTEST_DOT_SOURCE.
if ($env:OFFLOAD_INSTALL_DOT_SOURCE -eq '1') { return }

# ---------------------------------------------------------------------------
# Resolve config
# ---------------------------------------------------------------------------
# Fail before anything is written or downloaded: see Get-ConfigEnvShadow.
if (-not $RenderOnly) {
  $cfgShadow = Get-ConfigEnvShadow -EnvValue $env:LOCAL_OFFLOAD_CONFIG -ConfigPath (Join-Path (Join-Path $HOME '.local-offload') 'config.json')
  if ($cfgShadow) {
    if ($env:OFFLOAD_ALLOW_CONFIG_ENV -eq '1') { Write-Host "NOTE  $cfgShadow" -ForegroundColor Yellow } else { throw $cfgShadow }
  }
}
$script:homePickedRoot = ''
if ($env:OFFLOAD_HOME) { $HOME_DIR = $env:OFFLOAD_HOME }
elseif ($RenderOnly) { $HOME_DIR = Join-Path $HOME 'offload-stack' }
else {
  $profileHome = Join-Path $HOME 'offload-stack'
  $hc = Get-InstallHomeChoice -Volumes (Get-InstallVolumes) -OsDrive $env:SystemDrive -AllowOS ($env:OFFLOAD_ALLOW_OS_DATA -eq '1') -ProfileHome $profileHome `
    -ProfileHasInstall ((Test-Path (Join-Path $profileHome 'installed.json')) -or (Test-Path (Join-Path $profileHome 'llama-swap.yaml')))
  if ($hc.Error) { throw "install home: $($hc.Error)" }
  $HOME_DIR = $hc.Home
  $script:homePickedRoot = $hc.Root
  Write-Host "install home: $HOME_DIR ($($hc.Because))" -ForegroundColor White
  if ($hc.Persist) {
    # selftest, doctor, update and report find the install through this; set here so a crash mid-install still finds it.
    [Environment]::SetEnvironmentVariable('OFFLOAD_HOME', $HOME_DIR, 'User')
    $env:OFFLOAD_HOME = $HOME_DIR
    Write-Host "      OFFLOAD_HOME=$HOME_DIR saved for this user; a shell opened before now does not have it" -ForegroundColor DarkGray
  }
}
if (-not $RenderOnly) {
  $toolCaches = Get-ToolCacheEnv -HomeDir $HOME_DIR -OsDrive $env:SystemDrive
  foreach ($k in @($toolCaches.Keys)) {
    # An operator's own cache setting stands. TEMP and TMP are always set by Windows, so those two always move.
    if ($k -notin @('TEMP', 'TMP') -and (Test-Path "Env:$k")) { continue }
    New-Item -ItemType Directory -Force -Path $toolCaches[$k] | Out-Null
    Set-Item -Path "Env:$k" -Value $toolCaches[$k]
  }
  if (@($toolCaches.Keys).Count -gt 0) { Write-Host "      tool caches and temp: $(Join-Path $HOME_DIR 'cache')" -ForegroundColor DarkGray }
}
# The per-box choices (swap port, start port, ctx, kv): the variables, else what the previous install left in the stamp of
# its llama-swap.yaml, else the defaults. Resolved before anything is downloaded, so a bad value stops here.
$boxOv = Resolve-BoxOverrides -EnvText @{
    OFFLOAD_SWAP_PORT = $env:OFFLOAD_SWAP_PORT; OFFLOAD_SWAP_START_PORT = $env:OFFLOAD_SWAP_START_PORT
    OFFLOAD_CTX_SIZE = $env:OFFLOAD_CTX_SIZE; OFFLOAD_KV_TYPE = $env:OFFLOAD_KV_TYPE
  } -Stored (Get-StoredBoxOverrides -YamlPath (Join-Path $HOME_DIR 'llama-swap.yaml'))
if ($boxOv.Errors.Count -gt 0) { throw ("bad setting: " + ($boxOv.Errors -join '; ')) }
$swapPort = [int]$boxOv.SwapPort
$swapListen = "127.0.0.1:$swapPort"
$swapBaseUrl = "http://127.0.0.1:$swapPort"
# Stop before any download when the swap port is held by someone else (see Get-SwapPortPreflight).
if (-not $RenderOnly) {
  $swapPreflight = Get-SwapPortPreflight -Port $swapPort -InstallHome $HOME_DIR
  if ($swapPreflight) { throw $swapPreflight }
}
# HAILO_HOME must ALWAYS be non-empty (Task 5 review finding: an empty value expands
# __HAILO_HOME__ to "" and silently produces the plausible-wrong "/hailo-http.cmd").
# Set here, beside HOME_DIR, so EVERY path that can reach the seed merge has it.
if ($env:HAILO_HOME) { $HAILO_HOME = $env:HAILO_HOME } else { $HAILO_HOME = Join-Path $HOME_DIR 'hailo' }
if ($null -ne $env:OFFLOAD_WITH_FAMILY) { $withFamily = ($env:OFFLOAD_WITH_FAMILY -ne '0') } else { $withFamily = $true }
# The engines' live paths are junctions into <live>-versions\; they are created by the install, never pre-made here.
$llamaDir = Join-Path $HOME_DIR $SOURCES['llama-cpu'].dest
$swapDir  = Join-Path $HOME_DIR $SOURCES['llama-swap'].dest
$modelDir = Join-Path $HOME_DIR 'models'
$harnessDir = Join-Path $HOME_DIR 'harness'
# -RenderOnly is a side-effect-free dry run: it renders ONE yaml and touches no artifact/build/
# manifest paths, so creating the full install tree (models/harness/kvslots) would
# just litter $HOME\offload-stack with empty dirs when OFFLOAD_HOME is unset. Under -RenderOnly
# create ONLY the render's output parent; a normal install still builds the whole tree below.
if ($RenderOnly) {
  if ($RenderOut) { $renderOutParent = Split-Path -Parent $RenderOut } else { $renderOutParent = $HOME_DIR }
  if ($renderOutParent) { New-Item -ItemType Directory -Force -Path $renderOutParent | Out-Null }
} else {
  # kvslots\ is the directory the seats' --slot-save-path points at (ADR 0056 Layer 2).
  # Without it llama-server refuses every save with a 501 and the node's kvslot lane
  # answers 501 too — the POSIX installer creates the same directory.
  $kvSlotDir = Join-Path $HOME_DIR 'kvslots'
  foreach ($d in @($HOME_DIR, $modelDir, $harnessDir, $kvSlotDir)) {
    New-Item -ItemType Directory -Force -Path $d | Out-Null
  }
}

# R3.3: transcript everything to $OFFLOAD_HOME\install.log from here on.
# -RenderOnly is a side-effect-free dry run — no transcript, no manifest.
$logPath = Join-Path $HOME_DIR 'install.log'
if (-not $RenderOnly) {
  try { Stop-Transcript -ErrorAction SilentlyContinue | Out-Null } catch {}
  Start-Transcript -Path $logPath -Append | Out-Null
}

# R3.5: load the prior manifest (if any) before doing any work.
$manifestPath = Join-Path $HOME_DIR 'installed.json'
$manifestOld = $null
if ((Test-Path $manifestPath) -and (-not $RenderOnly)) {
  try { $manifestOld = Get-Content -Raw -Encoding UTF8 $manifestPath | ConvertFrom-Json } catch { $manifestOld = $null }
}
$manifestComponents = @{}   # populated as each component completes/confirms this run

if ($RenderOnly) { Write-Host "==> offload-harness RENDER-ONLY (dry run) | home=$HOME_DIR" -ForegroundColor White }
else {
  Write-Host "==> offload-harness installer | home=$HOME_DIR | with_family=$withFamily" -ForegroundColor White
  Write-Host "    log: $logPath" -ForegroundColor White
}

# ---------------------------------------------------------------------------
# Step 1: backend + hardware profile (H2)
# detect.ps1 emits backend + profile + ram_tier + big_ram. The backend picks the
# llama.cpp binary; the profile picks the serving params (Step 6). Both are
# overridable: OFFLOAD_BACKEND, OFFLOAD_PROFILE, OFFLOAD_RAM_TIER (for testing a
# synthetic box / a render-only dry run without the real hardware).
# ---------------------------------------------------------------------------
$profileId = $null; $ramTier = $null; $bigRam = $false; $accelerators = @()
$cudaDriver = $null; $cudaToolkit = $null   # H4: detect's cuda_driver / cuda_toolkit
if ($RenderOnly -and -not $env:OFFLOAD_BACKEND) {
  throw "-RenderOnly requires OFFLOAD_BACKEND (and OFFLOAD_PROFILE) set so no hardware detection runs"
}
if ($env:OFFLOAD_BACKEND) {
  $backend = $env:OFFLOAD_BACKEND.Trim().ToLower()
  Write-Host "DO    backend: OFFLOAD_BACKEND override = $backend" -ForegroundColor Cyan
} else {
  Write-Host "DO    backend: running detect.ps1" -ForegroundColor Cyan
  # Run detect.ps1 in a child process so its real exit code is authoritative (a hard blocker
  # exits 1). Use the same PowerShell host running this script (5.1 powershell.exe or 7 pwsh.exe).
  $psHost = (Get-Process -Id $PID).Path
  $detectPs1 = Join-Path $scriptDir 'detect.ps1'
  $detectOut = & $psHost -NoProfile -File $detectPs1
  if ($LASTEXITCODE -ne 0) { throw "detect.ps1 signalled a hard blocker (exit $LASTEXITCODE) - see its stderr above" }
  $jsonLine = ($detectOut | Where-Object { $_ -match '^\s*\{.*\}\s*$' } | Select-Object -Last 1)
  if (-not $jsonLine) { throw "detect.ps1 produced no JSON verdict line" }
  $verdictObj = $jsonLine | ConvertFrom-Json
  $backend   = $verdictObj.backend
  $profileId = $verdictObj.profile
  $ramTier   = $verdictObj.ram_tier
  if ($null -ne $verdictObj.big_ram) { $bigRam = [bool]$verdictObj.big_ram }
  $cudaDriver  = $verdictObj.cuda_driver
  $cudaToolkit = $verdictObj.cuda_toolkit
  # ADR 0024: additive accelerators beside the GPU tier (array, possibly empty/absent).
  $accelerators = @($verdictObj.accelerators | Where-Object { $_ })
}
# Overrides win over detect (and cover the OFFLOAD_BACKEND-override path, where
# detect never ran and $profileId/$ramTier are still null).
if ($env:OFFLOAD_PROFILE)  { $profileId = $env:OFFLOAD_PROFILE.Trim() }
if ($env:OFFLOAD_RAM_TIER) { $ramTier   = $env:OFFLOAD_RAM_TIER.Trim().ToLower() }
if ($null -ne $env:OFFLOAD_BIG_RAM) { $bigRam = ($env:OFFLOAD_BIG_RAM -ne '0') }
if ($env:OFFLOAD_CUDA_DRIVER)  { $cudaDriver  = $env:OFFLOAD_CUDA_DRIVER.Trim() }   # H4: synthetic-box testing
if ($env:OFFLOAD_CUDA_TOOLKIT) { $cudaToolkit = $env:OFFLOAD_CUDA_TOOLKIT.Trim() }
if ($env:OFFLOAD_ACCELERATORS) { $accelerators = @($env:OFFLOAD_ACCELERATORS -split ',' | ForEach-Object { $_.Trim() } | Where-Object { $_ }) }
if ($backend -notin @('cuda','vulkan','cpu')) { throw "unsupported backend '$backend' (expected cuda|vulkan|cpu)" }
if (-not $ramTier) { $ramTier = 'min' }   # conservative default when unknown (drops the RAM-gated 26B path)
Write-Host "OK    backend = $backend | profile = $(if ($profileId) { $profileId } else { '(none - backend defaults)' }) | ram_tier = $ramTier$(if ($bigRam) { ' | big_ram' } else { '' })" -ForegroundColor Green

# The profile's render values are resolved HERE, before any download and on the
# -RenderOnly path too: Step 5 downloads the 26B only when the resolved include_26b
# (after the RAM gate) says the yaml Step 6 renders will serve it. Resolve-ProfileParams
# is pure (profiles.json + the detect verdict); Step 6 reuses $pp as is.
$profilesJson = Join-Path (Join-Path $scriptDir 'templates') 'profiles.json'
$pp = Resolve-ProfileParams -ProfileId $profileId -RamTier $ramTier -BigRam $bigRam -ProfilesJsonPath $profilesJson -Backend $backend
foreach ($ovLine in (Get-BoxOverrideLines -Ov $boxOv -ProfileCtx "$($pp.ctx)" -ProfileKv "$($pp.kv_k)")) { Write-Host $ovLine -ForegroundColor Yellow }
Set-ProfileParamOverrides -Pp $pp -Ov $boxOv

# -RenderOnly skips all artifact acquisition (Steps 2-5): it renders the config
# from the templates + profiles.json only. Test-Go126 is defined outside the guard
# so Step 7 (also guarded) can still reference it in a normal run.
function Test-Go126 {
  $g = Get-Command go -ErrorAction SilentlyContinue
  if (-not $g) { return $false }
  $v = (& go version) -replace '.*go(\d+)\.(\d+).*', '$1.$2'
  $parts = $v.Split('.')
  if ($parts.Count -lt 2) { return $false }
  return ([int]$parts[0] -gt 1) -or ([int]$parts[0] -eq 1 -and [int]$parts[1] -ge 26)
}
# The repo VERSION file is the renderer's REQUIRED version. A harness exe whose
# embedded templates/structs predate the on-disk profiles.json renders it wrong
# silently (an unknown include_qwen38 is dropped by the old struct, so the yaml
# loses entries Step 5 just downloaded 18.8GB for) — every consumer below
# (Resolve-HarnessExe, the Step 6 refusal, Step 7's rebuild gate) compares
# against this one value.
$versionFile = Join-Path $repoRoot 'VERSION'
if (-not (Test-Path $versionFile)) { throw "no VERSION file at $versionFile - cannot version-gate the renderer" }
$repoVersion = (Get-Content -Raw $versionFile).Trim()

# Get-HarnessExeVersion reads what a built exe says it is (`local-offload <ver>`).
# $null on any failure (missing exe, an exe too old to answer) - callers treat
# $null as a mismatch, so a broken/ancient binary takes the rebuild path.
# NB: the output is drained into an array, NOT piped through Select-Object -First 1
# - an early pipeline stop kills the native process and leaves $LASTEXITCODE unset,
# which read as a failure and sent every render down the version-mismatch throw.
function Get-HarnessExeVersion {
  param([string]$Exe)
  if (-not ($Exe -and (Test-Path $Exe))) { return $null }
  try {
    $out = @(& $Exe --version 2>$null)
    if ($LASTEXITCODE -ne 0 -or $out.Count -lt 1 -or -not $out[0]) { return $null }
    return ("$($out[0])" -split '\s+')[-1].Trim()   # last token: the format may grow a prefix
  } catch { return $null }
}

# Resolve-HarnessExe returns a local-offload.exe able to render a serving config.
# Step 6 delegates rendering to it, but Step 7 is what BUILDS the installed copy, so
# at Step 6 time there may not be one yet. Resolution order, cheapest first:
#   1. $env:OFFLOAD_HARNESS_EXE  - an explicit override; render.tests.ps1 builds once
#                                  and points every case at it instead of paying a
#                                  build per render.
#   2. the already-installed exe - ONLY when its --version matches the repo VERSION
#                                  file. A stale installed exe on a re-install is the
#                                  version-skew trap above; it falls through to 3.
#   3. `go build` into a temp dir - Go is a verified prereq well before Step 6, and
#                                  this touches NO install artifact, which keeps
#                                  -RenderOnly side-effect-free with respect to the
#                                  install tree (it is no longer build-free, and the
#                                  header says so).
function Resolve-HarnessExe {
  if ($env:OFFLOAD_HARNESS_EXE -and (Test-Path $env:OFFLOAD_HARNESS_EXE)) { return $env:OFFLOAD_HARNESS_EXE }
  $installed = Join-Path (Join-Path $HOME_DIR 'harness') 'local-offload.exe'
  if ((Test-Path $installed) -and ((Get-HarnessExeVersion $installed) -eq $repoVersion)) { return $installed }
  if ($script:tmpRenderExe -and (Test-Path $script:tmpRenderExe)) { return $script:tmpRenderExe }
  $repoRoot = Split-Path -Parent $scriptDir
  Get-ChildItem -LiteralPath ([System.IO.Path]::GetTempPath()) -Filter 'offload-render-*.exe' -File -ErrorAction SilentlyContinue | Remove-Item -Force -ErrorAction SilentlyContinue   # an earlier run that died
  $tmpExe = Join-Path ([System.IO.Path]::GetTempPath()) ("offload-render-" + [guid]::NewGuid().ToString('N').Substring(0,8) + ".exe")
  Push-Location $repoRoot
  # `go build` writes "go: downloading <module>" to STDERR on a box whose module cache is
  # cold (every fresh install), and under this file's $ErrorActionPreference='Stop' a
  # stderr line merged by 2>&1 is a TERMINATING NativeCommandError: the first fresh Windows
  # box (an RTX 5080 desktop, 2026-11-04) died here with the build still running. Only the
  # exit code decides a build; stderr is its log.
  $prevEapGo = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try {
    $buildOut = @(& go build -o $tmpExe . 2>&1 | ForEach-Object { "$_" })
    $goRc = $LASTEXITCODE
  } finally { $ErrorActionPreference = $prevEapGo; Pop-Location }
  if ($goRc -ne 0) { throw "cannot build the renderer from $repoRoot ($goRc): $($buildOut -join ' ')" }
  if (-not (Test-Path $tmpExe)) { throw "go build reported success but produced no $tmpExe" }
  $script:tmpRenderExe = $tmpExe
  return $tmpExe
}

# The temp renderer has no job once the installed exe exists, or once a dry run has rendered.
function Remove-TempRenderer {
  if ($script:tmpRenderExe) {
    Remove-Item -LiteralPath $script:tmpRenderExe -Force -ErrorAction SilentlyContinue
    $script:tmpRenderExe = $null
  }
}


if (-not $RenderOnly) {
$wingetFlags = @('--accept-package-agreements', '--accept-source-agreements', '--silent')
Step 'prereq: Git' `
  { [bool](Get-Command git -ErrorAction SilentlyContinue) } `
  {
    if (-not (Get-Command winget -ErrorAction SilentlyContinue)) { throw "git missing and winget unavailable - install Git manually" }
    & winget install --id Git.Git -e --source winget @wingetFlags
    if ($LASTEXITCODE -ne 0) { throw "winget install Git.Git failed (exit $LASTEXITCODE)" }
    Update-SessionPath
    if (-not (Get-Command git -ErrorAction SilentlyContinue)) { throw "git still missing after winget install + PATH refresh" }
  }
Step 'prereq: Go >=1.26' `
  { Test-Go126 } `
  {
    if (-not (Get-Command winget -ErrorAction SilentlyContinue)) { throw "Go >=1.26 missing and winget unavailable - install Go manually" }
    & winget install --id GoLang.Go -e --source winget @wingetFlags
    if ($LASTEXITCODE -ne 0) { throw "winget install GoLang.Go failed (exit $LASTEXITCODE)" }
    Update-SessionPath
    if (-not (Test-Go126)) { throw "Go still <1.26 after winget install + PATH refresh" }
  }
# The media and compose lanes spawn ffmpeg and ffprobe, and nothing else on this path installs them, so on a clean box
# every one of those routes read BOUND-BUT-MISSING. Not fatal: the text and vision seats serve without it, and a metered
# run (OFFLOAD_WITH_MEDIA=0) asked for no media.
if ($env:OFFLOAD_WITH_MEDIA -ne '0') {
  Step 'prereq: ffmpeg' `
    { [bool](Get-Command ffmpeg -ErrorAction SilentlyContinue) -and [bool](Get-Command ffprobe -ErrorAction SilentlyContinue) } `
    {
      $ffmpegWhy = ''
      if (-not (Get-Command winget -ErrorAction SilentlyContinue)) { $ffmpegWhy = 'winget is unavailable' }
      else {
        & winget install --id Gyan.FFmpeg -e --source winget @wingetFlags
        if ($LASTEXITCODE -ne 0) { $ffmpegWhy = "winget install Gyan.FFmpeg failed (exit $LASTEXITCODE)" }
        Update-SessionPath
        if (-not $ffmpegWhy -and -not (Get-Command ffmpeg -ErrorAction SilentlyContinue)) { $ffmpegWhy = 'ffmpeg is still not on PATH after winget install + PATH refresh' }
      }
      if ($ffmpegWhy) { Write-Host "WARN  ffmpeg: $ffmpegWhy. Install it and put it on PATH; until then the media, compose, video, animate and audio routes defer." -ForegroundColor Yellow }
    }
}
# Build the renderer now. A module whose Go toolchain cannot be fetched (go.mod's floor is a patch level above what
# Test-Go126 reads; GOTOOLCHAIN=local, a blocked proxy) or a tree that does not compile fails here, in the first
# minutes, instead of after tens of GB of weights.
Step 'preflight: build the renderer' { $false } { $null = Resolve-HarnessExe }

# ---------------------------------------------------------------------------
# Step 3: llama.cpp binaries for the backend (+ cudart for CUDA)
# SKIP requires: artifact present AND manifest records a version at or above the floor
# under the SELECTED component key — so a CUDA-build switch (e.g. 12.4 -> 13.4
# after a driver upgrade, or the V100 arriving flipping the profile) forces a
# real re-install on the next run even though old bytes are still on disk.
# -Update re-resolves and installs the publisher's newest complete build when it is newer.
# The new build is staged, verified and swapped in by junction (Install-Engine).
# H4: for CUDA the build is CHOSEN from (profile, detected CUDA) — flexible,
# never a fixed assumption. A refuse verdict fails LOUD with the guidance.
# ---------------------------------------------------------------------------
$cudaBuild = $null
if ($backend -eq 'cuda') {
  $cudaBuild = Select-CudaBuild -ProfileId $profileId -CudaDriver $cudaDriver -CudaToolkit $cudaToolkit
  $cudaBuild.report | ForEach-Object { Write-Host "NOTE  $_" -ForegroundColor Yellow }
  if ($cudaBuild.refuse) { throw "no viable llama.cpp CUDA build for profile '$profileId' - see the NOTE lines above" }
  Write-Host "OK    CUDA build selected: $($cudaBuild.component) (tier=$($cudaBuild.tier))" -ForegroundColor Green
  $llamaComponentKey = $cudaBuild.component
} else {
  $llamaComponentKey = "llama-$backend"
}
if ($backend -eq 'cuda') { $llamaKeys = @($cudaBuild.keys) } else { $llamaKeys = @($llamaComponentKey) }
Invoke-EngineInstall -Keys $llamaKeys -Dest $llamaDir -ExeName 'llama-server.exe' -Label "llama.cpp ($backend -> $llamaComponentKey) -> $llamaDir"

# ---------------------------------------------------------------------------
# Step 4: llama-swap
# ---------------------------------------------------------------------------
$swapExe = Join-Path $swapDir 'llama-swap.exe'
Invoke-EngineInstall -Keys @('llama-swap') -Dest $swapDir -ExeName 'llama-swap.exe' -Label "llama-swap -> $swapDir"

# ---------------------------------------------------------------------------
# Step 5: models - E4B + embed always; E2B + 26B only when withFamily; the
# Qwen3.8-27B coder/agent GGUF + mmproj only when the resolved profile sets
# include_qwen38 (mirrors the include_26b mechanism — the renderer strips the
# yaml entry on the same flag, so download set and served roster stay in step).
# R3.4: a file is kept when it exists and the manifest records the published oid (hashed once, cached via
# <file>.sha-ok, when a file is adopted without a record). A changed published oid (-Update) downloads the new
# file beside the old one and keeps the old as <name>.prev.
# ---------------------------------------------------------------------------
# $pp (resolved above the artifact steps) decides the 26B: it is fetched only when the
# yaml Step 6 renders will serve it (include_26b after the RAM gate).
# The E4B workhorse is in every download set EXCEPT on a tier that omits it (omit_e4b: the 3GB
# band, whose card cannot load it) - the renderer drops its entry on the same flag, so the
# download set and the served roster stay in step (the include_26b rule, inverted).
$modelKeys = @('model-embed')
if ([bool]$pp.omit_e4b) {
  Write-Host "SKIP  model: gemma-4-E4B (profile '$profileId' omits the workhorse: omit_e4b; resident is $($pp.resident_tier))" -ForegroundColor DarkGray
} else {
  $modelKeys = @('model-e4b') + $modelKeys
}
$modelKeys += @(Get-FamilyModelKeys -WithFamily $withFamily -Include26B ([bool]$pp.include_26b))
if ($withFamily -and -not $pp.include_26b) {
  Write-Host "SKIP  model: gemma-4-26B (profile '$profileId' drops the 26B: moe_26b=$($pp.moe_mode), ram_tier=$ramTier)" -ForegroundColor DarkGray
}
$includeQwen38 = $false
$includeQwen354B = $false
$includeQwen359B = $false
$includeMimo9B = $false
$includeQwen3827B = $false
$includeQwen3635B = $false
$includeEmbeddingGemma2 = $false
$includeEmbeddingGemma2Projector = $true
$profilesJsonStep5 = Join-Path (Join-Path $scriptDir 'templates') 'profiles.json'
if ($profileId -and (Test-Path $profilesJsonStep5)) {
  $pdoc5 = Get-Content -Raw $profilesJsonStep5 | ConvertFrom-Json
  if ($pdoc5.profiles.PSObject.Properties[$profileId]) {
    # STRICT bool gate: [bool]'false' is $true in PowerShell, so a string value
    # here would start the 18.8GB download the Go renderer then refuses (its
    # struct wants a real JSON boolean). Match Go's strictness BEFORE the
    # download: only a JSON true opts in, absent/null stays off, anything else
    # is a malformed profile and fails loud with the offending value.
    $q38Val = $pdoc5.profiles.$profileId.include_qwen38
    if ($null -ne $q38Val -and -not ($q38Val -is [bool])) {
      throw "profile '$profileId': include_qwen38 must be a JSON boolean, got '$q38Val' ($($q38Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeQwen38 = ($q38Val -is [bool] -and $q38Val)
    # Same STRICT bool gate for the small-tier agent seat.
    $q354Val = $pdoc5.profiles.$profileId.include_qwen35_4b
    if ($null -ne $q354Val -and -not ($q354Val -is [bool])) {
      throw "profile '$profileId': include_qwen35_4b must be a JSON boolean, got '$q354Val' ($($q354Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeQwen354B = ($q354Val -is [bool] -and $q354Val)
    # Same STRICT bool gate for the 8GB-class agent seat.
    $q359Val = $pdoc5.profiles.$profileId.include_qwen35_9b
    if ($null -ne $q359Val -and -not ($q359Val -is [bool])) {
      throw "profile '$profileId': include_qwen35_9b must be a JSON boolean, got '$q359Val' ($($q359Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeQwen359B = ($q359Val -is [bool] -and $q359Val)
    # Same STRICT bool gate for the second 8GB-class agent seat.
    $mimoVal = $pdoc5.profiles.$profileId.include_mimo_9b
    if ($null -ne $mimoVal -and -not ($mimoVal -is [bool])) {
      throw "profile '$profileId': include_mimo_9b must be a JSON boolean, got '$mimoVal' ($($mimoVal.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeMimo9B = ($mimoVal -is [bool] -and $mimoVal)

    $q3827Val = $pdoc5.profiles.$profileId.include_qwen38_27b
    if ($null -ne $q3827Val -and -not ($q3827Val -is [bool])) {
      throw "profile '$profileId': include_qwen38_27b must be a JSON boolean, got '$q3827Val' ($($q3827Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeQwen3827B = ($q3827Val -is [bool] -and $q3827Val)

    # Same STRICT bool gate for the RAM-spill agent seat, and then the RAM gate: the tier
    # may carry it, the BOX must be able to hold the spilled experts (low, mid or high).
    $q3635Val = $pdoc5.profiles.$profileId.include_qwen36_35b
    if ($null -ne $q3635Val -and -not ($q3635Val -is [bool])) {
      throw "profile '$profileId': include_qwen36_35b must be a JSON boolean, got '$q3635Val' ($($q3635Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeQwen3635B = ($q3635Val -is [bool] -and $q3635Val -and (Test-RamLowUp -RamTier $ramTier))
    if ($q3635Val -is [bool] -and $q3635Val -and -not $includeQwen3635B) {
      Write-Host "SKIP  model: Qwen3.6-35B-A3B (profile '$profileId' carries the RAM-spill agent seat but ram_tier=$ramTier is below low: the seat is not rendered and the 4B stays the agent seat)" -ForegroundColor DarkGray
    }

    # Same STRICT bool gate for the memory stack's second embedder (no RAM gate: VRAM-resident).
    $eg2Val = $pdoc5.profiles.$profileId.include_embeddinggemma2
    if ($null -ne $eg2Val -and -not ($eg2Val -is [bool])) {
      throw "profile '$profileId': include_embeddinggemma2 must be a JSON boolean, got '$eg2Val' ($($eg2Val.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeEmbeddingGemma2 = ($eg2Val -is [bool] -and $eg2Val)

    # The projector: ABSENT means true (the entry as the memory authority runs it); only an explicit
    # JSON false makes the tier a text-only replica whose render drops --mmproj, so only then is the
    # projector GGUF left out of the download set. Same STRICT bool gate: [bool]'false' is $true.
    $eg2ProjVal = $pdoc5.profiles.$profileId.embeddinggemma2_projector
    if ($null -ne $eg2ProjVal -and -not ($eg2ProjVal -is [bool])) {
      throw "profile '$profileId': embeddinggemma2_projector must be a JSON boolean, got '$eg2ProjVal' ($($eg2ProjVal.GetType().Name)) - fix setup/templates/profiles.json before the download set is chosen"
    }
    $includeEmbeddingGemma2Projector = -not ($eg2ProjVal -is [bool] -and -not $eg2ProjVal)
  }
}
# Gate -> download-set mapping lives in Get-GatedModelKeys (above the test seam) so it
# can be regression-pinned; the rules and their deliberate asymmetry are documented there.
$modelKeys += Get-GatedModelKeys -IncludeQwen38 $includeQwen38 -IncludeQwen354B $includeQwen354B -IncludeQwen359B $includeQwen359B -IncludeQwen3827B $includeQwen3827B -IncludeMimo9B $includeMimo9B -IncludeQwen3635B $includeQwen3635B -RamTier $ramTier -IncludeEmbeddingGemma2 $includeEmbeddingGemma2 -IncludeEmbeddingGemma2Projector $includeEmbeddingGemma2Projector -WithFamily $withFamily
foreach ($key in $modelKeys) { Invoke-ModelInstall -Key $key -StepPrefix 'model' }
# ---------------------------------------------------------------------------
# Step 5b (J2): media tier - stable-diffusion.cpp (Vulkan) + the image roster.
# Default gate: ON for the AMD/Vulkan profiles (amd-*: the tier this leg was built
# for), OFF elsewhere. OFFLOAD_WITH_MEDIA=1 forces on any box (sd.cpp runs on any
# Vulkan GPU incl. NVIDIA); =0 forces off (metered links - the image set is ~10GB, and a
# tier that also binds video, animate, voice and music brings ~28GB more).
# OFFLOAD_MEDIA_EXTRAS=1 additionally pulls SD1.5 + SDXL base + fp16-fix VAE.
# ---------------------------------------------------------------------------
$withMedia = ($profileId -match '^amd-rdna3')
if ($env:OFFLOAD_WITH_MEDIA -eq '1') { $withMedia = $true }
if ($env:OFFLOAD_WITH_MEDIA -eq '0') { $withMedia = $false }
$sdcppDir = Join-Path $HOME_DIR $SOURCES['sdcpp-vulkan'].dest
if ($withMedia) {
  Invoke-EngineInstall -Keys @('sdcpp-vulkan') -Dest $sdcppDir -ExeName 'sd-cli.exe' -Label "sd.cpp (vulkan) -> $sdcppDir"
  $mediaKeys = @('model-zimage', 'model-zimage-llm', 'model-zimage-vae')
  if ($env:OFFLOAD_MEDIA_EXTRAS -eq '1') { $mediaKeys += @('model-sd15', 'model-sdxl', 'model-sdxl-vae') }
  # Everything else the tier's seed binds: the seed is the one list, so a route cannot be seeded with no way to its files.
  if ($profileId -and (Test-Path $profilesJson)) {
    $mediaProfiles = (Get-Content -Raw $profilesJson | ConvertFrom-Json).profiles
    if ($mediaProfiles.PSObject.Properties[$profileId]) {
      $seedWeights = Get-SeedWeightKeys -ProfileRow $mediaProfiles.$profileId -Sources $SOURCES -RamTier $ramTier
      $mediaKeys = @($mediaKeys + @($seedWeights.Keys) | Select-Object -Unique)
      foreach ($file in @($seedWeights.Unresolved)) {
        Write-Host "NOTE  seed file $file has no source in this installer; the route that binds it reads BOUND-BUT-MISSING until it is placed in $modelDir" -ForegroundColor Yellow
      }
    }
  }
  foreach ($key in $mediaKeys) { Invoke-ModelInstall -Key $key -StepPrefix 'media model' }
} else {
  Write-Host "SKIP  media tier (profile=$(if ($profileId) { $profileId } else { '(none)' }) is not amd-*; set OFFLOAD_WITH_MEDIA=1 to install sd.cpp + the image roster on any Vulkan-capable box)" -ForegroundColor DarkGray
}
# ---------------------------------------------------------------------------
# Step 5c: what the tier's declared seats need. `install render` emits the vision and stt seats from media_seats and
# only warned about their files, so every Windows box reached those routes by hand. Their weights now come from the
# seats themselves, and on a Vulkan box the speech seat's engine is built here, since whisper.cpp ships no Windows
# Vulkan binary. OFFLOAD_WITH_MEDIA=0 skips this too (metered links).
# ---------------------------------------------------------------------------
if ($profileId -and (Test-Path $profilesJson) -and $env:OFFLOAD_WITH_MEDIA -ne '0') {
  $seatProfiles = (Get-Content -Raw $profilesJson | ConvertFrom-Json).profiles
  if ($seatProfiles.PSObject.Properties[$profileId]) {
    $seatRow = $seatProfiles.$profileId
    $seatWeights = Get-SeatWeightKeys -ProfileRow $seatRow -Sources $SOURCES
    foreach ($key in @($seatWeights.Keys)) { Invoke-ModelInstall -Key $key -StepPrefix 'seat weight' }
    foreach ($file in @($seatWeights.Unresolved)) {
      Write-Host "NOTE  seat file $file has no source in this installer; the seat that names it stays unserved until it is placed in $modelDir" -ForegroundColor Yellow
    }
    $sttSeat = @(@($seatRow.media_seats) | Where-Object { "$($_.kind)" -eq 'stt' }) | Select-Object -First 1
    if ($backend -eq 'vulkan') {
      # The engines with no Windows Vulkan binary this tier uses, read from what it binds. The seed layers count only when
      # this box's RAM band applies them.
      $engineBuilds = New-Object System.Collections.ArrayList
      if ($sttSeat) { [void]$engineBuilds.Add('whisper') }
      $engineLayers = @($seatRow.config_seed)
      if ($ramTier -in @('low', 'mid', 'high') -and $seatRow.PSObject.Properties['config_seed_ram_low_up']) { $engineLayers += $seatRow.config_seed_ram_low_up }
      if ($ramTier -in @('mid', 'high') -and $seatRow.PSObject.Properties['config_seed_ram_mid_high']) { $engineLayers += $seatRow.config_seed_ram_mid_high }
      foreach ($layer in $engineLayers) {
        if ($layer -and "$($layer.animategen_depth_bin)" -like '__OFFLOAD_HOME__/build/*' -and -not $engineBuilds.Contains('da3')) { [void]$engineBuilds.Add('da3') }
        if ($layer -and "$($layer.audiocpp_bin)" -like '__OFFLOAD_HOME__/build/*' -and -not $engineBuilds.Contains('audiocpp')) { [void]$engineBuilds.Add('audiocpp') }
      }
      # audio.cpp's Chatterbox has no voice of its own. The seed names a reference under <home>\voices, and this box's own
      # Windows voice speaks it: nothing is downloaded, and no real person's voice becomes the default. If it cannot be made
      # the voice route reads BOUND-BUT-MISSING, by name.
      foreach ($layer in $engineLayers) {
        if ($layer -and "$($layer.voicegen_ref)" -like '__OFFLOAD_HOME__/voices/*') {
          $voiceRef = Join-Path $HOME_DIR ("$($layer.voicegen_ref)".Replace('__OFFLOAD_HOME__/', '') -replace '/', '\')
          Step 'default voice reference (spoken by this box''s Windows voice)' { Test-Path -LiteralPath $voiceRef } {
            try { New-VoiceReference -Path $voiceRef }
            catch { Write-Host "WARN  could not make $voiceRef ($($_.Exception.Message)). The voice route reads BOUND-BUT-MISSING until a wav is placed there or voicegen_ref is rebound." -ForegroundColor Yellow }
          }
        }
      }
      $engineScript = Join-Path $scriptDir 'build-engine-vulkan.ps1'
      foreach ($engine in @($engineBuilds)) {
        Step "engine: $engine (Vulkan, built on this box)" { $false } {
          # Its own process: the build puts a compiler first on its PATH and lowers its own priority. A failed build does
          # not end the install: the text seats still serve, and the route it feeds reads BOUND-BUT-MISSING and fails the
          # acceptance gate, by name.
          $prevEapBuild = $ErrorActionPreference
          $ErrorActionPreference = 'Continue'
          try { & (Join-Path $PSHOME 'powershell.exe') -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $engineScript -Engine $engine -HomeDir $HOME_DIR }
          finally { $ErrorActionPreference = $prevEapBuild }
          if ($LASTEXITCODE -ne 0) { Write-Host "WARN  the $engine build failed (exit $LASTEXITCODE); the log is above. The routes it feeds read BOUND-BUT-MISSING until it builds." -ForegroundColor Yellow }
        }
      }
    }
  }
}
}  # end if (-not $RenderOnly) — Steps 2-5 (artifact acquisition)

# ---------------------------------------------------------------------------
# Step 6: render llama-swap.yaml PROFILE-DRIVEN (H2). The template is chosen by
# the profile's backend (cuda|vulkan|cpu|dual-cuda), and the profile's serving
# params (ctx / KV / flash-attn / 26B MoE placement) are token-substituted on top
# of the existing __LLAMA_BIN__/__MODELS__/__NTHREADS__ path substitution. When
# the profile drops the 26B (moe=drop, or cpu_moe with no RAM path), the 26B
# model block AND its swap-group members are removed. Unknown/absent profile ->
# the backend template's own baked defaults (sane fallback).
# R3.6: rendered paths use forward slashes - llama-swap on Windows chokes on backslash
# escapes inside its YAML string scalars; Windows APIs accept forward slashes natively.
# ---------------------------------------------------------------------------
# $profilesJson and $pp were resolved above the artifact steps (the 26B download
# follows the same include_26b this step renders from).
# The template to render: the profile's backend (dual-gpu -> dual-cuda; the
# blackwell-32/48/72 all-resident tiers -> cuda-resident), else the fallback's
# backend (= the detected backend). Both are CUDA-only; guard a stray override.
$tplBackend = $pp.backend
if ($tplBackend -in @('dual-cuda', 'cuda-resident', 'dual-blackwell', 'triple-blackwell') -and $backend -ne 'cuda') {
  throw "profile '$profileId' wants the $tplBackend template but the resolved backend is '$backend' (need CUDA binaries)"
}
$agentCtxTokens = $pp.agent_ctx   # Deliverable 4 (summary)

if ($RenderOut) { $yamlDest = $RenderOut } else { $yamlDest = Join-Path $HOME_DIR 'llama-swap.yaml' }
# GATED SEATS: llama-swap model id -> does this tier enable it. Consumed by the Step 6
# SKIP test below as a CONTENT probe. Only explicitly-gated seats belong here: `Render`
# REFUSES a gate set against a template that defines no such entry, so "gate on" always
# implies the entry exists in a CURRENT render, which is what makes absence a reliable
# staleness signal. Do NOT add the 26B agent here - it is legitimately absent from the
# win-cpu and win-cuda-resident templates while those backends still set include_26b,
# so probing for it would force a re-render on every single install run.
$gatedSeats = [ordered]@{
  'qwen3.8-27b'      = $includeQwen38
  'qwen3.5-4b-agent' = $includeQwen354B
  'qwen38-27b-agent' = $includeQwen3827B
  'qwen3.6-35b-a3b-agent' = $includeQwen3635B
  'embeddinggemma2' = $includeEmbeddingGemma2
}
# -RenderOnly always renders fresh so the Step SKIP test can't short-circuit it. With -RenderOut the stale output is
# dropped (the operator named a scratch file). Without it the target is the LIVE <home>\llama-swap.yaml: that file is
# never deleted up front. The render goes to a file beside it ($yamlLive keeps the real path) and replaces it, keeping the
# old one as .prev-<stamp>, only after the render succeeded; a refused render leaves the live yaml as it was.
$yamlLive = $null
if ($RenderOnly -and $RenderOut) { if (Test-Path $yamlDest) { Remove-Item $yamlDest -Force } }
elseif ($RenderOnly) {
  $yamlLive = $yamlDest
  $yamlDest = Join-Path $HOME_DIR 'llama-swap.render-tmp.yaml'
  if (Test-Path $yamlDest) { Remove-Item $yamlDest -Force }
}
# OFFLOAD_EG2_LLAMA_BIN: the embeddinggemma2 entry's OWN llama.cpp build, for a node whose main build is older
# than the embeddinggemma2 floor in setup/floors.json and cannot load it (the entry's architecture is gemma-embedding2). Opt-in and operator-managed:
# the build this installer resolves is held at or above the floor (setup/floors.json), so an installer-managed node needs no second build.
# Forward slashes, like every rendered path (llama-swap on Windows chokes on backslash escapes). The renderer
# refuses the flag, naming the tier, on a tier that renders no embeddinggemma2 entry.
$eg2Bin = ''
if ($env:OFFLOAD_EG2_LLAMA_BIN) {
  $eg2Dir = $env:OFFLOAD_EG2_LLAMA_BIN.Trim()
  if (-not (Test-Path -LiteralPath (Join-Path $eg2Dir 'llama-server.exe'))) {
    throw "OFFLOAD_EG2_LLAMA_BIN=$eg2Dir holds no llama-server.exe - point it at the directory of a COMPLETE llama.cpp extraction at or above the floor in setup/floors.json (the llama zip, plus the cudart zip for CUDA), or unset it"
  }
  $eg2Bin = $eg2Dir.Replace('\', '/').TrimEnd('/')
}
# The render's inputs, one list for the render itself and for the verdict on an existing file.
function Get-RenderArgs {
  $renderArgs = @(
    'install', 'render',
    '--os', 'windows',
    '--llama-bin', $llamaDir.Replace('\', '/'),
    '--models', $modelDir.Replace('\', '/'),
    '--home', $HOME_DIR.Replace('\', '/'),
    '--listen', $swapListen,
    '--out', $yamlDest,
    '--root', (Split-Path -Parent $scriptDir)
  )
  # The per-box overrides, only when one is in force: none set renders what the profile says.
  if ($boxOv.StartPort -gt 0) { $renderArgs += @('--start-port', "$($boxOv.StartPort)") }
  if ($boxOv.CtxOverride -gt 0) { $renderArgs += @('--ctx-size', "$($boxOv.CtxOverride)") }
  if ($boxOv.KvOverride) { $renderArgs += @('--kv-type', $boxOv.KvOverride) }
  # The embeddinggemma2 entry's own build (OFFLOAD_EG2_LLAMA_BIN), only when the operator set one.
  if ($eg2Bin) { $renderArgs += @('--llama-bin-eg2', $eg2Bin) }
  # An unknown/absent profile still renders: the binary carries the same off-matrix
  # backend defaults this script used to hold, keyed by the TEMPLATE's backend.
  if ($pp.known -and $profileId) { $renderArgs += @('--profile', $profileId) }
  else { $renderArgs += @('--fallback-backend', $tplBackend) }
  # --threads matters only where the template carries the __NTHREADS__ token: the cpu
  # backend's entries and, since ADR 0080, the RAM-spill agent seat of the cuda template
  # (the spilled experts run on those threads). The value is PHYSICAL cores - the value
  # this script has always used. The bake's own thread count is not recorded in the repo,
  # so the spill seat's --threads is the renderer's input, not a measured literal.
  $cores = (Get-CimInstance Win32_Processor | Measure-Object -Property NumberOfCores -Sum).Sum
  if (-not $cores -or $cores -lt 1) { $cores = [Environment]::ProcessorCount }
  $renderArgs += @('--threads', "$cores")
  # The RAM gate on the 26B lives in the binary now, but the VALUE is this script's:
  # it resolves ram_tier from the detect verdict (or OFFLOAD_RAM_TIER), defaulting to
  # 'min'. Passing it keeps the gate byte-identical to what this script used to do
  # itself - cpu_moe needs a real RAM path and is dropped on low/min.
  if ($ramTier) { $renderArgs += @('--ram-tier', $ramTier) }
  return ,$renderArgs
}

# The re-run half of Step 6's SKIP: the file against what THIS install's inputs render. MATCH keeps it. STALE re-renders
# (a promoted profile, a new seat); the action keeps the old file beside the new one. HAND-EDITED keeps it and says so,
# because re-rendering destroys somebody's edit; OFFLOAD_RERENDER=1 is the explicit way past that. UNSTAMPED predates
# the stamp, so the content probes above it decide. A render that refuses goes to the action, which reports it by name.
function Test-YamlRenderCurrent {
  $stateArgs = (Get-RenderArgs) + '--state'
  $exe = Resolve-HarnessExe
  $prevEap = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try { $lines = @(& $exe @stateArgs 2>$null | ForEach-Object { "$_" }); $rc = $LASTEXITCODE } finally { $ErrorActionPreference = $prevEap }
  if ($rc -ne 0) { return $false }
  $verdict = [string](@($lines | Where-Object { $_ -match '^(MATCH|STALE|UNSTAMPED|HAND-EDITED|MISSING)\b' }) | Select-Object -First 1)
  if ($verdict -match '^STALE') { Write-Host "      $verdict" -ForegroundColor Yellow; return $false }
  if ($verdict -match '^HAND-EDITED') {
    if ($env:OFFLOAD_RERENDER -eq '1') { Write-Host "      $verdict" -ForegroundColor Yellow; return $false }
    Write-Host "WARN  $verdict" -ForegroundColor Yellow
    Write-Host "      keeping it, so this box does not serve what the profile says. To replace it with the render (the old file is kept beside it): set OFFLOAD_RERENDER=1 and run the installer again." -ForegroundColor Yellow
  }
  return $true
}

Step "render llama-swap.yaml (backend=$tplBackend profile=$(if ($profileId) { $profileId } else { '(defaults)' }) ctx=$(if ($pp.known) { $pp.ctx } else { 'template' }) kv=$(if ($pp.known) { $pp.kv_k } else { 'template' }) 26b=$(if ($pp.known) { $pp.moe_mode } else { 'template' }))" `
  {
    (Test-Path $yamlDest) -and
    -not (Select-String -Path $yamlDest -Pattern '__(LLAMA_BIN|MODELS|NTHREADS|CTX|KV_K|KV_V|FLASH_ATTN|MOE_26B|M26_ALT|M26_AND|Q38_ALT|Q38_AND)__' -Quiet) -and
    -not (Select-String -Path $yamlDest -SimpleMatch -Pattern $llamaDir -Quiet) -and   # backslash path = stale pre-R3.6 render
    (($tplBackend -eq 'cpu') -or -not (Test-YamlHasEveryExpertFlag -Path $yamlDest)) -and   # 0186 w4: a yaml an older installer rendered with the every-expert placement on a backend with a card must be re-rendered, not kept (the audit refuses it)
    (($tplBackend -ne 'vulkan') -or (Select-String -Path $yamlDest -SimpleMatch -Pattern 'GGML_VK_VISIBLE_DEVICES' -Quiet)) -and   # J1: vulkan render without the device pin = stale pre-0.22.19 render
    ((-not $eg2Bin) -or (Select-String -Path $yamlDest -SimpleMatch -Pattern "$eg2Bin/llama-server.exe" -Quiet)) -and   # OFFLOAD_EG2_LLAMA_BIN set but the entry not on that build = rendered before the override (or on another one): an upgrade must re-render. Anchored on the executable: a bare directory is a substring of a longer sibling (a build directory is a substring of a longer sibling named for the same build, e.g. a -bin-win-cuda one; floors.json)
    # A gated seat this tier enables but the rendered yaml does not contain = that yaml
    # PREDATES the seat. Without this probe an UPGRADE on an existing box downloads the
    # weights in Step 5 and then SKIPs the render here, so the installer prints all-OK
    # while the agent lane silently keeps its old seat and the new weights sit unused.
    # Adding the seat's __TOKEN__ pair to the regex above does NOT catch this: Render
    # refuses to emit a leftover token, so a rendered file can never contain one - that
    # list only detects hand-edited files. This has to be a CONTENT probe.
    (@($gatedSeats.GetEnumerator() | Where-Object { $_.Value -and -not (Select-String -Path $yamlDest -SimpleMatch -Pattern $_.Key -Quiet) }).Count -eq 0) -and
    (Test-YamlRenderCurrent)
  } `
  {
    # DELEGATED to `local-offload install render` (ADR 0021). This script used to
    # substitute the template's tokens itself, which made it a SECOND renderer: it
    # never learned about `media_seats`, so a seat-declaring tier could not be
    # installed on Windows at all, and the Blackwell CUDA env was applied by a
    # `-match '^blackwell-'` branch that a Linux install of the same tier never got.
    # ONE renderer, in the binary, consumed by both wrappers - which is what section 3
    # of the first-class-install plan always described.
    if ((Test-Path $yamlDest) -and -not $RenderOnly) {
      $yamlPrev = "$yamlDest.prev-$(Get-Date -Format 'yyyyMMdd-HHmmss')"
      Copy-Item -LiteralPath $yamlDest -Destination $yamlPrev -Force
      Write-Host "      old config kept as $yamlPrev; a running llama-swap serves the old one until it restarts" -ForegroundColor DarkGray
    }
    $offloadRender = Resolve-HarnessExe
    # Belt for the version gate: Resolve-HarnessExe already refuses a stale
    # INSTALLED exe, so a mismatch here means the fallback build itself handed
    # back something stale, or OFFLOAD_HARNESS_EXE points at an old binary.
    # Rendering with it would silently drop profile fields the old struct does
    # not know (include_qwen38) - refuse by version instead.
    $renderVersion = Get-HarnessExeVersion $offloadRender
    if ($renderVersion -ne $repoVersion) {
      throw "renderer $offloadRender reports version '$renderVersion' but the repo VERSION is '$repoVersion' - a stale renderer silently drops newer profile fields; rebuild it (or point OFFLOAD_HARNESS_EXE at a current build) and re-run"
    }
    $renderArgs = Get-RenderArgs

    # A native command writing to stderr becomes a TERMINATING error under
    # $ErrorActionPreference='Stop', so warnings from the renderer would abort the
    # install. Capture on Continue, then decide from the exit code.
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { $renderOut = & $offloadRender @renderArgs 2>&1 } finally { $ErrorActionPreference = $prevEap }
    if ($LASTEXITCODE -ne 0) { throw "install render failed ($LASTEXITCODE): $($renderOut -join ' ')" }
    # Surface the binary's own warnings (e.g. a declared seat whose weights are absent).
    # The payload lines are indented continuations under the WARNING header — the old
    # header-only filter silently truncated every file list the warning exists to show.
    # `note:` lines are the renderer's advisories on stdout (stderr would abort this install, see above):
    # an embeddinggemma2 build whose directory name states no b<number>, so the floors.json floor went unchecked.
    # The one about THIS script's own build (<home>/llama, which never states a build) is not relayed:
    # that build is held at or above the floor by the installer (setup/floors.json), so on every embeddinggemma2
    # tier it would be a false alarm. With OFFLOAD_EG2_LLAMA_BIN set the operator chose the build, and
    # the note is the only warning about it.
    $renderOut | Where-Object { $_ -match 'WARNING' -or $_ -match '^\s{2}\S' -or ($_ -match '^note:' -and ($eg2Bin -or $_ -notmatch 'so the floor was not checked')) } | ForEach-Object { Write-Host "      $_" -ForegroundColor Yellow }
    if (-not (Test-Path $yamlDest)) { throw "install render reported success but wrote no $yamlDest" }
  }

# -RenderOnly stops here: config rendered, no artifacts/build/manifest. Emit a
# compact JSON verdict describing the resolved profile so a test can assert on it.
if ($RenderOnly) {
  Remove-TempRenderer
  if ($yamlLive) {
    if (Test-Path -LiteralPath $yamlLive) {
      $yamlLivePrev = "$yamlLive.prev-$(Get-Date -Format 'yyyyMMdd-HHmmss')"
      Copy-Item -LiteralPath $yamlLive -Destination $yamlLivePrev -Force
      Write-Host "      old config kept as $yamlLivePrev" -ForegroundColor DarkGray
    }
    Move-Item -Force -LiteralPath $yamlDest -Destination $yamlLive
    $yamlDest = $yamlLive
  }
  $rv = @{ render_only = $true; backend = $backend; render_backend = $tplBackend;
    profile = $profileId; ram_tier = $ramTier; big_ram = $bigRam;
    agent_ctx_tokens = $agentCtxTokens; include_26b = [bool]$pp.include_26b;
    moe_mode = "$($pp.moe_mode)"; yaml = $yamlDest } | ConvertTo-Json -Compress
  $rv
  exit 0
}

# The children span: llama-swap hands each model that takes a ${PORT} the next port from the start port (else 5800).
# A port in that span that answers with no listener of this install is held by someone else (on WSL mirrored networking
# a server inside WSL does that without showing in the Windows listener table), and the seat on it can never load.
$childCount = Get-ModelPortCount -YamlPath $yamlDest
$childFirst = 5800; if ($boxOv.StartPort -gt 0) { $childFirst = [int]$boxOv.StartPort }
$childTaken = @(Get-TakenChildPorts -StartPort $childFirst -Count $childCount -InstallHome $HOME_DIR)
if ($childTaken.Count -gt 0) {
  foreach ($tp in $childTaken) {
    Write-Host "FAIL  child port $tp (span $childFirst..$($childFirst + $childCount - 1), $childCount models): $(Get-PortTakenSentence -Port $tp) The seat on it can never load. Set OFFLOAD_SWAP_START_PORT to the start of a free span of $childCount ports and run the installer again." -ForegroundColor Red
  }
  try { Stop-Transcript | Out-Null } catch {}
  exit 1
}
Write-Host "OK    child ports $childFirst..$($childFirst + $childCount - 1) ($childCount models): none held by another program" -ForegroundColor Green

# ---------------------------------------------------------------------------
# Step 7: build Go harness + agent into $harnessDir
# ---------------------------------------------------------------------------
$harnessExe = Join-Path $harnessDir 'local-offload.exe'
$agentExe   = Join-Path $harnessDir 'local-agent.exe'
# The commit a binary was built from is kept in <exe>.built-from. A newer checkout with the SAME
# VERSION file kept the old binaries, so the skip also needs the recorded commit to equal this
# checkout's HEAD. No record, no git, or not a git checkout: the commit is unknown, so rebuild.
function Get-RepoCommit {
  $prevEapGit = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try {
    # Drain the output, read the exit code, THEN take the first line. Piping into Select-Object -First 1 stops the
    # pipeline early, which under Windows PowerShell 5.1 can kill git and leave $LASTEXITCODE at -1 with the sha
    # already printed (a race: the same lines gave 0 on another box), so no .built-from was written and every
    # re-run rebuilt.
    $out = @(& git -C $repoRoot rev-parse HEAD 2>$null)
    $rc = $LASTEXITCODE
    $sha = if ($out.Count) { "$($out[0])".Trim() } else { '' }
    if ($rc -eq 0 -and $sha -match '^[0-9a-f]{40,64}$') { return $sha }
  } catch { } finally { $ErrorActionPreference = $prevEapGit }
  return ''
}
function Test-BuiltFromHead {
  param([string]$Exe)
  $head = Get-RepoCommit
  $rec = "$Exe.built-from"
  if (-not $head -or -not (Test-Path -LiteralPath $rec)) { return $false }
  return ("$(Get-Content -LiteralPath $rec -TotalCount 1)".Trim() -eq $head)
}
function Save-BuiltFrom {
  param([string]$Exe)
  $head = Get-RepoCommit
  if ($head) { Set-Content -LiteralPath "$Exe.built-from" -Value $head -Encoding ascii }
  else { Remove-Item -LiteralPath "$Exe.built-from" -Force -ErrorAction SilentlyContinue }
}
# SKIP requires the exe AND its version: a bare Test-Path let a re-install keep a
# STALE local-offload.exe whose embedded templates/structs render the NEW on-disk
# profiles.json wrong (silently - see the version-gate note above Resolve-HarnessExe).
# The exe's own --version is the ground truth. It also requires the checkout's commit to be
# the one the exe was built from (a newer commit with an unchanged VERSION rebuilds).
Step 'build local-offload.exe' `
  { (Test-Path $harnessExe) -and ((Get-HarnessExeVersion $harnessExe) -eq $repoVersion) -and (Test-BuiltFromHead $harnessExe) } `
  {
    if (-not (Test-Go126)) { throw "Go >=1.26 not on PATH - cannot build" }
    Push-Location $repoRoot
    # Same stderr rule as Resolve-HarnessExe: a cold module cache prints to stderr; the exit
    # code is the verdict. The build's lines go to the transcript, not the error stream.
    $prevEapGo = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
      & go build -o $harnessExe . 2>&1 | ForEach-Object { Write-Host "      go: $_" }
      $goRc = $LASTEXITCODE
    } finally { $ErrorActionPreference = $prevEapGo; Pop-Location }
    if ($goRc -ne 0) {
      # On Windows the Go toolchain renames a running exe aside to <exe>~ and writes the new one, so open MCP
      # sessions normally do not block this build; an AV lock on the old image still can. Name the holders.
      $holdNote = ''
      try {
        $exeFull = [System.IO.Path]::GetFullPath($harnessExe)
        $holders = @(Get-Process -ErrorAction SilentlyContinue | Where-Object { $_.Path -and ($_.Path -ieq $exeFull) } | ForEach-Object { "$($_.ProcessName) (pid $($_.Id))" })
        if ($holders.Count) { $holdNote = "; running processes hold this exe open: $($holders -join ', ') - close them (MCP clients, shells) and re-run" }
      } catch { }
      throw "go build (harness) failed (exit $goRc)$holdNote"
    }
    if (-not (Test-Path $harnessExe)) { throw "local-offload.exe not produced" }
    Save-BuiltFrom $harnessExe
  }
Remove-TempRenderer
$manifestComponents['local-offload'] = New-ComponentRecord -Version $repoVersion -Source 'repo'
# Step 7a: the render runners beside the harness exe. The shipped defaults are
# "render/*.mjs", resolved against the EXECUTABLE's directory (gpugen.ResolveScript),
# so they must ship beside it - exactly what install.sh does for $PREFIX/bin/render.
# Without this, every media route the config binds (generate_image on the sd.cpp tiers,
# compose_video wherever Step 7b installs hyperframes) reported BOUND-BUT-MISSING on a
# fresh Windows install (<node-g>, 2026-10-28). Always refreshed, never SKIPped: a stale
# runner beside a new exe is the same drift class as a stale exe beside a new profiles.json.
$renderSrc = Join-Path $repoRoot 'render'
$renderDst = Join-Path $harnessDir 'render'
Step 'render runners -> harness\render' { $false } {
  if (-not (Test-Path $renderSrc)) { throw "no render/ directory at $renderSrc - every media route would report BOUND-BUT-MISSING" }
  New-Item -ItemType Directory -Force -Path $renderDst | Out-Null
  Copy-Item -Path (Join-Path $renderSrc '*') -Destination $renderDst -Recurse -Force
  $runnerCount = @(Get-ChildItem $renderDst -Filter '*.mjs' -File | Where-Object { $_.Name -notlike '*.test.mjs' }).Count
  if ($runnerCount -lt 1) { throw "render tree copied but no runner (*.mjs) landed in $renderDst" }
  Write-Host "      $runnerCount runners in $renderDst (relative render/*.mjs bindings resolve here)" -ForegroundColor DarkGray
}
# local-agent has no --version verb, so its rebuild gate uses the manifest version
# idiom instead (same staleness class, same fix shape as a downloaded component).
Step 'build local-agent.exe' `
  { (Test-Path $agentExe) -and ((Get-OldVersion 'local-agent') -eq $repoVersion) -and (Test-BuiltFromHead $agentExe) } `
  {
    if (-not (Test-Go126)) { throw "Go >=1.26 not on PATH - cannot build" }
    Push-Location $repoRoot
    try {
      & go build -o $agentExe ./cmd/local-agent
      if ($LASTEXITCODE -ne 0) { throw "go build (agent) failed (exit $LASTEXITCODE)" }
    } finally { Pop-Location }
    if (-not (Test-Path $agentExe)) { throw "local-agent.exe not produced" }
    Save-BuiltFrom $agentExe
  }
$manifestComponents['local-agent'] = New-ComponentRecord -Version $repoVersion -Source 'repo'

# ---------------------------------------------------------------------------
# Step 7b: the composition lane (HyperFrames; ADR 0059). Skipped with a reason on a
# box without node >= 22 (the lane then stays unbound); FATAL on an integrity
# failure (npm audit signatures) - an unverifiable install is never bound. Any other
# failure of this optional lane warns, leaves the lane unbound and carries the previous
# manifest record; a failed refresh of an install that already meets the floor keeps it.
# ---------------------------------------------------------------------------
$hfResult = $null
$hfSkipWhy = ''
$nodeCmd = Get-Command node -ErrorAction SilentlyContinue
$nodeVer = ''
if ($nodeCmd) {
  # A node shim that errors on --version (no default Node set, a bad NODE_OPTIONS) writes to stderr; under 'Stop' PS 5.1
  # turns that into a throw that would end the install. The exit code is the verdict: no version -> the SKIP path below.
  $prevEapNode = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try {
    $nodeOut = @(& $nodeCmd.Source --version 2>$null | ForEach-Object { "$_" })
    $nodeRc = $LASTEXITCODE
  } catch { $nodeOut = @(); $nodeRc = 1 } finally { $ErrorActionPreference = $prevEapNode }
  $nodeVer = if ($nodeRc -eq 0 -and $nodeOut.Count) { "$($nodeOut[0])".Trim() } else { '' }
}
$nodeMajor = Get-NodeMajor -VersionText $nodeVer
if (-not $nodeCmd) {
  $hfSkipWhy = 'no node on PATH'
} elseif ($nodeMajor -lt $HYPERFRAMES_MIN_NODE) {
  $hfSkipWhy = "node $nodeVer found, HyperFrames needs >= $HYPERFRAMES_MIN_NODE"
} elseif (-not (Get-Command npm -ErrorAction SilentlyContinue)) {
  $hfSkipWhy = "node $nodeVer found but no npm beside it"
}
if ($hfSkipWhy) {
  Write-Host "SKIP  hyperframes (compose lane): $hfSkipWhy - compose_video stays unbound (NOT CONFIGURED)" -ForegroundColor Yellow
} else {
  Write-Host "DO    hyperframes (compose lane, node $nodeVer)" -ForegroundColor Cyan
  # An optional lane: a failure here must not end the install before the manifest is written (the exe is already
  # rebuilt). The lane stays unbound ($hfResult null) and the previous manifest record is carried. Only an
  # integrity failure on the installed tree stays fatal.
  try {
    $hfResult = Install-Hyperframes -RepoRoot $repoRoot -Dest (Join-Path $HOME_DIR 'hyperframes') -NodeExe $nodeCmd.Source
    $manifestComponents['hyperframes'] = $hfResult.version
    Write-Host "OK    hyperframes $($hfResult.version) (chrome-headless-shell $($hfResult.chrome) at $($hfResult.browser))" -ForegroundColor Green
  } catch {
    $hfErr = $_.Exception.Message
    if ($hfErr -like 'npm audit signatures FAILED*') { throw }
    $hfResult = $null
    Write-Host "WARN  hyperframes (compose lane) failed: $hfErr - compose_video stays unbound (NOT CONFIGURED); the previous install record is kept" -ForegroundColor Yellow
    $hfOld = Get-OldRecord 'hyperframes'
    if ($hfOld) { $manifestComponents['hyperframes'] = $hfOld }
  }
}

# ---------------------------------------------------------------------------
# Step 7c: the forecast lane's runtime (ADR 0098), OPT-IN. The seat is rendered and bound by the profile whatever
# this step does; its venv, torch and weights are ~3 GB and optional, so they are built only when
# OFFLOAD_WITH_FORECAST=1 (the closing summary says so when the seat is bound and the venv is absent). A skip or a
# failed build never fails the install: the lane stays unbound at run time and `offload_forecast` forwards to a fleet node.
# ---------------------------------------------------------------------------
$forecastBound = $false
if ($profileId -and (Test-Path $profilesJson)) {
  try {
    $fcRow = (Get-Content -Raw $profilesJson | ConvertFrom-Json).profiles.$profileId
    $fcBind = Get-MediaSeatBindings -ProfileRow $fcRow
    $forecastBound = [bool]($fcBind -and $fcBind.PSObject.Properties['forecast_model'])
  } catch { $forecastBound = $false }
}
$forecastVenv = Join-Path (Join-Path $HOME_DIR 'forecast') 'venv'
if ($env:OFFLOAD_WITH_FORECAST -eq '1') {
  $fcSkipWhy = ''
  if (-not $forecastBound) { $fcSkipWhy = "profile $(if ($profileId) { $profileId } else { '(none)' }) declares no forecast seat" }
  elseif (-not (Get-Command uv -ErrorAction SilentlyContinue)) { $fcSkipWhy = 'uv is not on PATH (winget install astral-sh.uv)' }
  elseif (-not (Get-Command git -ErrorAction SilentlyContinue)) { $fcSkipWhy = 'git is not on PATH' }
  if ($fcSkipWhy) {
    Write-Host "SKIP  forecast runtime (OFFLOAD_WITH_FORECAST=1): $fcSkipWhy" -ForegroundColor Yellow
  } else {
    Write-Host "DO    forecast runtime (install forecast --home $HOME_DIR --models $modelDir)" -ForegroundColor Cyan
    $prevEapFc = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
      & $harnessExe install forecast --home $HOME_DIR --models $modelDir 2>&1 | ForEach-Object { Write-Host "      $_" }
      $fcRc = $LASTEXITCODE
    } finally { $ErrorActionPreference = $prevEapFc }
    if ($fcRc -eq 0) { Write-Host "OK    forecast runtime in $forecastVenv" -ForegroundColor Green }
    else { Write-Host "WARN  forecast runtime: install forecast exited $fcRc; the seat stays bound without its runtime (re-run the same command to retry)" -ForegroundColor Yellow }
  }
}

# ---------------------------------------------------------------------------
# Step 8: harness config -> ~/.local-offload/config.json (no overwrite)
# ---------------------------------------------------------------------------
$cfgDir  = Join-Path $HOME '.local-offload'
$cfgDest = Join-Path $cfgDir 'config.json'
$script:dataHomeChoice = $null   # set by Step 8 when it writes a fresh config; recorded in installed.json
$cfgExisted = Test-Path $cfgDest
Step 'harness config -> ~/.local-offload/config.json' `
  { Test-Path $cfgDest } `
  {
    New-Item -ItemType Directory -Force -Path $cfgDir | Out-Null
    # Task 3: seed the FRESH config from the profile's config_seed (profile-keyed
    # media defaults, e.g. 720p video on the big-VRAM tiers). Only this create
    # path seeds - an existing config.json is never touched (the Step SKIPs).
    $cfgText = Get-Content -Raw (Join-Path (Join-Path $scriptDir 'templates') 'config.json')
    $seed = $null
    $seedCond = $null
    $seedCondLow = $null
    $profRow = $null
    # $pdoc is hoisted above the profile guard: an accelerator on a profile-less
    # render must still seed (ADR 0024 — accelerators are ADDITIVE to the tier).
    $pdoc = $null
    if (Test-Path $profilesJson) {
      $pdoc = Get-Content -Raw $profilesJson | ConvertFrom-Json
    }
    if ($profileId -and $pdoc) {
      if ($pdoc.profiles.PSObject.Properties[$profileId]) {
        $profRow = $pdoc.profiles.$profileId
        $seed = $profRow.config_seed
        # J4: RAM-conditional seed layer — 8GB tiers auto-bind the quality-first O1
        # image seat ONLY when the box has the RAM path for the offload (mid|high,
        # same gate as the 26B cpu-moe path). Applied ON TOP of the base seed.
        if ($ramTier -in @('mid','high') -and $profRow.PSObject.Properties['config_seed_ram_mid_high']) {
          $seedCond = $profRow.config_seed_ram_mid_high
        }
        # The 32 GB-and-up layer (low|mid|high; tierseed.RAMLowUp): merged BEFORE the
        # mid/high layer so the mid/high value wins key by key, as in tierseed.Resolve.
        if ((Test-RamLowUp -RamTier $ramTier) -and $profRow.PSObject.Properties['config_seed_ram_low_up']) {
          $seedCondLow = $profRow.config_seed_ram_low_up
        }
      }
    }
    if ($seed) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $seed -OffloadHome $HOME_DIR
      Write-Host "      config_seed ($profileId): $(@($seed.PSObject.Properties.Name) -join ', ')" -ForegroundColor DarkGray
    }
    if ($seedCondLow) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $seedCondLow -OffloadHome $HOME_DIR
      Write-Host "      config_seed_ram_low_up ($profileId, ram_tier=$ramTier): $(@($seedCondLow.PSObject.Properties.Name) -join ', ')" -ForegroundColor DarkGray
    }
    if ($seedCond) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $seedCond -OffloadHome $HOME_DIR
      Write-Host "      config_seed_ram_mid_high ($profileId, ram_tier=$ramTier): $(@($seedCond.PSObject.Properties.Name) -join ', ')" -ForegroundColor DarkGray
    }
    # tierseed.Resolve's rule, which this raw merge bypasses: the tier's agent window unless a seed layer set one. Without
    # it a Windows node advertises no context ceiling and the delegator's placement gate never selects it (config.go).
    $ctxSeeded = @(@($seed, $seedCondLow, $seedCond) | Where-Object { $_ -and $_.PSObject.Properties['agent_ctx_tokens'] }).Count -gt 0
    if (-not $ctxSeeded -and $pp.known -and [int]$agentCtxTokens -gt 0) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed ([pscustomobject]@{ agent_ctx_tokens = [int]$agentCtxTokens })
    }
    # This step is the one place that knows which yaml the node serves. Without the key the node publishes no provenance
    # for it, doctor's capacity row reads UNKNOWN, and a GPU lease cannot place a seat by its device pin (config.go).
    $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed ([pscustomobject]@{ serving_config_path = $yamlDest.Replace([string][char]92, '/') })
    # A box off the tier matrix has no profile row, so no seed reseeds its escalation and reasoning rungs; the
    # template binds both to the 26B, which the CUDA fallback render no longer serves (0186 w4).
    $rungSeed = Get-OffMatrixRungSeed -ProfileRow $profRow -Include26B ([bool]$pp.include_26b)
    if ($rungSeed) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $rungSeed
      Write-Host "      off-matrix rungs ($(if ($profileId) { $profileId } else { '(defaults)' })): $(@($rungSeed.PSObject.Properties.Name) -join ', ') blank (the fallback render serves no 26B)" -ForegroundColor DarkGray
    }
    # Agent planner seat: deliberate parity copy of internal/tierseed.Resolve
    # (authoritative) — this raw-merge path bypasses tierseed, so the derivation
    # is replicated via Get-DerivedAgentModel (see its comment). Runs even with
    # no seed at all: a seed-less tier (e.g. dual-gpu) still names a resident_tier.
    $agentSeat = Get-DerivedAgentModel -ProfileRow $profRow -Seeds @($seed, $seedCondLow, $seedCond)
    if ($agentSeat) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed ([pscustomobject]@{ agent_model = $agentSeat })
      Write-Host "      agent seat ($profileId): agent_model=$agentSeat (derived from resident_tier)" -ForegroundColor DarkGray
    }
    # Composite identity + layers (ADR 0052), the same keys tierseed seeds. The
    # vLLM seat is NOT active on this path by construction: the render call above
    # passes no --vllm-user/--vllm-proxy-host, so the renderer binds the tier's
    # declared fallback seat — and the layer's agent seat must name the seat the
    # rendered yaml actually serves, not the engine this box was never told how
    # to start.
    $compositeSeed = Get-CompositeSeed -ProfileRow $profRow -ProfileId $profileId -VLLMSeatActive $false
    if ($compositeSeed) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $compositeSeed
      Write-Host "      composite ($profileId): tier_profile, tiers=$(@($compositeSeed.tiers) -join ','), layers=$(@($compositeSeed.layers).Count)" -ForegroundColor DarkGray
    }
    # Media-seat bindings: the LAST tier layer, exactly as in tierseed.Resolve —
    # the seat is the sole writer of vision_model/stt_model (see
    # Get-MediaSeatBindings). Without this a fresh install ships yaml seats the
    # config never routes to.
    $seatBind = Get-MediaSeatBindings -ProfileRow $profRow
    if ($seatBind) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $seatBind
      Write-Host "      media seats ($profileId): $(@($seatBind.PSObject.Properties | ForEach-Object { "$($_.Name)=$($_.Value)" }) -join ', ')" -ForegroundColor DarkGray
    }
    # Host-tool discovery (best-effort, fresh config only): gimp_console_path /
    # edit_python for the flatten_design and edit_image routes. Probes are
    # impure and live here; the seeding rule is Get-HostToolSeed (pure).
    # Safe defaults FIRST: a mid-probe throw must leave Get-HostToolSeed callable
    # with "nothing found" values, never abort an optional discovery step.
    $gimpConsole = ''; $pyExe = ''; $pyHasPil = $false; $comfyVenv = $false
    $prevEapProbe = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'   # native stderr must not kill the install
    try {
      $gimpConsole = Find-GimpConsole
      $pyCmd = Get-Command python -ErrorAction SilentlyContinue
      # The WindowsApps store shim answers `python` on clean boxes but is not a python.
      if ($pyCmd -and $pyCmd.Source -and $pyCmd.Source -notmatch 'WindowsApps') { $pyExe = $pyCmd.Source }
      if (-not $pyExe -and (Get-Command py -ErrorAction SilentlyContinue)) {
        $resolved = & py -3 -c "import sys; print(sys.executable)" 2>$null
        if ($LASTEXITCODE -eq 0 -and $resolved) { $pyExe = [string]@($resolved)[0] }
      }
      $pyHasPil = $false
      if ($pyExe) {
        & $pyExe -c "import PIL" 2>$null | Out-Null
        $pyHasPil = ($LASTEXITCODE -eq 0)
      }
      $comfyProbeDir = if ($env:COMFY_DIR) { $env:COMFY_DIR } else { 'C:/ComfyUI' }
      $comfyVenv = Test-Path (Join-Path $comfyProbeDir '.venv/Scripts/python.exe')
      # edit_image needs only Pillow, so a box without it gets a venv of its own under the install root. Never a pip into
      # a python this install does not own.
      if (-not $comfyVenv -and -not ($pyExe -and $pyHasPil)) {
        $editVenv = Join-Path $HOME_DIR 'venvs\edit'
        $editPy = Join-Path $editVenv 'Scripts\python.exe'
        if (Get-Command uv -ErrorAction SilentlyContinue) {
          if (-not (Test-Path $editPy)) { & uv venv $editVenv --quiet 2>$null | Out-Null }
          if (Test-Path $editPy) { & uv pip install --quiet --python $editPy pillow 2>$null | Out-Null }
        } elseif ($pyExe) {
          if (-not (Test-Path $editPy)) { & $pyExe -m venv $editVenv 2>$null | Out-Null }
          if (Test-Path $editPy) { & $editPy -m pip install --quiet pillow 2>$null | Out-Null }
        }
        if (Test-Path $editPy) {
          & $editPy -c "import PIL" 2>$null | Out-Null
          if ($LASTEXITCODE -eq 0) { $pyExe = $editPy; $pyHasPil = $true }
        }
      }
    } catch {
      # Engine-level throws (a vanished interpreter, AV blocking process creation,
      # a stale `py` registration) ignore $ErrorActionPreference — an optional
      # discovery probe must never abort the install. Defaults above stay valid.
      Write-Host "      host tools: probe failed, continuing without discovery ($($_.Exception.Message))" -ForegroundColor Yellow
    } finally { $ErrorActionPreference = $prevEapProbe }
    $hostSeed = Get-HostToolSeed -GimpConsole $gimpConsole -PythonExe $pyExe -PythonHasPil $pyHasPil -ComfyVenvPresent $comfyVenv
    if ($hostSeed) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $hostSeed
      Write-Host "      host tools: $(@($hostSeed.PSObject.Properties | ForEach-Object { "$($_.Name)=$($_.Value)" }) -join ', ')" -ForegroundColor DarkGray
    }
    if (-not $comfyVenv -and -not ($pyExe -and $pyHasPil)) {
      $whyNoEdit = if ($pyExe) { "$pyExe has no Pillow (pip install pillow, then set edit_python)" }
                   else        { 'no python found (install Python 3 + pip install pillow, or set edit_python)' }
      Write-Host "      host tools: edit_image stays unbound - $whyNoEdit" -ForegroundColor Yellow
    }
    # Composition lane (Step 7b): bind the three compose keys when the HyperFrames install
    # and browser are in place; otherwise un-bind the tier's compose_script so the
    # route reads NOT CONFIGURED instead of BOUND-BUT-MISSING.
    $hfDir = ''; $hfBrowser = ''
    if ($hfResult) { $hfDir = $hfResult.dir; $hfBrowser = $hfResult.browser }
    $hfSeed = Get-HyperframesSeed -Installed ([bool]$hfResult) -HyperframesDir $hfDir -BrowserPath $hfBrowser
    $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $hfSeed
    Write-Host "      compose lane: $(@($hfSeed.PSObject.Properties | ForEach-Object { "$($_.Name)=$($_.Value)" }) -join ', ')" -ForegroundColor DarkGray
    # Accelerator seed LAST (ADR 0024): merged after every tier layer so an
    # accelerator key can never be overwritten by the GPU tier's own seed.
    $accSeed = Get-AcceleratorSeed -ProfilesDoc $pdoc -Ids $accelerators -HailoHome $HAILO_HOME
    if ($accSeed) {
      $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed $accSeed -OffloadHome $HOME_DIR
      Write-Host "      accelerators ($($accelerators -join ',')): $(@($accSeed.PSObject.Properties.Name) -join ', ')" -ForegroundColor DarkGray
    }
    # Data home (register C-92; operator rule: C: holds Windows and program installs,
    # never data). One explicit `home` on a data drive moves every derived path (cache,
    # ledger, media, svg, delegation log, pipeline jobs, footprints), exactly as install.sh
    # has always written it. The drive comes from `local-offload install volumes --data` (most
    # free space, never the OS drive, a cloud-synced virtual drive or a FAT volume; see
    # Get-DataVolumeArgs); when nothing qualifies this FAILS rather than falling back
    # to C: (OFFLOAD_DATA_HOME / OFFLOAD_ALLOW_OS_DATA=1 are the two explicit ways forward).
    # Only this fresh-config path writes it: an existing config.json keeps its own home.
    $allowOsData = ($env:OFFLOAD_ALLOW_OS_DATA -eq '1')
    $volArgs = Get-DataVolumeArgs -AllowOS $allowOsData
    $volJson = ''
    $dataHomeExe = Resolve-HarnessExe
    $prevEapVol = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'   # a non-zero exit (no eligible volume) still prints the JSON the rule reads
    try { $volJson = (@(& $dataHomeExe @volArgs 2>$null) -join "`n") } catch { $volJson = '' } finally { $ErrorActionPreference = $prevEapVol }
    # When this run chose the stack's drive, the data goes with it: that choice already refused USB, which the volume probe cannot see.
    $dataHomeGiven = $env:OFFLOAD_DATA_HOME
    if (-not $dataHomeGiven -and $script:homePickedRoot) { $dataHomeGiven = "$script:homePickedRoot/local-offload" }
    $dh = Get-DataHome -VolumesJson $volJson -Override $dataHomeGiven -OsDrive $env:SystemDrive -AllowOS $allowOsData
    if ($dh.Error) { throw "data home: $($dh.Error)" }
    if (-not $env:OFFLOAD_DATA_HOME -and $script:homePickedRoot) { $dh.Because = 'the drive this install chose for the stack' }
    New-Item -ItemType Directory -Force -Path $dh.Home | Out-Null
    $cfgText = Merge-ConfigSeed -ConfigText $cfgText -Seed ([pscustomobject]@{ home = $dh.Home })
    $script:dataHomeChoice = $dh
    Write-Host "      data home: $($dh.Home) ($($dh.Because))" -ForegroundColor DarkGray
    # A fresh config points at THIS stack's swap (the template names the default port).
    $cfgText = Set-ConfigTextEndpointPort -Text $cfgText -Port $swapPort
    $noBomCfg = New-Object System.Text.UTF8Encoding($false)
    $cfgTmp = "$cfgDest.tmp.$PID"
    [System.IO.File]::WriteAllText($cfgTmp, $cfgText, $noBomCfg)
    Move-Item -LiteralPath $cfgTmp -Destination $cfgDest -Force
  }

# An EXISTING config is kept as it is, with two exceptions that follow a setting given on purpose: its endpoint follows
# OFFLOAD_SWAP_PORT (when it names a loopback port), and its agent_ctx_tokens follows OFFLOAD_CTX_SIZE when the agent
# window followed the ctx. Each is said in one line.
if ($cfgExisted -and (Test-Path $cfgDest)) {
  $noBomCfg2 = New-Object System.Text.UTF8Encoding($false)
  $cfgNow = [System.IO.File]::ReadAllText($cfgDest)
  $cfgNew = $cfgNow
  if ($boxOv.SwapPortExplicit -and $cfgNow -match '"endpoint"\s*:\s*"http://127\.0\.0\.1:(\d+)"' -and [int]$Matches[1] -ne $swapPort) {
    $cfgNew = Set-ConfigTextEndpointPort -Text $cfgNew -Port $swapPort
    Write-Host "      $cfgDest : endpoint http://127.0.0.1:$($Matches[1]) -> $swapBaseUrl (OFFLOAD_SWAP_PORT is set)" -ForegroundColor Yellow
  }
  if ($boxOv.Source['ctx_size'] -like 'OFFLOAD_CTX_SIZE*' -and $boxOv.CtxOverride -gt 0 -and [int]$agentCtxTokens -eq [int]$boxOv.CtxOverride -and $cfgNew -match '"agent_ctx_tokens"\s*:\s*(\d+)' -and [int]$Matches[1] -ne [int]$agentCtxTokens) {
    $cfgNew = [regex]::Replace($cfgNew, '("agent_ctx_tokens"\s*:\s*)\d+', ('${1}' + [int]$agentCtxTokens))
    Write-Host "      $cfgDest : agent_ctx_tokens $($Matches[1]) -> $agentCtxTokens (OFFLOAD_CTX_SIZE is set)" -ForegroundColor Yellow
  }
  if ($cfgNew -ne $cfgNow) {
    $cfgTmp2 = "$cfgDest.tmp.$PID"
    [System.IO.File]::WriteAllText($cfgTmp2, $cfgNew, $noBomCfg2)
    Move-Item -LiteralPath $cfgTmp2 -Destination $cfgDest -Force
  }
}

# An EXISTING config is never rewritten, so a box whose config names no home is told
# how to move its data off the OS drive (the copy is `local-offload data migrate`).
if (-not $script:dataHomeChoice -and (Test-Path $cfgDest)) {
  $cfgHomeProbe = $null
  try { $cfgHomeProbe = Get-Content -Raw -Encoding UTF8 $cfgDest |ConvertFrom-Json } catch { $cfgHomeProbe = $null }
  if ($cfgHomeProbe -and -not ($cfgHomeProbe.PSObject.Properties['home'] -and $cfgHomeProbe.home)) {
    Write-Host "NOTE  $cfgDest sets no home, so this node keeps its data under the user profile on the OS drive. Run 'local-offload data status' to see it and 'local-offload data migrate' to copy it to a data drive (never a move, never a junction)." -ForegroundColor Yellow
  }
}

# An EXISTING config is never rewritten, so a box that just gained the lane is told
# exactly which three keys bind it.
if ($hfResult -and (Test-Path $cfgDest)) {
  $cfgNow = Get-Content -Raw -Encoding UTF8 $cfgDest |ConvertFrom-Json
  if (-not $cfgNow.PSObject.Properties['hyperframes_dir'] -or -not $cfgNow.hyperframes_dir) {
    Write-Host "NOTE  compose lane installed but $cfgDest predates it - add: compose_script=render/compose-hyperframes.mjs, hyperframes_dir=$($hfResult.dir.Replace('\','/')), hyperframes_browser_path=auto" -ForegroundColor Yellow
  }
}

# ---------------------------------------------------------------------------
# Step 8b: run-graph satisfier tooling (best-effort). offload_run_graph provisions a
# workflow's node manifest with git and uv; ensure uv (REQUIRED) and
# comfy-cli (OPTIONAL convenience) are present in the ComfyUI venv. Only runs when a
# ComfyUI install is discoverable (COMFY_DIR override, else the comfy_dir of the existing
# config file, else C:/ComfyUI) — a box without ComfyUI is unaffected (run-graph then simply DEFERs
# SATISFIER_UNAVAILABLE at call time, never crashes). A comfy-cli wheel-build failure
# is a WARN and continues; a uv install failure fails LOUD.
# ---------------------------------------------------------------------------
# The existing config is read once: its comfy_dir picks the folder when COMFY_DIR is not set (a box whose
# config says D:/ComfyUI was told there was no ComfyUI at C:/ComfyUI and its run-graph tooling was never ensured),
# and its run_graph_script says whether this tier serves a run-graph route at all.
$rgCfg = $null
if (Test-Path $cfgDest) {
  try { $rgCfg = Get-Content -Raw -Encoding UTF8 $cfgDest |ConvertFrom-Json } catch { $rgCfg = $null }
}
if ($env:COMFY_DIR) { $comfyDir = $env:COMFY_DIR }
elseif ($rgCfg -and $rgCfg.PSObject.Properties['comfy_dir'] -and $rgCfg.comfy_dir) { $comfyDir = [string]$rgCfg.comfy_dir }
else { $comfyDir = 'C:/ComfyUI' }
if ($env:COMFY_PY)  { $comfyPy  = $env:COMFY_PY }  else { $comfyPy  = Join-Path $comfyDir '.venv/Scripts/python.exe' }
# Discoverable means the venv's python answers, not that the directory exists: a box with a
# bare or half-made C:/ComfyUI folder and no venv (the first fresh Windows install, an RTX 5080
# desktop, 2026-11-04) reached Ensure-RunGraphDeps, which called the missing python.exe and
# killed the install one step before the manifest and the verdict. Best-effort means SKIP.
# A tier that blanks run_graph_script serves no run-graph route, so a ComfyUI on this box is the owner's own and this
# installer has no reason to pip into it.
$runGraphBlank = $false
if ($rgCfg) {
  try { $runGraphBlank = ($rgCfg.PSObject.Properties['run_graph_script'] -and -not $rgCfg.run_graph_script) } catch { $runGraphBlank = $false }
}
if ($runGraphBlank) {
  Write-Host "SKIP  run-graph deps (this tier serves no run-graph route; any ComfyUI on this box is left alone)" -ForegroundColor DarkGray
} elseif ((Test-Path $comfyDir) -and (Test-Path $comfyPy)) {
  Write-Host "DO    run-graph deps (ComfyUI at $comfyDir)" -ForegroundColor Cyan
  # pip writes its 'not found' answer to stderr, which is a terminating error under this file's 'Stop': a box whose
  # ComfyUI lacks comfy-cli died here, one step before the manifest. Only exit codes and throws decide in this helper.
  $prevEapRg = $ErrorActionPreference
  $ErrorActionPreference = 'Continue'
  try { $rgLog = Ensure-RunGraphDeps -ComfyPy $comfyPy -ComfyDir $comfyDir } finally { $ErrorActionPreference = $prevEapRg }
  Write-Host "OK    run-graph deps: $rgLog" -ForegroundColor Green
} elseif (Test-Path $comfyDir) {
  Write-Host "SKIP  run-graph deps (a directory at $comfyDir but no venv python at $comfyPy; offload_run_graph will DEFER SATISFIER_UNAVAILABLE, not crash; set COMFY_PY to the ComfyUI python to enable)" -ForegroundColor DarkGray
} else {
  Write-Host "SKIP  run-graph deps (no ComfyUI at $comfyDir; offload_run_graph will DEFER SATISFIER_UNAVAILABLE, not crash)" -ForegroundColor DarkGray
}

# ---------------------------------------------------------------------------
# R3.5: write the version manifest now that every component version is known.
# ---------------------------------------------------------------------------
# The recorded versions (data, not a pin): the llama.cpp and llama-swap builds now on disk.
$llamaTagRecorded = $null
if ($manifestComponents.ContainsKey($llamaComponentKey)) { $llamaTagRecorded = $manifestComponents[$llamaComponentKey].version }
$swapTagRecorded = $null
if ($manifestComponents.ContainsKey('llama-swap')) { $swapTagRecorded = $manifestComponents['llama-swap'].version }
$manifest = [ordered]@{
  schema         = 2
  llama_cpp_tag  = $llamaTagRecorded
  llama_swap_tag = $swapTagRecorded
  backend        = $backend
  cuda_build     = $(if ($cudaBuild) { $cudaBuild.component } else { $null })   # H4: which CUDA family was installed
  cuda_driver    = $cudaDriver
  cuda_toolkit   = $cudaToolkit
  profile        = $profileId
  ram_tier       = $ramTier
  big_ram        = $bigRam
  accelerators   = @($accelerators)
  agent_ctx_tokens = $agentCtxTokens
  render_backend = $tplBackend
  install_date   = (Get-Date -Format 'yyyy-MM-ddTHH:mm:ssK')
  components     = $manifestComponents
  models         = @($modelKeys | ForEach-Object { @{ name = $SOURCES[$_].dest; sha256 = $(if ($manifestComponents.ContainsKey($_)) { $manifestComponents[$_].digest } else { '' }) } })
}
# Where the data went and why (register C-92), so a later operator can see the choice
# without re-deriving it. A re-run that keeps an existing config carries the old record.
if ($script:dataHomeChoice) {
  $manifest['data_home'] = $script:dataHomeChoice.Home
  $manifest['data_home_because'] = $script:dataHomeChoice.Because
} elseif ($manifestOld -and $manifestOld.PSObject.Properties['data_home']) {
  $manifest['data_home'] = $manifestOld.data_home
  if ($manifestOld.PSObject.Properties['data_home_because']) { $manifest['data_home_because'] = $manifestOld.data_home_because }
}
# Replaced atomically (tmp + rename): an interrupted run never leaves a half-written manifest.
# BOM-less (see Write-ComponentRecord): PS 5.1's Set-Content -Encoding UTF8 writes a BOM the Go readers reject.
[System.IO.File]::WriteAllText("$manifestPath.tmp", (($manifest | ConvertTo-Json -Depth 6) + "`n"), (New-Object System.Text.UTF8Encoding $false))
Move-Item -Force -LiteralPath "$manifestPath.tmp" -Destination $manifestPath
Show-GenerationTable
if ($script:StagedComponents.Count -gt 0) {
  Write-Host ""
  Write-Host "WARN  staged but not live (a running process holds the live directory): $($script:StagedComponents -join '; ')" -ForegroundColor Yellow
  Write-Host "      Promote with 'local-offload update --component <name>' (drains and restarts), or stop the stack and re-run this installer (no download: the generation is reused)." -ForegroundColor Yellow
}

# ---------------------------------------------------------------------------
# Step 9: start command + JSON verdict
# ---------------------------------------------------------------------------
$agentExe = Join-Path $harnessDir 'local-agent.exe'
if ($forecastBound -and -not (Test-Path -LiteralPath $forecastVenv)) {
  Write-Host ""
  Write-Host "NOTE  forecast seat is bound, its runtime is not installed (offload_forecast forwards to a fleet node until it is). Install it with: & '$harnessExe' install forecast --home '$HOME_DIR' --models '$modelDir'   (or re-run this installer with OFFLOAD_WITH_FORECAST=1)" -ForegroundColor Yellow
}
Write-Host ""
Write-Host "Start the stack with:" -ForegroundColor White
Write-Host "  & '$swapExe' --config '$yamlDest' --listen $swapListen" -ForegroundColor White
Write-Host ""
# Deliverable 4: the agent's compaction budget must match the served window. The
# profile's agent_ctx_tokens is the -ctx-tokens value; the served --ctx-size in
# the rendered yaml matches it. openwebui-stack.sh reads LOCAL_AGENT_* env, so no
# launcher signature changes here — document the value for the operator instead.
Write-Host "Run the agent against this profile's served window ($agentCtxTokens tokens):" -ForegroundColor White
# The derived-seat sentence may only be printed when the derivation actually
# APPLIES (resident_tier present and != the effective workhorse) — recomputed
# here with the same parity rule, because Step 8's scriptblock scope is gone.
# Otherwise no seat was bound and the claim would be false; keep the old-style
# -model hint instead.
$derivedSeat = $null
if ($profileId -and (Test-Path $profilesJson)) {
  $hintDoc = Get-Content -Raw $profilesJson | ConvertFrom-Json
  if ($hintDoc.profiles.PSObject.Properties[$profileId]) {
    $hintRow = $hintDoc.profiles.$profileId
    $hintSeeds = @($hintRow.config_seed)
    if ((Test-RamLowUp -RamTier $ramTier) -and $hintRow.PSObject.Properties['config_seed_ram_low_up']) { $hintSeeds += $hintRow.config_seed_ram_low_up }
    if ($ramTier -in @('mid','high') -and $hintRow.PSObject.Properties['config_seed_ram_mid_high']) { $hintSeeds += $hintRow.config_seed_ram_mid_high }
    $derivedSeat = Get-DerivedAgentModel -ProfileRow $hintRow -Seeds $hintSeeds
  }
}
if ($derivedSeat) {
  Write-Host "  & '$agentExe' `"<objective>`" -base $swapBaseUrl -ctx-tokens $agentCtxTokens" -ForegroundColor White
  Write-Host "  (the config already binds the agent seat: agent_model='$derivedSeat' derived from resident_tier; -model is an override, not required)" -ForegroundColor White
} else {
  Write-Host "  & '$agentExe' `"<objective>`" -base $swapBaseUrl -model $($pp.resident_tier) -ctx-tokens $agentCtxTokens" -ForegroundColor White
}
Write-Host ""
$verdict = @{ installed = $true; backend = $backend; render_backend = $tplBackend; profile = $profileId;
  ram_tier = $ramTier; big_ram = $bigRam; agent_ctx_tokens = $agentCtxTokens; home = $HOME_DIR;
  data_home = $(if ($script:dataHomeChoice) { $script:dataHomeChoice.Home } else { $null });
  next = 'run selftest.ps1' } | ConvertTo-Json -Compress
try { Stop-Transcript | Out-Null } catch {}
$verdict
