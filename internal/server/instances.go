package server

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const rootFile = "goide-root"

// Instance is the state of one project's server.
type Instance struct {
	Root     string `json:"root"`
	StateDir string `json:"stateDir"`
	PID      int    `json:"pid,omitempty"` // 0 when no server runs
	MemoryMB int    `json:"memoryMB,omitempty"`
	pids     []int
}

// Instances lists every project that goide has indexed.
func Instances() ([]Instance, error) {
	base, err := stateBase()
	if err != nil {
		return nil, err
	}
	roots, _ := filepath.Glob(filepath.Join(base, "*", rootFile))
	if len(roots) == 0 {
		return nil, nil
	}
	ps, err := exec.Command("ps", "-axww", "-o", "pid=,rss=,command=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps: %w", err)
	}
	var out []Instance
	for _, path := range roots {
		root, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		in := Instance{Root: string(root), StateDir: filepath.Dir(path)}
		for _, line := range strings.Split(string(ps), "\n") {
			f := strings.Fields(line)
			if len(f) < 3 || !strings.Contains(line, "/intellij-server ") || !strings.Contains(line, "--unix-socket ") ||
				!strings.Contains(line, "--system-path "+in.StateDir+" ") {
				continue
			}
			pid, _ := strconv.Atoi(f[0])
			rss, _ := strconv.Atoi(f[1])
			in.pids = append(in.pids, pid)
			if in.PID == 0 || rss/1024 > in.MemoryMB {
				in.PID, in.MemoryMB = pid, rss/1024
			}
		}
		out = append(out, in)
	}
	return out, nil
}

// Stop ends the server, if it runs. With purge it also deletes the indexes.
func (in Instance) Stop(purge bool) error {
	for _, pid := range in.pids {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
			return err
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for _, pid := range in.pids {
		for syscall.Kill(pid, 0) == nil {
			if time.Now().After(deadline) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if purge {
		return os.RemoveAll(in.StateDir)
	}
	return nil
}
