// Package launcher defines launch settings for ACP subprocesses.
package launcher

import (
	"fmt"
	"strings"

	"github.com/agent-guide/agent-gateway/internal/strictjson"
)

// Launcher specifies how to start a deployment-owned ACP v1 stdio adapter.
// Args are fixed startup arguments. CWDFlag names the adapter's optional
// working-directory argument. Each Agent supplies the directory.
type Launcher struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
	CWDFlag string   `json:"cwd_flag,omitempty"`
}

type Launchers map[string]Launcher

// Definition stores a deployment launcher under its reference name.
type Definition struct {
	ID string `json:"id"`
	Launcher
}

func DecodeDefinition(data []byte) (Definition, error) {
	var def Definition
	if err := def.UnmarshalJSON(data); err != nil {
		return Definition{}, err
	}
	return def, def.Validate()
}

func (def *Definition) UnmarshalJSON(data []byte) error {
	type plain Definition
	var value plain
	if err := strictjson.Decode(data, &value, 4<<20, 16); err != nil {
		return fmt.Errorf("decode ACP launcher: %w", err)
	}
	*def = Definition(value)
	def.Normalize()
	return nil
}

func (def *Definition) Normalize() {
	def.Command = strings.TrimSpace(def.Command)
}

func (def Definition) Validate() error {
	if err := ValidateLauncherName(def.ID); err != nil {
		return err
	}
	return def.Launcher.Validate()
}

func (def Definition) ValidateCustom() error {
	if IsBuiltin(def.ID) {
		return fmt.Errorf("ACP launcher %q is a reserved built-in name", def.ID)
	}
	return def.Validate()
}

func IsBuiltin(name string) bool {
	_, ok := DefaultLaunchers()[name]
	return ok
}

// DefaultLaunchers describes the ACP executables bundled in the distribution.
func DefaultLaunchers() Launchers {
	return Launchers{
		"codex":    codexLauncher(),
		"opencode": openCodeLauncher(),
	}
}

// ValidateLauncherName checks a deployment launcher ID.
func ValidateLauncherName(name string) error {
	if name == "" || strings.TrimSpace(name) != name || strings.ContainsRune(name, 0) {
		return fmt.Errorf("ACP launcher name must be nonempty and contain no surrounding whitespace or NUL")
	}
	return nil
}

// Validate checks the executable and argument vector.
func (l Launcher) Validate() error {
	if strings.TrimSpace(l.Command) == "" || strings.ContainsRune(l.Command, 0) {
		return fmt.Errorf("command must be nonempty and contain no NUL")
	}
	if strings.ContainsRune(l.CWDFlag, 0) {
		return fmt.Errorf("cwd_flag must contain no NUL")
	}
	return ValidateArgs(l.Args)
}

// ValidateArgs checks whether the arguments can be passed to a subprocess.
func ValidateArgs(args []string) error {
	for _, arg := range args {
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("arguments must contain no NUL")
		}
	}
	return nil
}
