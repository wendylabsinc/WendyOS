package commands

import "testing"

func TestBuildCacheMaxBytes_EnvOverride(t *testing.T) {
	t.Setenv("WENDY_BUILD_CACHE_MAX_BYTES", "12345")
	if got := buildCacheMaxBytes(); got != 12345 {
		t.Fatalf("got %d, want 12345", got)
	}
	t.Setenv("WENDY_BUILD_CACHE_MAX_BYTES", "garbage")
	if got := buildCacheMaxBytes(); got != defaultBuildCacheMaxBytes {
		t.Fatalf("garbage should fall back to default, got %d", got)
	}
}
