// node --test render/dynamic-media.test.mjs
// Dynamic VRAM-driven media placement (--placement auto / --wan-placement auto):
// proves any canvas size, any N-card GPU combination (1, 2, 3, 5+), bf16 LTX-2.5 on 3+ cards,
// and uncatalogued models (2512 bf16) size dynamically without hardcoded walls.
import { test } from "node:test";
import assert from "node:assert/strict";
import * as W from "./wan-multicard.mjs";
import * as I from "./multicard-image.mjs";

const U = (n) => `GPU-${String(n).repeat(4)}0000-0000-0000-0000-00000000000${n}`;
const mkCard = (i, mib = 16311, disp = false) =>
  `${i}, ${U(i)}, Test GPU ${i}, ${mib}, ${mib - 200}, ${disp ? "Enabled" : "Disabled"}, ${disp ? "Yes" : "No"}`;

const FIVE_CARDS = W.parseCardTable([0, 1, 2, 3, 4].map((i) => mkCard(i)).join("\n"));
const THREE_CARDS = FIVE_CARDS.slice(0, 3);
const TWO_CARDS = FIVE_CARDS.slice(0, 2);

test("auto image placement scales a large 2560x1440 canvas on 3 cards without static maxPixels refusal", () => {
  const notes = [];
  const plan = I.planImageMulticard({
    route: "image",
    family: "qwen-image",
    unet: "qwen-image-2512-Q5_1.gguf",
    flags: { placement: "auto" },
    env: { GPU_LEASE_DEVICES: THREE_CARDS.map((c) => c.uuid.toLowerCase()).join(",") },
    comfyDir: "/c",
    canvas: { width: 2560, height: 1440 },
    cards: () => THREE_CARDS,
    links: () => new Map(),
    listFn: () => ["ComfyUI-MultiGPU", "ComfyUI-GGUF"],
    say: (m) => notes.push(m),
  });
  assert.ok(plan, "expected a dynamic 3-card plan");
  assert.ok(plan.ditAllocation && plan.ditAllocation.includes("cuda:2"), `expected 3-card ditAllocation, got ${plan.ditAllocation}`);
  assert.equal(plan.vaeDevice, "cuda:2", `expected vaeDevice cuda:2 on 3-card storage-first plan, got ${plan.vaeDevice}`);
  assert.equal(plan.launch.cards.length, 3, `storage-first 3-card launch must expose all 3 cards, got ${plan.launch.cards.length}`);
  assert.equal(plan.launch.cudaVisibleDevices.split(",").length, 3, `CUDA_VISIBLE_DEVICES must list all 3 UUIDs, got ${plan.launch.cudaVisibleDevices}`);
  assert.equal(plan.launch.key.split("-").length, 4, `mc instance key must include all 3 card heads, got ${plan.launch.key}`);
  assert.ok(notes.some((n) => n.includes("CANVAS-SCALE-NOTE")), "expected CANVAS-SCALE-NOTE");
});

test("auto image placement synthesizes a dynamic recipe for uncatalogued 2512 bf16 on 3 cards", () => {
  const plan = I.planImageMulticard({
    route: "image",
    family: "qwen-image",
    unet: "qwen_image_2512_bf16.safetensors",
    clip: "qwen_2.5_vl_7b_fp8_scaled.safetensors",
    flags: { placement: "auto" },
    env: { GPU_LEASE_DEVICES: THREE_CARDS.map((c) => c.uuid.toLowerCase()).join(",") },
    comfyDir: "/c",
    canvas: { width: 1328, height: 1328 },
    cards: () => THREE_CARDS,
    links: () => new Map(),
    listFn: () => ["ComfyUI-MultiGPU"],
    say: () => {},
  });
  assert.equal(plan.recipe.id, "qwen-image/dynamic");
  assert.ok(plan.ditAllocation.includes("*"));
});

test("auto image placement smoothly returns null (single-card) when only 1 card is leased", () => {
  const plan = I.planImageMulticard({
    route: "image",
    family: "qwen-image",
    unet: "qwen-image-2512-Q5_1.gguf",
    flags: { placement: "auto" },
    env: { GPU_LEASE_DEVICES: TWO_CARDS[0].uuid.toLowerCase() },
    comfyDir: "/c",
    cards: () => TWO_CARDS,
    listFn: () => ["ComfyUI-MultiGPU", "ComfyUI-GGUF"],
    say: () => {},
  });
  assert.equal(plan, null);
});

test("auto LTX-2.5 unlocks bf16 (39.1 GiB) on 3+ cards and accepts 5 cards without 4-card ceiling", () => {
  const p3 = W.planMulticard({
    flags: { "wan-placement": "auto", model: "ltx25", transformer: "ltx-2.5-22b-distilled-transformer-bf16.safetensors", width: "1280", height: "704", frames: "121" },
    env: { GPU_LEASE_DEVICES: THREE_CARDS.map((c) => c.uuid.toLowerCase()).join(",") },
    comfyDir: "/c",
    isWanGraph: false,
    isLtxGraph: true,
    cards: () => THREE_CARDS,
    links: () => new Map(),
    cardUse: () => new Map(),
    launchFn: (pair) => ({ key: "k3", cards: W.pairCards(pair, W.CARD_ORDER_COMPUTE_FIRST), order: W.CARD_ORDER_COMPUTE_FIRST }),
    say: () => {},
  });
  assert.ok(p3 && p3.ltx && p3.ltx.ditAllocation.includes("cuda:2"), `3-card bf16 LTX failed: ${JSON.stringify(p3?.ltx)}`);

  const p5 = W.planMulticard({
    flags: { "wan-placement": "auto", model: "ltx25", transformer: "ltx-2.5-22b-distilled-transformer-bf16.safetensors", width: "1920", height: "1088", frames: "121" },
    env: { GPU_LEASE_DEVICES: FIVE_CARDS.map((c) => c.uuid.toLowerCase()).join(",") },
    comfyDir: "/c",
    isWanGraph: false,
    isLtxGraph: true,
    cards: () => FIVE_CARDS,
    links: () => new Map(),
    cardUse: () => new Map(),
    launchFn: (pair) => ({ key: "k5", cards: W.pairCards(pair, W.CARD_ORDER_COMPUTE_FIRST), order: W.CARD_ORDER_COMPUTE_FIRST }),
    say: () => {},
  });
  assert.ok(p5 && p5.ltx && p5.ltx.ditAllocation.includes("cuda:4"), `5-card LTX failed: ${JSON.stringify(p5?.ltx)}`);
});
