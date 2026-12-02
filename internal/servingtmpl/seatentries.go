// seatentries.go - what a serving config states about each seat, for a reader that has to tell the
// seats' engines apart.
//
// seatparallel.go reads one thing about one seat (its slot count). The active-backend report
// (internal/backendchain) needs three other things about EVERY seat: the command line llama-swap runs
// for it (the engine is named there, or by a wrapper script), the address it listens on, and the path
// llama-swap polls to decide it is ready (`checkEndpoint`). They are read here, from the same parse and
// the same macro rules as the slot count, so "what the entry says" is one reading.
package servingtmpl

import (
	"fmt"
	"sort"
	"strings"

	"github.com/dmmdea/offload-harness/internal/servingcfg"
)

// SeatEntry is one `models:` entry of a serving config as llama-swap would run it.
type SeatEntry struct {
	// ID is the entry's key: the canonical model id llama-swap lists it under.
	ID string
	// Aliases are the entry's other names (`aliases:`), in file order.
	Aliases []string
	// Cmd is the entry's command with every `${macro}` replaced by its text, the way the command
	// reaches the process spawner. Empty when the entry states none.
	Cmd string
	// Proxy is the entry's `proxy:` address, empty when it states none (llama-swap then derives one
	// from ${PORT} at load time, so the file cannot say where the seat listens).
	Proxy string
	// CheckEndpoint is the entry's `checkEndpoint:`: the path llama-swap polls on the seat until it
	// answers. Empty when the entry states none (llama-swap's own default is /health); the word
	// `none` switches the poll off and is kept as written.
	CheckEndpoint string
}

// Names lists the id first and then every alias.
func (e SeatEntry) Names() []string {
	return append([]string{e.ID}, e.Aliases...)
}

// Answers reports whether name is the entry's id or one of its aliases, ignoring case and padding,
// the way llama-swap resolves a model name.
func (e SeatEntry) Answers(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, n := range e.Names() {
		if strings.EqualFold(strings.TrimSpace(n), name) {
			return true
		}
	}
	return false
}

// SeatEntries parses a serving config and returns every entry under `models:`, sorted by id. A text
// that is not YAML is an error, never an empty list: "the file lists no seats" and "the file could
// not be read" are different facts.
func SeatEntries(text string) ([]SeatEntry, error) {
	doc, err := servingcfg.ParseSwapYAML([]byte(text))
	if err != nil {
		return nil, fmt.Errorf("the serving config is not parseable YAML")
	}
	macros := servingcfg.MacroTable(doc.Macros)
	ids := make([]string, 0, len(doc.Models))
	for id := range doc.Models {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]SeatEntry, 0, len(ids))
	for _, id := range ids {
		m := doc.Models[id]
		e := SeatEntry{ID: id}
		for _, a := range m.Aliases {
			if s := strings.TrimSpace(a); s != "" {
				e.Aliases = append(e.Aliases, s)
			}
		}
		if m.Cmd != "" {
			e.Cmd = strings.TrimSpace(servingcfg.ExpandMacros(m.Cmd, macros))
		}
		if m.Proxy != "" {
			e.Proxy = strings.TrimSpace(servingcfg.ExpandMacros(m.Proxy, macros))
		}
		if m.CheckEndpoint != "" {
			e.CheckEndpoint = strings.TrimSpace(m.CheckEndpoint)
		}
		out = append(out, e)
	}
	return out, nil
}
