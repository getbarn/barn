package supervisor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Each run's command leads its own session, and a process belongs to the run
// if it is in that session. A process group isn't enough: a command may move
// what it starts to another group, as Laravel's `artisan serve` does with
// several workers. Nor is descent from the command: once a parent exits, its
// children can't be traced back to it.
//
// A process that starts a session of its own (setsid) leaves the run. It
// never makes the run ready, since Barn couldn't be sure to stop it.

// killTimeout is how long killSession waits for killed processes to go.
// One can stay, such as one running as another user.
const killTimeout = time.Second

// inSession reports whether pid is running, not a zombie, in session sid.
func inSession(pid, sid int) bool {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil { // it may have exited
		return false
	}
	// pid (comm) state ppid pgrp session ...; comm may contain spaces and
	// parens.
	f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
	return len(f) > 3 && f[0] != "Z" && f[0] != "X" && f[3] == strconv.Itoa(sid)
}

// sessionPIDs returns the processes running in session sid.
func sessionPIDs(sid int) ([]int, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, name := range names {
		if pid, err := strconv.Atoi(name); err == nil && inSession(pid, sid) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// signalSession sends sig once to every process in session sid.
func signalSession(sid int, sig syscall.Signal) error {
	pids, err := sessionPIDs(sid)
	// The leader's group is signalled as one, so nothing it forks meanwhile
	// is missed, and even if /proc can't be read.
	errs := []error{err, ignoreGone(syscall.Kill(-sid, sig))}
	for _, pid := range pids {
		if pgid, err := syscall.Getpgid(pid); err != nil || pgid == sid {
			continue
		}
		errs = append(errs, ignoreGone(syscall.Kill(pid, sig)))
	}
	return errors.Join(errs...)
}

func ignoreGone(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// waitSessionEmpty waits until nothing runs in session sid, or ctx is done.
func waitSessionEmpty(ctx context.Context, sid int) {
	for {
		if pids, err := sessionPIDs(sid); err != nil || len(pids) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// killSession sends SIGKILL to every process in session sid until none is
// left, since one may fork while the others are being killed.
func killSession(sid int) error {
	deadline := time.Now().Add(killTimeout)
	for {
		err := signalSession(sid, syscall.SIGKILL)
		pids, listErr := sessionPIDs(sid)
		if listErr != nil {
			return listErr
		}
		if len(pids) == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.Join(fmt.Errorf("processes %v are still running", pids), err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
