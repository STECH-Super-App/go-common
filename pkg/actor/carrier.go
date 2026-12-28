package actor

import (
	"context"
	"net/http"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// The names an actor travels under between services: HTTP headers on internal
// calls, the same names in lower case as gRPC metadata. api-gateway strips them
// from clients (trustedheaders.InternalActor).
const (
	HeaderKind    = "X-Actor-Kind"
	HeaderUserID  = "X-Actor-User-Id"
	HeaderAgentID = "X-Actor-Agent-Id"
	HeaderJob     = "X-Actor-Job"
)

var headers = [...]string{HeaderKind, HeaderUserID, HeaderAgentID, HeaderJob}

func (a Actor) values() [len(headers)]string {
	return [...]string{string(a.kind), a.userID, a.agentID, a.job}
}

// InjectHTTP writes the actor of ctx on an internal HTTP request to another
// service and removes any value already there. With no actor nothing is written.
//
// Deprecated: services call each other over gRPC, where grpcopts.NewClient sends
// the actor. Nothing calls this. It goes with the next change to
// pkg/trustedheaders, whose comment names it: a change there alone would stop
// the automatic bump in every service.
func InjectHTTP(ctx context.Context, h http.Header) {
	a, ok := From(ctx)
	for i, value := range a.values() {
		h.Del(headers[i])
		if ok && value != "" {
			h.Set(headers[i], value)
		}
	}
}

// outgoing overwrites rather than appends, so a hand-written value never
// travels beside the real one.
func outgoing(ctx context.Context) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy() // never mutate the caller's metadata
	a, ok := From(ctx)
	for i, value := range a.values() {
		md.Delete(headers[i])
		if ok && value != "" {
			md.Set(headers[i], value)
		}
	}
	return metadata.NewOutgoingContext(ctx, md)
}

// UnaryClientInterceptor sends the actor of the calling context with a gRPC
// call. grpcopts.NewClient attaches it to every client.
func UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(outgoing(ctx), method, req, reply, cc, opts...)
	}
}

// UnaryServerInterceptor puts the caller's actor on the handler's context. A
// missing or malformed one leaves the context without an actor and never
// refuses the call: a read needs none, and a publish refuses by itself. Attach
// it in every service that publishes events from gRPC.
func UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if a, ok := fromIncoming(ctx); ok {
			ctx = With(ctx, a)
		}
		return handler(ctx, req)
	}
}

func fromIncoming(ctx context.Context) (Actor, bool) {
	md, _ := metadata.FromIncomingContext(ctx)
	var got [len(headers)]string
	for i, name := range headers {
		switch values := md.Get(strings.ToLower(name)); len(values) {
		case 0:
		case 1:
			got[i] = values[0]
		default:
			return Actor{}, false
		}
	}
	a, err := Parse(Kind(got[0]), got[1], got[2], got[3])
	return a, err == nil
}
