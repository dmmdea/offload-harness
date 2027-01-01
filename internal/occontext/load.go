package occontext

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// The JSON shapes opencode 1.18 writes into message.data and part.data (only the fields
// read here). A field opencode drops simply reads as its zero value.
type messageData struct {
	Role       string          `json:"role"`
	Agent      string          `json:"agent"`
	ModelID    string          `json:"modelID"`
	ProviderID string          `json:"providerID"`
	Summary    json.RawMessage `json:"summary"` // true on a compaction summary; an object on user messages
	Tokens     *struct {
		Total     int `json:"total"`
		Input     int `json:"input"`
		Output    int `json:"output"`
		Reasoning int `json:"reasoning"`
		Cache     struct {
			Read  int `json:"read"`
			Write int `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

type partData struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Synthetic bool   `json:"synthetic"`
	Time      *struct {
		Start int64 `json:"start"`
	} `json:"time"`
	Tool  string `json:"tool"`
	State *struct {
		Status string          `json:"status"`
		Output json.RawMessage `json:"output"`
		Error  string          `json:"error"`
	} `json:"state"`
	Auto     bool `json:"auto"`
	Overflow bool `json:"overflow"`
}

func fromMillis(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(v)
}

// rawText is a JSON string's value, or the raw JSON when the value is not a string.
func rawText(r json.RawMessage) string {
	if len(r) == 0 || string(r) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(r, &s); err == nil {
		return s
	}
	return string(r)
}

// Load reads sessions, messages and parts from an opened copy. It supports both
// opencode v2 (session_v2, session_message, session_part) and v1 (session, message,
// part) schemas. Rows whose data does not parse are counted in Store.Unparsed,
// never silently dropped.
func Load(db *sql.DB) (*Store, error) {
	hasTable := func(name string) (bool, error) {
		var n int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&n); err != nil {
			return false, err
		}
		return n > 0, nil
	}
	v2Session, err := hasTable("session_v2")
	if err != nil {
		return nil, err
	}
	v2Msg, err := hasTable("session_message")
	if err != nil {
		return nil, err
	}
	v2Part, err := hasTable("session_part")
	if err != nil {
		return nil, err
	}
	if v2Session && v2Msg {
		return loadV2(db, v2Part)
	}
	for _, table := range []string{"session", "message", "part"} {
		ok, err := hasTable(table)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("not an opencode session store: no %q table", table)
		}
	}
	return loadV1(db)
}

func loadV1(db *sql.DB) (*Store, error) {
	s := &Store{Messages: map[string][]Message{}}

	rows, err := db.Query("SELECT id, COALESCE(parent_id, ''), title, time_created FROM session ORDER BY time_created, id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ss Session
		var created int64
		if err := rows.Scan(&ss.ID, &ss.ParentID, &ss.Title, &created); err != nil {
			rows.Close()
			return nil, err
		}
		ss.Created = fromMillis(created)
		s.Sessions = append(s.Sessions, ss)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	parts := map[string][]Part{}
	rows, err = db.Query("SELECT id, message_id, time_created, data FROM part ORDER BY message_id, id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, mid, data string
		var created int64
		if err := rows.Scan(&id, &mid, &created, &data); err != nil {
			rows.Close()
			return nil, err
		}
		var pd partData
		if err := json.Unmarshal([]byte(data), &pd); err != nil {
			s.Unparsed++
			continue
		}
		p := Part{ID: id, Type: pd.Type, Created: fromMillis(created), Text: pd.Text, Synthetic: pd.Synthetic,
			Tool: pd.Tool, Auto: pd.Auto, Overflow: pd.Overflow}
		if pd.Time != nil {
			p.Start = fromMillis(pd.Time.Start)
		}
		if pd.State != nil {
			if pd.State.Status == "error" {
				p.ToolOut = pd.State.Error
			} else {
				p.ToolOut = rawText(pd.State.Output)
			}
		}
		parts[mid] = append(parts[mid], p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = db.Query("SELECT id, session_id, time_created, data FROM message ORDER BY session_id, time_created, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sid, data string
		var created int64
		if err := rows.Scan(&id, &sid, &created, &data); err != nil {
			return nil, err
		}
		var md messageData
		if err := json.Unmarshal([]byte(data), &md); err != nil {
			s.Unparsed++
			continue
		}
		m := Message{ID: id, SessionID: sid, Role: md.Role, Agent: md.Agent, Provider: md.ProviderID, Model: md.ModelID,
			Created: fromMillis(md.Time.Created), Completed: fromMillis(md.Time.Completed),
			Summary: strings.TrimSpace(string(md.Summary)) == "true", Parts: parts[id]}
		if m.Created.IsZero() {
			m.Created = fromMillis(created)
		}
		if md.Tokens != nil {
			m.Tokens = Tokens{Input: md.Tokens.Input, Output: md.Tokens.Output, Reasoning: md.Tokens.Reasoning,
				CacheRead: md.Tokens.Cache.Read, CacheWrite: md.Tokens.Cache.Write, Total: md.Tokens.Total}
		}
		s.Messages[sid] = append(s.Messages[sid], m)
	}
	return s, rows.Err()
}

// v2 message.data / part.data JSON shapes (packages/schema/src/session-message.ts).
type v2MessageData struct {
	Agent string `json:"agent"`
	Model *struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Text    string             `json:"text"`
	Summary string             `json:"summary"`
	Reason  string             `json:"reason"`
	Status  string             `json:"status"`
	Content []v2AssistantPart  `json:"content"`
	Tokens  *struct {
		Input     int `json:"input"`
		Output    int `json:"output"`
		Reasoning int `json:"reasoning"`
		Cache     struct {
			Read  int `json:"read"`
			Write int `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	Time *struct {
		Created    int64 `json:"created"`
		FirstToken int64 `json:"firstToken"`
		Streamed   int64 `json:"streamed"`
		Completed  int64 `json:"completed"`
	} `json:"time"`
}

type v2AssistantPart struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Text  string `json:"text"`
	State *struct {
		Status  string          `json:"status"`
		Content json.RawMessage `json:"content"`
		Error   json.RawMessage `json:"error"`
	} `json:"state"`
	Time *struct {
		Created   int64 `json:"created"`
		Ran       int64 `json:"ran"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

func v2ContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &items); err == nil {
		var b strings.Builder
		for _, it := range items {
			if it.Text != "" {
				b.WriteString(it.Text)
			}
		}
		return b.String()
	}
	return rawText(raw)
}

func v2PartFromContent(id string, created int64, p v2AssistantPart) Part {
	out := Part{ID: id, Type: p.Type, Created: fromMillis(created), Text: p.Text, Tool: p.Name}
	if p.Time != nil {
		if p.Time.Created > 0 {
			out.Created = fromMillis(p.Time.Created)
		}
		if p.Time.Ran > 0 {
			out.Start = fromMillis(p.Time.Ran)
		}
	}
	if p.Type == "tool" && p.State != nil {
		if p.State.Status == "error" {
			out.ToolOut = rawText(p.State.Error)
		} else {
			out.ToolOut = v2ContentText(p.State.Content)
		}
	}
	return out
}

func loadV2(db *sql.DB, hasPartTable bool) (*Store, error) {
	s := &Store{Messages: map[string][]Message{}}

	rows, err := db.Query("SELECT id, COALESCE(parent_id, ''), COALESCE(title, ''), time_created FROM session_v2 ORDER BY time_created, id")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var ss Session
		var created int64
		if err := rows.Scan(&ss.ID, &ss.ParentID, &ss.Title, &created); err != nil {
			rows.Close()
			return nil, err
		}
		ss.Created = fromMillis(created)
		s.Sessions = append(s.Sessions, ss)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	parts := map[string][]Part{}
	if hasPartTable {
		rows, err = db.Query("SELECT message_id, ordinal, COALESCE(call_id, ''), time_created, data FROM session_part ORDER BY message_id, ordinal")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var mid, callID, data string
			var ordinal int
			var created int64
			if err := rows.Scan(&mid, &ordinal, &callID, &created, &data); err != nil {
				rows.Close()
				return nil, err
			}
			var pd v2AssistantPart
			if err := json.Unmarshal([]byte(data), &pd); err != nil {
				s.Unparsed++
				continue
			}
			pid := pd.ID
			if pid == "" {
				pid = callID
			}
			if pid == "" {
				pid = fmt.Sprintf("%s#%d", mid, ordinal)
			}
			parts[mid] = append(parts[mid], v2PartFromContent(pid, created, pd))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	rows, err = db.Query("SELECT id, session_id, type, time_created, data FROM session_message ORDER BY session_id, seq, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sid, mtype, data string
		var created int64
		if err := rows.Scan(&id, &sid, &mtype, &created, &data); err != nil {
			return nil, err
		}
		var md v2MessageData
		if err := json.Unmarshal([]byte(data), &md); err != nil {
			s.Unparsed++
			continue
		}
		role := mtype
		switch mtype {
		case "assistant", "user":
			role = mtype
		case "synthetic", "system", "skill":
			role = "user"
		case "compaction":
			role = "assistant"
		default:
			continue // metadata rows (idle, agent-switched, model-switched, etc.)
		}
		m := Message{
			ID:        id,
			SessionID: sid,
			Role:      role,
			Agent:     md.Agent,
			Created:   fromMillis(created),
			Summary:   mtype == "compaction" && md.Status == "completed",
			Parts:     parts[id],
		}
		if md.Model != nil {
			m.Provider = md.Model.ProviderID
			m.Model = md.Model.ID
		}
		if mtype == "compaction" && m.Agent == "" {
			m.Agent = "compaction"
		}
		if md.Time != nil {
			if md.Time.Created > 0 {
				m.Created = fromMillis(md.Time.Created)
			}
			if md.Time.Completed > 0 {
				m.Completed = fromMillis(md.Time.Completed)
			}
			if md.Time.FirstToken > 0 {
				firstTok := fromMillis(md.Time.FirstToken)
				if len(m.Parts) > 0 && m.Parts[0].Start.IsZero() {
					m.Parts[0].Start = firstTok
				} else if len(m.Parts) == 0 {
					m.Parts = append(m.Parts, Part{ID: id + "#ft", Type: "text", Created: m.Created, Start: firstTok})
				}
			}
		}
		if md.Tokens != nil {
			total := md.Tokens.Input + md.Tokens.Output + md.Tokens.Reasoning + md.Tokens.Cache.Read + md.Tokens.Cache.Write
			m.Tokens = Tokens{
				Input:      md.Tokens.Input,
				Output:     md.Tokens.Output,
				Reasoning:  md.Tokens.Reasoning,
				CacheRead:  md.Tokens.Cache.Read,
				CacheWrite: md.Tokens.Cache.Write,
				Total:      total,
			}
		}
		if len(m.Parts) == 0 {
			switch mtype {
			case "user", "system", "skill":
				if md.Text != "" {
					m.Parts = []Part{{ID: id + "#0", Type: "text", Created: m.Created, Text: md.Text}}
				}
			case "synthetic":
				if md.Text != "" {
					m.Parts = []Part{{ID: id + "#0", Type: "text", Created: m.Created, Text: md.Text, Synthetic: true}}
				}
			case "compaction":
				m.Parts = []Part{{ID: id + "#0", Type: "compaction", Created: m.Created, Auto: md.Reason == "auto"}}
			case "assistant":
				for i, cp := range md.Content {
					pid := cp.ID
					if pid == "" {
						pid = fmt.Sprintf("%s#%d", id, i)
					}
					m.Parts = append(m.Parts, v2PartFromContent(pid, created, cp))
				}
			}
		}
		s.Messages[sid] = append(s.Messages[sid], m)
	}
	return s, rows.Err()
}

// ParseTime reads RFC 3339, or a local "YYYY-MM-DD[ HH:MM[:SS]]" (a T separator works too).
func ParseTime(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized time %q (want RFC 3339, or local YYYY-MM-DD[ HH:MM[:SS]])", s)
}

// ParseCutoff parses "[MODEL=]TIME": TIME alone applies to every model.
func ParseCutoff(s string) (Cutoff, error) {
	var c Cutoff
	if i := strings.LastIndex(s, "="); i >= 0 {
		c.Model = strings.TrimSpace(s[:i])
		s = s[i+1:]
		if c.Model == "" {
			return c, fmt.Errorf("cutoff %q: empty model before '='", s)
		}
	}
	t, err := ParseTime(s)
	if err != nil {
		return c, err
	}
	c.Since = t
	return c, nil
}
