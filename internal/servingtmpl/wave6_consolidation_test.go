package servingtmpl

import (
	"strings"
	"testing"

	"github.com/dmmdea/offload-harness/internal/servingcfg"
)

func TestExtractCUDAVisibleDevicesLastWinsAndQuoted(t *testing.T) {
	val, ok, pci := servingcfg.ExtractCUDAVisibleDevices(
		[]string{`CUDA_VISIBLE_DEVICES=0`, `CUDA_DEVICE_ORDER="PCI_BUS_ID"`, `CUDA_VISIBLE_DEVICES="0,2"`},
		"",
	)
	if !ok || val != "0,2" || !pci {
		t.Fatalf("ExtractCUDAVisibleDevices = (%q, %v, %v), want (\"0,2\", true, true)", val, ok, pci)
	}
	// Inline cmd overrides env (last-wins).
	val, ok, _ = servingcfg.ExtractCUDAVisibleDevices(
		[]string{`CUDA_VISIBLE_DEVICES="0,2"`},
		`CUDA_VISIBLE_DEVICES='1,3' llama-server -m foo.gguf`,
	)
	if !ok || val != "1,3" {
		t.Fatalf("cmd override ExtractCUDAVisibleDevices = (%q, %v), want (\"1,3\", true)", val, ok)
	}
	if got := cudaDevicesOf([]string{`CUDA_VISIBLE_DEVICES="0,2"`}, ""); got != "0,2" {
		t.Fatalf("cudaDevicesOf quoted = %q, want \"0,2\"", got)
	}
}

func TestAuditCatchesNglEqualsZeroEnvAndRouterGroups(t *testing.T) {
	yml := `
models:
  m1:
    ttl: 300
    cmd: llama-server -m a.gguf -ngl=0
  m2:
    ttl: 300
    env:
      - LLAMA_ARG_N_GPU_LAYERS=0
    cmd: llama-server -m b.gguf
routing:
  router:
    settings:
      groups:
        g1:
          persistent: true
`
	vs := Audit(yml)
	got := map[string]bool{}
	for _, v := range vs {
		got[v.Rule+":"+v.Where] = true
	}
	for _, want := range []string{"ngl0:m1", "ngl0:m2", "persistent:g1"} {
		if !got[want] {
			t.Errorf("Audit missing %q; got violations:\n%s", want, Violations(vs))
		}
	}
}

func TestRenderAllowsUserPathWithDoubleUnderscores(t *testing.T) {
	tmpl := `models:
  offload-e4b:
    ttl: 300
    cmd: __LLAMA_BIN__/llama-server -m __MODELS__/e4b.gguf --ctx-size __CTX__
`
	out, err := Render(tmpl, Params{
		LlamaBin:  "/opt/__CUSTOM_BIN__/llama",
		ModelsDir: "/mnt/__TEAM_MODELS__/gguf",
		Listen:    "127.0.0.1:11436",
		Ctx:       8192,
		KVType:    "f16",
		FlashAttn: "on",
		Threads:   4,
	})
	if err != nil {
		t.Fatalf("Render rejected valid user path containing __UPPER__: %v", err)
	}
	if !strings.Contains(out, "/opt/__CUSTOM_BIN__/llama") || !strings.Contains(out, "/mnt/__TEAM_MODELS__/gguf") {
		t.Fatalf("rendered output lost user path:\n%s", out)
	}
	// A genuine unresolved template token is still refused.
	if _, err := Render(tmpl+"# __MISSING_TOKEN__\n", Params{
		LlamaBin:  "/opt/llama",
		ModelsDir: "/mnt/models",
		Listen:    "127.0.0.1:11436",
		Ctx:       8192,
		KVType:    "f16",
		FlashAttn: "on",
		Threads:   4,
	}); err == nil || !strings.Contains(err.Error(), "__MISSING_TOKEN__") {
		t.Fatalf("expected unresolved token error, got: %v", err)
	}
}
