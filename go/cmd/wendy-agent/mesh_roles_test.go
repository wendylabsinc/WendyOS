package main

import (
	"context"
	"testing"

	rolespb "github.com/wendylabsinc/wendy/go/proto/gen/meshrolespb/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestRoleRPCRejectsMissingIdentityAndInvalidClaim(t *testing.T) {
	service := new(roleService)
	if _, err := service.ConfirmRole(context.Background(), &rolespb.ConfirmRoleRequest{Role: "example.worker.v1", Run: 1}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthenticated confirmation: %v", err)
	}
	runtime := new(roleRuntime)
	for _, req := range []*rolespb.ConfirmRoleRequest{nil, {Role: "example.worker.v1"}, {Role: "bad role", Run: 1}} {
		if _, err := runtime.confirm(req); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("malformed claim: %v", err)
		}
	}
}
