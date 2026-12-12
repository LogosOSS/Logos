package protocols

import (
	"context"
	"strings"
)

type jobModelKey struct{}

// WithJobModel pins the submitted database model while retaining all allowed local providers.
func WithJobModel(ctx context.Context, modelID int64) context.Context {
	if modelID == 0 {
		return ctx
	}
	return context.WithValue(ctx, jobModelKey{}, modelID)
}

func JobModel(ctx context.Context) int64 {
	id, _ := ctx.Value(jobModelKey{}).(int64)
	return id
}

func VirtualModel(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "logos-v")
}

type virtualModelKey struct{}

// WithJobVirtualModel retains the caller's privacy ceiling after the job is pinned to a concrete model.
func WithJobVirtualModel(ctx context.Context, requested string) context.Context {
	if !VirtualModel(requested) {
		return ctx
	}
	return context.WithValue(ctx, virtualModelKey{}, strings.TrimSpace(requested))
}

func JobVirtualModel(ctx context.Context) string {
	name, _ := ctx.Value(virtualModelKey{}).(string)
	return name
}
