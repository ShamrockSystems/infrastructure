package observe

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Process is one leaf of the foreground process tree, used only to answer
// "what command is running right now". Bridges and MCP servers are processes
// too, so this is deliberately not used as a children signal.
type Process struct {
	PID       int
	Name      string
	Argv      []string
	Cwd       string
	StartedAt time.Time
}

// ProcTree finds the newest leaf descendant of a foreground process.
type ProcTree interface {
	NewestLeaf(pid int) (Process, bool)
}

// ProcFS reads Linux /proc. Tests substitute a fake ProcTree on HCLayer.
type ProcFS struct{}

func (ProcFS) NewestLeaf(pid int) (Process, bool) { return newestLeafProc(pid) }

type procStat struct {
	pid   int
	ppid  int
	comm  string
	start uint64
}

// newestLeafProc walks /proc for the descendants of root and returns the leaf
// with the newest start time (ties go to the higher pid).
func newestLeafProc(root int) (Process, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return Process{}, false
	}
	procs := make(map[int]procStat)
	children := make(map[int][]int)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		st, ok := readProcStat(pid)
		if !ok {
			continue
		}
		procs[pid] = st
		children[st.ppid] = append(children[st.ppid], pid)
	}
	if _, ok := procs[root]; !ok {
		return Process{}, false
	}

	// Collect the subtree rooted at root iteratively so a deep tree can't
	// overflow the stack.
	var leaves []procStat
	stack := []int{root}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		kids := children[p]
		if len(kids) == 0 {
			if st, ok := procs[p]; ok {
				leaves = append(leaves, st)
			}
			continue
		}
		stack = append(stack, kids...)
	}
	if len(leaves) == 0 {
		return Process{}, false
	}
	best := leaves[0]
	for _, l := range leaves[1:] {
		if l.start > best.start || (l.start == best.start && l.pid > best.pid) {
			best = l
		}
	}

	argv := readCmdline(best.pid)
	name := best.comm
	if len(argv) > 0 && argv[0] != "" {
		name = filepath.Base(argv[0])
	}
	cwd := ""
	if link, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(best.pid), "cwd")); err == nil {
		cwd = link
	}
	var started time.Time
	if best.start > 0 {
		if boot, ok := procBootTime(); ok {
			// Linux USER_HZ is 100 on the architectures this fleet runs.
			sec := int64(boot) + int64(best.start/100)
			nsec := int64(best.start%100) * 10_000_000
			started = time.Unix(sec, nsec).UTC()
		}
	}
	return Process{PID: best.pid, Name: name, Argv: argv, Cwd: cwd, StartedAt: started}, true
}

func readProcStat(pid int) (procStat, bool) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return procStat{}, false
	}
	s := string(raw)
	open := strings.IndexByte(s, '(')
	close := strings.LastIndexByte(s, ')')
	if open < 0 || close < open || close+2 >= len(s) {
		return procStat{}, false
	}
	comm := s[open+1 : close]
	fields := strings.Fields(s[close+2:])
	// fields[0] is state (field 3); ppid is field 4; starttime is field 22.
	if len(fields) < 20 {
		return procStat{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procStat{}, false
	}
	start, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return procStat{}, false
	}
	return procStat{pid: pid, ppid: ppid, comm: comm, start: start}, true
}

func readCmdline(pid int) []string {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(raw) == 0 {
		return nil
	}
	parts := strings.Split(string(raw), "\x00")
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

func procBootTime() (uint64, bool) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			v, err := strconv.ParseUint(strings.TrimSpace(rest), 10, 64)
			return v, err == nil
		}
	}
	return 0, false
}
