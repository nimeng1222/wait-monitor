package clients

import (
	"testing"
)

func TestValidateClientBasicInfoUpdateRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name   string
		update map[string]interface{}
	}{
		{
			name: "missing cpu_cores",
			update: map[string]interface{}{
				"mem_total":  float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "invalid cpu_cores type",
			update: map[string]interface{}{
				"cpu_cores": "4",
				"mem_total": float64(1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "negative mem_total",
			update: map[string]interface{}{
				"cpu_cores": float64(4),
				"mem_total": float64(-1),
				"swap_total": float64(1),
				"disk_total": float64(1),
			},
		},
		{
			name: "too large swap_total",
			update: map[string]interface{}{
				"cpu_cores": float64(4),
				"mem_total": float64(1),
				"swap_total": 1e30,
				"disk_total": float64(1),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateClientBasicInfoUpdate(tc.update); err == nil {
				t.Fatalf("expected validation error")
			}
		})
	}
}

func TestValidateClientBasicInfoUpdateAcceptsValidValues(t *testing.T) {
	update := map[string]interface{}{
		"cpu_cores": float64(8),
		"mem_total": float64(1024),
		"swap_total": float64(2048),
		"disk_total": float64(4096),
	}

	if err := ValidateClientBasicInfoUpdate(update); err != nil {
		t.Fatalf("expected validation success, got %v", err)
	}

	if _, ok := update["cpu_cores"].(int); !ok {
		t.Fatalf("cpu_cores should be normalized to int, got %T", update["cpu_cores"])
	}
	if _, ok := update["mem_total"].(int64); !ok {
		t.Fatalf("mem_total should be normalized to int64, got %T", update["mem_total"])
	}
	if _, ok := update["swap_total"].(int64); !ok {
		t.Fatalf("swap_total should be normalized to int64, got %T", update["swap_total"])
	}
	if _, ok := update["disk_total"].(int64); !ok {
		t.Fatalf("disk_total should be normalized to int64, got %T", update["disk_total"])
	}
}
