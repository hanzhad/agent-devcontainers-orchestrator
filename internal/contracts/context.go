package contracts

import (
	"context"
	"strings"
)

type remoteUserContextKey struct{}

type gitIdentityContextKey struct{}

type gitIdentityContextValue struct {
	name  string
	email string
}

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

// WithGitIdentity attaches the resolved Git author name and email to ctx.
func WithGitIdentity(ctx context.Context, name, email string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmedName := strings.TrimSpace(name)
	trimmedEmail := strings.TrimSpace(email)
	if trimmedName == "" && trimmedEmail == "" {
		return ctx
	}
	return context.WithValue(ctx, gitIdentityContextKey{}, gitIdentityContextValue{
		name:  trimmedName,
		email: trimmedEmail,
	})
}

// GitIdentityFromContext returns the resolved Git author name and email from ctx, if any.
func GitIdentityFromContext(ctx context.Context) (string, string) {
	if ctx == nil {
		return "", ""
	}
	if v, ok := ctx.Value(gitIdentityContextKey{}).(gitIdentityContextValue); ok {
		return strings.TrimSpace(v.name), strings.TrimSpace(v.email)
	}
	return "", ""
}

type profileAuthContextKey struct{}

type profileAuthContextValue struct {
	profile *ProjectProfile
	creds   *EphemeralCredentials
}

// WithProfileAuth attaches a transient ProjectProfile and optional EphemeralCredentials to ctx.
func WithProfileAuth(ctx context.Context, profile *ProjectProfile, creds *EphemeralCredentials) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if profile == nil && creds == nil {
		return ctx
	}
	return context.WithValue(ctx, profileAuthContextKey{}, profileAuthContextValue{
		profile: profile,
		creds:   creds,
	})
}

// ProfileAuthFromContext returns the transient ProjectProfile and EphemeralCredentials from ctx, if any.
func ProfileAuthFromContext(ctx context.Context) (*ProjectProfile, *EphemeralCredentials) {
	if ctx == nil {
		return nil, nil
	}
	if v, ok := ctx.Value(profileAuthContextKey{}).(profileAuthContextValue); ok {
		return v.profile, v.creds
	}
	return nil, nil
}

type baseRefContextKey struct{}

// WithBaseRef attaches an optional target base branch ref to ctx.
func WithBaseRef(ctx context.Context, baseRef string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(baseRef)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, baseRefContextKey{}, trimmed)
}

// BaseRefFromContext returns the optional target base branch ref from ctx, if any.
func BaseRefFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(baseRefContextKey{}).(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}
