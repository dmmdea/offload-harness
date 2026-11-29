"""Harness-owned ComfyUI nodes for the card-only (multicard) Wan 2.2, LTX-2.5, image and edit placements.

ComfyUI loads this folder through render/comfyui-ext/extra_model_paths.yaml (its `custom_nodes` key),
which render/wan-multicard.mjs passes with --extra-model-paths-config. It is never copied into the
shared install. Six parts:

1. A READ-ONLY safetensors reader, active only when the harness sets OFFLOAD_RO_LOAD=1 in the
   ComfyUI process. Stock ComfyUI (dynamic VRAM off, which --gpu-only implies) opens a safetensors file
   through safe_open, which maps it copy-on-write; Windows charges that mapping to system commit in
   full at map time (measured: +13.3 GiB for one 13.3 GiB Wan expert). The same file mapped read-only
   charges nothing, and its pages are clean file pages the OS can drop. The reader returns tensors
   backed by that read-only map and is otherwise a drop-in for comfy.utils.load_torch_file on a CPU load
   of a .safetensors file; every other load goes to the original function. If the reader cannot be
   installed this module raises, so ComfyUI reports the pack as failed and the runner's node check
   (verifyMulticardPack in render/comfy-video.mjs, asked under every decode) stops the run before any
   GPU work (a placement that would silently charge 15 GiB per expert).
   ASSUMPTION, not a guarantee: nothing writes into a loaded weight in place on this path. The map is
   read-only, so such a write would not corrupt the file: it would crash ComfyUI with a Windows access
   violation. None exists on the Wan load path read at ComfyUI 0.38.0 (under --gpu-only the weights are
   copied to the card, not assigned in place) and the runs made so far wrote none.
   With the reader, and under the same OFFLOAD_RO_LOAD=1, a diffusion model whose every tensor is a plain
   float (bf16, fp16, fp32) and that names no operations of its own is built with ComfyUI's mixed-precision
   layers and an empty quantization config. Stock ComfyUI builds such a model with real weight tensors and,
   under --gpu-only, moves it whole to the offload card (cuda:0) before DisTorch2 splits it
   (comfy.sd.load_diffusion_model_state_dict: model.to(offload_device)), so a DiT bigger than one card runs
   out of memory there (krea2 bf16, 24.48 GiB, on a 15.9 GiB card, 2026-10-20). The mixed-precision layers
   create no weight until the load, and then take the file's tensor as it is (comfy/ops.py,
   _load_quantized_module, a layer with no quantization entry), so the model is built empty, filled from the
   read-only map without a copy, and its blocks reach the cards only through DisTorch2's allocation. That is
   the path every unquantized layer of an fp8mixed checkpoint already takes (the 2511 edit). A GGUF or
   quantized checkpoint (its loader passes its own operations, or the file carries a quantization marker)
   keeps ComfyUI's own path. Here the loaded weights ARE the read-only map until DisTorch2 copies them to a
   card, so the assumption above covers this path too.

2. OffloadFreeForDecode, a pass-through LATENT node that sits between the last sampler and a plain
   VAEDecode. With --gpu-only the offload device IS the card, so ComfyUI's own "unload" frees
   nothing; the experts leave the cards when the last Python reference to their model patchers goes,
   which is when the sampler that used them completes (--cache-none drops its inputs). This node makes
   that certain and visible: it saves the latent first (optional), collects garbage, returns every
   card's cached blocks to the driver, reports each card's memory, and refuses to continue when the
   decode card cannot hold a plain decode, because ComfyUI would then retry the decode tiled with its
   own temporal chunking and the clip would carry the seam the plain decode exists to avoid. With
   `check` false (the LTX-2.5 graph, whose VAEDecodeTiled is sized by its tiles, not by the whole
   latent) it frees the cards and reports them without that test.

3. OffloadCLIPLoaderDisTorch2, the DisTorch2 text-encoder loader for an encoder that is bigger than one card
   (the 16.33 GiB bf16 Qwen3-VL-8B of qwen-image-2.1). ComfyUI-MultiGPU's own CLIPLoaderDisTorch2MultiGPU
   cannot load it card-only: under --gpu-only ComfyUI builds the whole encoder on the text-encoder card
   (comfy.sd.CLIP.__init__ asks text_encoder_initial_device, which answers the load device when the
   load and offload devices are the same card) and only then does the DisTorch2 allocation apply, so the
   build runs out of memory on a 15.9 GiB card. Building it on the CPU instead is no answer on a 16 GB host:
   the stock build allocates every weight there (torch.empty), then copies the file into it
   (load_state_dict without assign), and the 16.33 GiB encoder ran the 14.8 GiB node-i out of memory
   (anon-rss 13.77 GB, 2026-11-07). So this node runs the stock loader with two answers changed for the length of
   the call. The encoder is built on torch's `meta` device, which allocates nothing. Its weights are then taken by
   assignment, so the parameters ARE the read-only map's tensors (OFFLOAD_RO_LOAD=1) and no host copy exists. The
   node places the encoder at once through DisTorch2's own load path, block by block, onto the cards its
   allocation string names, so weights go from the file's pages to a card. It refuses before any card is
   touched when a tensor got no weight from the file or when a weight sits in anonymous host memory, and after
   the placement when a weight is left in host RAM. That path is for a plain-float encoder (bf16, fp16, fp32, no
   quantization marker), which every image and edit recipe row names. A quantized encoder (the LTX-2.5 int8
   convrot Gemma) loads through ComfyUI's own quantized layers, which this path was never measured with, so it keeps
   the build this node always made: on the CPU from the read-only map, placed at once, and the host-weight check
   after the placement. A plain file whose tensors are not the read-only map's is refused (OFFLOAD-TE-NOMAP).

4. OffloadFreeAfterEncode, a pass-through of the positive and negative CONDITIONING that takes the text
   encoder off every card (the LTX-2.5 card-only graph: the 14.3 GiB Gemma encoder and the 20 GiB int8 DiT do
   not fit the two cards together, and the DiT is placed at the first sampler). Under --gpu-only ComfyUI's
   own unload frees nothing (its offload device IS the card), so the node does it itself: it drops the
   encoder from comfy.model_management.current_loaded_models without going through model_unload (which would
   move the weights to the offload device, the card), replaces every parameter and buffer that sits on a
   card with an empty CPU tensor, returns the cached blocks to the driver, reports each card's memory before
   and after, and raises OFFLOAD-TE-STILL-RESIDENT if any of the encoder's tensors is still on a CUDA device.
   The CLIP is spent after it. The harness loads this pack with --cache-none, so the next prompt builds and
   places the encoder again from the read-only map.

5. An eviction guard for a model placed across cards, under the same OFFLOAD_RO_LOAD=1 and only with
   --gpu-only. ComfyUI frees room for a new load by "unloading" the models on its device
   (comfy.model_management.free_memory; with --disable-smart-memory it unloads every one of them, whatever
   the need), and its unload moves the model to its offload device, which under --gpu-only IS a card. For a
   DisTorch2 split that gathers the whole model onto one card: the 20 GiB LTX-2.5 DiT, still needed by the
   second sampler, was pulled onto the 15.9 GiB compute card when the latent upsampler loaded, and the run
   ran out of memory there (2026-10-20). So LoadedModel.model_unload refuses, for a model whose weights
   span a card other than its offload device: the model stays where its allocation put it, the new load
   takes the room that is free, and the model leaves the cards when its last reference goes (--cache-none),
   as it always did. A model wholly on its offload card, and a dead one, take ComfyUI's own path.

6. OffloadVAEDecodeTiledOnCards, the tiled decode of a video clip whose frames do not fit beside the VAE.
   Under --gpu-only ComfyUI's VAEDecodeTiled builds the whole clip's frames, and a one-channel weight map
   beside them, on the VAE's card (comfy.utils.tiled_scale_multidim: 16 bytes per pixel per frame as
   float32), which is 15.0 GiB for 481 frames of 1920x1088: more than a 16 GiB card holds beside the VAE,
   and the same in system RAM without --gpu-only. This node cuts the same temporal tiles the stock node
   cuts, decodes one at a time with the VAE's own tiled decode (so the spatial tiles and their blend are
   ComfyUI's), and adds each, under the stock temporal feather, into a frame buffer on the card it is given
   (`frames_device`: the compute card, which the DiT has left by then). One temporal tile's frames are all
   that ever sit beside the VAE. The writer after it (ComfyUI's SaveVideo) reads the frames from the card
   one at a time, so the clip is never whole in system RAM. It refuses a clip whose frames the card cannot
   hold (OFFLOAD-DECODE-NOFIT) instead of falling back to system RAM. The result differs from the stock
   node's only in where the clamp to [0, 1] falls (per tile here, after the blend there).
"""
import gc
import json
import logging
import mmap
import os
import struct
import time
import warnings

GIB = 1024 ** 3
# A plain Wan VAE decode of the film latent measured +10.0 GiB against ComfyUI's own estimate of 12.0
# GiB (83 %); the node refuses only below this share of the estimate, never on the estimate itself.
DECODE_SHARE_OF_ESTIMATE = 0.85
# Used when the VAE gives no estimate (a graph that wires no VAE in).
DECODE_FALLBACK_GIB = 10.2

def _say(message):
    # ComfyUI's console goes to the harness's log file; one prefix makes every line findable.
    logging.info("[offload_multicard] %s", message)


# ---------------------------------------------------------------------------------------------
# 1. the read-only safetensors reader
# ---------------------------------------------------------------------------------------------

def _install_readonly_loader():
    import torch
    import comfy.utils as cu
    import comfy.storage

    original = cu.load_torch_file

    def read_only(path):
        shown = os.path.basename(str(path))
        # the map keeps its own duplicate of the file handle (CPython's mmap does on Windows and POSIX alike), so the file object is closed here
        with open(path, "rb") as handle:
            mapped = mmap.mmap(handle.fileno(), 0, access=mmap.ACCESS_READ)
        view = memoryview(mapped)
        try:
            (header_len,) = struct.unpack("<Q", view[:8])
            header = json.loads(bytes(view[8:8 + header_len]).decode("utf-8"))
            base = 8 + header_len
            metadata = header.pop("__metadata__", {})
            data_size = len(mapped) - base
            plan = []
            for name, info in header.items():
                start, end = info["data_offsets"]
                dtype = cu._TYPES[info["dtype"]]
                if start != end:
                    # upstream's reader checks the header against the file; this one says the same in words, because torch's own error for
                    # a short buffer ("shape '[3]' is invalid for input of size 1") names neither the file nor the tensor
                    if start < 0 or end < start or end > data_size:
                        raise ValueError(f"{shown}: tensor {name!r} needs bytes {start}:{end} of the data section but the file holds only "
                                         f"{data_size} bytes after its header (truncated file?)")
                    count = 1
                    for dim in info["shape"]:
                        count *= dim
                    want = count * torch.empty(0, dtype=dtype).element_size()
                    if end - start != want:
                        raise ValueError(f"{shown}: tensor {name!r} has shape {info['shape']} ({want} bytes as {info['dtype']}) "
                                         f"but its data_offsets cover {end - start} bytes: not a valid safetensors file")
                plan.append((name, info, start, end, dtype))
        except BaseException:
            # nothing is cut from the map yet, so it can be closed here instead of waiting for the collector
            view.release()
            mapped.close()
            raise
        state = {}
        for name, info, start, end, dtype in plan:
            if start == end:
                state[name] = torch.empty(info["shape"], dtype=dtype)
                continue
            with warnings.catch_warnings():
                # the map is read-only on purpose; nothing writes into a loaded weight in place
                warnings.filterwarnings("ignore", message="The given buffer is not writable")
                tensor = torch.frombuffer(view[base + start: base + end], dtype=dtype).view(info["shape"])
            # the mapping lives exactly as long as any tensor cut from it
            setattr(tensor.untyped_storage(), "_offload_ro_refs", (mapped, view))
            state[name] = tensor
        _say(f"read-only map of {shown}: {len(state)} tensors, {len(mapped) / GIB:.2f} GiB")
        return state, metadata

    def load_torch_file(ckpt, safe_load=False, device=None, return_metadata=False):
        on_cpu = device is None or getattr(device, "type", "cpu") == "cpu"
        if on_cpu and str(ckpt).lower().endswith((".safetensors", ".sft")):
            state, metadata = read_only(ckpt)
            comfy.storage.annotate_state_dict(state, ckpt)
            return (state, metadata) if return_metadata else state
        return original(ckpt, safe_load=safe_load, device=device, return_metadata=return_metadata)

    cu.load_torch_file = load_torch_file
    _say("read-only safetensors reader installed (a safetensors file is mapped read-only, not copy-on-write)")


def _install_lazy_diffusion_build():
    import torch
    import comfy.ops
    import comfy.sd

    original = comfy.sd.load_diffusion_model_state_dict
    plain = (torch.bfloat16, torch.float16, torch.float32)

    def weight_dtype(sd, metadata):
        # the dtype holding most of the weight bytes, or None when a tensor is not a plain float or the file carries a quantization marker
        if metadata and "_quantization_metadata" in metadata:
            return None
        sizes = {}
        for name, tensor in sd.items():
            if name.endswith((".comfy_quant", "scaled_fp8")) or tensor.dtype not in plain:
                return None
            sizes[tensor.dtype] = sizes.get(tensor.dtype, 0) + tensor.numel() * tensor.element_size()
        return max(sizes, key=sizes.get) if sizes else None

    def load_diffusion_model_state_dict(sd, model_options={}, metadata=None, disable_dynamic=False):
        if model_options.get("custom_operations") is None:
            dtype = weight_dtype(sd, metadata)
            if dtype is not None:
                model_options = dict(model_options, custom_operations=comfy.ops.mixed_precision_ops({}, compute_dtype=dtype))
                _say(f"diffusion model built empty and filled from the map ({len(sd)} tensors, {dtype}), not built on the offload card")
        return original(sd, model_options=model_options, metadata=metadata, disable_dynamic=disable_dynamic)

    comfy.sd.load_diffusion_model_state_dict = load_diffusion_model_state_dict
    _say("lazy diffusion-model build installed (an unquantized DiT is built without weights and takes the read-only map's tensors)")


def _spans_other_cards(patcher):
    """True when the patcher's model is a DisTorch2 placement, or holds a tensor on a card other than its offload device."""
    offload = getattr(patcher, "offload_device", None)
    if getattr(offload, "type", None) != "cuda":
        return False
    model = getattr(patcher, "model", None)
    if model is None:
        return False
    if getattr(model, "_distorch_v2_meta", None) is not None:
        return True
    import itertools
    for tensor in itertools.chain(model.parameters(), model.buffers()):
        device = tensor.device
        if device.type == "cuda" and device.index != offload.index:
            return True
    return False


def _install_split_eviction_guard():
    import comfy.model_management as mm
    args = getattr(mm, "args", None)  # the parsed command line model_management imported (comfy.cli_args)
    if not getattr(args, "gpu_only", False):
        return
    stock = getattr(mm.LoadedModel, "model_unload", None)
    if stock is None:
        raise RuntimeError("offload_multicard: comfy.model_management.LoadedModel has no model_unload, so the split-model eviction guard cannot be installed")
    if getattr(stock, "_offload_split_guard", False):
        return

    def model_unload(self, memory_to_free=None, unpatch_weights=True):
        patcher = self.model
        if patcher is not None and _spans_other_cards(patcher):
            _say(f"kept {type(patcher.model).__name__} on its cards: under --gpu-only its offload device is {patcher.offload_device}, so an unload "
                 f"would gather the whole split model onto that one card; it leaves the cards when its last reference goes")
            return False
        return stock(self, memory_to_free, unpatch_weights)

    model_unload._offload_split_guard = True
    mm.LoadedModel.model_unload = model_unload
    _say("split-model eviction guard installed (a model placed across cards is never gathered onto its offload card)")


if os.environ.get("OFFLOAD_RO_LOAD") == "1":
    _install_readonly_loader()
    _install_lazy_diffusion_build()
    _install_split_eviction_guard()


# ---------------------------------------------------------------------------------------------
# 2. free the cards between the last sampler and a plain decode
# ---------------------------------------------------------------------------------------------

def _cards():
    import torch
    return list(range(torch.cuda.device_count())) if torch.cuda.is_available() else []


def _card_line(index):
    import torch
    free, total = torch.cuda.mem_get_info(index)
    return {
        "card": f"cuda:{index}",
        "free_gib": round(free / GIB, 2),
        "total_gib": round(total / GIB, 2),
        "torch_allocated_gib": round(torch.cuda.memory_allocated(index) / GIB, 2),
        "torch_reserved_gib": round(torch.cuda.memory_reserved(index) / GIB, 2),
    }


def _release_cards():
    import torch
    started = time.time()
    gc.collect()
    try:
        import comfy.model_management as mm
        mm.cleanup_models()
    except Exception as err:  # a missing helper must not stop the release itself
        _say(f"cleanup_models skipped: {err}")
    gc.collect()
    for index in _cards():
        with torch.cuda.device(index):
            torch.cuda.synchronize()
            torch.cuda.empty_cache()
            torch.cuda.ipc_collect()
    return time.time() - started


def _decode_need_gib(samples, vae):
    estimate = getattr(vae, "memory_used_decode", None) if vae is not None else None
    dtype = getattr(vae, "vae_dtype", None) if vae is not None else None
    if callable(estimate) and dtype is not None:
        try:
            return DECODE_SHARE_OF_ESTIMATE * float(estimate(samples["samples"].shape, dtype)) / GIB
        except Exception as err:
            _say(f"the VAE gave no decode estimate ({err}); using {DECODE_FALLBACK_GIB} GiB")
    return DECODE_FALLBACK_GIB


class OffloadFreeForDecode:
    """Pass-through LATENT. Saves the latent when `save_prefix` is set, frees every card, checks the decode card."""

    @classmethod
    def INPUT_TYPES(cls):
        return {
            "required": {"samples": ("LATENT",)},
            "optional": {"vae": ("VAE",), "save_prefix": ("STRING", {"default": ""}), "check": ("BOOLEAN", {"default": True})},
        }

    RETURN_TYPES = ("LATENT",)
    FUNCTION = "free"
    CATEGORY = "offload"

    def free(self, samples, vae=None, save_prefix="", check=True):
        ui = {}
        saved = ""
        if save_prefix:
            import nodes
            ui = nodes.SaveLatent().save(samples, save_prefix).get("ui", {})
            files = ui.get("latents") or []
            if files:
                first = files[0]
                saved = os.path.join(first.get("subfolder", ""), first["filename"])
                _say(f"latent saved to the output directory as {saved}")
        if not _cards():
            _say("no CUDA card is visible; nothing to free")
            return {"ui": ui, "result": (samples,)}

        before = [_card_line(i) for i in _cards()]
        seconds = _release_cards()
        after = [_card_line(i) for i in _cards()]
        _say(f"cards before the free: {json.dumps(before)}")
        _say(f"cards after the free ({seconds:.1f} s): {json.dumps(after)}")

        device = getattr(vae, "device", None)
        index = getattr(device, "index", None)
        if index is None:
            index = _cards()[0]
        free = next(c["free_gib"] for c in after if c["card"] == f"cuda:{index}")
        if not check:
            _say(f"cuda:{index} has {free:.2f} GiB free for the decode (no plain-decode check: a tiled decode is sized by its tiles)")
            return {"ui": ui, "result": (samples,)}
        need = _decode_need_gib(samples, vae)
        if free < need:
            where = f" The sampled latent is saved as {saved} in ComfyUI's output directory." if saved else ""
            raise RuntimeError(
                f"OFFLOAD-DECODE-NOFIT: cuda:{index} has {free:.2f} GiB free after the experts were released, "
                f"and a plain decode of this latent needs about {need:.2f} GiB. ComfyUI would retry the decode tiled "
                f"with its own temporal chunking, which can seam the clip, so the run stops here.{where} cards: {json.dumps(after)}"
            )
        _say(f"cuda:{index} has {free:.2f} GiB free for the plain decode (needs about {need:.2f} GiB)")
        return {"ui": ui, "result": (samples,)}


# ---------------------------------------------------------------------------------------------
# 3. a text encoder bigger than one card, built off the cards and placed block by block
# ---------------------------------------------------------------------------------------------

# Parameters and buffers that may stay on the CPU after the placement (a few small tensors DisTorch2's load list does not move); more than this
# is a weight left in host RAM and the node refuses.
HOST_WEIGHT_LIMIT_BYTES = 64 * 1024 ** 2


def _stock_clip_loader():
    # looked up when asked, never at import: ComfyUI loads the packs in no fixed order
    import nodes
    stock = nodes.NODE_CLASS_MAPPINGS.get("CLIPLoaderDisTorch2MultiGPU")
    if stock is None:
        raise RuntimeError("OFFLOAD-TE-NOPACK: ComfyUI has no CLIPLoaderDisTorch2MultiGPU (the ComfyUI-MultiGPU pack), which this node wraps")
    return stock


def _weight_bytes_by_device(module):
    # nbytes, not numel x element_size: a quantized weight (comfy_kitchen's QuantizedTensor) reports its logical dtype's element size, twice
    # an int8 weight's real storage, while its nbytes is the storage it holds
    totals = {}
    for tensor in list(module.parameters()) + list(module.buffers()):
        key = str(tensor.device)
        totals[key] = totals.get(key, 0) + tensor.nbytes
    return totals


def _gib_line(totals):
    return ", ".join(f"{name} {size / GIB:.2f} GiB" for name, size in sorted(totals.items())) or "no weights"


def _on_map(tensor):
    # a tensor cut from the read-only map (or a view of one, or a Parameter wrapping one) shares the storage the reader tagged
    return getattr(tensor.untyped_storage(), "_offload_ro_refs", None) is not None


def _named_tensors(module):
    return list(module.named_parameters()) + list(module.named_buffers())


def _encoder_file_verdict(state_dicts):
    """("plain", None) when every tensor of every state dict is a plain float in the read-only map; ("quantized", why) for a file with a
    quantization marker or a tensor that is not a plain float; ("unmapped", why) for a plain file whose tensors are not the map's."""
    import torch
    plain = (torch.bfloat16, torch.float16, torch.float32)
    unmapped = None
    for sd in state_dicts:
        for name, tensor in sd.items():
            if name.endswith((".comfy_quant", "scaled_fp8", ".weight_scale", ".scale_weight", ".input_scale", ".scale_input")):
                return "quantized", f"it carries a quantization marker ({name})"
            if tensor.dtype not in plain:
                return "quantized", f"its tensor {name} is {tensor.dtype}, not a plain float"
            if unmapped is None and tensor.nbytes > 0 and not _on_map(tensor):
                unmapped = (f"its tensor {name} is not a read-only map tensor (the harness sets OFFLOAD_RO_LOAD=1 for a card-only run; "
                            f"without the map the weights would be copied into host RAM)")
    return ("unmapped", unmapped) if unmapped else ("plain", None)


def _host_anon_bytes(module):
    # weight bytes held in host memory that is not the read-only map (a copy, or a tensor torch allocated)
    return sum(t.nbytes for _, t in _named_tensors(module) if t.device.type == "cpu" and t.nbytes > 0 and not _on_map(t))


def _check_filled(module, clip_name):
    meta = [name for name, t in _named_tensors(module) if t.is_meta]
    if meta:
        # load_state_dict runs with strict=False, so a key the file lacks is only logged; on a meta build it would stay a weightless tensor
        raise RuntimeError(f"OFFLOAD-TE-UNFILLED: {len(meta)} tensors of the text encoder {clip_name} got no weight from the file "
                           f"(e.g. {meta[:4]}); nothing was placed on a card")
    # a parameter whose file dtype differs from the dtype it was built with: stock ComfyUI casts it while copying, so this does too, if it is small
    cast = 0
    for module_ in module.modules():
        for name, param in list(module_.named_parameters(recurse=False)):
            want = getattr(module_, f"{name}_comfy_model_dtype", None)
            if want is not None and param.dtype != want:
                cast += param.nbytes
                if cast > HOST_WEIGHT_LIMIT_BYTES:
                    raise RuntimeError(f"OFFLOAD-TE-DTYPE: the text encoder {clip_name} stores {param.dtype} where it was built for {want} "
                                       f"(more than {HOST_WEIGHT_LIMIT_BYTES // 1024 ** 2} MiB of it); casting that would copy it into host RAM")
                param.data = param.data.to(want)
    anon = _host_anon_bytes(module)
    if anon > HOST_WEIGHT_LIMIT_BYTES:
        raise RuntimeError(f"OFFLOAD-TE-NOMAP: {anon / GIB:.2f} GiB of the text encoder {clip_name} sits in anonymous host memory, "
                           f"not in the read-only map; nothing was placed on a card")
    return cast


class OffloadCLIPLoaderDisTorch2:
    """CLIP loader. Builds the text encoder on `meta`, fills it from the read-only map, then places its blocks on the cards
    `expert_mode_allocations` names (DisTorch2). No weight is ever copied into host RAM."""

    @classmethod
    def INPUT_TYPES(cls):
        # the stock loader's own inputs (its `type` list follows the installed ComfyUI), without the two the allocation string makes moot
        stock = _stock_clip_loader().INPUT_TYPES()
        optional = {k: v for k, v in stock.get("optional", {}).items() if k not in ("virtual_vram_gb", "donor_device")}
        return {"required": dict(stock["required"]), "optional": optional}

    RETURN_TYPES = ("CLIP",)
    FUNCTION = "load"
    CATEGORY = "offload"

    def load(self, clip_name, type, device="cuda:0", expert_mode_allocations="", eject_models=False):
        import torch
        import comfy.model_management as mm

        if not str(expert_mode_allocations).strip():
            raise ValueError("OFFLOAD-TE-NOSPLIT: expert_mode_allocations is empty, so this would build the whole encoder on one card, which is what this node exists to avoid")
        import comfy.sd

        stock = _stock_clip_loader()()
        original_device = mm.text_encoder_initial_device
        original_states = comfy.sd.load_text_encoder_state_dicts
        original_load_sd = comfy.sd.CLIP.load_sd
        seen = {"files": 0, "mode": None}

        def judge_states(state_dicts=[], *args, **kwargs):
            # the file is read (load_clip, through the read-only reader) before the encoder is built, so it is judged here, before any build
            seen["files"] += len(state_dicts)
            kind, reason = _encoder_file_verdict(state_dicts)
            if kind == "unmapped":
                raise RuntimeError(f"OFFLOAD-TE-NOMAP: the text encoder {clip_name} cannot be built card-only: {reason}")
            if kind == "quantized":
                # not measured on the meta path (a quantized encoder loads through ComfyUI's own quantized layers): it keeps the build this
                # node always made, on the CPU from the read-only map and placed at once, with the host-weight check after the placement
                _say(f"text encoder {clip_name}: {reason}, so it is built off the cards as before (staged in host RAM while it is built), not on meta")
            seen["mode"] = "meta" if kind == "plain" else "host"
            return original_states(state_dicts, *args, **kwargs)

        def where_built(load_device, offload_device, model_size=0):
            if seen["mode"] == "meta":
                _say(f"text encoder {clip_name}: {model_size / GIB:.2f} GiB built on meta (nothing allocated), to be filled from the read-only map, "
                     f"not built on {load_device} as --gpu-only would")
                return torch.device("meta")
            _say(f"text encoder {clip_name}: {model_size / GIB:.2f} GiB built off the cards (load device {load_device}), not on {load_device} as --gpu-only would")
            return torch.device("cpu")

        def load_sd_by_assign(clip_self, sd, full_model=False):
            # stock comfy.sd.CLIP.load_sd assigns only for a dynamic patcher (never under --gpu-only) and otherwise copies into the built
            # weights; on a meta build a copy is a silent no-op, so every load here assigns: the parameters become the map's tensors
            if seen["mode"] != "meta":
                return original_load_sd(clip_self, sd, full_model=full_model)
            if full_model:
                return clip_self.cond_stage_model.load_state_dict(sd, strict=False, assign=True)
            clip_self.cond_stage_model.can_assign_sd = True
            for m in clip_self.cond_stage_model.modules():
                m.can_assign_sd = True
            return clip_self.cond_stage_model.load_sd(sd)

        mm.text_encoder_initial_device = where_built
        comfy.sd.load_text_encoder_state_dicts = judge_states
        comfy.sd.CLIP.load_sd = load_sd_by_assign
        try:
            out = stock.override(clip_name=clip_name, type=type, device=device, virtual_vram_gb=0.0, donor_device="cpu",
                                 expert_mode_allocations=expert_mode_allocations, eject_models=eject_models)
        finally:
            mm.text_encoder_initial_device = original_device
            comfy.sd.load_text_encoder_state_dicts = original_states
            comfy.sd.CLIP.load_sd = original_load_sd
        if not seen["files"]:
            # the stock loader took a path this node does not see (a ComfyUI change); its file was never judged, so nothing is trusted
            raise RuntimeError(f"OFFLOAD-TE-UNJUDGED: the stock loader built {clip_name} without comfy.sd.load_text_encoder_state_dicts; "
                               f"this node cannot tell whether it was built off the map, so it stops before any card is touched")

        clip = out[0]
        model = clip.patcher.model
        built = _weight_bytes_by_device(model)
        if seen["mode"] == "meta":
            cast = _check_filled(model, clip_name)
            _say(f"text encoder {clip_name} filled from the read-only map: {_gib_line(built)} (file pages, not host copies; "
                 f"anonymous {_host_anon_bytes(model) / 1024 ** 2:.1f} MiB, cast {cast / 1024 ** 2:.1f} MiB)")
        else:
            _say(f"text encoder {clip_name} built: {_gib_line(built)}")
        started = time.time()
        # the load ComfyUI makes itself when the build was on the load device (comfy.sd.CLIP.__init__), now through DisTorch2's allocation
        mm.load_models_gpu([clip.patcher], force_full_load=True)
        gc.collect()
        placed = _weight_bytes_by_device(model)
        _say(f"text encoder {clip_name} placed in {time.time() - started:.1f} s by {expert_mode_allocations!r} (compute card {device}): {_gib_line(placed)}")
        host = sum(size for name, size in placed.items() if name.startswith("cpu"))
        if host > HOST_WEIGHT_LIMIT_BYTES:
            raise RuntimeError(
                f"OFFLOAD-TE-HOSTWEIGHT: {host / GIB:.2f} GiB of the text encoder {clip_name} is still in host RAM after the placement "
                f"({_gib_line(placed)}); a card-only run keeps no weight in host RAM, so it stops here")
        return out


# ---------------------------------------------------------------------------------------------
# 4. take the text encoder off the cards once the prompt is encoded
# ---------------------------------------------------------------------------------------------

def _drop_from_loaded_models(model):
    # ComfyUI's own unload would move the weights to the offload device, which under --gpu-only is the card itself (and, for a DisTorch2 placement,
    # would first try to put the whole encoder on one card). So the entry is removed from the list without going through model_unload; a patcher
    # clone (the same module under another patcher) is matched by its module.
    import comfy.model_management as mm
    dropped = 0
    for index in reversed(range(len(mm.current_loaded_models))):
        loaded = mm.current_loaded_models[index]
        patcher = loaded.model
        if patcher is not None and getattr(patcher, "model", None) is model:
            mm.current_loaded_models.pop(index)
            finalizer = getattr(loaded, "model_finalizer", None)
            if finalizer is not None:
                finalizer.detach()
            loaded.model_finalizer = None
            loaded.real_model = None
            dropped += 1
    return dropped


def _free_card_weights(model):
    # Every parameter and buffer that sits on a card is replaced by an empty CPU tensor, so the card's allocation goes when the last reference to the
    # weight does. The encoder is spent after this: nothing may encode with it again.
    import torch
    freed = {}
    for module in model.modules():
        for table, empty in ((module._parameters, lambda: torch.nn.Parameter(torch.empty(0), requires_grad=False)), (module._buffers, lambda: torch.empty(0))):
            for name, tensor in list(table.items()):
                if tensor is not None and tensor.device.type == "cuda":
                    key = str(tensor.device)
                    freed[key] = freed.get(key, 0) + tensor.nbytes
                    table[name] = empty()
    return freed


class OffloadFreeAfterEncode:
    """Pass-through CONDITIONING pair. Takes the text encoder (`clip`) off every card; wire the prompt's conditioning through it so it runs before the sampler."""

    @classmethod
    def INPUT_TYPES(cls):
        return {"required": {"positive": ("CONDITIONING",), "negative": ("CONDITIONING",), "clip": ("CLIP",)}}

    RETURN_TYPES = ("CONDITIONING", "CONDITIONING")
    RETURN_NAMES = ("positive", "negative")
    FUNCTION = "release"
    CATEGORY = "offload"

    def release(self, positive, negative, clip):
        patcher = getattr(clip, "patcher", None)
        model = getattr(patcher, "model", None)
        if model is None:
            raise ValueError("OFFLOAD-TE-NOMODEL: the CLIP input carries no text-encoder model (clip.patcher.model), so there is nothing to release")
        before = [_card_line(i) for i in _cards()]
        held = {name: size for name, size in _weight_bytes_by_device(model).items() if name.startswith("cuda")}
        dropped = _drop_from_loaded_models(model)
        backup = getattr(patcher, "backup", None)
        if isinstance(backup, dict):
            backup.clear()
        freed = _free_card_weights(model)
        seconds = _release_cards() if _cards() else 0.0
        after = [_card_line(i) for i in _cards()]
        _say(f"text encoder released: {_gib_line(held)} on the cards, {_gib_line(freed)} freed, {dropped} loaded-model entr{'y' if dropped == 1 else 'ies'} dropped ({seconds:.1f} s)")
        _say(f"cards before the release: {json.dumps(before)}")
        _say(f"cards after the release: {json.dumps(after)}")
        left = {name: size for name, size in _weight_bytes_by_device(model).items() if name.startswith("cuda") and size > 0}
        if left:
            raise RuntimeError(
                f"OFFLOAD-TE-STILL-RESIDENT: {_gib_line(left)} of the text encoder is still on a card after the release, and the DiT placed at the first "
                f"sampler needs the room; the run stops here. cards: {json.dumps(after)}")
        return (positive, negative)


# ---------------------------------------------------------------------------------------------
# 6. a tiled video decode whose frames stay on a card
# ---------------------------------------------------------------------------------------------

class OffloadVAEDecodeTiledOnCards:
    """VAEDecodeTiled for a video VAE, one temporal tile at a time, the finished frames kept on `frames_device`."""

    @classmethod
    def INPUT_TYPES(cls):
        return {"required": {
            "samples": ("LATENT",), "vae": ("VAE",),
            "tile_size": ("INT", {"default": 512, "min": 64, "max": 4096, "step": 32}),
            "overlap": ("INT", {"default": 64, "min": 0, "max": 4096, "step": 32}),
            "temporal_size": ("INT", {"default": 64, "min": 8, "max": 4096, "step": 4}),
            "temporal_overlap": ("INT", {"default": 8, "min": 4, "max": 4096, "step": 4}),
            "frames_device": ("STRING", {"default": "cuda:0"}),
        }}

    RETURN_TYPES = ("IMAGE",)
    FUNCTION = "decode"
    CATEGORY = "offload"

    def decode(self, samples, vae, tile_size, overlap, temporal_size, temporal_overlap, frames_device):
        import torch
        latent = samples["samples"]
        if getattr(latent, "is_nested", False):
            latent = latent.unbind()[0]
        ratio_t = vae.temporal_compression_decode()
        if ratio_t is None or latent.ndim != 5:
            raise ValueError("OFFLOAD-DECODE-NOTVIDEO: this node decodes a video latent with a video VAE one temporal tile at a time; this VAE or latent is not one, so use VAEDecodeTiled")
        target = torch.device(frames_device)
        if target.type != "cuda" or target.index is None or target.index not in _cards():
            raise ValueError(f"OFFLOAD-DECODE-DEVICE: frames_device must name a visible card (cuda:<n>), got {frames_device!r} with {len(_cards())} card(s) visible; the frames are kept on a card, never in system RAM")
        # The arithmetic of nodes.VAEDecodeTiled, so the tiles are the ones the stock node cuts.
        if tile_size < overlap * 4:
            overlap = tile_size // 4
        if temporal_size < temporal_overlap * 2:
            temporal_overlap = temporal_overlap // 2
        tile_t = max(2, temporal_size // ratio_t)
        overlap_t = max(1, min(tile_t // 2, temporal_overlap // ratio_t))
        ratio_xy = vae.spacial_compression_decode()
        scale_t, index_t = vae.upscale_ratio[0], vae.upscale_index_formula[0]
        frames_of = (lambda n: round(scale_t(n))) if callable(scale_t) else (lambda n: round(scale_t * n))
        frame_at = (lambda n: round(index_t(n))) if callable(index_t) else (lambda n: round(index_t * n))
        batch, total_t = latent.shape[0], latent.shape[2]
        total = frames_of(total_t)
        # comfy.utils.tiled_scale_multidim's positions along time, and its feather: a ramp of that many frames at both ends of every tile
        starts = [0] if total_t <= tile_t else list(range(0, total_t - overlap_t, tile_t - overlap_t))
        feather = frames_of(overlap_t)

        started = time.time()
        frames = None
        weight = torch.zeros(total, device=target, dtype=torch.float32)
        for start in starts:
            pos = max(0, min(total_t - overlap_t, start))
            length = min(tile_t, total_t - pos)
            # One temporal tile, tiled in space by the VAE's own tiled decode: [batch, frames, height, width, channels] in [0, 1] on the VAE's output card.
            piece = vae.decode_tiled(latent.narrow(2, pos, length), tile_x=tile_size // ratio_xy, tile_y=tile_size // ratio_xy, overlap=overlap // ratio_xy)
            at = frame_at(pos)
            count = min(piece.shape[1], total - at)
            if frames is None:
                shape = (batch, total) + tuple(piece.shape[2:])
                need = 4 * batch * total * piece.shape[2] * piece.shape[3] * piece.shape[4] + 2 * 4 * piece.numel()
                free, _ = torch.cuda.mem_get_info(target.index)
                if need > free:
                    raise RuntimeError(
                        f"OFFLOAD-DECODE-NOFIT: the decoded clip is {shape[1]} frames of {shape[3]}x{shape[2]}, {need / GIB:.2f} GiB as float32 with one temporal tile beside it, "
                        f"and {target} has {free / GIB:.2f} GiB free. The frames are kept on a card, never in system RAM, so the run stops here. cards: {json.dumps([_card_line(i) for i in _cards()])}")
                frames = torch.zeros(shape, device=target, dtype=torch.float32)
            ramp = torch.ones(count, device=target, dtype=torch.float32)
            if feather < count:
                for t in range(feather):
                    ramp[t] *= (t + 1) / feather
                    ramp[count - 1 - t] *= (t + 1) / feather
            moved = piece[:, :count].to(device=target, dtype=torch.float32)
            del piece
            moved.mul_(ramp.view(1, -1, 1, 1, 1))
            frames[:, at:at + count].add_(moved)
            weight[at:at + count].add_(ramp)
            del moved
        if frames is None or bool((weight <= 0).any()):
            raise RuntimeError(f"OFFLOAD-DECODE-GAP: the temporal tiles ({len(starts)} of {tile_t} latent frames, overlap {overlap_t}) left a frame of the {total} undecoded; the run stops here")
        frames.div_(weight.view(1, -1, 1, 1, 1))
        _say(f"decoded {len(starts)} temporal tile(s) of {tile_t} latent frames (overlap {overlap_t}, feather {feather} frames) in {time.time() - started:.1f} s; "
             f"{total} frames, {frames.nbytes / GIB:.2f} GiB, kept on {target}; cards: {json.dumps([_card_line(i) for i in _cards()])}")
        return (frames.reshape((-1,) + tuple(frames.shape[2:])),)


NODE_CLASS_MAPPINGS = {"OffloadFreeForDecode": OffloadFreeForDecode, "OffloadCLIPLoaderDisTorch2": OffloadCLIPLoaderDisTorch2, "OffloadFreeAfterEncode": OffloadFreeAfterEncode, "OffloadVAEDecodeTiledOnCards": OffloadVAEDecodeTiledOnCards}
NODE_DISPLAY_NAME_MAPPINGS = {
    "OffloadFreeForDecode": "Free the cards for a plain decode (harness)",
    "OffloadCLIPLoaderDisTorch2": "Load CLIP, built off the cards and split by DisTorch2 (harness)",
    "OffloadFreeAfterEncode": "Take the text encoder off the cards after the prompt is encoded (harness)",
    "OffloadVAEDecodeTiledOnCards": "Decode a video tile by tile, the frames kept on a card (harness)",
}
