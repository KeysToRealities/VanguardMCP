// Package patterns recognizes common failures in log messages (OOM kills,
// segfaults, core dumps, failed services, ports already in use, full disks)
// so they can be found by name instead of by searching raw text.
package patterns

import "regexp"

// Version identifies the current rule set. Change it whenever a rule is
// added or edited: the collector compares it with the version stored in the
// database and re-tags existing rows when they differ.
const Version = "1"

// Pattern names stored in the logs.pattern column.
const (
	OOMKill       = "oom_kill"
	Segfault      = "segfault"
	CoreDump      = "core_dump"
	ServiceFailed = "service_failed"
	PortInUse     = "port_in_use"
	DiskFull      = "disk_full"
)

var (
	// Kernel OOM killer, system-wide or per cgroup:
	//   Out of memory: Killed process 4242 (stress) total-vm:..., anon-rss:1048576kB, ...
	//   Memory cgroup out of memory: Killed process 4242 (python3) total-vm:...
	kernelOOM = regexp.MustCompile(`(Memory cgroup out of memory|Out of memory): Killed process (\d+) \(([^)]*)\)`)
	anonRSS   = regexp.MustCompile(`anon-rss:(\d+)kB`)

	// systemd-oomd, the userspace OOM killer Ubuntu and Fedora enable by default:
	//   Killed /user.slice/.../app-firefox-1234.scope due to memory pressure for ...
	//   Killed /user.slice/.../foo.service due to memory used (7.8G) / total (7.6G) and swap used ...
	oomd = regexp.MustCompile(`^systemd-oomd: Killed (/\S+) due to (memory pressure|memory used|swap used)`)

	// Kernel report of an unhandled SIGSEGV (needs debug.exception-trace=1, the default):
	//   a.out[4242]: segfault at 0 ip 000055d0c3c4b139 sp 00007ffc7a0c1e60 error 6 in a.out[1139,55d0c3c4a000+1000]
	segfault = regexp.MustCompile(`(\S+)\[(\d+)\]: segfault at ([0-9a-f]+) ip ([0-9a-f]+) sp [0-9a-f]+ error (\d+)(?: in ([^\[\s]+))?`)

	// systemd-coredump, after it has written the core:
	//   Process 4242 (a.out) of user 1000 dumped core.
	coreDump = regexp.MustCompile(`^systemd-coredump: Process (\d+) \((.*?)\) of user (\d+) dumped core`)

	// systemd giving up on a unit, once per failure:
	//   foo.service: Failed with result 'exit-code'.
	serviceFailed = regexp.MustCompile(`^systemd: (\S+\.(?:service|socket|mount|timer|scope|path|swap|automount|target|slice)): Failed with result '([^']+)'`)

	// EADDRINUSE as printed by libc, Go, Python, nginx and friends.
	portInUse = regexp.MustCompile(`(?i)address already in use|\bEADDRINUSE\b`)
	// A port next to an address (":8080", "0.0.0.0:80", "[::]:443") or after
	// the word "port". Clock times like 12:34:56 don't match.
	port = regexp.MustCompile(`(?:(?:^|[\s(=\]])|\d+\.\d+\.\d+\.\d+|localhost):(\d{2,5})\b|\bport[ =:]*(\d{2,5})\b`)

	// ENOSPC as printed by libc and most runtimes.
	diskFull = regexp.MustCompile(`(?i)no space left on device|\bENOSPC\b`)
)

// Detect returns the pattern a stored log row matches and the details it
// extracted, or "" and nil when it matches none. source, unit and message are
// the row's columns as stored: message includes the "identifier: " prefix the
// collector adds. Kernel-only texts are matched only on kernel rows, so a
// program that merely prints a similar string isn't mistaken for the kernel.
func Detect(source, unit, message string) (string, map[string]string) {
	if source == "kernel" {
		if m := kernelOOM.FindStringSubmatch(message); m != nil {
			d := map[string]string{"killer": "kernel", "pid": m[2], "process": m[3], "scope": "system"}
			if m[1] == "Memory cgroup out of memory" {
				d["scope"] = "cgroup"
			}
			if r := anonRSS.FindStringSubmatch(message); r != nil {
				d["anon_rss_kb"] = r[1]
			}
			return OOMKill, d
		}
		if m := segfault.FindStringSubmatch(message); m != nil {
			d := map[string]string{"process": m[1], "pid": m[2], "address": m[3], "ip": m[4], "error": m[5]}
			if m[6] != "" {
				d["object"] = m[6]
			}
			return Segfault, d
		}
		return "", nil
	}

	if m := oomd.FindStringSubmatch(message); m != nil {
		return OOMKill, map[string]string{"killer": "systemd-oomd", "cgroup": m[1], "reason": m[2]}
	}
	if m := coreDump.FindStringSubmatch(message); m != nil {
		return CoreDump, map[string]string{"pid": m[1], "process": m[2], "uid": m[3]}
	}
	if m := serviceFailed.FindStringSubmatch(message); m != nil {
		return ServiceFailed, map[string]string{"unit": m[1], "result": m[2]}
	}
	if portInUse.MatchString(message) {
		return PortInUse, withUnit(unit, portDetails(message))
	}
	if diskFull.MatchString(message) {
		return DiskFull, withUnit(unit, nil)
	}
	return "", nil
}

func portDetails(message string) map[string]string {
	m := port.FindStringSubmatch(message)
	if m == nil {
		return nil
	}
	p := m[1]
	if p == "" {
		p = m[2]
	}
	return map[string]string{"port": p}
}

// withUnit records which unit reported a generic error, since the message
// text alone usually doesn't say.
func withUnit(unit string, d map[string]string) map[string]string {
	if unit == "" {
		return d
	}
	if d == nil {
		d = map[string]string{}
	}
	d["unit"] = unit
	return d
}
