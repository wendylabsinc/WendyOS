package edlflash

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/shared/qdl"
	"github.com/wendylabsinc/wendy/go/provision"
)

func TestEDLSeedAndResetInDescriptorOrder(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"rawprogram0.xml": `<data>
 <program label="config" SECTOR_SIZE_IN_BYTES="4096" size_in_KB="262144" num_partition_sectors="65536" start_sector="128"/>
 <program label="data" SECTOR_SIZE_IN_BYTES="4096" start_sector="65664"/>
 <program label="BackupGPT" SECTOR_SIZE_IN_BYTES="4096" size_in_KB="4" num_partition_sectors="1" filename="gpt.bin" start_sector="NUM_DISK_SECTORS-1."/>
 </data>`,
		"gpt.bin":    string(make([]byte, 4096)),
		"patch0.xml": `<patches><patch SECTOR_SIZE_IN_BYTES="4096" filename="DISK"/></patches>`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	flash, err := qdl.LoadFlashPlan(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := Seed(t.Context(), t.TempDir(), flash, provision.Config{Name: "bad\nname"}); err == nil || len(flash.Programs) != 1 {
		t.Fatal("invalid configuration attached to flash plan")
	}
	if err := Seed(t.Context(), dir, flash, provision.Config{Name: "board"}); err != nil {
		t.Fatal(err)
	}
	zeros, err := WriteZeros(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := flash.Blank(DataLabel, zeros); err != nil {
		t.Fatal(err)
	}
	p := flash.Programs
	if len(p) != 3 || p[0].Filename != ConfigImageName || p[1].Filename != zerosName || p[2].Label != "BackupGPT" {
		t.Fatalf("unexpected payload order: %+v", p)
	}
}
