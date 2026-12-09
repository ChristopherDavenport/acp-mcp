//go:build !unix

package acpagent

import (
	"os"
	"os/exec"
)

func setProcessGroup(*exec.Cmd) {}

func signalGroup(cmd *exec.Cmd, _ bool) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill() // it may have exited already
	}
}

func signalOf(*os.ProcessState) (string, bool) { return "", false }

func processStart(int) string { return "" }

func killGroup(int) {}
