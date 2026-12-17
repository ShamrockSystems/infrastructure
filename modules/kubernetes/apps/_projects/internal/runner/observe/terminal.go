package observe

import (
	"bytes"
	"encoding/json"
	"time"
)

// Status is one OSC 7501 record, as hc stores and prints it. It is also used
// for the entries of Terminal.Records (programs may report several things).
//
// hc's compact `ls --json` prints `status` as a bare string while `get --json`
// prints the whole object; UnmarshalJSON accepts either so the hc layer can
// consume both without a separate decoder.
type Status struct {
	App      string `json:"app,omitempty"`
	State    string `json:"state,omitempty"`
	Msg      string `json:"msg,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Progress *int   `json:"progress,omitempty"`
	Title    string `json:"title,omitempty"`
}

func (s *Status) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*s = Status{}
		return nil
	}
	if b[0] == '"' {
		var state string
		if err := json.Unmarshal(b, &state); err != nil {
			return err
		}
		*s = Status{State: state}
		return nil
	}
	type plain Status
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*s = Status(p)
	return nil
}

// Foreground is the terminal's foreground process group leader.
type Foreground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// Terminal is what the hc layer needs from `hc get --json` / `hc ls --all
// --json`: the OSC 7501 root status and extra records, the turn counter, the
// foreground process, and the fields that identify children by parent.
type Terminal struct {
	Address    string            `json:"address"`
	Name       string            `json:"name,omitempty"`
	Agent      string            `json:"agent,omitempty"`
	State      string            `json:"state,omitempty"`
	Status     Status            `json:"status,omitempty"`
	StatusMS   int64             `json:"status_ms,omitempty"`
	Turn       int               `json:"turn,omitempty"`
	Records    map[string]Status `json:"records,omitempty"`
	Foreground *Foreground       `json:"foreground,omitempty"`
	Parent     string            `json:"parent,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	Title      string            `json:"title,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Where      string            `json:"where,omitempty"`
	PID        int               `json:"pid,omitempty"`
	CreatedMS  int64             `json:"created_ms,omitempty"`
	FinishedMS int64             `json:"finished_ms,omitempty"`
	ExitCode   *int              `json:"exit_code,omitempty"`
	Reason     string            `json:"reason,omitempty"`
}

// ParseTerminal reads one `hc get --json` body.
func ParseTerminal(out []byte) (Terminal, error) {
	var t Terminal
	if err := json.Unmarshal(out, &t); err != nil {
		return Terminal{}, err
	}
	return t, nil
}

// RunState is the effective state the watchdog keys on: a finished terminal
// reads "finished", otherwise the program's own 7501 state (or idle when it
// never reported one).
func (t Terminal) RunState() string {
	if t.State == "finished" {
		return "finished"
	}
	if t.Status.State != "" {
		return t.Status.State
	}
	return "idle"
}

// StatusTime is when the 7501 root word last changed, if hc reported it.
func (t Terminal) StatusTime() time.Time {
	if t.StatusMS <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(t.StatusMS).UTC()
}
