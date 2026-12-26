// Package caller carries, in a request's context, who is on the other end of the daemon's socket: the user id and group id the
// kernel reports for the connection. A request that works on the caller's behalf (a VM whose window opens in the caller's desktop)
// reads them here instead of taking anybody's word for it.
package caller

import "context"

// Identity is the user and group of the process that made a request.
type Identity struct{ UID, GID uint32 }

type key struct{}

// With returns ctx carrying who is asking.
func With(ctx context.Context, id Identity) context.Context { return context.WithValue(ctx, key{}, id) }

// From says who is asking; false when the context carries no identity (a request that did not come through the socket).
func From(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(key{}).(Identity)
	return id, ok
}
