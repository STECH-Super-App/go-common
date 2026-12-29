package actor

import (
	"context"
	"net/http"
	"path"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

// MetadataCallerService is the gRPC metadata key of the calling service's name
// ("order-service"). UnaryClientInterceptor writes it. No HTTP header carries it,
// so api-gateway has nothing to strip.
const MetadataCallerService = "x-caller-service"

// thisService is the name this program calls others under: the last part of its
// module path, which the build puts into every binary.
var thisService = sync.OnceValue(func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Path == "" {
		return ""
	}
	return path.Base(info.Main.Path)
})

var serviceName = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)

// CallerService names the service that made the gRPC call ctx belongs to; empty
// when it did not say. It is information for logs and metrics, never permission:
// any program inside the network can write any name.
func CallerService(ctx context.Context) string {
	names := metadata.ValueFromIncomingContext(ctx, MetadataCallerService)
	if len(names) != 1 || !serviceName.MatchString(names[0]) {
		return ""
	}
	return names[0]
}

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
	md.Set(MetadataCallerService, thisService())
	for i, value := range stated(ctx).values() {
		md.Delete(headers[i])
		if value != "" {
			md.Set(headers[i], value)
		}
	}
	return metadata.NewOutgoingContext(ctx, md)
}

// UnaryClientInterceptor sends with a gRPC call which service makes it and who
// acts: the actor of the calling context, or the visitor. grpcopts.NewClient
// attaches it to every client.
func UnaryClientInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(outgoing(ctx), method, req, reply, cc, opts...)
	}
}

// UnaryServerInterceptor puts the caller's actor, or the visitor, on the handler's
// context, so the events and the calls the handler makes name the same one. A
// missing or malformed one leaves the context without an actor and never refuses
// the call. grpcopts.NewServer attaches it to every server.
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
	if got == visitor.values() {
		return visitor, true
	}
	a, err := Parse(Kind(got[0]), got[1], got[2], got[3])
	return a, err == nil
}
