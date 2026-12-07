// wf-ltx25-i2v.mjs — LTX-2.5 22B distilled IMAGE-TO-VIDEO with JOINT AUDIO.
//
// The 32GB-class video seat, selected by the measured 2026-08-12 three-way
// (matched still/prompt/seed, idle GPU): LTX-2.5 distilled int8 beat Wan 2.2
// Q8 and MiniMax-H3 on every axis at once — 1920×1088 @ 24 fps WITH a jointly
// generated soundtrack in 247 s for a 5 s clip, vs Wan's 1280×720 @ 16 fps,
// silent, 1134 s (and Wan OOMs outright at its shipped vv=7.0). Bound as the
// `ltx25` family per the Seat Frontier plan Leg 3 (execution of that verdict).
//
// Graph = the official ComfyUI `video_ltx2_5_i2v` template, converted UI→API by
// ComfyUI's own frontend (app.graphToPrompt — the purpose-built converter; a
// hand conversion is where wiring bugs hide), with the bench-proven deltas:
//   · PROMPT-ENHANCER BRANCH DELETED (the template's gemma4_e2b
//     TextGenerateLTX2Prompt path, 10.28 GB of extra weights): the harness
//     caller already does better prompt expansion on llama-swap; the branch is
//     removed, not just switched off, so its weights are never touched.
//   · `conv` VIDEO VAE — the convrot int8 transformer pairs with the conv
//     video VAE file (filename swap through the generic VAELoader).
//   · Duration/dims computed HERE (seconds × fps + 1; stage-1 at half
//     resolution, /32-aligned) instead of the template's math-expression
//     nodes — same arithmetic, no autogrow-input serialization headaches.
//   · Caller-pinned seeds: stage-1 uses `seed`, the refine pass `seed + 1`
//     (the template randomises both, which makes comparisons meaningless).
//
// Two-stage recipe (both passes distilled: fixed ManualSigmas, dual CFG 1/1,
// euler_ancestral — do NOT swap in step-count/cfg knobs, the distillation is
// the recipe): base pass at half resolution with the still injected
// (LTXVImgToVideoInplace strength 0.7) and an empty audio latent jointly
// denoised; then LTXVLatentUpsampler ×2 → refine pass (strength 1.0, the
// 4-sigma tail) re-using the stage-1 AUDIO latent; tiled video decode + audio
// VAE decode → CreateVideo (AAC + h264 in one output).
//
// POOLED LOADING (house 32GB-pool doctrine): the 20 GB int8 transformer does
// not fit a single 16 GB card — when poolVvramGb > 0 it loads through
// ComfyUI-MultiGPU's UNETLoaderDisTorch2MultiGPU in RATIO mode, the shape
// proven for the krea2 image seat (expert-mode strings are a structural no-op
// on this node — see wf-krea2.mjs; pooled serving also requires the
// --disable-dynamic-vram launch flag until MultiGPU #191 lands upstream).
// poolVvramGb <= 0 loads the plain UNETLoader (single-big-card fleet tiers).
//
// TEXT ENCODER / VAE DEVICE (fixed 2026-09-24, same defect as wf-krea2.mjs —
// see that file's header for the measured A/B): the stock `CLIPLoader`/
// `VAELoader` nodes' "device" input only offers "default"/"cpu", and
// "default" is ComfyUI's own fastest-first pick, independent of
// poolCompute/poolDonor — on the reference tier that is the display card.
// When poolVvramGb > 0 the Gemma text encoder and both VAEs (video + audio)
// load through ComfyUI-MultiGPU's `CLIPLoaderMultiGPU`/`VAELoaderMultiGPU`
// pinned to poolDonor instead. poolVvramGb <= 0 keeps the plain nodes
// (comfy_cuda_device already pins the whole process to one card there).
//
// CARD-ONLY PLACEMENT (multicard: { residentGb, teAllocation }; comfy-video.mjs --wan-placement multicard --model ltx25, planned by
// render/wan-multicard.mjs): the 20 GiB int8 DiT and the 14 GiB Gemma encoder go on the lease's two non-display cards through the DisTorch2
// loaders, the donor is the other card and never system RAM. cuda:0 is the COMPUTE card and cuda:1 the STORAGE card: the reverse of the Wan
// graph, because an int8 DiT that computes on any device but cuda:0 faults with an illegal memory access (ComfyUI-MultiGPU #220, archived,
// no fix coming), so the launch lists the compute card first (wan-multicard.mjs multicardLaunch, order "compute-first"). The DiT keeps
// `residentGb` on the compute card and the rest on the storage card; the encoder is built off the cards and split over both
// (OffloadCLIPLoaderDisTorch2); both VAEs sit on the storage card. The DiT and the encoder do not fit the two cards together, so
// OffloadFreeAfterEncode (render/comfyui-ext) takes the encoder off the cards after the prompt is encoded and before the first sampler
// places the DiT; OffloadFreeForDecode (check off: the decode is tiled) frees the cards of the DiT after the second sampler and before the
// two decodes on the storage card. multicard and poolVvramGb are exclusive.

/** Distilled two-pass schedules from the official template (fixed, part of the recipe). */
export const LTX25_BASE_SIGMAS = "1.0, 0.99375, 0.9875, 0.98125, 0.975, 0.909375, 0.725, 0.421875, 0.0";
export const LTX25_REFINE_SIGMAS = "0.85, 0.7250, 0.4219, 0.0";
/** The template's own negative (applies at the conditioning level; dual CFG stays 1/1). */
export const LTX25_TEMPLATE_NEGATIVE = "pc game, console game, video game, cartoon, childish, ugly";

/**
 * The card-only placement's devices, as ComfyUI numbers them under the compute-first launch (wan-multicard.mjs): cuda:0 is the COMPUTE card, cuda:1 the
 * STORAGE card. The reverse of the Wan graph's pair (wf-wan22-i2v.mjs), because the int8 DiT faults with an illegal memory access when it computes on
 * any device but cuda:0 (ComfyUI-MultiGPU #220).
 */
export const LTX25_COMPUTE_DEVICE = "cuda:0";
export const LTX25_STORAGE_DEVICE = "cuda:1";
/** GiB of the DiT kept on the compute card (the storage card holds the rest, about 11 GiB, and both VAEs). Measured at 1280x704x121: peaks 11.54 GiB compute, 12.71 GiB storage. */
export const LTX25_RESIDENT_GB_DEFAULT = 9;
/** The DiT's attention kernel under the card-only placement: torch's scaled-dot-product attention, or ComfyUI's int8 one (comfy_kitchen, set by the core ModelAttentionBackend node). */
export const LTX25_ATTENTION_PYTORCH = "pytorch";
export const LTX25_ATTENTION_KITCHEN = "kitchen";
export const LTX25_ATTENTION_SPARSE = "sparse";
export const LTX25_ATTENTIONS = Object.freeze([LTX25_ATTENTION_PYTORCH, LTX25_ATTENTION_KITCHEN, LTX25_ATTENTION_SPARSE]);
// ComfyUI's Block Sparse Attention node at its own defaults (sol-attn, training-free): the threshold in score sigmas, the share of the schedule that stays
// dense first, the sequence length under which it stays dense, and the extra top-scoring tokens each query block keeps.
export const LTX25_SPARSE = Object.freeze({ tau: 1.3, startPercent: 0.2, minTokens: 12288, extraTokens: 256 });
/** The DisTorch2 split of the Gemma encoder over the two cards: 7 GiB on the compute card, the rest on the storage card (measured 7.07 and 7.26 GiB allocated). */
export const LTX25_TE_ALLOCATION_DEFAULT = `${LTX25_COMPUTE_DEVICE},7gb;${LTX25_STORAGE_DEVICE},*`;

/**
 * cardOnlyAllocation: a DisTorch2 byte allocation string a card-only placement may hand the loaders, or a throw that says why not. DisTorch2 gives what the
 * quotas leave over to the string's wildcard device, and with no wildcard that device is the CPU, which is system RAM (ComfyUI-MultiGPU distorch_2.py,
 * calculate_fraction_from_byte_expert_string): so the string must end the model on a card, with exactly one `cuda:N,*`, and may name no cpu device at all.
 * A set of more than two cards hands its strings over (wan-multicard.mjs ltxAllocation); the two-card defaults above pass the same test.
 */
export function cardOnlyAllocation(text, what) {
  const parts = String(text || "").split(";").map((p) => p.trim()).filter(Boolean);
  const bad = (why) => new Error(`buildLtx25I2V: the ${what} allocation ${JSON.stringify(text)} ${why}`);
  if (parts.length === 0) throw bad("names no device");
  let wild = 0;
  for (const p of parts) {
    const m = /^cuda:(\d+),\s*(\*|\d+(?:\.\d+)?gb)$/i.exec(p);
    if (!m) throw bad(`has the entry ${JSON.stringify(p)}, which is not cuda:<n>,<GiB>gb or cuda:<n>,* (a cpu entry would put weights in system RAM)`);
    if (m[2] === "*") wild++;
  }
  if (wild !== 1) throw bad(`has ${wild} wildcard entries: exactly one card takes what the quotas leave (without one DisTorch2 sends it to the CPU, which is system RAM)`);
  return parts.join(";");
}

export function buildLtx25I2V({
  imagePath, prompt, negative = "",
  transformer = "ltx-2.5-22b-distilled-transformer-comfy-int8-convrot.safetensors",
  textEncoder = "gemma4-12b-with-proj-ltx-2.5-comfy-int8-convrot.safetensors",
  videoVae = "ltx-2.5-video-vae-conv-bf16.safetensors",
  audioVae = "ltx-2.5-audio-vae-bf16.safetensors",
  latentUpscaler = "ltx-2.5-latent-spatial-upscaler-x2-bf16-1.0.safetensors",
  width = 1920, height = 1088,          // final resolution; bench-proven flagship setting
  length = 0, seconds = 5, frameRate = 24,
  seed = Math.floor(Math.random() * 1e15),
  i2vStrengthBase = 0.7, i2vStrengthRefine = 1.0,
  imgCompression = 18, resizeLonger = 1536,
  poolVvramGb = 0, poolCompute = "cuda:0", poolDonor = "cuda:1",
  multicard = null,                      // { residentGb, teAllocation, ditAllocation, vaeDevice, decodeFramesDevice }: the card-only placement (header)
  filenamePrefix = "render_ltx25",
} = {}) {
  if (!imagePath) throw new Error("buildLtx25I2V: imagePath is required");
  if (!prompt) throw new Error("buildLtx25I2V: prompt is required");
  if (!Number.isFinite(width) || width <= 0 || !Number.isFinite(height) || height <= 0) {
    throw new Error(`buildLtx25I2V: width/height must be positive, got ${width}x${height}`);
  }
  if (!Number.isFinite(poolVvramGb) || poolVvramGb < 0) {
    throw new Error(`buildLtx25I2V: poolVvramGb must be >= 0, got ${poolVvramGb}`);
  }
  if (multicard && poolVvramGb > 0) {
    throw new Error("buildLtx25I2V: multicard and poolVvramGb are two placements of the same DiT; pass one of them");
  }
  const residentGb = multicard ? Number(multicard.residentGb ?? LTX25_RESIDENT_GB_DEFAULT) : 0;
  if (multicard && (!Number.isFinite(residentGb) || residentGb < 0)) {
    throw new Error(`buildLtx25I2V: multicard.residentGb must be >= 0, got ${multicard.residentGb}`);
  }
  const teAllocation = multicard ? cardOnlyAllocation(multicard.teAllocation || LTX25_TE_ALLOCATION_DEFAULT, "text encoder") : "";
  // A set of more than two cards hands over the DiT's whole split (multicard.ditAllocation: one quota per card, wan-multicard.mjs ltxAllocation) and the card
  // both VAEs sit on (multicard.vaeDevice); absent, they are the two-card ones: the share on the compute card, the rest and both VAEs on the storage card.
  const ditAllocation = multicard
    ? cardOnlyAllocation(multicard.ditAllocation || `${LTX25_COMPUTE_DEVICE},${Number(residentGb.toFixed(2))}gb;${LTX25_STORAGE_DEVICE},*`, "DiT")
    : "";
  const vaeDevice = multicard ? String(multicard.vaeDevice || LTX25_STORAGE_DEVICE) : "";
  if (multicard && !/^cuda:\d+$/.test(vaeDevice)) {
    throw new Error(`buildLtx25I2V: multicard.vaeDevice must be a card (cuda:<n>), got ${JSON.stringify(multicard.vaeDevice)}`);
  }
  // A clip whose frames do not fit beside the VAE is decoded one temporal tile at a time by the harness's node, the frames kept on this card
  // (multicard.decodeFramesDevice, wan-multicard.mjs ltxDecode); absent, the decode is the template's VAEDecodeTiled.
  const framesDevice = multicard && multicard.decodeFramesDevice ? String(multicard.decodeFramesDevice) : "";

  // the cards that decode temporal tiles beside the VAE's own (the planner's list, the launch's device names)

  const decodeDevices = multicard && typeof multicard.decodeDevices === "string" ? multicard.decodeDevices.trim() : "";
  if (framesDevice && !/^cuda:\d+$/.test(framesDevice)) {
    throw new Error(`buildLtx25I2V: multicard.decodeFramesDevice must be a card (cuda:<n>), got ${JSON.stringify(multicard.decodeFramesDevice)}`);
  }
  // The card-only placement's two speed switches (wan-multicard.mjs ltxAttention, ltxCompute). `attention: "kitchen"` puts ComfyUI's own
  // ModelAttentionBackend node on the DiT (its int8 attention kernel, the DiT only: the text encoder keeps its own). `computeOnCards` puts the
  // harness's OffloadComputeOnCards node on it, so each transformer block runs on the card that stores it. Both sit between the loader and the guiders.
  const attention = multicard ? String(multicard.attention || LTX25_ATTENTION_PYTORCH) : LTX25_ATTENTION_PYTORCH;
  if (!LTX25_ATTENTIONS.includes(attention)) {
    throw new Error(`buildLtx25I2V: multicard.attention must be ${LTX25_ATTENTIONS.join("|")}, got ${JSON.stringify(multicard.attention)}`);
  }
  const computeOnCards = !!(multicard && multicard.computeOnCards);
  // the cards whose stored blocks the router does not run in place (a display card stores and never computes), as the launch's device names
  const computeSkip = computeOnCards && typeof multicard.computeSkip === "string" ? multicard.computeSkip.trim() : "";
  if (!negative) negative = LTX25_TEMPLATE_NEGATIVE;
  // Template arithmetic, done here: final dims /32-aligned (ResolutionSelector
  // multiple=32); stage-1 runs at exactly half; length = seconds*fps + 1 unless
  // the caller passed an explicit frame count.
  width = Math.max(64, Math.floor(width / 32) * 32);
  height = Math.max(64, Math.floor(height / 32) * 32);
  if (!length || length <= 0) length = Math.round(seconds * frameRate) + 1;

  const loader = multicard
    ? {
        class_type: "UNETLoaderDisTorch2MultiGPU",
        inputs: {
          unet_name: transformer, weight_dtype: "default",
          compute_device: LTX25_COMPUTE_DEVICE, virtual_vram_gb: 0,
          donor_device: "cpu",           // the donors are the storage cards, named in the allocation string, never system RAM
          expert_mode_allocations: ditAllocation,
          eject_models: false,
        },
      }
    : poolVvramGb > 0
    ? {
        class_type: "UNETLoaderDisTorch2MultiGPU",
        inputs: {
          unet_name: transformer, weight_dtype: "default",
          compute_device: poolCompute, virtual_vram_gb: poolVvramGb,
          donor_device: poolDonor,
          expert_mode_allocations: "",   // ratio mode ONLY (see wf-krea2.mjs header)
          eject_models: true,
        },
      }
    : { class_type: "UNETLoader", inputs: { unet_name: transformer, weight_dtype: "default" } };

  // keepResident: when a 3+ card set has enough combined VRAM to keep the DiT, text encoder and VAEs co-resident across consecutive clips
  // (e.g. 720p on 3x 16 GiB cards, ~36.1 / 47.8 GiB), skip OffloadFreeAfterEncode and OffloadFreeForDecode so ComfyUI's warm cache reuses both weights.
  const keepResident = !!(multicard && multicard.keepResident);
  // where the guiders read the conditioning: node 11, or under multicard (when freeing after encode) node 35 (OffloadFreeAfterEncode, which hands it on unchanged)
  const cond = multicard && !keepResident ? "35" : "11";
  // where the guiders read the model: the loader, or the last of the two switch nodes after it
  // sparse runs ComfyUI's block-sparse attention where a sequence is long enough and the int8 kernel everywhere else, so it sits on top of the kitchen backend
  const sparse = attention === LTX25_ATTENTION_SPARSE;
  const kitchen = attention === LTX25_ATTENTION_KITCHEN || sparse;
  const attended = sparse ? "39" : kitchen ? "37" : "5";
  const dit = computeOnCards ? "38" : attended;
  const g = {
    // inputs + preprocess (template: resize longer dim → LTXVPreprocess)
    "1": { class_type: "LoadImage", inputs: { image: imagePath } },
    "2": { class_type: "ResizeImageMaskNode", inputs: { resize_type: "scale longer dimension", "resize_type.longer_size": resizeLonger, scale_method: "lanczos", input: ["1", 0] } },
    "3": { class_type: "LTXVPreprocess", inputs: { img_compression: imgCompression, image: ["2", 0] } },
    // models
    "4": multicard
      ? { class_type: "OffloadCLIPLoaderDisTorch2", inputs: { clip_name: textEncoder, type: "ltxv", device: LTX25_COMPUTE_DEVICE, expert_mode_allocations: teAllocation, eject_models: false } }
      : poolVvramGb > 0
      ? { class_type: "CLIPLoaderMultiGPU", inputs: { clip_name: textEncoder, type: "ltxv", device: poolDonor } }
      : { class_type: "CLIPLoader", inputs: { clip_name: textEncoder, type: "ltxv", device: "default" } },
    "5": loader,
    ...(kitchen ? { "37": { class_type: "ModelAttentionBackend", inputs: { attention: "comfy kitchen attention", model: ["5", 0] } } } : {}),
    ...(sparse ? { "39": { class_type: "BlockSparseAttention", inputs: { model: ["37", 0], selection: "sol-attn", "selection.tau": LTX25_SPARSE.tau, start_percent: LTX25_SPARSE.startPercent, end_percent: 1, dense_blocks: "", min_tokens: LTX25_SPARSE.minTokens, extra_tokens: LTX25_SPARSE.extraTokens, sink_conditioning: "exact_kv_and_rows", verbose: true } } } : {}),
    ...(computeOnCards ? { "38": { class_type: "OffloadComputeOnCards", inputs: { model: [attended, 0], ...(computeSkip ? { skip_devices: computeSkip } : {}) } } } : {}),
    "6": multicard
      ? { class_type: "VAELoaderMultiGPU", inputs: { vae_name: videoVae, device: vaeDevice } }
      : poolVvramGb > 0
      ? { class_type: "VAELoaderMultiGPU", inputs: { vae_name: videoVae, device: poolDonor } }
      : { class_type: "VAELoader", inputs: { vae_name: videoVae } },
    "7": multicard
      ? { class_type: "VAELoaderMultiGPU", inputs: { vae_name: audioVae, device: vaeDevice } }
      : poolVvramGb > 0
      ? { class_type: "VAELoaderMultiGPU", inputs: { vae_name: audioVae, device: poolDonor } }
      : { class_type: "VAELoader", inputs: { vae_name: audioVae } },
    "8": { class_type: "LatentUpscaleModelLoader", inputs: { model_name: latentUpscaler } },
    // conditioning (LTXVConditioning stamps the frame rate into both branches)
    "9": { class_type: "CLIPTextEncode", inputs: { text: prompt, clip: ["4", 0] } },
    "10": { class_type: "CLIPTextEncode", inputs: { text: negative, clip: ["4", 0] } },
    "11": { class_type: "LTXVConditioning", inputs: { frame_rate: frameRate, positive: ["9", 0], negative: ["10", 0] } },
    // multicard: takes the encoder off the cards once both prompts are encoded (skipped under keepResident when 3+ cards hold both models)
    ...(multicard && !keepResident ? { "35": { class_type: "OffloadFreeAfterEncode", inputs: { positive: ["11", 0], negative: ["11", 1], clip: ["4", 0] } } } : {}),
    // ---- stage 1: base pass at half resolution, joint AV ----
    "12": { class_type: "EmptyLTXVLatentVideo", inputs: { width: width / 2, height: height / 2, length, batch_size: 1 } },
    "13": { class_type: "LTXVImgToVideoInplace", inputs: { strength: i2vStrengthBase, bypass: false, vae: ["6", 0], image: ["3", 0], latent: ["12", 0] } },
    "14": { class_type: "LTXVEmptyLatentAudio", inputs: { frames_number: length, frame_rate: frameRate, batch_size: 1, audio_vae: ["7", 0] } },
    "15": { class_type: "LTXVConcatAVLatent", inputs: { video_latent: ["13", 0], audio_latent: ["14", 0] } },
    "16": { class_type: "LTXVDualCFGGuider", inputs: { video_cfg: 1, audio_cfg: 1, model: [dit, 0], positive: [cond, 0], negative: [cond, 1] } },
    "17": { class_type: "KSamplerSelect", inputs: { sampler_name: "euler_ancestral" } },
    "18": { class_type: "RandomNoise", inputs: { noise_seed: seed } },
    "19": { class_type: "ManualSigmas", inputs: { sigmas: LTX25_BASE_SIGMAS } },
    "20": { class_type: "SamplerCustomAdvanced", inputs: { noise: ["18", 0], guider: ["16", 0], sampler: ["17", 0], sigmas: ["19", 0], latent_image: ["15", 0] } },
    "21": { class_type: "LTXVSeparateAVLatent", inputs: { av_latent: ["20", 0] } },
    // ---- stage 2: ×2 latent upscale + refine, re-using the stage-1 audio latent ----
    "22": { class_type: "LTXVLatentUpsampler", inputs: { samples: ["21", 0], upscale_model: ["8", 0], vae: ["6", 0] } },
    "23": { class_type: "LTXVImgToVideoInplace", inputs: { strength: i2vStrengthRefine, bypass: false, vae: ["6", 0], image: ["3", 0], latent: ["22", 0] } },
    "24": { class_type: "LTXVConcatAVLatent", inputs: { video_latent: ["23", 0], audio_latent: ["21", 1] } },
    "25": { class_type: "LTXVDualCFGGuider", inputs: { video_cfg: 1, audio_cfg: 1, model: [dit, 0], positive: [cond, 0], negative: [cond, 1] } },
    "26": { class_type: "KSamplerSelect", inputs: { sampler_name: "euler_ancestral" } },
    "27": { class_type: "RandomNoise", inputs: { noise_seed: seed + 1 } },
    "28": { class_type: "ManualSigmas", inputs: { sigmas: LTX25_REFINE_SIGMAS } },
    "29": { class_type: "SamplerCustomAdvanced", inputs: { noise: ["27", 0], guider: ["25", 0], sampler: ["26", 0], sigmas: ["28", 0], latent_image: ["24", 0] } },
    // multicard: frees the cards of the DiT before the decodes unless keepResident keeps weights warm across consecutive clips
    ...(multicard && !keepResident ? { "36": { class_type: "OffloadFreeForDecode", inputs: { samples: ["29", 0], vae: ["6", 0], check: false } } } : {}),
    "30": { class_type: "LTXVSeparateAVLatent", inputs: { av_latent: [multicard && !keepResident ? "36" : "29", 0] } },
    // ---- decode + mux (template tile params) ----
    "31": framesDevice
      ? { class_type: "OffloadVAEDecodeTiledOnCards", inputs: { tile_size: 512, overlap: 64, temporal_size: 64, temporal_overlap: 16, frames_device: framesDevice, ...(decodeDevices ? { decode_devices: decodeDevices } : {}), samples: ["30", 0], vae: ["6", 0] } }
      : { class_type: "VAEDecodeTiled", inputs: { tile_size: 512, overlap: 64, temporal_size: 64, temporal_overlap: 16, samples: ["30", 0], vae: ["6", 0] } },
    "32": { class_type: "LTXVAudioVAEDecode", inputs: { samples: ["30", 1], audio_vae: ["7", 0] } },
    "33": { class_type: "CreateVideo", inputs: { fps: frameRate, bit_depth: 8, images: ["31", 0], audio: ["32", 0] } },
    "34": { class_type: "SaveVideo", inputs: { filename_prefix: filenamePrefix, format: "auto", codec: "auto", video: ["33", 0] } },
  };
  return g;
}

/**
 * mergeLtx25Batch: ONE graph that makes several clips under the card-only placement, from the single-clip graphs buildLtx25I2V built for them (same
 * geometry, same placement), so the text encoder and the DiT are loaded once for all of them. The loaders, the sampler settings and the two release
 * nodes are shared:
 *   every prompt is encoded, then OffloadFreeAfterEncode (node 35) takes the encoder off the cards once and hands each clip its conditioning;
 *   every clip is sampled (both stages), then OffloadFreeForDecode (node 36) takes the DiT off the cards once and hands each clip its latent;
 *   the clips are decoded and saved one after another: each decode waits for the clip before it (its `after` input), so the frames of two clips at most
 *   are on the frames' card at once. A decode on several cards keeps its VAE copies for the next clip's decode (`keep_replicas`); the last one drops them.
 * A clip's own nodes carry its number (node 20 of the second clip is "20c2"; ltx25BatchNodeId); the shared ones keep the single-clip ids. One to
 * LTX25_BATCH_MAX graphs (the release nodes' extra inputs: MANY_CLIPS in the pack), each a multicard graph (it has nodes 35 and 36: the stock and pooled
 * graphs keep the encoder in system RAM and have nothing to share). A clip whose negative prompt is the first clip's shares that clip's encode, and every
 * clip saves under its own prefix. One graph is returned as it is.
 */
export const LTX25_BATCH_MAX = 8;
const LTX25_BATCH_SHARED = new Set(["4", "5", "6", "7", "8", "17", "19", "26", "28", "35", "36", "37", "38", "39"]);
export const ltx25BatchNodeId = (id, index) => (LTX25_BATCH_SHARED.has(String(id)) ? String(id) : `${id}c${index + 1}`);
export function mergeLtx25Batch(graphs) {
  if (!Array.isArray(graphs) || graphs.length < 1 || graphs.length > LTX25_BATCH_MAX) {
    throw new Error(`mergeLtx25Batch: 1 to ${LTX25_BATCH_MAX} clips make one graph, got ${Array.isArray(graphs) ? graphs.length : typeof graphs}`);
  }
  const has35 = graphs[0]?.["35"]?.class_type === "OffloadFreeAfterEncode";
  const has36 = graphs[0]?.["36"]?.class_type === "OffloadFreeForDecode";
  const isKeepResidentBatch = !has35 && !has36 && graphs[0]?.["4"]?.class_type === "OffloadCLIPLoaderDisTorch2";
  for (const graph of graphs) {
    const gHas35 = graph?.["35"]?.class_type === "OffloadFreeAfterEncode";
    const gHas36 = graph?.["36"]?.class_type === "OffloadFreeForDecode";
    if (isKeepResidentBatch) {
      if (gHas35 || gHas36 || graph?.["4"]?.class_type !== "OffloadCLIPLoaderDisTorch2") {
        throw new Error("mergeLtx25Batch: every clip in a keep-resident batch must be a keep-resident card-only LTX-2.5 graph");
      }
    } else if (!gHas35 || !gHas36) {
      throw new Error("mergeLtx25Batch: every clip must be a card-only (multicard) LTX-2.5 graph, with the encoder release (node 35) and the decode release (node 36)");
    }
  }
  if (graphs.length === 1) return graphs[0];
  const out = {};
  graphs.forEach((graph, index) => {
    for (const [id, node] of Object.entries(graph)) {
      if (LTX25_BATCH_SHARED.has(id) && index > 0) continue;
      const inputs = {};
      for (const [key, value] of Object.entries(node.inputs)) {
        const link = Array.isArray(value) && value.length === 2 && typeof value[0] === "string" && value[0] in graph;
        if (!link) { inputs[key] = value; continue; }
        const [from, slot] = value;
        // a clip reads its own pair of the encoder release's outputs and its own latent of the decode release's
        inputs[key] = [ltx25BatchNodeId(from, index), from === "35" ? 2 * index + slot : from === "36" ? index + slot : slot];
      }
      out[ltx25BatchNodeId(id, index)] = { class_type: node.class_type, inputs };
    }
  });
  graphs.forEach((graph, index) => {
    const save = out[ltx25BatchNodeId("34", index)];
    save.inputs.filename_prefix = `${save.inputs.filename_prefix}_c${index + 1}`;
    const tiled = out[ltx25BatchNodeId("31", index)];
    if (tiled.class_type === "OffloadVAEDecodeTiledOnCards" && tiled.inputs.decode_devices && index < graphs.length - 1) tiled.inputs.keep_replicas = true;
    if (index === 0) return;
    const n = index + 1;
    if (out["35"]) {
      out["35"].inputs[`positive_${n}`] = [ltx25BatchNodeId("11", index), 0];
      out["35"].inputs[`negative_${n}`] = [ltx25BatchNodeId("11", index), 1];
    }
    if (out["36"]) {
      out["36"].inputs[`samples_${n}`] = [ltx25BatchNodeId("29", index), 0];
    }
    const decode = out[ltx25BatchNodeId("31", index)];
    if (decode.class_type === "OffloadVAEDecodeTiledOnCards") decode.inputs.after = [ltx25BatchNodeId("33", index - 1), 0];
    // the same negative prompt is encoded once
    const mine = ltx25BatchNodeId("10", index), first = ltx25BatchNodeId("10", 0);
    if (out[mine].inputs.text === out[first].inputs.text) {
      delete out[mine];
      out[ltx25BatchNodeId("11", index)].inputs.negative = [first, 0];
    }
  });
  return out;
}

/** buildLtx25Batch: mergeLtx25Batch over buildLtx25I2V for `clips` = [{ imagePath, prompt, seed, filenamePrefix, negative? }]; the other options are buildLtx25I2V's, shared by every clip. */
export function buildLtx25Batch({ clips, ...common } = {}) {
  if (!Array.isArray(clips)) throw new Error(`buildLtx25Batch: clips must be an array, got ${typeof clips}`);
  return mergeLtx25Batch(clips.map((clip) => buildLtx25I2V({ ...common, ...clip })));
}
