package main

import (
	"testing"
	"time"
)

func TestValidateFlags(t *testing.T) {
	tests := []struct {
		retention, interval time.Duration
		ok                  bool
	}{
		{168 * time.Hour, time.Hour, true},
		{time.Minute, time.Second, true},
		{0, time.Hour, false},          // would delete every row
		{-time.Hour, time.Hour, false}, // would delete rows as they arrive
		{168 * time.Hour, 0, false},    // NewTicker panics
		{168 * time.Hour, -time.Minute, false},
	}
	for _, tt := range tests {
		err := validateFlags(tt.retention, tt.interval)
		if (err == nil) != tt.ok {
			t.Errorf("validateFlags(%v, %v) = %v, want ok=%v", tt.retention, tt.interval, err, tt.ok)
		}
	}
}
