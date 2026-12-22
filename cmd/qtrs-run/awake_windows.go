package main

import (
	"runtime"
	"syscall"
)

// keepAwake prevents idle sleep while this program runs. The request belongs to
// a thread, so one is kept for it.
func keepAwake() {
	const continuous, systemRequired = 0x80000000, 0x00000001
	go func() {
		runtime.LockOSThread()
		p := syscall.NewLazyDLL("kernel32.dll").NewProc("SetThreadExecutionState")
		if r, _, _ := p.Call(uintptr(continuous | systemRequired)); r == 0 {
			say("could not prevent sleep; turn sleep off in the Windows power settings")
		}
		select {}
	}()
}
