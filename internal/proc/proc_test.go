package proc

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestAlive(t *testing.T) {
	self := os.Getpid()
	start := StartTicks(self)
	if start == 0 || !Alive(self, start) || !Alive(self, 0) {
		t.Fatal("current process reported dead")
	}
	if Alive(self, start+1) {
		t.Fatal("start time mismatch not detected")
	}
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if Alive(cmd.ProcessState.Pid(), 0) || Alive(0, 0) || Alive(-1, 0) {
		t.Fatal("dead process reported alive")
	}
}

func TestList(t *testing.T) {
	procs, err := List(os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range procs {
		if p.PID == os.Getpid() {
			if len(p.Argv) == 0 || p.Age < 0 {
				t.Fatalf("self entry %+v", p)
			}
			return
		}
	}
	t.Fatal("current process not listed")
}

func TestControllingTTY(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if n := controllingTTY(cmd.Process.Pid); n != 0 {
		t.Fatalf("new session has tty %d", n)
	}
	if n := controllingTTY(-5); n != -1 {
		t.Fatalf("missing process tty %d", n)
	}
}
