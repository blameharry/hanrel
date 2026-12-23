package deploy

import "context"

// By is who started something, for its audit entries.
type By struct{ Actor, IP string }

type byKey struct{}

// WithBy returns ctx for a call that by started.
func WithBy(ctx context.Context, by By) context.Context { return context.WithValue(ctx, byKey{}, by) }

// startedBy is hanrel itself unless WithBy says otherwise.
func startedBy(ctx context.Context) By {
	if by, ok := ctx.Value(byKey{}).(By); ok {
		return by
	}
	return By{Actor: "hanrel"}
}
