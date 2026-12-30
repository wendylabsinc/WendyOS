package hoststats

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeGPUFixture(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, value := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSampleAMD(t *testing.T) {
	root := t.TempDir()
	writeGPUFixture(t, root, map[string]string{
		"card1/device/vendor":                       "0x1002",
		"card1/device/device":                       "0x1586",
		"card1/device/gpu_busy_percent":             "97",
		"card1/device/mem_info_vram_used":           "686800896",
		"card1/device/mem_info_vram_total":          "4294967296",
		"card1/device/mem_info_gtt_total":           "64019779584",
		"card1/device/hwmon/hwmon0/name":            "other",
		"card1/device/hwmon/hwmon0/temp1_input":     "99000",
		"card1/device/hwmon/hwmon12/name":           "amdgpu",
		"card1/device/hwmon/hwmon12/temp1_input":    "85000",
		"card1/device/hwmon/hwmon12/power1_average": "65127000",
		"card1/device/hwmon/hwmon12/power1_input":   "64000000",
		"card2/device/vendor":                       "0x1002",
		"card2/device/gpu_busy_percent":             "0",
		"card2/device/mem_info_vram_used":           "4096",
		"card2/device/mem_info_vram_total":          "2048",
		"card2/device/hwmon/hwmon4/name":            "amdgpu",
		"card2/device/hwmon/hwmon4/power1_input":    "11500000",
		"card3/device/vendor":                       "0x8086",
		"card3/device/gpu_busy_percent":             "99",
		"card4/device/vendor":                       "0x1002",
		"card4/device/gpu_busy_percent":             "101",
		"card5/device/vendor":                       "0x1002",
		"card1-HDMI-A-1/device/vendor":              "0x1002",
		"card1-HDMI-A-1/device/gpu_busy_percent":    "98",
		"renderD128/device/vendor":                  "0x1002",
		"renderD128/device/gpu_busy_percent":        "98",
	})
	rows := sampleAMD(context.Background(), root)
	if len(rows) != 2 {
		t.Fatalf("got %+v, want two AMD cards with valid counters", rows)
	}
	first, second := rows[0], rows[1]
	if first.Index != 1 || first.Name != "AMD GPU (1586)" || first.UtilPercent != 97 ||
		first.MemUsedBytes != 686800896 || first.MemTotalBytes != 4294967296 ||
		first.TempC == nil || *first.TempC != 85 || first.PowerW == nil || *first.PowerW != 65.127 {
		t.Errorf("unexpected card1 sample: %+v", first)
	}
	if second.Index != 2 || second.UtilPercent != 0 || second.TempC != nil || second.MemUsedBytes != 0 ||
		second.MemTotalBytes != 0 || second.PowerW == nil || *second.PowerW != 11.5 {
		t.Errorf("unexpected card2 sample: %+v", second)
	}
}

func TestSampleMixedGPUs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses an executable shell fixture")
	}
	drm, bin := t.TempDir(), t.TempDir()
	writeGPUFixture(t, drm, map[string]string{
		"card0/device/vendor":           "0x1002",
		"card0/device/gpu_busy_percent": "23",
		"card1/device/vendor":           "0x1002",
		"card1/device/gpu_busy_percent": "50",
	})
	if err := os.WriteFile(filepath.Join(bin, "nvidia-smi"), []byte("#!/bin/sh\nprintf '%s\\n' '0, NVIDIA GPU, 75, 4, 16, 50, 25'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	gpus := sampleGPUs(context.Background(), drm)
	if len(gpus) != 3 || gpus[0].Index != 0 || gpus[0].UtilPercent != 75 ||
		gpus[1].Index == 0 || gpus[2].Index == 0 || gpus[1].Index == gpus[2].Index ||
		gpus[1].UtilPercent != 23 || gpus[2].UtilPercent != 50 {
		t.Fatalf("unexpected mixed GPU sample: %+v", gpus)
	}
}
