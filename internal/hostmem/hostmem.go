// Package hostmem reads the host's memory and a process's resident memory
// from the files the kernel keeps under /proc.
package hostmem

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// MeminfoPath is the host's meminfo file.
const MeminfoPath = "/proc/meminfo"

// StatusPath returns the status file of process pid.
func StatusPath(pid int) string { return "/proc/" + strconv.Itoa(pid) + "/status" }

// Meminfo returns MemTotal and MemAvailable of the meminfo file at path, in
// MiB rounded down. A missing field fails as meminfo: no <field>.
func Meminfo(path string) (totalMiB, availableMiB int, err error) {
	kb, err := fields(path, "meminfo", "MemTotal", "MemAvailable")
	if err != nil {
		return 0, 0, err
	}
	return kb[0] / 1024, kb[1] / 1024, nil
}

// RssAnon returns RssAnon of the process status file at path, in MiB
// rounded down. A missing field fails as status: no RssAnon.
func RssAnon(path string) (mib int, err error) {
	kb, err := fields(path, "status", "RssAnon")
	if err != nil {
		return 0, err
	}
	return kb[0] / 1024, nil
}

// fields returns the kB values of the named fields of the file at path, in
// the order of names, from lines of the form "Name: value kB". A field that
// is missing or whose value is not a number fails with kind as the prefix of
// the message.
func fields(path, kind string, names ...string) ([]int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	found := make(map[string]int, len(names))
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		for _, want := range names {
			if name != want {
				continue
			}
			v, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(rest), " kB"))
			if err != nil {
				return nil, fmt.Errorf("%s: bad %s %q", kind, name, strings.TrimSpace(rest))
			}
			found[name] = v
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	out := make([]int, len(names))
	for i, name := range names {
		v, ok := found[name]
		if !ok {
			return nil, fmt.Errorf("%s: no %s", kind, name)
		}
		out[i] = v
	}
	return out, nil
}
