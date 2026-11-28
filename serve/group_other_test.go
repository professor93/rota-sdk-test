//go:build !unix

package serve_test

import "os/exec"

// ownGroup does nothing where there are no process groups to give cmd: the
// cases that use it run on Unix alone (onlyUnix), and are only built here.
func ownGroup(*exec.Cmd) {}

// killGroup kills cmd itself.
func killGroup(cmd *exec.Cmd) { _ = cmd.Process.Kill() }
