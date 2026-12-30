package docker

import (
	"testing"
)

const testMB = 1024 * 1024

func statsPayload(usageMB int64, stats map[string]interface{}) map[string]interface{} {
	memoryStats := map[string]interface{}{
		"usage": float64(usageMB * testMB),
	}
	if stats != nil {
		memoryStats["stats"] = stats
	}
	return map[string]interface{}{"memory_stats": memoryStats}
}

func TestNetMemoryMB(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]interface{}
		want    int64
		wantOK  bool
	}{
		{
			name: "cgroup v2 subtracts inactive_file",
			payload: statsPayload(1000, map[string]interface{}{
				"inactive_file": float64(600 * testMB),
			}),
			want:   400,
			wantOK: true,
		},
		{
			name: "cgroup v1 falls back to total_inactive_file",
			payload: statsPayload(1000, map[string]interface{}{
				"total_inactive_file": float64(600 * testMB),
			}),
			want:   400,
			wantOK: true,
		},
		{
			name: "prefers inactive_file when both present",
			payload: statsPayload(1000, map[string]interface{}{
				"inactive_file":       float64(100 * testMB),
				"total_inactive_file": float64(900 * testMB),
			}),
			want:   900,
			wantOK: true,
		},
		{
			name:    "no stats block counts full usage",
			payload: statsPayload(1000, nil),
			want:    1000,
			wantOK:  true,
		},
		{
			name: "empty stats block counts full usage",
			payload: statsPayload(1000, map[string]interface{}{
				"anon": float64(10 * testMB),
			}),
			want:   1000,
			wantOK: true,
		},
		{
			// the manager after a 26GB backup: usage is nearly all page cache
			name: "cache larger than usage clamps to zero",
			payload: statsPayload(100, map[string]interface{}{
				"inactive_file": float64(500 * testMB),
			}),
			want:   0,
			wantOK: true,
		},
		{
			name:    "missing memory_stats is not ok",
			payload: map[string]interface{}{},
			want:    0,
			wantOK:  false,
		},
		{
			name: "missing usage is not ok",
			payload: map[string]interface{}{
				"memory_stats": map[string]interface{}{
					"stats": map[string]interface{}{"inactive_file": float64(testMB)},
				},
			},
			want:   0,
			wantOK: false,
		},
		{
			name:    "nil payload is not ok",
			payload: nil,
			want:    0,
			wantOK:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := netMemoryMB(tc.payload)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if got != tc.want {
				t.Fatalf("netMemoryMB() = %d MB, want %d MB", got, tc.want)
			}
		})
	}
}
