// The plan-time surface: injected into every turn's system prompt via
// experimental.chat.system.transform. Claude Code has no equivalent lever — its rule file
// sits in the cached prefix and its hooks fire after a parallel burst is already composed.
// Here the protocol is present in the generation that composes the dispatch. Kept compact:
// this text is paid every turn.
// Both protocol variants carry this marker; the system transform de-duplicates on it. A variant
// without it was injected twice per turn (caught by "injects the protocol once").
export const PROTOCOL_MARKER = "(house protocol, always on)";

export function protocolText(mcp: string, offloadAgent: string, primaryTools: "tier1" | "all" = "all", offloadTools: "recon" | "all" = "all"): string {
  const t = (name: string) => `${mcp}_${name}`;
  if (primaryTools === "tier1") return tier1ProtocolText(mcp, offloadAgent, offloadTools);
  return [
    `# local-offload harness — three-lane dispatch (house protocol, always on)`,
    `Free local lanes are wired as MCP tools (prefix \`${mcp}_\`, reachable directly or via Code Mode) and as the \`${offloadAgent}\` subagent. UNDER-use is the measured failure mode; use them by default.`,
    `At every 2+-subagent moment, BEFORE composing any subagent/task call:`,
    `1. Partition legs. DELEGABLE = read-only over local files, bounded (≲6 named files), answer fits a flat schema. PRIMARY-ONLY only via a NAMED exception on that leg: needs authenticated browser/judgment · writes/executes · review, design, architecture · over seat capacity. "It's research, it all needs web" is the recorded failure pattern.`,
    `2. Check \`${t("offload_status")} {section:"brief"}\` when unsure what is idle. When a local flagship seat is warm, prefer FREE FLEET nodes for harness legs: ≥2 delegable legs → ONE \`${t("agent_delegate")}\` call with route:"spread" (or route:"remote" to avoid evicting the active local seat); 1 leg → \`${t("offload_ask")}\` (cheapest, named files + question) or \`${t("agent_run")}\`. Hand seats FILES (context_paths / named paths), never a search problem. Read-only subagent legs may also be sent as subagent_type "${offloadAgent}" (free local seat).`,
    `3. Issue the spread/remote call and any primary-only subagent calls in the SAME message — all lanes run concurrently.`,
    `4. Verify the pair landed: read results[].placement / reason (and retried_on); a contract with no output_schema or over-size silently deals local. summary.infrastructure>0 = broken node, not model failure. {deferred:true} is normal — do the leg yourself.`,
    `Tier 1 (mechanical text, single shot): ${t("offload_summarize")} · ${t("offload_classify")} · ${t("offload_extract")} · ${t("offload_triage")}. Vision: ${t("offload_vqa")} · ${t("offload_ocr")} · ${t("offload_transcribe")} · ${t("offload_extract_image")} · ${t("offload_assess_image")} · ${t("offload_video_describe")}. Media: ${t("offload_generate_image")} · ${t("offload_edit_image")} · ${t("offload_inpaint_image")} · ${t("offload_upscale_image")} · ${t("offload_generate_video")} · ${t("offload_generate_audio")} · ${t("offload_generate_svg")} · ${t("offload_run_graph")} · ${t("offload_run_template")} · ${t("offload_media")} (generic media entry). Web/Browse: ${t("offload_research")} · ${t("offload_browse")}. Roster/health: ${t("offload_status")} {section:"brief"}. Cloud (only remote surface, opt-in): ${t("offload_nim")}.`,
    `Contract checklist for ${t("agent_delegate")}: self-contained goal · context_paths under read_root · output_schema (flat properties map, REQUIRED for a remote seat) · acceptance that tests CONTENT (contains:/regex:/min_items:), never nonempty: alone · route:"spread" for 2+, route:"remote" to protect the warm flagship seat, auto for 1.`,
    `Web research is a harness lane too: \`${t("offload_research")}\` {goal, urls≤12} fetches public pages DELEGATOR-side and the seats digest them (route spread), and \`${t("offload_browse")}\` drives the dedicated agent browser for interactive pages. Search for URLs, then hand them over — "needs the web" is not a reason for a cloud subagent.`,
    `Measured limits: keep judgment, brand/voice and architecture here; offload the READING, keep the DECIDING. A local seat's output is not load-bearing until you spot-check the consequential parts.`,
  ].join("\n");
}

export function taskDescriptionAddendum(offloadAgent: string, mcp: string, primaryTools: "tier1" | "all" = "all", offloadTools: "recon" | "all" = "all"): string {
  if (primaryTools === "tier1") {
    // The primary cannot call agent_delegate in tier1; several legs = several offload task calls.
    if (offloadTools === "recon") {
      return `\n\nOFFLOAD ROUTE: read-only legs (recon, sweep, digest, extract, inventory, audit over LOCAL files) belong on subagent_type "${offloadAgent}" — a free local seat with the harness's read-and-digest lanes. Media legs (generate or edit images, video or audio; transcribe or describe audio/video) belong on subagent_type "${offloadAgent}-media". Several such legs: issue them as separate task calls in the SAME message. Keep judgment/web/write legs on the default agent.`;
    }
    return `\n\nOFFLOAD ROUTE: read-only legs (recon, sweep, digest, extract, inventory, audit over LOCAL files) belong on subagent_type "${offloadAgent}" — a free local seat that holds the whole harness. Several such legs: issue them as separate "${offloadAgent}" task calls in the SAME message. Keep judgment/web/write legs on the default agent.`;
  }
  return `\n\nOFFLOAD ROUTE: read-only legs (recon, sweep, digest, extract, inventory, audit over LOCAL files) belong on subagent_type "${offloadAgent}" — a free local seat with the ${mcp}_* harness tools; two or more such legs are better as ONE ${mcp}_agent_delegate route:"spread" call. Keep judgment/web/write legs on the default agent.`;
}

// Tier-1 mode: the primary sees only the four mechanical-text tools, so it must never be told
// to call a tool it cannot see. Everything else is reached by handing a task leg to an offload
// subagent. Shorter than the full text: it is paid every turn. With offloadTools "recon" the
// harness is split across two subagents, so the text says which legs go where — still naming no
// harness tool the primary cannot see.
function tier1ProtocolText(mcp: string, offloadAgent: string, offloadTools: "recon" | "all" = "all"): string {
  const t = (name: string) => `${mcp}_${name}`;
  const route =
    offloadTools === "recon"
      ? [
          `Everything else — multi-file recon, digests, audits, extraction over local files, image OCR/VQA, web research over given URLs, roster/health — goes to the local offload seat: issue a task call with subagent_type "${offloadAgent}" and hand it NAMED FILES and one bounded question. It holds the harness's read-and-digest lanes (agent_delegate, agent_run, research).`,
          `Media — generate or edit images, video or audio; transcribe or describe audio/video; image detection; the opt-in NIM surface — goes to task subagent_type "${offloadAgent}-media" (same local seat, the media tools).`,
        ]
      : [
          `Everything else — multi-file recon, digests, audits, extraction over local files, vision, media, web research over given URLs, roster/health — goes to the local offload seat: issue a task call with subagent_type "${offloadAgent}" and hand it NAMED FILES and one bounded question. It holds the whole harness (agent_delegate, agent_run, vision, media, research).`,
        ];
  return [
    `# local-offload harness — dispatch (house protocol, always on)`,
    `Free local lanes. UNDER-use is the measured failure mode; use them by default.`,
    `Direct (single-shot mechanical text): ${t("offload_summarize")} · ${t("offload_classify")} · ${t("offload_extract")} · ${t("offload_triage")}.`,
    ...route,
    `Several independent read-only legs: issue them as separate "${offloadAgent}" task calls in the SAME message so they run concurrently.`,
    `Keep here: judgment, design, review, writes, commands. A local seat's output is not load-bearing until you spot-check the consequential parts.`,
  ].join("\n");
}
