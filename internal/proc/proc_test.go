package proc

import (
	"os"
	"os/exec"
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
