package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dmmdea/offload-harness/internal/config"
	"github.com/dmmdea/offload-harness/internal/fleetnode"
)

// TestGpuArchFromName locks the product-name → architecture-class mapping the
// health payload advertises as gpu_arch (mirrors setup/detect.ps1 Get-GpuArch).
// The dispatcher routes on arch CLASSES, not product names — "NVIDIA GeForce
// RTX 3070 Laptop GPU" is not a schedulable fact; "ampere" is.
func TestGpuArchFromName(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"NVIDIA GeForce RTX 5090", "blackwell"},
		{"NVIDIA GeForce RTX 5060 Ti", "blackwell"},
		// "RTX PRO" breaks the "RTX 50" substring ("RTX PRO 5000"), so the PRO
		// rule must match in its own right — detect.ps1's documented caveat.
		{"NVIDIA RTX PRO 5000 Blackwell", "blackwell"},
		{"NVIDIA RTX PRO 6000", "blackwell"},
		{"NVIDIA RTX 4000 Blackwell", "blackwell"},
		{"NVIDIA GeForce RTX 4090", "ada"},
		{"NVIDIA GeForce RTX 4060 Laptop GPU", "ada"},
		{"NVIDIA GeForce RTX 3070 Laptop GPU", "ampere"},
		{"NVIDIA GeForce RTX 3090 Ti", "ampere"},
		{"NVIDIA A2", "ampere"},
		{"NVIDIA RTX A5000", "ampere"},
		{"NVIDIA GeForce RTX 2080 Ti", "turing"},
		{"NVIDIA GeForce GTX 1660 SUPER", "turing"},
		{"Tesla V100-SXM2-16GB", "volta"},
		// Unrecognized products fall back to the lowercase vendor, never "".
		{"NVIDIA TITAN X (Pascal)", "nvidia"},
		{"", "nvidia"},
		// Case-insensitive (defensive; nvidia-smi emits uppercase RTX today).
		{"nvidia geforce rtx 3070", "ampere"},
	}
	for _, tc := range cases {
		if got := gpuArchFromName(tc.name); got != tc.want {
			t.Errorf("gpuArchFromName(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestFleetServeParams covers the fleet-serve arg-validation seam (mirrors the
// runGraphParams seam pattern): flag > config resolution for the listen
// address and node id, the hostname fallback, and the netguard loopback
// refusal unless --listen-trusted-network.
func TestFleetServeParams(t *testing.T) {
	hostNodeA := func() (string, error) { return "node-a", nil }

	t.Run("defaults resolve from config + hostname", func(t *testing.T) {
		listen, nodeID, err := fleetServeParams("", "", false, config.Default(), config.Source{}, hostNodeA)
		if err != nil {
			t.Fatal(err)
		}
		if listen != "127.0.0.1:18811" {
			t.Errorf("listen = %q, want the config default 127.0.0.1:18811", listen)
		}
		if nodeID != "node-a" {
			t.Errorf("nodeID = %q, want the hostname fallback \"node-a\"", nodeID)
		}
	})

	t.Run("non-loopback refused without the trusted flag", func(t *testing.T) {
		_, _, err := fleetServeParams("192.0.2.7:18811", "", false, config.Default(), config.Source{}, hostNodeA)
		if err == nil || !strings.Contains(err.Error(), "refusing to bind") {
			t.Fatalf("err = %v, want the netguard refusal", err)
		}
	})

	// The unit's `--listen "$(tailscale ip -4)":18811` before tailscaled has an
	// address: the flag arrives as ":18811". Until 0.144.1 the trusted flag
	// let it bind every interface (a fleet node served the unauthenticated
	// endpoints on all interfaces after a boot race); it must fail so the
	// service manager retries once the tailnet address exists.
	t.Run("an empty host is refused even with the trusted flag", func(t *testing.T) {
		for _, listen := range []string{":18811", "0.0.0.0:18811", "[::]:18811"} {
			_, _, err := fleetServeParams(listen, "node-a", true, config.Default(), config.Source{}, hostNodeA)
			if err == nil || !strings.Contains(err.Error(), "EVERY interface") {
				t.Fatalf("listen %q: err = %v, want the all-interfaces refusal", listen, err)
			}
		}
	})

	t.Run("trusted flag allows the Tailscale bind with a token; explicit flags win", func(t *testing.T) {
		cfg := config.Default()
		cfg.FleetAuthToken = "a-token"
		listen, nodeID, err := fleetServeParams("192.0.2.7:18811", "node-a", true, cfg, config.Source{}, hostNodeA)
		if err != nil {
			t.Fatal(err)
		}
		if listen != "192.0.2.7:18811" || nodeID != "node-a" {
			t.Fatalf("got (%q, %q), want the explicit flag values", listen, nodeID)
		}
	})

	// Every lane of a node requires the fleet bearer, so a node that listens beyond loopback with none
	// configured has no credential that could authorize any caller: it must not start, and it must say why.
	t.Run("a listener beyond loopback with no fleet_auth_token refuses to start", func(t *testing.T) {
		for _, listen := range []string{"192.0.2.7:18811", "192.0.2.7:18811", "[2001:db8::7]:18811"} {
			_, _, err := fleetServeParams(listen, "node-a", true, config.Default(), config.Source{}, hostNodeA)
			if err == nil || !strings.Contains(err.Error(), "fleet_auth_token") {
				t.Fatalf("listen %q: err = %v, want a refusal that names fleet_auth_token", listen, err)
			}
		}
	})

	// A node that will not start must say which file to fix: the config key and the config the node read, so a
	// box with two config files (LOCAL_OFFLOAD_CONFIG against the default) is not a guess.
	t.Run("the refusal names the config key and the config file the node read", func(t *testing.T) {
		src := config.Source{Path: "/srv/offload/etc/config.json"}
		_, _, err := fleetServeParams("192.0.2.7:18811", "node-a", true, config.Default(), src, hostNodeA)
		if err == nil {
			t.Fatal("a listener beyond loopback with no token started")
		}
		for _, want := range []string{"fleet_auth_token", "/srv/offload/etc/config.json", "192.0.2.7:18811"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not name %q: %v", want, err)
			}
		}
	})

	t.Run("the refusal names a config that was named and is missing, and says so when no file was found", func(t *testing.T) {
		missing := config.Source{Path: "/srv/offload/etc/absent.json", NotFound: true}
		_, _, err := fleetServeParams("192.0.2.7:18811", "node-a", true, config.Default(), missing, hostNodeA)
		if err == nil || !strings.Contains(err.Error(), "/srv/offload/etc/absent.json") || !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("err = %v, want it to name the missing config file and say it does not exist", err)
		}
		_, _, err = fleetServeParams("192.0.2.7:18811", "node-a", true, config.Default(), config.Source{}, hostNodeA)
		if err == nil || !strings.Contains(err.Error(), "no config file") {
			t.Errorf("err = %v, want it to say no config file was found", err)
		}
	})

	t.Run("a loopback listener needs no token", func(t *testing.T) {
		for _, listen := range []string{"127.0.0.1:18811", "localhost:18811", "[::1]:18811"} {
			if _, _, err := fleetServeParams(listen, "node-a", false, config.Default(), config.Source{}, hostNodeA); err != nil {
				t.Fatalf("listen %q: %v", listen, err)
			}
		}
	})

	t.Run("a token on a node whose fleet_listen is beyond loopback is enough", func(t *testing.T) {
		cfg := config.Default()
		cfg.FleetListen = "192.0.2.7:18811"
		cfg.FleetAuthToken = "a-token"
		if _, _, err := fleetServeParams("", "node-a", true, cfg, config.Source{}, hostNodeA); err != nil {
			t.Fatal(err)
		}
		cfg.FleetAuthToken = ""
		if _, _, err := fleetServeParams("", "node-a", true, cfg, config.Source{}, hostNodeA); err == nil {
			t.Fatal("a non-loopback fleet_listen with no token started")
		}
	})

	t.Run("config fleet_node_id beats the hostname", func(t *testing.T) {
		cfg := config.Default()
		cfg.FleetNodeID = "cfg-node"
		_, nodeID, err := fleetServeParams("", "", false, cfg, config.Source{}, hostNodeA)
		if err != nil {
			t.Fatal(err)
		}
		if nodeID != "cfg-node" {
			t.Errorf("nodeID = %q, want the config value \"cfg-node\"", nodeID)
		}
	})

	t.Run("hostname failure falls back to a stable literal", func(t *testing.T) {
		_, nodeID, err := fleetServeParams("", "", false, config.Default(), config.Source{},
			func() (string, error) { return "", errors.New("no hostname") })
		if err != nil {
			t.Fatal(err)
		}
		if nodeID != "fleet-node" {
			t.Errorf("nodeID = %q, want \"fleet-node\"", nodeID)
		}
	})

	t.Run("config fleet_listen beats the built-in fallback", func(t *testing.T) {
		cfg := config.Default()
		cfg.FleetListen = "127.0.0.1:18899"
		listen, _, err := fleetServeParams("", "", false, cfg, config.Source{}, hostNodeA)
		if err != nil {
			t.Fatal(err)
		}
		if listen != "127.0.0.1:18899" {
			t.Errorf("listen = %q, want the config value", listen)
		}
	})
}

// A node names itself in three places: /fleet/health and the queue claim take the id fleetServeParams resolves, and the
// result envelope the pipeline stamps takes cfg.FleetNodeID. fleetServeConfig puts the first on the config the pipeline reads, so
// the three agree whichever way the id was given (the installers pass --node-id and write no fleet_node_id).
func TestFleetServeStampsItsResolvedNodeIDOnTheConfigThePipelineReads(t *testing.T) {
	for _, tc := range []struct {
		name, flag, cfgID string
		hostname          func() (string, error)
		want              string
	}{
		{"the flag", "flag-id", "", func() (string, error) { return "host-id", nil }, "flag-id"},
		{"the flag beats the config", "flag-id", "cfg-id", func() (string, error) { return "host-id", nil }, "flag-id"},
		{"the config", "", "cfg-id", func() (string, error) { return "host-id", nil }, "cfg-id"},
		{"the hostname", "", "", func() (string, error) { return "host-id", nil }, "host-id"},
		{"a hostname that cannot be read", "", "", func() (string, error) { return "", errors.New("no hostname") }, "fleet-node"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.FleetNodeID = tc.cfgID
			_, nodeID, err := fleetServeParams("", tc.flag, false, cfg, config.Source{}, tc.hostname)
			if err != nil {
				t.Fatal(err)
			}
			if nodeID != tc.want {
				t.Fatalf("fleetServeParams resolved %q, want %q (control: the id health and the claim take)", nodeID, tc.want)
			}
			got := fleetServeConfig(cfg, nodeID)
			if got.FleetNodeID != nodeID {
				t.Errorf("config handed to the pipeline has fleet_node_id %q, want %q: the result envelope would name the node differently from its health", got.FleetNodeID, nodeID)
			}
			// Nothing else on the config moves.
			rest := got
			rest.FleetNodeID = cfg.FleetNodeID
			if !reflect.DeepEqual(rest, cfg) {
				t.Errorf("fleetServeConfig changed a field other than fleet_node_id")
			}
		})
	}
}

// TestFleetServeSweepReport: the startup sweep's outcome is reported as up to
// three lines, each on its own account. A sweep that removed some dirs and then
// failed on one still says what it removed (the failure used to replace the
// count), and no line calls a swept dir a crash's leftover: a dir can also be
// swept for its age, and the sweep logs those itself.
func TestFleetServeSweepReport(t *testing.T) {
	failure := errors.New("sweep pipeline-jobs: removing x: access denied")
	cases := []struct {
		name        string
		swept, kept int
		err         error
		want        []string // one substring per output line, in order
	}{
		{"nothing to say", 0, 0, nil, nil},
		{"removed and kept", 3, 2, nil, []string{"swept 3 ", "kept 2 "}},
		{"only kept", 0, 4, nil, []string{"kept 4 "}},
		{"only a failure", 0, 0, failure, []string{"warning: pipeline-jobs sweep: " + failure.Error()}},
		{"removed some, then failed on one", 22, 1, failure, []string{"warning: pipeline-jobs sweep: " + failure.Error(), "swept 22 ", "kept 1 "}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var out strings.Builder
			reportPipelineJobsSweep(&out, c.swept, c.kept, c.err)
			var lines []string
			if text := strings.TrimSuffix(out.String(), "\n"); text != "" {
				lines = strings.Split(text, "\n")
			}
			if len(lines) != len(c.want) {
				t.Fatalf("got %d line(s), want %d:\n%s", len(lines), len(c.want), out.String())
			}
			for i, line := range lines {
				if !strings.HasPrefix(line, "[fleet-serve] ") || !strings.Contains(line, c.want[i]) {
					t.Errorf("line %d = %q, want a [fleet-serve] line containing %q", i, line, c.want[i])
				}
				if strings.Contains(line, "ungraceful") {
					t.Errorf("line %d = %q: a swept dir is not necessarily a crash's leftover", i, line)
				}
			}
		})
	}
}

// TestChooseSamplerKind locks the routing decision runFleetServe's sampler
// switch is built on: it is the ONLY thing that decides whether
// /fleet/health's gpu_devices[] is present or omitted, so the docs' claim
// ("always present for nvidia-smi, including single-GPU, and for linux-amdgpu;
// omitted for windows-generic and linux-meminfo") is a fact about THIS function, not a hand-checked
// assertion about main.go's control flow.
func TestChooseSamplerKind(t *testing.T) {
	cases := []struct {
		source string
		want   samplerKind
	}{
		{"nvidia-smi", samplerKindDevice},
		{"windows-generic", samplerKindSingle},
		// The amdgpu sysfs provider enumerates its cards: gpu_devices[] like an nvidia-smi node
		// (ADR 0053 decision 4; it was routed to the single-value sampler until fleet-first R2).
		{"linux-amdgpu", samplerKindAmdgpuDevice},
		// The SoC provider has no per-device signal: one RAM pool, no gpu_devices[].
		{"linux-meminfo", samplerKindSingle},
		// Defensive: an unrecognized/empty source (should never happen —
		// ResolveProvider only ever sets these two strings) still degrades to
		// the single-value sampler rather than risking a nil device probe.
		{"", samplerKindSingle},
		{"something-new-later", samplerKindSingle},
	}
	for _, tc := range cases {
		if got := chooseSamplerKind(tc.source); got != tc.want {
			t.Errorf("chooseSamplerKind(%q) = %v, want %v", tc.source, got, tc.want)
		}
	}
}

// TestChooseSamplerKindDrivesGpuDevicesShape proves the actual claim the docs
// make, end to end, through the SAME two fleetnode constructors runFleetServe
// calls (StartDeviceProbeSampler / StartProbeSampler) — not just the kind
// enum in isolation. This is what makes the doc claim testable at the real
// seam: nvidia-smi (even a single-device probe) always yields a populated,
// one-entry gpu_devices[]; windows-generic always yields Devices == nil.
func TestChooseSamplerKindDrivesGpuDevicesShape(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Run("nvidia-smi, single device: gpu_devices present with exactly one entry", func(t *testing.T) {
		if chooseSamplerKind("nvidia-smi") != samplerKindDevice {
			t.Fatal("precondition: nvidia-smi must route to samplerKindDevice")
		}
		probe := func() ([]fleetnode.GPUDevice, error) {
			return []fleetnode.GPUDevice{{Index: 0, UUID: "GPU-solo", Name: "solo card", TotalGiB: 16, FreeGiB: 15}}, nil
		}
		s := fleetnode.StartDeviceProbeSampler(ctx, time.Hour, probe, "")
		snap, ok := s.Load()
		if !ok {
			t.Fatal("Load() not ok")
		}
		if len(snap.Devices) != 1 {
			t.Fatalf("Devices = %+v, want exactly 1 entry — a single-GPU nvidia-smi node is NOT special-cased to omit gpu_devices", snap.Devices)
		}
	})

	t.Run("windows-generic: gpu_devices omitted (Devices nil)", func(t *testing.T) {
		if chooseSamplerKind("windows-generic") != samplerKindSingle {
			t.Fatal("precondition: windows-generic must route to samplerKindSingle")
		}
		probe := func() (float64, float64, error) { return 16, 1, nil }
		s := fleetnode.StartProbeSampler(ctx, time.Hour, probe)
		snap, ok := s.Load()
		if !ok {
			t.Fatal("Load() not ok")
		}
		if snap.Devices != nil {
			t.Fatalf("Devices = %+v, want nil (windows-generic has no per-device signal)", snap.Devices)
		}
	})
}

// TestGenericMemProviderByTier locks the selection runFleetServe ships: which
// generic GPU memory source each tier gets, and that the operator's reserve
// (cfg.UMAReserveGiB) reaches the unified-memory SoC provider. Before the SoC arm
// existed a rockchip-rk3588 box fell through to the amdgpu sysfs source, found no
// PCI vendor id and no mem_info_vram_total, and fleet-serve refused to start.
func TestGenericMemProviderByTier(t *testing.T) {
	// The reference board's own figures: 8,112,688 kB total, 6,502,340 kB available.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	meminfo := strings.Join([]string{
		"MemTotal:        8112688 kB",
		"MemFree:         3211588 kB",
		"MemAvailable:    6502340 kB",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte(meminfo), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, goos, profile, source string
		hasProbe                    bool
	}{
		{"AMD APU on Linux", "linux", "amd-gcn", "linux-amdgpu", true},
		{"Windows iGPU", "windows", "amd-rdna3", "windows-generic", true},
		{"Linux box with no manifest", "linux", "", "linux-amdgpu", true},
		{"unified-memory SoC", "linux", "rockchip-rk3588", "linux-meminfo", true},
		// The cpu guard: detect found no usable GPU, so only a working nvidia-smi may
		// qualify the node — its generic source stays named (for the gate error) but nil.
		{"cpu profile on Linux", "linux", "cpu", "linux-amdgpu", false},
		{"cpu profile on Windows", "windows", "cpu", "windows-generic", false},
	} {
		got := genericMemProvider(tc.goos, tc.profile, true, 3, root)
		if got.Source != tc.source {
			t.Errorf("%s: source = %q, want %q", tc.name, got.Source, tc.source)
		}
		if (got.Probe != nil) != tc.hasProbe {
			t.Errorf("%s: probe present = %v, want %v", tc.name, got.Probe != nil, tc.hasProbe)
		}
	}

	// The reserve is config, not a constant: it must move the advertised capacity.
	for _, reserve := range []float64{0, 3} {
		probe := genericMemProvider("linux", "rockchip-rk3588", true, reserve, root).Probe
		total, _, err := probe()
		if err != nil {
			t.Fatal(err)
		}
		if want := 8112688.0/(1<<20) - reserve; total < want-1e-9 || total > want+1e-9 {
			t.Errorf("reserve %v GiB: total = %v GiB, want MemTotal - reserve = %v", reserve, total, want)
		}
	}
}
