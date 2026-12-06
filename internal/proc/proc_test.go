package proc

import (
	"os/exec"
	"testing"
)

func TestOSAliveAndSelfPID(t *testing.T) {
	o := OS{PathEnv: "/bin:/usr/bin"}
	if !o.Alive(o.SelfPID()) {
		t.Fatalf("SelfPID %d reported not alive", o.SelfPID())
	}
	if o.Alive(0) || o.Alive(-1) {
		t.Fatalf("non-positive PID reported alive")
	}
	if o.AncestorPID() <= 0 {
		t.Fatalf("AncestorPID = %d, want > 0", o.AncestorPID())
	}

	// Start a short-lived child, verify Alive true while running and false after Wait.
	cmd := exec.Command("/bin/sleep", "10")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if !o.Alive(pid) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("running child PID %d reported not alive", pid)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if o.Alive(pid) {
		t.Fatalf("reaped child PID %d still reported alive", pid)
	}
}
