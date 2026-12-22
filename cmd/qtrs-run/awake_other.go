//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strconv"
)

func keepAwake() { _ = exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid())).Start() }
