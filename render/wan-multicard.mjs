// wan-multicard.mjs — the card-only placement for Wan 2.2 14B fp8 I2V and for LTX-2.5 22B int8 (comfy-video.mjs --wan-placement multicard [--model ltx25]), and for the
// WAN-Animate-2 distilled int8 character-animation graph (comfy-animate.mjs --placement multicard: planMulticard({ isAnimateGraph: true }), the ANIMATE_* sizes below).
//
// WAN-Animate-2 (comfy-animate.mjs) is the LTX shape again at a smaller size: ONE int8 convrot DiT (15.5 GiB) split over the two cards with the compute card first
// (cuda:0 computes: ComfyUI-MultiGPU #220), a resident share on the compute card and the donor blocks on the storage card; the umt5 encoder and clip_vision_h on the
// storage card for the encode, the encoder taken off the cards before the DiT lands; the VAE on the storage card. Its flags are the animate runner's own
// (--placement, --resident-gb, --cards), not the --wan-* ones, and every request it cannot honour is refused here, before anything starts, like the other two. NOTHING
// of it was measured on two cards: the ANIMATE_* figures below are chosen from the Wan 2.2 benchmark's large-clip end and the stated file sizes, and say so.
//
// LTX-2.5 (--model ltx25) is the same placement with the roles' device numbers REVERSED: its int8 DiT must compute on cuda:0 (ComfyUI-MultiGPU #220), so its
// launch lists the COMPUTE card first (multicardLaunch, order "compute-first"), under an instance key of its own (multicardInstanceKey), and the graph
// (wf-ltx25-i2v.mjs) puts the DiT's resident share on cuda:0 and the donor blocks, the VAEs and half of the text encoder on cuda:1. Everything below that
// does not say Wan applies to both: the cards, the display refusal, the lease cross-check, the roles, the packs. The sizes of LTX's own stages are
// LTX_* below. Measured: on two cards, 1280x704x121 with the default 9 GiB share (the compute card peaked at 11.54 GiB, the storage card at 12.71 GiB, 124.0 s
// of ComfyUI time); on three cards (2026-11-28), the same clip (11.06 GiB on the compute card, 130.0 s warm) and 1920x1088x481 with no share (15.31 GiB, 1,414.5 s).
//
// LTX-2.5 ON THREE OR FOUR CARDS (resolveLtxCards, ltxPlacement). More cards add STORAGE, never compute: DisTorch2 keeps the weights of one model on several
// cards and one card computes. So a lease of three or four cards is one compute card (cuda:0) and storage cards behind it (cuda:1..), the DiT's donor blocks
// filled onto the storage cards widest PCIe link first, both VAEs on the last one. What that buys is a clip the pair cannot hold: at 1920x1088x481 the sampler
// and the latent upsampler take the whole 16 GiB compute card, so the DiT's 20.1 GiB must all sit elsewhere, which two cards cannot do and three can. A display
// card joins only as a storage card, last, and only with a share the caller names (--wan-display-gb) inside 60 percent of the card (LTX_DISPLAY_CAP_FRACTION).
// The long clip's decoded frames (11.2 GiB of float32 at 1920x1088x481) stay on a card too: OffloadVAEDecodeTiledOnCards decodes one temporal tile at a time
// (ltxDecode), where the stock tiled decode would build 15 GiB beside the VAE.
//
// WHAT IT IS. The two experts (13.3 GiB each) do not fit one 16 GiB card with the activations of a film-size
// clip (720x1280x81 needs about 12.2 GiB beyond the 3 GiB of an expert kept resident: the film-size run's 15.18 GiB peak; the 4-step benchmark
// ended before that peak and read 9.7-11.0), and the host-RAM way out (ComfyUI's dynamic-VRAM
// streaming) costs the host the whole file. This placement uses TWO cards instead and no host RAM:
//   cuda:0 = the STORAGE card: text encoder, VAE and the donor blocks of the expert in use (about 10.3 GiB);
//   cuda:1 = the COMPUTE card: a resident share of the expert (3 GiB) plus the sampler's activations; the donor
//            blocks stream to it one at a time over the card-to-card copy (about 1.7 s of a 250 s step).
// Measured on two RTX 5060 Ti 16 GB at the film's geometry (docs/systems/media-generation.md, "Card-only Wan"): the
// 2026-10-11 benchmark, a 4-step run of the 20-step film recipe, peaked at 13.3 GiB on the compute card and 11.1 GiB on the
// storage card; the full 20-step clip of that day peaked at 15.18 GiB and 10.86 GiB, with 2.3 GiB of host growth over
// ComfyUI's idle. With --use-sage-attention in COMFY_EXTRA_ARGS (2026-10-12) the activations are 3 GiB larger at the film's
// size (15.2 GiB beyond the resident share, measured at resident 0): wanAttentionMode reads it and the sizing follows.
//
// WHAT THIS FILE DECIDES, all of it before ComfyUI starts, so a wrong card is a refusal and not a render:
//   - which two cards (the lease's: GPU_LEASE_DEVICES, else the lease record; --wan-cards names them only when no lease
//     does, and under a lease it can only confirm them), read from the driver's card table; neither may drive a display,
//     and a card whose display state the driver does not report is refused too;
//   - which of them is cuda:0 and which cuda:1 (chooseRoles: the larger card computes, except that of two cards within 1 percent of one size the one with the higher
//     board power computes when it is at least 1.25 times the other's; of two equal cards the lower UUID stores and the higher computes, the order a lease sorts its ids in;
//     the environment variable WAN_COMPUTE_UUID names the compute card of the pair instead);
//   - the ComfyUI launch that placement needs (flags, env, instance key), as plain data for ensureComfy;
//   - the DisTorch2 allocation string.
// It reads the lease's cards from gpu-lock.mjs and the sage-attention token rule from comfy-lifecycle.mjs, and nothing else of the harness; the card table and the
// pack scan are injectable for tests.
import { spawn as nodeSpawn, spawnSync as nodeSpawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { leaseDevices } from "./gpu-lock.mjs";
import { isSageAttentionToken, COMFY_PORT_BASE } from "./comfy-lifecycle.mjs";
import { WAN_PLACEMENTS, WAN_PLACEMENT_DEFAULT, WAN_RESIDENT_GB_DEFAULT, WAN_STORAGE_DEVICE, WAN_COMPUTE_DEVICE } from "./wf-wan22-i2v.mjs";
import { LTX25_RESIDENT_GB_DEFAULT, LTX25_TE_ALLOCATION_DEFAULT, LTX25_COMPUTE_DEVICE, LTX25_STORAGE_DEVICE, LTX25_ATTENTIONS, LTX25_ATTENTION_PYTORCH, LTX25_ATTENTION_KITCHEN, LTX25_ATTENTION_SPARSE, LTX25_BATCH_MAX } from "./wf-ltx25-i2v.mjs";
import { ANIMATE_RESIDENT_GB_DEFAULT, ANIMATE_COMPUTE_DEVICE, ANIMATE_STORAGE_DEVICE, ANIMATE_DEFAULT_WIDTH, ANIMATE_DEFAULT_HEIGHT, ANIMATE_DEFAULT_FRAMES } from "./wf-wan-animate2.mjs";

/** Where the harness-owned ComfyUI-side code lives (next to this file): the yaml ComfyUI is pointed at, and the node folder it names. */
export const EXT_DIR = join(dirname(fileURLToPath(import.meta.url)), "comfyui-ext");
export const EXT_YAML = join(EXT_DIR, "extra_model_paths.yaml");
export const EXT_NODE_PACK = "offload_multicard";
// The idle bound's yaml and pack name, defined in comfy-lifecycle.mjs (this file imports it; it cannot import this one back).
export { EXT_IDLE_YAML, EXT_IDLE_PACK } from "./comfy-lifecycle.mjs";

/** The packs ComfyUI loads on a multicard launch, besides the harness's own: matched by name, case-insensitively. */
const REQUIRED_PACKS = Object.freeze([
  { match: "comfyui-multigpu", why: "the DisTorch2 and MultiGPU loaders" },
  { match: "comfyui-videohelpersuite", why: "VHS_VideoCombine, which writes the mp4" },
]);

const placementError = (msg) => new Error("WAN-PLACEMENT: " + msg);

const OWN_FLAGS = Object.freeze(["wan-placement", "wan-resident-gb", "wan-cards", "wan-display-gb", "ltx-attention", "ltx-compute", "ltx-keep-resident"]);

/**
 * refuseEqualsSpelling: this runner's parser (comfy-video.mjs parseArgs) does not split `--flag=value`: it reads the whole thing as
 * one flag NAME, takes the next argument as its value and leaves the real value behind as a positional. The Go side that sizes the
 * lease does split it, so `--wan-placement=multicard` would declare no host RAM and then run the single-card placement, which
 * streams the whole set through RAM. Two spellings lose the placement's flags, and both are refused before anything starts: one of
 * the placement's own flags spelled with '=', and any other flag spelled with '=' that swallowed one of ours as its value
 * (`--seed=7 --wan-placement multicard`). A `=` key that swallowed something else is none of this placement's business and passes.
 */
export function refuseEqualsSpelling(flags, ownFlags = OWN_FLAGS) {
  for (const [key, value] of Object.entries(flags || {})) {
    const own = ownFlags.find((f) => key.startsWith(f + "="));
    if (own) {
      throw new Error(`--${key} is spelled with '=', which this runner's parser does not split (it reads the whole thing as one flag name, takes the next flag as its value, and the call would run the single-card placement): write --${own} ${key.slice(own.length + 1)}`);
    }
    // The swallowed token is one of ours in either spelling: `--wan-placement` (the other flag was spelled with '=') or `--wan-placement=multicard`
    // (the lease reads that one as the flag with its value, the parser as the value of the flag before it). A token that only STARTS like ours
    // (`--wan-placements`) is not one of ours.
    const lost = typeof value === "string" ? ownFlags.find((f) => value === "--" + f || value.startsWith("--" + f + "=")) : undefined;
    if (lost) {
      throw new Error(`--${key} took ${value.split(/\s/)[0]} as its value (this runner's parser does not split '=': a flag spelled --name=value swallows the flag after it), so the placement's own flag --${lost} would be lost and the call would run the single-card placement: write each flag as --name value`);
    }
  }
}

/** wanPlacementMode parses --wan-placement: absent is the single-card path, today's, byte for byte; anything else is refused. */
export function wanPlacementMode(flags) {
  if (!("wan-placement" in flags)) return WAN_PLACEMENT_DEFAULT;
  const raw = flags["wan-placement"];
  if (!WAN_PLACEMENTS.includes(raw)) {
    throw new Error(`--wan-placement must be ${WAN_PLACEMENTS.join("|")}, got ${JSON.stringify(raw)}`);
  }
  return raw;
}

/**
 * wanResidentGb parses --wan-resident-gb: GiB of each expert kept on the compute card (default the measured 3). 0 is allowed (all weights on the storage card).
 * Under --model ltx25 the same flag is the GiB of the one DiT kept on the compute card, and `dflt` is LTX's default (planMulticard).
 */
export function wanResidentGb(flags, dflt = WAN_RESIDENT_GB_DEFAULT) {
  if (!("wan-resident-gb" in flags)) return dflt;
  const raw = flags["wan-resident-gb"];
  const n = Number(raw);
  if (raw === undefined || raw === "" || !Number.isFinite(n) || n < 0 || n > 64) {
    throw new Error(`--wan-resident-gb must be a number of GiB from 0 to 64, got ${JSON.stringify(raw)}`);
  }
  return n;
}

/**
 * wanDisplayGb parses --wan-display-gb: GiB of the LTX-2.5 DiT the DISPLAY card of the set may hold (resolveLtxCards). Absent is 0, which keeps the display card out, as
 * the placement always did. A display card stores weights and nothing else: it never computes, and it holds no VAE, no encoder and no frames.
 */
export function wanDisplayGb(flags) {
  if (!("wan-display-gb" in flags)) return 0;
  const raw = flags["wan-display-gb"];
  const n = Number(raw);
  if (raw === undefined || raw === "" || raw === true || !Number.isFinite(n) || n < 0 || n > 64) {
    throw new Error(`--wan-display-gb must be a number of GiB from 0 to 64, got ${JSON.stringify(raw)}`);
  }
  return n;
}

/**
 * ltxAttention parses --ltx-attention: the attention kernel of the LTX-2.5 DiT under the card-only placement. `pytorch` is torch's scaled-dot-product attention;
 * `kitchen` is ComfyUI's int8 attention (comfy_kitchen, set on the DiT alone by the core ModelAttentionBackend node, so the text encoder keeps its own);
 * `sparse` is ComfyUI's block-sparse attention (the core BlockSparseAttention node at its own defaults) wherever a sequence is long enough for it and the int8
 * kernel everywhere else. Sparse attention is an approximation that needs no training: every query block keeps the key blocks that score highest for it.
 * Unnamed, the kernel follows the clip (`tokens`: the refine stage's, ltxGeometry): `kitchen` under LTX_SPARSE_DEFAULT_TOKENS and `sparse` from there. The
 * threshold is four times the node's own minimum sequence, so the base stage (a quarter of the refine stage's tokens) is long enough for the kernel too.
 * Measured at both ends on three 16 GiB cards: 1280x704x121 (14,080 tokens) gained nothing overall, and 1920x1088x481 (124,440) took 73 s a refine step where
 * the int8 kernel took 140 s, the picture equal to the eye in both; nothing between them was measured.
 */
export const LTX_ATTENTION_DEFAULT = LTX25_ATTENTION_KITCHEN;
export const LTX_SPARSE_DEFAULT_TOKENS = 49152;
export function ltxAttention(flags, tokens = 0) {
  if (!("ltx-attention" in flags)) return tokens >= LTX_SPARSE_DEFAULT_TOKENS ? LTX25_ATTENTION_SPARSE : LTX_ATTENTION_DEFAULT;
  const raw = flags["ltx-attention"];
  if (!LTX25_ATTENTIONS.includes(raw)) {
    throw new Error(`--ltx-attention must be ${LTX25_ATTENTIONS.join("|")}, got ${JSON.stringify(raw)}`);
  }
  return raw;
}

/**
 * ltxCompute parses --ltx-compute: where the blocks of the split LTX-2.5 DiT run. `one` is the compute card alone, each donor block's weights crossing to it at
 * every sampler step (what the placement always did); `stored` runs every block on the card that stores it (OffloadComputeOnCards), so the hidden states cross
 * between cards and no weight does.
 */
export const LTX_COMPUTE_ONE = "one";
export const LTX_COMPUTE_STORED = "stored";
export const LTX_COMPUTES = Object.freeze([LTX_COMPUTE_ONE, LTX_COMPUTE_STORED]);
export const LTX_COMPUTE_DEFAULT = LTX_COMPUTE_STORED;
export function ltxCompute(flags) {
  if (!("ltx-compute" in flags)) return LTX_COMPUTE_DEFAULT;
  const raw = flags["ltx-compute"];
  if (!LTX_COMPUTES.includes(raw)) {
    throw new Error(`--ltx-compute must be ${LTX_COMPUTES.join("|")}, got ${JSON.stringify(raw)}`);
  }
  return raw;
}

// ---- the card table -------------------------------------------------------------------------------

const QUERY = "index,uuid,name,memory.total,memory.free,display_active,display_attached";

/**
 * parseCardTable reads `nvidia-smi --query-gpu=index,uuid,name,memory.total,memory.free,display_active,display_attached
 * --format=csv,noheader,nounits`. A card drives a display when display_active is Enabled OR display_attached is Yes (the
 * harness's own rule, internal/gpuprobe/display.go: a monitor on the card counts with the screen asleep too). A column the
 * driver does not give, or gives as something else than Enabled/Disabled and Yes/No, is "unknown": `display` stays false (an
 * unknown is never a yes) and `displayUnknown` is true, which resolveWanCards refuses for a chosen card. A row whose size is not
 * a number is no card (a size check on NaN would pass); a free column that is not a number reads as 0. `powerLimitW` is 0 (not read)
 * here: the board power is not a column of this query but a second one (queryCardsRanked), so that a driver which rejects it cannot cost the display
 * state its ladder.
 */
export function parseCardTable(text) {
  const cards = [];
  for (const raw of String(text || "").split(/\r?\n/)) {
    const cols = raw.split(",").map((c) => c.trim());
    if (cols.length < 5 || !/^\d+$/.test(cols[0]) || !/^GPU-/i.test(cols[1])) continue;
    const totalMiB = Number(cols[3]), freeMiB = Number(cols[4]);
    if (!Number.isFinite(totalMiB) || totalMiB <= 0) continue;
    const active = (cols[5] || "").toLowerCase(), attached = (cols[6] || "").toLowerCase();
    cards.push({
      index: Number(cols[0]), uuid: cols[1], name: cols[2],
      totalMiB, freeMiB: Number.isFinite(freeMiB) ? freeMiB : 0,
      display: active === "enabled" || attached === "yes",
      displayUnknown: !(["enabled", "disabled"].includes(active) && ["yes", "no"].includes(attached)),
      displayActive: cols[5] || "", displayAttached: cols[6] || "",
      powerLimitW: 0, // the board's design power in watts; 0 = not read (queryCardsRanked fills it from a second query)
    });
  }
  return cards;
}

/**
 * queryCards asks the driver for the card table. A failed query is asked once more before a driver is taken to lack
 * display_attached (a transient failure is not a missing column); the fallback without it leaves every card's display state
 * unknown, which the selection refuses. The planners read the table through queryCardsRanked, which adds the board power.
 * On Linux a Yes on a card the kernel shows with no display connector is read as No (ignorePhantomAttached).
 */
export function queryCards(spawnSync = nodeSpawnSync, { sysfs = SYSFS, platform = process.platform } = {}) {
  const ask = (fields) => spawnSync("nvidia-smi", [`--query-gpu=${fields}`, "--format=csv,noheader,nounits"], { encoding: "utf8", timeout: 30000, windowsHide: true });
  const failed = (r) => !r || r.status !== 0 || !r.stdout;
  let r = ask(QUERY);
  if (failed(r)) r = ask(QUERY);
  if (failed(r)) r = ask("index,uuid,name,memory.total,memory.free,display_active");
  if (!r || r.status !== 0 || !r.stdout) {
    throw placementError("nvidia-smi gave no card table, so the two cards cannot be told from the display card" + (r && r.error ? ` (${r.error.message})` : ""));
  }
  // the bus-id query is built here, where spawnSync is called with its options, and handed over as a function
  const busIds = () => spawnSync("nvidia-smi", ["--query-gpu=uuid,pci.bus_id", "--format=csv,noheader"], { encoding: "utf8", timeout: 30000, windowsHide: true });
  const cards = ignorePhantomAttached(parseCardTable(r.stdout), busIds, { sysfs, platform });
  if (cards.length === 0) throw placementError("nvidia-smi listed no card");
  return cards;
}

/** The kernel's PCI/DRM tree, injectable so a test can feed a layout (root "" turns the connector check off). */
const SYSFS = { root: "/sys", readdirSync, readFileSync };

/**
 * connectorlessNvidia: the sysfs bus ids (lower case, "0000:01:00.0") of NVIDIA PCI devices that have a DRM card node
 * (<root>/bus/pci/devices/<bus id>/drm/cardN) with ZERO connector entries (cardN-<connector>) under it: a card that cannot drive
 * a display. A device with no DRM node (nvidia-drm not loaded) or one that cannot be read is not in the set (unknown stays unknown).
 * The same rule as internal/gpuprobe (maskPhantomAttached), see the measured table in internal/gpuprobe/display.go.
 */
export function connectorlessNvidia({ root = "/sys", readdirSync: ls = readdirSync, readFileSync: rd = readFileSync } = {}) {
  const out = new Set();
  if (!root) return out;
  const base = `${root}/bus/pci/devices`;
  let devices;
  try { devices = ls(base); } catch { return out; }
  for (const bus of devices) {
    try {
      if (String(rd(`${base}/${bus}/vendor`, "utf8")).trim().toLowerCase() !== "0x10de") continue;
      const cards = ls(`${base}/${bus}/drm`).filter((n) => /^card\d+$/.test(n));
      if (cards.length === 0) continue;
      if (cards.every((c) => ls(`${base}/${bus}/drm/${c}`).every((k) => !k.startsWith(`${c}-`)))) out.add(String(bus).toLowerCase());
    } catch { /* unreadable: the driver's answer stands */ }
  }
  return out;
}

/**
 * ignorePhantomAttached: on Linux, a card whose display_attached is Yes but whose PCI device has a DRM card node with no
 * connector cannot drive a display (an A2 has no display connector at all, and the driver answers Yes anyway; measured on node-i,
 * driver 615.71: it made every card a display card and refused every multicard placement). Its Yes is read as No, with
 * `attachedIgnored` saying why; display_active Enabled stays authoritative, and a card WITH connectors, a card with no DRM node,
 * and any failure to learn the bus id keep what the driver said. The bus ids come from a separate best-effort query
 * (uuid,pci.bus_id), asked only when a card says Yes AND the kernel tree shows an NVIDIA card without connectors, so the
 * display ladder above never depends on it.
 */
function ignorePhantomAttached(cards, busIds, { sysfs, platform }) {
  if (platform !== "linux" || !cards.some((c) => c.displayAttached.toLowerCase() === "yes")) return cards;
  const phantom = connectorlessNvidia(sysfs);
  if (phantom.size === 0) return cards;
  let r;
  try { r = busIds(); } catch { return cards; }
  if (!r || r.status !== 0 || !r.stdout) return cards;
  const bus = new Map();
  for (const raw of String(r.stdout).split(/\r?\n/)) {
    const cols = raw.split(",").map((c) => c.trim());
    if (cols.length === 2 && /^GPU-/i.test(cols[0])) bus.set(cols[0].toLowerCase(), cols[1].toLowerCase().replace(/^[0-9a-f]{8}:/, (m) => m.slice(4)));
  }
  return cards.map((c) => {
    if (c.displayAttached.toLowerCase() !== "yes" || !phantom.has(bus.get(c.uuid.toLowerCase()))) return c;
    return { ...c, displayAttached: "No", display: c.displayActive.toLowerCase() === "enabled", attachedIgnored: "no display connectors" };
  });
}

/** What the board-power query asks for: the UUID to join on, and the board's design power (not the operator-adjustable power.limit). */
const POWER_QUERY = "uuid,power.default_limit";

/**
 * parsePowerTable reads `nvidia-smi --query-gpu=uuid,power.default_limit --format=csv,noheader,nounits` into a map from the lower-cased UUID to watts.
 * A power the driver does not report ([N/A], [Not Supported], an empty cell) or reports as something else than a positive number is no reading and is left
 * out, so a card without one stays at 0 (unknown); a row that is no card, or has no power column, is skipped.
 */
function parsePowerTable(text) {
  const watts = new Map();
  for (const raw of String(text || "").split(/\r?\n/)) {
    const cols = raw.split(",").map((c) => c.trim());
    const w = Number(cols[1]);
    if (/^GPU-/i.test(cols[0]) && Number.isFinite(w) && w > 0) watts.set(cols[0].toLowerCase(), w);
  }
  return watts;
}

/**
 * queryCardsRanked: the card table (queryCards, its display ladder untouched) with each board's design power joined on as powerLimitW. The power is a
 * SECOND, best-effort query, asked once more when it fails (a transient failure must not drop the ranking and flip the roles of a pair, and with them the
 * instance key): had it been one more column of the display query, a driver that rejects the column would have cost the display_attached ladder its
 * rungs. A power that cannot be read at all leaves every card at 0, which ranks nothing: the roles are then the ones the planner always gave, and the
 * placement is never refused for it. Every ask hides its console window on Windows (windowsHide).
 */
export function queryCardsRanked(spawnSync = nodeSpawnSync, opts) {
  // forwarded through a rest parameter, not handed over as a value: queryCards' own calls carry windowsHide, and the
  // no-visible-windows scan can only judge a call it can see
  const cards = queryCards((...a) => spawnSync(...a), opts);
  const askPower = () => { try { return spawnSync("nvidia-smi", [`--query-gpu=${POWER_QUERY}`, "--format=csv,noheader,nounits"], { encoding: "utf8", timeout: 30000, windowsHide: true }); } catch { return null; } };
  let r = askPower();
  if (!r || r.status !== 0 || !r.stdout) r = askPower();
  if (!r || r.status !== 0 || !r.stdout) return cards;
  const watts = parsePowerTable(r.stdout);
  return cards.map((c) => ({ ...c, powerLimitW: watts.get(c.uuid.toLowerCase()) || 0 }));
}

/**
 * queryLinkWidths: the PCIe lanes each card's link runs on now (`nvidia-smi --query-gpu=uuid,pcie.link.width.current`), as a map from the lower-cased UUID to the
 * lane count. Best effort, asked once: a driver that does not answer leaves the map empty, and a width that is no positive number is left out, so a card without
 * one is unknown and ranks nothing (chooseCompute, ltxPlacement). Only a set of more than two cards asks (planMulticard): the weights of the storage cards cross
 * these links at every sampler step, and a card in an external dock sits on fewer lanes than one in a slot.
 */
export function queryLinkWidths(spawnSync = nodeSpawnSync) {
  const widths = new Map();
  let r;
  try { r = spawnSync("nvidia-smi", ["--query-gpu=uuid,pcie.link.width.current", "--format=csv,noheader,nounits"], { encoding: "utf8", timeout: 30000, windowsHide: true }); } catch { return widths; }
  if (!r || r.status !== 0 || !r.stdout) return widths;
  for (const raw of String(r.stdout).split(/\r?\n/)) {
    const cols = raw.split(",").map((c) => c.trim());
    const w = Number(cols[1]);
    if (/^GPU-/i.test(cols[0]) && Number.isInteger(w) && w > 0) widths.set(cols[0].toLowerCase(), w);
  }
  return widths;
}

// ---- which cards ----------------------------------------------------------------------------------

/**
 * wanCardTokens: the cards this run is allowed, as the tokens that name them, strongest source first:
 *   --wan-cards a,b                     the caller's word (a card index as nvidia-smi counts, or a UUID / UUID prefix); under a
 *                                       lease planMulticard checks that the lease holds them, so it can only confirm, never replace;
 *   GPU_LEASE_DEVICES, else the lease's own record   the cards the lease holds (gpu-lock.mjs leaseDevices);
 *   CUDA_VISIBLE_DEVICES, when it lists UUIDs        the wrapper's pin.
 * Returns { tokens, source } and no tokens when nothing says. A --wan-cards that names no card (dangling or empty) is refused,
 * not skipped: a caller who typed it meant something.
 */
export function wanCardTokens({ flags = {}, env = process.env, leaseDevicesFn = leaseDevices, cardsFlag = "wan-cards" } = {}) {
  const split = (s) => String(s || "").split(",").map((t) => t.trim()).filter(Boolean);
  const given = split(flags[cardsFlag]);
  if (cardsFlag in flags && given.length === 0) {
    throw placementError(`--${cardsFlag} needs <card>,<card> (nvidia-smi indices or UUIDs), got ${JSON.stringify(flags[cardsFlag])}`);
  }
  if (given.length) return { tokens: given, source: "--" + cardsFlag };
  const held = leaseDevicesFn(env);
  if (held.length) return { tokens: held, source: "the GPU lease" };
  const visible = split(env.CUDA_VISIBLE_DEVICES).filter((t) => /^GPU-/i.test(t));
  if (visible.length) return { tokens: visible, source: "CUDA_VISIBLE_DEVICES" };
  return { tokens: [], source: "" };
}

/** matchCards: the cards a token names: an nvidia-smi index (one card), or a lease id / UUID / UUID prefix of 8+ characters (every card it begins). */
function matchCards(token, cards) {
  const t = token.trim().toLowerCase();
  if (/^\d+$/.test(t)) return cards.filter((c) => c.index === Number(t));
  // a lease id is the lower-cased UUID with "gpu-" in front
  const bare = t.replace(/^gpu-/, "");
  if (bare.length < 8) return [];
  return cards.filter((c) => c.uuid.toLowerCase().replace(/^gpu-/, "").startsWith(bare));
}

/** matchCard: the one card a token names, or null when it names none or (a prefix shared by two cards) more than one. */
function matchCard(token, cards) {
  const hits = matchCards(token, cards);
  return hits.length === 1 ? hits[0] : null;
}

/**
 * Two cards whose sizes differ by no more than this fraction of the larger are one size. CHOSEN, not measured, the way WAN_COMPUTE_CONTEXT_GIB is: the exact
 * byte count of a card's memory is a few MiB apart between boards of one generation (16311 MiB against 16303 MiB on a 5060 Ti beside a 5070 Ti) and says
 * nothing about their speed, and 1 percent of 16 GiB is 163 MiB, far under any step between two memory sizes.
 */
export const VRAM_EQUAL_FRACTION = 0.01;
/**
 * Of two cards of one size, the faster board computes when its design power (power.default_limit) is at least this many times the other's. CHOSEN, not
 * measured: the pair this was written for reads 300 W against 180 W (1.67 times; measured 2026-10-12 on a 16 GB Blackwell pair with --use-sage-attention: the
 * higher-power card sampled about 2.5 times as fast), and a factory-overclocked variant of one chip sits near 1.1 times, which must stay a tie.
 */
export const POWER_RANK_RATIO = 1.25;

/**
 * computeOverride: the WAN_COMPUTE_UUID of an environment (an nvidia-smi index, a UUID or a UUID prefix of 8+ characters after the optional "GPU-"), the card
 * the operator says computes; "" when absent or blank. Both planners read it, because the typed image and edit doors can carry no flag and their runner
 * inherits the process environment.
 */
export function computeOverride(env = process.env) {
  return String((env && env.WAN_COMPUTE_UUID) || "").trim();
}

/** Two cards are one size when they differ by no more than VRAM_EQUAL_FRACTION of the larger. */
const sameSizeClass = (a, b) => Math.abs(a.totalMiB - b.totalMiB) <= VRAM_EQUAL_FRACTION * Math.max(a.totalMiB, b.totalMiB);
/** A board power is known when the driver gave a positive number (0 means not read). */
const powerKnown = (c) => Number.isFinite(c.powerLimitW) && c.powerLimitW > 0;

/**
 * chooseRoles gives the two cards their roles: { storage, compute, why }, why being the rule that chose the compute card.
 * One size (within VRAM_EQUAL_FRACTION), both board powers known and at least POWER_RANK_RATIO apart: the higher-power card computes (cuda:1).
 * Anything else is the rule the planner always had, so a power that could not be read reproduces it exactly: the larger card computes, and of two
 * equal cards the one with the higher UUID does, the lower storing (cuda:0), which is the order a lease sorts its ids in (internal/gpulease
 * NormalizeDevices): a pair named with --wan-cards gets the roles the same pair gets under a lease, whatever order the caller typed it in.
 */
export function chooseRoles(first, second, links = new Map()) {
  const oneSize = sameSizeClass(first, second);
  const bothKnown = powerKnown(first) && powerKnown(second);
  const [slow, fast] = first.powerLimitW <= second.powerLimitW ? [first, second] : [second, first];
  if (oneSize && bothKnown && fast.powerLimitW >= POWER_RANK_RATIO * slow.powerLimitW) {
    return { storage: slow, compute: fast, why: `the faster card: ${fast.powerLimitW} W board power against ${slow.powerLimitW} W` };
  }
  const wa = linkWidth(first, links), wb = linkWidth(second, links);
  if (oneSize && first.totalMiB === second.totalMiB && wa > 0 && wb > 0 && wa !== wb) {
    const [narrow, wide] = wa < wb ? [first, second] : [second, first];
    return { storage: narrow, compute: wide, why: `the wider PCIe link: idx ${wide.index} on ${Math.max(wa, wb)} lanes against idx ${narrow.index} on ${Math.min(wa, wb)}` };
  }
  let storage, compute;
  if (first.totalMiB !== second.totalMiB) [storage, compute] = second.totalMiB > first.totalMiB ? [first, second] : [second, first];
  else [storage, compute] = first.uuid.toLowerCase() <= second.uuid.toLowerCase() ? [first, second] : [second, first];
  const why = first.totalMiB !== second.totalMiB ? `the larger card (${compute.totalMiB} MiB against ${storage.totalMiB} MiB)` : "two cards of one size: the higher UUID computes";
  const unread = [first, second].filter((c) => !powerKnown(c)).map((c) => `idx ${c.index}`).join(", ");
  const remark = !oneSize ? "" : bothKnown ? `board power ${slow.powerLimitW} W and ${fast.powerLimitW} W differ by less than ${POWER_RANK_RATIO} times` : `board power not reported for ${unread}`;
  return { storage, compute, why: remark ? `${why} (${remark})` : why };
}

/**
 * pairNeedsLinkTieBreak reports whether a 2-card selection could actually use PCIe link widths to break a tie:
 * both matched cards exist, share the same VRAM size, and neither beats the other by POWER_RANK_RATIO.
 * Avoids an extra nvidia-smi spawn when VRAM size or board power already decides the compute card.
 */
export function pairNeedsLinkTieBreak(tokens, cards) {
  if (!Array.isArray(tokens) || tokens.length !== 2 || !Array.isArray(cards) || cards.length < 2) return false;
  const a = matchCard(tokens[0], cards), b = matchCard(tokens[1], cards);
  if (!a || !b || a === b || a.totalMiB !== b.totalMiB) return false;
  if (powerKnown(a) && powerKnown(b)) {
    const [slow, fast] = a.powerLimitW <= b.powerLimitW ? [a, b] : [b, a];
    if (fast.powerLimitW >= POWER_RANK_RATIO * slow.powerLimitW) return false;
  }
  return true;
}

/** computeChosen: the clause the planners' one-line summary ends with: the rule that chose the compute card, and the note of an override that was ignored. */
export function computeChosen(pair) {
  return `compute card chosen: ${pair.why}${pair.note ? ` (${pair.note})` : ""}`;
}

/**
 * namedCards: the distinct cards the tokens name, in the order they name them. Refused: no token at all, a token that begins more than one card of the driver's
 * table, and a token that names none.
 */
function namedCards({ tokens, source, cards, cardsFlag = "wan-cards" }) {
  if (!tokens || tokens.length === 0) {
    throw placementError(`the multicard placement needs the two cards it runs on, and none was named: run it under \`local-offload gpu reserve --devices <card>,<card>\` (the lease names them), or pass --${cardsFlag} <card>,<card>`);
  }
  const found = [];
  for (const token of tokens) {
    const hits = matchCards(token, cards);
    if (hits.length > 1) {
      throw placementError(`${source} names a card ambiguously: ${JSON.stringify(token)} matches ${hits.length} cards (${hits.map((c) => `idx ${c.index}`).join(", ")}); name the card by its nvidia-smi index or a longer prefix of its UUID`);
    }
    const card = hits[0];
    if (!card) throw placementError(`${source} names ${JSON.stringify(token)}, which is no card in the driver's table (${cards.map((c) => `${c.index}:${c.uuid}`).join(", ")}): name the card by its nvidia-smi index or its UUID`);
    if (!found.includes(card)) found.push(card);
  }
  return found;
}

/**
 * resolveWanCards turns the tokens into the two cards and their roles. It refuses (with the reason) when there are not
 * exactly two distinct cards, when a token names no card of the driver's table, or when a card drives a display.
 * Roles (chooseRoles): the larger card computes (cuda:1), of two equal cards the one with the higher UUID, and of two cards of one size (within
 * 1 percent) the one with the higher board power when the two differ by 1.25 times or more. `compute` is WAN_COMPUTE_UUID (computeOverride): a token that
 * names exactly one card of the pair makes it the compute card, beating both rules (checkResident still judges it); one that names no card of the
 * driver's table is refused (an explicit setting must not run quietly on a typo or a stale id); one that names a card outside the pair, or begins more than
 * one card of the table, is ignored: the roles are ranked and `note` says so.
 */
export function resolveWanCards({ tokens, source, cards, cardsFlag = "wan-cards", compute: computeToken = "", links = new Map() }) {
  const found = namedCards({ tokens, source, cards, cardsFlag });
  if (found.length !== 2) {
    throw placementError(`the multicard placement runs on exactly two cards, and ${source} names ${found.length} (${found.map((c) => `idx ${c.index}`).join(", ")}): lease the two non-display cards`);
  }
  const screen = found.filter((c) => c.display);
  if (screen.length) {
    throw placementError(`card idx ${screen[0].index} (${screen[0].name}) drives a display, and the multicard placement never uses the display card: lease the two non-display cards`);
  }
  const unsure = found.filter((c) => c.displayUnknown);
  if (unsure.length) {
    throw placementError(`cannot tell whether idx ${unsure[0].index} (${unsure[0].name}) drives a display (the driver reported display_active ${unsure[0].displayActive || "nothing"}, display_attached ${unsure[0].displayAttached || "nothing"}), and the multicard placement never uses a display card, so it will not guess: lease two cards whose display state the driver reports`);
  }
  const [first, second] = found;
  const token = String(computeToken || "").trim();
  let note = "";
  if (token) {
    const named = matchCards(token, cards);
    const pairText = found.map((c) => `idx ${c.index}`).join(", ");
    if (named.length === 0) throw placementError(`WAN_COMPUTE_UUID names ${JSON.stringify(token)}, which is no card in the driver's table (${cards.map((c) => `${c.index}:${c.uuid}`).join(", ")}), so it cannot say which of the two cards (${pairText}) computes: name one of them by its nvidia-smi index, its UUID or a UUID prefix of 8 or more characters after the optional "GPU-", or unset it${/^\d+$/.test(token) ? ` (a token of digits alone is read as an nvidia-smi index; a UUID prefix made of digits needs the "GPU-" spelling (GPU-${token}))` : ""}`);
    if (named.length === 1 && found.includes(named[0])) return { storage: found.find((c) => c !== named[0]), compute: named[0], source, why: "named by WAN_COMPUTE_UUID", note: "" };
    note = `WAN_COMPUTE_UUID names ${JSON.stringify(token)}, which does not name exactly one of the two cards (${pairText}); ranked instead`;
  }
  const { storage, compute, why } = chooseRoles(first, second, links);
  return { storage, compute, source, why, note };
}

/** The most cards the LTX-2.5 placement takes: the instance key (INSTANCE_KEY_RE, 48 characters) spells four card heads, and no larger set was run. */
export const LTX_MAX_CARDS = 4;

/** A link width is known when the driver gave a positive lane count for the card (queryLinkWidths; an empty map knows none). */
const linkWidth = (card, links) => (links && links.get(String(card.uuid).toLowerCase())) || 0;

/**
 * chooseCompute: the compute card of a set of non-display cards, { compute, why }. It is chooseRoles folded over the set (the larger card, or of two of one
 * size the one with the higher board power when the two differ by POWER_RANK_RATIO), with one rule in front of chooseRoles' last (the higher UUID of two equal
 * cards): of two equal cards whose link widths are both known and differ, the one on the WIDER link computes. Every donor block of every storage card
 * crosses the compute card's link at every sampler step, so a card on four lanes (an external dock) is the last one to give that role. Widths the driver did
 * not report leave the choice to chooseRoles, as it was.
 */
export function chooseCompute(cards, links = new Map()) {
  let compute = cards[0];
  const reasons = [];
  for (const next of cards.slice(1)) {
    const ranked = chooseRoles(compute, next);
    const a = linkWidth(compute, links), b = linkWidth(next, links);
    // chooseRoles' last rule, and only that one, is what the link width goes in front of
    const tie = compute.totalMiB === next.totalMiB && ranked.why.startsWith("two cards of one size");
    let why = ranked.why;
    if (tie && a > 0 && b > 0 && a !== b) {
      const [narrow, wide] = a < b ? [compute, next] : [next, compute];
      compute = wide;
      why = `of cards of one size, the one on the wider PCIe link (idx ${wide.index} on ${Math.max(a, b)} lanes against idx ${narrow.index} on ${Math.min(a, b)})`;
    } else {
      compute = ranked.compute;
    }
    if (!reasons.includes(why)) reasons.push(why);
  }
  return { compute, why: reasons.join("; ") || "the only non-display card" };
}

/**
 * resolveLtxCards turns the tokens into the cards of an LTX-2.5 run and their roles. Two cards and no display share is the pair resolveWanCards always gave,
 * its refusals included. Three or four cards (LTX_MAX_CARDS) are ONE compute card and storage cards:
 *   compute   the card the sampler runs on, cuda:0 of the launch (chooseCompute over the non-display cards; WAN_COMPUTE_UUID names it instead, as for a pair);
 *   storage   the first storage card, cuda:1: the non-display storage cards in ascending UUID order, which is the order a lease sorts its ids in;
 *   rest      the other storage cards in that order, and the DISPLAY card last. A display card is taken only when `displayGb` (--wan-display-gb) is above 0: it
 *             stores that many GiB of the DiT and nothing else, and never computes. A set with a display card and no share is refused, and so is a share
 *             with no display card in the set, a second display card, a card whose display state the driver does not report, and a set with fewer than two
 *             non-display cards.
 * The order is a function of the set and the compute card alone (not of the link widths, which only choose the compute card and size the shares), so one set
 * has one launch order, one instance key and one port.
 */
export function resolveLtxCards({ tokens, source, cards, compute: computeToken = "", displayGb = 0, links = new Map(), maxCards = LTX_MAX_CARDS }) {
  const found = namedCards({ tokens, source, cards });
  if (found.length === 2 && !(displayGb > 0)) return resolveWanCards({ tokens, source, cards, compute: computeToken, links });
  const listed = found.map((c) => `idx ${c.index}`).join(", ");
  if (found.length < 2 || (Number.isFinite(maxCards) && found.length > maxCards)) {
    throw placementError(`the LTX-2.5 multicard placement runs on two to ${maxCards} cards, and ${source} names ${found.length} (${listed}): lease two to ${maxCards} cards`);
  }
  const unsure = found.filter((c) => c.displayUnknown);
  if (unsure.length) {
    throw placementError(`cannot tell whether idx ${unsure[0].index} (${unsure[0].name}) drives a display (the driver reported display_active ${unsure[0].displayActive || "nothing"}, display_attached ${unsure[0].displayAttached || "nothing"}), and a display card may only store a named share of the weights, so the placement will not guess: lease cards whose display state the driver reports`);
  }
  const screens = found.filter((c) => c.display);
  if (screens.length > 1) {
    throw placementError(`idx ${screens.map((c) => c.index).join(" and ")} both drive a display, and the placement takes at most one display card, as storage: leave one of them out`);
  }
  if (screens.length === 1 && !(displayGb > 0)) {
    throw placementError(`card idx ${screens[0].index} (${screens[0].name}) drives a display, and the multicard placement uses a display card only as storage for a share its caller names: pass --wan-display-gb <GiB> (the GiB of the DiT it may hold, inside the display card's cap), or leave the card out of the set`);
  }
  if (screens.length === 0 && displayGb > 0) {
    throw placementError(`--wan-display-gb ${displayGb} gives the display card a share of the DiT, and none of the cards ${source} names (${listed}) drives a display: drop the flag, or name the display card too`);
  }
  const work = found.filter((c) => !c.display);
  if (work.length < 2) {
    throw placementError(`the LTX-2.5 multicard placement needs two cards that drive no display (one computes, one stores the VAEs and the encoder's second half), and ${source} names ${work.length} (${listed}): lease another non-display card`);
  }
  const token = String(computeToken || "").trim();
  let chosen = null, note = "";
  if (token) {
    const named = matchCards(token, cards);
    if (named.length === 0) throw placementError(`WAN_COMPUTE_UUID names ${JSON.stringify(token)}, which is no card in the driver's table (${cards.map((c) => `${c.index}:${c.uuid}`).join(", ")}), so it cannot say which of the cards (${listed}) computes: name one of the non-display cards by its nvidia-smi index, its UUID or a UUID prefix of 8 or more characters after the optional "GPU-", or unset it`);
    if (named.length === 1 && work.includes(named[0])) chosen = { compute: named[0], why: "named by WAN_COMPUTE_UUID" };
    else note = `WAN_COMPUTE_UUID names ${JSON.stringify(token)}, which does not name exactly one of the non-display cards (${work.map((c) => `idx ${c.index}`).join(", ")}); ranked instead`;
  }
  const { compute, why } = chosen || chooseCompute(work, links);
  const stores = work.filter((c) => c !== compute).sort((a, b) => (a.uuid.toLowerCase() < b.uuid.toLowerCase() ? -1 : 1));
  const display = screens[0] || null;
  return { compute, storage: stores[0], rest: [...stores.slice(1), ...(display ? [display] : [])], display, displayGb: display ? displayGb : 0, source, why, note };
}

/**
 * resolveDynamicCards: N-card resolver for `--placement auto` / `--wan-placement auto`.
 * Accepts any 2..N cards (no 2-card or 4-card ceiling), picks the best non-display card to compute,
 * places all other non-display cards as storage (sorted widest PCIe link / UUID), and optionally
 * appends one idle display card LAST strictly when `displayGb > 0` (capped <= 60% by the planner).
 */
export function resolveDynamicCards({ tokens, source, cards, cardsFlag = "cards", compute: computeToken = "", displayGb = 0, links = new Map() }) {
  const found = namedCards({ tokens, source, cards, cardsFlag });
  if (found.length < 2) return null;
  const unsure = found.filter((c) => c.displayUnknown);
  if (unsure.length) {
    throw placementError(`cannot tell whether idx ${unsure[0].index} (${unsure[0].name}) drives a display; lease cards whose display state the driver reports`);
  }
  const screens = found.filter((c) => c.display);
  if (screens.length > 1) {
    throw placementError(`idx ${screens.map((c) => c.index).join(" and ")} both drive a display, and dynamic placement takes at most one display card as bounded storage`);
  }
  if (screens.length === 1 && !(displayGb > 0)) {
    throw placementError(`card idx ${screens[0].index} (${screens[0].name}) drives a display: pass --display-gb / --wan-display-gb <GiB> (within 60% idle cap) or leave it out`);
  }
  const work = found.filter((c) => !c.display);
  if (work.length < 1) {
    throw placementError(`dynamic placement needs at least one non-display compute card`);
  }
  if (work.length < 2 && screens.length === 1) {
    // A display card is strictly bounded donor storage, never the sole storage card holding VAEs or wildcards.
    // With only 1 non-display card available, fall back gracefully to single-card execution.
    return null;
  }
  const token = String(computeToken || "").trim();
  let chosen = null, note = "";
  if (token) {
    const named = matchCards(token, cards);
    if (named.length === 1 && work.includes(named[0])) chosen = { compute: named[0], why: "named by WAN_COMPUTE_UUID" };
    else note = `WAN_COMPUTE_UUID ignored (${JSON.stringify(token)})`;
  }
  const { compute, why } = chosen || chooseCompute(work, links);
  const stores = work.filter((c) => c !== compute).sort((a, b) => linkWidth(b, links) - linkWidth(a, links) || (a.uuid.toLowerCase() < b.uuid.toLowerCase() ? -1 : 1));
  const display = screens[0] || null;
  const allStores = [...stores, ...(display ? [display] : [])];
  return { compute, storage: allStores[0], rest: allStores.slice(1), display, displayGb: display ? displayGb : 0, source, why, note };
}

/** pairCards: every card of a placement in the order its launch lists them: the two of a pair, then the further storage cards of a larger LTX-2.5 set (resolveLtxCards). */
export function pairCards(pair, order = CARD_ORDER_STORAGE_FIRST) {
  const two = order === CARD_ORDER_COMPUTE_FIRST ? [pair.compute, pair.storage] : [pair.storage, pair.compute];
  return [...two, ...((pair && pair.rest) || [])];
}

// ---- the ComfyUI launch ---------------------------------------------------------------------------

/** The packs the image and edit recipes load (render/multicard-image.mjs), besides the harness's own. */
export const PACK_MULTIGPU = Object.freeze({ match: "comfyui-multigpu", why: "the DisTorch2 and MultiGPU loaders" });
export const PACK_GGUF = Object.freeze({ match: "comfyui-gguf", why: "the GGUF unet loader the DisTorch2 GGUF loader wraps" });

/** packDirs finds the custom-node folders a multicard launch must load, by name, in the install's custom_nodes (the Wan pair by default). */
export function packDirs(comfyDir, list = (d) => readdirSync(d, { withFileTypes: true }).filter((e) => e.isDirectory()).map((e) => e.name), required = REQUIRED_PACKS) {
  const dir = join(comfyDir, "custom_nodes");
  let names, why = "";
  try { names = list(dir); } catch (e) { names = []; why = ` (the listing failed: ${e && e.message ? e.message : e})`; }
  const out = [];
  for (const need of required) {
    const hit = names.find((n) => n.toLowerCase() === need.match);
    if (!hit) throw placementError(`ComfyUI has no ${need.match} pack in ${dir}${why} (${need.why}); the multicard placement needs it`);
    out.push(hit);
  }
  return out;
}

/**
 * The order the launch lists a pair's two cards in, which is the order ComfyUI numbers them in: "storage-first" (the Wan and image placements: cuda:0 is the
 * storage card, cuda:1 the compute card) or "compute-first" (LTX-2.5: cuda:0 computes, because its int8 DiT faults on any other device, ComfyUI-MultiGPU #220).
 */
export const CARD_ORDER_STORAGE_FIRST = "storage-first";
export const CARD_ORDER_COMPUTE_FIRST = "compute-first";

/**
 * instanceKey: the multicard instance of this pair of cards (INSTANCE_KEY_RE in comfy-lifecycle.mjs). The compute-first instance has its own prefix
 * (mcc-, then the compute card's head, then the storage card's), not the same two heads the other way round: a pair whose roles an override
 * reversed (WAN_COMPUTE_UUID) has a storage-first key that spells exactly that, and the two launches number the cards differently, so a kept ComfyUI of one
 * must never be taken for the other.
 */
export function multicardInstanceKey(pair, order = CARD_ORDER_STORAGE_FIRST) {
  const head = (c) => c.uuid.replace(/^GPU-/i, "").slice(0, 8).toLowerCase();
  const listed = pairCards(pair, order);
  const prefix = order === CARD_ORDER_COMPUTE_FIRST ? "mcc" : "mc";
  // Every multi-card launch spells every card it lists in launch order so 2-card and 3..N-card instances never collide.
  const full = `${prefix}-${listed.map(head).join("-")}`;
  if (full.length <= 48) return full;
  // INSTANCE_KEY_RE in comfy-lifecycle.mjs caps keys at 48 chars (6+ card nodes exceed 48).
  const digest = createHash("sha256").update(full).digest("hex").slice(0, 8);
  return `${prefix}-${listed.slice(0, 3).map(head).join("-")}-${digest}`;
}

/**
 * multicardLaunch: everything ensureComfy needs to start the card-only ComfyUI, as data.
 *   cudaVisibleDevices   the two UUIDs, STORAGE FIRST: CUDA numbers the visible cards in this order, so the first is
 *                        cuda:0 whatever its nvidia-smi index (a UUID names one card in every ordering);
 *   flags                --gpu-only (dynamic VRAM off, everything on the cards), --disable-pinned-memory (two visible cards on
 *                        Windows, upstream's own guidance), the yaml that adds the harness's node folder, and the custom-node
 *                        whitelist the measurement ran with (the packs found by name + the harness's own);
 *   env                  OFFLOAD_RO_LOAD=1 turns the read-only safetensors reader on inside that ComfyUI;
 *   key                  the instance key, so it has its own port, directories and launch marker.
 * `order` "compute-first" (LTX-2.5) lists the COMPUTE card first, so it is cuda:0, under the instance key of that order; the launch then carries `order` so the
 * device check (checkComfyDevices) knows which card should be which. Absent, the launch is the storage-first one, byte for byte.
 * The flags join the harness's own (--disable-smart-memory --cache-none --reserve-vram), which the measured recipe also used.
 */
export function multicardLaunch(pair, { comfyDir, packDirsFn = packDirs, yaml = EXT_YAML, order = CARD_ORDER_STORAGE_FIRST } = {}) {
  if (!comfyDir) throw placementError("COMFY_DIR is not set, so the custom-node packs the placement needs cannot be found");
  if (!existsSync(yaml)) throw placementError(`the harness's ComfyUI extension file is missing: ${yaml}`);
  const packs = packDirsFn(comfyDir);
  const computeFirst = order === CARD_ORDER_COMPUTE_FIRST;
  // List every card in launch order (storage-first or compute-first) so 3..N-card dynamic auto launches expose cuda:2..N to ComfyUI.
  const listed = pairCards(pair, order);
  return {
    key: multicardInstanceKey(pair, order),
    cards: listed.map((c) => c.uuid),
    cudaVisibleDevices: listed.map((c) => c.uuid).join(","),
    ...(computeFirst ? { order } : {}),
    flags: ["--gpu-only", "--disable-pinned-memory", "--extra-model-paths-config", yaml,
      "--disable-all-custom-nodes", "--whitelist-custom-nodes", ...packs, EXT_NODE_PACK],
    env: { CUDA_DEVICE_ORDER: "PCI_BUS_ID", OFFLOAD_RO_LOAD: "1" },
  };
}

/**
 * multicardPort: the port of a multicard instance, one that no other instance key can hold. The per-card instances own
 * COMFY_PORT_BASE + the card's nvidia-smi index (base .. base + n - 1, n = the cards of the node), so a multicard instance
 * sits above them: base + n + block * n * n + first * n + second, where first and second are the nvidia-smi indexes of the two
 * cards in the order the launch lists them (the order ComfyUI numbers them in) and block is 0 for the storage-first launch
 * and 1 for the compute-first one. The key spells that same ordered pair and order (multicardInstanceKey), so one key has one
 * port and two keys never share one. A two-card node: storage-first 0,1 is base + 3 and 1,0 is base + 4; compute-first
 * 0,1 is base + 7 and 1,0 is base + 8. n is the highest index of the driver's whole table plus one (a display card or a
 * gap in the indexes still counts). 0 when it cannot be worked out (a card absent from the table, a COMFY_PORT_BASE that
 * is no port, a port past 65535): the instance then falls back to the key's own port, as before.
 */
export function multicardPort(launch, table, env = {}) {
  const cards = Array.isArray(launch && launch.cards) ? launch.cards : [];
  const indexOf = (uuid) => (table || []).find((c) => String(c.uuid).toLowerCase() === String(uuid).toLowerCase());
  const found = cards.map(indexOf);
  const [a, b] = found;
  if (cards.length < 2 || found.some((c) => !c) || !(table || []).length) return 0;
  const n = Math.max(...table.map((c) => c.index)) + 1;
  const raw = String(env.COMFY_PORT_BASE ?? "").trim();
  const base = raw ? Number(raw) : COMFY_PORT_BASE;
  if (!Number.isInteger(base) || base < 1024 || base > 65535) return 0;
  if (cards.length > 2) {
    // A larger set sits above both blocks of the pairs (base + n + 2 * n * n):
    // compute-first keeps its original block (offset 0) keyed by (compute=a.index, mask);
    // storage-first gets its own disjoint block above it keyed by (compute=b.index, storage0=a.index, mask)
    // so compute-first and storage-first 3+-card launches never collide on the same port.
    if (n > 8) return 0;
    const mask = found.reduce((m, c) => m | (1 << c.index), 0);
    const cfBlock = n * (1 << n);
    let port;
    if (launch.order === CARD_ORDER_COMPUTE_FIRST) {
      port = base + n + 2 * n * n + a.index * (1 << n) + mask;
    } else {
      port = base + n + 2 * n * n + cfBlock + (b.index * n + a.index) * (1 << n) + mask;
    }
    return port > 65535 ? 0 : port;
  }
  const block = launch.order === CARD_ORDER_COMPUTE_FIRST ? 1 : 0;
  const port = base + n + block * n * n + a.index * n + b.index;
  return port > 65535 ? 0 : port;
}

/**
 * multicardEnv: the environment ensureComfy launches with. The film's driver (and any caller) may carry settings that
 * contradict a two-card --gpu-only launch: a single card pin (COMFY_CARD_UUID, COMFY_CUDA_DEVICE) and dynamic VRAM
 * (COMFY_DYNAMIC_VRAM=on). They are dropped here, for the launch only, and the instance key is set so the instance has
 * its own port (the caller's COMFY_API when it gave one, else multicardPort from the card table), directories and marker.
 */
export function multicardEnv(env, launch, table = []) {
  const out = { ...env, COMFY_INSTANCE: launch.key, COMFY_CARD_UUID: "", COMFY_CUDA_DEVICE: "", COMFY_DYNAMIC_VRAM: "" };
  delete out.CUDA_VISIBLE_DEVICES; // ensureComfy sets it from the launch
  if (!String(env && env.COMFY_API || "").trim()) {
    const port = multicardPort(launch, table, env || {});
    if (port) out.COMFY_API = `http://127.0.0.1:${port}`;
  }
  return out;
}

/**
 * checkComfyDevices compares what the running ComfyUI reports (GET /system_stats devices) with the two cards it was
 * pinned to: cuda:0 should be the storage card and cuda:1 the compute card. ComfyUI numbers its cards in the order of
 * CUDA_VISIBLE_DEVICES; a count, a size or a model name that does not match means the pin did not take. Returns the problems found.
 * `order` "compute-first" (LTX-2.5) swaps the two: cuda:0 should be the compute card and cuda:1 the storage card.
 * What it can prove is the count, the size (to 5 percent) and the model name ("cuda:N <torch name> : <allocator>" holds the nvidia-smi name) of each
 * device. It cannot tell two cards of one model apart, and /system_stats carries no UUID: the order of two such cards is the pin's
 * (CUDA_VISIBLE_DEVICES lists UUIDs, storage first) and the roles' (chooseRoles: of two cards of one model the lower UUID stores, unless WAN_COMPUTE_UUID names the other).
 * A pair of two models (a faster board beside a slower one of one size) is told apart by the model name, so its roles are verified card by card.
 */
export function checkComfyDevices(devices, pair, order = CARD_ORDER_STORAGE_FIRST) {
  const problems = [];
  const cuda = (Array.isArray(devices) ? devices : []).filter((d) => d && d.type === "cuda");
  const listed = pairCards(pair, order);
  if (cuda.length !== listed.length) {
    problems.push(`ComfyUI sees ${cuda.length} CUDA device(s), not the ${listed.length} it was pinned to`);
    return problems;
  }
  const labelOf = (c, i) => {
    if (c === pair.compute) return `cuda:${i} (compute)`;
    if (c === pair.display) return `cuda:${i} (display card, storage)`;
    return `cuda:${i} (storage)`;
  };
  const want = listed.map((c, i) => [labelOf(c, i), c]);
  want.forEach(([label, card], i) => {
    const got = cuda[i];
    const gib = Number(got.vram_total) / 1024 ** 3, expect = card.totalMiB / 1024;
    const squash = (s) => String(s || "").toLowerCase().replace(/\s+/g, " ").trim();
    if (!Number.isFinite(gib) || !Number.isFinite(expect) || Math.abs(gib - expect) > 0.05 * expect) {
      problems.push(`${label} should be idx ${card.index} (${expect.toFixed(1)} GiB) but ComfyUI reports ${Number.isFinite(gib) ? gib.toFixed(1) + " GiB" : "no size"}${got.name ? ` (${got.name})` : ""}`);
    } else if (squash(got.name) && squash(card.name) && !squash(got.name).includes(squash(card.name))) {
      // the same size, another model: a pin that landed on the display card (all three cards of the machine are 15.9 GiB)
      problems.push(`${label} should be idx ${card.index} (${card.name}) but ComfyUI reports ${got.name}`);
    }
  });
  return problems;
}

/**
 * refuseUnmeasuredWan: the builder (wf-wan22-i2v.mjs) refuses --fast under multicard, and its defaults for an expert nobody named
 * are the Q4_K GGUF files (they fit one card, and were not measured split), so a call without --high-unet / --low-unet would be
 * refused too. It does that after the lease is taken, llama-swap is unloaded and ComfyUI has cold-started; the same refusals are
 * made here, before any of it. The experts it accepts are the fp8 safetensors files and the Q8_0 GGUF files.
 */
function refuseUnmeasuredWan(flags) {
  if (flags.fast) throw new Error("--wan-placement multicard was measured on the native recipe only: drop --fast (or use --wan-placement single)");
  for (const flag of ["high-unet", "low-unet"]) {
    const name = flags[flag];
    if (typeof name !== "string" || !name.trim()) {
      throw new Error(`--wan-placement multicard needs --${flag} to name the expert, an fp8 safetensors file or a Q8_0 GGUF file (the builder's default experts are Q4_K GGUF files, which fit one card: use --wan-placement single for those)`);
    }
  }
}

/**
 * The Wan 2.2 sampler's tokens for a clip, from the flags the builder reads (defaults 832x480x49): the latent is 1/8 per side, the patches
 * 2x2 and a latent frame holds 4 frames, so the film's 720x1280x81 is 45 x 80 x 21 = 75,600.
 */
export function wanGeometry(flags) {
  const w = Number(flags.width) || 832, h = Number(flags.height) || 480, f = Number(flags.frames) || 49;
  return { w, h, f, tokens: Math.ceil(w / 16) * Math.ceil(h / 16) * (Math.floor((f - 1) / 4) + 1) };
}
/**
 * The stage sizes of the card-only placement, one set for the runner and for the lease sizing (internal/hostneed declares against the same
 * figures, and a Go test fails when either side drifts):
 *   WAN_FILM_ACTIVATIONS_GIB   what the compute card holds beyond the resident weights at the film's size (720x1280x81, 75,600 tokens): the
 *                              film-size run's compute-card peak, 15.18 GiB (nvidia-smi, 90 s before the hand-over to the second expert), less its 3 GiB resident
 *                              share, which already holds the allocator's slack and the CUDA context;
 *   WAN_COMPUTE_CONTEXT_GIB    a margin the compute card keeps free beyond that figure, CHOSEN and not measured (the figure above is the card's total in
 *                              use, so it already holds a CUDA context; the film-size run left 0.7 GiB free at its peak and this keeps 0.5 of it): with
 *                              it a 15.9 GiB card takes 3.2 GiB of an expert resident at film size (15.9 - 12.2 - 0.5). Only a 3.0 GiB share was ever
 *                              run; 3.2 is the planner's ceiling, not a measured share;
 *   WAN_STORAGE_OVERHEAD_GIB   what the storage card holds besides the donor blocks: the VAE, the CUDA context and the allocator's slack;
 *   WAN_EXPERT_GIB             an fp8 expert (internal/hostneed's documented Wan 2.2 size, rounded up);
 *   WAN_EXPERT_Q8_GIB          a Q8_0 GGUF expert (the 14.349 GiB file, rounded up), chosen by the expert's file name (wanExpertGib).
 */
export const WAN_FILM_ACTIVATIONS_GIB = 12.2;
/** The tokens of the film clip (720x1280x81, see wanGeometry): the largest size anything was measured at. Above it the planner has no figure (geometryNote). */
export const WAN_FILM_TOKENS = 75600;
export const WAN_COMPUTE_CONTEXT_GIB = 0.5;
export const WAN_STORAGE_OVERHEAD_GIB = 0.8;
export const WAN_EXPERT_GIB = 13.4;
export const WAN_EXPERT_Q8_GIB = 14.4;
/** wanIsGguf: is either expert a GGUF file (the launch then loads ComfyUI-GGUF)? */
export function wanIsGguf(flags) {
  return ["high-unet", "low-unet"].some((k) => typeof flags[k] === "string" && /\.gguf$/i.test(flags[k].trim()));
}
/** wanExpertGib: the size one expert is planned at: a Q8_0 GGUF file is 14.4 GiB, anything else the fp8 figure; the larger of the two experts. */
export function wanExpertGib(flags) {
  const q8 = ["high-unet", "low-unet"].some((k) => typeof flags[k] === "string" && /Q8_0\.gguf$/i.test(flags[k].trim()));
  return q8 ? WAN_EXPERT_Q8_GIB : WAN_EXPERT_GIB;
}
/** Below the film's size the activations follow the benchmark's allocator traces (RESULTS 3.5, compute-card peak RESERVED, which is what the card must hold). */
const ACTIVATIONS_GIB_PER_1000_TOKENS = 0.31;
/** Scaled with the tokens, never under this: even a small clip holds a context's worth of buffers. */
const ACTIVATIONS_FLOOR_GIB = 2.0;
/**
 * WAN_FILM_ACTIVATIONS_SAGE_GIB: the same figure as WAN_FILM_ACTIVATIONS_GIB under sage attention (--use-sage-attention in COMFY_EXTRA_ARGS), on the same basis (the
 * compute card's nvidia-smi peak less its resident share, the CUDA context inside). Measured 2026-10-12 on a 16 GB Blackwell pair at the film clip with
 * resident 0: 15,482 MiB in use = 15.119 GiB, rounded up to 15.2: 3.0 GiB more than the default attention's. internal/hostneed declares against the same
 * figure (wanActivationsSageGiB; a Go test pins the two together, so this stays a one-line numeric literal).
 */
export const WAN_FILM_ACTIVATIONS_SAGE_GIB = 15.2;
/**
 * The sage curve is the straight line through the two sage points measured on 2026-10-12: 12.9 GiB at 61,200 tokens (720x1280x65 with 2 GiB resident: 15,216 MiB =
 * 14.859 GiB in use, less the 2.0 GiB share = 12.859, rounded up) and WAN_FILM_ACTIVATIONS_SAGE_GIB at the film's 75,600. It is used from where it meets the default
 * curve's cap (WAN_FILM_ACTIVATIONS_GIB), about 56,800 tokens, up; below that the default curve is above it and sage is sized as the default, which already covers the
 * benchmark's 6.16 GiB reserved with sage at 20,280 tokens (the default gives 6.29 there). Chosen between the points and not measured there; only 61,200 and 75,600 were.
 */
const SAGE_POINT_TOKENS = 61200;
const SAGE_POINT_GIB = 12.9;
const SAGE_LINE_FROM_TOKENS = SAGE_POINT_TOKENS - ((SAGE_POINT_GIB - WAN_FILM_ACTIVATIONS_GIB) * (WAN_FILM_TOKENS - SAGE_POINT_TOKENS)) / (WAN_FILM_ACTIVATIONS_SAGE_GIB - SAGE_POINT_GIB);
/** What the storage card keeps back: the runner's --reserve-vram, default 1.0 (internal/hostneed's default too). A model-load margin, so the compute card's check does not use it. */
const DEFAULT_RESERVE_GIB = 1.0;

/**
 * wanActivationsGib: the sampler's activations on the compute card at this many tokens. The benchmark reserved 2.19 GiB at 7,800 tokens, 3.66 at
 * 14,040, 5.31 at 20,280 (5.67 on the native allocator, 6.16 with sage attention) and 5.50 at 32,400; 0.31 GiB per 1,000 tokens is never under
 * any of them. The film's own size is where the measurements end: the full model there was measured at 12.2 GiB beyond its resident share (the film-size run),
 * and the planner has no figure above it, so it holds 12.2 there. The activations are expected to grow with the tokens, which is why a bigger clip is
 * said to be unsized (geometryNote) and not read as one that needs no more.
 * `attention` is "sage" under --use-sage-attention (wanAttentionMode), which holds more activations: the straight line through the two sage points (SAGE_POINT_*,
 * WAN_FILM_ACTIVATIONS_SAGE_GIB) from where it meets the default's cap, held at the film's sage figure above the film's size; anything else is the default curve.
 * From SAGE_LINE_FROM_TOKENS up the line is at or above the default's cap, so sage is never under the default (a test walks the whole range).
 */
export function wanActivationsGib(tokens, attention = "default") {
  const base = Math.min(WAN_FILM_ACTIVATIONS_GIB, Math.max(ACTIVATIONS_FLOOR_GIB, (tokens / 1000) * ACTIVATIONS_GIB_PER_1000_TOKENS));
  if (attention !== "sage" || tokens < SAGE_LINE_FROM_TOKENS) return base;
  return Math.min(WAN_FILM_ACTIVATIONS_SAGE_GIB, SAGE_POINT_GIB + ((tokens - SAGE_POINT_TOKENS) * (WAN_FILM_ACTIVATIONS_SAGE_GIB - SAGE_POINT_GIB)) / (WAN_FILM_TOKENS - SAGE_POINT_TOKENS));
}

/**
 * wanAttentionMode: "sage" when COMFY_EXTRA_ARGS carries sage attention, else "default". The value is split on whitespace the way ensureComfy splits it for the launch
 * (comfy-lifecycle.mjs launchFlags), and read token by token with isSageAttentionToken: the exact flag or an argparse prefix of it. Only sage was measured; another
 * attention flag (flash, split, quad, pytorch) is sized as the default.
 */
export function wanAttentionMode(env = process.env) {
  const extra = String((env && env.COMFY_EXTRA_ARGS) || "").split(/\s+/).filter(Boolean);
  return extra.some(isSageAttentionToken) ? "sage" : "default";
}

/**
 * checkResident: a resident share one of the two cards cannot hold would run out of memory in the first sampler step, 80 minutes into a
 * film-size run's lease, with both cards held. The compute card holds the share and the sampler's activations; the storage card holds the rest of
 * the expert (the donor blocks), the VAE and the context. The compute card must hold the share + the activations + WAN_COMPUTE_CONTEXT_GIB, which is
 * the measured peak plus a chosen margin (15.9 - 12.2 - 0.5 = 3.2 GiB at film size, and the measured 3 passes); the storage card must fit its blocks inside its
 * size less --reserve-vram, which is ComfyUI's model-load margin and not an activation ceiling, so the compute card's check does not use it. Both
 * with the figures internal/hostneed declares against, at this geometry (the smaller the clip, the less the activations need).
 */
function checkResident(residentGb, pair, flags, attention = "default") {
  const expertGib = wanExpertGib(flags);
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const computeGib = pair.compute.totalMiB / 1024, storageGib = pair.storage.totalMiB / 1024;
  const { w, h, f, tokens } = wanGeometry(flags);
  const activations = wanActivationsGib(tokens, attention);
  const most = computeGib - activations - WAN_COMPUTE_CONTEXT_GIB;
  if (residentGb > most) {
    if (attention === "sage") {
      // the sage clause comes BEFORE "at most", and the default mode's tail is replaced: the measured recipe that keeps 3 is the default attention's, the very share refused here
      throw placementError(`--wan-resident-gb ${residentGb} leaves the compute card (idx ${pair.compute.index}, ${computeGib.toFixed(1)} GiB) about ${activations.toFixed(1)} GiB for the sampler's activations at ${w}x${h}x${f} (${tokens} tokens) and ${WAN_COMPUTE_CONTEXT_GIB} GiB for the CUDA context, with --use-sage-attention in COMFY_EXTRA_ARGS sizing the activations for sage attention (${WAN_FILM_ACTIVATIONS_SAGE_GIB} GiB at film size, ${WAN_FILM_ACTIVATIONS_GIB} without it): at most ${most.toFixed(1)} GiB of an expert can stay resident there (--wan-resident-gb 0 is the measured setting at film size; or drop the flag)`);
    }
    throw placementError(`--wan-resident-gb ${residentGb} leaves the compute card (idx ${pair.compute.index}, ${computeGib.toFixed(1)} GiB) about ${activations.toFixed(1)} GiB for the sampler's activations at ${w}x${h}x${f} (${tokens} tokens) and ${WAN_COMPUTE_CONTEXT_GIB} GiB for the CUDA context: at most ${most.toFixed(1)} GiB of an expert can stay resident there (the measured film-size recipe keeps ${WAN_RESIDENT_GB_DEFAULT})`);
  }
  const donor = expertGib - residentGb;
  const stored = donor + WAN_STORAGE_OVERHEAD_GIB;
  const usable = storageGib - reserve;
  if (stored > usable) {
    const least = expertGib + WAN_STORAGE_OVERHEAD_GIB - usable;
    const way = least <= most
      ? `a --wan-resident-gb of at least ${least.toFixed(1)} (and at most ${most.toFixed(1)}) keeps enough of the expert on the compute card`
      : "no resident share fits both cards at this geometry: lease two larger cards";
    throw placementError(`--wan-resident-gb ${residentGb} leaves the storage card (idx ${pair.storage.index}, ${storageGib.toFixed(1)} GiB) ${donor.toFixed(1)} GiB of donor blocks + ${WAN_STORAGE_OVERHEAD_GIB} GiB for the VAE and the context = ${stored.toFixed(1)} GiB against ${usable.toFixed(1)} GiB usable (the card less ${reserve} GiB of --reserve-vram): ${way}`);
  }
}

/**
 * The LTX-2.5 stage sizes of the card-only placement (render/wf-ltx25-i2v.mjs; internal/hostneed declares against the same figures). The file sizes are
 * measured (the int8 convrot DiT 20.03 GiB, the video VAE 1.37, the audio VAE 0.34, the x2 latent upscaler 0.93), rounded up; the overhead is the Wan one:
 *   LTX_DIT_GIB               the DiT (20.03 GiB on disk);
 *   LTX_STORAGE_VAES_GIB      what the graph puts beside the donor blocks on the storage card: the video and the audio VAE (1.71 GiB);
 *   LTX_UPSCALER_GIB          the latent upscaler, which has no device input and loads on the compute card (cuda:0, ComfyUI's default device). The runner's
 *                             own check no longer adds it (it is inside the measured peaks, ltxBeyondShareGib); internal/hostneed, which reads no geometry,
 *                             still declares against it;
 *   LTX_STORAGE_OVERHEAD_GIB  the CUDA context and the allocator's slack on the storage card, the Wan placement's 0.8 (WAN_STORAGE_OVERHEAD_GIB);
 * and the compute card keeps WAN_COMPUTE_CONTEXT_GIB free. What the compute card holds beyond the DiT's share is sized from the two measured clips
 * (LTX_PEAK_SMALL, LTX_PEAK_LARGE below): a share the clip leaves no room for is refused before ComfyUI starts, and with no share named the planner lowers the
 * default to what the clip leaves (ltxResidentGb). The text encoder (14.32 GiB, split by LTX25_TE_ALLOCATION_DEFAULT, measured 7.07 GiB on the compute card and
 * 7.26 on the storage card) is gone from the cards before the DiT lands, so it is not a stage of either card.
 */
export const LTX_DIT_GIB = 20.1;
export const LTX_DIT_BF16_GIB = 39.1;
export const LTX_TE_GIB = 14.3;
export const LTX_STORAGE_VAES_GIB = 1.8;
export const LTX_UPSCALER_GIB = 1.0;
export const LTX_STORAGE_OVERHEAD_GIB = WAN_STORAGE_OVERHEAD_GIB;

/** ltxDitGib: actual DiT size in GiB for dynamic auto placement (39.1 GiB for bf16, else 20.1 GiB int8). */
export function ltxDitGib(flags) {
  const name = typeof flags?.transformer === "string" ? flags.transformer.trim() : "";
  return /bf16|fp16/i.test(name) ? LTX_DIT_BF16_GIB : LTX_DIT_GIB;
}

/** LTX-2.5 under multicard: a .safetensors DiT the DisTorch2 loader reads, and one that fits the pair at all (a bf16 DiT is about 39 GiB, the two cards hold 31.8). */
function refuseUnmeasuredLtx(flags) {
  const name = typeof flags.transformer === "string" ? flags.transformer.trim() : "";
  if (name && !/\.safetensors$/i.test(name)) {
    throw new Error(`--wan-placement multicard places the LTX-2.5 DiT as a .safetensors file through the DisTorch2 loader; --transformer ${JSON.stringify(name)} is not one: use --wan-placement single for it`);
  }
  if (/bf16/i.test(name)) {
    throw new Error(`--wan-placement multicard places the int8 LTX-2.5 DiT (20 GiB); --transformer ${JSON.stringify(name)} is the bf16 one (about 39 GiB), which does not fit two 16 GiB cards: use --wan-placement single for it`);
  }
  if ("pool-vvram-gb" in flags) {
    throw new Error("--wan-placement multicard and --pool-vvram-gb are two placements of the same DiT: pass one of them");
  }
}

/** ltxShareTooLarge: the refusal of a named share the compute card cannot keep for this clip, with the figures. */
function ltxShareTooLarge(residentGb, pair, flags, most) {
  const { w, h, f, tokens } = ltxGeometry(flags);
  const computeGib = pair.compute.totalMiB / 1024;
  return `--wan-resident-gb ${residentGb} (the DiT's share on the compute card for --model ltx25) leaves the compute card (idx ${pair.compute.index}, ${computeGib.toFixed(1)} GiB) ${(computeGib - residentGb).toFixed(1)} GiB, and at ${w}x${h}x${f} (${tokens} tokens) the sampler's activations, the latent upsampler and the context take about ${ltxBeyondShareGib(tokens).toFixed(1)} GiB there (measured: 2.34 GiB at 1280x704x121, 15.31 GiB at 1920x1088x481) with ${WAN_COMPUTE_CONTEXT_GIB} GiB kept free: at most ${Math.max(0, most).toFixed(1)} GiB can be resident for this clip (leave the flag out and the planner picks the share)`;
}

/**
 * checkLtxResident: the LTX-2.5 DiT's resident share against the two cards (checkResident's counterpart). The compute card holds the share and what the clip
 * holds beyond it (ltxBeyondShareGib: the sampler's activations, the latent upsampler and the context, from the two measured clips); the storage card holds the
 * rest of the DiT (the donor blocks), both VAEs and its context inside its size less --reserve-vram.
 */
function checkLtxResident(residentGb, pair, flags) {
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const computeGib = pair.compute.totalMiB / 1024, storageGib = pair.storage.totalMiB / 1024;
  const most = ltxMostResidentGib(computeGib, flags);
  if (residentGb > most) throw placementError(ltxShareTooLarge(residentGb, pair, flags, most));
  const donor = LTX_DIT_GIB - residentGb;
  const stored = donor + LTX_STORAGE_VAES_GIB + LTX_STORAGE_OVERHEAD_GIB;
  const usable = storageGib - reserve;
  if (stored > usable) {
    const least = LTX_DIT_GIB + LTX_STORAGE_VAES_GIB + LTX_STORAGE_OVERHEAD_GIB - usable;
    const way = least <= most
      ? `a --wan-resident-gb of at least ${least.toFixed(1)} (and at most ${most.toFixed(1)}) keeps enough of the DiT on the compute card`
      : `no resident share fits both cards at this clip (the compute card can keep at most ${Math.max(0, most).toFixed(1)} GiB of the DiT): lease a third card, which stores the rest (the placement takes up to ${LTX_MAX_CARDS})`;
    throw placementError(`--wan-resident-gb ${residentGb} leaves the storage card (idx ${pair.storage.index}, ${storageGib.toFixed(1)} GiB) ${donor.toFixed(1)} GiB of donor blocks + ${LTX_STORAGE_VAES_GIB} GiB for the two VAEs + ${LTX_STORAGE_OVERHEAD_GIB} GiB for the context = ${stored.toFixed(1)} GiB against ${usable.toFixed(1)} GiB usable (the card less ${reserve} GiB of --reserve-vram): ${way}`);
  }
}

/**
 * ltxGeometry: the clip the LTX-2.5 builder makes from the flags (comfy-video.mjs: 1920x1088 and 121 frames unless named), each side floored to 32 as the builder
 * floors it, and the tokens of its second sampler stage: the latent is 1/32 per side and a latent frame holds 8 frames, so 1280x704x121 is 40 x 22 x 16 = 14,080
 * and 1920x1088x481 is 60 x 34 x 61 = 124,440.
 */
export function ltxGeometry(flags) {
  const side = (v, d) => Math.max(64, Math.floor((Number(v) || d) / 32) * 32);
  const w = side(flags.width, 1920), h = side(flags.height, 1088), f = Number(flags.frames) || 121;
  return { w, h, f, tokens: (w / 32) * (h / 32) * (Math.floor((f - 1) / 8) + 1) };
}

/**
 * What the compute card holds BEYOND the DiT's resident share at its peak (the nvidia-smi figure less the share: the sampler's activations, the latent upscaler
 * and the CUDA context together), at the two clips that were measured, both on three 16 GiB cards on 2026-11-28:
 *   LTX_PEAK_SMALL   1280x704x121: 14.34 GiB with a 12 GiB share (11.06 GiB with the default 9), so 2.34 GiB beyond the share, in the second sampler;
 *   LTX_PEAK_LARGE   1920x1088x481: 15.31 GiB with no share at all, while the x2 latent upsampler ran (the second sampler then held 13.8 GiB). A 16 GiB card
 *                    has 0.6 GiB left there, so this clip is the largest such a card computes and it takes no resident share.
 * ltxBeyondShareGib is the straight line through the two, held at the smaller figure under the smaller clip. Between the points it is interpolated, not measured,
 * and above the larger it is the same line with nothing measured behind it (ltxGeometryNote).
 */
export const LTX_PEAK_SMALL = Object.freeze({ tokens: 14080, gib: 2.34 });
export const LTX_PEAK_LARGE = Object.freeze({ tokens: 124440, gib: 15.31 });
export function ltxBeyondShareGib(tokens) {
  const slope = (LTX_PEAK_LARGE.gib - LTX_PEAK_SMALL.gib) / (LTX_PEAK_LARGE.tokens - LTX_PEAK_SMALL.tokens);
  return Math.max(LTX_PEAK_SMALL.gib, LTX_PEAK_SMALL.gib + (tokens - LTX_PEAK_SMALL.tokens) * slope);
}

/**
 * What a STORAGE card holds beyond its share of the DiT while it runs its own blocks (--ltx-compute stored: the hidden states of the pass and one block's
 * activations), at the two clip sizes:
 *   LTX_STORED_WORK_SMALL   1280x704x121, measured 2026-11-29 on three 16 GiB cards: the storage card peaked at 12.84 GiB running blocks 0-22, against 11.09 GiB
 *                           with the same 11.1 GiB share stored and not computed, so 1.75 GiB;
 *   LTX_STORED_WORK_LARGE   1920x1088x481, NOT measured on a storage card: the compute card's own second-sampler peak with no share at all (13.8 GiB) less
 *                           its context, which is what any card running blocks of that pass must hold.
 * ltxStoredWorkGib is the straight line through the two, held at the smaller figure under the smaller clip, as ltxBeyondShareGib is. LTX_DONOR_BLOCK_GIB is
 * one block's weights in transit (20.1 GiB over 48 blocks, rounded up): a display card stores blocks and never computes, so its blocks run on the card the
 * pass is on, and that card holds one of them at a time beside its own work.
 */
export const LTX_STORED_WORK_SMALL = Object.freeze({ tokens: 14080, gib: 1.75 });
export const LTX_STORED_WORK_LARGE = Object.freeze({ tokens: 124440, gib: 13.3 });
export const LTX_DONOR_BLOCK_GIB = 0.5;
export function ltxStoredWorkGib(tokens) {
  const slope = (LTX_STORED_WORK_LARGE.gib - LTX_STORED_WORK_SMALL.gib) / (LTX_STORED_WORK_LARGE.tokens - LTX_STORED_WORK_SMALL.tokens);
  return Math.max(LTX_STORED_WORK_SMALL.gib, LTX_STORED_WORK_SMALL.gib + (tokens - LTX_STORED_WORK_SMALL.tokens) * slope);
}

/** ltxMostResidentGib: the largest share of the DiT the compute card can keep for this clip: its size less what the clip holds beyond the share and WAN_COMPUTE_CONTEXT_GIB kept free. Below 0 when the card cannot compute the clip at all. */
export function ltxMostResidentGib(computeGib, flags) {
  return computeGib - ltxBeyondShareGib(ltxGeometry(flags).tokens) - WAN_COMPUTE_CONTEXT_GIB;
}

/**
 * ltxResidentGb: the DiT's share on the compute card for this clip. A share the caller names (--wan-resident-gb) is theirs and is judged by the checks; with none
 * named it is the measured default (LTX25_RESIDENT_GB_DEFAULT), lowered in half-GiB steps to what the compute card can keep for this clip, down to 0 for a long
 * 1080p clip. Returns { residentGb, lowered } (`lowered` true when the default did not fit the clip).
 */
export function ltxResidentGb(flags, computeGib) {
  if ("wan-resident-gb" in flags) return { residentGb: wanResidentGb(flags, LTX25_RESIDENT_GB_DEFAULT), lowered: false };
  const most = ltxMostResidentGib(computeGib, flags);
  if (most >= LTX25_RESIDENT_GB_DEFAULT) return { residentGb: LTX25_RESIDENT_GB_DEFAULT, lowered: false };
  return { residentGb: Math.max(0, Math.floor(most * 2) / 2), lowered: true };
}

/** refuseLtxClip: a clip the compute card cannot compute with no share at all is refused before anything starts; any share is then beside the point. */
function refuseLtxClip(pair, flags) {
  const { w, h, f, tokens } = ltxGeometry(flags);
  const computeGib = pair.compute.totalMiB / 1024;
  if (ltxMostResidentGib(computeGib, flags) >= 0) return;
  throw placementError(`${w}x${h}x${f} (${tokens} tokens in the second sampler stage) needs about ${ltxBeyondShareGib(tokens).toFixed(1)} GiB on the compute card beyond the DiT (the sampler's activations, the latent upsampler and the context; measured 15.31 GiB at 1920x1088x481, ${LTX_PEAK_LARGE.tokens} tokens) and ${WAN_COMPUTE_CONTEXT_GIB} GiB kept free, and the compute card (idx ${pair.compute.index}) is ${computeGib.toFixed(1)} GiB: more cards add storage for the weights, not room for the sampler, so the clip needs a larger compute card or fewer frames`);
}

/** ltxGeometryNote: what the planner says about a clip bigger than the largest measured one, "" at that size and under. */
export function ltxGeometryNote(flags) {
  const { w, h, f, tokens } = ltxGeometry(flags);
  if (tokens <= LTX_PEAK_LARGE.tokens) return "";
  return `LTX-GEOMETRY-NOTE: ${w}x${h}x${f} (${tokens} tokens) is bigger than the largest measured clip (1920x1088x481, ${LTX_PEAK_LARGE.tokens} tokens): nothing above it was measured, so the compute card is sized on the line through the two measured clips, about ${ltxBeyondShareGib(tokens).toFixed(1)} GiB beyond the DiT's share, and can run out of memory in the latent upsampler or the second sampler`;
}

/**
 * The room check (2026-11-29). The placement sizes each card by its whole memory, from a card table read before the lease clears the cards (the llama-swap
 * unload runs in the slot, after the plan), so it cannot see memory that a process outside the harness holds. A 20 s 1080p door call ran while a video
 * editor held 2.7 GiB on the compute card, which this clip leaves 0.6 GiB at its peak: PyTorch recovered from 35 allocation failures, 96 MiB went to shared
 * GPU memory for 13 s, and nothing said so. ltxRoomPeaks is what the plan puts on each card at its peak: the compute card its share of the DiT and what the
 * clip holds beyond it; a storage card its share, both VAEs on the last one, the context, and its working room when it runs the blocks it stores. The display
 * card is left out, because its share is already planned against what is in use on it. ltxRoomNote reads the cards again once ComfyUI is up, inside the lease
 * (comfy-video.mjs), and names each card on which the memory in use beside this job's ComfyUI is more than the plan leaves free there. It changes nothing: it
 * is said, and the render goes on, because the clip that ran short still came out right.
 * The use is nvidia-smi's memory.used (queryCardUse), the figure the peaks were measured in: total less free also counts the driver's own reserve (260 MiB
 * on a 16 GiB card), which no process holds. LTX_ROOM_FLOOR_MIB is what this job's own ComfyUI may already hold on a card before it loads anything: a kept
 * instance after its free held 222 to 224 MiB per card by Windows' counters, 278 to 356 MiB of memory.used with nothing else on the card (2026-11-29);
 * use above it is someone else's.
 */
export const LTX_ROOM_FLOOR_MIB = 400;

/**
 * queryCardUse: each card's memory in use now, nvidia-smi memory.used, as a map from the lower-cased UUID to MiB. A query of its own (the card table's
 * columns stay what its display ladder needs), best effort: a driver that does not answer gives an empty map, and a use that is no number is left out.
 */
export function queryCardUse(spawnSync = nodeSpawnSync) {
  const use = new Map();
  let r;
  try { r = spawnSync("nvidia-smi", ["--query-gpu=uuid,memory.used", "--format=csv,noheader,nounits"], { encoding: "utf8", timeout: 30000, windowsHide: true }); } catch { return use; }
  if (!r || r.status !== 0 || !r.stdout) return use;
  return parseCardUseCsv(r.stdout);
}

function parseCardUseCsv(stdout) {
  const use = new Map();
  for (const raw of String(stdout).split(/\r?\n/)) {
    const cols = raw.split(",").map((c) => c.trim());
    const mib = Number(cols[1]);
    if (/^GPU-/i.test(cols[0]) && cols[1] !== "" && Number.isFinite(mib) && mib >= 0) use.set(cols[0].toLowerCase(), mib);
  }
  return use;
}

/**
 * queryCardUseAsync: non-blocking twin of queryCardUse for calls under an active GPU lease
 * so slow nvidia-smi queries never stall /offload/hold or reclear timers.
 */
export function queryCardUseAsync(spawnImpl = nodeSpawn) {
  return new Promise((resolve) => {
    const use = new Map();
    let child;
    try {
      child = spawnImpl("nvidia-smi", ["--query-gpu=uuid,memory.used", "--format=csv,noheader,nounits"], {
        stdio: ["ignore", "pipe", "ignore"],
        windowsHide: true,
      });
    } catch {
      return resolve(use);
    }
    let stdout = "";
    let settled = false;
    const finish = (res) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve(res);
    };
    const timer = setTimeout(() => {
      try { child.kill("SIGKILL"); } catch { /* ignore */ }
      finish(use);
    }, 30000);
    child.stdout?.setEncoding("utf8");
    child.stdout?.on("data", (d) => { if (stdout.length < 256 * 1024) stdout += d; });
    child.on("error", () => finish(use));
    child.on("close", (code) => finish(code === 0 && stdout ? parseCardUseCsv(stdout) : use));
  });
}
export function ltxRoomPeaks(pair, residentGb, flags, placed = null, { stored = false } = {}) {
  const { tokens } = ltxGeometry(flags);
  const computePeak = residentGb + ltxBeyondShareGib(tokens);
  const work = stored ? ltxStoredWorkGib(tokens) + (pair.display ? LTX_DONOR_BLOCK_GIB : 0) : 0;
  const peak = (card, role, peakGib) => ({ uuid: card.uuid, index: card.index, totalMiB: card.totalMiB, role, peakGib });
  if (!placed) {
    return [peak(pair.compute, "compute", computePeak), peak(pair.storage, "storage", Math.max(0, LTX_DIT_GIB - residentGb) + LTX_STORAGE_VAES_GIB + LTX_STORAGE_OVERHEAD_GIB)];
  }
  return placed.shares.filter((s) => !s.display).map((s) => (s.card === pair.compute
    ? peak(s.card, "compute", computePeak)
    : peak(s.card, "storage", s.ditGib + (s.vaes ? LTX_STORAGE_VAES_GIB : 0) + LTX_STORAGE_OVERHEAD_GIB + (s.ditGib > 0 ? work : 0))));
}
export function ltxRoomNote(peaks, use, { floorMiB = LTX_ROOM_FLOOR_MIB } = {}) {
  const short = [];
  for (const p of peaks || []) {
    // a card the query did not answer for is left to the plan
    const usedMiB = use instanceof Map ? use.get(String(p.uuid).toLowerCase()) : undefined;
    if (!Number.isFinite(usedMiB)) continue;
    const otherGib = Math.max(0, usedMiB - floorMiB) / 1024;
    const spareGib = Math.max(0, p.totalMiB / 1024 - p.peakGib);
    if (otherGib > spareGib) short.push(`idx ${p.index} (${p.role}) has ${otherGib.toFixed(1)} GiB in use beside this job's ComfyUI, and the plan leaves ${spareGib.toFixed(1)} GiB of its ${(p.totalMiB / 1024).toFixed(1)} GiB free at the clip's peak (${p.peakGib.toFixed(1)} GiB there)`);
  }
  if (short.length === 0) return "";
  return `LTX-ROOM-NOTE: memory the placement did not plan for is in use on this render's cards: ${short.join("; ")}. The render goes on. Where it runs short, PyTorch frees its cache and retries, which is slower, and what still does not fit goes to shared GPU memory in host RAM, which is slower still. The memory belongs to another process (local-offload gpu status names it on its foreign GPU memory holders line), and the cards are shared, so the harness leaves it where it is`;
}

/**
 * The decode of an LTX-2.5 clip under the card-only launch. ComfyUI's tiled decode (VAEDecodeTiled) builds the whole clip's frames, and a one-channel weight map
 * beside them, on the VAE's card (comfy.utils.tiled_scale_multidim under --gpu-only): 16 bytes per pixel per frame, float32. That is 1.6 GiB at 1280x704x121
 * and 15.0 GiB at 1920x1088x481, which no 16 GiB card holds beside the VAE. So above LTX_STOCK_DECODE_MAX_GIB of that buffer the graph decodes with the
 * harness's own node (OffloadVAEDecodeTiledOnCards: the same tiles, one temporal tile at a time, the finished frames kept on the compute card, which the DiT
 * has left by then), and at or under it the stock node, as the measured recipe did. CHOSEN, not measured: the VAE's card holds both VAEs (1.8 GiB), its
 * context and one tile's activations beside the buffer, and 6 GiB leaves it half the card.
 *   LTX_DECODE_TILE_FRAMES   the frames of one temporal tile of the builder's decode (temporal_size 64: 8 latent frames, 8 x 8 - 7 = 57), which is what moves
 *                            to the frames' card at a time.
 * The frames themselves are 12 bytes per pixel per frame and must fit the compute card with one tile and its context (ltxDecode refuses a clip whose frames do
 * not: nothing here ever falls back to system RAM).
 */
export const LTX_STOCK_DECODE_MAX_GIB = 6;
export const LTX_DECODE_TILE_FRAMES = 57;
/**
 * The decode on several cards: the temporal tiles of a clip are independent, so every card with room decodes some of them at once, each with its own copy of
 * the video VAE for the length of the decode (OffloadVAEDecodeTiledOnCards, decode_devices). The DiT has left the cards by then (OffloadFreeForDecode).
 *   LTX_DECODE_WORKER_GIB   what one decoding card holds: the VAE's own card peaked at 6.5 GiB at 1280x704 and 7.9 GiB at 1920x1088 on 2026-11-28 (both VAEs,
 *                           one temporal tile's activations and its frames), and the tiles are bounded by tile_size, not by the clip, so 8 GiB at any size.
 * A card joins when it has that much beside what it already holds then: the frames' card holds the clip's frames and one tile in transit, a storage card its
 * context. A display card never decodes, and a clip of one temporal tile has nothing to share out.
 */
export const LTX_DECODE_WORKER_GIB = 8;

/**
 * ltxDecode: which decode the graph gets for this clip, { mode: "stock" } or { mode: "cards", framesDevice, framesGib }, and the refusal of a clip whose finished
 * frames no card of the pair can hold.
 */
export function ltxDecode(flags, pair, { vaeDevice = LTX25_STORAGE_DEVICE } = {}) {
  const { w, h, f } = ltxGeometry(flags);
  const perFrameGib = (w * h * 12) / 1024 ** 3;
  const stockGib = (w * h * f * 16) / 1024 ** 3;
  const framesGib = perFrameGib * f, tileGib = perFrameGib * Math.min(f, LTX_DECODE_TILE_FRAMES);
  const computeGib = pair.compute.totalMiB / 1024;
  const room = computeGib - WAN_COMPUTE_CONTEXT_GIB;
  // the cards that decode beside the VAE's own, in the launch's device names (cuda:0 is the compute card, which also keeps the frames)
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const ordered = pairCards(pair, CARD_ORDER_COMPUTE_FIRST);
  const temporalTiles = f > LTX_DECODE_TILE_FRAMES ? Math.ceil((Math.floor((f - 1) / 8) + 1 - 2) / 6) : 1;
  const decodeDevices = temporalTiles < 2 ? [] : ordered.map((c, i) => ({ c, device: `cuda:${i}` })).filter(({ c, device }) => {
    if (c === pair.display || device === vaeDevice) return false;
    const held = c === pair.compute ? framesGib + tileGib + WAN_COMPUTE_CONTEXT_GIB : reserve + LTX_STORAGE_OVERHEAD_GIB;
    return c.totalMiB / 1024 - held >= LTX_DECODE_WORKER_GIB;
  }).map(({ device }) => device).slice(0, temporalTiles - 1);
  if (stockGib <= LTX_STOCK_DECODE_MAX_GIB && decodeDevices.length === 0) return { mode: "stock", stockGib };
  if (framesGib + tileGib > room) {
    const longest = Math.floor((room - tileGib) / perFrameGib);
    throw placementError(`the decoded frames of ${w}x${h}x${f} are ${framesGib.toFixed(1)} GiB (float32, 12 bytes per pixel per frame), and with one temporal tile (${tileGib.toFixed(1)} GiB) and ${WAN_COMPUTE_CONTEXT_GIB} GiB of context they do not fit the card that keeps them (idx ${pair.compute.index}, ${computeGib.toFixed(1)} GiB): at this size the longest clip is about ${Math.max(0, longest)} frames. The placement keeps the frames on a card and never in system RAM, so it stops here`);
  }
  return { mode: "cards", framesDevice: LTX25_COMPUTE_DEVICE, framesGib, stockGib, decodeDevices, temporalTiles };
}

/**
 * ltxBatchClips: the clips ONE graph may sample before it decodes any (comfy-video.mjs --batch, mergeLtx25Batch). The sampler holds one clip at a time, so the
 * limit is the decode's: with the decode on cards, each decode waits for the clip before it, so the frames of two clips are on the frames' card at once,
 * beside one temporal tile in transit and that card's own decoding share when it decodes too; a clip whose frames do not fit twice renders one per graph. The
 * stock decode (a clip of one temporal tile) keeps every clip's frames beside the VAE until they are saved, so it takes as many as fit there with one decode.
 */
export function ltxBatchClips(flags, pair, decode) {
  const { w, h, f } = ltxGeometry(flags);
  const perFrameGib = (w * h * 12) / 1024 ** 3;
  const framesGib = perFrameGib * f, tileGib = perFrameGib * Math.min(f, LTX_DECODE_TILE_FRAMES);
  if (decode.mode === "cards") {
    const worker = decode.decodeDevices.includes(LTX25_COMPUTE_DEVICE) ? LTX_DECODE_WORKER_GIB : 0;
    const room = pair.compute.totalMiB / 1024 - WAN_COMPUTE_CONTEXT_GIB;
    return 2 * framesGib + tileGib + worker <= room ? LTX25_BATCH_MAX : 1;
  }
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const room = pair.storage.totalMiB / 1024 - reserve - LTX_STORAGE_OVERHEAD_GIB - LTX_DECODE_WORKER_GIB;
  return Math.max(1, Math.min(LTX25_BATCH_MAX, Math.floor(room / framesGib)));
}

/**
 * The share of the display card's memory a job may fill: the default of the harness's gpu_display_cap_pct (internal/config, DefaultGPUDisplayCapPct). The runner
 * does not read the harness's config, so a caller whose cap is lower names a smaller --wan-display-gb.
 */
export const LTX_DISPLAY_CAP_FRACTION = 0.6;

/**
 * ltxPlacement: the shares of an LTX-2.5 set of more than two cards (resolveLtxCards), as the strings and devices the graph takes, or the refusal of a set
 * that cannot hold the DiT. Devices are the launch's: cuda:0 the compute card, cuda:1 the first storage card, then the rest, the display card last.
 *   the DiT (LTX_DIT_GIB)  `residentGb` on the compute card (0 is allowed: a long 1080p clip needs the whole card for the sampler); the display card's named share
 *                          (--wan-display-gb), which must fit under LTX_DISPLAY_CAP_FRACTION of the card with what the desktop already uses (read from the
 *                          card table now) and LTX_STORAGE_OVERHEAD_GIB of context; then the non-display storage cards, the one on the WIDEST link first,
 *                          each up to its size less --reserve-vram, its context and what else it holds; the last of them takes what is left (the string's
 *                          wildcard, which DisTorch2 would otherwise give to the CPU, that is system RAM);
 *   both VAEs              on that last storage card, the one on the narrowest link: a VAE crosses the link once, a donor block at every sampler step;
 *   the text encoder       split as on a pair (LTX25_TE_ALLOCATION_DEFAULT: 7 GiB on the compute card, the rest on cuda:1), and gone before the DiT lands.
 * `stored` (--ltx-compute stored) sizes the same shares for a pass in which every non-display card runs the blocks it stores: each storage card then keeps
 * ltxStoredWorkGib of this clip free beside its share (and LTX_DONOR_BLOCK_GIB more when a display card's blocks run on the others), a card left with no room
 * gets no share, and a pair is placed here too.
 * Returns { ditAllocation, teAllocation, vaeDevice, shares } with shares = [{ card, device, ditGib, vaes, display }] for the summary line.
 */
export function ltxPlacement(pair, residentGb, flags, links = new Map(), { stored = false, ditGib = LTX_DIT_GIB } = {}) {
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const work = stored ? ltxStoredWorkGib(ltxGeometry(flags).tokens) + (pair.display ? LTX_DONOR_BLOCK_GIB : 0) : 0;
  const ordered = pairCards(pair, CARD_ORDER_COMPUTE_FIRST);
  const device = (c) => `cuda:${ordered.indexOf(c)}`;
  const gib = (c) => c.totalMiB / 1024;
  const most = ltxMostResidentGib(gib(pair.compute), flags);
  if (residentGb > most) throw placementError(ltxShareTooLarge(residentGb, pair, flags, most));
  let left = Math.max(0, ditGib - residentGb);
  const shares = [{ card: pair.compute, device: device(pair.compute), ditGib: Math.min(residentGb, ditGib), vaes: false, display: false }];
  if (pair.display) {
    const total = gib(pair.display), used = Math.max(0, (pair.display.totalMiB - pair.display.freeMiB) / 1024);
    const room = LTX_DISPLAY_CAP_FRACTION * total - used - LTX_STORAGE_OVERHEAD_GIB;
    if (pair.displayGb > room) {
      throw placementError(`--wan-display-gb ${pair.displayGb} does not fit the display card (idx ${pair.display.index}, ${total.toFixed(1)} GiB): ${used.toFixed(1)} GiB of it is in use now, jobs may fill ${Math.round(LTX_DISPLAY_CAP_FRACTION * 100)} percent of the card (${(LTX_DISPLAY_CAP_FRACTION * total).toFixed(1)} GiB) and the context takes ${LTX_STORAGE_OVERHEAD_GIB}, so at most ${Math.max(0, room).toFixed(1)} GiB of the DiT can go there: name that much or less, or leave the display card out`);
    }
    const take = Math.min(pair.displayGb, left);
    shares.push({ card: pair.display, device: device(pair.display), ditGib: take, vaes: false, display: true });
    left -= take;
  }
  const stores = ordered.slice(1).filter((c) => c !== pair.display)
    .sort((a, b) => linkWidth(b, links) - linkWidth(a, links) || (a.uuid.toLowerCase() < b.uuid.toLowerCase() ? -1 : 1));
  if (stores.length === 0) {
    throw placementError("LTX-2.5 multi-card placement needs at least one non-display storage card beside the compute card");
  }
  const last = stores[stores.length - 1];
  // a card that runs its blocks keeps `work` free beside them; one that gets no share runs nothing and keeps nothing (so its cap is never below 0)
  const cap = (c) => Math.max(0, gib(c) - reserve - LTX_STORAGE_OVERHEAD_GIB - (c === last ? LTX_STORAGE_VAES_GIB : 0) - work);
  for (const c of stores) {
    const take = c === last ? left : Math.min(cap(c), left);
    shares.push({ card: c, device: device(c), ditGib: take, vaes: c === last, display: false, wild: c === last });
    left -= take;
  }
  const end = shares[shares.length - 1];
  if (end.ditGib > cap(last) + 1e-9) {
    const holds = stores.map((c) => `idx ${c.index} ${cap(c).toFixed(1)}`).join(", ");
    const least = residentGb + end.ditGib - cap(last);
    const way = least <= most
      ? `a --wan-resident-gb of at least ${least.toFixed(1)} (and at most ${most.toFixed(1)}) keeps enough of the DiT on the compute card`
      : "no resident share fits this set: lease another card";
    throw placementError(`the ${ditGib} GiB DiT does not fit the storage cards with --wan-resident-gb ${residentGb}: they hold ${holds} GiB of it (each card less ${reserve} GiB of --reserve-vram and ${LTX_STORAGE_OVERHEAD_GIB} GiB of context, the last less ${LTX_STORAGE_VAES_GIB} GiB for the two VAEs${stored ? `, each less ${work.toFixed(1)} GiB to run its own blocks` : ""})${pair.display ? ` and the display card ${pair.displayGb}` : ""}, which leaves ${end.ditGib.toFixed(1)} GiB for the last one: ${way}`);
  }
  const quota = (s) => `${s.device},${s.wild ? "*" : `${Number(s.ditGib.toFixed(2))}gb`}`;
  // the compute card's share is always spelled (0gb too, as on a pair); a storage card with no share is left out, and the wildcard comes last
  const ditAllocation = shares.filter((s) => s.card === pair.compute || s.wild || s.ditGib > 0).map(quota).join(";");
  return { ditAllocation, teAllocation: LTX25_TE_ALLOCATION_DEFAULT, vaeDevice: device(last), shares };
}

/**
 * ltxKeepResidentPlan: checks whether the non-display cards of a 3+ card LTX-2.5 placement can keep the
 * 14.3 GiB Gemma text encoder co-resident beside the 20.1 GiB DiT, VAEs, sampling headroom and decode
 * buffer (so consecutive clips reuse both weights with zero OffloadFreeAfterEncode / OffloadFreeForDecode
 * churn, bounded by COMFY_IDLE_FREE_SEC=300). Returns { ok: true, teAllocation } or { ok: false, why }.
 */
export function ltxKeepResidentPlan(pair, residentGb, placed, flags, decode, { stored = false } = {}) {
  const nonDisplay = placed ? placed.shares.filter((s) => !s.display) : [];
  if (nonDisplay.length < 3) {
    return { ok: false, why: `keeping the ${LTX_TE_GIB} GiB text encoder co-resident beside the ${LTX_DIT_GIB} GiB DiT requires at least 3 non-display cards (have ${nonDisplay.length || 2})` };
  }
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const { tokens } = ltxGeometry(flags);
  const beyond = ltxBeyondShareGib(tokens) + WAN_COMPUTE_CONTEXT_GIB;
  const work = stored ? ltxStoredWorkGib(tokens) + (pair.display ? LTX_DONOR_BLOCK_GIB : 0) : 0;
  const decodeHold = decode && decode.mode === "stock" ? Number(decode.stockGib || 0) : Number(decode && decode.framesGib || 0);
  const decodeWorkers = new Set(decode && decode.mode === "cards" && Array.isArray(decode.decodeDevices) ? decode.decodeDevices : []);
  const DECODE_TILE_HEADROOM_GIB = 1.5;
  const rooms = nonDisplay.map((s) => {
    const total = s.card.totalMiB / 1024;
    const tileExtra = decode && decode.mode === "cards" && (s.vaes || decodeWorkers.has(s.device)) ? DECODE_TILE_HEADROOM_GIB : 0;
    let used;
    if (s.card === pair.compute) {
      used = residentGb + beyond + (decode && decode.mode === "cards" ? decodeHold : 0) + tileExtra;
    } else {
      used = s.ditGib + reserve + LTX_STORAGE_OVERHEAD_GIB + (s.vaes ? LTX_STORAGE_VAES_GIB + (decode && decode.mode === "stock" ? decodeHold : 0) : 0) + (s.ditGib > 0 ? work : 0) + tileExtra;
    }
    return { s, room: Math.max(0, total - used) };
  });
  // Filter unusable <0.5 GiB slivers BEFORE summing totalRoom so dropped slivers cannot overflow the last card.
  const active = rooms.filter((r) => r.room >= 0.5);
  const totalRoom = active.reduce((acc, r) => acc + r.room, 0);
  if (active.length === 0 || totalRoom + 1e-9 < LTX_TE_GIB) {
    const detail = rooms.map((r) => `${r.s.device} ${r.room.toFixed(1)}`).join(", ");
    return { ok: false, why: `cards have ${totalRoom.toFixed(1)} GiB usable headroom (${detail} GiB) beside the DiT, VAEs, decode workers and activations, under the ${LTX_TE_GIB} GiB text encoder` };
  }
  // Allocate TE across non-display cards with >=0.5 GiB room; last card takes the wildcard '*' (never CPU).
  let left = LTX_TE_GIB;
  const parts = [];
  for (let i = 0; i < active.length; i++) {
    const r = active[i];
    if (i === active.length - 1) {
      parts.push(`${r.s.device},*`);
      break;
    }
    const share = Math.min(r.room, left);
    const rounded = Math.max(0.5, Math.floor(share * 10) / 10);
    if (rounded < left) {
      parts.push(`${r.s.device},${rounded.toFixed(1)}gb`);
      left -= rounded;
    } else {
      parts.push(`${r.s.device},*`);
      break;
    }
  }
  return { ok: true, teAllocation: parts.join(";") };
}

/**
 * ltxStoredShare: the placement of a pass in which every card runs the blocks it stores (--ltx-compute stored), { ok: true, residentGb, placed, moved } or
 * { ok: false, why } when no share leaves every card room for its own blocks at this clip. A share the caller names is tried as named. With none named the
 * compute card's share starts at the default (or at what the clip leaves that card, when that is less) and rises in half-GiB steps to the most the card can
 * keep, until the storage cards hold the rest with their working room: on a pair the storage card also holds both VAEs, so the compute card keeps a little
 * more than the default. `moved` says the share is not the default.
 */
export function ltxStoredShare(pair, flags, links = new Map(), { ditGib = LTX_DIT_GIB } = {}) {
  const most = ltxMostResidentGib(pair.compute.totalMiB / 1024, flags);
  const top = Math.max(0, Math.floor(most * 2) / 2);
  const named = "wan-resident-gb" in flags;
  const tries = [];
  if (named) tries.push(wanResidentGb(flags, LTX25_RESIDENT_GB_DEFAULT));
  else for (let r = Math.min(LTX25_RESIDENT_GB_DEFAULT, top); r <= top; r += 0.5) tries.push(r);
  let why = "";
  for (const residentGb of tries) {
    try {
      return { ok: true, residentGb, placed: ltxPlacement(pair, residentGb, flags, links, { stored: true, ditGib }), moved: !named && residentGb !== LTX25_RESIDENT_GB_DEFAULT };
    } catch (err) {
      if (!String(err && err.message).startsWith("WAN-PLACEMENT: ")) throw err;
      why = why || String(err.message).slice("WAN-PLACEMENT: ".length);
    }
  }
  return { ok: false, why };
}

// ---- WAN-Animate-2 (comfy-animate.mjs --placement multicard) --------------------------------------------

/** The animate runner's own flags for the placement (the Wan and LTX ones are --wan-placement, --wan-resident-gb and --wan-cards). */
export const ANIMATE_OWN_FLAGS = Object.freeze(["placement", "resident-gb", "cards", "display-gb"]);

/** animatePlacementMode parses --placement of comfy-animate.mjs: absent is the single-card path, today's, byte for byte; anything else than single|multicard is refused. */
export function animatePlacementMode(flags) {
  if (!("placement" in flags)) return WAN_PLACEMENT_DEFAULT;
  const raw = flags.placement;
  if (!WAN_PLACEMENTS.includes(raw)) {
    throw new Error(`--placement must be ${WAN_PLACEMENTS.join("|")}, got ${JSON.stringify(raw)}`);
  }
  return raw;
}

/** animateResidentGb parses --resident-gb of comfy-animate.mjs: GiB of the DiT kept on the compute card (default ANIMATE_RESIDENT_GB_DEFAULT; 0 to 64; 0 puts all of it on the storage card, which the fit check refuses on two 16 GB cards). */
export function animateResidentGb(flags) {
  if (!("resident-gb" in flags)) return ANIMATE_RESIDENT_GB_DEFAULT;
  const raw = flags["resident-gb"];
  const n = Number(raw);
  if (raw === undefined || raw === "" || !Number.isFinite(n) || n < 0 || n > 64) {
    throw new Error(`--resident-gb must be a number of GiB from 0 to 64, got ${JSON.stringify(raw)}`);
  }
  return n;
}

/**
 * The stage sizes of the animate placement (internal/hostneed declares against the same figures: a comment there points here). The file sizes are the bytes of the files the recipe
 * binds, rounded up to one decimal; the rest are CHOSEN and not measured, because no animate run was ever made on two cards:
 *   ANIMATE_DIT_GIB            the distilled int8 convrot DiT, 16,653,175,528 bytes = 15.51 GiB;
 *   ANIMATE_TE_GIB             the umt5 text encoder (fp8 scaled), 6,735,906,897 bytes = 6.27 GiB: on the storage card for the encode, gone before the DiT lands;
 *   ANIMATE_CLIP_VISION_GIB    clip_vision_h, 1,264,219,396 bytes = 1.18 GiB: on the storage card, and it stays there (no node frees it);
 *   ANIMATE_VAE_GIB            the Wan 2.1 VAE, 253,815,318 bytes = 0.24 GiB, on the storage card;
 *   ANIMATE_ACTIVATIONS_GIB_PER_1000_TOKENS   what the compute card holds beyond the resident share per thousand sampler tokens. The Wan 2.2 two-card benchmark (the same 14B
 *                              DiT class) reserved 5.50 GiB at 32,400 tokens (0.17 per thousand) and the film clip 12.2 GiB at 75,600 (0.16); 0.20 is that, rounded up. The Wan
 *                              planner's own 0.31 is an envelope fitted to the small clips of that benchmark and would refuse the default clip on a 15 GiB card for a margin the
 *                              large clips never showed. The animate DiT also reads a pose-conditioned latent beside the clip, which adds no tokens, and a reference frame, which
 *                              adds one latent frame (animateGeometry counts it);
 * the compute card keeps WAN_COMPUTE_CONTEXT_GIB (0.5) free beyond that and the storage card holds WAN_STORAGE_OVERHEAD_GIB (0.8: the CUDA context and the allocator's slack,
 * measured on the Wan benchmark pair) beside its stage. The storage card's stages are, in time order: the ENCODE (umt5 + clip_vision + VAE + overhead = 8.6 GiB), the
 * SAMPLING (the donor blocks + clip_vision + VAE + overhead, the encoder gone) and the DECODE (the DiT freed by OffloadFreeForDecode); only the sampling one can fail a
 * share, so that is the one checked.
 */
export const ANIMATE_DIT_GIB = 15.6;
export const ANIMATE_TE_GIB = 6.3;
export const ANIMATE_CLIP_VISION_GIB = 1.2;
export const ANIMATE_VAE_GIB = 0.3;
export const ANIMATE_ACTIVATIONS_GIB_PER_1000_TOKENS = 0.2;

/**
 * animateGeometry: the sampler's tokens for a clip from the flags the builder reads (defaults 482x854, 81 frames): the latent is 1/8 per side, the patches 2x2 and a latent frame
 * holds 4 frames, plus the one latent frame of the reference image, so the default clip is 31 x 54 x (21 + 1) = 36,828 tokens.
 */
export function animateGeometry(flags) {
  const w = Number(flags.width) || ANIMATE_DEFAULT_WIDTH, h = Number(flags.height) || ANIMATE_DEFAULT_HEIGHT, f = Number(flags.frames) || ANIMATE_DEFAULT_FRAMES;
  return { w, h, f, tokens: Math.ceil(w / 16) * Math.ceil(h / 16) * (Math.floor((f - 1) / 4) + 2) };
}

/** animateActivationsGib: the sampler's activations on the compute card at this many tokens (ANIMATE_ACTIVATIONS_GIB_PER_1000_TOKENS, never under ACTIVATIONS_FLOOR_GIB). */
export function animateActivationsGib(tokens) {
  return Math.max(ACTIVATIONS_FLOOR_GIB, (tokens / 1000) * ANIMATE_ACTIVATIONS_GIB_PER_1000_TOKENS);
}

/**
 * refuseUnmeasuredAnimate: the DiT the placement sizes is the int8 convrot one (15.5 GiB) loaded as a .safetensors file through the DisTorch2 loader, so a GGUF file (another loader) and
 * a bf16 or fp16 file (about 33 GiB, which the two cards do not hold) are refused by name before anything starts.
 */
function refuseUnmeasuredAnimate(flags) {
  const name = typeof flags.unet === "string" ? flags.unet.trim() : "";
  if (name && !/\.safetensors$/i.test(name)) {
    throw new Error(`--placement multicard places the WAN-Animate-2 DiT as a .safetensors file through the DisTorch2 loader; --unet ${JSON.stringify(name)} is not one: use --placement single for it`);
  }
  if (/bf16|fp16/i.test(name)) {
    throw new Error(`--placement multicard places the int8 WAN-Animate-2 DiT (15.5 GiB); --unet ${JSON.stringify(name)} is a bf16 or fp16 one (about 33 GiB), which does not fit two 16 GiB cards: use --placement single for it`);
  }
}

/**
 * checkAnimateResident: the animate DiT's resident share against the two cards (checkResident's counterpart). The ARITHMETIC, for two 14.996 GiB cards, the default 5 GiB share and the default
 * clip (482x854x81 = 36,828 tokens, animateGeometry), with the runner's default --reserve-vram of 1 GiB:
 *   compute card  = share + activations + context = 5 + 7.4 (0.20 GiB x 36.828) + 0.5 = 12.9 GiB, against the card's 14.996: 2.1 GiB to spare; the largest share is 14.996 - 7.4 - 0.5 = 7.1;
 *   storage card  = donor blocks + clip_vision + VAE + overhead = (15.6 - 5) + 1.2 + 0.3 + 0.8 = 12.9 GiB, against the card less the reserve, 14.996 - 1 = 14.0: 1.1 GiB to spare; the least
 *                   share is 15.6 + 1.2 + 0.3 + 0.8 - 14.0 = 3.9.
 * So 3.9 to 7.1 GiB fits a pair of 14.996 GiB cards at the default clip and 5 sits inside it. A share outside it is refused with the figures, and a clip whose window is empty (the activations
 * of a bigger clip push the largest share under the least) is refused as "no resident share fits". The compute card is judged by its own size, the storage card by its size less --reserve-vram,
 * which is ComfyUI's model-load margin and not an activation ceiling (the rule checkResident states). The encode stage (8.6 GiB on the storage card) is below the sampling stage for every
 * share that passes, so it is not a check of its own.
 */
function checkAnimateResident(residentGb, pair, flags) {
  const reserveRaw = Number(flags["reserve-vram"]);
  const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
  const computeGib = pair.compute.totalMiB / 1024, storageGib = pair.storage.totalMiB / 1024;
  const { w, h, f, tokens } = animateGeometry(flags);
  const activations = animateActivationsGib(tokens);
  const most = computeGib - activations - WAN_COMPUTE_CONTEXT_GIB;
  const fixed = ANIMATE_CLIP_VISION_GIB + ANIMATE_VAE_GIB + WAN_STORAGE_OVERHEAD_GIB;
  const usable = storageGib - reserve;
  const least = ANIMATE_DIT_GIB + fixed - usable;
  const both = `a --resident-gb of at least ${Math.max(0, least).toFixed(1)} and at most ${Math.max(0, most).toFixed(1)}`;
  if (residentGb > most) {
    const way = least <= most ? both + " fits both cards at this clip" : "no resident share fits both cards at this clip: lease two larger cards or ask for a smaller clip";
    throw placementError(`--resident-gb ${residentGb} leaves the compute card (idx ${pair.compute.index}, ${computeGib.toFixed(1)} GiB) ${(computeGib - residentGb).toFixed(1)} GiB for the sampler's activations at ${w}x${h}x${f} (${tokens} tokens, about ${activations.toFixed(1)} GiB) and ${WAN_COMPUTE_CONTEXT_GIB} GiB for the CUDA context: at most ${Math.max(0, most).toFixed(1)} GiB of the DiT can stay resident there; ${way} (the default is ${ANIMATE_RESIDENT_GB_DEFAULT})`);
  }
  const donor = ANIMATE_DIT_GIB - residentGb;
  const stored = donor + fixed;
  if (stored > usable) {
    const way = least <= most ? both + " keeps enough of the DiT on the compute card" : "no resident share fits both cards at this clip: lease two larger cards or ask for a smaller clip";
    throw placementError(`--resident-gb ${residentGb} leaves the storage card (idx ${pair.storage.index}, ${storageGib.toFixed(1)} GiB) ${donor.toFixed(1)} GiB of donor blocks + ${ANIMATE_CLIP_VISION_GIB} GiB of clip vision + ${ANIMATE_VAE_GIB} GiB of VAE + ${WAN_STORAGE_OVERHEAD_GIB} GiB for the context = ${stored.toFixed(1)} GiB against ${usable.toFixed(1)} GiB usable (the card less ${reserve} GiB of --reserve-vram): ${way}`);
  }
}

/**
 * geometryNote: what the planner says about a clip bigger than the film's (720x1280x81), "" at the film's size and under. Nothing above that size was
 * measured: wanActivationsGib holds the film's 12.2 GiB there while the sampler's activations are expected to grow with the tokens, so the resident-share
 * check passes a bigger clip on a figure that is soft, and the run could run out of memory on the compute card with both cards held. The planner does not
 * refuse what it cannot size (the documented intent is that a bigger clip may run); it says so before the check, with what a proportional extrapolation
 * gives, and leaves the share and the wait to the caller.
 */
export function geometryNote(flags, attention = "default") {
  const { w, h, f, tokens } = wanGeometry(flags);
  if (tokens <= WAN_FILM_TOKENS) return "";
  const film = attention === "sage" ? WAN_FILM_ACTIVATIONS_SAGE_GIB : WAN_FILM_ACTIVATIONS_GIB;
  const proportional = (film * tokens) / WAN_FILM_TOKENS;
  const sageWord = attention === "sage" ? " (sage attention, --use-sage-attention in COMFY_EXTRA_ARGS)" : "";
  return `WAN-GEOMETRY-NOTE: ${w}x${h}x${f} (${tokens} tokens) is bigger than the measured film clip (720x1280x81, ${WAN_FILM_TOKENS} tokens): nothing above it was measured, so the planner holds the sampler's activations at the film's ${film} GiB${sageWord}, and in proportion to its tokens they would be about ${proportional.toFixed(1)} GiB; the resident-share check is only as good as that figure. Lower --wan-resident-gb (or use a smaller clip) if the compute card runs short, and pass --wait-sec (the ${MULTICARD_WAIT_SEC} s default is the film's)`;
}

/** confirmWithLease: --wan-cards (or the image runners' --cards) may name the two cards when no lease does; when a lease holds cards it can only confirm them. */
export function confirmWithLease(pair, held, cardsFlag = "wan-cards") {
  if (!held || held.length === 0) return;
  const outside = [pair.storage, pair.compute, ...(pair.rest || [])].filter((c) => !held.some((id) => matchCard(id, [c]) === c));
  if (outside.length) {
    throw placementError(`--${cardsFlag} names idx ${outside.map((c) => c.index).join(", ")}, which the GPU lease does not hold (it holds ${held.join(", ")}): the lease is the authority on which cards this run may touch, so --${cardsFlag} can only confirm them`);
  }
}

/**
 * portNote: a multicard instance with no --api and no COMFY_API listens on the port multicardPort works out for its card pair; only when that
 * cannot be worked out does it fall back to where its instance key falls back to (COMFY_PORT_BASE + index, the port the per-card instances use too). A ComfyUI already holding it stops the run, closed (COMFY-PORT-TAKEN / COMFY-PROFILE-MISMATCH),
 * so the caller is told which port it got and how to pick its own. "" when the caller gave one.
 */
export function portNote(flags, env, api, label = "wan-placement") {
  if ((flags && flags.api) || (env && env.COMFY_API)) return "";
  return `${label}: no --api or COMFY_API was given, so the multicard instance falls back to ${api}; a ComfyUI already holding that port stops the run (COMFY-PORT-TAKEN or COMFY-PROFILE-MISMATCH): give it its own port with --api http://127.0.0.1:<port>`;
}

/**
 * planMulticard is the one call the runner makes before anything starts: null for the single-card path (the default, which
 * reads no card table and touches nothing), otherwise the whole plan of the card-only placement. It refuses, with the reason,
 * every request it cannot honour: the placement's own flags spelled with '=', a graph that is not the Wan 2.2 one, --fast or a
 * unnamed expert, no cards named, not two cards, a card the lease does not hold, a display card or one whose display
 * state is unknown, a resident share the compute card cannot hold, a missing pack. `cards` reads the driver's card table
 * (injectable); `isWanGraph` says whether this invocation builds the Wan 2.2 graph; `isLtxGraph` whether it builds the LTX-2.5 one (--model ltx25: the same
 * placement with the compute card first, its own sizes and no experts, --fast or GGUF to refuse); `leaseDevicesFn` names the cards the lease holds.
 */
export function planMulticard({ flags, env = process.env, comfyDir, isWanGraph, isLtxGraph = false, isAnimateGraph = false, spawnSync: smiRun, cards = () => queryCardsRanked(smiRun), links = () => queryLinkWidths(smiRun), cardUse, launchFn = multicardLaunch, leaseDevicesFn = leaseDevices, say = () => {} }) {
  // WAN-Animate-2 (comfy-animate.mjs) has its own flags (--placement, --resident-gb, --cards) and its own plan below; the Wan and LTX flags are not read for it.
  if (isAnimateGraph) return planAnimateMulticard({ flags, env, comfyDir, cards, links, launchFn, leaseDevicesFn, say });
  refuseEqualsSpelling(flags);
  const mode = wanPlacementMode(flags);
  if (mode !== "multicard" && mode !== "auto") return null;
  const auto = mode === "auto";
  const ltx = !isWanGraph && isLtxGraph;
  if (!isWanGraph && !ltx) {
    if (auto) return null; // auto falls back gracefully to single-card for non-Wan/LTX graphs
    throw new Error(`--wan-placement multicard places the Wan 2.2 graph and the LTX-2.5 one (--model ltx25); this invocation builds ${flags.graph ? "a --graph file" : `--model ${flags.model}`}, which it does not touch`);
  }
  if (!auto) {
    if (ltx) refuseUnmeasuredLtx(flags); else refuseUnmeasuredWan(flags);
  } else if (ltx) {
    const name = typeof flags.transformer === "string" ? flags.transformer.trim() : "";
    if (name && !/\.safetensors$/i.test(name)) {
      throw new Error(`--wan-placement auto places the LTX-2.5 DiT as a .safetensors file through the DisTorch2 loader; --transformer ${JSON.stringify(name)} is not one`);
    }
    if ("pool-vvram-gb" in flags) {
      throw new Error("--wan-placement auto and --pool-vvram-gb are two placements of the same DiT: pass one of them");
    }
  }
  // A malformed --wan-resident-gb is refused here, before the card table is read; the LTX-2.5 share is then settled per clip below (ltxResidentGb).
  let residentGb = ltx ? wanResidentGb(flags, LTX25_RESIDENT_GB_DEFAULT) : wanResidentGb(flags);
  const displayGb = wanDisplayGb(flags);
  if (!ltx && !auto && displayGb > 0) {
    throw new Error("--wan-display-gb names the share of the LTX-2.5 DiT a display card may store (--model ltx25); the Wan placement never uses a display card: drop the flag");
  }
  const { tokens, source } = wanCardTokens({ flags, env, leaseDevicesFn });
  if (auto && tokens.length < 2) return null; // dynamic auto gracefully runs single-card when <2 cards are leased
  const table = cards();
  if (ltx) {
    const ditGib = auto ? ltxDitGib(flags) : LTX_DIT_GIB;
    const widths = tokens.length > 2 || displayGb > 0 || pairNeedsLinkTieBreak(tokens, table) ? links() : new Map();
    const pair = auto
      ? resolveDynamicCards({ tokens, source, cards: table, cardsFlag: "wan-cards", compute: computeOverride(env), displayGb, links: widths })
      : resolveLtxCards({ tokens, source, cards: table, compute: computeOverride(env), displayGb, links: widths });
    if (!pair) return null;
    if (source === "--wan-cards") confirmWithLease(pair, leaseDevicesFn(env));
    // The share is the caller's when named; unnamed it is the default, lowered to what this clip leaves the compute card (ltxResidentGb), which is said once.
    refuseLtxClip(pair, flags);
    const clip = ltxGeometry(flags);
    const attention = ltxAttention(flags, clip.tokens);
    if (attention === LTX25_ATTENTION_SPARSE && !("ltx-attention" in flags)) {
      say(`LTX-ATTENTION-NOTE: no --ltx-attention was named and ${clip.w}x${clip.h}x${clip.f} is ${clip.tokens} tokens, so the long sequences run ComfyUI's block-sparse attention (an approximation that needs no training; from ${LTX_SPARSE_DEFAULT_TOKENS} tokens); --ltx-attention ${LTX25_ATTENTION_KITCHEN} keeps every attention exact`);
    }
    // Every block on the card that stores it is the default whenever each card has room to run its own blocks at this clip. A clip that leaves none (a long
    // 1080p one takes the whole compute card for the sampler) runs on one compute card, as the placement always did, and that is said once; named, it is refused.
    let compute = ltxCompute(flags);
    let computeNote = "";
    const stored = compute === LTX_COMPUTE_STORED ? ltxStoredShare(pair, flags, widths, { ditGib }) : null;
    if (stored && !stored.ok) {
      const room = `at ${clip.w}x${clip.h}x${clip.f} (${clip.tokens} tokens) a card needs about ${ltxStoredWorkGib(clip.tokens).toFixed(1)} GiB beside its share of the DiT to run its own blocks`;
      if ("ltx-compute" in flags) throw placementError(`--ltx-compute ${LTX_COMPUTE_STORED} runs every block of the DiT on the card that stores it, and ${room}, which these cards do not have: ${stored.why}. Leave the flag out (one card then computes and the others store) or lease more cards`);
      compute = LTX_COMPUTE_ONE;
      // said once the one-card placement below stands: a refusal both placements share (a display share the card has no room for) is then not preceded by this
      computeNote = `LTX-COMPUTE-NOTE: ${room}, which these cards do not have, so one card computes and the others store (--ltx-compute ${LTX_COMPUTE_ONE}): every stored block's weights cross to the compute card at every sampler step`;
    }
    const set = (pair.rest || []).length > 0 || ditGib !== LTX_DIT_GIB;
    let placed = null;
    if (stored && stored.ok) {
      residentGb = stored.residentGb;
      placed = stored.placed;
      if (stored.moved) say(`LTX-RESIDENT-NOTE: no --wan-resident-gb was named and at ${clip.w}x${clip.h}x${clip.f} (${clip.tokens} tokens) the compute card keeps ${residentGb} GiB of the DiT, not the default ${LTX25_RESIDENT_GB_DEFAULT}: it holds about ${ltxBeyondShareGib(clip.tokens).toFixed(1)} GiB beyond its share, and every storage card keeps ${ltxStoredWorkGib(clip.tokens).toFixed(1)} GiB free to run its own blocks`);
    } else {
      const share = ltxResidentGb(flags, pair.compute.totalMiB / 1024);
      residentGb = share.residentGb;
      if (auto && !("wan-resident-gb" in flags)) {
        // Under auto placement, if the model (e.g. 39.1 GiB bf16) needs more than the int8 default share on the compute card to fit the storage cards,
        // automatically raise residentGb up to the compute card's safe ceiling instead of refusing on the int8 default.
        const most = ltxMostResidentGib(pair.compute.totalMiB / 1024, flags);
        const ordered = pairCards(pair, CARD_ORDER_COMPUTE_FIRST);
        const stores = ordered.slice(1).filter((c) => c !== pair.display);
        const reserveRaw = Number(flags["reserve-vram"]);
        const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
        const storageCap = stores.reduce((sum, c, idx) => sum + Math.max(0, c.totalMiB / 1024 - reserve - LTX_STORAGE_OVERHEAD_GIB - (idx === stores.length - 1 ? LTX_STORAGE_VAES_GIB : 0)), 0) + (pair.display ? pair.displayGb : 0);
        const needed = Math.ceil(Math.max(0, ditGib - storageCap) * 10) / 10;
        if (needed > residentGb && needed <= most) {
          residentGb = needed;
          say(`LTX-RESIDENT-NOTE: auto placement raised the compute card share to ${residentGb} GiB (from default ${LTX25_RESIDENT_GB_DEFAULT} GiB) so the ${ditGib} GiB DiT fits across ${ordered.length} cards`);
        } else if (share.lowered) {
          say(`LTX-RESIDENT-NOTE: no --wan-resident-gb was named and ${clip.w}x${clip.h}x${clip.f} (${clip.tokens} tokens) leaves the compute card room for ${residentGb} GiB of the DiT, not the default ${LTX25_RESIDENT_GB_DEFAULT}: the sampler's activations, the latent upsampler and the context take about ${ltxBeyondShareGib(clip.tokens).toFixed(1)} GiB there; the storage cards hold the rest`);
        }
      } else if (share.lowered) {
        say(`LTX-RESIDENT-NOTE: no --wan-resident-gb was named and ${clip.w}x${clip.h}x${clip.f} (${clip.tokens} tokens) leaves the compute card room for ${residentGb} GiB of the DiT, not the default ${LTX25_RESIDENT_GB_DEFAULT}: the sampler's activations, the latent upsampler and the context take about ${ltxBeyondShareGib(clip.tokens).toFixed(1)} GiB there; the storage cards hold the rest`);
      }
    }
    const unsized = ltxGeometryNote(flags);
    if (unsized) say(unsized);
    if (!placed) {
      placed = set ? ltxPlacement(pair, residentGb, flags, widths, { ditGib }) : null;
      if (!set) checkLtxResident(residentGb, pair, flags);
    }
    if (computeNote) say(computeNote);
    const decode = ltxDecode(flags, pair, { vaeDevice: placed ? placed.vaeDevice : LTX25_STORAGE_DEVICE });
    let keepResident = false;
    let keepResidentTe = "";
    if (flags["ltx-keep-resident"]) {
      const kr = ltxKeepResidentPlan(pair, residentGb, placed, flags, decode, { stored: compute === LTX_COMPUTE_STORED });
      if (!kr.ok) {
        throw placementError(`--ltx-keep-resident cannot keep the text encoder and DiT co-resident for this clip: ${kr.why}. Drop --ltx-keep-resident to release between stages`);
      }
      keepResident = true;
      keepResidentTe = kr.teAllocation;
    }
    say("LTX-PLACEMENT-NOTE: two LTX-2.5 clips were measured, on three 16 GiB cards: 1280x704x121 with the default " + LTX25_RESIDENT_GB_DEFAULT + " GiB share peaked at 11.06 GiB on the compute card (14.34 GiB with a 12 GiB share), and 1920x1088x481 with no share peaked at 15.31 GiB; a size between them is interpolated and a larger one unmeasured. With this build's defaults the first took 88 to 101 s of ComfyUI time and the second 495 s, and the " + MULTICARD_WAIT_SEC + " s default wait is the Wan film's (pass --wait-sec to change it)");
    const launch = launchFn(pair, { comfyDir, packDirsFn: (d) => packDirs(d, undefined, [PACK_MULTIGPU]), order: CARD_ORDER_COMPUTE_FIRST });
    // what the graph takes beyond the pair's defaults: the shares of a larger set, and the frames' card when the clip is decoded tile by tile (ltxDecode)
    // a display card stores blocks and never computes: under stored compute the router runs its blocks on the card the pass is on
    const screen = compute === LTX_COMPUTE_STORED && placed ? placed.shares.find((s) => s.display && s.ditGib > 0) : null;
    const graphOpts = {
      ...(placed ? { ditAllocation: placed.ditAllocation, teAllocation: keepResident ? keepResidentTe : placed.teAllocation, vaeDevice: placed.vaeDevice } : {}),
      ...(keepResident ? { keepResident: true } : {}),
      ...(decode.mode === "cards" ? { decodeFramesDevice: decode.framesDevice, ...(decode.decodeDevices.length ? { decodeDevices: decode.decodeDevices.join(",") } : {}) } : {}),
      ...(attention !== LTX25_ATTENTION_PYTORCH ? { attention } : {}),
      ...(compute === LTX_COMPUTE_STORED ? { computeOnCards: true, ...(screen ? { computeSkip: screen.device } : {}) } : {}),
    };
    const kernelClause = `; attention ${attention === LTX25_ATTENTION_SPARSE ? "block-sparse on long sequences, int8 (comfy kitchen) elsewhere" : attention === LTX25_ATTENTION_KITCHEN ? "int8 (comfy kitchen)" : "pytorch"}; ${compute === LTX_COMPUTE_STORED ? `every block runs on the card that stores it${screen ? ` (the display card's on the card the pass is on)` : ""}` : "one card computes, the stored blocks cross to it at every step"}`;
    // roomNote / roomNoteAsync: the room check, run by the runner inside the lease once ComfyUI is up (ltxRoomNote), on what the cards have in use then
    const roomPeaks = ltxRoomPeaks(pair, residentGb, flags, placed, { stored: compute === LTX_COMPUTE_STORED });
    const hasCustomCardUse = smiRun !== undefined || cardUse !== undefined;
    const resolveCardUse = cardUse ?? (() => queryCardUse(smiRun));
    const roomNote = () => ltxRoomNote(roomPeaks, resolveCardUse());
    const roomNoteAsync = async () => ltxRoomNote(roomPeaks, hasCustomCardUse ? resolveCardUse() : await queryCardUseAsync());
    const plan = { pair, launch, residentGb, family: "ltx25", env: multicardEnv(env, launch, table), batchClips: ltxBatchClips(flags, pair, decode), ...(Object.keys(graphOpts).length ? { ltx: graphOpts } : {}), roomNote, roomNoteAsync };
    const line = (role, dev, c) => `${role} ${dev} = idx ${c.index} ${c.name} (${(c.totalMiB / 1024).toFixed(1)} GiB, ${c.uuid.slice(0, 12)})`;
    const decodeClause = decode.mode === "cards"
      ? `; decode ${decode.decodeDevices.length ? `the ${decode.temporalTiles} temporal tiles on ${decode.decodeDevices.length + 1} cards at once (the VAE's and ${decode.decodeDevices.join(", ")})` : "one temporal tile at a time"}, the ${decode.framesGib.toFixed(1)} GiB of frames kept on ${decode.framesDevice}${decode.stockGib > LTX_STOCK_DECODE_MAX_GIB ? ` (the stock tiled decode would build ${decode.stockGib.toFixed(1)} GiB beside the VAE)` : ""}`
      : "";
    if (placed) {
      const share = (s) => `${s.display ? "display card, storage" : s.card === pair.compute ? "compute" : "storage"} ${s.device} = idx ${s.card.index} ${s.card.name} (${(s.card.totalMiB / 1024).toFixed(1)} GiB, ${s.card.uuid.slice(0, 12)}${widths.get(s.card.uuid.toLowerCase()) ? `, ${widths.get(s.card.uuid.toLowerCase())} PCIe lanes` : ""}): ${s.ditGib.toFixed(1)} GiB of the DiT${s.vaes ? " and both VAEs" : ""}`;
      say(`ltx25-placement: multicard on ${source}, ${placed.shares.length} cards: ${placed.shares.map(share).join("; ")}; DiT split ${placed.ditAllocation}; text encoder split ${keepResident ? keepResidentTe : placed.teAllocation}, ${keepResident ? "kept resident on the cards (warm residency)" : "released from the cards after the prompt is encoded"}${decodeClause}${kernelClause}; ${computeChosen(pair)}`);
      return plan;
    }
    say(`ltx25-placement: multicard on ${source}: ${line("compute", LTX25_COMPUTE_DEVICE, pair.compute)}; ${line("storage", LTX25_STORAGE_DEVICE, pair.storage)}; ${residentGb} GiB of the DiT resident on the compute card; text encoder split ${LTX25_TE_ALLOCATION_DEFAULT}, released from the cards after the prompt is encoded${decodeClause}${kernelClause}; ${computeChosen(pair)}`);
    return plan;
  }
  const widths = tokens.length > 2 || displayGb > 0 || pairNeedsLinkTieBreak(tokens, table) ? links() : new Map();
  const pair = auto
    ? resolveDynamicCards({ tokens, source, cards: table, cardsFlag: "wan-cards", compute: computeOverride(env), displayGb, links: widths })
    : resolveWanCards({ tokens, source, cards: table, compute: computeOverride(env), links: widths });
  if (!pair) return null;
  if (source === "--wan-cards") confirmWithLease(pair, leaseDevicesFn(env));
  const attention = wanAttentionMode(env);
  const unsized = geometryNote(flags, attention);
  if (unsized) say(unsized);
  checkResident(residentGb, pair, flags, attention);
  // `sage` rides the launch so ensureComfy records which attention this call was sized for, and a kept ComfyUI that runs sage under a call sized for the default is not reused
  // a GGUF expert is loaded by ComfyUI-GGUF, so that pack joins the whitelist (and a kept instance without it is not reused: gguf rides the launch)
  const gguf = wanIsGguf(flags);
  const launchOpts = gguf ? { comfyDir, packDirsFn: (d) => packDirs(d, undefined, [...REQUIRED_PACKS, PACK_GGUF]) } : { comfyDir };
  const launch = { ...launchFn(pair, launchOpts), sage: attention === "sage", ...(gguf ? { gguf: true } : {}) };
  let ditAllocation = "";
  const orderedWan = pairCards(pair, CARD_ORDER_STORAGE_FIRST);
  if (auto && orderedWan.length > 2) {
    const devOf = (c) => `cuda:${orderedWan.indexOf(c)}`;
    const reserveRaw = Number(flags["reserve-vram"]);
    const reserve = Number.isFinite(reserveRaw) && reserveRaw > 0 ? reserveRaw : DEFAULT_RESERVE_GIB;
    const expertGiB = 14.5;
    let left = Math.max(0, expertGiB - residentGb);
    const parts = [`${devOf(pair.compute)},${Number(residentGb.toFixed(2))}gb`];
    const nonDispStores = orderedWan.filter((c) => c !== pair.compute && c !== pair.display);
    if (pair.display && pair.displayGb > 0 && left > 0) {
      const total = pair.display.totalMiB / 1024;
      const used = Math.max(0, (pair.display.totalMiB - pair.display.freeMiB) / 1024);
      const cap = Math.max(0, LTX_DISPLAY_CAP_FRACTION * total - used - WAN_STORAGE_OVERHEAD_GIB);
      const take = Math.min(pair.displayGb, cap, left);
      if (take >= 0.5) {
        parts.push(`${devOf(pair.display)},${Number(take.toFixed(2))}gb`);
        left -= take;
      }
    }
    for (let i = 0; i < nonDispStores.length; i++) {
      const sc = nonDispStores[i];
      if (i === nonDispStores.length - 1) {
        parts.push(`${devOf(sc)},*`);
        break;
      }
      const cap = Math.max(0, sc.totalMiB / 1024 - reserve - WAN_STORAGE_OVERHEAD_GIB);
      const take = Math.min(cap, left);
      if (take > 0) {
        parts.push(`${devOf(sc)},${Number(take.toFixed(2))}gb`);
        left -= take;
      }
    }
    ditAllocation = parts.join(";");
  }
  const plan = { pair, launch, residentGb, attention, ...(ditAllocation ? { ditAllocation } : {}), env: multicardEnv(env, launch, table) };
  const line = (role, dev, c) => `${role} ${dev} = idx ${c.index} ${c.name} (${(c.totalMiB / 1024).toFixed(1)} GiB, ${c.uuid.slice(0, 12)})`;
  const sageClause = attention === "sage" ? `; sage attention (COMFY_EXTRA_ARGS): activations sized at ${wanActivationsGib(wanGeometry(flags).tokens, attention).toFixed(1)} GiB` : "";
  say(`wan-placement: multicard on ${source}: ${line("storage", WAN_STORAGE_DEVICE, pair.storage)}; ${line("compute", WAN_COMPUTE_DEVICE, pair.compute)}; ${residentGb} GiB of each expert resident on the compute card; ${computeChosen(pair)}${sageClause}`);
  return plan;
}

/**
 * planAnimateMulticard: planMulticard for the WAN-Animate-2 graph (isAnimateGraph). Null for the single-card path (the default, which reads no card table and touches nothing). Otherwise the
 * same refusals as the other two graphs before anything starts (the placement's flags spelled with '=', a DiT the placement cannot run, no cards named, not two, a card the lease does not
 * hold, a display card, a share one of the cards cannot hold, a missing pack) and the same plan: the launch lists the COMPUTE card first (cuda:0), loads the MultiGPU pack and the harness's own
 * and nothing else (the graph writes its mp4 with core nodes), and the environment names the instance.
 */
function planAnimateMulticard({ flags, env, comfyDir, cards, links = () => new Map(), launchFn, leaseDevicesFn, say }) {
  refuseEqualsSpelling(flags, ANIMATE_OWN_FLAGS);
  const mode = animatePlacementMode(flags);
  if (mode !== "multicard" && mode !== "auto") return null;
  const auto = mode === "auto";
  if (!auto) refuseUnmeasuredAnimate(flags);
  const residentGb = animateResidentGb(flags);
  const { tokens, source } = wanCardTokens({ flags, env, leaseDevicesFn, cardsFlag: "cards" });
  if (auto && tokens.length < 2) return null;
  const table = cards();
  const displayGb = Number(flags["display-gb"]) || 0;
  const widths = tokens.length > 2 || displayGb > 0 || pairNeedsLinkTieBreak(tokens, table) ? links() : new Map();
  const pair = auto
    ? resolveDynamicCards({ tokens, source, cards: table, cardsFlag: "cards", compute: computeOverride(env), displayGb, links: widths })
    : resolveWanCards({ tokens, source, cards: table, cardsFlag: "cards", compute: computeOverride(env), links: widths });
  if (!pair) return null;
  if (source === "--cards") confirmWithLease(pair, leaseDevicesFn(env), "cards");
  if (!auto) checkAnimateResident(residentGb, pair, flags);
  say("ANIMATE-PLACEMENT-NOTE: no WAN-Animate-2 run was ever made on two cards: the stage sizes are chosen from the Wan 2.2 benchmark and the file sizes (wan-multicard.mjs, ANIMATE_*), so a larger share or clip can run out of memory in the first sampler step (lower --resident-gb if it does)");
  const launch = launchFn(pair, { comfyDir, packDirsFn: (d) => packDirs(d, undefined, [PACK_MULTIGPU]), order: CARD_ORDER_COMPUTE_FIRST });
  const plan = { pair, launch, residentGb, family: "animate", env: multicardEnv(env, launch, table) };
  const line = (role, dev, c) => `${role} ${dev} = idx ${c.index} ${c.name} (${(c.totalMiB / 1024).toFixed(1)} GiB, ${c.uuid.slice(0, 12)})`;
  say(`animate-placement: multicard on ${source}: ${line("compute", ANIMATE_COMPUTE_DEVICE, pair.compute)}; ${line("storage", ANIMATE_STORAGE_DEVICE, pair.storage)}; ${residentGb} GiB of the DiT resident on the compute card; text encoder and clip vision on the storage card, the encoder released from the cards after the prompt is encoded; ${computeChosen(pair)}`);
  return plan;
}

/**
 * MULTICARD_WAIT_SEC: the poll budget of a card-only run when the caller named none (--wait-sec, COMFY_WAIT_SEC). The benchmark measured 250.3 s
 * per sampler step at the film's geometry and a 4-step prompt wall of 1,165.7 s, so the 20-step recipe takes about 164.5 + 20 x 250.3 = 5,170 s.
 * The single-card default of 5,400 s leaves 4.5 percent over that, and a run that is 5 percent slower loses an hour and a half of sampling
 * (the sampled latent is saved only after the second sampler). 7,200 s is 1.39 times the projection. A geometry bigger than the film's is
 * unmeasured: pass --wait-sec for it.
 */
export const MULTICARD_WAIT_SEC = 7200;

/**
 * tiledSeamFrames: the frames at which one temporal tile of the tiled decode meets the next, for a clip of `frames` frames, as ComfyUI 0.38 cuts them
 * (the builder asks for temporal_size 32 and temporal_overlap 8 frames):
 *   nodes.py VAEDecodeTiled   halves the overlap when the tile is under twice of it, then divides both by the Wan VAE's temporal compression 4
 *                             (tile at least 2, overlap at least 1 and at most half the tile);
 *   comfy/utils.py            tiled_scale_multidim: a clip of no more latent frames than one tile is decoded whole; otherwise a tile starts every
 *                             (tile - overlap) latent frames while the start is under (latent frames - overlap);
 *   comfy/sd.py               the Wan VAE writes a tile starting at latent frame s at pixel frame 4 x s (its upscale_index_formula).
 * The film's 81 frames are 21 latent frames: tiles of 8 overlapping by 2 start at 0, 6, 12 and 18, so they meet at frames 24, 48 and 72.
 * (ComfyUI's own out-of-memory fallback halves the temporal tile on its own, so ITS boundaries are elsewhere: that is why a plain decode that fell
 * back is reported as a failure and not as a list of frames.) Spatial tiles (256 px, overlap 64) meet too; this is the temporal axis only.
 */
export function tiledSeamFrames(frames, temporalSize = 32, temporalOverlap = 8) {
  const latent = Math.floor((Number(frames) - 1) / 4) + 1;
  let overlap = temporalOverlap;
  if (temporalSize < overlap * 2) overlap = Math.floor(overlap / 2);
  const tile = Math.max(2, Math.floor(temporalSize / 4));
  overlap = Math.max(1, Math.min(Math.floor(tile / 2), Math.floor(overlap / 4)));
  if (!Number.isFinite(latent) || latent <= tile) return [];
  const seams = [];
  for (let start = tile - overlap; start < latent - overlap; start += tile - overlap) seams.push(4 * start);
  return seams;
}

/** describeFrames: "frames 24, 48 and 72", "frames 24 and 48", "frame 24", or "" for none. */
export function describeFrames(list) {
  if (!list.length) return "";
  if (list.length === 1) return `frame ${list[0]}`;
  return `frames ${list.slice(0, -1).join(", ")} and ${list[list.length - 1]}`;
}

/** decodeFellBack: did ComfyUI retry a plain decode tiled (its own OOM fallback, which chunks time)? Reads a stretch of its console. */
export function decodeFellBack(logText) {
  return /Ran out of memory when regular VAE decoding/i.test(String(logText || ""));
}

// ---- the console watch ----------------------------------------------------------------------------

/**
 * What ComfyUI's console says when its prompt worker is gone after running out of memory. The benchmark's full-size probe log shows the
 * sequence: the node's error handler logs "Got an OOM, unloading all loaded models", the unload runs out of memory as well, and the worker
 * thread dies ("Exception in thread Thread-5 (prompt_worker)"); /history then lists nothing, and /system_stats and /queue go on answering.
 * Only these two lines mean that. The same log's "FP8 _scaled_mm failed ... falling back to dequantization" is a warning ComfyUI recovers from,
 * sd.py's "Ran out of memory when regular VAE decoding, retrying" is a recovery too, and "!!! Exception during processing !!!" is a node error
 * that reaches /history, where the poll reads it: none of them is matched, because ending a healthy run on them would lose hours of sampling.
 */
const OOM_WEDGE_PATTERNS = Object.freeze([
  /Got an OOM, unloading all loaded models/,
  /Exception in thread [^\r\n]*\(prompt_worker\)/,
]);
const ANSI_CODES = /\u001b\[[0-9;]*[A-Za-z]/g;

/** oomWedgeLine: the first console line (colour codes removed, trimmed) that says the prompt worker is gone, or "". */
export function oomWedgeLine(text) {
  for (const raw of String(text || "").replace(ANSI_CODES, "").split(/\r?\n/)) {
    const line = raw.trim();
    if (OOM_WEDGE_PATTERNS.some((p) => p.test(line))) return line;
  }
  return "";
}

/**
 * createOomWatch: the `watch` pollOutputs asks while the prompt runs (comfy-submit.mjs). `cursor` is comfyLogCursor's reader of this
 * instance's console, made before the prompt was submitted. Returns null while the console is quiet, and the message that ends the wait when
 * it shows the worker gone. A console it cannot see (no file, or the capture's cap reached) is said once through `say` and is never a verdict:
 * the wait is then bounded by its budget alone, as it was.
 */
export function createOomWatch({ cursor, say = () => {} }) {
  let saidAbsent = false, saidCapped = false;
  let fellBack = false, capped = false, last = "ok";
  // one read of the console, remembering what a later read must not forget: a plain-decode retry seen once is seen, and a capture that reached
  // its cap is blind for the rest of the run
  const step = () => {
    const r = cursor.read();
    last = r.state;
    if (r.state === "capped") capped = true;
    if (decodeFellBack(r.text)) fellBack = true;
    return r;
  };
  const watch = () => {
    const { text, state } = step();
    const line = oomWedgeLine(text);
    if (line) {
      return `WAN-OOM: ComfyUI ran out of memory and its prompt worker did not survive it (its console says "${line}"), so this prompt will never finish and will never be reported as failed; the wait ends here instead of holding the two leased cards for the rest of its budget. ComfyUI must be restarted; its console is ${cursor.path}.`;
    }
    if (state === "absent" && !saidAbsent) {
      saidAbsent = true;
      say(`WAN-OOM-WATCH: ${cursor.path} does not exist (no console file), so an out-of-memory wedge of ComfyUI cannot be seen from here; the wait is bounded by its budget alone`);
    } else if (state === "capped" && !saidCapped) {
      saidCapped = true;
      say(`WAN-OOM-WATCH: the console capture ${cursor.path} is capped (5 MB), so nothing ComfyUI says from here on can be seen; an out-of-memory wedge would be bounded by the wait budget alone`);
    }
    return null;
  };
  /** drain: read what the console still holds (one read takes at most 8 MiB), so the verdict covers the whole run. */
  watch.drain = () => { for (let i = 0; i < 64; i++) { if (!step().text) break; } };
  /**
   * verdict, after the run: "fallback" when ComfyUI retried the plain decode tiled (seen on any read), "blind" when the console could not be read
   * to the end (missing, or the capture reached its cap), else "clean". A verdict of "clean" is only as good as the console it was read from.
   */
  Object.defineProperty(watch, "verdict", { get: () => (fellBack ? "fallback" : capped || last === "absent" ? "blind" : "clean") });
  return watch;
}

export { WAN_PLACEMENTS, WAN_PLACEMENT_DEFAULT, WAN_RESIDENT_GB_DEFAULT, WAN_STORAGE_DEVICE, WAN_COMPUTE_DEVICE };
