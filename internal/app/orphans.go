package app

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// stopLeftAgents ends the agents a crashed dashboard left behind: each runs in a process group of its own, survives a
// SIGKILL of the dashboard and would go on changing the workspace next to the run that continues its work. A process is
// touched only when it still works in the directory of its run, so a reused pid is left alone.
func (s *Service) stopLeftAgents() {
	left, _ := s.DB.LeftAgents()
	for _, a := range left {
		if a.PID <= 1 || a.PID == os.Getpid() || !worksIn(a.PID, a.WorkDir) {
			continue
		}
		target := a.PID
		if pgid, err := syscall.Getpgid(a.PID); err == nil && pgid == a.PID {
			target = -a.PID // with the shell commands it started
		}
		if err := syscall.Kill(target, syscall.SIGKILL); err != nil {
			continue
		}
		for i := 0; i < 50 && worksIn(a.PID, a.WorkDir); i++ {
			time.Sleep(20 * time.Millisecond)
		}
		fmt.Printf("stopped the agent of run #%d left by the previous process (pid %d)\n", a.RunID, a.PID)
	}
}

func worksIn(pid int, dir string) bool {
	if dir == "" {
		return false
	}
	cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
	return err == nil && samePath(filepath.Clean(cwd), dir)
}
