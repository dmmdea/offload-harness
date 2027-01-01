import { describe, expect, it } from "bun:test";
import { mkdtempSync, readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { classifyLeg } from "../src/classify.ts";
import { PROTOCOL_MARKER } from "../src/protocol.ts";
import { appendDispatchLog, newInstrumentStats } from "../src/instrument.ts";
import { createHooks, createLocalOffloadHooks, DEFAULTS, delegateDigest, LocalOffloadPlugin, ranLocally, resolveOptions, taskEscalated, taskFailed, type Options } from "../src/plugin.ts";

const tmpLog = () => join(mkdtempSync(join(tmpdir(), "olo-")), "dispatch-log.jsonl");
const opts = (over: Partial<Options> = {}): Options => ({ ...DEFAULTS, dispatchLog: tmpLog(), ...over });
const lines = (p: string) => {
  try {
    return readFileSync(p, "utf8").trim().split("\n").filter(Boolean).map((l) => JSON.parse(l));
  } catch {
    return [] as any[]; // no writes yet → no file
  }
};

describe("classifier (H15 vocabulary port)", () => {
  const ro = [
    ["Map quota data flow in code", "Map quota data flow in code and report each consumer."],
    ["Research llama.cpp qwen3-vl bug", "Research llama.cpp qwen3-vl text bug reports in the local notes folder."],
    ["README/SKILL semantic audit", "README/SKILL semantic audit: check each doc file for drift."],
    ["Trace request flow", "Trace request flow."],
    ["Find callers", "Find callers of parseConfig."],
    ["Read merged config", "read the merged config and list every route it defines."],
    ["Summarize edits made", "summarize the edits made to the parser since Friday."],
    ["Doc sweep", "read the files under docs and list every decision and when it was made."],
  ];
  for (const [d, p] of ro) it(`read-only: ${d}`, () => expect(classifyLeg(d, p)).toBe("read-only"));
  const jd = [
    ["Roast council: Contrarian", "You are the Contrarian on an engineering design council. Find the fatal flaws. THE BRIEF: sessions spawn read-only research/recon legs; extraction sweeps went all-Claude."],
    ["Councils plural", "A panel of councils will each summarize a different codebase area."],
    ["Adversarial review", "Adversarial review of the diff: try to refute each claim."],
    ["Fix test", "Fix the failing test in delegate_test.go."],
    ["Design work", "Design a caching layer for the fleet probe."],
    ["Gerund actions", "Merging the feature branch and committing the release notes."],
  ];
  for (const [d, p] of jd) it(`judgment: ${d}`, () => expect(classifyLeg(d, p)).toBe("judgment"));
  it("network legs are never rerouted", () => expect(classifyLeg("Research the API", "Research the opencode plugin docs at https://opencode.ai/docs and summarize the hook surface.")).toBe("network"));
  it("neutral text is other", () => expect(classifyLeg("Update badges", "Update the README badges.")).toBe("other"));
});

describe("options", () => {
  it("defaults + env + explicit precedence", () => {
    process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS = JSON.stringify({ mcp: "envmcp", routeReadOnlyTasks: false });
    const o = resolveOptions({ mcp: "explicit" });
    expect(o.mcp).toBe("explicit");
    expect(o.routeReadOnlyTasks).toBe(false);
    delete process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS;
    expect(resolveOptions().mcp).toBe("harness");
  });
  it("malformed env options are ignored", () => {
    process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS = "{not json";
    expect(resolveOptions().mcp).toBe("harness");
    delete process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS;
  });
});

describe("hooks", () => {
  it("system transform injects the protocol once (both tool-exposure modes)", async () => {
    for (const primaryTools of ["tier1", "all"] as const) {
      const h = createHooks(opts({ primaryTools }));
      const out = { system: ["base"] };
      await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
      await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
      // Appended to the existing element: a second element would reach the seat as a
      // second leading system message, which the upstream chat template rejects (400).
      expect(out.system.length).toBe(1);
      expect(out.system[0].startsWith("base\n\n")).toBe(true);
      expect(out.system[0].split(PROTOCOL_MARKER).length - 1).toBe(1);
      if (primaryTools === "all") {
        expect(out.system[0]).toContain("harness_agent_delegate");
        expect(out.system[0]).toContain('route:"spread"');
      }
    }
  });
  it("system transform appends to the LAST element and never grows the array", async () => {
    const h = createHooks(opts());
    const out = { system: ["header", "base prompt"] };
    await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
    await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
    expect(out.system.length).toBe(2);
    expect(out.system[0]).toBe("header");
    expect(out.system[1].startsWith("base prompt\n\n")).toBe(true);
    expect(out.system.join("\n").split(PROTOCOL_MARKER).length - 1).toBe(1);
  });
  it("system transform respects the option", async () => {
    const h = createHooks(opts({ systemProtocol: false }));
    const out = { system: ["base"] };
    await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
    expect(out.system.length).toBe(1);
  });
  it("task definition gains the offload route", async () => {
    const h = createHooks(opts());
    const out = { description: "Launch a subagent.", parameters: {} };
    await h["tool.definition"]!({ toolID: "task" }, out);
    expect(out.description).toContain('subagent_type "offload"');
    const other = { description: "Read a file.", parameters: {} };
    await h["tool.definition"]!({ toolID: "read" }, other);
    expect(other.description).toBe("Read a file.");
  });
  it("read-only task is rerouted to the offload agent and logged", async () => {
    const o = opts();
    const h = createHooks(o);
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "s1", callID: "c1" }, out);
    expect(out.args.subagent_type).toBe("offload");
    expect(out.args.prompt).toContain("[local-offload]");
    const ev = lines(o.dispatchLog);
    expect(ev.some((e) => e.event === "task_reroute" && e.to === "offload" && e.harness === "opencode")).toBe(true);
    // the stamp needs proof: the task tool's child session is an offload one
    await h.event!({ event: { type: "session.created", properties: { info: { id: "ch-s1", parentID: "s1", agent: "offload" } } } } as any);
    const after = { title: "", output: "result", metadata: { sessionId: "ch-s1" } };
    await h["tool.execute.after"]!({ tool: "task", sessionID: "s1", callID: "c1", args: out.args }, after);
    expect(after.output).toContain("ran on the free local");
  });
  it("judgment task is NOT rerouted", async () => {
    const h = createHooks(opts());
    const out = { args: { description: "Adversarial review", prompt: "Adversarial review of the diff: refute each claim.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "s2", callID: "c2" }, out);
    expect(out.args.subagent_type).toBe("general");
  });
  it("reroute is option-gated", async () => {
    const h = createHooks(opts({ routeReadOnlyTasks: false }));
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "s3", callID: "c3" }, out);
    expect(out.args.subagent_type).toBe("general");
  });
  it("already-offload task is left alone (no double prompt suffix)", async () => {
    const h = createHooks(opts());
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "offload" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "s4", callID: "c4" }, out);
    expect(out.args.prompt).not.toContain("[local-offload]");
  });
  it("read-counter nudge fires at tier 12 once, silent after a delegate call", async () => {
    const o = opts();
    const h = createHooks(o);
    const outputs: string[] = [];
    for (let i = 0; i < 13; i++) {
      const out = { title: "", output: "x", metadata: {} };
      await h["tool.execute.after"]!({ tool: "read", sessionID: "s5", callID: "r" + i, args: {} }, out);
      outputs.push(out.output);
    }
    expect(outputs[11]).toContain("[offload] 12 file reads"); // fires ON the 12th read
    expect(outputs[10]).toBe("x");
    expect(outputs[12]).toBe("x"); // once per tier
    const again = { title: "", output: "x", metadata: {} };
    await h["tool.execute.after"]!({ tool: "read", sessionID: "s5", callID: "r13", args: {} }, again);
    expect(again.output).toBe("x");
    // delegate use silences future tiers
    const d = { title: "", output: '{"summary":{"infrastructure":0},"results":[{"placement":"local"},{"placement":"route=spread → node-c (slot 2 of 2)"}]}', metadata: {} };
    await h["tool.execute.after"]!({ tool: "harness_agent_delegate", sessionID: "s5", callID: "d1", args: { route: "spread", subtasks: [{}, {}] } }, d);
    expect(d.output).toContain("pair landed");
    for (let i = 0; i < 40; i++) {
      const out = { title: "", output: "x", metadata: {} };
      await h["tool.execute.after"]!({ tool: "grep", sessionID: "s5", callID: "g" + i, args: {} }, out);
      expect(out.output).toBe("x");
    }
    const ev = lines(o.dispatchLog);
    expect(ev.some((e) => e.event === "delegate" && e.n === 2 && e.route === "spread")).toBe(true);
    expect(ev.some((e) => e.event === "nudge" && e.tier === 12)).toBe(true);
  });
  it("config hook provides agent, commands, small_model idempotently", async () => {
    const h = createHooks(opts());
    const cfg: any = {};
    await h.config!(cfg);
    expect(cfg.agent.offload.mode).toBe("subagent");
    expect(cfg.agent.offload.model).toBe("llamacpp/qwen3.8-27b");
    expect(Object.keys(cfg.command)).toEqual(["offload-recon", "offload-digest", "offload-pair"]);
    expect(cfg.command["offload-pair"].subtask).toBe(true);
    expect(cfg.small_model).toBe("llamacpp/gemma-4-e4b");
    cfg.agent.offload.model = "custom";
    cfg.small_model = "mine";
    await h.config!(cfg);
    expect(cfg.agent.offload.model).toBe("custom");
    expect(cfg.small_model).toBe("mine");
  });
  it("session event writes a heartbeat", async () => {
    const o = opts();
    const h = createHooks(o);
    await h.event!({ event: { type: "session.created", properties: { info: { id: "sess-abc" } } } as any });
    expect(lines(o.dispatchLog)[0]).toMatchObject({ event: "session", harness: "opencode", sid: "sess-abc" });
  });
  it("plugin entry exports a v2 Plugin.define object and status tool executes", async () => {
    expect(LocalOffloadPlugin.id).toBe("opencode-local-offload");
    expect(typeof LocalOffloadPlugin.setup).toBe("function");
    const hooks: any = await createLocalOffloadHooks({ dispatchLog: tmpLog() });
    expect(typeof hooks["tool.execute.before"]).toBe("function");
    const res = await hooks.tool.offload_plugin_status.execute({}, { sessionID: "none" } as any);
    expect(JSON.parse(res as string).plugin).toBe("opencode-local-offload");
  });
  it("v2 subagent tool name is rerouted and annotated just like task", async () => {
    const o = opts();
    const h = createHooks(o);
    const def = { description: "Launch a subagent.", parameters: {} };
    await h["tool.definition"]!({ toolID: "subagent" }, def);
    expect(def.description).toContain('subagent_type "offload"');
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "subagent", sessionID: "sv2", callID: "cv2" }, out);
    expect(out.args.subagent_type).toBe("offload");
    await h.event!({ event: { type: "session.created", properties: { info: { id: "ch-v2", parentID: "sv2", agent: "offload" } } } } as any);
    const after = { title: "", output: "ok", metadata: { sessionId: "ch-v2" } };
    await h["tool.execute.after"]!({ tool: "subagent", sessionID: "sv2", callID: "cv2", args: out.args }, after);
    expect(after.output).toContain("ran on the free local");
  });
});

describe("review-round fixes", () => {
  it("failed rerouted task gets a FAILURE note, not a success banner, and is logged", async () => {
    const o = opts();
    const h = createHooks(o);
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "f1", callID: "c1" }, out);
    await h.event!({ event: { type: "session.created", properties: { info: { id: "ch-f1", parentID: "f1", agent: "offload" } } } } as any);
    const after = { title: "", output: "Error: Subagent failed (task_id: x): The user rejected permission to use this specific tool call.", metadata: { sessionId: "ch-f1" } };
    await h["tool.execute.after"]!({ tool: "task", sessionID: "f1", callID: "c1", args: out.args }, after);
    expect(after.output).toContain("FAILED on the");
    expect(after.output).not.toContain("ran on the free local");
    expect(lines(o.dispatchLog).some((e) => e.event === "task_reroute_failed")).toBe(true);
    // consumed: a second after-call for the same callID is not annotated again
    const again = { title: "", output: "x", metadata: {} };
    await h["tool.execute.after"]!({ tool: "task", sessionID: "f1", callID: "c1", args: out.args }, again);
    expect(again.output).toBe("x");
  });
  it("escalating rerouted task gets the needs-primary note", async () => {
    const h = createHooks(opts());
    const out = { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } };
    await h["tool.execute.before"]!({ tool: "task", sessionID: "f2", callID: "c2" }, out);
    await h.event!({ event: { type: "session.created", properties: { info: { id: "ch-f2", parentID: "f2", agent: "offload" } } } } as any);
    const after = { title: "", output: "Findings: ... This leg needs the web to confirm the upstream version.", metadata: { sessionId: "ch-f2" } };
    await h["tool.execute.after"]!({ tool: "task", sessionID: "f2", callID: "c2", args: out.args }, after);
    expect(after.output).toContain("needs the primary agent");
  });
  it("unparseable delegate output gets an explicit could-not-verify line", async () => {
    const h = createHooks(opts());
    const d = { title: "", output: "Error: could not reach the fleet", metadata: {} };
    await h["tool.execute.after"]!({ tool: "harness_agent_delegate", sessionID: "f3", callID: "d", args: { route: "spread", subtasks: [{}] } }, d);
    expect(d.output).toContain("could not verify placement");
  });
  it("small_model default is logged as config_default_applied", async () => {
    const o = opts();
    const h = createHooks(o);
    const cfg: any = {};
    await h.config!(cfg);
    expect(lines(o.dispatchLog).some((e) => e.event === "config_default_applied" && e.key === "small_model")).toBe(true);
  });
  it("child sessions get no read-counter nudge and no heartbeat", async () => {
    const o = opts();
    const h = createHooks(o);
    await h.event!({ event: { type: "session.created", properties: { info: { id: "child-1", parentID: "parent-1" } } } } as any);
    for (let i = 0; i < 15; i++) {
      const out = { title: "", output: "x", metadata: {} };
      await h["tool.execute.after"]!({ tool: "read", sessionID: "child-1", callID: "r" + i, args: {} }, out);
      expect(out.output).toBe("x");
    }
    expect(lines(o.dispatchLog).filter((e) => e.event === "session").length).toBe(0);
  });
  it("session.deleted prunes state; dispose clears everything", async () => {
    const h = createHooks(opts());
    await h.event!({ event: { type: "session.created", properties: { info: { id: "p1" } } } } as any);
    expect(h._state.has("p1")).toBe(true);
    await h.event!({ event: { type: "session.deleted", properties: { info: { id: "p1" } } } } as any);
    expect(h._state.has("p1")).toBe(false);
    await h.event!({ event: { type: "session.created", properties: { info: { id: "p2" } } } } as any);
    await h.dispose!();
    expect(h._state.size).toBe(0);
  });
  it("event hook survives a nullish argument (fail-open, no rejection)", async () => {
    const h = createHooks(opts());
    await expect(h.event!(undefined as any)).resolves.toBeUndefined();
  });
  it("malformed env options are surfaced in the status tool diagnostics", async () => {
    process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS = "{not json";
    const hooks: any = await createLocalOffloadHooks({ dispatchLog: tmpLog() });
    delete process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS;
    const res = JSON.parse((await hooks.tool.offload_plugin_status.execute({}, { sessionID: "none" } as any)) as string);
    expect(res.diagnostics.envOptionsError).toContain("OPENCODE_LOCAL_OFFLOAD_OPTIONS ignored");
    expect(typeof res.diagnostics.instrument.failures).toBe("number");
  });
  it("offload agent prompt and protocol name only prefixed, existing harness tools", async () => {
    // "all" is the mode whose protocol names every harness tool; tier1 is covered separately.
    const h = createHooks(opts({ primaryTools: "all" }));
    const cfg: any = {};
    await h.config!(cfg);
    const prompt: string = cfg.agent.offload.prompt;
    expect(prompt).toContain("harness_offload_vqa");
    expect(prompt).not.toMatch(/(^|[^_])offload_vqa/);
    const out = { system: [] as string[] };
    await h["experimental.chat.system.transform"]!({ model: {} as any }, out);
    for (const name of ["offload_status", "offload_summarize", "offload_classify", "offload_extract", "offload_triage", "offload_vqa", "offload_ocr", "offload_transcribe", "offload_extract_image", "offload_assess_image", "offload_video_describe", "offload_generate_image", "offload_edit_image", "offload_inpaint_image", "offload_upscale_image", "offload_generate_video", "offload_generate_audio", "offload_generate_svg", "offload_run_graph", "offload_run_template", "offload_media", "offload_nim", "agent_run", "agent_delegate"]) {
      expect(out.system[0]).toContain(`harness_${name}`);
    }
  });
  it("readonly_spawn n counts read-only spawns, independent of rerouting", async () => {
    const o = opts({ routeReadOnlyTasks: false });
    const h = createHooks(o);
    for (const id of ["a", "b"]) {
      await h["tool.execute.before"]!({ tool: "task", sessionID: "n1", callID: id }, { args: { description: "Doc sweep", prompt: "read the files under docs and list every decision.", subagent_type: "general" } });
    }
    const ns = lines(o.dispatchLog).filter((e) => e.event === "readonly_spawn").map((e) => e.n);
    expect(ns).toEqual([1, 2]);
  });
});

describe("delegate digest", () => {
  it("names a local-only deal", () => {
    const d = delegateDigest('prefix text {"summary":{"infrastructure":2},"results":[{"placement":"route=spread: no eligible remote — local (...)","deferred":true},{"placement":"local","deferred":true}]}');
    expect(d).toContain("2 local, 0 remote");
    expect(d).toContain("did NOT land");
    expect(d).toContain("infrastructure=2");
    expect(d).toContain("2 contract(s) deferred");
  });
  it("returns null on non-JSON", () => expect(delegateDigest("no json here")).toBeNull());

  // ADR 0078: a route local or remote without a pin_reason is a hint, and every result of such a call opens its placement with
  // a clause naming the route the caller hinted. The word "local" in it (or in the reason behind it) says nothing about where
  // the result ran.
  const results = (...placements: string[]) => JSON.stringify({ summary: { infrastructure: 0 }, results: placements.map((placement) => ({ placement })) });
  const spent = "; route=auto → node-a (headroom); the idle local seat's run-cap line is spent by this deal (4 of 4 free slot(s) dealt; 4 run(s) registered on seat s, cap 4)";
  it("counts a local hint that was placed on nodes as remote, whatever the clause and the reason say", () => {
    const d = delegateDigest(results("route=local was a hint (no pin_reason), overridden: placed on node-a" + spent, "route=local was a hint (no pin_reason), overridden: placed on node-b" + spent));
    expect(d).toContain("0 local, 2 remote of 2");
    expect(d).toContain("pair landed");
    expect(d).not.toContain("did NOT land");
  });
  it("counts the seat's share of a local hint as local and the rest as remote", () => {
    const d = delegateDigest(results("route=local was a hint (no pin_reason), honoured: placed on the local seat; local idle", "route=local was a hint (no pin_reason), overridden: placed on node-a" + spent));
    expect(d).toContain("1 local, 1 remote of 2");
    expect(d).toContain("pair landed");
  });
  it("counts a remote hint that fell back to the seat as local, and says the pair did not land", () => {
    const fell = "route=remote was a hint (no pin_reason), overridden: placed on the local seat; no eligible remote — nothing answered (a remote hint falls back to the local seat)";
    const d = delegateDigest(results(fell, fell));
    expect(d).toContain("2 local, 0 remote of 2");
    expect(d).toContain("did NOT land");
  });
  it("counts a remote hint honoured on a node as remote even when the node's name contains local", () => {
    const d = delegateDigest(results("route=remote was a hint (no pin_reason), honoured: placed on local-box; route=auto → local-box (headroom)"));
    expect(d).toContain("0 local, 1 remote of 1");
  });
  it("judges the reason behind a hint nothing ran as every placement is", () => {
    const d = delegateDigest(results("route=local was a hint (no pin_reason): placed as route=auto, and no node took it; capacity wait: no node had room within 2m0s", "route=remote was a hint (no pin_reason): placed remotes-first, and where it was running is not known; local seat busy"));
    expect(d).toContain("1 local, 1 remote of 2");
  });
  it("ranLocally reads a placement that opens with no hint clause as it always was", () => {
    for (const p of ["local", "local idle", "route=local forced", "route=spread → local (slot 1 of 2)", "retry on local after node-a failed_verification"]) expect(ranLocally(p)).toBe(true);
    for (const p of ["route=spread → node-c (slot 2 of 2)", "route=auto → node-a (headroom)", "", "capacity wait → node-a (room after 3s)"]) expect(ranLocally(p)).toBe(false);
  });

  // D-32: the result carries a typed where-it-ran (results[].ran_on, "local" or "node"), stamped by the delegator from the same
  // decision that writes the hint clause. The plugin reads it first and keeps the placement text for a result that has none (an
  // older node, or a result no seat ran). The placement below is the shape measured on real remote rows: it names a node and says
  // "local seat busy", so the text reading counted it as local.
  const misread = "route=spread → node-a (slot 1 of 1); local seat busy: 1 in flight";
  const wire = (...rs: Array<{ ran_on?: string; placement?: string; deferred?: boolean }>) => JSON.stringify({ summary: { infrastructure: 0 }, results: rs });
  it("ranLocally reads ran_on before the placement text", () => {
    expect(ranLocally({ ran_on: "node", placement: misread })).toBe(false);
    expect(ranLocally({ ran_on: "node", placement: "local" })).toBe(false);
    expect(ranLocally({ ran_on: "local", placement: "route=spread → node-c (slot 2 of 2)" })).toBe(true);
    expect(ranLocally({ ran_on: "local" })).toBe(true);
  });
  it("ranLocally keeps reading the placement text when ran_on is absent or a value it does not know", () => {
    expect(ranLocally({ placement: "route=spread → local (slot 1 of 2)" })).toBe(true);
    expect(ranLocally({ placement: "route=auto → node-a (headroom)" })).toBe(false);
    expect(ranLocally({ placement: misread })).toBe(true); // the old reading, unchanged for an older node
    expect(ranLocally({ ran_on: "somewhere-new", placement: "local idle" })).toBe(true);
    expect(ranLocally({})).toBe(false);
  });
  it("delegateDigest counts by ran_on when present", () => {
    const d = delegateDigest(wire({ ran_on: "node", placement: misread }));
    expect(d).toContain("0 local, 1 remote of 1");
    const pair = delegateDigest(wire({ ran_on: "local", placement: "route=spread → node-c (slot 1 of 2)" }, { ran_on: "node", placement: "route=spread → node-c (slot 2 of 2)" }));
    expect(pair).toContain("1 local, 1 remote of 2");
    expect(pair).toContain("pair landed");
  });
  it("delegateDigest reads a result from an older node (no ran_on) by its placement text, beside one that has it", () => {
    const d = delegateDigest(wire({ placement: "route=spread → local (slot 1 of 2)" }, { ran_on: "node", placement: misread }));
    expect(d).toContain("1 local, 1 remote of 2");
  });
  // A result no seat ran (a defer the delegator filed as unplaced) carries no ran_on, and its placement text ("... and no node took it")
  // names no seat, so reading the text counted it as a node's. It is neither local nor remote.
  const unplaced = { deferred: true, placement: "route=auto, and no node took it" };
  it("delegateDigest counts a deferred result with no ran_on as neither local nor remote, and does not call that a pair", () => {
    const d = delegateDigest(wire({ ran_on: "local", placement: "route=auto → local (headroom)" }, unplaced));
    expect(d).toContain("1 local, 0 remote of 2");
    expect(d).not.toContain("pair landed");
    expect(d).toContain("did NOT land");
    expect(d).toContain("1 contract(s) deferred");
  });
  it("delegateDigest does not say all local when the rest ran nowhere", () => {
    const d = delegateDigest(wire({ ran_on: "local", placement: "local" }, unplaced));
    expect(d).not.toContain("all local");
    expect(delegateDigest(wire({ ran_on: "local", placement: "local" }, { ran_on: "local", placement: "local" }))).toContain("all local");
  });
  it("delegateDigest keeps counting a deferred result a node answered (ran_on node) as remote, and a lone defer as no pair", () => {
    const d = delegateDigest(wire({ ran_on: "local", placement: "local" }, { ran_on: "node", deferred: true, placement: misread }));
    expect(d).toContain("1 local, 1 remote of 2");
    expect(delegateDigest(wire(unplaced))).toContain("0 local, 0 remote of 1.");
  });
  it("delegateDigest does not call a pair all-local when ran_on says a node ran it", () => {
    const d = delegateDigest(wire({ ran_on: "local", placement: "local" }, { ran_on: "node", placement: misread }));
    expect(d).not.toContain("did NOT land");
    expect(d).toContain("pair landed");
  });
});

describe("instrument", () => {
  it("is append-only (the Claude Code hooks own rotation) and counts writes", () => {
    const p = tmpLog();
    require("node:fs").writeFileSync(p, "x".repeat(1100 * 1024) + "\n");
    const stats = newInstrumentStats();
    expect(appendDispatchLog({ event: "session", sid: "t" }, p, stats)).toBe(true);
    const raw = readFileSync(p, "utf8");
    expect(raw.length).toBeGreaterThan(1100 * 1024); // nothing truncated
    expect(raw.trim().split("\n").pop()).toContain('"event":"session"');
    expect(stats.writes).toBe(1);
  });
  it("counts and reports a write failure without throwing", () => {
    const stats = newInstrumentStats();
    // a directory path cannot be appended to as a file
    expect(appendDispatchLog({ event: "session", sid: "t" }, tmpdir(), stats)).toBe(false);
    expect(stats.failures).toBe(1);
    expect(stats.lastError).toBeTruthy();
  });
});

describe("review round 2", () => {
  it("session.idle does NOT prune counters (idle is a per-turn status)", async () => {
    const h = createHooks(opts());
    await h.event!({ event: { type: "session.created", properties: { info: { id: "i1" } } } } as any);
    for (let i = 0; i < 5; i++) await h["tool.execute.after"]!({ tool: "read", sessionID: "i1", callID: "r" + i, args: {} }, { title: "", output: "x", metadata: {} });
    await h.event!({ event: { type: "session.idle", properties: { sessionID: "i1" } } } as any);
    expect(h._state.get("i1")?.reads).toBe(5);
  });
  it("taskFailed: only opencode's failure envelope, not a quoted Error: line in a real answer", () => {
    expect(taskFailed("Error: Subagent failed (task_id: ses_x): The user rejected permission to use this specific tool call.")).toBe(true);
    expect(taskFailed("Tool execution failed: model not served")).toBe(true);
    expect(taskFailed("Error: disk full at line 42 (quoted from app.log). No other errors found in the scan.")).toBe(false);
    expect(taskFailed("No errors found; 3 warnings listed below.")).toBe(false);
  });
  it("taskEscalated: marker or first-person only, never third-person prose", () => {
    expect(taskEscalated("Findings...\n[needs-primary] the upstream version check requires the web.")).toBe(true);
    expect(taskEscalated("I cannot complete the last step read-only; it needs the primary agent to edit the file.")).toBe(true);
    expect(taskEscalated("This leg needs the web to confirm the upstream version.")).toBe(true);
    expect(taskEscalated("The orders table needs the primary index rebuilt after migration.")).toBe(false);
    expect(taskEscalated("This cron job needs to run nightly at 2am per the crontab entry found.")).toBe(false);
    expect(taskEscalated("the script needs write access to /var/log per its manifest.")).toBe(false);
  });
  it("diagnostics and instrument stats are per plugin instance", async () => {
    process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS = "{bad";
    const a: any = await createLocalOffloadHooks({ dispatchLog: tmpLog() });
    delete process.env.OPENCODE_LOCAL_OFFLOAD_OPTIONS;
    const b: any = await createLocalOffloadHooks({ dispatchLog: tmpdir() }); // log path is a dir → writes fail
    await b.event({ event: { type: "session.created", properties: { info: { id: "zz" } } } });
    const ra = JSON.parse(await a.tool.offload_plugin_status.execute({}, { sessionID: "n" }));
    const rb = JSON.parse(await b.tool.offload_plugin_status.execute({}, { sessionID: "n" }));
    expect(ra.diagnostics.envOptionsError).toContain("ignored");
    expect(rb.diagnostics.envOptionsError).toBeNull();
    expect(ra.diagnostics.instrument.failures).toBe(0);
    expect(rb.diagnostics.instrument.failures).toBe(1);
  });
});

// Primary-agent tool exposure. opencode sends EVERY enabled MCP tool schema up front (it has
// no deferred tool search), so the harness's ~25 tools cost a 64k local primary ~18k tokens
// on every session before the first message. Measured on opencode 1.18.31 with this very
// permission shape: all tools 30,856 -> tier-1 only 12,528 -> no harness MCP 11,661.
// Everything beyond Tier 1 stays reachable through the offload subagent.
describe("primary tool exposure (tier1)", () => {
  const TIER1 = ["offload_summarize", "offload_classify", "offload_extract", "offload_triage"];

  it("defaults to tier1", () => {
    expect(DEFAULTS.primaryTools).toBe("tier1");
  });

  it("tier1 denies the harness prefix for the primary and allows exactly the four Tier-1 tools", async () => {
    const h = createHooks(opts());
    const cfg: any = {};
    await h.config!(cfg);
    expect(cfg.permission["harness_*"]).toBe("deny");
    for (const t of TIER1) expect(cfg.permission[`harness_${t}`]).toBe("allow");
    // the broad deny must precede the specific allows: opencode applies them in order
    const keys = Object.keys(cfg.permission);
    for (const t of TIER1) expect(keys.indexOf(`harness_${t}`)).toBeGreaterThan(keys.indexOf("harness_*"));
  });

  // offloadTools "all": the offload subagent keeps the WHOLE harness (the recon split is covered
  // in context-diet.test.ts).
  it("tier1 + offloadTools all keeps every harness tool on the offload subagent", async () => {
    const h = createHooks(opts({ offloadTools: "all" }));
    const cfg: any = {};
    await h.config!(cfg);
    expect(cfg.agent.offload.permission["harness_*"]).toBe("allow");
  });

  it("tier1 + offloadTools all also opens the harness on a user-defined offload agent it did not create", async () => {
    const h = createHooks(opts({ offloadTools: "all" }));
    const cfg: any = { agent: { offload: { mode: "subagent", permission: { edit: "deny" } } } };
    await h.config!(cfg);
    expect(cfg.agent.offload.permission["harness_*"]).toBe("allow");
    expect(cfg.agent.offload.permission.edit).toBe("deny"); // user keys untouched
  });

  it("tier1 never overrides a permission the user set", async () => {
    const h = createHooks(opts());
    const cfg: any = { permission: { "harness_*": "allow", harness_offload_triage: "ask" } };
    await h.config!(cfg);
    expect(cfg.permission["harness_*"]).toBe("allow");
    expect(cfg.permission.harness_offload_triage).toBe("ask");
  });

  it("all leaves permissions exactly as the user had them", async () => {
    const h = createHooks(opts({ primaryTools: "all" }));
    const cfg: any = {};
    await h.config!(cfg);
    expect(cfg.permission).toBeUndefined();
  });

  it("tier1 protocol names only the Tier-1 tools and routes the rest to the offload subagent", async () => {
    const h = createHooks(opts());
    const out: any = { system: [] };
    await (h as any)["experimental.chat.system.transform"]({}, out);
    const text = out.system.join("\n");
    for (const t of TIER1) expect(text).toContain(`harness_${t}`);
    for (const hidden of ["harness_agent_delegate", "harness_agent_run", "harness_offload_vqa", "harness_offload_research"])
      expect(text).not.toContain(hidden); // the primary cannot see these; never tell it to call them
    expect(text).toContain('subagent_type "offload"');
  });

  // Compared against FIXED expectations, not against protocolText() itself: comparing the
  // function to itself can never fail (a mutation changes both sides equally).
  it("all mode keeps the full three-lane protocol and differs from tier1", async () => {
    const { protocolText } = await import("../src/protocol.ts");
    const all = protocolText("harness", "offload", "all");
    expect(all.startsWith("# local-offload harness — three-lane dispatch (house protocol, always on)")).toBe(true);
    for (const t of ["agent_delegate", "agent_run", "offload_vqa", "offload_research", "offload_status"])
      expect(all).toContain(`harness_${t}`);
    expect(all).toContain('route:"spread"');
    expect(all).not.toBe(protocolText("harness", "offload", "tier1"));
  });
});

// Review finding on this PR: the protocol was tier1-aware, but two OTHER strings the plugin
// shows the primary (the read nudge, the task-tool description addendum) still named
// harness_agent_run / harness_agent_delegate / harness_offload_ask -- tools a tier1 primary
// cannot see. This guard scans EVERY surface the plugin writes toward the primary, so a new
// string cannot reintroduce the class.
describe("tier1: nothing the primary reads names a tool it cannot see", () => {
  const TIER1 = new Set(["harness_offload_summarize", "harness_offload_classify", "harness_offload_extract", "harness_offload_triage"]);
  const hiddenNames = (text: string) => (text.match(/harness_[a-z_]+/g) ?? []).filter((n) => !TIER1.has(n));

  async function primarySurfaces(primaryTools: "tier1" | "all") {
    const h = createHooks(opts({ primaryTools }));
    const sys = { system: [] as string[] };
    await h["experimental.chat.system.transform"]!({ model: {} as any }, sys);
    const task = { description: "Launch a subagent.", parameters: {} };
    await h["tool.definition"]!({ toolID: "task" }, task);
    let nudge = "";
    for (let i = 0; i < 12; i++) {
      const out = { title: "", output: "x", metadata: {} };
      await h["tool.execute.after"]!({ tool: "read", sessionID: "g1", callID: "r" + i, args: {} }, out);
      nudge += out.output;
    }
    expect(nudge).toContain("[offload] 12 file reads"); // the nudge really fired
    return { protocol: sys.system.join("\n"), task: task.description, nudge };
  }

  it("tier1: protocol, task description and read nudge name only Tier-1 tools", async () => {
    const s = await primarySurfaces("tier1");
    for (const [surface, text] of Object.entries(s)) expect({ surface, hidden: hiddenNames(text) }).toEqual({ surface, hidden: [] });
    expect(s.nudge).toContain('subagent_type "offload"');
    expect(s.task).toContain('subagent_type "offload"');
  });

  it("all: the same surfaces still name the full harness (control arm)", async () => {
    const s = await primarySurfaces("all");
    expect(s.nudge).toContain("harness_agent_run");
    expect(s.task).toContain("harness_agent_delegate");
  });
});
