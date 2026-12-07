#!/usr/bin/env python3
"""Contract tests for the Coral sidecar, runnable on any box (CORAL_ENABLED=0 — no TPU, no litert).

Pins the wire contract the harness's accelclient depends on: /health shape, 404 unknown_tool,
400 bad_request, the 500 guard, a structured 200 error when the TPU is disabled, refusal of a
non-loopback bind, and the manifest-mismatch refusal. Run: python3 test_server.py
"""
from __future__ import annotations

import hashlib
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
SERVER = os.path.join(HERE, "server.py")


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def _req(port: int, method: str, path: str, body=None):
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", data=data, method=method,
                                 headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.status, json.loads(r.read() or b"{}")
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read() or b"{}")


def _start(env_extra: dict, models_dir: str) -> tuple[subprocess.Popen, int]:
    port = _free_port()
    env = dict(os.environ, CORAL_ENABLED="0", CORAL_PORT=str(port), CORAL_MODELS_DIR=models_dir,
               CORAL_IDLE_SEC="0")
    env.update(env_extra)  # a caller's CORAL_ENABLED=1 must override, not collide
    p = subprocess.Popen([sys.executable, SERVER], env=env, stderr=subprocess.PIPE, text=True)
    for _ in range(100):
        try:
            _req(port, "GET", "/health")
            return p, port
        except OSError:
            if p.poll() is not None:
                raise RuntimeError("server exited: " + (p.stderr.read() if p.stderr else ""))
            time.sleep(0.05)
    raise RuntimeError("server did not come up")


def main() -> int:
    failures = []

    def check(name: str, cond: bool, detail=""):
        print(("PASS " if cond else "FAIL ") + name + (f"  {detail}" if detail and not cond else ""))
        if not cond:
            failures.append(name)

    with tempfile.TemporaryDirectory() as models_dir:
        p, port = _start({}, models_dir)
        try:
            code, h = _req(port, "GET", "/health")
            check("health 200", code == 200)
            for k in ("enabled", "device", "status", "temp_c", "loaded", "models_missing", "runtime", "tools"):
                check(f"health has {k}", k in h, str(h))
            check("health enabled=false in test mode", h.get("enabled") is False)
            check("health lists every manifest model as missing on an empty dir", len(h.get("models_missing", [])) >= 4, str(h.get("models_missing")))
            check("health tools = the four capabilities", sorted(h.get("tools", [])) == ["classify", "embed", "object_detect", "semantic_segment"], str(h.get("tools")))

            code, r = _req(port, "GET", "/nope")
            check("GET unknown path 404 not_found", code == 404 and r.get("error") == "not_found", str((code, r)))

            code, r = _req(port, "POST", "/v1/does_not_exist", {})
            check("POST unknown tool 404 unknown_tool", code == 404 and r.get("error") == "unknown_tool", str((code, r)))

            code, r = _req(port, "POST", "/v1/classify", {})
            check("classify without image_path 400 bad_request", code == 400 and r.get("error") == "bad_request", str((code, r)))

            code, r = _req(port, "POST", "/v1/classify", {"image_path": "/x.jpg", "domain": "dogs"})
            check("classify bad domain 400 bad_request", code == 400 and r.get("error") == "bad_request", str((code, r)))

            code, r = _req(port, "POST", "/v1/classify", {"image_path": "/x.jpg"})
            check("classify with TPU disabled -> structured 200 tpu_disabled", code == 200 and r.get("error") == "tpu_disabled", str((code, r)))

            req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/embed", data=b"not json", method="POST",
                                         headers={"Content-Type": "application/json"})
            try:
                urllib.request.urlopen(req, timeout=10)
                code = 200
            except urllib.error.HTTPError as e:
                code = e.code
            check("malformed JSON body 400", code == 400)
        finally:
            p.kill()
            p.wait()

        # Recorded-digest mismatch: a file whose bytes differ from the digest fetch-models.sh recorded in
        # models.installed.json must be REFUSED (structured model_sha_mismatch), never loaded. Needs ENABLED=1
        # to reach the check. A file with no record is not refused (unverified).
        with open(os.path.join(models_dir, "efficientnet-edgetpu-S_quant_edgetpu.tflite"), "wb") as fh:
            fh.write(b"not a model")
        with open(os.path.join(models_dir, "models.installed.json"), "w", encoding="utf-8") as fh:
            json.dump({"installed": [{"file": "efficientnet-edgetpu-S_quant_edgetpu.tflite",
                                      "digest": "sha256:" + hashlib.sha256(b"the model that was fetched").hexdigest()}]}, fh)
        p, port = _start({"CORAL_ENABLED": "1"}, models_dir)
        try:
            code, r = _req(port, "POST", "/v1/classify", {"image_path": "/x.jpg"})
            check("wrong-bytes model -> 200 model_sha_mismatch (refused, not loaded)",
                  code == 200 and r.get("error") == "model_sha_mismatch", str((code, r)))
            # Use a writable temp path for semantic_segment so out_path writability passes and model_missing is reached.
            seg_img = os.path.join(models_dir, "x.jpg")
            code, r = _req(port, "POST", "/v1/semantic_segment", {"image_path": seg_img})
            check("absent model -> 200 model_missing", code == 200 and r.get("error") == "model_missing", str((code, r)))
        finally:
            p.kill()
            p.wait()

    # Input quantisation (_set_input): a uint8 input whose quantisation is not the raw pixel is rescaled with
    # pycoral's rule q = (px - 128) / (128 * scale) + zp; the models whose quantisation IS the pixel to within
    # one step pass it through untouched. The (scale, zp) pairs are the manifest models' own, read from their
    # CPU twins on 2026-09-30. Before this, EfficientNet-EdgeTPU-S got raw pixels: 41.6 % top-1 instead of 63.9 %.
    import importlib.util
    try:
        import numpy as np
    except ImportError:
        np = None
    if np is None:
        print("SKIP input quantisation (no numpy on this box)")
    else:
        spec = importlib.util.spec_from_file_location("coral_server_under_test", SERVER)
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        class FakeIt:
            def __init__(self, dtype, quant):
                self.d, self.got = {"index": 0, "dtype": dtype, "quantization": quant}, None

            def get_input_details(self):
                return [self.d]

            def set_tensor(self, index, x):
                self.got = x

        px = np.array([[[0, 128, 255], [64, 200, 131]]], dtype=np.uint8)  # (1, 2, 3): one row, two pixels
        it = FakeIt(np.uint8, (0.012566016986966133, 131))  # EfficientNet-EdgeTPU-S (classify imagenet, embed)
        mod._set_input(it, px)
        want = np.clip(np.rint((px.astype(np.float32) - 128) / (128 * 0.012566016986966133) + 131), 0, 255).astype(np.uint8)
        check("efficientnet-s input is rescaled, not passed raw", it.got is not None and np.array_equal(it.got[0], want)
              and not np.array_equal(it.got[0], px), str(None if it.got is None else it.got.tolist()))
        check("rescaled input keeps shape and dtype", it.got.shape == (1, 1, 2, 3) and it.got.dtype == np.uint8, str(it.got.shape))
        check("mid-grey 128 maps to the zero point 131", int(it.got[0, 0, 0, 1]) == 131, str(it.got.tolist()))
        for name, quant in (("inat mobilenet v2 / deeplab (1/128, 128)", (0.0078125, 128)),
                            ("efficientdet-lite (1/128, 127)", (0.0078125, 127))):
            it = FakeIt(np.uint8, quant)
            mod._set_input(it, px)
            check(f"{name} input passes through untouched", it.got is not None and np.array_equal(it.got[0], px),
                  str(None if it.got is None else it.got.tolist()))

    # Non-loopback bind is refused at startup (exit 2).
    env = dict(os.environ, CORAL_ENABLED="0", CORAL_BIND="0.0.0.0", CORAL_PORT=str(_free_port()))
    p = subprocess.run([sys.executable, SERVER], env=env, capture_output=True, text=True, timeout=20)
    check("non-loopback bind refused (exit 2)", p.returncode == 2, p.stderr.strip())

    # Idle self-exit: with CORAL_IDLE_SEC=1 the process ends on its own within a few seconds.
    with tempfile.TemporaryDirectory() as models_dir:
        port = _free_port()
        env = dict(os.environ, CORAL_ENABLED="0", CORAL_PORT=str(port), CORAL_MODELS_DIR=models_dir, CORAL_IDLE_SEC="1")
        p = subprocess.Popen([sys.executable, SERVER], env=env, stderr=subprocess.DEVNULL)
        try:
            p.wait(timeout=15)
            check("idle self-exit", True)
        except subprocess.TimeoutExpired:
            p.kill()
            check("idle self-exit", False, "still alive after 15 s")

    # Launcher contract (needs bash): the harness runs `coral-http.sh --idle-sec <n>` and the deployed
    # layout may be <home>/accelerators/coral/. Both broke live on 2026-09-08: "$1" was read as the
    # idle seconds and the home was resolved one level up. A stub "python" records what it was given.
    bash = shutil.which("bash")
    if bash is None:
        print("SKIP launcher contract (no bash on this box)")
    else:
        with tempfile.TemporaryDirectory() as home:
            lane = os.path.join(home, "accelerators", "coral")
            os.makedirs(lane)
            for name in ("coral-http.sh", "server.py", "models.json"):
                shutil.copy(os.path.join(HERE, name), lane)
            os.makedirs(os.path.join(home, "venv", "bin"))
            os.makedirs(os.path.join(home, "models"))
            record = os.path.join(home, "record.json")
            stub = os.path.join(home, "venv", "bin", "python")
            with open(stub, "w") as fh:
                fh.write("#!/usr/bin/env bash\nprintf '{\"argv\":\"%s\",\"idle\":\"%s\",\"home\":\"%s\",\"models\":\"%s\"}' "
                         "\"$*\" \"$CORAL_IDLE_SEC\" \"$CORAL_HOME\" \"$CORAL_MODELS_DIR\" > \"" + record.replace("\\", "/") + "\"\n")
            os.chmod(stub, 0o755)
            env = {k: v for k, v in os.environ.items() if not k.startswith("CORAL_")}
            env["CORAL_LOG_FILE"] = os.path.join(home, "sidecar.log")
            r = subprocess.run([bash, os.path.join(lane, "coral-http.sh"), "--idle-sec", "7"], env=env,
                               capture_output=True, text=True, timeout=20)
            check("launcher exits 0 under the nested layout", r.returncode == 0, r.stderr.strip())
            try:
                with open(record) as fh:
                    got = json.load(fh)
            except OSError:
                got = {}
            check("launcher parses --idle-sec <n> (harness call shape)", got.get("idle") == "7", str(got))
            check("launcher resolves CORAL_HOME by walking up to venv/", os.path.normcase(got.get("home", "")) == os.path.normcase(home.replace("\\", "/")) or got.get("home", "").rstrip("/").endswith(os.path.basename(home)), str(got))
            check("launcher points CORAL_MODELS_DIR at <home>/models", got.get("models", "").rstrip("/").endswith("/models"), str(got))
            r = subprocess.run([bash, os.path.join(lane, "coral-http.sh"), "--idle-sec", "abc"], env=env,
                               capture_output=True, text=True, timeout=20)
            check("launcher refuses a non-integer idle (exit 2)", r.returncode == 2, r.stderr.strip())

    print(f"\n{'ALL PASS' if not failures else str(len(failures)) + ' FAILED: ' + ', '.join(failures)}")
    return 0 if not failures else 1


if __name__ == "__main__":
    sys.exit(main())
