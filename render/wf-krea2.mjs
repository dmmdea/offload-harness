// wf-krea2.mjs — Krea 2 Turbo TEXT-TO-IMAGE graph.
//
// Krea 2 Turbo is a turbo-distilled DiT on the Qwen-Image stack (qwen_image_vae
// + a Qwen3-VL text encoder loaded with CLIPLoader type "krea2"), selected as
// the 32GB-class image seat by the operator's blind bake-off verdict
// (2026-08-14: won both decided pairs incl. the text-rendering probe).
// `--family krea2` in comfy-render.mjs selects this graph.
//
// Graph follows ComfyUI's shipped `image_krea2_turbo_t2i` template (verified
// from the installed comfyui_workflow_templates package, cross-checked against
// the bake-off graphs recovered verbatim from /history): 8 steps / cfg 1.0 /
// euler / simple / denoise 1. Deliberate template facts this builder pins:
//   · NO ModelSamplingAuraFlow shift node — unlike Qwen-Image 2512, the krea2
//     template samples the loader's model output directly; adding a shift node
//     here would change the distribution the turbo distillation was trained on.
//   · Regular EmptyLatentImage (the template's own latent source for this
//     family), NOT the SD3 latent node wf-qwen-image.mjs uses.
//   · The turbo recipe is BAKED INTO the weights — there is no LoRA branch and
//     no "full" preset; running many steps at high cfg burns a distilled model
//     out exactly like Lightning at 50/4 (mush).
//   · Text encoder defaults to the family-standard qwen3vl_4b_bf16 split file;
//     the VAE is the shared qwen_image_vae. Neither lives in the checkpoint,
//     so a "builtin" VAE binding is a config error (caller guards, like
//     qwen-image).
//
// POOLED LOADING (house 32GB-pool doctrine — operator-reaffirmed 2026-08-14,
// quality/doctrine outrank speed): when poolVvramGb > 0 the DiT loads through
// ComfyUI-MultiGPU's `UNETLoaderDisTorch2MultiGPU` in RATIO mode
// (virtual_vram_gb) — the shape proven on the reference dual-GPU box. The
// byte-expert allocation string is deliberately NOT used: the node's
// patched_load_models_gpu reads only the post-'#' segment that expert mode
// leaves empty, so the reservation half never engages and the split silently
// collapses to one card (measured 2026-08-11; upstream ComfyUI-MultiGPU #191
// tracks the wider DynamicVRAM shadowing defect — pooled serving also requires
// launching ComfyUI with --disable-dynamic-vram until that lands, which is a
// LAUNCH concern, not a graph concern). poolVvramGb <= 0 loads through the
// plain UNETLoader — the single-GPU fleet shape.
//
// TEXT ENCODER / VAE DEVICE (fixed 2026-09-24, measured A/B:
// multigpu-archival-actions-2026-09-24.md): the stock `CLIPLoader`/`VAELoader`
// nodes' "device" input only ever offers "default"/"cpu" — "default" is
// ComfyUI's OWN device pick (fastest-first cuda:0), entirely independent of
// poolCompute/poolDonor. On <node-b>'s 3x16 tier that "default" IS the
// display card, so every pooled krea2 render put the ~12 GiB Qwen3-VL-4B text
// encoder there regardless of which two cards the DiT's own pool keys named —
// unmeasured until this A/B, and not something either pool key could have
// caught (neither ever names cuda:0 on that tier). When poolVvramGb > 0 this
// builder instead uses ComfyUI-MultiGPU's `CLIPLoaderMultiGPU`/
// `VAELoaderMultiGPU` (the same package as the DiT's DisTorch2 loader, a
// simple device-pin variant — no ratio split, the encoder/VAE are small
// enough to sit whole on one card) pinned to poolDonor: never the pool's
// unnamed default, never the display card. poolVvramGb <= 0 keeps the plain
// nodes — a single-GPU/unpooled box has no "default is the wrong card"
// problem (comfy_cuda_device already pins the whole process to one card).
//
// Negative-prompt semantics: same house idiom as wf-qwen-image.mjs — no baked
// prompt content; an empty/whitespace negative becomes ConditioningZeroOut of
// the positive, a real negative is encoded (active at cfg > 1, i.e. only when
// a caller also overrides cfg upward deliberately).

//
// CARD-ONLY PLACEMENT (placement "multicard", render/multicard-recipes.mjs row krea2/bf16): the DiT is split by a
// DisTorch2 byte allocation between two cards (its resident share on the compute card cuda:1, the rest on the
// storage card cuda:0 beside the text encoder and the VAE), launched --gpu-only so no weight sits in host RAM. That
// is the house placement on a box whose cards are smaller than the model; the pool flags above stay for a launch
// that is not card-only, and a call may not ask for both.

import { findRecipe, dynamicRecipe, multicardLoaders, PLACEMENTS, PLACEMENT_DEFAULT } from "./multicard-recipes.mjs";

/** The turbo-distilled recipe the checkpoint was shipped with (template widgets). */
export const KREA2_RECIPE = { steps: 8, cfg: 1.0 };

export function buildKrea2({
  prompt, negative = "",
  unet,
  clip = "qwen3vl_4b_bf16.safetensors",
  vae = "qwen_image_vae.safetensors",
  steps = KREA2_RECIPE.steps, cfg = KREA2_RECIPE.cfg,
  sampler = "euler", scheduler = "simple",
  width = 1024, height = 1024,   // template-native 1:1; proven at 2048x1024 in the bake-off
  seed = Math.floor(Math.random() * 1e15),
  poolVvramGb = 0,
  poolCompute = "cuda:0", poolDonor = "cuda:1",
  filenamePrefix = "render",
  // placement: "single" (default: the plain or pooled graph above) | "multicard" (the card-only recipe). residentGb overrides
  // the recipe's share of the DiT on the compute card; the single placement ignores it.
  placement = PLACEMENT_DEFAULT, residentGb, ditAllocation, vaeDevice,
} = {}) {
  if (!prompt) throw new Error("buildKrea2: prompt is required");
  if (!unet) throw new Error("buildKrea2: unet is required");
  if (!Number.isFinite(steps) || steps <= 0 || !Number.isFinite(cfg) || cfg <= 0) {
    throw new Error("buildKrea2: steps/cfg must be positive (the turbo recipe is 8/1.0; overriding it away from the distillation burns the render out)");
  }
  if (!Number.isFinite(width) || width <= 0 || !Number.isFinite(height) || height <= 0) {
    throw new Error(`buildKrea2: width/height must be positive numbers, got ${width}x${height}`);
  }
  if (!Number.isFinite(poolVvramGb) || poolVvramGb < 0) {
    throw new Error(`buildKrea2: poolVvramGb must be >= 0, got ${poolVvramGb}`);
  }
  if (!PLACEMENTS.includes(placement)) {
    throw new Error(`buildKrea2: placement must be ${PLACEMENTS.join("|")}, got ${JSON.stringify(placement)}`);
  }
  const isPlaced = placement === "multicard" || placement === "auto";
  if (isPlaced && poolVvramGb > 0) {
    throw new Error("buildKrea2: the card-only placement splits the DiT by its own allocation; poolVvramGb is the other placement, so name one of them");
  }
  // Shared qwen_image_vae (8x) + DiT patch size 2 → pixel dims must be /16,
  // same arithmetic as wf-qwen-image.mjs.
  width = Math.max(64, Math.floor(width / 16) * 16);
  height = Math.max(64, Math.floor(height / 16) * 16);

  const recipe = isPlaced ? (placement === "auto" ? dynamicRecipe : findRecipe)({ route: "image", family: "krea2", unet, clip }) : null;
  const g = recipe ? multicardLoaders(recipe, { unet, clip, vae, residentGb, ditAllocation, vaeDevice }) : {
    "1": poolVvramGb > 0
      ? {
          class_type: "UNETLoaderDisTorch2MultiGPU",
          inputs: {
            unet_name: unet, weight_dtype: "default",
            compute_device: poolCompute, virtual_vram_gb: poolVvramGb,
            donor_device: poolDonor,
            // Ratio mode ONLY — see the header for why the expert string is
            // structurally a silent no-op on this node.
            expert_mode_allocations: "",
            eject_models: true,
          },
        }
      : { class_type: "UNETLoader", inputs: { unet_name: unet, weight_dtype: "default" } },
    "2": poolVvramGb > 0
      ? { class_type: "CLIPLoaderMultiGPU", inputs: { clip_name: clip, type: "krea2", device: poolDonor } }
      : { class_type: "CLIPLoader", inputs: { clip_name: clip, type: "krea2", device: "default" } },
    "3": poolVvramGb > 0
      ? { class_type: "VAELoaderMultiGPU", inputs: { vae_name: vae, device: poolDonor } }
      : { class_type: "VAELoader", inputs: { vae_name: vae } },
  };
  g["6"] = { class_type: "CLIPTextEncode", inputs: { text: prompt, clip: ["2", 0] } };
  g["7"] = String(negative).trim()
    ? { class_type: "CLIPTextEncode", inputs: { text: negative, clip: ["2", 0] } }
    : { class_type: "ConditioningZeroOut", inputs: { conditioning: ["6", 0] } };
  // multicard: a card-only (--gpu-only) launch never moves a loaded model off its card on its own, and the storage card holds the text encoder (8.27 GiB)
  // where the DiT's donor blocks (12.9 GiB) land at the sampler: together they are more than the card. So the harness's OffloadFreeAfterEncode
  // (render/comfyui-ext) takes the encoder off the card once the prompt is encoded; the sampler reads the conditioning through it, so the release lands
  // before the DiT does. Without it the run depended on ComfyUI dropping the encoder by itself: the 2026-10-20 runs did (storage card peak 12.1 GiB), and a
  // 2026-11-28 run at 1024x1024 did not and ran out of memory on the storage card at the sampler.
  let cond = [["6", 0], ["7", 0]];
  if (recipe) {
    g["12"] = { class_type: "OffloadFreeAfterEncode", inputs: { positive: cond[0], negative: cond[1], clip: ["2", 0] } };
    cond = [["12", 0], ["12", 1]];
  }
  g["8"] = { class_type: "EmptyLatentImage", inputs: { width, height, batch_size: 1 } };
  g["9"] = {
    class_type: "KSampler",
    inputs: {
      seed, steps, cfg, sampler_name: sampler, scheduler, denoise: 1.0,
      model: ["1", 0], positive: cond[0], negative: cond[1], latent_image: ["8", 0],
    },
  };
  g["10"] = { class_type: "VAEDecode", inputs: { samples: ["9", 0], vae: ["3", 0] } };
  g["11"] = { class_type: "SaveImage", inputs: { filename_prefix: filenamePrefix, images: ["10", 0] } };
  return g;
}
