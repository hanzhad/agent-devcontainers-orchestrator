package contracts

import (
	"context"
	"strings"
)

type remoteUserContextKey struct{}

// WithRemoteUser attaches the resolved container remoteUser to ctx.
func WithRemoteUser(ctx context.Context, user string) context.Context {
	trimmed := strings.TrimSpace(user)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, remoteUserContextKey{}, trimmed)
}

// RemoteUserFromContext returns the resolved container remoteUser from ctx, if any.
func RemoteUserFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(remoteUserContextKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
