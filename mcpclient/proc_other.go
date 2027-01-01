//go:build !unix

package mcpclient

import "os/exec"

// Without process groups only the started process itself is stopped.
func ownGroup(*exec.Cmd)  {}
func stopGroup(*exec.Cmd) {}
