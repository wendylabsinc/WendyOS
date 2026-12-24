package jobops_test

import (
	"context"
	"strings"
	"testing"

	"github.com/wendylabsinc/wendy/go/deviceclient"
	"github.com/wendylabsinc/wendy/go/jobops"
)

func TestVerifiedHostRequired(t *testing.T) {
	var typedNil *deviceclient.JobHost
	for _, h := range []jobops.Host{nil, typedNil, &deviceclient.JobHost{}} {
		if _, err := jobops.ComputeStatus(context.Background(), h); err == nil || !strings.Contains(err.Error(), "connect to a device") {
			t.Fatalf("uninitialized host: %v", err)
		}
	}
}
