// Package proc inspects processes through /proc where available.
package proc

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Root is the procfs mount point.
var Root = "/proc"

// StartTicks returns the start time of pid in clock ticks since boot, or 0 if
// it cannot be determined.
func StartTicks(pid int) uint64 {
	fields, err := statFields(pid)
	if err != nil || len(fields) < 20 {
		return 0
	}
	v, _ := strconv.ParseUint(fields[19], 10, 64)
	return v
}

// statFields returns the fields of /proc/pid/stat after the command name.
func statFields(pid int) ([]string, error) {
	data, err := os.ReadFile(Root + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return nil, err
	}
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return nil, errors.New("malformed stat")
	}
	return strings.Fields(string(data[i+1:])), nil
}

// Alive reports whether pid exists and, when start is non-zero, still has the
// same start time, guarding against pid reuse.
func Alive(pid int, start uint64) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if fields, err := statFields(pid); err == nil && len(fields) > 0 && fields[0] == "Z" {
		return false
	}
	if start != 0 {
		if cur := StartTicks(pid); cur != 0 && cur != start {
			return false
		}
	}
	return true
}

// Info describes a process for the reaper.
type Info struct {
	PID     int
	UID     int
	Argv    []string
	Age     time.Duration
	Start   uint64
	Cgroup  string
	Environ []string
	// TTY is the controlling terminal device number, 0 when there is none.
	TTY int
}

// controllingTTY returns the tty_nr field of /proc/pid/stat, or -1 if unknown.
func controllingTTY(pid int) int {
	fields, err := statFields(pid)
	if err != nil || len(fields) < 5 {
		return -1
	}
	n, err := strconv.Atoi(fields[4])
	if err != nil {
		return -1
	}
	return n
}

const clockTicks = 100

// List returns processes owned by uid with their command line, age and cgroup.
func List(uid int) ([]Info, error) {
	entries, err := os.ReadDir(Root)
	if err != nil {
		return nil, err
	}
	uptime, err := readUptime()
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		var st syscall.Stat_t
		if err := syscall.Stat(Root+"/"+e.Name(), &st); err != nil || int(st.Uid) != uid {
			continue
		}
		cmd, err := os.ReadFile(Root + "/" + e.Name() + "/cmdline")
		if err != nil || len(cmd) == 0 {
			continue
		}
		start := StartTicks(pid)
		info := Info{
			PID:   pid,
			UID:   uid,
			Argv:  splitNul(cmd),
			Start: start,
			Age:   uptime - time.Duration(start)*time.Second/clockTicks,
			TTY:   controllingTTY(pid),
		}
		if cg, err := os.ReadFile(Root + "/" + e.Name() + "/cgroup"); err == nil {
			info.Cgroup = string(cg)
		}
		if env, err := os.ReadFile(Root + "/" + e.Name() + "/environ"); err == nil {
			info.Environ = splitNul(env)
		}
		out = append(out, info)
	}
	return out, nil
}

func readUptime() (time.Duration, error) {
	data, err := os.ReadFile(Root + "/uptime")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0, errors.New("malformed uptime")
	}
	secs, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0, err
	}
	return time.Duration(secs * float64(time.Second)), nil
}

func splitNul(b []byte) []string {
	b = bytes.TrimRight(b, "\x00")
	if len(b) == 0 {
		return nil
	}
	parts := bytes.Split(b, []byte{0})
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = string(p)
	}
	return out
}

// SelfCgroup returns the cgroup v2 path of the current process, or "".
func SelfCgroup() string {
	data, err := os.ReadFile(Root + "/self/cgroup")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return strings.TrimSpace(rest)
		}
	}
	return ""
}
