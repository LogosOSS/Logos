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

type jobRequestedModelKey struct{}

// WithJobRequestedModel retains the submitted name while the job runs on its pinned model.
func WithJobRequestedModel(ctx context.Context, requested string) context.Context {
	return context.WithValue(ctx, jobRequestedModelKey{}, requested)
}

func JobRequestedModel(ctx context.Context) string {
	name, _ := ctx.Value(jobRequestedModelKey{}).(string)
	return name
}

// Only virtual names can carry a privacy ceiling into model selection.
func JobVirtualModel(ctx context.Context) string {
	name := JobRequestedModel(ctx)
	if !VirtualModel(name) {
		return ""
	}
	return strings.TrimSpace(name)
}
