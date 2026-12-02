package servingcfg

import (
	"fmt"
	"regexp"

	"gopkg.in/yaml.v3"
)

// SwapConfig is the shared parsed view of a llama-swap YAML serving config.
// Every package that reads llama-swap.yaml (pin placement, co-residency guard,
// seat inventory, update self-check/smoke-gate, installer render guards) parses
// through ParseSwapYAML so the schema and macro expansion live in one place.
type SwapConfig struct {
	Macros  any                    `yaml:"macros"`
	Models  map[string]ModelConfig `yaml:"models"`
	Groups  map[string]GroupConfig `yaml:"groups"`
	Matrix  *MatrixConfig          `yaml:"matrix"`
	Routing RoutingConfig          `yaml:"routing"`
}

// ModelConfig is one entry under `models:` in llama-swap.yaml.
type ModelConfig struct {
	Aliases       []string `yaml:"aliases"`
	Cmd           string   `yaml:"cmd"`
	Env           []string `yaml:"env"`
	Proxy         string   `yaml:"proxy"`
	CheckEndpoint string   `yaml:"checkEndpoint"`
	TTL           *int     `yaml:"ttl"`
}

// GroupConfig is one entry under `groups:` or `routing.router.settings.groups:`.
// Swap and Exclusive are pointers because llama-swap defaults both to true, so
// an absent key and an explicit false must stay distinguishable.
type GroupConfig struct {
	Swap       *bool    `yaml:"swap"`
	Exclusive  *bool    `yaml:"exclusive"`
	Persistent bool     `yaml:"persistent"`
	Members    []string `yaml:"members"`
}

// MatrixConfig is the `matrix:` or `routing.router.settings.matrix:` block.
type MatrixConfig struct {
	Vars       map[string]string `yaml:"vars"`
	EvictCosts map[string]int    `yaml:"evict_costs"`
	Sets       map[string]string `yaml:"sets"`
}

// RoutingConfig is the `routing:` block selecting the llama-swap router engine.
type RoutingConfig struct {
	Router struct {
		Use      string `yaml:"use"`
		Settings struct {
			Matrix *MatrixConfig          `yaml:"matrix"`
			Groups map[string]GroupConfig `yaml:"groups"`
		} `yaml:"settings"`
	} `yaml:"router"`
}

// ParseSwapYAML parses a llama-swap YAML serving config into SwapConfig.
func ParseSwapYAML(raw []byte) (SwapConfig, error) {
	var cfg SwapConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return SwapConfig{}, fmt.Errorf("not parseable YAML: %w", err)
	}
	return cfg, nil
}

// MacroTable normalizes the raw `macros:` YAML value into a string lookup map.
func MacroTable(raw any) map[string]string {
	out := map[string]string{}
	switch m := raw.(type) {
	case map[string]any:
		for k, v := range m {
			if v != nil {
				out[k] = fmt.Sprint(v)
			}
		}
	case map[string]string:
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

var swapMacroRef = regexp.MustCompile(`\$\{([A-Za-z0-9_.-]+)\}`)

// ExpandMacros replaces `${name}` macro references in s using macros (up to 6
// passes for nested macros). Unknown references are left untouched.
func ExpandMacros(s string, macros map[string]string) string {
	if len(macros) == 0 || s == "" {
		return s
	}
	for i := 0; i < 6; i++ {
		next := swapMacroRef.ReplaceAllStringFunc(s, func(m string) string {
			name := m[2 : len(m)-1]
			if v, ok := macros[name]; ok {
				return v
			}
			return m
		})
		if next == s {
			break
		}
		s = next
	}
	return s
}
