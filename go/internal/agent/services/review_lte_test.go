package services

import (
	"testing"

	"github.com/wendylabsinc/wendy/go/internal/agent/appcgroup"
)

func TestReviewLTECgroup(t *testing.T) {
	for _, service := range []string{"", "wendy-lte-service", "ui"} {
		path := appcgroup.ContainerPath("dev.example.lte", service, true)
		app, svc, ok := appServiceFromCgroup("0::" + path + "\n")
		if !ok || app != "dev.example.lte" || svc != service {
			t.Fatal(path, app, svc, ok)
		}
	}
}
