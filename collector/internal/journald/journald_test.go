package journald

import (
	"encoding/json"
	"testing"
)

// parse runs one journalctl -o json line through the same steps as Stream.
func parse(t *testing.T, line string) (Entry, bool) {
	t.Helper()
	var raw rawEntry
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		t.Fatalf("unmarshal %s: %v", line, err)
	}
	return normalize(raw)
}

func TestNormalize(t *testing.T) {
	const base = `"__CURSOR":"c1","__REALTIME_TIMESTAMP":"1760000000123456"`
	tests := []struct {
		name     string
		line     string
		severity int
		unit     string
		message  string
	}{
		{
			name:     "plain text",
			line:     `{` + base + `,"PRIORITY":"3","SYSLOG_IDENTIFIER":"nginx","_SYSTEMD_UNIT":"nginx.service","MESSAGE":"bind failed"}`,
			severity: 3, unit: "nginx.service", message: "nginx: bind failed",
		},
		{
			name:     "user service uses _SYSTEMD_USER_UNIT",
			line:     `{` + base + `,"PRIORITY":"6","_SYSTEMD_UNIT":"user@1000.service","_SYSTEMD_USER_UNIT":"app.service","MESSAGE":"hi"}`,
			severity: 6, unit: "app.service", message: "hi",
		},
		{
			name:     "invalid UTF-8 arrives as byte array",
			line:     `{` + base + `,"PRIORITY":"4","MESSAGE":[98,97,100,32,255,254,32,111,107]}`,
			severity: 4, message: "bad � ok",
		},
		{
			name:     "NUL byte replaced",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":[97,0,98]}`,
			severity: 6, message: "a�b",
		},
		{
			name:     "repeated field keeps first value",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":["first","second"]}`,
			severity: 6, message: "first",
		},
		{
			name:     "repeated field of byte arrays",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":[[120,255],[121]]}`,
			severity: 6, message: "x�",
		},
		{
			name:     "non-UTF-8 identifier no longer drops the entry",
			line:     `{` + base + `,"PRIORITY":"6","SYSLOG_IDENTIFIER":[112,255],"MESSAGE":"m"}`,
			severity: 6, message: "p�: m",
		},
		{
			name:     "null message (too large for journalctl to output)",
			line:     `{` + base + `,"PRIORITY":"6","MESSAGE":null}`,
			severity: 6, message: "",
		},
		{
			name:     "missing priority defaults to info",
			line:     `{` + base + `,"MESSAGE":"m"}`,
			severity: 6, message: "m",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, ok := parse(t, tt.line)
			if !ok {
				t.Fatal("entry was dropped")
			}
			if e.Severity != tt.severity || e.Unit != tt.unit || e.Message != tt.message {
				t.Errorf("got severity=%d unit=%q message=%q, want %d %q %q",
					e.Severity, e.Unit, e.Message, tt.severity, tt.unit, tt.message)
			}
			if e.Time.UnixMicro() != 1760000000123456 || e.Cursor != "c1" || e.Source != "journald" {
				t.Errorf("got time=%d cursor=%q source=%q", e.Time.UnixMicro(), e.Cursor, e.Source)
			}
		})
	}
}

func TestNormalizeDropsEntryWithoutTimestamp(t *testing.T) {
	if _, ok := parse(t, `{"__CURSOR":"c1","MESSAGE":"m"}`); ok {
		t.Error("entry without __REALTIME_TIMESTAMP should be dropped")
	}
}
