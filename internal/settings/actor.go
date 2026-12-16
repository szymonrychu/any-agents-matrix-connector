package settings

import "context"

// Actor says who asked for a change and from where. An implementation that keeps a record of
// changes (the Kubernetes one writes annotations) uses it; the others ignore it.
type Actor struct {
	// By is the subject of the login that asked: person:<subject> or session:<id>. Empty is nobody.
	By string
	// From is where the change came from: page, api, cli, migration or console.
	From string
}

type actorKey struct{}

// WithActor returns a context that carries the actor of the changes made with it.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFrom returns the actor of ctx, and false when it has none.
func ActorFrom(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok
}
