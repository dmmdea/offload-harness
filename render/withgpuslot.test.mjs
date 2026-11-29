// node --test render/withgpuslot.test.mjs
//
// Tests the centralized withGpuSlot lifecycle via injected deps (no real GPU/ComfyUI/
// llama-swap, no network).
//
// withGpuSlot no longer acquires anything: internal/gpulease (Go) owns acquisition and
// the runner INHERITS a lease. So the old "acquire -> ... -> release" ordering tests are
// gone; what is verified now is that the runner REFUSES to run without a lease, honours
// the class gate and the fence, elects one unloader per lease, and still runs its guarded
// ComfyUI teardown.
import { test } from "node:test";
import assert from "node:assert";
import { withGpuSlot } from "./gpu-lock.mjs";

const MEDIA = { dir: "X", epoch: 7, class: "media" };

function harness({ comfyChild = {}, keepComfy = false, comfyManaged = true } = {}) {
  const calls = [];
  const killed = { n: 0 };
  const child = comfyChild ? { kill() { killed.n++; } } : null;
  const deps = {
    freeLlamaSwap: async () => { calls.push("freeLlamaSwap"); },
    ensureComfy: async () => { calls.push("ensureComfy"); return child; },
    freeComfy: async () => { calls.push("freeComfy"); },
    checkLease: () => true,
    claimUnload: () => true,
  };
  return { calls, deps, killed, opts: { keepComfy, comfyManaged, lease: MEDIA } };
}

test("success path: freeLlamaSwap -> ensureComfy -> fn -> freeComfy -> kill", async () => {
  const h = harness();
  const r = await withGpuSlot({ ...h.opts, ...h.deps }, async () => { h.calls.push("fn"); return "ok"; });
  assert.equal(r, "ok");
  assert.deepEqual(h.calls, ["freeLlamaSwap", "ensureComfy", "fn", "freeComfy"]);
  assert.equal(h.killed.n, 1, "spawned ComfyUI killed");
});

test("throw path: cleanup STILL runs, error propagates", async () => {
  const h = harness();
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps }, async () => { h.calls.push("fn"); throw new Error("boom"); }),
    /boom/
  );
  assert.ok(h.calls.includes("freeComfy"), "freeComfy ran on throw");
  assert.equal(h.killed.n, 1, "spawned ComfyUI killed on throw");
});

// ---- F-38 audit, 2026-09-24: a render failure now carries ComfyUI's own console ----
// tail, instead of a bare error with no diagnostic beyond the caller's own message
// (the <node-a> disk-space defect took a hand-built stdout-capturing bypass to find).

test("throw path: comfyChild present + a captured log => the error is enriched with its tail", async () => {
  const h = harness(); // comfyChild defaults to a truthy fake — we launched ComfyUI ourselves
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, tailLog: () => "[Errno 28] No space left on device" },
      async () => { throw new Error("boom"); }),
    (err) => {
      assert.match(err.message, /boom/);
      assert.match(err.message, /\[Errno 28\] No space left on device/, `error not enriched: ${err.message}`);
      assert.equal(err.cause?.message, "boom", "the original error is preserved as .cause");
      return true;
    },
  );
});

test("throw path: the console-tail enrichment keeps serverUnusable, so a standalone render still exits 3 (C-83)", async () => {
  const h = harness();
  const dead = new Error("ComfyUI's CUDA context is broken");
  dead.serverUnusable = true;
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, tailLog: () => "Sticky error detected" }, async () => { throw dead; }),
    (err) => {
      assert.match(err.message, /Sticky error detected/, "the tail is still attached");
      assert.equal(err.serverUnusable, true, "the enriched error must keep the flag");
      return true;
    },
  );
});

test("throw path: no captured log (nothing to add) => the error is unchanged, not padded with an empty section", async () => {
  const h = harness();
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, tailLog: () => "" },
      async () => { throw new Error("boom"); }),
    (err) => {
      assert.equal(err.message, "boom", `error must be untouched when there is no log to add: ${err.message}`);
      return true;
    },
  );
});

test("throw path: comfyManaged:false (TTS lane) never calls tailLog — there is no ComfyUI to have logged anything", async () => {
  const h = harness({ comfyManaged: false });
  let tailLogCalled = false;
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, tailLog: () => { tailLogCalled = true; return "should not matter"; } },
      async () => { throw new Error("boom"); }),
    (err) => { assert.equal(err.message, "boom"); return true; },
  );
  assert.equal(tailLogCalled, false, "tailLog must not run for a non-ComfyUI-managed lane");
});

test("throw path: ComfyUI was REUSED (comfyChild null — a foreign instance, not one we launched) => tailLog is never called", async () => {
  const h = harness({ comfyChild: null }); // ensureComfy returned null: already up, reused
  let tailLogCalled = false;
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, tailLog: () => { tailLogCalled = true; return "should not matter"; } },
      async () => { throw new Error("boom"); }),
    (err) => { assert.equal(err.message, "boom"); return true; },
  );
  assert.equal(tailLogCalled, false, "a reused foreign ComfyUI's log (if any) is never someone else's to report");
});

// THE COLLAPSE, asserted. A runner with no lease must refuse rather than grab the card:
// re-adding acquisition here is exactly the duplicate implementation that was deleted,
// and rendering unarbitrated is what tore the text tier down in the first place.
test("NO LEASE => refuse, with a message that says how to get one", async () => {
  let ran = false;
  await assert.rejects(
    withGpuSlot({ lease: null, freeLlamaSwap: async () => { ran = true; } },
      async () => { ran = true; }),
    /GPU lease missing[\s\S]*gpu reserve/
  );
  assert.equal(ran, false, "nothing touched the GPU without a lease");
});

test("--no-lock still works as the deliberate escape hatch", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps, lease: null, noLock: true },
    async () => { h.calls.push("fn"); });
  assert.ok(h.calls.includes("fn"), "the job runs");
});

test("comfyManaged:false skips ensureComfy AND freeComfy (TTS path)", async () => {
  const h = harness({ comfyManaged: false });
  await withGpuSlot({ ...h.opts, ...h.deps }, async () => { h.calls.push("fn"); });
  assert.ok(!h.calls.includes("ensureComfy"), "ensureComfy skipped when comfyManaged:false");
  assert.ok(!h.calls.includes("freeComfy"), "freeComfy skipped when comfyManaged:false");
});

test("keepComfy:true does NOT kill the spawned ComfyUI", async () => {
  const h = harness({ keepComfy: true });
  await withGpuSlot({ ...h.opts, ...h.deps }, async () => {});
  assert.equal(h.killed.n, 0, "ComfyUI left running with keepComfy");
  assert.ok(h.calls.includes("freeComfy"), "VRAM still freed");
});

test("freeLlamaSwap runs BEFORE fn (the render gets the whole GPU)", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps }, async () => { h.calls.push("fn"); });
  assert.ok(h.calls.indexOf("freeLlamaSwap") < h.calls.indexOf("fn"), "freeLlamaSwap precedes fn");
});

test("warm is threaded to ensureComfy and teardown still frees at the end", async () => {
  const calls = [];
  let ensureOpts = null;
  await withGpuSlot({
    warm: true, lease: MEDIA, checkLease: () => true, claimUnload: () => true,
    freeLlamaSwap: async () => { calls.push("freeLS"); },
    ensureComfy: async (o) => { ensureOpts = o; calls.push("ensure"); return { kill() { calls.push("kill"); } }; },
    freeComfy: async () => { calls.push("freeComfy"); },
  }, async () => { calls.push("fn"); });
  assert.equal(ensureOpts.warm, true, "warm reaches ensureComfy");
  assert.deepEqual(calls, ["freeLS", "ensure", "fn", "freeComfy", "kill"],
    "guarded teardown unchanged: free + kill AFTER fn (the whole batch)");
});

// --- once per lease, and only for media ------------------------------------

test("the FIRST job under a lease performs the unload (the hoist actually happens)", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps, claimUnload: () => true },
    async () => { h.calls.push("fn"); });
  assert.ok(h.calls.includes("freeLlamaSwap"),
    "somebody must unload for the lease, or the render runs against a full card");
});

test("a LATER job under the same lease skips the unload (once per lease, not per job)", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps, claimUnload: () => false },
    async () => { h.calls.push("fn"); });
  assert.ok(!h.calls.includes("freeLlamaSwap"),
    "unloading per job is the arithmetic behind 3,356 teardowns");
});

// BETWEEN RENDERS (register F15). The once-per-lease election leaves jobs 2..N with a card that the
// first job cleared, and nothing keeps a seat from coming back onto a leased card afterwards: the
// holder's own children are exempt from the load fence by design, and a client that is not the
// harness is not fenced by it at all. Under a lease that holds some cards and was handed a list, a
// job that lost the election therefore re-checks its list: freeLlamaSwap unloads a listed model only
// when /running shows it resident, so a card that is still clear costs two reads and no unload.
test("a LATER job under a card lease with a list re-clears what came back (between renders)", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps, claimUnload: () => false, reclear: () => true },
    async () => { h.calls.push("fn"); });
  assert.ok(h.calls.indexOf("freeLlamaSwap") >= 0 && h.calls.indexOf("freeLlamaSwap") < h.calls.indexOf("fn"),
    "a seat that reloaded onto the leased cards must leave before the next render");
});

// DURING A RENDER (2026-11-29). A request that was inside llama-swap before the lease came up is past the load
// fence; its model started on a leased card 41 s after the lease's clear, under the render. So a job under a
// card lease with a list reads the list again just before it submits and then on a period while it runs.
test("a job under a card lease with a list re-checks its cards while it runs, one check at a time, and stops with the job", async () => {
  const h = harness();
  let tick = null, stopped = 0, n = 0, release;
  const slow = new Promise((r) => { release = r; });
  const every = (_ms, f) => { tick = f; return () => { stopped++; }; };
  const freeLlamaSwap = async () => { n++; h.calls.push("freeLlamaSwap"); if (n === 3) { await slow; return ["whisper-stt"]; } };
  await withGpuSlot({ ...h.opts, ...h.deps, freeLlamaSwap, reclear: () => true, every, reclearEveryMs: 15000 }, async () => {
    h.calls.push("fn");
    assert.equal(n, 2, "the lease's clear, then one more read just before the job submits");
    tick(); tick(); // two periods pass while the first check is still waiting on its unload
    assert.equal(n, 3, "a check never overlaps the one before it");
    release();
  });
  assert.equal(stopped, 1, "the watch ends with the job");
  tick();
  assert.equal(n, 3, "and a late tick after the job checks nothing");
});

test("a LATER job under a whole-node lease (or one with no list) does not re-clear", async () => {
  const h = harness();
  await withGpuSlot({ ...h.opts, ...h.deps, claimUnload: () => false, reclear: () => false },
    async () => { h.calls.push("fn"); });
  assert.ok(!h.calls.includes("freeLlamaSwap"), "once per lease stays the rule where there is no list to re-check");
});

test("the default re-clear is on only for a lease that holds cards AND was handed a non-empty list", async () => {
  const run = async (env) => {
    const h = harness();
    const prev = { l: process.env.GPU_LEASE_UNLOAD_MODELS, d: process.env.GPU_LEASE_DEVICES };
    for (const [k, v] of Object.entries(env)) { if (v === undefined) delete process.env[k]; else process.env[k] = v; }
    try {
      await withGpuSlot({ ...h.opts, ...h.deps, claimUnload: () => false }, async () => {});
    } finally {
      if (prev.l === undefined) delete process.env.GPU_LEASE_UNLOAD_MODELS; else process.env.GPU_LEASE_UNLOAD_MODELS = prev.l;
      if (prev.d === undefined) delete process.env.GPU_LEASE_DEVICES; else process.env.GPU_LEASE_DEVICES = prev.d;
    }
    return h.calls.includes("freeLlamaSwap");
  };
  assert.equal(await run({ GPU_LEASE_UNLOAD_MODELS: "a,b", GPU_LEASE_DEVICES: "gpu-cccc" }), true, "cards + list: re-check");
  assert.equal(await run({ GPU_LEASE_UNLOAD_MODELS: "-", GPU_LEASE_DEVICES: "gpu-cccc" }), false, "cards + none list: nothing may leave");
  assert.equal(await run({ GPU_LEASE_UNLOAD_MODELS: undefined, GPU_LEASE_DEVICES: "gpu-cccc" }), false, "cards, no list: there is no list to re-check");
  assert.equal(await run({ GPU_LEASE_UNLOAD_MODELS: "a,b", GPU_LEASE_DEVICES: undefined }), false, "a list without cards is not a card lease");
});

// CLASS GATE. A `text` lease is a benchmark's reservation; unloading under it destroys
// exactly the run the lease exists to protect. This regressed once: skipping the unload
// for ANY inherited lease made text safe by accident, and electing an unloader without
// checking the class then made a text lease tear the text tier down.
test("an inherited TEXT lease NEVER unloads the text tier, even as the first job", async () => {
  const h = harness();
  await withGpuSlot({
    ...h.opts, ...h.deps,
    lease: { dir: "X", epoch: 7, class: "text" },
    claimUnload: () => true, // even if we would win the election
  }, async () => { h.calls.push("fn"); });
  assert.ok(!h.calls.includes("freeLlamaSwap"),
    "a text reservation must never unload the tier it was taken to protect");
  assert.ok(h.calls.includes("fn"), "the job still runs");
});

// THE FENCE. A process that slept through a takeover must abort rather than unload on
// top of whoever holds the card now — the incident replayed by a closing lid.
test("a FENCED-OUT inherited lease refuses to touch the GPU", async () => {
  const h = harness();
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, checkLease: () => false },
      async () => { h.calls.push("fn"); }),
    /fenced out/i
  );
  assert.ok(!h.calls.includes("freeLlamaSwap"),
    "a fenced-out process must NOT unload — that is the original incident, replayed by a lid");
  assert.ok(!h.calls.includes("fn"), "and it must not run the job either");
});

// The fence used to live INSIDE the unload-election branch, so these two paths reached
// fn() while fenced out and rendered on somebody else's card. Submitting a graph is
// irreversible GPU work — it needs the guard just as much as the unload does. The test
// above cannot catch either, because it injects claimUnload:() => true and a media
// lease, i.e. only ever the winner path.
test("FENCED OUT + lost the unload election still refuses (batch jobs 2..N)", async () => {
  const h = harness();
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, checkLease: () => false, claimUnload: () => false },
      async () => { h.calls.push("fn"); }),
    /fenced out/i
  );
  assert.ok(!h.calls.includes("fn"),
    "a later batch job must not submit a graph on a card that was handed to someone else");
});

test("FENCED OUT under a TEXT lease still refuses", async () => {
  const h = harness();
  await assert.rejects(
    withGpuSlot({ ...h.opts, ...h.deps, lease: { dir: "X", epoch: 7, class: "text" }, checkLease: () => false },
      async () => { h.calls.push("fn"); }),
    /fenced out/i
  );
  assert.ok(!h.calls.includes("fn"), "a text-lease job must not run once fenced out either");
});

test("the job callback receives the lease so it can fence before its own irreversible work", async () => {
  const h = harness();
  let seen;
  await withGpuSlot({ ...h.opts, ...h.deps }, async (ctx) => { seen = ctx.lease; });
  assert.deepEqual(seen, MEDIA);
});
