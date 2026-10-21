package patterns

import (
	"maps"
	"testing"
)

func TestDetect(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		unit    string
		message string
		pattern string
		details map[string]string
	}{
		{
			name:    "kernel OOM, system-wide",
			source:  "kernel",
			message: "kernel: Out of memory: Killed process 4242 (stress) total-vm:2105540kB, anon-rss:1048576kB, file-rss:4kB, shmem-rss:0kB, UID:1000 pgtables:2100kB oom_score_adj:0",
			pattern: OOMKill,
			details: map[string]string{"killer": "kernel", "pid": "4242", "process": "stress", "scope": "system", "anon_rss_kb": "1048576"},
		},
		{
			name:    "kernel OOM, cgroup limit",
			source:  "kernel",
			message: "kernel: Memory cgroup out of memory: Killed process 4243 (python3) total-vm:76540kB, anon-rss:65012kB, file-rss:0kB",
			pattern: OOMKill,
			details: map[string]string{"killer": "kernel", "pid": "4243", "process": "python3", "scope": "cgroup", "anon_rss_kb": "65012"},
		},
		{
			name:    "systemd-oomd kill",
			source:  "journald",
			unit:    "systemd-oomd.service",
			message: "systemd-oomd: Killed /user.slice/user-1000.slice/user@1000.service/app.slice/app-gnome-firefox-1234.scope due to memory pressure for /user.slice/user-1000.slice/user@1000.service being 71.20% > 50.00% for > 20s with reclaim activity",
			pattern: OOMKill,
			details: map[string]string{"killer": "systemd-oomd", "cgroup": "/user.slice/user-1000.slice/user@1000.service/app.slice/app-gnome-firefox-1234.scope", "reason": "memory pressure"},
		},
		{
			name:    "segfault with object",
			source:  "kernel",
			message: "kernel: a.out[4244]: segfault at 0 ip 000055d0c3c4b139 sp 00007ffc7a0c1e60 error 6 in a.out[1139,55d0c3c4a000+1000] likely on CPU 2 (core 2, socket 0)",
			pattern: Segfault,
			details: map[string]string{"process": "a.out", "pid": "4244", "address": "0", "ip": "000055d0c3c4b139", "error": "6", "object": "a.out"},
		},
		{
			name:    "segfault in a shared library",
			source:  "kernel",
			message: "kernel: python3[4245]: segfault at 10 ip 00007f1c2a3b4c5d sp 00007ffe0a1b2c30 error 4 in libc.so.6[7f1c2a300000+195000]",
			pattern: Segfault,
			details: map[string]string{"process": "python3", "pid": "4245", "address": "10", "ip": "00007f1c2a3b4c5d", "error": "4", "object": "libc.so.6"},
		},
		{
			name:    "core dump",
			source:  "journald",
			message: "systemd-coredump: Process 4246 (a.out) of user 1000 dumped core.\n\nStack trace of thread 4246:\n#0  0x000055d0c3c4b139 main (a.out + 0x1139)",
			pattern: CoreDump,
			details: map[string]string{"pid": "4246", "process": "a.out", "uid": "1000"},
		},
		{
			name:    "service failed",
			source:  "journald",
			unit:    "init.scope",
			message: "systemd: fwupd-refresh.service: Failed with result 'exit-code'.",
			pattern: ServiceFailed,
			details: map[string]string{"unit": "fwupd-refresh.service", "result": "exit-code"},
		},
		{
			name:    "service killed by OOM",
			source:  "journald",
			message: "systemd: worker.service: Failed with result 'oom-kill'.",
			pattern: ServiceFailed,
			details: map[string]string{"unit": "worker.service", "result": "oom-kill"},
		},
		{
			name:    "port in use, Go",
			source:  "journald",
			unit:    "api.service",
			message: "api: listen tcp :8080: bind: address already in use",
			pattern: PortInUse,
			details: map[string]string{"port": "8080", "unit": "api.service"},
		},
		{
			name:    "port in use, nginx",
			source:  "journald",
			unit:    "nginx.service",
			message: "nginx: [emerg] bind() to 0.0.0.0:80 failed (98: Address already in use)",
			pattern: PortInUse,
			details: map[string]string{"port": "80", "unit": "nginx.service"},
		},
		{
			name:    "port in use, Python, no port in text",
			source:  "journald",
			message: "app: OSError: [Errno 98] Address already in use",
			pattern: PortInUse,
		},
		{
			name:    "port in use, port keyword",
			source:  "journald",
			message: "redis: Could not create server TCP listening socket *:6379: bind: Address already in use port=6379",
			pattern: PortInUse,
			details: map[string]string{"port": "6379"},
		},
		{
			name:    "disk full",
			source:  "journald",
			unit:    "postgresql.service",
			message: "postgres: could not write to file \"pg_wal/xlogtemp.123\": No space left on device",
			pattern: DiskFull,
			details: map[string]string{"unit": "postgresql.service"},
		},

		// Things that must not match.
		{name: "ordinary line", source: "journald", message: "NetworkManager: <info> dhcp4 (wlp61s0): state changed"},
		{name: "kernel OOM text from a non-kernel program", source: "journald", message: "test: Out of memory: Killed process 1 (init)"},
		{name: "word segfault in prose", source: "kernel", message: "kernel: segfault handling initialised"},
		{name: "unit started", source: "journald", message: "systemd: Started fwupd-refresh.service - Refresh fwupd metadata."},
		{name: "systemd-oomd status", source: "journald", message: "systemd-oomd: Swap is currently not detected; memory pressure usage will be degraded"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pattern, details := Detect(tt.source, tt.unit, tt.message)
			if pattern != tt.pattern {
				t.Fatalf("pattern = %q, want %q", pattern, tt.pattern)
			}
			if !maps.Equal(details, tt.details) {
				t.Errorf("details = %v, want %v", details, tt.details)
			}
		})
	}
}

func TestPortIgnoresClockTimes(t *testing.T) {
	_, d := Detect("journald", "", "app: 12:34:56 bind failed: Address already in use")
	if d["port"] != "" {
		t.Errorf("read a clock time as port %q", d["port"])
	}
}
