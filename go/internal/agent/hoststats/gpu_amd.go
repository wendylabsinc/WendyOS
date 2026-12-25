package hoststats

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sampleAMD reads primary DRM nodes, so connector and render nodes cannot
// cause duplicate samples. A missing busy counter cannot represent 0% load.
func sampleAMD(ctx context.Context, drm string) []GPUStat {
	cards, err := os.ReadDir(drm)
	if err != nil {
		return nil
	}
	var gpus []GPUStat
	for _, card := range cards {
		if ctx.Err() != nil {
			break
		}
		index, err := strconv.ParseUint(strings.TrimPrefix(card.Name(), "card"), 10, 32)
		if !strings.HasPrefix(card.Name(), "card") || err != nil {
			continue
		}
		device := filepath.Join(drm, card.Name(), "device")
		if !strings.EqualFold(readAMDAttribute(device, "vendor"), "0x1002") {
			continue
		}
		busy, ok := readAMDCounter(device, "gpu_busy_percent")
		if !ok || busy < 0 || busy > 100 {
			continue
		}
		gpu := GPUStat{Index: uint32(index), Name: "AMD GPU", UtilPercent: float64(busy)}
		if id, err := strconv.ParseUint(strings.TrimPrefix(readAMDAttribute(device, "device"), "0x"), 16, 16); err == nil {
			gpu.Name = fmt.Sprintf("AMD GPU (%04x)", id)
		}
		used, usedOK := readAMDCounter(device, "mem_info_vram_used")
		total, totalOK := readAMDCounter(device, "mem_info_vram_total")
		if usedOK && totalOK && total > 0 && used >= 0 && used <= total {
			gpu.MemUsedBytes, gpu.MemTotalBytes = used, total
		}
		gpu.TempC, gpu.PowerW = amdSensors(device)
		gpus = append(gpus, gpu)
	}
	return gpus
}

func readAMDAttribute(dir, field string) string {
	value, err := os.ReadFile(filepath.Join(dir, field))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(value))
}

func readAMDCounter(dir, field string) (int64, bool) {
	value, err := strconv.ParseInt(readAMDAttribute(dir, field), 10, 64)
	return value, err == nil
}

func amdSensors(device string) (temp, power *float64) {
	root := filepath.Join(device, "hwmon")
	sensors, _ := os.ReadDir(root)
	for _, sensor := range sensors {
		path := filepath.Join(root, sensor.Name())
		if readAMDAttribute(path, "name") != "amdgpu" {
			continue
		}
		if value, ok := parseMilliC(readAMDAttribute(path, "temp1_input")); ok && temp == nil {
			temp = &value
		}
		if power == nil {
			value, ok := readAMDCounter(path, "power1_average")
			if !ok || value < 0 {
				value, ok = readAMDCounter(path, "power1_input")
			}
			if ok && value >= 0 {
				watts := float64(value) / 1e6
				power = &watts
			}
		}
	}
	return temp, power
}
