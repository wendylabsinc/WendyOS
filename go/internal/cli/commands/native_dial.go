package commands

import (
	"context"
	"github.com/wendylabsinc/wendy/go/internal/shared/grpcclient"
)

// Native hosts can capture stderr in app logs. Keep local key paths out of
// those logs without changing the output mode of concurrent CLI operations.
type nativeDialKey struct{}

func nativeDialContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, nativeDialKey{}, true)
}

func isNativeDial(ctx context.Context) bool {
	native, _ := ctx.Value(nativeDialKey{}).(bool)
	return native
}

func nativeDirect(ctx context.Context, addr string) (*grpcclient.AgentConnection, error) {
	return connectWithAutoTLS(nativeDialContext(ctx), addr)
}
