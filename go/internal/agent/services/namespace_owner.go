package services

import "context"

type replacedNamespaceOwnerKey struct{}

// WithReplacedNamespaceOwner records the container that a validated
// deployment creates first. Its shared-namespace services join that new
// container, not the one running now.
func WithReplacedNamespaceOwner(ctx context.Context, container string) context.Context {
	return context.WithValue(ctx, replacedNamespaceOwnerKey{}, container)
}

// ReplacedNamespaceOwner is the container WithReplacedNamespaceOwner recorded.
func ReplacedNamespaceOwner(ctx context.Context) string {
	container, _ := ctx.Value(replacedNamespaceOwnerKey{}).(string)
	return container
}
