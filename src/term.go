package main

import (
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

func termios(set *syscall.Termios) (t syscall.Termios, ok bool) {
	req := uintptr(syscall.TCGETS)
	p := &t
	if set != nil {
		req, p = syscall.TCSETS, set
	}
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), req, uintptr(unsafe.Pointer(p)))
	return t, e == 0
}

func terminal() bool { _, ok := termios(nil); return ok }

// hide switches off the echo, so that a password is not shown. The returned function switches it on again.
func hide() func() {
	old, ok := termios(nil)
	if !ok {
		return func() {}
	}
	t := old
	t.Lflag &^= syscall.ECHO
	termios(&t)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		select {
		case <-sig:
			termios(&old)
			os.Exit(1)
		case <-done:
		}
	}()
	return func() { signal.Stop(sig); close(done); termios(&old) }
}
