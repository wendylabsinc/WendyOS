package data

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

func telemetryFixture(text string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(text)}
}

func TestHostTelemetrySamplesOnlyCurrentValues(t *testing.T) {
	const gpu = "sys/devices/platform/17000000.gpu/load"
	const cpuTemp = "sys/class/thermal/thermal_zone1/temp"
	files := fstest.MapFS{
		"proc/stat":                            telemetryFixture("cpu 10 0 20 60 10 0 0 0 0 0\n"),
		"proc/meminfo":                         telemetryFixture("MemTotal: 1024 kB\nMemFree: 1 kB\nMemAvailable: 600 kB\n"),
		gpu:                                    telemetryFixture("735\n"),
		"sys/class/thermal/thermal_zone0/type": telemetryFixture("gpu-thermal\n"),
		"sys/class/thermal/thermal_zone0/temp": telemetryFixture("80000\n"),
		"sys/class/thermal/thermal_zone1/type": telemetryFixture("CPU-therm\n"),
		cpuTemp:                                telemetryFixture("53500\n"),
		"sys/class/thermal/thermal_zone2/type": telemetryFixture("soc0-thermal\n"),
		"sys/class/thermal/thermal_zone2/temp": telemetryFixture("60000\n"),
		"sys/class/thermal/thermal_zone3/type": telemetryFixture("soc1-thermal\n"),
		"sys/class/thermal/thermal_zone3/temp": telemetryFixture("62000\n"),
	}
	sample := hostTelemetrySampler(files, func() map[string]any {
		return map[string]any{"available": true, "memory_total_bytes": uint64(1024 * 1024), "memory_free_bytes": uint64(1024), "load_1": 1.25}
	})
	// +25 busy, +75 idle including iowait and steal. Guest time overlaps
	// user time and per-core rows don't count again.
	files["proc/stat"] = telemetryFixture("cpu 35 0 20 110 25 0 0 10 15 0\ncpu0 12 0 4 30 1 0 0 0 0 0\n")
	want := map[string]any{
		"available": true, "memory_total_bytes": uint64(1024 * 1024), "memory_free_bytes": uint64(1024), "load_1": 1.25,
		"cpu_percent": 25.0, "memory_available_bytes": uint64(600 * 1024), "memory_used_bytes": uint64(424 * 1024),
		"gpu_percent": 73.5, "temperature_c": 53.5,
	}
	if got := sample(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	delete(files, gpu)
	delete(files, cpuTemp)
	files["proc/meminfo"] = telemetryFixture("MemFree: 1 kB\n")
	got := sample()
	for _, name := range []string{"cpu_percent", "gpu_percent", "memory_available_bytes", "memory_used_bytes"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s reused a stale or unavailable reading: %v", name, got)
		}
	}
	if got["temperature_c"] != 62.0 {
		t.Fatalf("expected hottest SoC fallback, got %v", got)
	}
}

func TestHostTelemetryCPUNeedsTwoValidSamples(t *testing.T) {
	files := fstest.MapFS{}
	next := hostTelemetrySampler(files, func() map[string]any { return map[string]any{} })
	for _, step := range []struct {
		line string
		want any
	}{
		{"cpu 5 0 0 5", nil},
		{"cpu 5 0 0 15", 0.0},
		{"cpu 15 0 0 15", 100.0},
		{"cpu 15 0 0 15", nil},
		{"cpu 2 0 0 2", nil},
		{"cpu 10 0 0 1", nil},
		{"cpu 5 0 0 8", nil},
		{"cpu 10 bad 0 5", nil},
		{"cpu 10 0 0 5", nil},
		{"cpu 15 0 0 10", 50.0},
		{"cpu 20 0", nil},
		{"cpu 20 0 0 15", nil},
	} {
		files["proc/stat"] = telemetryFixture(step.line + "\n")
		if got := next()["cpu_percent"]; got != step.want {
			t.Fatalf("after %q got %v, want %v", step.line, got, step.want)
		}
	}
}

func TestHostTelemetrySensorFormatsAndMissingValues(t *testing.T) {
	files := fstest.MapFS{
		"sys/class/thermal/thermal_zone0/type": telemetryFixture("tj-thermal"),
		"sys/class/thermal/thermal_zone0/temp": telemetryFixture("48500"),
		"sys/class/thermal/thermal_zone1/type": telemetryFixture("cpu-thermal"),
		"sys/class/thermal/thermal_zone1/temp": telemetryFixture("0"),
		"sys/class/thermal/thermal_zone2/type": telemetryFixture("soc2-thermal"),
		"sys/class/thermal/thermal_zone2/temp": telemetryFixture("255000"),
	}
	read := hostTelemetrySampler(files, func() map[string]any { return map[string]any{"memory_total_bytes": uint64(1024)} })
	if got := read()["temperature_c"]; got != 48.5 {
		t.Fatalf("junction fallback was %v", got)
	}
	delete(files, "sys/class/thermal/thermal_zone0/temp")
	if got := read()["temperature_c"]; got != nil {
		t.Fatalf("invalid sensor reported as %v", got)
	}
	for _, test := range []struct {
		path, value string
		want        any
	}{
		{"sys/devices/platform/gpu.0/load", "0", 0.0},
		{"sys/devices/gpu.0/load", "1000", 100.0},
		{"sys/devices/platform/17000000.gpu/load", "1001", nil},
		{"sys/class/drm/card0/device/gpu_busy_percent", "82", 82.0},
		{"sys/class/drm/card1/device/gpu_busy_percent", "101", nil},
		{"sys/class/drm/card0/device/gpu_busy_percent", "N/A", nil},
	} {
		files[test.path] = telemetryFixture(test.value + "\n")
		if got := read()["gpu_percent"]; got != test.want {
			t.Errorf("%s %q got %v, want %v", test.path, test.value, got, test.want)
		}
		delete(files, test.path)
	}
	for _, value := range []string{"-1 kB", "1 MB", "invalid", "2 kB", "18446744073709551615 kB"} {
		files["proc/meminfo"] = telemetryFixture("MemAvailable: " + value + "\n")
		if got := read(); got["memory_available_bytes"] != nil || got["memory_used_bytes"] != nil {
			t.Errorf("invalid memory reported for %q: %v", value, got)
		}
	}
	files["proc/meminfo"] = telemetryFixture("MemAvailable: 0 kB\n")
	if got := read(); got["memory_available_bytes"] != uint64(0) || got["memory_used_bytes"] != uint64(1024) {
		t.Fatalf("explicit zero available memory lost: %v", got)
	}
	files["proc/meminfo"] = telemetryFixture(strings.Repeat(" ", 4080) + "\nMemAvailable: 0 kB\n")
	if got := read(); got["memory_available_bytes"] != nil {
		t.Fatalf("mistook a truncated line for a measurement: %v", got)
	}
}
