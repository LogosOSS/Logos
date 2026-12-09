package protocols

import "context"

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
