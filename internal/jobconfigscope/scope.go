package jobconfigscope

import "context"

type writeKey struct{}

func WithWrite(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeKey{}, true)
}

func CanWrite(ctx context.Context) bool {
	return ctx.Value(writeKey{}) == true
}
