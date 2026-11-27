// Package launcher defines launch settings for ACP subprocesses.
package launcher

import (
	"fmt"
	"strings"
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
