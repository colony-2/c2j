package toolenv

import (
	"encoding/json"

	shared "github.com/colony-2/c2j-packages/toolenv"
	"github.com/colony-2/c2j/pkg/execution"
)

type PythonEnvironment = shared.PythonEnvironment

type PythonDiagnostic struct {
	Scope       string            `json:"scope"`
	Outcome     string            `json:"outcome"`
	WallMS      int64             `json:"wall_ms"`
	Requested   *execution.Python `json:"requested"`
	Identity    string            `json:"identity,omitempty"`
	Executable  string            `json:"executable,omitempty"`
	Version     string            `json:"version,omitempty"`
	Resolved    json.RawMessage   `json:"resolved,omitempty"`
	CommandLogs []string          `json:"command_logs,omitempty"`
}
